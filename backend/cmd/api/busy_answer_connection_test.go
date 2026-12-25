package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/api"
	"mesedi/backend/internal/store"
)

// heldReads is a store whose chosen reads wait, while the test holds
// them, until the request they belong to is ended or the test lets
// them go. A request waiting in one has read its body and holds
// memory, and has saved nothing: the state in which the memory budget
// may stop it.
type heldReads struct {
	store.Store
	mu      sync.Mutex
	holding bool
	waiting int
	open    chan struct{}
}

func (s *heldReads) wait(ctx context.Context) {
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

// letGo ends the holding: reads waiting now go on, and later ones do
// not wait.
func (s *heldReads) letGo() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.holding {
		s.holding = false
		close(s.open)
	}
}

func (s *heldReads) nowWaiting() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.waiting
}

func (s *heldReads) ListExecutions(ctx context.Context, projectID string, q string, limit, offset int) ([]*events.Execution, error) {
	s.wait(ctx)
	return s.Store.ListExecutions(ctx, projectID, q, limit, offset)
}

func (s *heldReads) GetExecution(ctx context.Context, executionID, projectID string) (*events.Execution, error) {
	s.wait(ctx)
	return s.Store.GetExecution(ctx, executionID, projectID)
}

func (s *heldReads) SentFingerprints(ctx context.Context, projectID string, ids []string) (map[string]string, error) {
	s.wait(ctx)
	return s.Store.SentFingerprints(ctx, projectID, ids)
}

// keptConnection is one client connection that stays open between
// requests, as an SDK's does.
type keptConnection struct {
	name string
	conn net.Conn
	br   *bufio.Reader
}

func dialKept(t *testing.T, addr, name string) *keptConnection {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &keptConnection{name: name, conn: conn, br: bufio.NewReader(conn)}
}

func (k *keptConnection) send(t *testing.T, request string) {
	t.Helper()
	if _, err := io.WriteString(k.conn, request); err != nil {
		t.Fatalf("%s: sending the request: %v", k.name, err)
	}
}

type answer struct {
	code       int
	retryAfter string
	// saysClose is whether an HTTP/1.1 answer carried "Connection:
	// close". Go's reader takes that header off as it reads the answer
	// and reports it here.
	saysClose bool
	body      string
}

// answered reads one whole answer from the connection.
func (k *keptConnection) answered(t *testing.T, within time.Duration) (answer, error) {
	t.Helper()
	_ = k.conn.SetReadDeadline(time.Now().Add(within))
	resp, err := http.ReadResponse(k.br, nil)
	if err != nil {
		return answer{}, err
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return answer{}, fmt.Errorf("reading the answer's body: %w", err)
	}
	return answer{resp.StatusCode, resp.Header.Get("Retry-After"), resp.ProtoAtLeast(1, 1) && resp.Close, strings.TrimSpace(string(body))}, nil
}

// closedByServer reports whether the server has ended the connection:
// the next read finds its end, with nothing more sent.
func (k *keptConnection) closedByServer(within time.Duration) error {
	_ = k.conn.SetReadDeadline(time.Now().Add(within))
	b, err := k.br.ReadByte()
	if err == io.EOF {
		return nil
	}
	if err != nil {
		return fmt.Errorf("the connection did not end cleanly: %w", err)
	}
	return fmt.Errorf("the server sent more on the connection (first byte %q)", b)
}

func keyedRequest(method, path, body string) string {
	if body == "" {
		return fmt.Sprintf("%s %s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\n\r\n", method, path, devKey)
	}
	return fmt.Sprintf("%s %s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
		method, path, devKey, len(body), body)
}

func oneEventUpload(run string) string {
	return fmt.Sprintf(`[{"event_id":"evt_%s","execution_id":%q,"event_type":"checkpoint","sequence":1,"timestamp":%q,"payload":{"name":"step","pad":%q}}]`,
		run, run, time.Now().UTC().Format(time.RFC3339Nano), strings.Repeat("a", 4<<10))
}

