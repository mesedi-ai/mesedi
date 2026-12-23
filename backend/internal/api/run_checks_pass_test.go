package api

// The background pass that finishes interrupted end-of-run checks
// (run_checks_scheduler.go): it checks runs left ended and unchecked,
// stops at its limits, and is safe beside another server process.
// Whose turn it is when several projects have runs to check is tested
// in run_checks_turns_test.go.

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/dlp"
	"mesedi/backend/internal/store"
)

// A run whose end was saved and whose checks never ran (the server
// stopped right after the save) is checked by the background pass,
// once the lease on it has passed, with what its run end sent: here a
// crash type the project allows is still not grouped.
func TestARunLeftEndedButUncheckedIsCheckedByThePass(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newRunEndEnv(t, database)
			ctx := context.Background()
			leave := func(crashType string) {
				t.Helper()
				in := runEndInput{Sent: "left-" + crashType, DurationMs: 1200, CrashSignatureSent: true, CrashType: crashType}
				e.leaveEnded(in.encode(), "sig-left", "")
			}

			leave("KeyError")
			// Inside the lease the pass leaves it to whoever saved it.
			if !e.postgres {
				held := &RunChecksScheduler{Store: e.st, Handlers: e.h, Logger: e.h.Logger}
				if !held.Pass(ctx) {
					t.Fatal("a pass with nothing past its lease reported a failure")
				}
				if checks, _, _, _ := e.st.counts(); checks != 0 {
					t.Fatal("the pass checked a run whose lease had not passed")
				}
			}
			if out := e.pass(); out != runChecksDone {
				t.Fatalf("the pass ended with %d, want the run checked", out)
			}
			if n := e.groups(store.FailureClassCrashes); n != 1 {
				t.Fatalf("%d crash groups after the pass, want 1", n)
			}
			if got := e.state(); got.FinishedAt.IsZero() {
				t.Fatalf("the run is not marked as checked: %+v", got)
			}

			// The same run ends again, now with a crash type the
			// project allows. The pass must read that type from what
			// the run end saved: the run's row does not hold it.
			if err := e.base.CreateProjectAllowlistEntry(ctx, &store.AllowlistEntry{AllowlistID: "al_" + e.run, ProjectID: e.project,
				Detector: "crashes", AllowlistKey: "ValueError", Reason: "known", CreatedBy: "test"}); err != nil {
				t.Fatal(err)
			}
			_, _, _, before := e.st.counts()
			leave("ValueError")
			if out := e.pass(); out != runChecksDone {
				t.Fatalf("the second pass ended with %d, want the run checked", out)
			}
			if _, _, _, after := e.st.counts(); after != before {
				t.Error("the pass grouped a crash whose type the project allows: it did not check the run with what its end sent")
			}
		})
	}
}

// The background pass tries a run's checks a fixed number of times,
// then leaves the run marked as not checked, logs an error, and shows
// it as stopped. Sending the run end again starts over.
func TestThePassStopsAfterTheAttemptLimitAndSaysSo(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newRunEndEnv(t, database)
			e.st.set(func(s *hookStore) { s.failGroup = -1 })
			if e.mustEnd(crashedEnd) {
				t.Fatal("the checks finished though the grouping always fails")
			}
			for attempt := 1; attempt <= runChecksMaxAttempts; attempt++ {
				if strings.Contains(e.logs.String(), "giving up") {
					t.Fatalf("the pass gave up before attempt %d", attempt)
				}
				if out := e.pass(); out != runChecksFailed {
					t.Fatalf("attempt %d ended with %d, want a failed attempt", attempt, out)
				}
				if got := e.state(); got.Attempts != attempt {
					t.Fatalf("after attempt %d the run records %d", attempt, got.Attempts)
				}
			}
			if !strings.Contains(e.logs.String(), "level=ERROR") || !strings.Contains(e.logs.String(), "giving up") {
				t.Error("no error was logged when the pass gave up on the run")
			}
			_, _, _, calls := e.st.counts()
			for i := 0; i < 3; i++ {
				if out := e.pass(); out != runChecksSkipped {
					t.Fatalf("a pass after the last attempt ended with %d, want the run left alone", out)
				}
			}
			if _, _, _, after := e.st.counts(); after != calls {
				t.Error("the pass ran the run's checks again after its last attempt")
			}
			if got := e.state(); got.Attempts != runChecksMaxAttempts || !got.FinishedAt.IsZero() {
				t.Errorf("the run after the last attempt: %+v", got)
			}
			if v := e.detail(); v.Finished || v.Waiting || !v.Stopped {
				t.Errorf("the run's detail says %+v, want stopped", v)
			}
			if s := e.status(); s.Waiting != 0 || s.Stopped != 1 {
				t.Errorf("detector status says %+v, want one run stopped", s)
			}

			// The database works again and the run end is sent again.
			e.st.set(func(s *hookStore) { s.failGroup = 0 })
			if !e.mustEnd(crashedEnd) {
				t.Fatal("the run end sent again did not finish its checks")
			}
			if v := e.detail(); !v.Finished || v.Stopped {
				t.Errorf("the run's detail says %+v after the run end was sent again, want finished", v)
			}
			if s := e.status(); s.Waiting != 0 || s.Stopped != 0 {
				t.Errorf("detector status says %+v after the run end was sent again", s)
			}
		})
	}
}

