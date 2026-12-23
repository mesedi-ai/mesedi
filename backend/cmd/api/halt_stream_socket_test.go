package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest"
	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/api"
	"mesedi/backend/internal/store"
)

// devKey is the public dev project's key, the one the README prints.
const devKey = "mesedi_sk_dev_local_only"

// realServer is this binary's own router and middleware chain
// (handler_chain.go, the functions main uses) around the real routes,
// listening on a real socket, with the public dev project signed up.
// st is the store the handlers use; a test may wrap it. configure, when
// not nil, sets the handlers up before the server takes a request.
type realServer struct {
	addr     string
	handlers *api.Handlers
}

func startRealServer(t *testing.T, st store.Store, configure func(*api.Handlers), forward ...string) *realServer {
	t.Helper()
	logger := quietDevLogger()
	if err := bootstrapDevProject(context.Background(), st, logger); err != nil {
		t.Fatal(err)
	}
	handlers := api.New(logger, st, "", api.StripeConfig{}, nil)
	if configure != nil {
		configure(handlers)
	}
	privateMux := http.NewServeMux()
	handlers.RegisterRoutes(privateMux)
	privateHandler := privateHandlerFor(st, logger, handlers, true, privateMux)
	mux := http.NewServeMux()
	for _, route := range forward {
		mux.Handle(route, privateHandler)
	}
	srv := &http.Server{Handler: rootHandlerFor(logger, mux), ReadHeaderTimeout: 5 * time.Second}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		<-served
		handlers.WaitRunChecks()
		handlers.DrainDispatches()
	})
	return &realServer{addr: ln.Addr().String(), handlers: handlers}
}

// The stop stream reaches a real client at once: the status line and
// headers within a second, a keepalive comment while nothing happens,
// and the stop when it is given. Through this binary's own chain, the
// stream once sent nothing at all until a stop arrived, because one of
// the chain's response wrappers swallowed every flush; a client could
// not tell an open stream from a dead connection, and proxies closed
// it. The handler's own tests, which do not build this chain, passed.
func TestTheHaltStreamSendsItsHeadersAndKeepalivesAtOnce(t *testing.T) {
	st := devTestStore(t)
	// The stream waits 15 s between keepalives; here a quarter second,
	// so the test sees several of them.
	srv := startRealServer(t, st, func(h *api.Handlers) { h.HaltStreamKeepalive = 250 * time.Millisecond },
		"GET /executions/{id}/halt-stream")

	conn, err := net.Dial("tcp", srv.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	began := time.Now()
	if _, err := fmt.Fprintf(conn, "GET /executions/run_socket/halt-stream HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nAccept: text/event-stream\r\n\r\n", devKey); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)

	// The status line and every header, within one second.
	_ = conn.SetReadDeadline(began.Add(time.Second))
	status, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("no status line within a second of the request: %v", err)
	}
	if !strings.HasPrefix(status, "HTTP/1.1 200") {
		t.Fatalf("the stream answered %q", strings.TrimSpace(status))
	}
	sawEventStream := false
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("the headers did not all arrive within a second: %v", err)
		}
		if strings.HasPrefix(strings.ToLower(line), "content-type: text/event-stream") {
			sawEventStream = true
		}
		if line == "\r\n" {
			break
		}
	}
	if !sawEventStream {
		t.Fatal("the stream's headers do not say text/event-stream")
	}

	// readUntil reads the stream until it holds want.
	var seen strings.Builder
	readUntil := func(want string, within time.Duration) {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(within))
		for !strings.Contains(seen.String(), want) {
			line, err := br.ReadString('\n')
			seen.WriteString(line)
			if err != nil {
				t.Fatalf("%q did not arrive within %v; the stream so far: %q (%v)", want, within, seen.String(), err)
			}
		}
	}
	readUntil(": subscribed execution=run_socket", time.Second)
	readUntil(": keepalive", 20*time.Second)
	// And a second one, so the stream keeps saying it is alive.
	seen.Reset()
	readUntil(": keepalive", 20*time.Second)

	if n := srv.handlers.HaltSubs.TriggerHalt(devProjectID, "run_socket", "stop now"); n != 1 {
		t.Fatalf("the stop reached %d streams, want 1", n)
	}
	readUntil("event: halt", 5*time.Second)
	readUntil(`"reason":"stop now"`, 5*time.Second)
}

// haltStreamEnd is what a stream at its lifetime cap sends last.
const haltStreamEnd = "event: stream-end\ndata: {\"reason\":\"max_lifetime\"}\n\n"

