package api

// One run's checks run in one server process at a time
// (run_checks_lease.go). Each test here has two or three handlers over
// one store, each a server process of the same server with its own
// registry and its own name as a lease holder, on SQLite and, when
// MESEDI_TEST_POSTGRES_DSN is set, on Postgres.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"mesedi/backend/internal/store"
)

const otherEnd = `{"status":"crashed","crash_signature":"sig-end","duration_ms":9999}`

// newLeaseEnv is a run and a first process whose checks stay at their
// first read until the returned function is called, with a short wait
// between looks at the run's saved state. Each test defers that
// function, so a test that fails part way lets the checks go before
// its cleanups wait for them.
func newLeaseEnv(t *testing.T, database string) (e *runEndEnv, open func()) {
	t.Helper()
	e = newRunEndEnv(t, database)
	e.h.runChecks.poll = 5 * time.Millisecond
	return e, e.holdChecks()
}

func answered(t *testing.T, what string, c <-chan bool) bool {
	t.Helper()
	select {
	case finished := <-c:
		return finished
	case <-time.After(20 * time.Second):
		t.Fatalf("%s was never answered", what)
		return false
	}
}

// notAnswered fails when the caller already has its answer. Call it
// once the caller is known to be waiting (waitCallers, waitLooks) and
// while the checks it waits for are held.
func notAnswered(t *testing.T, what string, c <-chan bool) {
	t.Helper()
	select {
	case finished := <-c:
		t.Fatalf("%s was answered (%v) while the checks it waits for were still running", what, finished)
	default:
	}
}

// The same run end reaches a second server process while the first is
// running its checks. The second saves nothing and starts nothing; its
// caller waits and is answered true when the first's checks finish;
// with Prefer: respond-async it is answered at once. One set of checks
// runs.
func TestTheSameRunEndAtASecondProcessJoinsTheChecksOfTheFirst(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			a, open := newLeaseEnv(t, database)
			defer open()
			b := a.otherProcess()

			first, second := make(chan bool, 1), make(chan bool, 1)
			go func() { first <- a.mustEnd(crashedEnd) }()
			a.waitEntered()
			if got := a.state(); got.Holder != a.h.runChecks.holder() || got.Holder == b.h.runChecks.holder() {
				t.Fatalf("the lease while the first process checks the run: %+v", got)
			}

			// The first process's checks are held, so an answer that
			// comes at all comes before they end.
			rec := b.end(crashedEnd, "Prefer", "respond-async")
			if ans := readEndAnswer(t, rec.Code, rec.Body.Bytes()); *ans.ChecksFinished || rec.Header().Get("Preference-Applied") != "respond-async" {
				t.Errorf("the second process answered a caller that asked not to wait: %s", rec.Body.String())
			}
			go func() { second <- b.mustEnd(crashedEnd) }()
			// The caller reads the run's saved state again and again.
			a.waitLooks(3)
			notAnswered(t, "the caller at the second process", second)
			if checks, saves, _, _ := a.st.counts(); checks != 1 || saves != 1 {
				t.Fatalf("%d sets of checks and %d saves while the first process checks the run, want 1 and 1", checks, saves)
			}
			if b.h.runChecks.busy(runChecksKey(b.project, b.run)) {
				t.Error("the second process holds a place for checks it must not start")
			}

			open()
			if !answered(t, "the caller at the first process", first) {
				t.Error("the caller at the first process was told the checks did not finish")
			}
			if !answered(t, "the caller at the second process", second) {
				t.Error("the caller at the second process was told the checks did not finish, though the first process finished them")
			}
			a.waitChecks()
			b.waitChecks()
			if checks, saves, most, _ := a.st.counts(); checks != 1 || saves != 1 || most != 1 {
				t.Errorf("%d sets of checks (%d at once) and %d saves for one run end sent to two processes, want 1, 1 and 1", checks, most, saves)
			}
			if n := a.groups(store.FailureClassCrashes); n != 1 {
				t.Errorf("%d crash groups, want 1", n)
			}
			if got := a.state(); got.FinishedAt.IsZero() || got.Holder != "" {
				t.Errorf("the run after its checks: %+v", got)
			}
		})
	}
}