// Checks that pass their time limit stop, the run stays not checked,
// and the background pass finishes it later.
func TestChecksPastTheirTimeLimitAreLeftForThePass(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newRunEndEnv(t, database)
			// The checks stay at their first read, which nothing ends but
			// their own time limit: the answer below comes only when the
			// limit stops them, however long the machine takes to get
			// there.
			open := e.holdChecks()
			defer open()
			e.h.runChecks.limit = 300 * time.Millisecond
			if e.mustEnd(crashedEnd) {
				t.Fatal("the answer says the checks finished, though they passed their time limit")
			}
			e.waitChecks()
			// The limit is counted from before the save. On a machine so
			// slow that the save alone used it up, the checks' first call
			// is the one that says so.
			if logs := e.logs.String(); !strings.Contains(logs, "stopped at their time limit") && !strings.Contains(logs, "context deadline exceeded") {
				t.Error("nothing was logged about the time limit")
			}
			if got := e.state(); !got.FinishedAt.IsZero() || got.Input == "" {
				t.Errorf("after the time limit the run should await its checks: %+v", got)
			}
			if n := e.groups(store.FailureClassCrashes); n != 0 {
				t.Errorf("%d crash groups from checks stopped at their first read", n)
			}
			// The pass runs the checks with the real time limit, so how
			// fast this machine is plays no part in whether they finish.
			open()
			e.h.runChecks.limit = 0
			if out := e.pass(); out != runChecksDone {
				t.Fatalf("the pass ended with %d, want the run checked", out)
			}
			if n := e.groups(store.FailureClassCrashes); n != 1 {
				t.Errorf("%d crash groups after the pass, want 1", n)
			}
		})
	}
}

// Two server processes that both find a run awaiting its checks check
// it once: one claims it, and the other leaves it alone while the
// first is still checking it.
func TestTwoServersNeverCheckOneRunAtOnce(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newRunEndEnv(t, database)
			ctx := context.Background()
			open := e.holdChecks()
			defer open()
			// Left an hour ago, so the real lease has long passed.
			in := runEndInput{Sent: "two", CrashSignatureSent: true}
			e.leaveEnded(in.encode(), "sig-two", "")
			e.stampAgo(time.Hour)
			second := &Handlers{Logger: e.h.Logger, Store: e.st, HaltSubs: NewHaltSubscribers()}
			// The held checks are let go before they are waited for, so a
			// test that fails here ends at once.
			defer func() { open(); second.WaitRunChecks(); second.DrainDispatches() }()
			ref := store.RunChecksRef{ProjectID: e.project, ExecutionID: e.run}
			outcomes := make(chan runChecksOutcome, 2)
			for _, h := range []*Handlers{e.h, second} {
				go func(h *Handlers) {
					s := &RunChecksScheduler{Store: e.st, Handlers: h, Logger: h.Logger}
					outcomes <- s.checkOne(ctx, ref)
				}(h)
			}
			outcome := func() runChecksOutcome {
				t.Helper()
				select {
				case out := <-outcomes:
					return out
				case <-time.After(20 * time.Second):
					t.Fatal("a pass never ended")
					return 0
				}
			}
			// The winner's checks are held, so the first pass to end is
			// the other one, and it ends while they are still running.
			e.waitEntered()
			if out := outcome(); out != runChecksSkipped {
				t.Fatalf("with one pass still checking the run, the other ended with %d, want the run left alone", out)
			}
			if checks, _, _, _ := e.st.counts(); checks != 1 {
				t.Fatalf("%d sets of checks started on the run, want 1", checks)
			}
			open()
			if out := outcome(); out != runChecksDone {
				t.Errorf("the pass that claimed the run ended with %d, want the run checked", out)
			}
			if checks, _, most, _ := e.st.counts(); checks != 1 || most != 1 {
				t.Errorf("the run was checked %d times (%d at once), want once", checks, most)
			}
			if got := e.state(); got.FinishedAt.IsZero() || got.Attempts != 1 {
				t.Errorf("the run after both passes: %+v", got)
			}
		})
	}
}

