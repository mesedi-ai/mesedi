package api

// Checks owed for content that reaches a run after it ended
// (run_checks_content.go): a run saved already ended, and an event
// saved to an ended run, are checked by the background pass.

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// leakedKeyEvent is a tool call whose result holds a key of the shape
// AWS gives out. The key is put together here so this file holds none.
func leakedKeyEvent(run, id string, seq int) string {
	key := "AKIA" + "IOSFODNN7EXAMPL3"
	return `[{"event_id":"` + id + `","execution_id":"` + run + `","event_type":"tool_call","sequence":` +
		string(rune('0'+seq)) + `,"timestamp":"2026-12-23T10:00:00Z","payload":{"tool_name":"read_file","arguments":{"path":"cfg"},` +
		`"result":"aws_access_key_id = ` + key + `","status":"ok"}}]`
}

// newContentEnv makes a runEndEnv whose handler removes and reports
// secrets, as a server does.
func newContentEnv(t *testing.T, database string) *runEndEnv {
	t.Helper()
	e := newRunEndEnv(t, database)
	e.h.DLPScanner = mustScanner(t)
	// No quiet time to wait for, unless a test sets one.
	e.h.runChecks.quiet = time.Nanosecond
	return e
}

// plainEvent is a tool call that holds nothing any check finds.
func plainEvent(run, id string, seq int) string {
	return `[{"event_id":"` + id + `","execution_id":"` + run + `","event_type":"tool_call","sequence":` +
		string(rune('0'+seq)) + `,"timestamp":"2026-12-23T10:00:00Z","payload":{"tool_name":"read_file","status":"ok"}}]`
}

// contentAgo rewrites when content last reached the run to `ago` before
// now, by the clock the store stamps it with: the database's on
// Postgres, this machine's on SQLite. It stands for that much time
// having passed since the content came.
func (e *runEndEnv) contentAgo(project, run string, ago time.Duration) {
	e.t.Helper()
	var res sql.Result
	var err error
	if e.postgres {
		res, err = e.raw.Exec(`UPDATE executions SET checks_content_at = now() - $1::bigint * interval '1 microsecond'
			WHERE execution_id = $2 AND project_id = $3 AND checks_content_at IS NOT NULL`, ago.Microseconds(), run, project)
	} else {
		res, err = e.raw.Exec(`UPDATE executions SET checks_content_at = ? WHERE execution_id = ? AND project_id = ? AND checks_content_at IS NOT NULL`,
			time.Now().UTC().Add(-ago), run, project)
	}
	if err != nil {
		e.t.Fatalf("rewrite when the content came: %v", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		e.t.Fatalf("rewriting when the content of %s came changed %d rows", run, n)
	}
}

// use makes run the run this environment's helpers and hooks speak of.
func (e *runEndEnv) use(run string) { e.run, e.st.run = run, run }

// saveEnded sends a run record that is already ended, as the handler
// receives it, and makes it this environment's run.
func (e *runEndEnv) saveEnded(run, more string) {
	e.t.Helper()
	e.use(run)
	e.mustSend(e.h.HandleCreateExecution, http.MethodPost, "/executions",
		`{"execution_id":"`+run+`"`+more+`,"started_at":"2026-12-23T10:00:00Z","ended_at":"2026-12-23T10:00:01Z"}`)
}

const (
	endedCompleted = `,"status":"completed"`
	endedCrashed   = `,"status":"crashed","crash_signature":"sig-saved-ended"`
)

// checkOne gives the run one turn of a pass with the real lease, as
// this environment's server process.
func (e *runEndEnv) checkOne() runChecksOutcome {
	s := &RunChecksScheduler{Store: e.st, Handlers: e.h, Logger: e.h.Logger}
	return s.checkOne(context.Background(), store.RunChecksRef{ProjectID: e.project, ExecutionID: e.run})
}

// send gives one request to a handler, as the project.
func (e *runEndEnv) send(handle http.HandlerFunc, method, path, body string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	handle(rec, req.WithContext(withProjectID(req.Context(), e.project)))
	return rec
}

// mustSend is send for a request that must be answered 200.
func (e *runEndEnv) mustSend(handle http.HandlerFunc, method, path, body string) string {
	e.t.Helper()
	rec := e.send(handle, method, path, body)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("%s %s was answered %d: %s", method, path, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// A run record saved already ended, followed by an event that holds a
// leaked key, the way a tool that saves each call as one finished run
// sends them, ends with its data leakage group. The run awaits its
// checks from the record alone, before any event reaches it.
func TestARunSavedAlreadyEndedIsCheckedWithItsEvent(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newContentEnv(t, database)
			run := e.run + "_tool"
			e.saveEnded(run, endedCompleted)
			if v := e.detail(); v.Finished || !v.Waiting || v.Stopped {
				t.Fatalf("after the record alone the run's detail says %+v, want waiting", v)
			}
			e.mustSend(e.h.HandleIngestEvents, http.MethodPost, "/events", leakedKeyEvent(run, run+"_leak", 1))
			if out := e.pass(); out != runChecksDone {
				t.Fatalf("the pass ended with %d, want the run checked", out)
			}
			if n := e.groups(store.FailureClassDataLeakage); n != 1 {
				t.Fatalf("%d data leakage groups, want 1", n)
			}
			if v := e.detail(); !v.Finished || v.Waiting || v.Stopped {
				t.Errorf("the run's detail says %+v, want finished", v)
			}
		})
	}
}