// A caller that joined the checks of another process and then goes
// away is not waited for: its request ends while those checks are
// still running, with the checks' time limit five minutes off, and the
// checks of the first process go on.
func TestACallerThatGoesAwayStopsWaitingAtTheSecondProcess(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			a, open := newLeaseEnv(t, database)
			defer open()
			b := a.otherProcess()

			first := make(chan bool, 1)
			go func() { first <- a.mustEnd(crashedEnd) }()
			a.waitEntered()

			ctx, cancel := context.WithCancel(withProjectID(context.Background(), b.project))
			defer cancel()
			req := httptest.NewRequest(http.MethodPatch, "/executions/"+b.run, strings.NewReader(crashedEnd))
			req.SetPathValue("id", b.run)
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				b.h.HandleUpdateExecution(httptest.NewRecorder(), req.WithContext(ctx))
			}()
			a.waitLooks(3)
			select {
			case <-ended:
				t.Fatal("the request at the second process ended while the checks it joined were still running")
			default:
			}
			cancel()
			select {
			case <-ended:
			case <-time.After(20 * time.Second):
				t.Fatal("the request of a caller that went away was still waiting 20 seconds later")
			}
			if checks, saves, _, _ := a.st.counts(); checks != 1 || saves != 1 {
				t.Errorf("%d sets of checks and %d saves, want the first process's one of each", checks, saves)
			}

			open()
			if !answered(t, "the caller at the first process", first) {
				t.Error("the caller at the first process was told the checks did not finish")
			}
			a.waitChecks()
			if got := a.state(); got.FinishedAt.IsZero() || got.Holder != "" {
				t.Errorf("the run after its checks: %+v", got)
			}
		})
	}
}

// Two copies of one run end reach two processes at the same moment:
// the second looks at the lease before the first has saved, and saves
// after. Its save takes nothing and saves nothing, it looks again, and
// it joins the first's checks. One save, one set of checks.
func TestTwoCopiesOfARunEndAtTwoProcessesAtOnceAreCheckedOnce(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			a, open := newLeaseEnv(t, database)
			defer open()
			b := a.otherProcess()
			// The second process is stopped between its look and its save.
			reached, goOn := make(chan struct{}), make(chan struct{})
			var once, let sync.Once
			defer let.Do(func() { close(goOn) })
			second := b.h.runChecks.holder()
			a.st.set(func(s *hookStore) {
				s.beforeSave = func(lease store.RunEndLease) {
					if lease.Holder == second {
						once.Do(func() {
							close(reached)
							<-goOn
						})
					}
				}
			})

			atB, atA := make(chan bool, 1), make(chan bool, 1)
			go func() { atB <- b.mustEnd(crashedEnd) }()
			select {
			case <-reached:
			case <-time.After(10 * time.Second):
				t.Fatal("the second process never reached its save")
			}
			go func() { atA <- a.mustEnd(crashedEnd) }()
			a.waitEntered()
			let.Do(func() { close(goOn) })
			// Its save refused, the second process looks again, joins,
			// and reads the run's saved state again and again.
			a.waitLooks(4)
			notAnswered(t, "the caller at the second process", atB)
			open()
			if !answered(t, "the caller at the first process", atA) || !answered(t, "the caller at the second process", atB) {
				t.Error("a caller was told the checks did not finish")
			}
			a.waitChecks()
			b.waitChecks()
			if checks, saves, most, _ := a.st.counts(); checks != 1 || saves != 1 || most != 1 {
				t.Errorf("%d sets of checks (%d at once) and %d saves for two copies of one run end, want 1, 1 and 1", checks, most, saves)
			}
			if marks := a.marks(); len(marks) != 1 || !marks[0] {
				t.Errorf("the finished marks were %v, want one that applied", marks)
			}
		})
	}
}

