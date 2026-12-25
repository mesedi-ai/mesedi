package api

// The background pass that finishes interrupted end-of-run checks
// (run_checks.go).
//
// A run whose end was saved but whose checks did not finish (the
// server stopped, the database failed part way, the checks reached
// their time limit) stays marked as awaiting its checks. This pass
// finds such runs and runs the checks again, the same way the request
// would have: from the run's saved row and saved input.
//
// It serves projects in turn, so one project's runs never stand in
// front of another project's:
//
//   - The projects that have runs to check form a ring, in the order of
//     their ids. A turn is one run of one project: that project's
//     longest waiting run. The pass goes along the ring giving each
//     project one turn, and keeps its place in the ring from one pass
//     to the next, so every project's turn comes however many projects
//     and runs there are.
//   - A project whose run's checks fail, by a database error or by
//     using their whole time limit, has had its turn like any other.
//     The pass goes on to the next project. The failing project is then
//     left alone for twice the pass's interval, and twice as long again
//     after each further failed turn, up to runChecksMaxWait, until one
//     of its runs is checked to the end (projectWait).
//
// The bound that follows: a run of one project waits, behind the runs
// of other projects, for at most one turn of each other project that
// has runs to check, however many runs those projects have and whether
// their checks finish or fail, and one interval more for every pass
// that ends before the run is reached. A pass ends after
// runChecksPerPass turns, or after looking at runChecksListsPerPass
// lists of runChecksPerPass projects, and the next goes on from the
// same place. One turn is at its longest the wait for memory and one
// set of checks, MemoryWait and runChecksTimeLimit, 6 minutes together,
// with the pass's few database calls around them and, when runs are
// sent to an OpenTelemetry collector, up to 30 seconds for that
// (emitRunTrace). Nothing in the bound grows with the number of runs a
// project has. It does grow with the number of projects that have runs
// to check: the pass checks one run at a time. A project left alone
// takes its other runs with it: they wait until its wait is over.
//
// It is bounded on every side:
//
//   - It looks once a minute, gives at most runChecksPerPass turns a
//     pass, reads the list of waiting runs at most runChecksListsPerPass
//     times a pass, and checks one run at a time. It looks sooner in two
//     cases only (sleep, nextWait): when content this process saved to
//     an ended run comes due, and runChecksBacklogWait after a pass that
//     gave every one of its turns, which is a pass that left runs
//     waiting. Neither shortens the longer wait after a pass the
//     database failed.
//   - A run is left alone until runChecksLease after its checks were
//     last started, so it never runs beside the request that ended the
//     run, and one run is tried at most once every lease. That holds
//     after checks that ended without finishing too: giving up the
//     lease does not change when they were last started. The database
//     judges that, by its own clock (store/run_checks.go).
//   - A run that received content after it ended (a run saved already
//     ended, an event saved to an ended run: run_checks_content.go) is
//     taken once that content has been quiet for runChecksQuiet,
//     whatever its last start, when no process holds it and no claim
//     has started its checks since the content came. After such a start
//     it is tried again like any run, once every lease.
//   - Each run's memory is taken from the server's budget before the
//     run is claimed, so a busy server spends no attempt. A run passed
//     over this way is not tried again in the same pass; its project's
//     next turn goes to its next run.
//   - When the database itself fails the pass, the pass stops and the
//     wait before the next one doubles, up to runChecksMaxWait, until a
//     pass goes through: a database that is failing is not hammered.
//     That is when the list cannot be read, a run's size cannot be
//     read, or a claim cannot be written. These are the pass's own
//     calls, the same for every run, and nothing a project sends can
//     make them fail. Checks that fail are not taken for this: they are
//     their project's matter, above.
//   - After runChecksMaxAttempts attempts a run is left as it is and an
//     error is logged. It stays visible: the run's detail and the
//     detector status route report it.
//
// Two server processes may run this pass at once. A run is claimed
// with one UPDATE (store.ClaimRunChecks), which only one of them wins.
// The claim puts this process's name on the run's lease, which every
// run end and every other pass respects (run_checks_lease.go), and the
// checks give the lease up when they end. Each process keeps its own
// place in the ring and its own waits for failing projects.
//
// Running a run's checks a second time is safe for what they save: a
// finding links a run to its group once, however often it is found.
// What a second time can repeat is listed in backend/README.md.

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"mesedi/backend/internal/store"
)

