package api

// The edges of ending a stopped request's connection: what a stop does
// at each moment of a request's life (before its answer, after its
// answer has begun, after it has left the chain), what answers other
// than the busy one carry, how long a client can hold the connection,
// and the pieces themselves.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// lineServer serves handlers that make their own memory account, as
// the routes without a body limit do, behind the outer chain, and says
// when each request has left the chain.
type lineServer struct {
	addr string
	// left gets a value each time a request to /stopped returns.
	left chan time.Time
}

// aliveHandler answers 200 only when its request's context is alive,
// which is what a connection whose reads a stop has ended takes from
// every request after it.
func aliveHandler(w http.ResponseWriter, r *http.Request) {
	if err := r.Context().Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "this request began with its context already ended: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func newLineServer(t *testing.T, stopped http.HandlerFunc) *lineServer {
	t.Helper()
	budgetForStops(t)
	s := &lineServer{left: make(chan time.Time, 8)}
	mux := http.NewServeMux()
	mux.HandleFunc("/alive", aliveHandler)
	mux.HandleFunc("/stopped", func(w http.ResponseWriter, r *http.Request) {
		stopped(w, r)
		s.left <- time.Now()
	})
	s.addr = serveToTheEnd(t, SecurityHeaders(NewTopChain(quietLogger())(mux)))
	return s
}

func (s *lineServer) dial(t *testing.T) *keptLine {
	t.Helper()
	conn, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &keptLine{conn: conn, br: bufio.NewReader(conn)}
}

// alive sends a request to /alive on the connection and wants 200.
func (s *lineServer) alive(t *testing.T, k *keptLine, what string) {
	t.Helper()
	k.send(t, []byte("GET /alive HTTP/1.1\r\nHost: x\r\n\r\n"))
	got, err := k.answered(10 * time.Second)
	if err != nil || got.code != http.StatusOK {
		t.Errorf("%s was answered %d (%v), want 200: %s", what, got.code, err, got.body)
	}
	if got.saysClose {
		t.Errorf("%s was told its connection ends, want the connection kept", what)
	}
}

// heldRequest is a handler's side of a request that holds memory and
// waits to be stopped.
type heldRequest struct {
	acct    chan *memAccount
	holding chan struct{}
	goOn    chan struct{}
}

func newHeldRequest() *heldRequest {
	return &heldRequest{acct: make(chan *memAccount, 1), holding: make(chan struct{}), goOn: make(chan struct{})}
}

// hold makes the request's account, holds 64 KB with it and waits for
// the stop (the request's context ending) or for the test.
func (h *heldRequest) hold(w http.ResponseWriter, r *http.Request) (http.ResponseWriter, *http.Request, func()) {
	acct, w, r, done := memAccountFor(w, r)
	if !acct.take(64 << 10) {
		panic("the test's request could not hold memory")
	}
	h.acct <- acct
	return w, r, done
}

func (h *heldRequest) wait(r *http.Request) {
	close(h.holding)
	select {
	case <-r.Context().Done():
	case <-h.goOn:
	}
}

func awaitHolding(t *testing.T, h *heldRequest) {
	t.Helper()
	select {
	case <-h.holding:
	case <-time.After(10 * time.Second):
		t.Fatal("the request never reached the point where it is held")
	}
}