// A request the memory budget stops is answered 429 with Retry-After,
// and its connection ends with that answer: the answer says
// "Connection: close" and the server then closes the connection. The
// sender's next request, on a new connection, is answered as usual.
// Through this binary's own chains, on real sockets, with the 5 seconds
// the server really waits before it stops work.
//
// Were a stopped request's connection kept, it would stay open with its
// context ended for good, and every later request on it would be
// answered 500 "auth lookup failed: context canceled", or 499, for as
// long as the client kept the connection.
func TestAStoppedRequestEndsItsConnectionWithItsBusyAnswer(t *testing.T) {
	ctx := context.Background()
	base := devTestStore(t)
	held := &heldReads{Store: base, holding: true, open: make(chan struct{})}
	t.Cleanup(held.letGo)
	// 16 MB: every held request fits, and the 2 MB upload below, which
	// holds 12 times its size while it is checked, has to be checked
	// alone. 256 MB is the default the other tests of this binary run
	// with.
	api.SetUploadMemoryMB(16)
	t.Cleanup(func() { api.SetUploadMemoryMB(256) })
	srv := startRealServer(t, held, nil,
		"GET /executions", "PATCH /executions/{id}", "POST /events")

	for _, run := range []string{"run_end_stopped", "run_upload_stopped", "run_listed"} {
		if err := base.CreateExecution(ctx, &events.Execution{ExecutionID: run, ProjectID: devProjectID,
			Status: events.StatusStarted, StartedAt: time.Now().UTC(), InputSummary: strings.Repeat("n", 2000)}); err != nil {
			t.Fatal(err)
		}
	}

	stopped := []struct {
		conn    *keptConnection
		request string
	}{
		{dialKept(t, srv.addr, "a read of the run list"), keyedRequest("GET", "/executions", "")},
		{dialKept(t, srv.addr, "a run end"), keyedRequest("PATCH", "/executions/run_end_stopped", `{"status":"completed"}`)},
		{dialKept(t, srv.addr, "an event upload"), keyedRequest("POST", "/events", oneEventUpload("run_upload_stopped"))},
	}
	for _, s := range stopped {
		s.conn.send(t, s.request)
	}
	deadline := time.Now().Add(10 * time.Second)
	for held.nowWaiting() < len(stopped) {
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d requests reached the read that holds them", held.nowWaiting(), len(stopped))
		}
		time.Sleep(5 * time.Millisecond)
	}

	// The request that must be checked alone: 5 seconds after it asks,
	// the server stops whatever still holds memory.
	alone := make(chan string, 1)
	go func() {
		body := "[" + strings.Repeat(" ", 2<<20) + "]"
		req, _ := http.NewRequest(http.MethodPost, "http://"+srv.addr+"/events", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+devKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
		if err != nil {
			alone <- "no answer: " + err.Error()
			return
		}
		_ = resp.Body.Close()
		alone <- resp.Status
	}()

	for _, s := range stopped {
		got, err := s.conn.answered(t, 30*time.Second)
		if err != nil {
			t.Errorf("%s was stopped and got no answer: %v", s.conn.name, err)
			continue
		}
		if got.code != http.StatusTooManyRequests || got.retryAfter == "" {
			t.Errorf("%s was answered %d (Retry-After %q), want 429 with Retry-After: %s", s.conn.name, got.code, got.retryAfter, got.body)
		}
		if !got.saysClose {
			t.Errorf("%s: the busy answer does not say \"Connection: close\"", s.conn.name)
		}
	}
	if status := <-alone; strings.HasPrefix(status, "no answer") || strings.HasPrefix(status, "429") {
		t.Errorf("the request checked alone was answered %q, want it checked once the others were stopped", status)
	}
	held.letGo()

	for _, s := range stopped {
		// The connection is over. What a client that sends on it anyway
		// gets is recorded for the failure message.
		if err := s.conn.closedByServer(5 * time.Second); err != nil {
			again := "nothing"
			s.conn.send(t, keyedRequest("GET", "/executions?limit=1", ""))
			if got, aerr := s.conn.answered(t, 5*time.Second); aerr == nil {
				again = fmt.Sprintf("%d %s", got.code, got.body)
			} else {
				again = aerr.Error()
			}
			t.Errorf("%s: the server kept the connection after its busy answer (%v); the next request on it got: %s", s.conn.name, err, again)
		}
		// The next request, on a new connection, is answered as usual.
		next := dialKept(t, srv.addr, s.conn.name+", sent again")
		next.send(t, keyedRequest("GET", "/executions?limit=1", ""))
		got, err := next.answered(t, 10*time.Second)
		if err != nil || got.code != http.StatusOK {
			t.Errorf("%s: the next request on a new connection was answered %d (%v), want 200: %s", s.conn.name, got.code, err, got.body)
		}
	}

	// Nothing of the stopped run end or upload was saved.
	if run, err := base.GetExecution(ctx, "run_end_stopped", devProjectID); err != nil || run.Status != events.StatusStarted {
		t.Errorf("the stopped run end left the run %v (error %v), want it still started", run, err)
	}
	if evts, err := base.ListEventsForExecution(ctx, "run_upload_stopped", devProjectID); err != nil || len(evts) != 0 {
		t.Errorf("the stopped upload left %d events saved (error %v), want none", len(evts), err)
	}
}
