package api

// Whose turn it is in the background pass (run_checks_scheduler.go)
// when several projects have runs to check: one project's runs, however
// many and however they fail, do not stand in front of another
// project's. Each test makes its own projects beside the harness's,
// leaves ended and unchecked runs in them as a server that stopped
// would, and runs whole passes over them, on SQLite and, when
// MESEDI_TEST_POSTGRES_DSN is set, on Postgres.
//
// Nothing here is timed. What a pass did is counted from the runs'
// saved state: an attempt is a turn that did not finish, and a finished
// mark is a turn that did.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// turnStore is the store a pass and its checks go through in these
// tests. It shows the pass the runs of this test's projects only, as
// if the database held no others (on Postgres other tests' runs are in
// the same database), and it makes chosen projects' checks fail and
// chosen calls of the pass itself fail.
type turnStore struct {
	store.Store
	own string // every project of this test starts with it
	h   *Handlers

	mu sync.Mutex
	// failing holds the projects whose crash grouping fails, so their
	// checks end at once without finishing.
	failing map[string]bool // max: the projects one test makes
	// limited holds the projects whose checks stay at their first read
	// until their time limit stops them. The limit is short for them
	// only: every other project's checks have the real one.
	limited map[string]bool // max: the projects one test makes
	// failList, failSize and failClaim make the pass's own calls fail.
	failList, failSize, failClaim bool
	lists, sizes, claims          int
}