// Answers other than the replaced busy one, on a request stopped before
// its answer began: each says the connection ends, the server ends it,
// and the next request on a new connection finds its context alive.
func TestWhateverAStoppedRequestAnswersItsConnectionEnds(t *testing.T) {
	cases := []struct {
		name string
		// answer is what the handler does once it has been stopped.
		answer   func(w http.ResponseWriter, r *http.Request)
		wantCode int
	}{
		{"its handler's 499 becomes the busy answer", func(w http.ResponseWriter, r *http.Request) {
			writeError(w, statusClientClosedRequest, "the request ended; nothing was saved")
		}, http.StatusTooManyRequests},
		{"the busy answer written by the handler itself", func(w http.ResponseWriter, r *http.Request) {
			writeUploadMemoryBusy(w)
		}, http.StatusTooManyRequests},
		{"a success that states no length stands", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		}, http.StatusOK},
		{"a success larger than the server's buffer stands", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]string{"pad": strings.Repeat("p", 64<<10)})
		}, http.StatusOK},
		{"a refusal of the request itself stands", func(w http.ResponseWriter, r *http.Request) {
			writeErrorWhole(w, http.StatusBadRequest, "the request is not valid")
		}, http.StatusBadRequest},
		{"a handler that writes nothing", func(w http.ResponseWriter, r *http.Request) {}, http.StatusOK},
		{"a handler that panics", func(w http.ResponseWriter, r *http.Request) {
			panic("the handler failed after it was stopped")
		}, http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			held := newHeldRequest()
			srv := newLineServer(t, func(w http.ResponseWriter, r *http.Request) {
				w, r, done := held.hold(w, r)
				defer done()
				held.wait(r)
				tc.answer(w, r)
			})
			bystander := srv.dial(t)
			srv.alive(t, bystander, "a request before the stop")
			stopped := srv.dial(t)
			stopped.send(t, []byte("GET /stopped HTTP/1.1\r\nHost: x\r\n\r\n"))
			awaitHolding(t, held)
			turn := stopWhatMayBeStopped(t)

			got, err := stopped.answered(10 * time.Second)
			if err != nil {
				t.Fatalf("the stopped request got no answer: %v", err)
			}
			if got.code != tc.wantCode {
				t.Errorf("answered %d, want %d: %s", got.code, tc.wantCode, got.body)
			}
			if tc.wantCode == http.StatusTooManyRequests && got.retryAfter == "" {
				t.Error("the busy answer has no Retry-After")
			}
			if !got.saysClose {
				t.Error(`the answer does not say "Connection: close"`)
			}
			if err := stopped.endedByServer(cutCloseWait + 3*time.Second); err != nil {
				t.Errorf("after the answer: %v", err)
			}
			if ok := <-turn; !ok {
				t.Error("the request checked alone never got its turn")
			}
			srv.alive(t, srv.dial(t), "the next request, on a new connection,")
			srv.alive(t, bystander, "a request on a connection that was not stopped")
		})
	}
}

// A request marked as stopped whose handler answers busy before the
// second step of the stop has run (the moment between the two steps of
// cutStalled) ends its connection all the same.
func TestARequestMarkedAsStoppedEndsItsConnectionBeforeTheStopHasRun(t *testing.T) {
	srv := newLineServer(t, func(w http.ResponseWriter, r *http.Request) {
		acct, w, _, done := memAccountFor(w, r)
		defer done()
		uploadMemory.mu.Lock()
		acct.wasCut = true
		uploadMemory.mu.Unlock()
		if acct.passCut() {
			t.Error("a request marked as stopped passed the point where it may be stopped")
		}
		writeUploadMemoryBusy(w)
	})
	k := srv.dial(t)
	k.send(t, []byte("GET /stopped HTTP/1.1\r\nHost: x\r\n\r\n"))
	got, err := k.answered(10 * time.Second)
	if err != nil || got.code != http.StatusTooManyRequests || got.retryAfter == "" || !got.saysClose {
		t.Errorf("answered %+v (%v), want 429 with Retry-After and \"Connection: close\"", got, err)
	}
	if err := k.endedByServer(cutCloseWait + 3*time.Second); err != nil {
		t.Errorf("after the busy answer: %v", err)
	}
	srv.alive(t, srv.dial(t), "the next request, on a new connection,")
}

// A request that had begun its answer when the stop came keeps its
// answer and its connection: the answer is finished, it does not say
// the connection ends, and the next request on the same connection
// finds its context alive. A stop that ended this connection's reads
// would end the server's own read of it, and every later request on it
// would begin with its context ended.
func TestARequestThatHadBegunItsAnswerKeepsItsConnection(t *testing.T) {
	begun := []struct {
		name  string
		begin func(w http.ResponseWriter)
		// first is what of the body was sent before the stop.
		first string
	}{
		{"begun with its status and a first part", func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "first half, ")
			_ = http.NewResponseController(w).Flush()
		}, "first half, "},
		{"begun by a flush alone, nothing of the body sent", func(w http.ResponseWriter) {
			_ = http.NewResponseController(w).Flush()
		}, ""},
		{"begun by the older Flush alone", func(w http.ResponseWriter) {
			w.(http.Flusher).Flush()
		}, ""},
	}
	for _, b := range begun {
		t.Run(b.name, func(t *testing.T) {
			held := newHeldRequest()
			srv := newLineServer(t, func(w http.ResponseWriter, r *http.Request) {
				w, r, done := held.hold(w, r)
				defer done()
				w.Header().Set("Content-Type", "text/plain")
				b.begin(w)
				held.wait(r)
				_, _ = io.WriteString(w, "second half")
			})
			k := srv.dial(t)
			k.send(t, []byte("GET /stopped HTTP/1.1\r\nHost: x\r\n\r\n"))
			awaitHolding(t, held)
			turn := stopWhatMayBeStopped(t)
			got, err := k.answered(10 * time.Second)
			if err != nil || got.code != http.StatusOK || got.body != b.first+"second half" {
				t.Fatalf("answered %+v (%v), want the whole 200", got, err)
			}
			if got.saysClose {
				t.Error("an answer that had begun before the stop says the connection ends")
			}
			if ok := <-turn; !ok {
				t.Error("the request checked alone never got its turn")
			}
			srv.alive(t, k, "the next request on the same connection")
			srv.alive(t, k, "and the one after it")
		})
	}
}