// A run end with other content reaches a second process while the
// first is running the run's checks. It is saved, its checks do not
// start beside the first's, the first's cannot mark the run finished,
// and when the first gives the lease up the second claims it and
// checks the run as last saved. The claim counts as one attempt.
func TestARunEndWithOtherContentAtASecondProcessWaitsForTheLease(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			a, open := newLeaseEnv(t, database)
			defer open()
			b := a.otherProcess()

			first, later := make(chan bool, 1), make(chan bool, 1)
			go func() { first <- a.mustEnd(crashedEnd) }()
			a.waitEntered()
			sentFirst := sentOf(a.state().Input)
			go func() { later <- b.mustEnd(otherEnd) }()
			a.waitSaves(2)
			// The later run end's checks wait for the lease, reading the
			// run's saved state again and again.
			a.waitLooks(3)
			notAnswered(t, "the caller of the later run end", later)
			got := a.state()
			if got.Holder != a.h.runChecks.holder() || sentOf(got.Input) == sentFirst || sentOf(got.Input) == "" || !got.FinishedAt.IsZero() || got.Attempts != 0 {
				t.Fatalf("after the later run end was saved beside the first process's lease: %+v", got)
			}
			if checks, _, _, _ := a.st.counts(); checks != 1 {
				t.Fatalf("%d sets of checks started while the first process holds the lease, want only its own", checks)
			}

			open()
			if answered(t, "the caller of the replaced run end", first) {
				t.Error("the caller of the replaced run end was told the run's checks finished, before the run as now saved was checked")
			}
			if !answered(t, "the caller of the later run end", later) {
				t.Error("the caller of the later run end was told its checks did not finish")
			}
			a.waitChecks()
			b.waitChecks()
			checks, saves, most, _ := a.st.counts()
			if checks != 2 || saves != 2 {
				t.Errorf("%d sets of checks and %d saves for two different run ends, want 2 and 2", checks, saves)
			}
			if most != 1 {
				t.Errorf("%d sets of checks ran on one run at once", most)
			}
			if marks := a.marks(); len(marks) != 2 || marks[0] || !marks[1] {
				t.Errorf("the finished marks were %v: want the first process's refused and the second's applied", marks)
			}
			run, err := a.base.GetExecution(context.Background(), a.run, a.project)
			if err != nil || run.DurationMs != 9999 {
				t.Errorf("the run holds duration %d (%v), want the later run end's 9999", run.DurationMs, err)
			}
			if got := a.state(); got.FinishedAt.IsZero() || got.Input != "" || got.Holder != "" || got.Attempts != 1 {
				t.Errorf("the run after both sets of checks: %+v, want finished, no holder, one counted attempt", got)
			}
		})
	}
}

// The first process checks a run end; a second is sent one with other
// content and then the first one's content again. The run as now saved
// has the content the first process is checking, but it was saved
// again since: the first's mark must not apply, and the run is checked
// again as last saved.
func TestTheFinishedMarkAppliesOnlyToTheSaveItsChecksRanFor(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			a, open := newLeaseEnv(t, database)
			defer open()
			b := a.otherProcess()

			first := make(chan bool, 1)
			go func() { first <- a.mustEnd(crashedEnd) }()
			a.waitEntered()
			saved := a.state().Input
			for i, body := range []string{otherEnd, crashedEnd} {
				rec := b.end(body, "Prefer", "respond-async")
				readEndAnswer(t, rec.Code, rec.Body.Bytes())
				a.waitSaves(i + 2)
			}
			again := a.state().Input
			if sentOf(again) != sentOf(saved) || again == saved {
				t.Fatalf("the same run end saved twice left inputs %q and %q: want one fingerprint and two texts", saved, again)
			}

			open()
			if answered(t, "the caller at the first process", first) {
				t.Error("the first process's caller was told the checks finished for a run saved twice more since")
			}
			a.waitChecks()
			b.waitChecks()
			if marks := a.marks(); len(marks) != 2 || marks[0] || !marks[1] {
				t.Errorf("the finished marks were %v: want the first process's refused and the second's applied", marks)
			}
			if checks, _, most, _ := a.st.counts(); checks != 2 || most != 1 {
				t.Errorf("%d sets of checks (%d at once), want 2, one after the other", checks, most)
			}
			if got := a.state(); got.FinishedAt.IsZero() || got.Input != "" {
				t.Errorf("the run is not marked as checked: %+v", got)
			}
		})
	}
}