// A run record saved as crashed, with a crash signature, ends with its
// crash group.
func TestARunSavedAsCrashedIsChecked(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newContentEnv(t, database)
			run := e.run + "_crashed"
			e.saveEnded(run, `,"status":"crashed","crash_signature":"ValueError: boom at tool.py:12"`)
			if out := e.pass(); out != runChecksDone {
				t.Fatalf("the pass ended with %d, want the run checked", out)
			}
			if n := e.groups(store.FailureClassCrashes); n != 1 {
				t.Fatalf("%d crash groups, want 1", n)
			}
		})
	}
}

// A run is started and ended, and its checks finish. An event that
// holds a leaked key arrives afterwards: the run ends with its data
// leakage group all the same.
func TestAnEventSavedAfterARunEndedIsChecked(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newContentEnv(t, database)
			if !e.mustEnd(`{"status":"completed"}`) {
				t.Fatal("the run end's own checks did not finish")
			}
			if n := e.groups(store.FailureClassDataLeakage); n != 0 {
				t.Fatalf("%d data leakage groups before any leak was sent", n)
			}
			e.mustSend(e.h.HandleIngestEvents, http.MethodPost, "/events", leakedKeyEvent(e.run, e.run+"_late", 1))
			if out := e.pass(); out != runChecksDone {
				t.Fatalf("the pass ended with %d, want the run checked", out)
			}
			if n := e.groups(store.FailureClassDataLeakage); n != 1 {
				t.Fatalf("%d data leakage groups, want 1", n)
			}
		})
	}
}

