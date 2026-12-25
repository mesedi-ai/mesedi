package api

// When the background pass looks for content that reached ended runs
// (run_checks_content.go, run_checks_scheduler.go), and how many such
// runs it checks: the pass's limits and its order hold for them as for
// any run awaiting its checks.

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// A note of content that comes due brings the pass's next look forward
// to that moment. A look before it is due changes nothing; the look at
// that moment leaves, for the content noted since, one more look when
// the latest of it comes due.
func TestWhenThePassLooksForContentItsProcessSaved(t *testing.T) {
	var d runChecksDue
	t0 := time.Now()
	if at, ok := d.next(); ok {
		t.Fatalf("with nothing noted the next look is at %v", at)
	}
	told := func() bool {
		select {
		case <-d.signal():
			return true
		default:
			return false
		}
	}
	d.note(t0.Add(31 * time.Second))
	if !told() {
		t.Fatal("a waiting pass was not told of the first content noted")
	}
	d.note(t0.Add(40 * time.Second))
	if told() {
		t.Fatal("a waiting pass was told again though its next look had not changed")
	}
	next := func(want time.Duration, when string) {
		t.Helper()
		if at, ok := d.next(); !ok || !at.Equal(t0.Add(want)) {
			t.Fatalf("%s the next look is at +%v (%v), want +%v", when, at.Sub(t0), ok, want)
		}
	}
	next(31*time.Second, "after two notes")
	d.looked(t0.Add(10 * time.Second))
	next(31*time.Second, "after a look before any content was due")
	d.looked(t0.Add(31 * time.Second))
	next(40*time.Second, "after the look at the first due time")
	d.looked(t0.Add(40 * time.Second))
	if at, ok := d.next(); ok {
		t.Fatalf("after the look at the latest due time the next look is at %v", at)
	}
	d.note(t0.Add(90 * time.Second))
	if !told() {
		t.Fatal("a waiting pass was not told of content noted after everything before it was looked at")
	}
	next(90*time.Second, "after a note that follows a look")
}

// The wait between passes: the interval, a second after a pass that
// gave every one of its turns, and after a pass the database failed
// twice the last wait, counted from no less than the interval.
func TestTheWaitBeforeTheNextPass(t *testing.T) {
	s := &RunChecksScheduler{Handlers: &Handlers{}}
	s.noteTurns(runChecksPerPass - 1)
	if got := s.nextWait(runChecksInterval, true); got != runChecksInterval {
		t.Errorf("after a pass that left turns unused the wait is %v, want %v", got, runChecksInterval)
	}
	s.noteTurns(runChecksPerPass)
	if got := s.nextWait(runChecksInterval, true); got != runChecksBacklogWait {
		t.Errorf("after a pass that gave every turn the wait is %v, want %v", got, runChecksBacklogWait)
	}
	if got := s.nextWait(runChecksBacklogWait, false); got != 2*runChecksInterval {
		t.Errorf("after a failed pass that followed a short wait the wait is %v, want %v", got, 2*runChecksInterval)
	}
	if got := s.nextWait(2*runChecksInterval, false); got != 4*runChecksInterval {
		t.Errorf("after a second failed pass the wait is %v, want %v", got, 4*runChecksInterval)
	}
	if got := s.nextWait(runChecksMaxWait, false); got != runChecksMaxWait {
		t.Errorf("the wait after failed passes went past its limit: %v", got)
	}
	if got := s.nextWait(8*runChecksInterval, true); got != runChecksBacklogWait {
		t.Errorf("after a pass the database let through, with every turn given, the wait is %v, want %v", got, runChecksBacklogWait)
	}
	// An interval shorter than the short wait is never made longer.
	quick := &RunChecksScheduler{Handlers: &Handlers{}, Interval: 20 * time.Millisecond}
	quick.noteTurns(runChecksPerPass)
	if got := quick.nextWait(quick.interval(), true); got != 20*time.Millisecond {
		t.Errorf("a pass with an interval of 20ms waits %v", got)
	}
}