// Checks waiting in a process for another's lease start at once when a
// later save in their own process takes the lease, without waiting for
// their next look, and that start counts no attempt.
func TestWaitingChecksStartWhenTheirOwnProcessTakesTheLease(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			a, open := newLeaseEnv(t, database)
			defer open()
			b := a.otherProcess()
			// The second process looks once and then, as good as, never.
			b.h.runChecks.poll = time.Hour

			first := make(chan bool, 1)
			go func() { first <- a.mustEnd(crashedEnd) }()
			a.waitEntered()
			rec := b.end(otherEnd, "Prefer", "respond-async")
			readEndAnswer(t, rec.Code, rec.Body.Bytes())
			open()
			answered(t, "the caller at the first process", first)
			a.waitChecks()
			if got := a.state(); got.Holder != "" || got.FinishedAt.IsZero() == false {
				t.Fatalf("after the first process's checks the lease should be given up and the run still owed its checks: %+v", got)
			}

			third := make(chan bool, 1)
			go func() {
				third <- b.mustEnd(`{"status":"crashed","crash_signature":"sig-end","duration_ms":7777}`)
			}()
			if !answered(t, "the caller of the third run end", third) {
				t.Error("the caller of the third run end was told its checks did not finish")
			}
			b.waitChecks()
			if checks, saves, most, _ := a.st.counts(); checks != 2 || saves != 3 || most != 1 {
				t.Errorf("%d sets of checks (%d at once) and %d saves, want 2, 1 and 3", checks, most, saves)
			}
			if got := a.state(); got.FinishedAt.IsZero() || got.Attempts != 0 {
				t.Errorf("the run after the third run end: %+v, want finished with no counted attempt", got)
			}
		})
	}
}

// A process that stopped while it held a run's lease does not block the
// run for ever. Inside the lease its name still holds: a run end at
// another process starts no checks. Once its last start is older than
// the lease, the same run end takes the lease with its save and the
// run is checked; and so does the background pass.
func TestAStoppedHoldersLeaseExpiresAndTheRunIsChecked(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newRunEndEnv(t, database)
			e.h.runChecks.poll = 5 * time.Millisecond
			// A short time limit while the lease holds, so the run ends
			// that wait for it give up soon. Nothing has to finish inside
			// it.
			e.h.runChecks.limit = 400 * time.Millisecond
			ctx := context.Background()
			// leave saves the run's end as a process named srv_gone did,
			// `ago` before now by the store's clock, and never checks it.
			leave := func(input string, ago time.Duration) {
				t.Helper()
				e.leaveEnded(input, "sig-end", "srv_gone")
				e.stampAgo(ago)
			}
			gone := runEndInput{Sent: "gone", CrashSignatureSent: true}
			leave(gone.encode(), time.Minute)

			// Inside the lease. A run end with other content is saved and
			// waits; when its wait passes its time limit it stops, the
			// run still owed its checks.
			if e.mustEnd(crashedEnd) {
				t.Fatal("a run end was told its checks finished while a stopped process's lease still held")
			}
			e.waitChecks()
			owed := e.state()
			if owed.Holder != "srv_gone" || owed.FinishedAt.IsZero() == false || sentOf(owed.Input) == "gone" || sentOf(owed.Input) == "" {
				t.Fatalf("after a run end beside a stopped process's lease: %+v", owed)
			}
			if !strings.Contains(e.logs.String(), "past this run end's time limit") {
				t.Error("nothing was logged when the wait for the lease ran out")
			}
			// The same run end again, at a third process: it joins the
			// checks the lease says are running, saves nothing, and is
			// told false when its own time limit passes.
			c := e.otherProcess()
			if c.mustEnd(crashedEnd) {
				t.Fatal("the same run end was told its checks finished while a stopped process's lease still held")
			}
			if checks, saves, _, _ := e.st.counts(); checks != 0 || saves != 1 {
				t.Fatalf("%d sets of checks and %d saves inside a stopped process's lease, want none started and one save", checks, saves)
			}
			if got := e.state(); got.Input != owed.Input {
				t.Fatalf("the same run end sent again inside the lease saved again: %+v", got)
			}

			// The background pass leaves it alone too, inside the lease.
			pass := &RunChecksScheduler{Store: e.st, Handlers: c.h, Logger: c.h.Logger}
			ref := store.RunChecksRef{ProjectID: e.project, ExecutionID: e.run}
			if out := pass.checkOne(ctx, ref); out != runChecksSkipped {
				t.Fatalf("the pass ended with %d inside a stopped process's lease, want the run left alone", out)
			}

			// Seven minutes after the stopped process's last start, the
			// lease has expired: the same run end takes it and is checked.
			// From here the checks run to the end, with the real time
			// limit.
			e.h.runChecks.limit, c.h.runChecks.limit = 0, 0
			leave(owed.Input, 7*time.Minute)
			if !c.mustEnd(crashedEnd) {
				t.Fatal("the run end sent after the lease expired did not finish its checks")
			}
			c.waitChecks()
			if checks, _, most, _ := e.st.counts(); checks != 1 || most != 1 {
				t.Errorf("%d sets of checks (%d at once) after the lease expired, want 1", checks, most)
			}
			if got := e.state(); got.FinishedAt.IsZero() || got.Holder != "" || got.Attempts != 0 {
				t.Errorf("the run after the lease expired: %+v, want finished, taken by the save", got)
			}
			if n := e.groups(store.FailureClassCrashes); n != 1 {
				t.Errorf("%d crash groups, want 1", n)
			}

			// And the background pass takes a stopped holder's run once
			// the lease has expired.
			leave(gone.encode(), 7*time.Minute)
			if out := pass.checkOne(ctx, ref); out != runChecksDone {
				t.Fatalf("the pass ended with %d past a stopped process's lease, want the run checked", out)
			}
			if got := e.state(); got.FinishedAt.IsZero() || got.Holder != "" || got.Attempts != 1 {
				t.Errorf("the run after the pass: %+v", got)
			}
		})
	}
}