// A run record and the event sent right after it are checked together,
// once. The pass leaves the run alone until it has received nothing for
// the quiet time, counted from the last of them, and until then the
// run's detail, the detector status and the run's export file say its
// checks are waiting.
func TestARunSavedEndedWaitsForItsQuietTimeAndIsCheckedOnce(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newContentEnv(t, database)
			e.h.runChecks.quiet = 0 // the quiet time a server has
			run := e.run + "_tool"
			e.saveEnded(run, endedCompleted)
			// The record came long ago, the event just now: the quiet
			// time is counted from the event.
			e.contentAgo(e.project, run, time.Hour)
			e.mustSend(e.h.HandleIngestEvents, http.MethodPost, "/events", leakedKeyEvent(run, run+"_leak", 1))
			waiting := func(when string) {
				t.Helper()
				if out := e.pass(); out != runChecksSkipped {
					t.Fatalf("%s: the pass ended with %d, want the run left alone", when, out)
				}
				if checks, _, _, _ := e.st.counts(); checks != 0 {
					t.Fatalf("%s: the run's checks were started", when)
				}
				if v := e.detail(); v.Finished || !v.Waiting || v.Stopped || v.FinishedAt != nil {
					t.Fatalf("%s: the run's detail says %+v, want waiting", when, v)
				}
				if n := e.status(); n.Waiting != 1 || n.Stopped != 0 {
					t.Fatalf("%s: the detector status counts %+v, want one run waiting", when, n)
				}
				file := e.export(run)
				_, plain := asRunExport(t, file.Body.Bytes())
				if want := withChecksMember(plain, true, false); file.Code != http.StatusOK || !bytes.Equal(file.Body.Bytes(), want) {
					t.Fatalf("%s: the run's file (%d):\n got %s\nwant %s", when, file.Code, file.Body.Bytes(), want)
				}
			}
			waiting("right after the event")
			e.contentAgo(e.project, run, runChecksQuiet-3*time.Second)
			waiting("three seconds before the quiet time is over")

			e.contentAgo(e.project, run, runChecksQuiet+time.Second)
			if out := e.pass(); out != runChecksDone {
				t.Fatalf("after the quiet time the pass ended with %d, want the run checked", out)
			}
			if n := e.groups(store.FailureClassDataLeakage); n != 1 {
				t.Fatalf("%d data leakage groups, want 1", n)
			}
			if v := e.detail(); !v.Finished || v.Waiting || v.Stopped {
				t.Fatalf("the run's detail says %+v after its checks, want finished", v)
			}
			if n := e.status(); n.Waiting != 0 || n.Stopped != 0 {
				t.Fatalf("the detector status counts %+v after the checks, want none", n)
			}
			file := e.export(run)
			if _, plain := asRunExport(t, file.Body.Bytes()); file.Code != http.StatusOK || !bytes.Equal(file.Body.Bytes(), plain) {
				t.Fatalf("the file of the checked run (%d) is not the plain encoding: %s", file.Code, file.Body.Bytes())
			}
			if out := e.pass(); out != runChecksSkipped {
				t.Fatalf("a further pass ended with %d, want nothing to do", out)
			}
			if checks, _, _, _ := e.st.counts(); checks != 1 {
				t.Fatalf("the record and its event were checked %d times, want once", checks)
			}
		})
	}
}

// An event is saved to a run while the checks its run end started are
// running. Those checks may not have read it, so they do not mark the
// run as checked: the caller is told the checks did not finish, the run
// shows as waiting, and the pass runs the checks again.
func TestAnEventSavedWhileTheChecksRunIsCheckedByAnotherSet(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newContentEnv(t, database)
			open := e.holdChecks()
			defer open()
			answered := make(chan *httptest.ResponseRecorder, 1)
			go func() { answered <- e.end(`{"status":"completed"}`) }()
			e.waitEntered()
			e.mustSend(e.h.HandleIngestEvents, http.MethodPost, "/events", leakedKeyEvent(e.run, e.run+"_late", 1))
			open()
			rec := <-answered
			if *readEndAnswer(t, rec.Code, rec.Body.Bytes()).ChecksFinished {
				t.Fatal("the caller was told the checks finished though an event was saved while they ran")
			}
			e.waitChecks()
			got := e.state()
			if got.Input == "" || !got.FinishedAt.IsZero() || got.ContentAt.IsZero() || got.Holder != "" || got.Attempts != 0 {
				t.Fatalf("after the checks the event overtook: %+v, want the run awaiting its checks, held by no process", got)
			}
			if v := e.detail(); v.Finished || !v.Waiting {
				t.Fatalf("the run's detail says %+v, want waiting", v)
			}
			if out := e.checkOne(); out != runChecksDone {
				t.Fatalf("the pass ended with %d, want the run checked", out)
			}
			if n := e.groups(store.FailureClassDataLeakage); n != 1 {
				t.Fatalf("%d data leakage groups, want 1", n)
			}
			if v := e.detail(); !v.Finished || v.Waiting {
				t.Fatalf("the run's detail says %+v after the second set, want finished", v)
			}
		})
	}
}

