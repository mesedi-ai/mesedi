package api

// What the tests of the end-of-run checks share (run_checks_test.go,
// run_checks_pass_test.go, run_checks_lease_test.go): a store that can
// hold, fail and count the calls the checks make, and one project with
// one started run, on SQLite or, when MESEDI_TEST_POSTGRES_DSN is set,
// on Postgres.
//
// These tests do not wait a length of time for something to have
// happened. A set of checks is held at a gate until the test opens it,
// and the test waits for what it needs to be true before it goes on:
// that a run end was saved (waitSaves), that a caller is waiting on
// checks in its own process (waitCallers), that a caller or a worker
// is reading the run's saved state again and again (waitLooks). So a
// slow machine makes them slower, not wrong.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// hookStore is a store whose calls for one run a test can slow, fail
// and count. Everything else goes straight to the store beneath.
type hookStore struct {
	store.Store
	run string

	mu sync.Mutex
	// slow is how long the checks' first read (the run's models) takes;
	// it ends early, with the context's error, when the context ends.
	slow time.Duration
	// checks counts sets of checks started; atOnce is how many are in
	// their first read now, and mostAtOnce the most there ever were.
	checks, atOnce, mostAtOnce int
	// entered gets a value each time a set of checks reaches its first
	// read, so a test can act while the checks run.
	entered chan struct{}
	// saves counts SaveRunEnd calls.
	saves int
	// failGroup makes that many of the next crash or data-leakage
	// groupings fail; negative makes every one fail.
	failGroup  int
	groupCalls int
	// holdGet, when set, makes the next read of the run wait for it,
	// whatever happens to the request meanwhile; getHeld is closed when
	// that read is waiting, and getCut, when set, when the request that
	// read belongs to is cut off while it waits.
	holdGet chan struct{}
	getHeld chan struct{}
	getCut  chan struct{}
	// gate, when set, holds every set of checks at its first read until
	// it is closed or the checks' own time runs out.
	gate chan struct{}
	// marks records, in order, whether each finished mark applied.
	marks []bool
	// looks counts the reads of the run's saved checks state.
	looks int
	// beforeSave, when set, is called with the lease each save of a run
	// end asks for, before the save.
	beforeSave func(lease store.RunEndLease)
}

var errHookStore = errors.New("the test's store failed this call")

func (s *hookStore) ListModelsForExecution(ctx context.Context, executionID, projectID string) ([]string, error) {
	if executionID != s.run {
		return s.Store.ListModelsForExecution(ctx, executionID, projectID)
	}
	s.mu.Lock()
	s.checks++
	s.atOnce++
	if s.atOnce > s.mostAtOnce {
		s.mostAtOnce = s.atOnce
	}
	slow, gate := s.slow, s.gate
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.atOnce--
		s.mu.Unlock()
	}()
	select {
	case s.entered <- struct{}{}:
	default:
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if slow > 0 {
		t := time.NewTimer(slow)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.Store.ListModelsForExecution(ctx, executionID, projectID)
}

func (s *hookStore) failThisGroup() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.groupCalls++
	if s.failGroup == 0 {
		return false
	}
	if s.failGroup > 0 {
		s.failGroup--
	}
	return true
}

func (s *hookStore) GroupCrashedExecution(ctx context.Context, executionID, projectID, signature string) (bool, error) {
	if executionID == s.run && s.failThisGroup() {
		return false, errHookStore
	}
	return s.Store.GroupCrashedExecution(ctx, executionID, projectID, signature)
}

func (s *hookStore) GroupDataLeakage(ctx context.Context, executionID, projectID, signature string) (bool, error) {
	if executionID == s.run && s.failThisGroup() {
		return false, errHookStore
	}
	return s.Store.GroupDataLeakage(ctx, executionID, projectID, signature)
}