// A stop that comes after its request has left the chain does nothing
// to the connection, which by then belongs to the next request: the
// next request, on the same connection, is answered as usual. The turn
// picks the requests it stops a moment before it stops them, so one
// can finish in between.
func TestAStopThatComesAfterItsRequestHasEndedTouchesNothing(t *testing.T) {
	held := newHeldRequest()
	srv := newLineServer(t, func(w http.ResponseWriter, r *http.Request) {
		w, _, done := held.hold(w, r)
		defer done()
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	k := srv.dial(t)
	k.send(t, []byte("GET /stopped HTTP/1.1\r\nHost: x\r\n\r\n"))
	got, err := k.answered(10 * time.Second)
	if err != nil || got.code != http.StatusOK || got.saysClose {
		t.Fatalf("answered %+v (%v), want 200 on a kept connection", got, err)
	}
	<-srv.left
	acct := <-held.acct
	// The second step of a stop, for a request picked while it still
	// held memory.
	uploadMemory.mu.Lock()
	acct.wasCut = true
	uploadMemory.mu.Unlock()
	acct.cut()
	srv.alive(t, k, "the next request on the same connection")

	// And when the stop arrives while the next request is on its way:
	// that request is answered as usual.
	k.send(t, []byte("GET /alive HTTP/1.1\r\nHost: x\r\n\r\n"))
	acct.cut()
	if got, err := k.answered(10 * time.Second); err != nil || got.code != http.StatusOK {
		t.Errorf("a request served while an ended request's stop arrived was answered %d (%v), want 200: %s", got.code, err, got.body)
	}
	// A time limit that a late stop left on the idle connection would
	// have run out by now, and would end the answers that follow.
	acct.cut()
	time.Sleep(cutWriteWait + 200*time.Millisecond)
	srv.alive(t, k, "a request sent after the connection had been idle")
	srv.alive(t, k, "and the request after that")
}

// A request refused memory after its wait was not stopped: it is
// answered 429 with Retry-After on a connection that is kept, and the
// next request on that connection is answered as usual.
func TestARequestRefusedMemoryKeepsItsConnection(t *testing.T) {
	srv := newLineServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, w, r, done := memAccountFor(w, r)
		defer done()
		if holdRequestMemory(w, r, 1<<20) {
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		}
	})
	withMemoryWaits(t, 100*time.Millisecond)
	// Another project holds all of the 64 MB budget but 512 KB.
	other := newMemAccount("proj_holding_the_budget")
	if !other.take(64<<20 - 512<<10) {
		t.Fatal("could not fill the budget")
	}
	defer other.close()
	k := srv.dial(t)
	k.send(t, []byte("GET /stopped HTTP/1.1\r\nHost: x\r\n\r\n"))
	got, err := k.answered(10 * time.Second)
	if err != nil || got.code != http.StatusTooManyRequests || got.retryAfter == "" {
		t.Fatalf("answered %+v (%v), want 429 with Retry-After", got, err)
	}
	if got.saysClose {
		t.Error("a request that was refused memory, and not stopped, was told its connection ends")
	}
	srv.alive(t, k, "the next request on the same connection")
}