// The same, with the checks under way being the pass's own: the turn
// is not a failed one, so the pass does not leave the run's project
// alone for it, and the next look checks the run.
func TestAnEventSavedDuringThePassesChecksIsNotAFailedTurn(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newContentEnv(t, database)
			run := e.run + "_tool"
			e.saveEnded(run, endedCrashed)
			open := e.holdChecks()
			defer open()
			turn := make(chan runChecksOutcome, 1)
			go func() { turn <- e.checkOne() }()
			e.waitEntered()
			e.mustSend(e.h.HandleIngestEvents, http.MethodPost, "/events", leakedKeyEvent(run, run+"_late", 1))
			open()
			if out := <-turn; out != runChecksSkipped {
				t.Fatalf("the turn the event overtook ended with %d, want it passed over, not failed", out)
			}
			if got := e.state(); got.Input == "" || !got.FinishedAt.IsZero() || got.Holder != "" || got.Attempts != 0 {
				t.Fatalf("after the overtaken turn: %+v, want the run awaiting its checks, never started since the event", got)
			}
			if out := e.checkOne(); out != runChecksDone {
				t.Fatalf("the next turn ended with %d, want the run checked", out)
			}
			if crashes, leaks := e.groups(store.FailureClassCrashes), e.groups(store.FailureClassDataLeakage); crashes != 1 || leaks != 1 {
				t.Fatalf("%d crash groups and %d data leakage groups, want 1 and 1", crashes, leaks)
			}
		})
	}
}

// Only content that is saved owes checks. An event saved to a run that
// is still open owes none; an upload whose events were all saved
// before saves nothing and owes none; and a run record sent again
// changes nothing of what its first save owes.
func TestOnlyContentSavedToAnEndedRunOwesChecks(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newContentEnv(t, database)
			event := plainEvent(e.run, e.run+"_e1", 1)
			e.mustSend(e.h.HandleIngestEvents, http.MethodPost, "/events", event)
			if got := e.state(); got.Input != "" || !got.ContentAt.IsZero() {
				t.Fatalf("an event saved to an open run left %+v, want nothing owed", got)
			}
			if !e.mustEnd(`{"status":"completed"}`) {
				t.Fatal("the run end's own checks did not finish")
			}
			checked := e.state()
			e.mustSend(e.h.HandleIngestEvents, http.MethodPost, "/events", event)
			if got := e.state(); got.Input != "" || !got.FinishedAt.Equal(checked.FinishedAt) || !got.ContentAt.IsZero() {
				t.Fatalf("an upload that saved nothing left %+v, want the run still checked", got)
			}
			if v := e.detail(); !v.Finished || v.Waiting {
				t.Fatalf("the run's detail says %+v after an upload that saved nothing, want finished", v)
			}
			if strings.Contains(e.logs.String(), "their end-of-run checks will run again") {
				t.Error("the log says checks will run again for an upload that saved nothing")
			}

			run := e.run + "_tool"
			record := `{"execution_id":"` + run + `","status":"completed","started_at":"2026-12-23T10:00:00Z","ended_at":"2026-12-23T10:00:01Z"}`
			e.use(run)
			e.mustSend(e.h.HandleCreateExecution, http.MethodPost, "/executions", record)
			first := e.state()
			if first.Input == "" || first.ContentAt.IsZero() || first.Attempts != 0 || first.Holder != "" || !first.FinishedAt.IsZero() {
				t.Fatalf("a run saved already ended holds %+v, want its checks owed and never started", first)
			}
			e.mustSend(e.h.HandleCreateExecution, http.MethodPost, "/executions", record)
			if got := e.state(); got.Input != first.Input || !got.ContentAt.Equal(first.ContentAt) {
				t.Fatalf("the record sent again changed what is owed: %+v, was %+v", got, first)
			}
			if out := e.pass(); out != runChecksDone {
				t.Fatalf("the pass ended with %d, want the run checked", out)
			}
			e.mustSend(e.h.HandleCreateExecution, http.MethodPost, "/executions", record)
			if got := e.state(); got.Input != "" || got.FinishedAt.IsZero() {
				t.Fatalf("the record sent again after its checks left %+v, want the run still checked", got)
			}
		})
	}
}

