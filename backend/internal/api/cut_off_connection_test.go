package api

// The connection of a request that the memory budget stops ends with
// the request's answer, and nothing the stop did reaches any other
// request. These tests send real requests over real sockets through
// the chains the server builds its routes from (NewTopChain, the
// request log, NewAuthChain, NewPublicChain), hold each at a chosen
// point, stop it the way a request checked alone does, and then look
// at the answer, at the connection, and at what the next request gets.
// On SQLite and, when MESEDI_TEST_POSTGRES_DSN is set, on Postgres.

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// waitingReads is a store whose chosen reads wait, while the test holds
// them, until the request they belong to is ended or the test lets
// them go. A request waiting in one has read its body and holds
// memory, and has saved nothing.
type waitingReads struct {
	store.Store
	mu      sync.Mutex
	holding bool
	waiting int
	open    chan struct{}
}

func (s *waitingReads) wait(ctx context.Context) {
	s.mu.Lock()
	if !s.holding {
		s.mu.Unlock()
		return
	}
	s.waiting++
	open := s.open
	s.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-open:
	}
}

func (s *waitingReads) hold() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.holding {
		s.holding, s.open = true, make(chan struct{})
	}
}

func (s *waitingReads) letGo() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.holding {
		s.holding = false
		close(s.open)
	}
}

func (s *waitingReads) nowWaiting() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.waiting
}

func (s *waitingReads) ListExecutions(ctx context.Context, projectID string, q string, limit, offset int) ([]*events.Execution, error) {
	s.wait(ctx)
	return s.Store.ListExecutions(ctx, projectID, q, limit, offset)
}

func (s *waitingReads) GetExecution(ctx context.Context, executionID, projectID string) (*events.Execution, error) {
	s.wait(ctx)
	return s.Store.GetExecution(ctx, executionID, projectID)
}

func (s *waitingReads) SentFingerprints(ctx context.Context, projectID string, ids []string) (map[string]string, error) {
	s.wait(ctx)
	return s.Store.SentFingerprints(ctx, projectID, ids)
}

func (s *waitingReads) GetEmailVerificationToken(ctx context.Context, token string) (*store.EmailVerificationToken, error) {
	s.wait(ctx)
	return s.Store.GetEmailVerificationToken(ctx, token)
}

// smallBuffer is the buffer each side of a test's connection asks for.
// It is far smaller than the bodies that are sent in part, so a body
// the server does not read stays with the client and is not swallowed
// by the machine's own buffers. It is not smaller than a packet of the
// local network, which is 64 KB on Linux: at 16 KB Linux sends about
// 300 KB a second, and a client that only sends the rest of its body
// is then cut off for taking longer than cutCloseWait.
const smallBuffer = 64 << 10

// smallBuffers gives every connection the server accepts a small
// receive buffer.
type smallBuffers struct{ net.Listener }

func (l smallBuffers) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(smallBuffer)
	}
	return c, err
}

// cutEnv is a server over real sockets with the routes behind the
// chains the binary uses, one project with a key and three runs, and a
// budget of 64 MB with the waits shortened.
type cutEnv struct {
	*runEndEnv
	reads *waitingReads
	key   string
	addr  string
}

func newCutEnv(t *testing.T, database string) *cutEnv {
	t.Helper()
	budgetForStops(t)
	// The test project has no owner whose email could be verified.
	t.Setenv("MESEDI_DISABLE_EMAIL_VERIFY_GATE", "1")
	prevWait := cutCloseWait
	cutCloseWait = 3 * time.Second
	t.Cleanup(func() { cutCloseWait = prevWait })
	e := &cutEnv{runEndEnv: newRunEndEnv(t, database)}
	e.reads = &waitingReads{Store: e.h.Store}
	e.h.Store = e.reads
	for _, run := range []string{"listed_1", "listed_2"} {
		if err := e.base.CreateExecution(context.Background(), &events.Execution{ExecutionID: e.run + run, ProjectID: e.project,
			Status: events.StatusStarted, StartedAt: time.Now().UTC(), InputSummary: strings.Repeat("n", 2000)}); err != nil {
			t.Fatal(err)
		}
	}
	raw, hash, prefix, err := MintAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.base.CreateAPIKey(context.Background(), &store.APIKey{KeyID: "key_" + e.project, ProjectID: e.project,
		KeyHash: hash, KeyPrefix: prefix, Role: apiKeyRoleAdmin}); err != nil {
		t.Fatal(err)
	}
	e.key = raw

	privateMux := http.NewServeMux()
	e.h.RegisterRoutes(privateMux)
	private := (&RequestLogger{Store: e.reads, Logger: quietLogger(), NoPlanLimits: true}).Middleware(
		NewAuthChain(quietLogger(), e.reads, nil)(privateMux))
	publicMux := http.NewServeMux()
	e.h.RegisterPublicRoutes(publicMux)
	mux := http.NewServeMux()
	mux.Handle("POST /api/email-verify/confirm", NewPublicChain(quietLogger(), e.reads)(publicMux))
	mux.Handle("/", private)
	e.addr = serveToTheEnd(t, SecurityHeaders(NewTopChain(quietLogger())(mux)))
	t.Cleanup(e.reads.letGo)
	return e
}