func (s *turnStore) set(f func(s *turnStore)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

// ListRunsAwaitingChecks is the real list with every project that is
// not this test's taken out, a page of this test's projects at a time.
func (s *turnStore) ListRunsAwaitingChecks(ctx context.Context, lease time.Duration, maxAttempts int, page store.RunChecksPage) ([]store.RunChecksRef, error) {
	s.mu.Lock()
	s.lists++
	fail := s.failList
	s.mu.Unlock()
	if fail {
		return nil, errHookStore
	}
	var own []store.RunChecksRef
	projects := 0
	for {
		refs, err := s.Store.ListRunsAwaitingChecks(ctx, lease, maxAttempts, page)
		if err != nil || len(refs) == 0 {
			return own, err
		}
		last := ""
		for _, ref := range refs {
			mine := strings.HasPrefix(ref.ProjectID, s.own)
			if ref.ProjectID != last {
				if mine && projects == page.Projects {
					return own, nil
				}
				if last = ref.ProjectID; mine {
					projects++
				}
			}
			if mine {
				own = append(own, ref)
			}
		}
		page.AfterProject = last
	}
}

// RunEventSize is the pass's read of a run's size, made before it
// claims the run. It is where this store sets the time limit the run's
// checks will have: short for a project in limited, the real one for
// every other. The pass checks one run at a time, in one goroutine, so
// nothing else reads the limit meanwhile.
func (s *turnStore) RunEventSize(ctx context.Context, executionID, projectID string, digestOnly bool) (store.RunSize, error) {
	s.mu.Lock()
	s.sizes++
	fail, limited := s.failSize, s.limited[projectID]
	s.mu.Unlock()
	if fail {
		return store.RunSize{}, errHookStore
	}
	s.h.runChecks.limit = 0
	if limited {
		s.h.runChecks.limit = 60 * time.Millisecond
	}
	return s.Store.RunEventSize(ctx, executionID, projectID, digestOnly)
}

func (s *turnStore) ClaimRunChecks(ctx context.Context, ref store.RunChecksRef, claim store.RunChecksClaim, maxAttempts int) (store.RunChecks, bool, error) {
	s.mu.Lock()
	s.claims++
	fail := s.failClaim
	s.mu.Unlock()
	if fail {
		return store.RunChecks{}, false, errHookStore
	}
	return s.Store.ClaimRunChecks(ctx, ref, claim, maxAttempts)
}

// ListModelsForExecution is the checks' first read. For a project in
// limited it does not come back until the checks' own time limit ends
// it.
func (s *turnStore) ListModelsForExecution(ctx context.Context, executionID, projectID string) ([]string, error) {
	s.mu.Lock()
	limited := s.limited[projectID]
	s.mu.Unlock()
	if limited {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.Store.ListModelsForExecution(ctx, executionID, projectID)
}

func (s *turnStore) GroupCrashedExecution(ctx context.Context, executionID, projectID, signature string) (bool, error) {
	s.mu.Lock()
	fail := s.failing[projectID]
	s.mu.Unlock()
	if fail {
		return false, errHookStore
	}
	return s.Store.GroupCrashedExecution(ctx, executionID, projectID, signature)
}

// turnsEnv is the harness's database and handler with more projects in
// it, each with runs left ended and unchecked.
type turnsEnv struct {
	*runEndEnv
	ts   *turnStore
	runs map[string][]string // max: the projects one test makes, each with the runs it left
}

func newTurnsEnv(t *testing.T, database string) *turnsEnv {
	t.Helper()
	e := newRunEndEnv(t, database)
	x := &turnsEnv{runEndEnv: e, runs: make(map[string][]string)}
	x.ts = &turnStore{Store: e.st, own: e.project + "_", h: e.h,
		failing: make(map[string]bool), limited: make(map[string]bool)}
	e.h.Store = x.ts
	return x
}

// leave makes a project, named by the harness's project and suffix,
// with n crashed runs whose ends a server saved before it stopped: the
// checks of each are owed and were last started at least `ago` before
// now, the first run's the longest ago. It returns the project's id.
func (x *turnsEnv) leave(suffix string, n int, ago time.Duration) string {
	x.t.Helper()
	ctx := context.Background()
	project := x.project + "_" + suffix
	if err := x.base.CreateProject(ctx, &store.Project{ProjectID: project, Name: suffix, Tier: "hobby", CreatedAt: time.Now().UTC()}); err != nil {
		x.t.Fatal(err)
	}
	x.t.Cleanup(func() { _ = x.base.DeleteProject(context.Background(), project) })
	x.runs[project] = nil
	x.more(project, n, ago)
	return project
}

// more leaves n more such runs in the project.
func (x *turnsEnv) more(project string, n int, ago time.Duration) {
	x.t.Helper()
	ctx := context.Background()
	have := len(x.runs[project])
	for i := 0; i < n; i++ {
		run := fmt.Sprintf("%s_r%03d", project, have+i)
		ended := time.Now().UTC()
		if err := x.base.CreateExecution(ctx, &events.Execution{ExecutionID: run, ProjectID: project,
			Status: events.StatusStarted, StartedAt: ended.Add(-time.Minute)}); err != nil {
			x.t.Fatal(err)
		}
		in := runEndInput{Sent: run, CrashSignatureSent: true}
		if _, err := x.base.SaveRunEnd(ctx, &events.Execution{ExecutionID: run, ProjectID: project,
			Status: events.StatusCrashed, CrashSignature: "sig-" + run, EndedAt: &ended}, in.encode(),
			store.RunEndLease{Holder: "srv_stopped"}); err != nil {
			x.t.Fatal(err)
		}
		x.stampRunAgo(project, run, ago+time.Duration(n-i)*time.Minute)
		x.runs[project] = append(x.runs[project], run)
	}
}

// tally counts, over the project's runs, the turns that did not finish
// (each is one counted attempt) and the runs checked to the end.
func (x *turnsEnv) tally(project string) (attempts, finished int) {
	x.t.Helper()
	for _, run := range x.runs[project] {
		state, err := x.base.GetRunChecks(context.Background(), run, project)
		if err != nil {
			x.t.Fatal(err)
		}
		if !state.FinishedAt.IsZero() {
			finished++
			continue
		}
		attempts += state.Attempts
	}
	return attempts, finished
}

// scheduler is a pass with the real interval, lease and limits.
func (x *turnsEnv) scheduler() *RunChecksScheduler {
	return &RunChecksScheduler{Store: x.ts, Handlers: x.h, Logger: x.h.Logger}
}

// pass runs one pass, which the database must let through.
func (x *turnsEnv) pass(s *RunChecksScheduler) {
	x.t.Helper()
	if !s.Pass(context.Background()) {
		x.t.Fatal("a pass whose own database calls all worked reported that the database failed it, so the next pass would wait longer")
	}
}

// One project's runs whose checks fail, at once or by using their whole
// time limit, do not delay another project's waiting run by more than
// one turn, however many of them there are and however much longer
// they have waited: the other project's run is checked in the same
// pass, and the failing project gets one turn in it, not one for each
// of its runs. The failing project is then left alone for a while.
func TestFailingRunsOfOneProjectDoNotDelayAnotherProjectsChecks(t *testing.T) {
	for _, database := range runEndDatabases() {
		for _, how := range []string{"fail at once", "use their whole time limit"} {
			for _, k := range []int{1, 5, 12, 30} {
				for _, first := range []string{"failing project first", "other project first"} {
					t.Run(fmt.Sprintf("%s/checks %s/%d failing runs/%s", database, how, k, first), func(t *testing.T) {
						x := newTurnsEnv(t, database)
						// The pass takes the projects in the order of
						// their ids: try both orders.
						bad, good := "a", "b"
						if first == "other project first" {
							bad, good = "b", "a"
						}
						// Every failing run has waited longer than the
						// other project's one run.
						poison := x.leave(bad, k, 2*time.Hour)
						victim := x.leave(good, 1, 30*time.Minute)
						if how == "fail at once" {
							x.ts.set(func(s *turnStore) { s.failing[poison] = true })
						} else {
							// The pass reads a run's size only when the
							// server has a memory budget.
							withUploadMemory(t, 64)
							resetTurns(t)
							x.ts.set(func(s *turnStore) { s.limited[poison] = true })
						}

						s := x.scheduler()
						x.pass(s)
						if _, finished := x.tally(victim); finished != 1 {
							t.Fatalf("after one pass the other project's run is not checked: it waits behind %d runs of a project whose checks fail", k)
						}
						if attempts, finished := x.tally(poison); attempts != 1 || finished != 0 {
							t.Fatalf("one pass gave the failing project %d turns and finished %d of its runs, want 1 turn and none finished", attempts, finished)
						}
						if !s.left(poison) || s.left(victim) {
							t.Fatalf("after the pass the failing project is left alone: %v, the other: %v; want true and false", s.left(poison), s.left(victim))
						}
						// The next pass, a moment later, gives the failing
						// project no turn at all.
						x.pass(s)
						if attempts, _ := x.tally(poison); attempts != 1 {
							t.Errorf("the failing project had %d turns after a second pass, want still 1: it is to be left alone", attempts)
						}
						if how != "fail at once" {
							if logs := x.logs.String(); !strings.Contains(logs, "stopped at their time limit") && !strings.Contains(logs, "context deadline exceeded") {
								t.Error("the failing project's checks did not end at their time limit")
							}
						}
						if !strings.Contains(x.logs.String(), "its project is left alone for a while") {
							t.Error("nothing was logged about the project left alone")
						}
					})
				}
			}
		}
	}
}

// More projects have runs to check than one pass gives turns. The pass
// keeps its place from one pass to the next, so every project gets its
// first turn before any gets a second: 25 projects whose checks fail
// and 3 whose checks work have all had exactly one turn after two
// passes, wherever the 3 come in the order. The failing ones are then
// left alone, so a third pass gives no turn.
func TestEveryProjectGetsItsTurnWhenMoreWaitThanOnePassServes(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			x := newTurnsEnv(t, database)
			var poison, victims []string
			for i := 0; i < 25; i++ {
				p := x.leave(fmt.Sprintf("m%02d", i), 2, 2*time.Hour)
				poison = append(poison, p)
				x.ts.set(func(s *turnStore) { s.failing[p] = true })
			}
			// One before them all, one among them, one after them all.
			for _, suffix := range []string{"a", "m12x", "z"} {
				victims = append(victims, x.leave(suffix, 1, 30*time.Minute))
			}
			turns := func() (failed, finished int) {
				t.Helper()
				for _, p := range append(append([]string{}, poison...), victims...) {
					a, f := x.tally(p)
					if a > 1 {
						t.Fatalf("project %s had %d turns before every project had its first", p, a)
					}
					failed, finished = failed+a, finished+f
				}
				return failed, finished
			}

			s := x.scheduler()
			x.pass(s)
			if failed, finished := turns(); failed+finished != runChecksPerPass {
				t.Fatalf("the first pass gave %d turns (%d failed, %d finished), want %d", failed+finished, failed, finished, runChecksPerPass)
			}
			x.pass(s)
			if failed, finished := turns(); failed != len(poison) || finished != len(victims) {
				t.Fatalf("after two passes %d failing projects had a turn and %d runs of the others were checked, want %d and %d", failed, finished, len(poison), len(victims))
			}
			_, lists, _ := x.counts()
			x.pass(s)
			if failed, finished := turns(); failed != len(poison) || finished != len(victims) {
				t.Errorf("a third pass gave more turns (%d failed, %d finished): the failing projects are to be left alone", failed, finished)
			}
			// A pass that finds every project left alone looks at each once
			// and stops: two readings of the list for 25 projects.
			if _, after, _ := x.counts(); after-lists != 2 {
				t.Errorf("a pass with every project left alone read the list %d times, want 2", after-lists)
			}
		})
	}
}