// An event that arrives long after a run ended is checked with what the
// run's end sent, which the run's row does not hold: here a crash type
// the project allows is still not grouped, and the leaked key the late
// event holds is.
func TestALateEventIsCheckedWithWhatTheRunEndSent(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newContentEnv(t, database)
			if err := e.base.CreateProjectAllowlistEntry(context.Background(), &store.AllowlistEntry{AllowlistID: "al_" + e.run, ProjectID: e.project,
				Detector: "crashes", AllowlistKey: "ValueError", Reason: "known", CreatedBy: "test"}); err != nil {
				t.Fatal(err)
			}
			if !e.mustEnd(crashedEnd) {
				t.Fatal("the run end's own checks did not finish")
			}
			if n := e.groups(store.FailureClassCrashes); n != 0 {
				t.Fatalf("%d crash groups for a crash type the project allows", n)
			}
			// Hours pass; the lease and the first checks are long over.
			e.stampAgo(5 * time.Hour)
			e.mustSend(e.h.HandleIngestEvents, http.MethodPost, "/events", leakedKeyEvent(e.run, e.run+"_late", 1))
			if got := e.state(); !strings.Contains(got.Input, `"crash_type":"ValueError"`) || strings.Contains(got.Input, "no_run_end") {
				t.Fatalf("the late event left the input %s, want what the run end sent", got.Input)
			}
			if out := e.pass(); out != runChecksDone {
				t.Fatalf("the pass ended with %d, want the run checked", out)
			}
			if crashes, leaks := e.groups(store.FailureClassCrashes), e.groups(store.FailureClassDataLeakage); crashes != 0 || leaks != 1 {
				t.Fatalf("%d crash groups and %d data leakage groups, want 0 and 1", crashes, leaks)
			}
			// A second late event, after those checks: the same again.
			e.mustSend(e.h.HandleIngestEvents, http.MethodPost, "/events", plainEvent(e.run, e.run+"_later", 2))
			if out := e.pass(); out != runChecksDone {
				t.Fatalf("the pass after the second late event ended with %d, want the run checked", out)
			}
			if crashes := e.groups(store.FailureClassCrashes); crashes != 0 {
				t.Fatalf("%d crash groups after the second late event, want 0", crashes)
			}
		})
	}
}

// endedWithNoRecord ends the run in the database with nothing recorded
// about its checks, as a server older than that record left it.
func (e *runEndEnv) endedWithNoRecord(run, crashSignature string) {
	e.t.Helper()
	q := `UPDATE executions SET status = 'crashed', crash_signature = ?, ended_at = started_at WHERE execution_id = ? AND project_id = ?`
	if e.postgres {
		q = `UPDATE executions SET status = 'crashed', crash_signature = $1, ended_at = started_at WHERE execution_id = $2 AND project_id = $3`
	}
	res, err := e.raw.Exec(q, crashSignature, run, e.project)
	if err != nil {
		e.t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		e.t.Fatalf("ending %s changed %d rows", run, n)
	}
}