// The background pass holds the lease as a run end does. While the pass
// of one process checks a run, the same run end at another process
// joins those checks: it saves nothing, starts nothing, and its caller
// is answered when the pass's checks finish.
func TestTheBackgroundPassHoldsTheLeaseWhileItChecksARun(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			a := newRunEndEnv(t, database)
			a.h.runChecks.poll = 5 * time.Millisecond
			b := a.otherProcess()
			// The run end's own checks fail, so the run is owed its checks.
			a.st.set(func(s *hookStore) { s.failGroup = 1 })
			if a.mustEnd(crashedEnd) {
				t.Fatal("the checks finished though the crash could not be grouped")
			}
			a.waitChecks()
			a.waitEntered()

			// The pass of the first process stays at its first read.
			open := a.holdChecks()
			defer open()
			passed := make(chan runChecksOutcome, 1)
			go func() {
				pass := &RunChecksScheduler{Store: a.st, Handlers: a.h, Logger: a.h.Logger, Lease: time.Nanosecond}
				passed <- pass.checkOne(context.Background(), store.RunChecksRef{ProjectID: a.project, ExecutionID: a.run})
			}()
			a.waitEntered()
			if got := a.state(); got.Holder != a.h.runChecks.holder() || got.Attempts != 1 {
				t.Fatalf("the run while the pass checks it: %+v, want the pass's process as holder and one counted attempt", got)
			}

			second := make(chan bool, 1)
			go func() { second <- b.mustEnd(crashedEnd) }()
			a.waitLooks(3)
			notAnswered(t, "the caller at the second process", second)
			if checks, saves, _, _ := a.st.counts(); checks != 2 || saves != 1 {
				t.Fatalf("%d sets of checks and %d saves while the pass checks the run, want the 2 so far and the 1 save", checks, saves)
			}

			open()
			if !answered(t, "the caller at the second process", second) {
				t.Error("the caller at the second process was told the checks did not finish, though the pass finished them")
			}
			if out := <-passed; out != runChecksDone {
				t.Errorf("the pass ended with %d, want the run checked", out)
			}
			b.waitChecks()
			if checks, saves, most, _ := a.st.counts(); checks != 2 || saves != 1 || most != 1 {
				t.Errorf("%d sets of checks (%d at once) and %d saves, want 2, 1 and 1", checks, most, saves)
			}
			if got := a.state(); got.FinishedAt.IsZero() || got.Holder != "" {
				t.Errorf("the run after the pass: %+v", got)
			}
		})
	}
}

