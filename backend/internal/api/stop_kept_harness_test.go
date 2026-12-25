package api

// What the tests of a kept stop share (stop_kept_test.go and the files
// beside it): one project with one started run on a database that two
// independent sets of handlers open, each with its own store and its
// own registry of open stop streams, as two server processes have. On
// SQLite the database is one file opened twice; when
// MESEDI_TEST_POSTGRES_DSN is set the tests also run on Postgres, each
// set of handlers with its own connections.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// stopDatabases names the databases these tests run on.
func stopDatabases() []string {
	if os.Getenv("MESEDI_TEST_POSTGRES_DSN") != "" {
		return []string{"sqlite", "postgres"}
	}
	return []string{"sqlite"}
}

// stopProcess stands for one server process: its own store, its own
// handlers with their own registry of open streams, and a server that
// takes the caller's project from a test header.
type stopProcess struct {
	st   store.Store
	h    *Handlers
	srv  *httptest.Server
	logs *lockedLog
}

// stopEnv is one project with one started run and two server processes
// on its database.
type stopEnv struct {
	t        *testing.T
	a, b     *stopProcess
	project  string
	run      string
	postgres bool
}

func newStopEnv(t *testing.T, database string) *stopEnv {
	t.Helper()
	e := &stopEnv{t: t, postgres: database == "postgres"}
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	e.project, e.run = "proj_stop_"+suffix, "exec_stop_"+suffix
	var stA, stB store.Store
	if e.postgres {
		for _, st := range []*store.Store{&stA, &stB} {
			pg, err := store.OpenPostgres(os.Getenv("MESEDI_TEST_POSTGRES_DSN"), quietLogger())
			if err != nil {
				t.Fatal(err)
			}
			*st = pg
		}
	} else {
		// One file opened twice, as two processes on one machine open
		// it. Each connection waits for the other's write to end.
		dsn := "file:" + filepath.Join(t.TempDir(), "stop.db") + "?_pragma=busy_timeout(10000)&_pragma=synchronous(OFF)"
		for _, st := range []*store.Store{&stA, &stB} {
			sq, err := store.OpenSQLite(dsn, quietLogger())
			if err != nil {
				t.Fatal(err)
			}
			*st = sq
		}
	}
	if err := stA.CreateProject(context.Background(), &store.Project{ProjectID: e.project, Name: "stop", Tier: "hobby", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	e.addRun(stA, e.run, events.StatusStarted)
	e.a, e.b = newStopProcess(stA), newStopProcess(stB)
	// The streams end with their servers; the end-of-run checks and
	// their notifications outlive the request that started them. All of
	// it is over before the project is dropped and the database closed.
	t.Cleanup(func() {
		for _, p := range []*stopProcess{e.a, e.b} {
			p.srv.Close()
			p.h.WaitRunChecks()
			p.h.DrainDispatches()
		}
		_ = stA.DeleteProject(context.Background(), e.project)
		_ = stA.Close()
		_ = stB.Close()
	})
	return e
}

// newStopProcess is one server process on st. Its streams read their
// run's kept stop every 20 ms, where a server waits 5 s, so a test of a
// stop that crosses processes does not wait that long.
func newStopProcess(st store.Store) *stopProcess {
	p := &stopProcess{st: st, logs: &lockedLog{}}
	p.h = &Handlers{Logger: slog.New(slog.NewTextHandler(p.logs, nil)), Store: st, HaltSubs: NewHaltSubscribers(),
		HaltStopCheckEvery: 20 * time.Millisecond}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /executions/{id}/halt-stream", p.h.HandleHaltStream)
	mux.HandleFunc("POST /executions/{id}/halt", p.h.HandleTriggerHalt)
	mux.HandleFunc("GET /executions/{id}", p.h.HandleGetExecution)
	mux.HandleFunc("PATCH /executions/{id}", p.h.HandleUpdateExecution)
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(context.WithValue(r.Context(), ctxKeyProjectID, r.Header.Get("X-Test-Project")))
		mux.ServeHTTP(w, r)
	}))
	return p
}

func (e *stopEnv) addRun(st store.Store, id string, status events.ExecutionStatus) {
	e.t.Helper()
	if err := st.CreateExecution(context.Background(), &events.Execution{ExecutionID: id, ProjectID: e.project,
		Status: status, StartedAt: time.Now().UTC()}); err != nil {
		e.t.Fatal(err)
	}
}