// How long a client can hold a stopped request's connection. One that
// reads its answer and closes frees it at once. One that keeps the
// connection open, or keeps sending, holds it for cutCloseWait and no
// longer.
func TestAClientCannotHoldAStoppedConnectionPastItsBound(t *testing.T) {
	clients := []struct {
		name string
		// after is what the client does once the request is stopped;
		// stop is closed when the test ends.
		after      func(t *testing.T, k *keptLine, stop <-chan struct{})
		atLeast    time.Duration
		noMoreThan time.Duration
	}{
		{"reads the answer and closes", func(t *testing.T, k *keptLine, stop <-chan struct{}) {
			if _, err := k.answered(10 * time.Second); err != nil {
				t.Errorf("no answer: %v", err)
			}
			_ = k.conn.Close()
		}, 0, 750 * time.Millisecond},
		{"reads nothing and keeps the connection open", func(t *testing.T, k *keptLine, stop <-chan struct{}) {
		}, 1500 * time.Millisecond, 3 * time.Second},
		{"reads nothing and keeps sending", func(t *testing.T, k *keptLine, stop <-chan struct{}) {
			for {
				select {
				case <-stop:
					return
				case <-time.After(10 * time.Millisecond):
					_ = k.conn.SetWriteDeadline(time.Now().Add(time.Second))
					if _, err := k.conn.Write([]byte("more of a body that never ends ")); err != nil {
						return
					}
				}
			}
		}, 1500 * time.Millisecond, 3 * time.Second},
	}
	for _, c := range clients {
		t.Run(c.name, func(t *testing.T) {
			prev := cutCloseWait
			cutCloseWait = 1500 * time.Millisecond
			t.Cleanup(func() { cutCloseWait = prev })
			held := newHeldRequest()
			srv := newLineServer(t, func(w http.ResponseWriter, r *http.Request) {
				w, r, done := held.hold(w, r)
				defer done()
				held.wait(r)
				writeError(w, statusClientClosedRequest, "the request ended; nothing was saved")
			})
			k := srv.dial(t)
			// A body the server never reads to its end.
			k.send(t, []byte("POST /stopped HTTP/1.1\r\nHost: x\r\nContent-Length: 1000000000\r\n\r\npart of a body"))
			awaitHolding(t, held)
			stop := make(chan struct{})
			var client sync.WaitGroup
			t.Cleanup(func() {
				close(stop)
				client.Wait()
			})
			began := time.Now()
			stopWhatMayBeStopped(t)
			client.Add(1)
			go func() {
				defer client.Done()
				c.after(t, k, stop)
			}()
			select {
			case left := <-srv.left:
				took := left.Sub(began)
				if took < c.atLeast || took > c.noMoreThan {
					t.Errorf("the server let go of the connection %v after the stop, want between %v and %v", took, c.atLeast, c.noMoreThan)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the server still held the stopped request's connection after 10 s")
			}
		})
	}
}

// An answer too large for the connection's buffers, to a client that
// reads none of it: the write of a stopped request's answer is given
// up after cutCloseWait, and the connection is closed. Without that
// bound the request would wait on the client for as long as the
// client liked.
func TestAStoppedRequestsAnswerCannotBeHeldUpByAClientThatDoesNotRead(t *testing.T) {
	answers := []struct {
		name   string
		answer func(w http.ResponseWriter)
	}{
		{"an answer that states no length", func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(make([]byte, 32<<20))
		}},
		{"an answer that states its length", func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", fmt.Sprint(32<<20))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(make([]byte, 32<<20))
		}},
	}
	for _, a := range answers {
		t.Run(a.name, func(t *testing.T) {
			prev := cutCloseWait
			cutCloseWait = 1500 * time.Millisecond
			t.Cleanup(func() { cutCloseWait = prev })
			held := newHeldRequest()
			srv := newLineServer(t, func(w http.ResponseWriter, r *http.Request) {
				w, r, done := held.hold(w, r)
				defer done()
				held.wait(r)
				a.answer(w)
			})
			k := srv.dial(t)
			k.send(t, []byte("GET /stopped HTTP/1.1\r\nHost: x\r\n\r\n"))
			awaitHolding(t, held)
			began := time.Now()
			stopWhatMayBeStopped(t)
			select {
			case left := <-srv.left:
				if took := left.Sub(began); took < cutCloseWait || took > 2*cutCloseWait+time.Second {
					t.Errorf("the server let go of the request %v after the stop, want between %v and %v", took, cutCloseWait, 2*cutCloseWait+time.Second)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("the server still waited on a client that reads nothing after 15 s")
			}
			// What arrived of the answer says the connection ends, and
			// the answer is cut short.
			_ = k.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			resp, err := http.ReadResponse(k.br, nil)
			if err != nil {
				t.Fatalf("the start of the answer: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK || !resp.Close {
				t.Errorf("the answer began %d, says the connection ends: %v; want 200 that says so", resp.StatusCode, resp.Close)
			}
			if n, err := io.Copy(io.Discard, resp.Body); err == nil || n >= 32<<20 {
				t.Errorf("the client read %d bytes of the answer and its end (%v), want an answer cut short", n, err)
			}
		})
	}
}

// This server speaks HTTP/1 only (cmd/api newAPIServer). Were the same
// handlers ever served over HTTP/2, where one connection carries many
// requests at once, a stopped request would still be answered busy,
// the requests in flight beside it on the connection would finish, and
// the client would be told to open a new connection for what it sends
// next. This serves them that way and sees it.
func TestOverHTTP2AStoppedRequestTakesNoOtherRequestWithIt(t *testing.T) {
	budgetForStops(t)
	held := newHeldRequest()
	slowIn, release := make(chan struct{}), make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/alive", aliveHandler)
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		close(slowIn)
		select {
		case <-release:
			aliveHandler(w, r)
		case <-r.Context().Done():
			writeError(w, http.StatusInternalServerError, "the request beside the stopped one was ended: "+context.Cause(r.Context()).Error())
		}
	})
	mux.HandleFunc("/stopped", func(w http.ResponseWriter, r *http.Request) {
		w, r, done := held.hold(w, r)
		defer done()
		held.wait(r)
		writeError(w, statusClientClosedRequest, "the request ended; nothing was saved")
	})
	srv := httptest.NewUnstartedServer(SecurityHeaders(NewTopChain(quietLogger())(mux)))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	client := srv.Client()

	type result struct {
		code       int
		proto      string
		retryAfter string
		body       string
		conn       string
		err        error
	}
	get := func(path string) result {
		var got result
		trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
			got.conn = info.Conn.LocalAddr().String()
		}}
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace), http.MethodGet, srv.URL+path, nil)
		if err != nil {
			got.err = err
			return got
		}
		resp, err := client.Do(req)
		if err != nil {
			got.err = err
			return got
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		got.code, got.proto, got.retryAfter, got.body, got.err = resp.StatusCode, resp.Proto, resp.Header.Get("Retry-After"), string(body), err
		return got
	}

	first := get("/alive")
	if first.err != nil || first.code != http.StatusOK || first.proto != "HTTP/2.0" {
		t.Fatalf("the first request: %+v, want 200 over HTTP/2.0", first)
	}
	slow, stopped := make(chan result, 1), make(chan result, 1)
	go func() { slow <- get("/slow") }()
	select {
	case <-slowIn:
	case <-time.After(10 * time.Second):
		t.Fatal("the slow request never arrived")
	}
	go func() { stopped <- get("/stopped") }()
	awaitHolding(t, held)
	turn := stopWhatMayBeStopped(t)

	var got result
	select {
	case got = <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the stopped request was never answered")
	}
	if got.err != nil || got.code != http.StatusTooManyRequests || got.retryAfter == "" || !strings.Contains(got.body, uploadMemoryEnv) {
		t.Errorf("the stopped request: %+v, want 429 with Retry-After and the busy answer", got)
	}
	if got.conn != first.conn {
		t.Errorf("the stopped request went out on %s, the first on %s: the test needs them on one connection", got.conn, first.conn)
	}
	select {
	case ok := <-turn:
		if !ok {
			t.Error("the request that waited to be checked alone did not get its turn")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the turn alone never started")
	}

	// The request beside it is still being served, and finishes.
	select {
	case early := <-slow:
		t.Fatalf("the request beside the stopped one ended with the stop: %+v", early)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	select {
	case beside := <-slow:
		if beside.err != nil || beside.code != http.StatusOK {
			t.Errorf("the request beside the stopped one: %+v, want 200", beside)
		}
		if beside.conn != first.conn {
			t.Errorf("the request beside the stopped one went out on %s, want the same connection %s", beside.conn, first.conn)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the request beside the stopped one was never answered")
	}
	// What the client sends next is answered, on a new connection.
	next := get("/alive")
	if next.err != nil || next.code != http.StatusOK {
		t.Errorf("the request after the stop: %+v, want 200", next)
	}
	if next.conn == first.conn {
		t.Errorf("the request after the stop went out on the stopped request's connection %s, want a new one", next.conn)
	}
}

// recordedLine is an answer writer that records what is asked of its
// connection.
type recordedLine struct {
	*httptest.ResponseRecorder
	mu            sync.Mutex
	readDeadline  []time.Time
	writeDeadline []time.Time
	flushes       int
	hijacks       int
}

func (r *recordedLine) SetReadDeadline(d time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.readDeadline = append(r.readDeadline, d)
	return nil
}

func (r *recordedLine) SetWriteDeadline(d time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writeDeadline = append(r.writeDeadline, d)
	return nil
}

func (r *recordedLine) FlushError() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flushes++
	return nil
}

func (r *recordedLine) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hijacks++
	return nil, nil, errors.New("this writer has no connection to give")
}