// Checks that end without finishing give the lease up, so the same run
// end sent again, to this process or another, is saved and checked at
// once, as it was before leases; the background pass still waits out
// the lease from the last start.
func TestChecksThatDoNotFinishGiveTheLeaseUp(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			a := newRunEndEnv(t, database)
			b := a.otherProcess()
			a.st.set(func(s *hookStore) { s.failGroup = 1 })
			if a.mustEnd(crashedEnd) {
				t.Fatal("the checks finished though the crash could not be grouped")
			}
			a.waitChecks()
			got := a.state()
			if got.Holder != "" || got.Input == "" || got.AttemptedAt.IsZero() {
				t.Fatalf("after checks that did not finish: %+v, want no holder and the checks still owed", got)
			}
			// The pass, with the real lease, leaves the run for later.
			pass := &RunChecksScheduler{Store: a.st, Handlers: b.h, Logger: b.h.Logger}
			if out := pass.checkOne(context.Background(), store.RunChecksRef{ProjectID: a.project, ExecutionID: a.run}); out != runChecksSkipped {
				t.Fatalf("the pass ended with %d right after checks that did not finish, want the run left for later", out)
			}
			// Sent again to the other process, it is checked at once.
			if !b.mustEnd(crashedEnd) {
				t.Fatal("the run end sent again to another process did not finish its checks")
			}
			if checks, saves, _, _ := a.st.counts(); checks != 2 || saves != 2 {
				t.Errorf("%d sets of checks and %d saves, want 2 and 2", checks, saves)
			}
		})
	}
}

// aheadStore is the store as a server process sees it whose clock runs
// `ahead` of the clock the leases are kept by. A test cannot move one
// process's clock, so it moves everything else the other way: every
// moment this process reads from the store is that much earlier by its
// clock, and every moment it writes is that much later. Whatever the
// process then works out by setting its own clock against a stamp
// comes out as it would with the clock wrong. A length of time the
// store measured itself (store.RunChecks.LeaseAge) is not a moment and
// passes as it is.
type aheadStore struct {
	store.Store
	ahead time.Duration
}

func (a *aheadStore) seen(at time.Time) time.Time {
	if at.IsZero() {
		return at
	}
	return at.Add(-a.ahead)
}

func (a *aheadStore) GetRunChecks(ctx context.Context, executionID, projectID string) (store.RunChecks, error) {
	state, err := a.Store.GetRunChecks(ctx, executionID, projectID)
	state.AttemptedAt, state.FinishedAt = a.seen(state.AttemptedAt), a.seen(state.FinishedAt)
	return state, err
}

func (a *aheadStore) ClaimRunChecks(ctx context.Context, ref store.RunChecksRef, claim store.RunChecksClaim, maxAttempts int) (store.RunChecks, bool, error) {
	state, won, err := a.Store.ClaimRunChecks(ctx, ref, claim, maxAttempts)
	state.AttemptedAt, state.FinishedAt = a.seen(state.AttemptedAt), a.seen(state.FinishedAt)
	return state, won, err
}

func (a *aheadStore) MarkRunChecksFinished(ctx context.Context, executionID, projectID, checksInput, save string, at time.Time) (bool, error) {
	return a.Store.MarkRunChecksFinished(ctx, executionID, projectID, checksInput, save, at.Add(a.ahead))
}