func (s *hookStore) GetRunChecks(ctx context.Context, executionID, projectID string) (store.RunChecks, error) {
	if executionID == s.run {
		s.mu.Lock()
		s.looks++
		s.mu.Unlock()
	}
	return s.Store.GetRunChecks(ctx, executionID, projectID)
}

func (s *hookStore) MarkRunChecksFinished(ctx context.Context, executionID, projectID, checksInput, save string, at time.Time) (bool, error) {
	applied, err := s.Store.MarkRunChecksFinished(ctx, executionID, projectID, checksInput, save, at)
	if executionID == s.run && err == nil {
		s.mu.Lock()
		s.marks = append(s.marks, applied)
		s.mu.Unlock()
	}
	return applied, err
}

func (s *hookStore) SaveRunEnd(ctx context.Context, exec *events.Execution, checksInput string, lease store.RunEndLease) (bool, error) {
	s.mu.Lock()
	before := s.beforeSave
	s.mu.Unlock()
	if before != nil {
		before(lease)
	}
	held, err := s.Store.SaveRunEnd(ctx, exec, checksInput, lease)
	// A save refused because another process holds the lease saved
	// nothing, so it is not counted.
	if !errors.Is(err, store.ErrRunChecksHeld) {
		s.mu.Lock()
		s.saves++
		s.mu.Unlock()
	}
	return held, err
}

func (s *hookStore) GetExecution(ctx context.Context, executionID, projectID string) (*events.Execution, error) {
	s.mu.Lock()
	hold, held, cut := s.holdGet, s.getHeld, s.getCut
	if executionID == s.run {
		s.holdGet, s.getHeld, s.getCut = nil, nil, nil
	} else {
		hold = nil
	}
	s.mu.Unlock()
	if hold != nil {
		close(held)
		select {
		case <-hold:
		case <-ctx.Done():
			if cut != nil {
				close(cut)
			}
			<-hold
		}
		ctx = context.WithoutCancel(ctx)
	}
	return s.Store.GetExecution(ctx, executionID, projectID)
}