const (
	// runChecksInterval is how often the pass looks for runs.
	runChecksInterval = time.Minute
	// runChecksPerPass is the most turns one pass gives, and the most
	// projects one reading of the list covers.
	runChecksPerPass = 20
	// runChecksListsPerPass is the most times one pass reads the list of
	// waiting runs: enough to look at 800 projects, most of which must
	// then be projects left alone after failed turns.
	runChecksListsPerPass = 2 * runChecksPerPass
	// runChecksMaxWait is the longest wait between passes while the
	// database keeps failing them, and the longest a project whose
	// checks keep failing is left alone.
	runChecksMaxWait = 15 * time.Minute
	// runChecksBacklogWait is the wait before the next pass after a pass
	// that gave every one of its turns. Such a pass stopped at its limit
	// with runs still waiting, so the next one goes on where it stopped
	// without a minute's wait. A tool that saves each call as one
	// finished run sends every run's checks to the pass; a minute
	// between passes would check 20 of them a minute at most.
	runChecksBacklogWait = time.Second
)

// RunChecksScheduler runs the pass. Start it once; it stops when its
// context ends or Shutdown is called.
type RunChecksScheduler struct {
	Store    store.Store
	Handlers *Handlers
	Logger   *slog.Logger

	// Interval is how often the pass runs; runChecksInterval when zero.
	Interval time.Duration
	// Lease is how long a started set of checks is left alone;
	// runChecksLease when zero. Tests shorten it.
	Lease time.Duration
	// MemoryWait is how long the pass waits for memory for one run
	// before leaving it to the next pass; digestMemoryWait when zero.
	MemoryWait time.Duration

	once   sync.Once
	cancel context.CancelFunc

	// mu guards what the pass keeps from one pass to the next.
	mu sync.Mutex
	// after is the pass's place in the ring: the id of the last project
	// it looked at, empty at the ring's start.
	after string
	// waits holds the projects left alone after failed turns.
	waits map[string]projectWait // max: one entry per project whose last turn failed; dropped when a turn of it succeeds, and runChecksMaxWait after its wait ended
	// now replaces the clock the waits are counted on when a test sets
	// it. It measures lengths of time on this process only.
	now func() time.Time
	// tookAll is whether the last pass gave every one of its turns.
	tookAll bool
}

// projectWait is how long a project whose run's checks failed is left
// alone by this process's pass.
type projectWait struct {
	wait  time.Duration // the length of the wait now running
	until time.Time     // when it ends
}

// Start launches the worker goroutine. Idempotent.
func (s *RunChecksScheduler) Start(ctx context.Context) {
	s.once.Do(func() {
		runCtx, cancel := context.WithCancel(ctx)
		s.cancel = cancel
		go s.run(runCtx)
	})
}

// Shutdown cancels the run context. Safe to call multiple times.
func (s *RunChecksScheduler) Shutdown() {
	if s.cancel != nil {
		s.cancel()
	}
}

func (s *RunChecksScheduler) interval() time.Duration {
	if s.Interval > 0 {
		return s.Interval
	}
	return runChecksInterval
}

func (s *RunChecksScheduler) lease() time.Duration {
	if s.Lease > 0 {
		return s.Lease
	}
	return runChecksLease
}

func (s *RunChecksScheduler) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *RunChecksScheduler) run(ctx context.Context) {
	s.Logger.Info("run_checks_scheduler: started", "interval", s.interval().String())
	wait := s.interval()
	for {
		if !s.sleep(ctx, wait) {
			s.Logger.Info("run_checks_scheduler: shutting down")
			return
		}
		wait = s.nextWait(wait, s.Pass(ctx))
	}
}