func (r *recordedLine) asked() (reads, writes, flushes, hijacks int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.readDeadline), len(r.writeDeadline), r.flushes, r.hijacks
}

// The line's own rules, one at a time, on a writer that records what is
// asked of the connection.
func TestTheLineOfARequestAtEachMomentOfItsLife(t *testing.T) {
	t.Run("stopped before its answer: reads end now and the answer says the connection ends", func(t *testing.T) {
		rec := &recordedLine{ResponseRecorder: httptest.NewRecorder()}
		l := newCutLine(rec)
		before := time.Now()
		l.stop()
		if reads, writes, _, _ := rec.asked(); reads != 1 || writes != 0 || rec.readDeadline[0].After(time.Now()) || rec.readDeadline[0].Before(before) {
			t.Errorf("the stop set %d read and %d write deadlines (%v), want one read deadline of now", reads, writes, rec.readDeadline)
		}
		l.answering(false)
		if rec.Header().Get("Connection") != "close" {
			t.Error("the answer of a request stopped before it began does not say the connection ends")
		}
		if _, writes, _, _ := rec.asked(); writes != 1 || time.Until(rec.writeDeadline[0]) > cutCloseWait || time.Until(rec.writeDeadline[0]) < cutCloseWait-time.Second {
			t.Errorf("the answer got write deadlines %v, want one of now plus %v", rec.writeDeadline, cutCloseWait)
		}
		l.end(true)
		if _, _, flushes, hijacks := rec.asked(); flushes != 1 || hijacks != 1 {
			t.Errorf("at its end the line flushed %d times and took the connection %d times, want once each", flushes, hijacks)
		}
	})
	t.Run("marked as stopped when it answers: the same, before the stop has run", func(t *testing.T) {
		rec := &recordedLine{ResponseRecorder: httptest.NewRecorder()}
		l := newCutLine(rec)
		l.answering(true)
		if rec.Header().Get("Connection") != "close" {
			t.Error("the answer does not say the connection ends")
		}
		l.stop()
		if reads, _, _, _ := rec.asked(); reads != 0 {
			t.Error("a stop that came after the answer began set a read deadline")
		}
	})
	t.Run("stopped after its answer began: writes are bounded, reads untouched, the connection kept", func(t *testing.T) {
		rec := &recordedLine{ResponseRecorder: httptest.NewRecorder()}
		l := newCutLine(rec)
		l.answering(false)
		l.stop()
		reads, writes, _, _ := rec.asked()
		if reads != 0 || writes != 1 || time.Until(rec.writeDeadline[0]) > cutWriteWait {
			t.Errorf("the stop set %d read and %d write deadlines (%v), want only a write deadline of now plus %v", reads, writes, rec.writeDeadline, cutWriteWait)
		}
		if rec.Header().Get("Connection") != "" {
			t.Error("an answer that began before the stop says the connection ends")
		}
		l.end(true)
		if _, _, flushes, hijacks := rec.asked(); flushes != 0 || hijacks != 0 {
			t.Errorf("a kept connection was flushed %d times and taken %d times at its request's end, want neither", flushes, hijacks)
		}
	})
	t.Run("stopped after it left the chain: nothing is touched", func(t *testing.T) {
		rec := &recordedLine{ResponseRecorder: httptest.NewRecorder()}
		l := newCutLine(rec)
		l.answering(false)
		l.end(true)
		l.stop()
		if reads, writes, flushes, hijacks := rec.asked(); reads+writes+flushes+hijacks != 0 {
			t.Errorf("a stop after the request's end asked the connection for %d read deadlines, %d write deadlines, %d flushes and %d takings, want nothing", reads, writes, flushes, hijacks)
		}
		if rec.Header().Get("Connection") != "" {
			t.Error("a stop after the request's end changed its headers")
		}
	})
	t.Run("stopped and never answered: the headers still say the connection ends, and the answer that follows is bounded", func(t *testing.T) {
		rec := &recordedLine{ResponseRecorder: httptest.NewRecorder()}
		l := newCutLine(rec)
		l.stop()
		l.end(false)
		if rec.Header().Get("Connection") != "close" {
			t.Error("a stopped request that wrote nothing left headers that do not say the connection ends")
		}
		if _, writes, _, _ := rec.asked(); writes != 1 || time.Until(rec.writeDeadline[0]) > cutCloseWait || time.Until(rec.writeDeadline[0]) < cutCloseWait-time.Second {
			t.Errorf("the answer that follows got write deadlines %v, want one of now plus %v", rec.writeDeadline, cutCloseWait)
		}
		if _, _, flushes, hijacks := rec.asked(); flushes != 0 || hijacks != 0 {
			t.Error("a request with no answer yet had its connection flushed or taken")
		}
	})
	t.Run("an answer that is not whole is left for the server to finish", func(t *testing.T) {
		rec := &recordedLine{ResponseRecorder: httptest.NewRecorder()}
		l := newCutLine(rec)
		l.stop()
		l.answering(true)
		l.end(false)
		if _, _, flushes, hijacks := rec.asked(); flushes != 0 || hijacks != 0 {
			t.Errorf("an answer that was not whole was flushed %d times and its connection taken %d times, want neither", flushes, hijacks)
		}
	})
}