func (x *turnsEnv) counts() (sizes, lists, claims int) {
	x.ts.mu.Lock()
	defer x.ts.mu.Unlock()
	return x.ts.sizes, x.ts.lists, x.ts.claims
}

// A project whose checks keep failing is left alone for twice the
// pass's interval after its first failed turn and twice as long again
// after each further one, up to 15 minutes. One run of it checked to
// the end clears that. So does a long quiet: a wait that ended more
// than 15 minutes ago is forgotten, and the next failed turn starts at
// the shortest wait.
func TestAProjectWhoseChecksKeepFailingIsLeftAloneLongerEachTime(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			x := newTurnsEnv(t, database)
			poison := x.leave("a", 14, 2*time.Hour)
			x.ts.set(func(s *turnStore) { s.failing[poison] = true })
			s := x.scheduler()
			// The pass counts its waits on this clock, which only the
			// test moves.
			now := time.Now()
			s.now = func() time.Time { return now }
			want := 0
			// after moves the clock on and runs a pass; turn says whether
			// the project is to get a turn in it, which fails.
			after := func(d time.Duration, turn bool) {
				t.Helper()
				now = now.Add(d)
				x.pass(s)
				if turn {
					want++
				}
				if attempts, _ := x.tally(poison); attempts != want {
					t.Fatalf("%d failed turns so far, want %d (the pass %v after the one before)", attempts, want, d)
				}
			}
			after(0, true)
			for _, wait := range []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, runChecksMaxWait, runChecksMaxWait} {
				after(wait-time.Second, false)
				after(time.Second, true)
			}

			// The checks work again. The project's next turn, when its
			// wait is over, finishes a run, and that ends the waiting:
			// the same pass goes on to the project's other runs, all 8
			// that no failed turn started inside the last lease.
			x.ts.set(func(s *turnStore) { s.failing[poison] = false })
			finished := func(n int) {
				t.Helper()
				if _, got := x.tally(poison); got != n {
					t.Fatalf("%d of the project's runs are checked, want %d", got, n)
				}
			}
			after(runChecksMaxWait-time.Second, false)
			finished(0)
			now = now.Add(time.Second)
			x.pass(s)
			finished(8)
			if s.left(poison) {
				t.Fatal("the project is still left alone after its runs were checked to the end")
			}

			// They fail again: the wait starts over at its shortest.
			x.more(poison, 6, 2*time.Hour)
			x.ts.set(func(s *turnStore) { s.failing[poison] = true })
			after(0, true)
			after(2*time.Minute-time.Second, false)
			after(time.Second, true)
			// Left for 4 minutes now. A quiet of the 4 minutes and more
			// than 15 after them: the next failed turn is followed by
			// the shortest wait again, not by 8 minutes.
			after(4*time.Minute+runChecksMaxWait+time.Second, true)
			after(2*time.Minute-time.Second, false)
			after(time.Second, true)
		})
	}
}