// sleep waits for the next pass and reports false when ctx has ended,
// whatever else is due by then. The wait is `wait`, and less when
// content this process saved to an ended run comes due sooner
// (runChecksDue). A wait made longer by a pass the database failed is
// kept whole: nothing brings that look forward.
func (s *RunChecksScheduler) sleep(ctx context.Context, wait time.Duration) bool {
	due := &s.Handlers.runChecks.due
	changed := due.signal()
	whole := time.NewTimer(wait)
	defer whole.Stop()
	for {
		// sooner fires when noted content comes due; without any it
		// does not fire before the whole wait is over.
		sooner := time.NewTimer(wait)
		if at, ok := due.next(); ok && wait <= s.interval() {
			sooner.Reset(time.Until(at))
		}
		select {
		case <-ctx.Done():
			sooner.Stop()
			return false
		case <-whole.C:
			sooner.Stop()
			return ctx.Err() == nil
		case <-sooner.C:
			return ctx.Err() == nil
		case <-changed:
			// Content was noted while waiting: look when it comes due.
			sooner.Stop()
		}
	}
}

// nextWait is the wait before the next pass. After a pass the database
// let through it is the interval, or runChecksBacklogWait when that
// pass gave every one of its turns. After a pass the database failed
// it is twice the last wait, counted from no less than the interval,
// up to runChecksMaxWait.
func (s *RunChecksScheduler) nextWait(last time.Duration, passed bool) time.Duration {
	if passed {
		if s.gaveEveryTurn() && runChecksBacklogWait < s.interval() {
			return runChecksBacklogWait
		}
		return s.interval()
	}
	if last < s.interval() {
		last = s.interval()
	}
	if last *= 2; last > runChecksMaxWait {
		last = runChecksMaxWait
	}
	return last
}

// gaveEveryTurn reports whether the last pass gave every one of its
// turns, and noteTurns records how many a pass gave.
func (s *RunChecksScheduler) gaveEveryTurn() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tookAll
}

func (s *RunChecksScheduler) noteTurns(turns int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tookAll = turns >= runChecksPerPass
}

// quiet is how long late content must have been quiet before the pass
// takes its run.
func (s *RunChecksScheduler) quiet() time.Duration {
	return s.Handlers.runChecks.quietFor()
}

// left reports whether the project is being left alone after a failed
// turn.
func (s *RunChecksScheduler) left(projectID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := s.waits[projectID]
	return ok && s.clock().Before(w.until)
}

// leave starts the project's next wait after a failed turn: twice the
// pass's interval the first time, then twice the wait before, up to
// runChecksMaxWait.
func (s *RunChecksScheduler) leave(projectID string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waits == nil {
		s.waits = make(map[string]projectWait) // max: see the field
	}
	wait := s.waits[projectID].wait
	if wait < s.interval() {
		wait = s.interval()
	}
	if wait *= 2; wait > runChecksMaxWait {
		wait = runChecksMaxWait
	}
	s.waits[projectID] = projectWait{wait: wait, until: s.clock().Add(wait)}
	return wait
}

// serve ends the project's wait: one of its runs was checked to the
// end.
func (s *RunChecksScheduler) serve(projectID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.waits, projectID)
}

// forget drops the waits that ended more than runChecksMaxWait ago: a
// project that has failed no turn since starts over at the shortest
// wait, and the map holds no project for ever.
func (s *RunChecksScheduler) forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock()
	for id, w := range s.waits {
		if now.Sub(w.until) > runChecksMaxWait {
			delete(s.waits, id)
		}
	}
}

// place returns the pass's place in the ring, and setPlace keeps it.
func (s *RunChecksScheduler) place() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.after
}

func (s *RunChecksScheduler) setPlace(projectID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.after = projectID
}

// runChecksOutcome is how one run's turn in a pass ended.
type runChecksOutcome int