// A server process whose clock is seven minutes ahead, more than a
// lease is long, takes no lease that another process holds and is
// still using. While the first process checks a run, the second's
// background pass does not list the run and does not claim it; the
// same run end sent to the second joins the first's checks and saves
// nothing; and a run end with other content sent to the second is
// saved and waits for the lease. One set of checks runs on the run at
// a time throughout. Before, each process judged a lease by its own
// clock against a stamp the holder's clock had written, and a process
// that far ahead took every live lease as expired.
func TestAProcessWhoseClockIsAheadTakesNoLiveLease(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			a, open := newLeaseEnv(t, database)
			defer open()
			b := a.otherProcess()
			b.h.Store = &aheadStore{Store: a.st, ahead: 7 * time.Minute}
			ctx := context.Background()
			ref := store.RunChecksRef{ProjectID: a.project, ExecutionID: a.run}

			first := make(chan bool, 1)
			go func() { first <- a.mustEnd(crashedEnd) }()
			a.waitEntered()

			// The second process's pass, with the real lease.
			pass := &RunChecksScheduler{Store: b.h.Store, Handlers: b.h, Logger: b.h.Logger}
			for after := ""; ; {
				refs, err := b.h.Store.ListRunsAwaitingChecks(ctx, pass.lease(), runChecksMaxAttempts,
					store.RunChecksPage{AfterProject: after, Projects: runChecksPerPass, PerProject: runChecksPerPass})
				if err != nil {
					t.Fatal(err)
				}
				if len(refs) == 0 {
					break
				}
				for _, r := range refs {
					if r == ref {
						t.Fatal("the pass of a process whose clock is ahead lists a run another process is checking now")
					}
				}
				after = refs[len(refs)-1].ProjectID
			}
			passed := make(chan runChecksOutcome, 1)
			go func() { passed <- pass.checkOne(ctx, ref) }()
			select {
			case out := <-passed:
				if out != runChecksSkipped {
					t.Fatalf("the pass of a process whose clock is ahead ended with %d on a run another process is checking, want the run left alone", out)
				}
			case <-a.st.entered:
				t.Fatal("the pass of a process whose clock is ahead started its own checks of a run another process is checking now")
			case <-time.After(20 * time.Second):
				t.Fatal("the second process's pass never ended")
			}
			if got := a.state(); got.Holder != a.h.runChecks.holder() || got.Attempts != 0 {
				t.Fatalf("the lease after the second process's pass: %+v, want the first process's, with no attempt counted", got)
			}

			// The same run end, sent to the second process, joins.
			second := make(chan bool, 1)
			go func() { second <- b.mustEnd(crashedEnd) }()
			a.waitLooks(3)
			notAnswered(t, "the caller at the second process", second)
			if checks, saves, most, _ := a.st.counts(); checks != 1 || saves != 1 || most != 1 {
				t.Fatalf("%d sets of checks (%d at once) and %d saves while the first process checks the run, want 1, 1 and 1", checks, most, saves)
			}
			open()
			if !answered(t, "the caller at the first process", first) || !answered(t, "the caller at the second process", second) {
				t.Error("a caller was told the checks did not finish")
			}
			a.waitChecks()
			b.waitChecks()
			if checks, saves, most, _ := a.st.counts(); checks != 1 || saves != 1 || most != 1 {
				t.Fatalf("%d sets of checks (%d at once) and %d saves for one run end sent to two processes, want 1, 1 and 1", checks, most, saves)
			}

			// The first process checks the run again, for a run end with
			// other content. Now the second is sent the first content
			// again: other content than is being checked. It is saved,
			// and its checks wait for the lease.
			open = a.holdChecks()
			defer open()
			again, later := make(chan bool, 1), make(chan bool, 1)
			go func() { again <- a.mustEnd(otherEnd) }()
			a.waitEntered()
			go func() { later <- b.mustEnd(crashedEnd) }()
			a.waitSaves(3)
			a.waitLooks(3)
			notAnswered(t, "the caller of the later run end", later)
			if got := a.state(); got.Holder != a.h.runChecks.holder() || !got.FinishedAt.IsZero() {
				t.Fatalf("the lease after a run end was saved at the second process: %+v, want still the first process's", got)
			}
			if checks, _, most, _ := a.st.counts(); checks != 2 || most != 1 {
				t.Fatalf("%d sets of checks so far (%d at once), want 2, one after the other", checks, most)
			}
			open()
			if answered(t, "the caller of the replaced run end", again) {
				t.Error("the caller of the replaced run end was told its checks finished")
			}
			if !answered(t, "the caller of the later run end", later) {
				t.Error("the caller of the later run end was told its checks did not finish")
			}
			a.waitChecks()
			b.waitChecks()
			if checks, saves, most, _ := a.st.counts(); checks != 3 || saves != 3 || most != 1 {
				t.Errorf("%d sets of checks (%d at once) and %d saves in all, want 3, 1 and 3", checks, most, saves)
			}
			if got := a.state(); got.FinishedAt.IsZero() || got.Holder != "" {
				t.Errorf("the run after all its checks: %+v", got)
			}
		})
	}
}