// The wait before the next pass grows only when the database fails the
// pass's own calls: the list of waiting runs, a run's size, a claim.
// The pass then stops at once, asking the database for nothing more.
// These are calls nothing a project sends can make fail, so no project
// can slow the pass for the others this way.
func TestThePassWaitsLongerOnlyWhenTheDatabaseFailsItsOwnCalls(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			withUploadMemory(t, 64)
			resetTurns(t)
			x := newTurnsEnv(t, database)
			projects := []string{x.leave("a", 2, time.Hour), x.leave("b", 2, time.Hour), x.leave("c", 2, time.Hour)}
			untouched := func(what string) {
				t.Helper()
				for _, p := range projects {
					if attempts, finished := x.tally(p); attempts != 0 || finished != 0 {
						t.Fatalf("a pass stopped by %s still started checks in %s (%d attempts, %d finished)", what, p, attempts, finished)
					}
				}
			}
			s := x.scheduler()
			ctx := context.Background()

			x.ts.set(func(s *turnStore) { s.failList = true })
			if s.Pass(ctx) {
				t.Fatal("a pass that could not read the list of waiting runs reported that the database let it through")
			}
			if sizes, lists, claims := x.counts(); lists != 1 || sizes != 0 || claims != 0 {
				t.Fatalf("after the list failed the pass made %d list, %d size and %d claim calls, want 1, 0 and 0", lists, sizes, claims)
			}
			untouched("a failed list")

			x.ts.set(func(s *turnStore) { s.failList, s.failSize = false, true })
			if s.Pass(ctx) {
				t.Fatal("a pass that could not read a run's size reported that the database let it through")
			}
			if sizes, lists, claims := x.counts(); lists != 2 || sizes != 1 || claims != 0 {
				t.Fatalf("after a size read failed the pass had made %d list, %d size and %d claim calls in all, want 2, 1 and 0", lists, sizes, claims)
			}
			untouched("a failed size read")

			x.ts.set(func(s *turnStore) { s.failSize, s.failClaim = false, true })
			if s.Pass(ctx) {
				t.Fatal("a pass that could not claim a run reported that the database let it through")
			}
			if sizes, lists, claims := x.counts(); lists != 3 || sizes != 2 || claims != 1 {
				t.Fatalf("after a claim failed the pass had made %d list, %d size and %d claim calls in all, want 3, 2 and 1", lists, sizes, claims)
			}
			untouched("a failed claim")
			for _, p := range projects {
				if s.left(p) {
					t.Errorf("project %s is left alone though none of its checks failed: the database failed the pass", p)
				}
			}
			if held := uploadMemoryHeld(ctx); held != 0 {
				t.Errorf("%d bytes of the memory budget still held after the stopped passes", held)
			}

			// The database works again: one pass takes the three
			// projects twice and checks every run.
			x.ts.set(func(s *turnStore) { s.failClaim = false })
			x.pass(s)
			for _, p := range projects {
				if _, finished := x.tally(p); finished != 2 {
					t.Errorf("%d of project %s's 2 runs are checked after the database worked again", finished, p)
				}
			}
		})
	}

	// The wait itself: doubled after each pass the database failed, up
	// to 15 minutes, and back to the interval after one it let through.
	s := &RunChecksScheduler{}
	wait := s.interval()
	for _, want := range []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, runChecksMaxWait, runChecksMaxWait} {
		if wait = s.nextWait(wait, false); wait != want {
			t.Fatalf("after a failed pass the next wait is %v, want %v", wait, want)
		}
	}
	if wait = s.nextWait(wait, true); wait != runChecksInterval {
		t.Fatalf("after a pass that went through the next wait is %v, want %v", wait, runChecksInterval)
	}
}