// Secrets removed from a run end's own text are reported once, however
// often the run's checks run: the finding's id is fixed when the run
// end is saved.
func TestSecretsInARunEndAreReportedOnceHoweverOftenItsChecksRun(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newRunEndEnv(t, database)
			scanner, err := dlp.NewScanner([]dlp.Rule{{ID: "test_secret", Label: "test", Severity: dlp.SeverityCritical,
				Pattern: `CHAINSECRET_[A-Z0-9]{8}`}})
			if err != nil {
				t.Fatal(err)
			}
			e.h.DLPScanner = scanner
			e.st.set(func(s *hookStore) { s.failGroup = 1 })
			findings := func() int {
				t.Helper()
				evts, err := e.base.ListEventsForExecution(context.Background(), e.run, e.project)
				if err != nil {
					t.Fatal(err)
				}
				n := 0
				for _, evt := range evts {
					if evt.EventType == events.EventTypeDLPScanResult {
						n++
					}
				}
				return n
			}

			if e.mustEnd(`{"status":"completed","output_summary":"the key is CHAINSECRET_ABCD1234 ok"}`) {
				t.Fatal("the checks finished though the leak could not be grouped")
			}
			run, err := e.base.GetExecution(context.Background(), e.run, e.project)
			if err != nil || strings.Contains(run.OutputSummary, "CHAINSECRET_ABCD1234") {
				t.Fatalf("the secret was stored in the run: %q %v", run.OutputSummary, err)
			}
			if strings.Contains(e.state().Input, "CHAINSECRET") {
				t.Fatal("the secret was stored in the checks' saved input")
			}
			if n := findings(); n != 1 {
				t.Fatalf("%d findings after the first checks, want 1", n)
			}
			if n := e.groups(store.FailureClassDataLeakage); n != 0 {
				t.Fatalf("%d data leakage groups though the grouping failed", n)
			}
			if out := e.pass(); out != runChecksDone {
				t.Fatalf("the pass ended with %d, want the run checked", out)
			}
			if n := findings(); n != 1 {
				t.Errorf("%d findings after the checks ran again, want still 1", n)
			}
			if n := e.groups(store.FailureClassDataLeakage); n != 1 {
				t.Errorf("%d data leakage groups after the pass, want 1", n)
			}
		})
	}
}

// The pass runs on its own once started, and stops when told to.
func TestTheChecksPassRunsOnItsOwnAndStops(t *testing.T) {
	e := newRunEndEnv(t, "sqlite")
	ctx := context.Background()
	in := runEndInput{Sent: "own", CrashSignatureSent: true}
	e.leaveEnded(in.encode(), "sig-own", "")
	e.stampAgo(time.Hour)
	s := &RunChecksScheduler{Store: e.st, Handlers: e.h, Logger: e.h.Logger, Interval: 20 * time.Millisecond}
	s.Start(ctx)
	s.Start(ctx) // a second Start does nothing
	deadline := time.Now().Add(10 * time.Second)
	for e.state().FinishedAt.IsZero() {
		if time.Now().After(deadline) {
			t.Fatal("the started pass never checked the run")
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.Shutdown()
	s.Shutdown()
	deadline = time.Now().Add(5 * time.Second)
	for !strings.Contains(e.logs.String(), "run_checks_scheduler: shutting down") {
		if time.Now().After(deadline) {
			t.Fatal("the pass did not stop")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if n := e.groups(store.FailureClassCrashes); n != 1 {
		t.Errorf("%d crash groups, want 1", n)
	}
	// An update that is not a run's end answers as before, with no
	// word about checks.
	e.addRun(e.run + "_open")
	req := httptest.NewRequest(http.MethodPatch, "/executions/"+e.run+"_open", bytes.NewReader([]byte(`{"status":"awaiting_human"}`)))
	req.SetPathValue("id", e.run+"_open")
	rec := httptest.NewRecorder()
	e.h.HandleUpdateExecution(rec, req.WithContext(withProjectID(req.Context(), e.project)))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "checks_finished") {
		t.Errorf("a pause was answered %d %s", rec.Code, rec.Body.String())
	}
}