// cutAnswer.whole: the busy answer put in a handler's place is whole;
// a handler's own answer is whole only when it stated its length and
// wrote all of it.
func TestAnAnswerIsWholeOnlyWhenItsStatedLengthIsWritten(t *testing.T) {
	stoppedAcct := func() *memAccount {
		a := newMemAccount("proj_whole")
		a.wasCut = true
		return a
	}
	replaced := &cutAnswer{ResponseWriter: httptest.NewRecorder(), acct: stoppedAcct()}
	writeError(replaced, statusClientClosedRequest, "ended")
	if !replaced.whole() {
		t.Error("the busy answer put in the handler's place is not counted as whole")
	}
	none := &cutAnswer{ResponseWriter: httptest.NewRecorder(), acct: stoppedAcct()}
	if none.whole() {
		t.Error("no answer at all is counted as whole")
	}
	unstated := &cutAnswer{ResponseWriter: httptest.NewRecorder(), acct: stoppedAcct()}
	writeJSON(unstated, http.StatusOK, map[string]bool{"ok": true})
	if unstated.whole() {
		t.Error("an answer that states no length is counted as whole")
	}
	stated := &cutAnswer{ResponseWriter: httptest.NewRecorder(), acct: stoppedAcct()}
	stated.Header().Set("Content-Length", "10")
	stated.WriteHeader(http.StatusOK)
	_, _ = stated.Write([]byte("12345"))
	if stated.whole() {
		t.Error("an answer half written is counted as whole")
	}
	_, _ = stated.Write([]byte("67890"))
	if !stated.whole() {
		t.Error("an answer that stated its length and wrote all of it is not counted as whole")
	}
}