// send makes one request of a process as the project and returns the
// status and the decoded body.
func (e *stopEnv) send(p *stopProcess, project, method, path, body string) (int, map[string]any) {
	e.t.Helper()
	req, err := http.NewRequest(method, p.srv.URL+path, strings.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("X-Test-Project", project)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.srv.Client().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			e.t.Fatalf("%s %s answered %d with a body that is not JSON: %q", method, path, resp.StatusCode, raw)
		}
	}
	return resp.StatusCode, out
}

// stop sends a stop for the env's run to a process.
func (e *stopEnv) stop(p *stopProcess, reason string) (int, map[string]any) {
	e.t.Helper()
	body, _ := json.Marshal(map[string]string{"reason": reason})
	return e.send(p, e.project, http.MethodPost, "/executions/"+e.run+"/halt", string(body))
}

// endRun ends the env's run through a process, as the agent's SDK does.
func (e *stopEnv) endRun(p *stopProcess, status string) {
	e.t.Helper()
	if code, body := e.send(p, e.project, http.MethodPatch, "/executions/"+e.run, `{"status":"`+status+`"}`); code != http.StatusOK {
		e.t.Fatalf("ending the run: %d %v", code, body)
	}
}

// stopListener is one open stop stream, read line by line.
type stopListener struct {
	t     *testing.T
	first string
	lines chan string
	body  io.Closer
}

// listen opens a stop stream for a run on a process and reads its first
// line.
func (e *stopEnv) listen(p *stopProcess, run string) *stopListener {
	e.t.Helper()
	req, err := http.NewRequest(http.MethodGet, p.srv.URL+"/executions/"+run+"/halt-stream", nil)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("X-Test-Project", e.project)
	resp, err := p.srv.Client().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("the stream answered %d", resp.StatusCode)
	}
	l := &stopListener{t: e.t, lines: make(chan string, 64), body: resp.Body}
	e.t.Cleanup(l.leave)
	sc := bufio.NewScanner(resp.Body)
	if sc.Scan() {
		l.first = sc.Text()
	}
	go func() {
		defer close(l.lines)
		for sc.Scan() {
			l.lines <- sc.Text()
		}
	}()
	return l
}

// leave closes the listener's connection.
func (l *stopListener) leave() { _ = l.body.Close() }

// next returns the stream's next line that is not empty, or "" with
// false when the stream ended or nothing came within the wait.
func (l *stopListener) next(wait time.Duration) (string, bool) {
	deadline := time.After(wait)
	for {
		select {
		case line, open := <-l.lines:
			if !open {
				return "", false
			}
			if line != "" {
				return line, true
			}
		case <-deadline:
			return "", false
		}
	}
}

// stopReason waits for a stop on the stream and returns its reason;
// false when none came within the wait. Keepalive lines are passed
// over.
func (l *stopListener) stopReason(wait time.Duration) (string, bool) {
	l.t.Helper()
	deadline := time.Now().Add(wait)
	for {
		line, ok := l.next(time.Until(deadline))
		if !ok {
			return "", false
		}
		if line != "event: halt" {
			continue
		}
		data, ok := l.next(time.Until(deadline))
		if !ok || !strings.HasPrefix(data, "data: ") {
			l.t.Fatalf("after the halt event the stream sent %q", data)
		}
		var payload struct {
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(data, "data: ")), &payload); err != nil {
			l.t.Fatalf("the halt event's data is %q: %v", data, err)
		}
		return payload.Reason, true
	}
}

// ended waits until the stream has ended, which is after the handler
// recorded what it sent, and reports whether it did within the wait.
func (l *stopListener) ended(wait time.Duration) bool {
	deadline := time.After(wait)
	for {
		select {
		case _, open := <-l.lines:
			if !open {
				return true
			}
		case <-deadline:
			return false
		}
	}
}

// stopOnRecord returns the "stop" member of the run's record as a
// process gives it, and whether the record has one.
func (e *stopEnv) stopOnRecord(p *stopProcess, run string) (map[string]any, bool) {
	e.t.Helper()
	code, body := e.send(p, e.project, http.MethodGet, "/executions/"+run, "")
	if code != http.StatusOK {
		e.t.Fatalf("the run's record: %d %v", code, body)
	}
	stop, ok := body["stop"].(map[string]any)
	return stop, ok
}

// recordTime reads one time of the run record's stop member.
func recordTime(t *testing.T, stop map[string]any, field string) time.Time {
	t.Helper()
	text, _ := stop[field].(string)
	at, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		t.Fatalf("the record's %s is %v: %v", field, stop[field], err)
	}
	return at
}