const (
	runChecksDone       runChecksOutcome = iota // checked and marked
	runChecksSkipped                            // not this pass's to check, or no memory yet
	runChecksFailed                             // tried, not finished
	runChecksNoDatabase                         // the pass's own database call failed
)

// Pass runs one pass: it goes along the ring of projects that have
// ended runs whose checks did not finish, one run of one project at a
// time, and gives up to runChecksPerPass turns. It reports false when the
// database failed one of the pass's own calls, so the caller waits
// longer before the next pass. Checks that fail do not make it report
// false: their project is left alone for a while, and the pass goes on.
func (s *RunChecksScheduler) Pass(ctx context.Context) bool {
	s.forget()
	// Content noted as due by now is this pass's to find.
	s.Handlers.runChecks.due.looked(time.Now())
	// The runs passed over in this pass, so a project's next turn goes
	// to its next run.
	passed := make(map[string]bool) // max: runChecksPerPass entries, one per turn; dropped when the pass ends
	// lapFromStart is whether the lap now under way began at the ring's
	// start; lapTurns counts the turns given in it.
	turns, lapTurns, lapFromStart := 0, 0, s.place() == ""
	defer func() { s.noteTurns(turns) }()
	for lists := 0; lists < runChecksListsPerPass && turns < runChecksPerPass && ctx.Err() == nil; lists++ {
		page := store.RunChecksPage{AfterProject: s.place(), Projects: runChecksPerPass, PerProject: runChecksPerPass, Quiet: s.quiet()}
		refs, err := s.Store.ListRunsAwaitingChecks(ctx, s.lease(), runChecksMaxAttempts, page)
		if err != nil {
			s.Logger.Warn("run_checks_scheduler: listing runs awaiting their checks failed", "error", err.Error())
			return false
		}
		projects := 0
		for len(refs) > 0 && turns < runChecksPerPass && ctx.Err() == nil {
			// One project's runs, longest waiting first.
			projectID, n := refs[0].ProjectID, 1
			for n < len(refs) && refs[n].ProjectID == projectID {
				n++
			}
			mine := refs[:n]
			refs = refs[n:]
			projects++
			s.setPlace(projectID)
			if s.left(projectID) {
				continue
			}
			ref, ok := firstNotPassed(mine, passed)
			if !ok {
				continue
			}
			turns++
			lapTurns++
			switch s.checkOne(ctx, ref) {
			case runChecksDone:
				s.serve(projectID)
			case runChecksSkipped:
				passed[runChecksKey(ref.ProjectID, ref.ExecutionID)] = true
			case runChecksFailed:
				wait := s.leave(projectID)
				s.Logger.Warn("run_checks_scheduler: a run's checks failed; its project is left alone for a while, and other projects' runs go on",
					"execution_id", ref.ExecutionID, "project_id", projectID, "wait", wait.String())
			case runChecksNoDatabase:
				return false
			}
		}
		if len(refs) > 0 || projects == runChecksPerPass {
			// The turns ran out, or the ring goes on past this list.
			continue
		}
		// The ring's end. A whole lap that gave no turn leaves nothing
		// for this pass: every project is left alone, or its runs were
		// passed over.
		s.setPlace("")
		if lapFromStart && lapTurns == 0 {
			return true
		}
		lapTurns, lapFromStart = 0, true
	}
	return true
}

// firstNotPassed is the first of one project's waiting runs that this
// pass has not passed over.
func firstNotPassed(mine []store.RunChecksRef, passed map[string]bool) (store.RunChecksRef, bool) {
	for _, ref := range mine {
		if !passed[runChecksKey(ref.ProjectID, ref.ExecutionID)] {
			return ref, true
		}
	}
	return store.RunChecksRef{}, false
}