// writeErrorWhole sends what writeError sends, byte for byte, and
// states its length.
func TestWriteErrorWholeIsWriteErrorWithItsLength(t *testing.T) {
	for _, message := range []string{"plain", `quotes " and <tags> & more`, "a key sk-ant-api03-" + strings.Repeat("A", 93), "caf\u00e9 \u2603"} {
		plain, whole := httptest.NewRecorder(), httptest.NewRecorder()
		writeError(plain, http.StatusTooManyRequests, message)
		writeErrorWhole(whole, http.StatusTooManyRequests, message)
		if whole.Code != plain.Code || whole.Body.String() != plain.Body.String() || whole.Header().Get("Content-Type") != plain.Header().Get("Content-Type") {
			t.Errorf("for %q: %d %q (%s), want what writeError sends: %d %q (%s)", message,
				whole.Code, whole.Body.String(), whole.Header().Get("Content-Type"), plain.Code, plain.Body.String(), plain.Header().Get("Content-Type"))
		}
		if got, want := whole.Header().Get("Content-Length"), fmt.Sprint(whole.Body.Len()); got != want {
			t.Errorf("for %q: Content-Length %q, want %s", message, got, want)
		}
	}
}

// endConnection on a real connection: the client sees the end of what
// the server sent at once; what it still sends is taken; the connection
// is closed as soon as the client closes its side, and after the wait
// when it never does.
func TestEndConnectionWaitsForTheClientAndNoLongerThanItsBound(t *testing.T) {
	pair := func(t *testing.T) (server, client net.Conn) {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		accepted := make(chan net.Conn, 1)
		go func() {
			c, _ := ln.Accept()
			accepted <- c
		}()
		client, err = net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		server = <-accepted
		if server == nil {
			t.Fatal("no connection was accepted")
		}
		t.Cleanup(func() {
			_ = server.Close()
			_ = client.Close()
		})
		return server, client
	}
	const wait = 500 * time.Millisecond

	t.Run("the client finishes sending, reads and closes", func(t *testing.T) {
		server, client := pair(t)
		if _, err := io.WriteString(server, "the last answer"); err != nil {
			t.Fatal(err)
		}
		ended := make(chan time.Duration, 1)
		began := time.Now()
		go func() {
			endConnection(server, wait)
			ended <- time.Since(began)
		}()
		// The client still has 2 MB to send, which the server takes.
		_ = client.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := client.Write(make([]byte, 2<<20)); err != nil {
			t.Fatalf("the client could not finish sending: %v", err)
		}
		got, err := io.ReadAll(client)
		if err != nil || string(got) != "the last answer" {
			t.Fatalf("the client read %q (%v), want the whole answer and then its end", got, err)
		}
		_ = client.Close()
		if took := <-ended; took > wait {
			t.Errorf("the connection was ended %v after the answer, want at once when the client closes", took)
		}
	})
	t.Run("the client never closes", func(t *testing.T) {
		server, client := pair(t)
		ended := make(chan time.Duration, 1)
		began := time.Now()
		go func() {
			endConnection(server, wait)
			ended <- time.Since(began)
		}()
		select {
		case took := <-ended:
			if took < wait || took > wait+time.Second {
				t.Errorf("the connection was held %v, want the %v bound", took, wait)
			}
		case <-time.After(wait + 5*time.Second):
			// Closing the client's side lets the server's go.
			_ = client.Close()
			<-ended
			t.Fatalf("the connection was still held %v after the answer, want it ended after %v", wait+5*time.Second, wait)
		}
		_ = client.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadAll(client); err != nil {
			t.Errorf("the client's read ended with %v, want the clean end of the connection", err)
		}
	})
}