func (s *hookStore) set(f func(s *hookStore)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

func (s *hookStore) counts() (checks, saves, mostAtOnce, groupCalls int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checks, s.saves, s.mostAtOnce, s.groupCalls
}

// runEndEnv is one project with one started run, a handler over a
// hookStore, and what the tests ask of them.
type runEndEnv struct {
	t *testing.T
	// raw is the database itself, for rewriting when a run's checks were
	// last started (stampAgo): the store takes no time from its caller.
	raw      *sql.DB
	base     store.Store
	st       *hookStore
	h        *Handlers
	logs     *lockedLog
	project  string
	run      string
	postgres bool
}

// runEndDatabases names the databases these tests run on.
func runEndDatabases() []string {
	if os.Getenv("MESEDI_TEST_POSTGRES_DSN") != "" {
		return []string{"sqlite", "postgres"}
	}
	return []string{"sqlite"}
}

func newRunEndEnv(t *testing.T, database string) *runEndEnv {
	t.Helper()
	ctx := context.Background()
	e := &runEndEnv{t: t, postgres: database == "postgres", logs: &lockedLog{}}
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	e.project, e.run = "proj_end_"+suffix, "exec_end_"+suffix
	if e.postgres {
		pg, err := store.OpenPostgres(os.Getenv("MESEDI_TEST_POSTGRES_DSN"), quietLogger())
		if err != nil {
			t.Fatal(err)
		}
		e.base = pg
		if e.raw, err = sql.Open("pgx", os.Getenv("MESEDI_TEST_POSTGRES_DSN")); err != nil {
			t.Fatal(err)
		}
	} else {
		// A file, so the test can reach the same database beside the
		// store. Each connection waits for the other's write to end.
		dsn := "file:" + filepath.Join(t.TempDir(), "end.db") + "?_pragma=busy_timeout(10000)&_pragma=synchronous(OFF)"
		sq, err := store.OpenSQLite(dsn, quietLogger())
		if err != nil {
			t.Fatal(err)
		}
		e.base = sq
		if e.raw, err = sql.Open("sqlite", dsn+"&_time_format=sqlite"); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.base.CreateProject(ctx, &store.Project{ProjectID: e.project, Name: "end", Tier: "hobby", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	e.addRun(e.run)
	e.st = &hookStore{Store: e.base, run: e.run, entered: make(chan struct{}, 64)}
	e.h = &Handlers{Logger: slog.New(slog.NewTextHandler(e.logs, nil)), Store: e.st, HaltSubs: NewHaltSubscribers()}
	// The checks outlive their request, and a finding can leave a
	// notification being sent: wait for both, then drop the project and
	// close the database.
	t.Cleanup(func() {
		e.waitChecks()
		e.h.DrainDispatches()
		_ = e.base.DeleteProject(context.Background(), e.project)
		_ = e.raw.Close()
		_ = e.base.Close()
	})
	return e
}

// stampAgo rewrites when the run's checks were last started to `ago`
// before now, by the clock the store stamps leases with: the
// database's on Postgres, this machine's on SQLite. It stands for that
// much time having passed since the stamp.
func (e *runEndEnv) stampAgo(ago time.Duration) { e.stampRunAgo(e.project, e.run, ago) }

func (e *runEndEnv) stampRunAgo(project, run string, ago time.Duration) {
	e.t.Helper()
	var res sql.Result
	var err error
	if e.postgres {
		res, err = e.raw.Exec(`UPDATE executions SET checks_attempted_at = now() - $1::bigint * interval '1 microsecond'
			WHERE execution_id = $2 AND project_id = $3`, ago.Microseconds(), run, project)
	} else {
		res, err = e.raw.Exec(`UPDATE executions SET checks_attempted_at = ? WHERE execution_id = ? AND project_id = ?`,
			time.Now().UTC().Add(-ago), run, project)
	}
	if err != nil {
		e.t.Fatalf("rewrite the stamp: %v", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		e.t.Fatalf("rewriting the stamp of %s changed %d rows", run, n)
	}
}

// leaveEnded saves the run's end as a process named holder did, and
// never checks it: the state a server that stopped right after the
// save leaves behind. The lease it asks for has no length, so the save
// takes it from whoever held it.
func (e *runEndEnv) leaveEnded(input, crashSignature, holder string) {
	e.t.Helper()
	ended := time.Now().UTC()
	if _, err := e.base.SaveRunEnd(context.Background(), &events.Execution{ExecutionID: e.run, ProjectID: e.project,
		Status: events.StatusCrashed, CrashSignature: crashSignature, EndedAt: &ended}, input, store.RunEndLease{Holder: holder}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *runEndEnv) addRun(id string) {
	e.t.Helper()
	if err := e.base.CreateExecution(context.Background(), &events.Execution{ExecutionID: id, ProjectID: e.project,
		Status: events.StatusStarted, StartedAt: time.Now().UTC().Add(-time.Minute)}); err != nil {
		e.t.Fatal(err)
	}
}

// otherProcess is a second server process of the same server: its own
// handler, and so its own registry and its own name as a lease holder,
// over the same store.
func (e *runEndEnv) otherProcess() *runEndEnv {
	e.t.Helper()
	o := *e
	o.h = &Handlers{Logger: e.h.Logger, Store: e.st, HaltSubs: NewHaltSubscribers()}
	o.h.runChecks.limit, o.h.runChecks.lease, o.h.runChecks.poll = e.h.runChecks.limit, e.h.runChecks.lease, e.h.runChecks.poll
	// Registered after the first process's cleanup, so it runs before
	// the database is closed.
	e.t.Cleanup(func() {
		o.waitChecks()
		o.h.DrainDispatches()
	})
	return &o
}

// marks is whether each finished mark for the run applied, in order.
func (e *runEndEnv) marks() []bool {
	e.st.mu.Lock()
	defer e.st.mu.Unlock()
	return append([]bool(nil), e.st.marks...)
}

// waitSaves waits until the run's end has been saved n times.
func (e *runEndEnv) waitSaves(n int) {
	e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, saves, _, _ := e.st.counts(); saves >= n {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("the run's end was never saved %d times", n)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// waitLooks waits until the run's saved checks state has been read n
// more times than it has been now. A caller that joined the checks of
// another process, and checks waiting for another process's lease, read
// it again and again, so a few more reads show them waiting.
func (e *runEndEnv) waitLooks(n int) {
	e.t.Helper()
	looks := func() int {
		e.st.mu.Lock()
		defer e.st.mu.Unlock()
		return e.st.looks
	}
	want := looks() + n
	deadline := time.Now().Add(20 * time.Second)
	for looks() < want {
		if time.Now().After(deadline) {
			e.t.Fatalf("the run's saved state was not read %d more times", n)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// callersWaiting counts the requests of this test binary that are
// waiting, in endRun, for a run's checks to end: the goroutines whose
// innermost frame is endRun, which waits nowhere else. The tests of
// this package run one at a time, so they are this test's.
func callersWaiting() int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	waiting := 0
	for _, g := range strings.Split(string(buf), "\n\n") {
		lines := strings.SplitN(g, "\n", 3)
		if len(lines) >= 2 && strings.Contains(lines[0], "[select") && strings.Contains(lines[1], ".(*Handlers).endRun(") {
			waiting++
		}
	}
	return waiting
}

// waitCallers waits until n requests are waiting for a run's checks to
// end.
func (e *runEndEnv) waitCallers(n int) {
	e.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for callersWaiting() < n {
		if time.Now().After(deadline) {
			e.t.Fatalf("%d requests are waiting for the run's checks, want %d", callersWaiting(), n)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// holdChecks makes every set of checks of the run wait at its first
// read until the returned function is called. Call it again to hold
// the sets that start after that. A test defers the function, so a
// test that fails part way lets the checks go before its cleanups wait
// for them.
func (e *runEndEnv) holdChecks() (open func()) {
	gate := make(chan struct{})
	var once sync.Once
	e.st.set(func(s *hookStore) { s.gate = gate })
	return func() { once.Do(func() { close(gate) }) }
}

// waitChecks waits until no checks run in this handler.
func (e *runEndEnv) waitChecks() {
	e.t.Helper()
	done := make(chan struct{})
	go func() {
		e.h.WaitRunChecks()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		e.t.Fatal("the checks never ended")
	}
}

// waitEntered waits until a set of checks reaches its first read.
func (e *runEndEnv) waitEntered() {
	e.t.Helper()
	select {
	case <-e.st.entered:
	case <-time.After(10 * time.Second):
		e.t.Fatal("the checks never started")
	}
}

const crashedEnd = `{"status":"crashed","crash_signature":"sig-end","crash_type":"ValueError","duration_ms":1200}`

// end sends a run end straight to the handler and returns its answer.
// Pairs of header name and value may follow the body.
func (e *runEndEnv) end(body string, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPatch, "/executions/"+e.run, strings.NewReader(body))
	req.SetPathValue("id", e.run)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	req = req.WithContext(withProjectID(req.Context(), e.project))
	rec := httptest.NewRecorder()
	e.h.HandleUpdateExecution(rec, req)
	return rec
}

// endAnswer is the answer to a run end.
type endAnswer struct {
	OK             bool   `json:"ok"`
	Status         string `json:"status"`
	ChecksFinished *bool  `json:"checks_finished"`
}

func readEndAnswer(t *testing.T, code int, body []byte) endAnswer {
	t.Helper()
	if code != http.StatusOK {
		t.Fatalf("the run end was answered %d: %s", code, body)
	}
	var a endAnswer
	if err := json.Unmarshal(body, &a); err != nil || !a.OK || a.ChecksFinished == nil {
		t.Fatalf("the answer %s does not say whether the checks finished (%v)", body, err)
	}
	return a
}

func (e *runEndEnv) mustEnd(body string, header ...string) bool {
	e.t.Helper()
	rec := e.end(body, header...)
	return *readEndAnswer(e.t, rec.Code, rec.Body.Bytes()).ChecksFinished
}

func (e *runEndEnv) groups(class string) int {
	e.t.Helper()
	groups, err := e.base.ListFailureGroups(context.Background(), e.project, store.ListFailureGroupsOpts{Limit: 50, IncludeResolved: true})
	if err != nil {
		e.t.Fatal(err)
	}
	n := 0
	for _, g := range groups {
		if g.FailureClass == class {
			n++
		}
	}
	return n
}

func (e *runEndEnv) state() store.RunChecks {
	e.t.Helper()
	state, err := e.base.GetRunChecks(context.Background(), e.run, e.project)
	if err != nil {
		e.t.Fatal(err)
	}
	return state
}

// detail is what GET /executions/{id} says about the run's checks.
func (e *runEndEnv) detail() RunChecksView {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/executions/"+e.run, nil)
	req.SetPathValue("id", e.run)
	rec := httptest.NewRecorder()
	e.h.HandleGetExecution(rec, req.WithContext(withProjectID(req.Context(), e.project)))
	var out struct {
		Checks *RunChecksView `json:"checks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK || out.Checks == nil {
		e.t.Fatalf("the run's detail (%d) does not report its checks: %s", rec.Code, rec.Body.String())
	}
	return *out.Checks
}

// status is what GET /v1/detector-status says about the project's runs
// awaiting their checks.
func (e *runEndEnv) status() RunChecksStatus {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/detector-status", nil)
	rec := httptest.NewRecorder()
	e.h.HandleGetDetectorStatus(rec, req.WithContext(withProjectID(req.Context(), e.project)))
	var out DetectorStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK || out.Error != "" {
		e.t.Fatalf("detector status (%d): %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"run_checks":{"waiting":`) {
		e.t.Fatalf("detector status does not report runs awaiting their checks: %s", rec.Body.String())
	}
	return out.RunChecks
}

// pass runs the background pass over this run with no lease to wait
// for. On SQLite, where the database is this test's alone, it is a
// whole pass; on Postgres, which other tests share, it takes this run
// only, so no other test's run is checked from here.
func (e *runEndEnv) pass() runChecksOutcome {
	e.t.Helper()
	s := &RunChecksScheduler{Store: e.st, Handlers: e.h, Logger: e.h.Logger, Lease: time.Nanosecond}
	ctx := context.Background()
	if e.postgres {
		return s.checkOne(ctx, store.RunChecksRef{ProjectID: e.project, ExecutionID: e.run})
	}
	before := e.state()
	if !s.Pass(ctx) {
		e.t.Fatal("a pass the database let through reported that the database failed it")
	}
	after := e.state()
	switch {
	case !after.FinishedAt.IsZero() && before.FinishedAt.IsZero():
		if s.left(e.project) {
			e.t.Fatal("a pass that finished a project's run left the project alone as if its checks had failed")
		}
		return runChecksDone
	case after.Attempts > before.Attempts:
		if after.Attempts != before.Attempts+1 {
			e.t.Fatalf("one pass started the failing run's checks %d times", after.Attempts-before.Attempts)
		}
		if !s.left(e.project) {
			e.t.Fatal("a pass whose run failed its checks did not leave the run's project alone for a while")
		}
		return runChecksFailed
	}
	return runChecksSkipped
}

// serve puts the handler behind a real server, signed in as the
// project, with the request's memory account as in production.
func (e *runEndEnv) serve() *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("PATCH /executions/{id}", e.h.HandleUpdateExecution)
	srv := httptest.NewServer(signedInChain(e.project, mux))
	e.t.Cleanup(srv.Close)
	return srv
}