// A run that ended with no record of its checks stays as it is, and no
// pass takes it. Once an event is saved to it, its checks are owed like
// any other run's and read the run's end from its row: the crash
// signature there is grouped.
func TestARunWithNoRecordOfItsChecksIsCheckedOnceAnEventIsSavedToIt(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newContentEnv(t, database)
			e.endedWithNoRecord(e.run, "sig-old")
			if v := e.detail(); v.Finished || v.Waiting || v.Stopped {
				t.Fatalf("the run's detail says %+v, want no record of its checks", v)
			}
			if out := e.pass(); out != runChecksSkipped {
				t.Fatalf("the pass ended with %d for a run nothing is owed to", out)
			}
			if checks, _, _, _ := e.st.counts(); checks != 0 {
				t.Fatal("the pass checked a run with no record of its checks and no new content")
			}
			e.mustSend(e.h.HandleIngestEvents, http.MethodPost, "/events", plainEvent(e.run, e.run+"_late", 1))
			if got := e.state(); !strings.Contains(got.Input, `"no_run_end":true`) || got.ContentAt.IsZero() {
				t.Fatalf("the late event left %+v, want checks owed with no run end on record", got)
			}
			if v := e.detail(); !v.Waiting {
				t.Fatalf("the run's detail says %+v after the late event, want waiting", v)
			}
			if out := e.pass(); out != runChecksDone {
				t.Fatalf("the pass ended with %d, want the run checked", out)
			}
			if n := e.groups(store.FailureClassCrashes); n != 1 {
				t.Fatalf("%d crash groups, want 1 from the signature the run's row holds", n)
			}
			// Checked again after a further event, still from its row.
			e.mustSend(e.h.HandleIngestEvents, http.MethodPost, "/events", plainEvent(e.run, e.run+"_later", 2))
			if got := e.state(); !strings.Contains(got.Input, `"no_run_end":true`) {
				t.Fatalf("the second late event left the input %s", got.Input)
			}
			if out := e.pass(); out != runChecksDone {
				t.Fatalf("the pass after the second event ended with %d, want the run checked", out)
			}
		})
	}
}

// New content starts the count of attempts over: a run whose checks
// had stopped at the attempt limit is checked again once an event is
// saved to it. Checks that fail after that are tried again like any
// run's, once every lease, not once every quiet time.
func TestNewContentStartsAStoppedRunsChecksOver(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newContentEnv(t, database)
			ctx := context.Background()
			in := runEndInput{Sent: "stopped", CrashSignatureSent: true}
			e.leaveEnded(in.encode(), "sig-stopped", "")
			ref := store.RunChecksRef{ProjectID: e.project, ExecutionID: e.run}
			for i := 0; i < runChecksMaxAttempts; i++ {
				if _, ok, err := e.base.ClaimRunChecks(ctx, ref, store.RunChecksClaim{}, runChecksMaxAttempts); err != nil || !ok {
					t.Fatalf("claim %d: %v %v", i+1, ok, err)
				}
			}
			e.stampAgo(time.Hour)
			if v := e.detail(); !v.Stopped || v.Waiting {
				t.Fatalf("the run's detail says %+v, want stopped", v)
			}
			if out := e.checkOne(); out != runChecksSkipped {
				t.Fatalf("a turn for a stopped run ended with %d", out)
			}

			e.st.set(func(s *hookStore) { s.failGroup = 1 })
			e.mustSend(e.h.HandleIngestEvents, http.MethodPost, "/events", plainEvent(e.run, e.run+"_late", 1))
			if v := e.detail(); v.Stopped || !v.Waiting {
				t.Fatalf("the run's detail says %+v after the event, want waiting", v)
			}
			if out := e.checkOne(); out != runChecksFailed {
				t.Fatalf("the turn whose grouping fails ended with %d, want failed", out)
			}
			if got := e.state(); got.Attempts != 1 || got.Holder != "" {
				t.Fatalf("after the failed turn: %+v, want one attempt and no holder", got)
			}
			// Quiet, held by no process, and inside the lease of its last
			// start: left alone.
			if out := e.checkOne(); out != runChecksSkipped {
				t.Fatalf("a turn inside the lease of the failed one ended with %d, want the run left alone", out)
			}
			e.stampAgo(runChecksLease + time.Minute)
			if out := e.checkOne(); out != runChecksDone {
				t.Fatalf("the turn after the lease ended with %d, want the run checked", out)
			}
			if n := e.groups(store.FailureClassCrashes); n != 1 {
				t.Fatalf("%d crash groups, want 1", n)
			}
		})
	}
}