// checkOne claims one run and runs its checks to the end.
func (s *RunChecksScheduler) checkOne(ctx context.Context, ref store.RunChecksRef) runChecksOutcome {
	h := s.Handlers
	key := runChecksKey(ref.ProjectID, ref.ExecutionID)
	if h.runChecks.busy(key) {
		return runChecksSkipped
	}
	// Memory first, so no attempt is spent on a run the budget has no
	// room for yet. The account lives as long as the checks.
	wait := s.MemoryWait
	if wait <= 0 {
		wait = digestMemoryWait
	}
	acct := newMemAccount(ref.ProjectID)
	if _, ok, err := takeRunRead(ctx, s.Store, acct, ref.ExecutionID, ref.ProjectID, false, runEndReadFactor, wait); err != nil {
		acct.close()
		s.Logger.Warn("run_checks_scheduler: reading a run's size failed",
			"execution_id", ref.ExecutionID, "error", err.Error())
		return runChecksNoDatabase
	} else if !ok {
		acct.close()
		s.Logger.Warn("run_checks_scheduler: the server's memory budget stayed in use; the run waits for the next pass",
			"execution_id", ref.ExecutionID)
		return runChecksSkipped
	}

	unlock := h.runChecks.lockRun(key)
	// The database stamps the claim and judges the lease by its own
	// clock; this process says only how long a lease lasts. The checks'
	// time limit is counted on this process's clock from before the
	// claim, so it ends before the lease the claim stamps does.
	deadline := time.Now().Add(h.runChecks.timeLimit())
	claim := store.RunChecksClaim{Holder: h.runChecks.holder(), Length: s.lease(), Quiet: s.quiet()}
	state, claimed, err := s.Store.ClaimRunChecks(ctx, ref, claim, runChecksMaxAttempts)
	if err != nil || !claimed {
		unlock()
		acct.close()
		if err != nil {
			s.Logger.Warn("run_checks_scheduler: claiming a run failed",
				"execution_id", ref.ExecutionID, "error", err.Error())
			return runChecksNoDatabase
		}
		// Finished meanwhile, saved again, or claimed by another
		// process.
		return runChecksSkipped
	}
	run := &runChecksRun{
		input:    state.Input,
		deadline: deadline,
		acct:     acct,
		done:     make(chan struct{}), // max: one per claimed run, closed when its checks end
		held:     true,
		started:  true,
	}
	if err := json.Unmarshal([]byte(state.Input), &run.in); err != nil {
		h.releaseRunChecks(ref.ProjectID, ref.ExecutionID)
		unlock()
		acct.close()
		s.Logger.Error("run_checks_scheduler: a run's saved checks input cannot be read; its checks cannot run",
			"execution_id", ref.ExecutionID, "project_id", ref.ProjectID, "attempt", state.Attempts, "error", err.Error())
		return runChecksSkipped
	}
	if !h.runChecks.claim(key, run) {
		// A run end for this run came to this process meanwhile and
		// waits here for the lease: it is given up to that one.
		h.releaseRunChecks(ref.ProjectID, ref.ExecutionID)
		unlock()
		acct.close()
		return runChecksSkipped
	}
	unlock()

	// In this goroutine, one run at a time. It gives back the account.
	h.runChecksWorker(ref.ProjectID, ref.ExecutionID, run)
	if run.finished {
		s.Logger.Info("run_checks_scheduler: finished a run's checks",
			"execution_id", ref.ExecutionID, "project_id", ref.ProjectID, "attempt", state.Attempts)
		return runChecksDone
	}
	if h.overtakenByContent(ref.ProjectID, ref.ExecutionID, state.Input) {
		// Not a failed turn: the checks ran to their end, and content
		// that reached the run meanwhile owes it another set. The run
		// waits for its quiet time like any other, and its project is
		// not left alone for it.
		s.Logger.Info("run_checks_scheduler: content reached a run while its checks ran; they will run again",
			"execution_id", ref.ExecutionID, "project_id", ref.ProjectID)
		return runChecksSkipped
	}
	if state.Attempts >= runChecksMaxAttempts {
		s.Logger.Error("run_checks_scheduler: giving up on a run's checks after the last attempt; the run stays marked as not checked",
			"execution_id", ref.ExecutionID, "project_id", ref.ProjectID, "attempts", state.Attempts)
	}
	return runChecksFailed
}