// A run the server's memory budget has no room for yet is passed over
// without an attempt, and holds up neither the other runs of its own
// project nor any other project: in the same pass its project's next
// run and the other project's run are checked.
func TestARunPassedOverForMemoryHoldsUpNoOtherRun(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			withUploadMemory(t, 4)
			resetTurns(t)
			x := newTurnsEnv(t, database)
			ctx := context.Background()
			a := x.leave("a", 2, time.Hour)
			b := x.leave("b", 1, time.Hour)
			// The first run of project a, its longest waiting, is large.
			large := x.runs[a][0]
			var saved []events.Event
			for i := 1; i <= 8; i++ {
				payload := fmt.Sprintf(`{"tool_name":"t","return_value":%q}`, strings.Repeat("r", 20<<10))
				saved = append(saved, events.Event{EventID: fmt.Sprintf("%s_e%d", large, i), ExecutionID: large,
					EventType: events.EventTypeToolCall, Sequence: i, Timestamp: time.Now().UTC(), Payload: []byte(payload)})
			}
			if err := x.base.SaveEvents(ctx, a, saved); err != nil {
				t.Fatal(err)
			}
			cost, err := runReadCost(ctx, x.base, large, a, false, runEndReadFactor)
			if err != nil || cost < 256<<10 || cost > 3<<20 {
				t.Fatalf("the large run's checks cost %d bytes (%v), want between 256 KB and 3 MB", cost, err)
			}
			// Another party holds all of the budget but half of what the
			// large run needs, for as long as the pass runs.
			other := newMemAccount("proj_other")
			defer other.close()
			if !other.take(4<<20 - cost/2) {
				t.Fatal("the budget refused the other party's memory")
			}

			s := x.scheduler()
			s.MemoryWait = 50 * time.Millisecond
			x.pass(s)
			state, err := x.base.GetRunChecks(ctx, large, a)
			if err != nil || state.Attempts != 0 || !state.FinishedAt.IsZero() {
				t.Fatalf("the run the budget had no room for: %+v %v, want no attempt and not checked", state, err)
			}
			if _, finished := x.tally(a); finished != 1 {
				t.Errorf("%d of the large run's project's other runs are checked, want 1", finished)
			}
			if _, finished := x.tally(b); finished != 1 {
				t.Errorf("the other project's run is not checked")
			}
			if s.left(a) {
				t.Error("the project is left alone as if its checks had failed, though its run only waits for memory")
			}

			// With the memory back, the next pass checks the large run.
			other.close()
			x.pass(s)
			if _, finished := x.tally(a); finished != 2 {
				t.Errorf("%d of project a's 2 runs are checked once the budget has room, want 2", finished)
			}
		})
	}
}