// Two server processes look for the same run saved already ended at the
// same moment: one of them checks it, once, and the other passes it
// over.
func TestTwoServersCheckARunSavedEndedOnce(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newContentEnv(t, database)
			e.saveEnded(e.run+"_tool", endedCrashed)
			o := e.otherProcess()
			o.h.runChecks.quiet = e.h.runChecks.quiet
			open := e.holdChecks()
			defer open()
			turns := make(chan runChecksOutcome, 2)
			for _, process := range []*runEndEnv{e, o} {
				go func() { turns <- process.checkOne() }()
			}
			e.waitEntered()
			select {
			case out := <-turns:
				if out != runChecksSkipped {
					t.Fatalf("the process that did not get the run ended its turn with %d", out)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("both processes took the run: neither passed it over while the other's checks ran")
			}
			open()
			if out := <-turns; out != runChecksDone {
				t.Fatalf("the process that got the run ended its turn with %d, want the run checked", out)
			}
			if checks, _, most, _ := e.st.counts(); checks != 1 || most != 1 {
				t.Fatalf("the run was checked %d times, %d at once, want once", checks, most)
			}
			if n := e.groups(store.FailureClassCrashes); n != 1 {
				t.Fatalf("%d crash groups, want 1", n)
			}
		})
	}
}

// A run end that another server process is checking is joined by the
// same run end sent to this one. When an event is saved to the run
// meanwhile, the caller that joined is told at once that the checks of
// what it sent are not finished, and so is the first caller when its
// checks end.
func TestACallerWaitingOnAnotherServerIsToldWhenAnEventOvertakesTheChecks(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newContentEnv(t, database)
			e.h.runChecks.poll = 5 * time.Millisecond
			o := e.otherProcess()
			open := e.holdChecks()
			defer open()
			first, joined := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
			go func() { first <- e.end(`{"status":"completed"}`) }()
			e.waitEntered()
			go func() { joined <- o.end(`{"status":"completed"}`) }()
			e.waitLooks(3)
			e.mustSend(e.h.HandleIngestEvents, http.MethodPost, "/events", leakedKeyEvent(e.run, e.run+"_late", 1))
			select {
			case rec := <-joined:
				if *readEndAnswer(t, rec.Code, rec.Body.Bytes()).ChecksFinished {
					t.Fatal("the caller that joined was told the checks finished")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the caller that joined was not answered while the first checks were still running")
			}
			open()
			rec := <-first
			if *readEndAnswer(t, rec.Code, rec.Body.Bytes()).ChecksFinished {
				t.Fatal("the first caller was told the checks finished")
			}
			e.waitChecks()
			if _, saves, _, _ := e.st.counts(); saves != 1 {
				t.Fatalf("the run's end was saved %d times, want once", saves)
			}
			if out := e.checkOne(); out != runChecksDone {
				t.Fatalf("the pass ended with %d, want the run checked", out)
			}
			if n := e.groups(store.FailureClassDataLeakage); n != 1 {
				t.Fatalf("%d data leakage groups, want 1", n)
			}
		})
	}
}

// A run that ended before the server recorded where its checks stand,
// saved already ended, is left as it is.
func TestARunSavedEndedBeforeTheRecordIsLeftAsItIs(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newContentEnv(t, database)
			ended := time.Now().UTC()
			run := e.run + "_old"
			if err := e.base.CreateExecution(context.Background(), &events.Execution{ExecutionID: run, ProjectID: e.project,
				Status: events.StatusCrashed, CrashSignature: "sig-old", StartedAt: ended.Add(-time.Minute), EndedAt: &ended}); err != nil {
				t.Fatal(err)
			}
			e.use(run)
			if got := e.state(); got.Input != "" || !got.ContentAt.IsZero() {
				t.Fatalf("a run saved without checks owed holds %+v", got)
			}
			if out := e.pass(); out != runChecksSkipped {
				t.Fatalf("the pass ended with %d for a run nothing is owed to", out)
			}
			if v := e.detail(); v.Finished || v.Waiting || v.Stopped {
				t.Fatalf("the run's detail says %+v, want no record of its checks", v)
			}
			if n := e.status(); n.Waiting != 0 || n.Stopped != 0 {
				t.Fatalf("the detector status counts %+v, want none", n)
			}
		})
	}
}