// Between processes a caller is answered for the save it joined, as it
// is inside one. A caller joins, at a second process, the checks the
// first process is running. A run end with other content then reaches
// a third process. The caller that joined is told false, and told
// while the first process's checks are still running: the content it
// sent is no longer what is saved. And when it looks only after the
// later run end's checks have finished, the run showing as finished
// does not make its answer true: the finished mark names another save.
func TestACallerThatJoinedAtAnotherProcessIsAnsweredOnlyForTheSaveItJoined(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			a, open := newLeaseEnv(t, database)
			defer open()
			b, c := a.otherProcess(), a.otherProcess()
			ctx := context.Background()

			first, second := make(chan bool, 1), make(chan bool, 1)
			go func() { first <- a.mustEnd(crashedEnd) }()
			a.waitEntered()
			_, joined := savedRunEnd(a.state().Input)
			if joined == "" {
				t.Fatal("the saved run end names no save")
			}
			go func() { second <- b.mustEnd(crashedEnd) }()
			a.waitLooks(3)
			notAnswered(t, "the caller that joined at the second process", second)

			rec := c.end(otherEnd, "Prefer", "respond-async")
			readEndAnswer(t, rec.Code, rec.Body.Bytes())
			if answered(t, "the caller that joined at the second process", second) {
				t.Error("a caller whose run end was replaced by a later one was told its checks finished")
			}
			notAnswered(t, "the caller at the first process", first)
			if checks, _, _, _ := a.st.counts(); checks != 1 {
				t.Fatalf("%d sets of checks started while the first process holds the lease, want 1", checks)
			}

			open()
			if answered(t, "the caller at the first process", first) {
				t.Error("the first process's caller was told its checks finished, though the run was saved again since")
			}
			a.waitChecks()
			b.waitChecks()
			c.waitChecks()
			final := a.state()
			if final.FinishedAt.IsZero() || final.FinishedSave == "" || final.FinishedSave == joined {
				t.Fatalf("the run after the later run end's checks: %+v, want finished for the later save", final)
			}
			// One look at the run as it is now, by a caller of each save.
			if settled, finished := b.h.runEndSettledElsewhere(ctx, a.project, a.run, joined); !settled || finished {
				t.Errorf("a caller that joined the replaced save reads the finished run as settled %v, finished %v; want settled and not finished", settled, finished)
			}
			if settled, finished := b.h.runEndSettledElsewhere(ctx, a.project, a.run, final.FinishedSave); !settled || !finished {
				t.Errorf("a caller that joined the save checked last reads the finished run as settled %v, finished %v; want both", settled, finished)
			}

			// Checks that ran for the replaced save and come to mark the
			// run only now find it finished for the later save. Their
			// mark does not apply, and what they report names that later
			// save, so their own callers are still told false and only a
			// caller of the later save would be told true.
			finished, marked, ranFor := b.h.markRunChecked(a.project, a.run, "the replaced save's input", joined, true)
			if !finished || marked || ranFor != final.FinishedSave {
				t.Fatalf("the late mark reported finished %v, marked %v, for save %q; want finished, not marked, for the later save %q", finished, marked, ranFor, final.FinishedSave)
			}
			ended := &runChecksRun{finished: finished, ranFor: ranFor}
			if (runEndWait{run: ended, save: joined}).finished() {
				t.Error("a caller of the replaced save is told its checks finished because a later save's did")
			}
			if !(runEndWait{run: ended, save: final.FinishedSave}).finished() {
				t.Error("a caller of the save that was checked is told its checks did not finish")
			}
			if (runEndWait{run: ended}).finished() {
				t.Error("a caller that waits on no save is told its checks finished")
			}
		})
	}
}