// toTheEnd counts the requests inside a handler, so a test can wait
// for the last of them to leave it.
type toTheEnd struct {
	http.Handler
	inside sync.WaitGroup
}

func (s *toTheEnd) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.inside.Add(1)
	defer s.inside.Done()
	s.Handler.ServeHTTP(w, r)
}

// serveToTheEnd serves a handler over real sockets with small buffers
// and returns its address. When the test ends the server is closed and
// every request has left the handler before anything registered
// earlier is put back: closing a server does not wait for a request
// whose connection was taken from it, and such a request is still
// ending its connection.
func serveToTheEnd(t *testing.T, h http.Handler) string {
	t.Helper()
	counted := &toTheEnd{Handler: h}
	srv := httptest.NewUnstartedServer(counted)
	srv.Listener = smallBuffers{srv.Listener}
	srv.Start()
	t.Cleanup(func() {
		srv.Close()
		counted.inside.Wait()
	})
	return strings.TrimPrefix(srv.URL, "http://")
}

// keptLine is one client connection that stays open between requests,
// as an SDK's does.
type keptLine struct {
	conn net.Conn
	br   *bufio.Reader
}

func (e *cutEnv) dial(t *testing.T) *keptLine {
	t.Helper()
	conn, err := net.Dial("tcp", e.addr)
	if err != nil {
		t.Fatal(err)
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetWriteBuffer(smallBuffer)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &keptLine{conn: conn, br: bufio.NewReader(conn)}
}

func (k *keptLine) send(t *testing.T, b []byte) {
	t.Helper()
	_ = k.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := k.conn.Write(b); err != nil {
		t.Fatalf("sending: %v", err)
	}
}

type wireAnswer struct {
	code       int
	proto      string
	retryAfter string
	// saysClose is whether an HTTP/1.1 answer carried "Connection:
	// close"; Go's reader takes the header off and reports it here.
	saysClose bool
	length    int64
	body      string
}

// answered reads one whole answer from the connection.
func (k *keptLine) answered(within time.Duration) (wireAnswer, error) {
	_ = k.conn.SetReadDeadline(time.Now().Add(within))
	resp, err := http.ReadResponse(k.br, nil)
	if err != nil {
		return wireAnswer{}, err
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return wireAnswer{}, fmt.Errorf("reading the answer's body: %w", err)
	}
	return wireAnswer{resp.StatusCode, resp.Proto, resp.Header.Get("Retry-After"),
		resp.ProtoAtLeast(1, 1) && resp.Close, resp.ContentLength, strings.TrimSpace(string(body))}, nil
}

// endedByServer waits for the server to end the connection: the next
// read finds its end, with nothing more sent.
func (k *keptLine) endedByServer(within time.Duration) error {
	_ = k.conn.SetReadDeadline(time.Now().Add(within))
	b, err := k.br.ReadByte()
	if err == io.EOF {
		return nil
	}
	if err != nil {
		return fmt.Errorf("the connection did not end cleanly within %v: %w", within, err)
	}
	return fmt.Errorf("the server sent more on the connection (first byte %q)", b)
}

// head is a request's first line and headers, with the project's key
// unless the request is made before there is one.
func (e *cutEnv) head(method, path string, keyed bool, more ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s HTTP/1.1\r\nHost: x\r\n", method, path)
	if keyed {
		fmt.Fprintf(&b, "Authorization: Bearer %s\r\n", e.key)
	}
	for _, h := range more {
		b.WriteString(h + "\r\n")
	}
	return b.String()
}

func (e *cutEnv) sized(method, path string, keyed bool, body []byte, more ...string) []byte {
	more = append(more, "Content-Type: application/json", fmt.Sprintf("Content-Length: %d", len(body)))
	return append([]byte(e.head(method, path, keyed, more...)+"\r\n"), body...)
}

// chunked is the request with its body sent in chunks of 8 KB, so the
// server does not know its length.
func (e *cutEnv) chunked(method, path string, body []byte, more ...string) []byte {
	more = append(more, "Content-Type: application/json", "Transfer-Encoding: chunked")
	out := []byte(e.head(method, path, true, more...) + "\r\n")
	for len(body) > 0 {
		n := min(len(body), 8<<10)
		out = append(out, fmt.Sprintf("%x\r\n", n)...)
		out = append(out, body[:n]...)
		out = append(out, "\r\n"...)
		body = body[n:]
	}
	return append(out, "0\r\n\r\n"...)
}

func gzipped(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zstded(t *testing.T, b []byte) []byte {
	t.Helper()
	zw, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer zw.Close()
	return zw.EncodeAll(b, nil)
}

// noise is n bytes that do not compress, inside a JSON string, so a
// compressed body of them is as long on the wire as it is unpacked.
func noise(n int) []byte {
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	rng := rand.New(rand.NewSource(int64(n)))
	b := make([]byte, n)
	for i := range b {
		b[i] = letters[rng.Intn(len(letters))]
	}
	return b
}

// largeUpload is an event upload of about n bytes that does not
// compress.
func largeUpload(run string, n int) []byte {
	return []byte(fmt.Sprintf(`[{"event_id":"evt_large_%s","execution_id":%q,"event_type":"checkpoint","sequence":1,"timestamp":%q,"payload":{"name":"step","pad":%q}}]`,
		run, run, time.Now().UTC().Format(time.RFC3339Nano), noise(n)))
}

func smallUpload(run, id string) []byte {
	return []byte(fmt.Sprintf(`[{"event_id":"evt_%s_%s","execution_id":%q,"event_type":"checkpoint","sequence":1,"timestamp":%q,"payload":{"name":"step","pad":%q}}]`,
		id, run, run, time.Now().UTC().Format(time.RFC3339Nano), strings.Repeat("a", 4<<10)))
}

// stoppedShape is one kind of request to stop.
type stoppedShape struct {
	name string
	// request builds the whole request as it goes on the wire.
	request func(t *testing.T, e *cutEnv) []byte
	// first is how many of its bytes are sent before the stop; 0 for
	// all of them. A request sent in part is held by its own body, one
	// sent whole by the read the test holds.
	first int
	// rest says the client sends what is left after the stop, as a
	// client does that sends its whole request before it reads.
	rest bool
}

var stoppedShapes = []stoppedShape{
	{name: "a read of the run list, no body", request: func(t *testing.T, e *cutEnv) []byte {
		return []byte(e.head("GET", "/executions", true) + "\r\n")
	}},
	{name: "a run end, body read whole", request: func(t *testing.T, e *cutEnv) []byte {
		return e.sized("PATCH", "/executions/"+e.run, true, []byte(`{"status":"completed"}`))
	}},
	{name: "a run end, sent in chunks and read whole", request: func(t *testing.T, e *cutEnv) []byte {
		return e.chunked("PATCH", "/executions/"+e.run, []byte(`{"status":"completed"}`))
	}},
	{name: "an event upload, body read whole", request: func(t *testing.T, e *cutEnv) []byte {
		return e.sized("POST", "/events", true, smallUpload(e.run, "plain"))
	}},
	{name: "an event upload, gzip, read whole", request: func(t *testing.T, e *cutEnv) []byte {
		return e.sized("POST", "/events", true, gzipped(t, smallUpload(e.run, "gzip")), "Content-Encoding: gzip")
	}},
	{name: "an event upload, zstd, read whole", request: func(t *testing.T, e *cutEnv) []byte {
		return e.sized("POST", "/events", true, zstded(t, smallUpload(e.run, "zstd")), "Content-Encoding: zstd")
	}},
	{name: "an event upload, zstd in chunks, read whole", request: func(t *testing.T, e *cutEnv) []byte {
		return e.chunked("POST", "/events", zstded(t, smallUpload(e.run, "zstdchunks")), "Content-Encoding: zstd")
	}},
	{name: "a request before a key, body read whole", request: func(t *testing.T, e *cutEnv) []byte {
		return e.sized("POST", "/api/email-verify/confirm", false, []byte(`{"token":"`+strings.Repeat("t", 40)+`"}`))
	}},
	{name: "an event upload, body read in part, client stops sending", first: 300 << 10, request: func(t *testing.T, e *cutEnv) []byte {
		return e.sized("POST", "/events", true, largeUpload(e.run, 3<<20))
	}},
	{name: "an event upload, body read in part, client sends the rest", first: 300 << 10, rest: true, request: func(t *testing.T, e *cutEnv) []byte {
		return e.sized("POST", "/events", true, largeUpload(e.run, 3<<20))
	}},
	{name: "an event upload in chunks, read in part, client stops sending", first: 300 << 10, request: func(t *testing.T, e *cutEnv) []byte {
		return e.chunked("POST", "/events", largeUpload(e.run, 3<<20))
	}},
	{name: "an event upload in chunks, read in part, client sends the rest", first: 300 << 10, rest: true, request: func(t *testing.T, e *cutEnv) []byte {
		return e.chunked("POST", "/events", largeUpload(e.run, 3<<20))
	}},
	{name: "an event upload, gzip, read in part, client sends the rest", first: 300 << 10, rest: true, request: func(t *testing.T, e *cutEnv) []byte {
		return e.sized("POST", "/events", true, gzipped(t, largeUpload(e.run, 3<<20)), "Content-Encoding: gzip")
	}},
	{name: "an event upload, zstd, read in part, client sends the rest", first: 300 << 10, rest: true, request: func(t *testing.T, e *cutEnv) []byte {
		return e.sized("POST", "/events", true, zstded(t, largeUpload(e.run, 3<<20)), "Content-Encoding: zstd")
	}},
	{name: "a request before a key, body read in part, client stops sending", first: 40 << 10, request: func(t *testing.T, e *cutEnv) []byte {
		return e.sized("POST", "/api/email-verify/confirm", false, []byte(`{"token":"`+strings.Repeat("t", 100<<10)+`"}`))
	}},
	{name: "a request before a key, body read in part, client sends the rest", first: 40 << 10, rest: true, request: func(t *testing.T, e *cutEnv) []byte {
		return e.sized("POST", "/api/email-verify/confirm", false, []byte(`{"token":"`+strings.Repeat("t", 330<<10)+`"}`))
	}},
}

// awaitHeldRequest waits until the server holds the request: in the
// read the test holds, or, for a body sent in part, with memory held
// for the part that has arrived.
func (e *cutEnv) awaitHeldRequest(t *testing.T, inPart bool, readsBefore int, heldBefore int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if !inPart && e.reads.nowWaiting() > readsBefore {
			return
		}
		if inPart && uploadMemoryHeld(context.Background())-heldBefore >= 32<<10 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the server never held the request")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// nextIsAnswered sends an ordinary request and wants 200.
func (e *cutEnv) nextIsAnswered(t *testing.T, k *keptLine, what string) {
	t.Helper()
	k.send(t, []byte(e.head("GET", "/executions?limit=1", true)+"\r\n"))
	got, err := k.answered(10 * time.Second)
	if err != nil || got.code != http.StatusOK {
		t.Errorf("%s was answered %d (%v), want 200: %s", what, got.code, err, got.body)
	}
}

// Every shape of stopped request is answered 429 with Retry-After on an
// answer that states its length and says "Connection: close"; the
// server then closes the connection; the request that needed the
// memory gets its turn while the connection is still being ended; the
// sender's next request, on a new connection, is answered 200; a
// connection that was not stopped is reused as before; and nothing of
// the stopped request was saved.
func TestEveryStoppedRequestEndsItsConnectionWithItsBusyAnswer(t *testing.T) {
	for _, database := range runEndDatabases() {
		for _, shape := range stoppedShapes {
			t.Run(database+"/"+shape.name, func(t *testing.T) {
				e := newCutEnv(t, database)
				// A connection that is not stopped: used before the stop
				// and again after it.
				bystander := e.dial(t)
				e.nextIsAnswered(t, bystander, "a request before the stop")

				e.reads.hold()
				readsBefore, heldBefore := e.reads.nowWaiting(), uploadMemoryHeld(context.Background())
				request := shape.request(t, e)
				first := len(request)
				if shape.first > 0 {
					first = shape.first
				}
				stopped := e.dial(t)
				stopped.send(t, request[:first])
				e.awaitHeldRequest(t, shape.first > 0, readsBefore, heldBefore)

				began := time.Now()
				turn := stopWhatMayBeStopped(t)
				// The memory comes back at once, whatever the connection
				// still has to do.
				select {
				case ok := <-turn:
					if !ok {
						t.Error("the request checked alone never got its turn")
					}
				case <-time.After(cutCloseWait / 2):
					t.Errorf("the request checked alone was still waiting %v after the stop: the stopped request's memory was not given back before its connection was ended", cutCloseWait/2)
				}
				if shape.rest {
					// The client sends the rest before it reads anything.
					_ = stopped.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
					if _, err := stopped.conn.Write(request[first:]); err != nil {
						t.Errorf("the client could not finish sending its request: %v", err)
					}
				}
				got, err := stopped.answered(10 * time.Second)
				if err != nil {
					t.Fatalf("the stopped request got no answer: %v", err)
				}
				if got.code != http.StatusTooManyRequests || got.retryAfter == "" {
					t.Errorf("answered %d (Retry-After %q), want 429 with Retry-After: %s", got.code, got.retryAfter, got.body)
				}
				if !got.saysClose {
					t.Error(`the busy answer does not say "Connection: close"`)
				}
				if got.length <= 0 || !strings.Contains(got.body, uploadMemoryEnv) {
					t.Errorf("the busy answer states length %d and reads %q, want its length stated and the budget named", got.length, got.body)
				}
				if shape.first > 0 && !shape.rest && time.Since(began) > cutCloseWait/2 {
					t.Errorf("a client that had stopped sending got its answer %v after the stop, want it at once", time.Since(began))
				}
				if err := stopped.endedByServer(cutCloseWait + 3*time.Second); err != nil {
					t.Errorf("after its busy answer: %v", err)
				}
				e.reads.letGo()

				e.nextIsAnswered(t, e.dial(t), "the next request, on a new connection,")
				e.nextIsAnswered(t, bystander, "a request on a connection that was not stopped")

				run, err := e.base.GetExecution(context.Background(), e.run, e.project)
				if err != nil || run.Status != events.StatusStarted {
					t.Errorf("the run is %v (error %v) after the stop, want it still started", run, err)
				}
				if rows, evts := e.savedOfUpload(); rows != 0 || evts != 0 {
					t.Errorf("%d chain rows and %d events were saved of a stopped request, want none", rows, evts)
				}
			})
		}
	}
}

// An HTTP/1.0 client that asked to keep its connection is told the
// same: its stopped request is answered busy, the answer does not say
// the connection is kept, and the server closes it.
func TestAStoppedHTTP10RequestThatAskedToKeepItsConnectionHasItEnded(t *testing.T) {
	held := newHeldRequest()
	srv := newLineServer(t, func(w http.ResponseWriter, r *http.Request) {
		w, r, done := held.hold(w, r)
		defer done()
		held.wait(r)
		writeError(w, statusClientClosedRequest, "the request ended; nothing was saved")
	})
	k := srv.dial(t)
	// Before the stop, the server keeps such a client's connection.
	k.send(t, []byte("GET /alive HTTP/1.0\r\nConnection: keep-alive\r\n\r\n"))
	_ = k.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	kept, err := http.ReadResponse(k.br, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, kept.Body)
	if kept.StatusCode != http.StatusOK || kept.Close {
		t.Fatalf("the request before the stop: %d, connection ends: %v; want 200 on a kept connection", kept.StatusCode, kept.Close)
	}

	k.send(t, []byte("GET /stopped HTTP/1.0\r\nConnection: keep-alive\r\n\r\n"))
	awaitHolding(t, held)
	stopWhatMayBeStopped(t)
	_ = k.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	resp, err := http.ReadResponse(k.br, nil)
	if err != nil {
		t.Fatalf("the stopped request got no answer: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" || !strings.Contains(string(body), uploadMemoryEnv) {
		t.Errorf("answered %d (Retry-After %q): %s; want the busy answer", resp.StatusCode, resp.Header.Get("Retry-After"), body)
	}
	if !resp.Close {
		t.Error("the answer says the connection is kept")
	}
	if err := k.endedByServer(cutCloseWait + 3*time.Second); err != nil {
		t.Error(err)
	}
	srv.alive(t, srv.dial(t), "the next request, on a new connection,")
}