// openHaltStream asks this binary's own chain for a run's stop stream
// with the dev key and returns the open answer.
func openHaltStream(t *testing.T, srv *realServer, run string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, "http://"+srv.addr+"/executions/"+run+"/halt-stream", nil)
	req.Header.Set("Authorization", "Bearer "+devKey)
	req.Header.Set("Accept", "text/event-stream")
	client := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{DisableCompression: true, DisableKeepAlives: true}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("the stop stream did not answer: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the stop stream answered %d", resp.StatusCode)
	}
	return resp
}

// noStreamIsLeft fails unless the run's stream has left the registry
// within a few seconds of its end.
func noStreamIsLeft(t *testing.T, srv *realServer, run string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for srv.handlers.HaltSubs.TriggerHalt(devProjectID, run, "nobody is listening") != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the ended stream is still registered for stops")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A stream that reaches its lifetime cap says so before it closes: the
// last thing on the wire is the stream-end event, and the answer then
// ends cleanly. Every healthy run longer than the cap has its stream
// ended this way, and without the event a client could not tell that
// from a lost connection.
func TestTheHaltStreamSaysSoWhenItEndsAtItsLifetimeCap(t *testing.T) {
	st := devTestStore(t)
	// The cap is one hour; here 700 ms, with a keepalive every 200.
	const lifetime = 700 * time.Millisecond
	srv := startRealServer(t, st, func(h *api.Handlers) {
		h.HaltStreamKeepalive = 200 * time.Millisecond
		h.HaltSubs.StreamMaxLifetime = lifetime
	}, "GET /executions/{id}/halt-stream")

	began := time.Now()
	resp := openHaltStream(t, srv, "run_lifetime")
	// ReadAll returns without an error only when the answer ended
	// cleanly, so everything read was on the wire before the close.
	body, err := io.ReadAll(resp.Body)
	lasted := time.Since(began)
	if err != nil {
		t.Fatalf("the stream did not end cleanly at its cap: %v; read so far: %q", err, body)
	}
	got := string(body)
	if !strings.HasPrefix(got, ": subscribed execution=run_lifetime\n\n") {
		t.Fatalf("the stream began with %q", got)
	}
	if !strings.Contains(got, ": keepalive\n\n") {
		t.Fatalf("no keepalive before the cap: %q", got)
	}
	if !strings.HasSuffix(got, haltStreamEnd) {
		t.Fatalf("the stream closed at its cap without saying so; it sent %q", got)
	}
	if strings.Count(got, "event:") != 1 {
		t.Fatalf("the stream sent more than its one closing event: %q", got)
	}
	if lasted < lifetime {
		t.Fatalf("the stream ended after %v, before its cap of %v", lasted, lifetime)
	}
	noStreamIsLeft(t, srv, "run_lifetime")
}

// A stream that ends because a stop was given sends the stop and
// nothing about a planned end.
func TestTheHaltStreamDoesNotAnnounceAPlannedEndAfterAHalt(t *testing.T) {
	st := devTestStore(t)
	srv := startRealServer(t, st, func(h *api.Handlers) { h.HaltSubs.StreamMaxLifetime = 30 * time.Second },
		"GET /executions/{id}/halt-stream")
	resp := openHaltStream(t, srv, "run_halted")
	// The headers are on the wire a moment before the stream listens
	// for stops, so the stop is given until one stream takes it.
	deadline := time.Now().Add(5 * time.Second)
	for srv.handlers.HaltSubs.TriggerHalt(devProjectID, "run_halted", "stop now") != 1 {
		if time.Now().After(deadline) {
			t.Fatal("the stream never listened for stops")
		}
		time.Sleep(5 * time.Millisecond)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("the stream did not end cleanly after the stop: %v", err)
	}
	want := ": subscribed execution=run_halted\n\nevent: halt\ndata: {\"reason\":\"stop now\"}\n\n"
	if string(body) != want {
		t.Fatalf("the stream sent %q, want %q", body, want)
	}
}

// A client that leaves is told nothing more: the stream ends, well
// before its cap, without the stream-end event. The client here closes
// only its sending side, so anything the server still wrote would be
// read.
func TestTheHaltStreamDoesNotAnnounceAPlannedEndWhenTheClientLeaves(t *testing.T) {
	st := devTestStore(t)
	srv := startRealServer(t, st, func(h *api.Handlers) { h.HaltSubs.StreamMaxLifetime = 30 * time.Second },
		"GET /executions/{id}/halt-stream")

	conn, err := net.Dial("tcp", srv.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := fmt.Fprintf(conn, "GET /executions/run_left/halt-stream HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nAccept: text/event-stream\r\n\r\n", devKey); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	var seen strings.Builder
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for !strings.Contains(seen.String(), ": subscribed execution=run_left") {
		line, err := br.ReadString('\n')
		seen.WriteString(line)
		if err != nil {
			t.Fatalf("the stream never opened: %q (%v)", seen.String(), err)
		}
	}

	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	rest, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("the server did not end the stream within 5 s of the client leaving: %v; read %q", err, rest)
	}
	if strings.Contains(string(rest), "event:") {
		t.Fatalf("the server sent an event to a client that had left: %q", rest)
	}
	noStreamIsLeft(t, srv, "run_left")
}

// pageGate is a store that makes one page read of a run's reports wait.
type pageGate struct {
	store.Store
	mu     sync.Mutex
	reads  int
	holdAt int           // which page read waits, counted from 1
	held   chan struct{} // closed when that read is waiting
	open   chan struct{} // close to let it go on
}

func (g *pageGate) ListEventsForExecutionPage(ctx context.Context, executionID, projectID string, after store.EventPageCursor, limit int) ([]*events.Event, error) {
	g.mu.Lock()
	g.reads++
	wait := g.reads == g.holdAt
	g.mu.Unlock()
	if wait {
		close(g.held)
		select {
		case <-g.open:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return g.Store.ListEventsForExecutionPage(ctx, executionID, projectID, after, limit)
}

// A run's file is sent piece by piece through this binary's own chain:
// the first pieces are on the wire while the server is still reading
// later reports, and the whole file is the run. If a wrapper in the
// chain held the answer back, a large file would sit in the server's
// memory until its last report was read.
func TestTheRunExportReachesTheClientPieceByPiece(t *testing.T) {
	ctx := context.Background()
	base := devTestStore(t)
	gate := &pageGate{Store: base, holdAt: 4, held: make(chan struct{}), open: make(chan struct{})}
	srv := startRealServer(t, gate, nil, "GET /executions/{id}/export")
	opened := false
	defer func() {
		if !opened {
			close(gate.open)
		}
	}()

	// 200 reports of 3 KB: about 4 KB each in the file, so the three
	// pages read before the gate are several times the 64 KB the
	// handler writes at a time.
	const reports = 200
	if err := base.CreateExecution(ctx, &events.Execution{ExecutionID: "run_export", ProjectID: devProjectID,
		Status: events.StatusStarted, StartedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	var batch []events.Event
	for i := 1; i <= reports; i++ {
		payload, _ := json.Marshal(map[string]string{"content": strings.Repeat("x", 3000)})
		batch = append(batch, events.Event{EventID: fmt.Sprintf("evt_export_%03d", i), ExecutionID: "run_export",
			EventType: events.EventTypeLLMCall, Sequence: i, Timestamp: time.Now().UTC(), Payload: payload})
	}
	if err := base.SaveEvents(ctx, devProjectID, batch); err != nil {
		t.Fatal(err)
	}

	req, _ := http.NewRequest(http.MethodGet, "http://"+srv.addr+"/executions/run_export/export", nil)
	req.Header.Set("Authorization", "Bearer "+devKey)
	// The file's first pieces carry the status line, so it too must
	// arrive while the server is still reading: five seconds at most.
	client := &http.Client{Transport: &http.Transport{DisableCompression: true, ResponseHeaderTimeout: 5 * time.Second}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("no answer while the server was still reading the run: the file is held back: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("the export answered %d: %s", resp.StatusCode, b)
	}
	select {
	case <-gate.held:
	case <-time.After(10 * time.Second):
		t.Fatal("the export never reached its fourth page of reports")
	}
	// The server is now waiting on that page. The first 64 KB must
	// already be readable.
	first := make([]byte, 64<<10)
	got := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(resp.Body, first)
		got <- err
	}()
	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("reading the first 64 KB: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first 64 KB of the file did not arrive while the server was still reading the run: the answer is held back")
	}
	gate.mu.Lock()
	reads := gate.reads
	gate.mu.Unlock()
	if reads != gate.holdAt {
		t.Fatalf("the server had read %d pages, want it still waiting on page %d", reads, gate.holdAt)
	}
	close(gate.open)
	opened = true
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading the rest of the file: %v", err)
	}
	var file attest.RunExport
	if err := json.Unmarshal(append(first, rest...), &file); err != nil {
		t.Fatalf("the file does not parse: %v", err)
	}
	if file.ExecutionID != "run_export" || len(file.Events) != reports {
		t.Fatalf("the file holds run %q with %d reports, want run_export with %d", file.ExecutionID, len(file.Events), reports)
	}
	for i, e := range file.Events {
		if e.Sequence != i+1 {
			t.Fatalf("report %d of the file has sequence %d", i+1, e.Sequence)
		}
	}
}