// The pass's wait ends early when content its process saved comes due,
// and not before; a wait made longer by a pass the database failed is
// kept whole; and it ends, reporting so, when the pass is stopped.
func TestThePassWaitsLessOnlyForContentThatIsDue(t *testing.T) {
	ctx := context.Background()
	h := &Handlers{}
	s := &RunChecksScheduler{Handlers: h, Interval: time.Minute}

	h.runChecks.due.note(time.Now())
	start := time.Now()
	if !s.sleep(ctx, s.interval()) {
		t.Fatal("the wait reported that the pass was stopped")
	}
	if took := time.Since(start); took > 20*time.Second {
		t.Fatalf("with content already due the wait took %v of its minute", took)
	}

	// Noted while the pass waits, due a little later.
	h.runChecks.due.looked(time.Now())
	noted := make(chan struct{})
	go func() {
		defer close(noted)
		time.Sleep(40 * time.Millisecond)
		h.runChecks.due.note(time.Now().Add(80 * time.Millisecond))
	}()
	start = time.Now()
	if !s.sleep(ctx, s.interval()) {
		t.Fatal("the wait reported that the pass was stopped")
	}
	<-noted
	if took := time.Since(start); took < 120*time.Millisecond || took > 20*time.Second {
		t.Fatalf("with content noted 40ms into the wait and due 80ms later, the wait took %v", took)
	}

	// After a failed pass the wait is longer than the interval: kept.
	backoff := &RunChecksScheduler{Handlers: h, Interval: 40 * time.Millisecond}
	h.runChecks.due.note(time.Now())
	start = time.Now()
	if !backoff.sleep(ctx, 160*time.Millisecond) {
		t.Fatal("the wait reported that the pass was stopped")
	}
	if took := time.Since(start); took < 160*time.Millisecond {
		t.Fatalf("a wait of 160ms after a failed pass ended after %v", took)
	}

	// A stopped pass is told so even with content due at the same
	// moment. Both are ready each time, so many tries tell the two apart.
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	h.runChecks.due.note(time.Now())
	for try := 0; try < 40; try++ {
		if s.sleep(stopped, s.interval()) {
			t.Fatalf("the wait of a stopped pass reported that it was time for a pass (try %d)", try)
		}
	}
}