// The run list's read is the request a late stop is most likely to
// meet in the server itself: through the full chain, a stop that comes
// after the request has been answered leaves the kept connection good.
func TestALateStopLeavesAKeyedConnectionGood(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newCutEnv(t, database)
			seen := &accountSeen{Store: e.h.Store}
			e.h.Store = seen
			k := e.dial(t)
			e.nextIsAnswered(t, k, "the request that is stopped too late")
			acct := seen.last()
			if acct == nil {
				t.Fatal("the request had no memory account")
			}
			// The answer has been read; a moment more and the request
			// has left the chain.
			time.Sleep(100 * time.Millisecond)
			uploadMemory.mu.Lock()
			acct.wasCut = true
			uploadMemory.mu.Unlock()
			acct.cut()
			e.nextIsAnswered(t, k, "the next request on the same connection")
			// A time limit that the late stop left on the idle
			// connection would have run out by now.
			acct.cut()
			time.Sleep(cutWriteWait + 200*time.Millisecond)
			e.nextIsAnswered(t, k, "a request sent after the connection had been idle")
			e.nextIsAnswered(t, k, "and the one after it")
		})
	}
}

// accountSeen remembers the memory account of the last request that
// listed runs.
type accountSeen struct {
	store.Store
	mu   sync.Mutex
	acct *memAccount
}

func (s *accountSeen) ListExecutions(ctx context.Context, projectID string, q string, limit, offset int) ([]*events.Execution, error) {
	s.mu.Lock()
	s.acct = requestMemAccount(ctx)
	s.mu.Unlock()
	return s.Store.ListExecutions(ctx, projectID, q, limit, offset)
}

func (s *accountSeen) last() *memAccount {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.acct
}