// A server whose pass looks once an hour still checks a run it saved
// already ended, and an event it saved to an ended run, once each has
// been quiet: the process notes when what it saved comes due.
func TestTheServerThatSavedLateContentChecksItWhenItComesDue(t *testing.T) {
	e := newContentEnv(t, "sqlite")
	e.h.runChecks.quiet = 50 * time.Millisecond
	run := e.run + "_tool"
	e.use(run)
	s := &RunChecksScheduler{Store: e.st, Handlers: e.h, Logger: e.h.Logger, Interval: time.Hour}
	s.Start(context.Background())
	defer func() {
		s.Shutdown()
		deadline := time.Now().Add(10 * time.Second)
		for !strings.Contains(e.logs.String(), "run_checks_scheduler: shutting down") && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
	}()
	checked := func(what string) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for e.state().FinishedAt.IsZero() {
			if time.Now().After(deadline) {
				t.Fatalf("%s was not checked though the pass was told when it came due", what)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	e.mustSend(e.h.HandleCreateExecution, http.MethodPost, "/executions",
		`{"execution_id":"`+run+`","status":"crashed","crash_signature":"sig-due","started_at":"2026-12-23T10:00:00Z","ended_at":"2026-12-23T10:00:01Z"}`)
	checked("the run saved already ended")
	if n := e.groups(store.FailureClassCrashes); n != 1 {
		t.Fatalf("%d crash groups, want 1", n)
	}
	e.mustSend(e.h.HandleIngestEvents, http.MethodPost, "/events", leakedKeyEvent(run, run+"_late", 1))
	if !e.state().FinishedAt.IsZero() {
		t.Fatal("the late event left the run marked as checked")
	}
	checked("the event saved after the run ended")
	if !strings.Contains(e.logs.String(), "events saved to runs that had ended; their end-of-run checks will run again") {
		t.Error("the log does not say that checks will run again for the late event")
	}
}

// savedEnded saves a crashed run already ended in the project, with its
// checks owed, and puts the moment its content came `ago` in the past.
func (x *turnsEnv) savedEnded(project string, ago time.Duration) string {
	x.t.Helper()
	run := fmt.Sprintf("%s_r%03d", project, len(x.runs[project]))
	ended := time.Now().UTC()
	in := runEndInput{Sent: run, Save: "saved-" + run, CrashSignatureSent: true}
	created, err := x.base.CreateEndedExecutionSent(context.Background(), &events.Execution{ExecutionID: run, ProjectID: project,
		Status: events.StatusCrashed, CrashSignature: "sig-" + run, StartedAt: ended.Add(-time.Minute), EndedAt: &ended}, "", in.encode())
	if err != nil || !created {
		x.t.Fatalf("save %s already ended: %v %v", run, created, err)
	}
	if ago > 0 {
		x.contentAgo(project, run, ago)
	}
	x.runs[project] = append(x.runs[project], run)
	return run
}

// A tool that saves every call as one finished run leaves all its runs
// to the pass. The pass's limits hold for them: 20 turns a pass,
// projects in turn, a project's longest quiet run first, and a run that
// is not yet quiet is not taken. After a pass that gave every turn the
// next one follows a second later, not a minute later.
func TestManyRunsSavedEndedAreCheckedInTurnWithinThePassLimit(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			x := newTurnsEnv(t, database)
			ctx := context.Background()
			tool, other := x.project+"_tool", x.project+"_z"
			for _, p := range []string{tool, other} {
				if err := x.base.CreateProject(ctx, &store.Project{ProjectID: p, Name: p, Tier: "hobby", CreatedAt: time.Now().UTC()}); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = x.base.DeleteProject(context.Background(), p) })
			}
			// 45 quiet runs, the later saved the longer quiet, so the
			// order of their ids is not the order of their turns; and 5
			// whose content has just come.
			for i := 0; i < 45; i++ {
				x.savedEnded(tool, time.Hour+time.Duration(i)*time.Minute)
			}
			for i := 0; i < 5; i++ {
				x.savedEnded(tool, 0)
			}
			x.savedEnded(other, 10*time.Minute)

			s := x.scheduler()
			finished := func(project string) int {
				t.Helper()
				attempts, done := x.tally(project)
				if attempts != 0 {
					t.Fatalf("%d turns of %s did not finish", attempts, project)
				}
				return done
			}
			x.pass(s)
			if a, b := finished(tool), finished(other); a != runChecksPerPass-1 || b != 1 {
				t.Fatalf("the first pass checked %d runs of the tool's project and %d of the other, want %d and 1", a, b, runChecksPerPass-1)
			}
			for i, run := range x.runs[tool] {
				state, err := x.base.GetRunChecks(ctx, run, tool)
				if err != nil {
					t.Fatal(err)
				}
				if longest := i >= 45-(runChecksPerPass-1) && i < 45; state.FinishedAt.IsZero() == longest {
					t.Fatalf("run %d of the tool's project: checked %v, want %v (the longest quiet first)", i, !state.FinishedAt.IsZero(), longest)
				}
			}
			if wait := s.nextWait(s.interval(), true); wait != runChecksBacklogWait {
				t.Fatalf("after a pass that gave every turn the next pass waits %v, want %v", wait, runChecksBacklogWait)
			}
			x.pass(s)
			if a := finished(tool); a != 2*runChecksPerPass-1 {
				t.Fatalf("after two passes %d runs of the tool's project are checked, want %d", a, 2*runChecksPerPass-1)
			}
			x.pass(s)
			if a := finished(tool); a != 45 {
				t.Fatalf("after three passes %d runs of the tool's project are checked, want the 45 quiet ones", a)
			}
			if wait := s.nextWait(s.interval(), true); wait != s.interval() {
				t.Fatalf("after a pass with turns to spare the next pass waits %v, want %v", wait, s.interval())
			}
			x.pass(s)
			if a := finished(tool); a != 45 {
				t.Fatalf("a pass took a run whose content had just come: %d checked, want 45", a)
			}
		})
	}
}
