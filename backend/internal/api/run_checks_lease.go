package api

// One run's checks run in one server process at a time (run_checks.go).
//
// Inside a process the registry keeps a run's sets of checks apart.
// Between the processes of one server the run's lease does: the name of
// the process running the checks, kept in the run's row with the time
// they were last started (store.RunChecks.Holder and AttemptedAt). A
// set of checks starts in a process only while the row names that
// process, and the row comes to name it in one of two statements, each
// of which only one process can win:
//
//   - the save of the run's end (store.SaveRunEnd), which takes the
//     lease when no other process holds it, and
//   - a claim (store.ClaimRunChecks), the same one the background pass
//     makes.
//
// The holder gives the lease up when its checks end: the finished mark
// ends it, and checks that end without the mark release it
// (store.ReleaseRunChecks). A holder that stopped without doing either
// is passed over once its last start is as old as runChecksLease.
//
// Whose clock: no process compares its own clock with a stamp another
// process wrote. The store stamps every lease and judges every lease
// with one clock, the database's on Postgres and the one machine's on
// SQLite (store/run_checks.go). A process tells the store only how
// long a lease lasts, and where it must decide here whether a lease is
// still live it reads the lease's age as the store measured it
// (store.RunChecks.LeaseAge, heldElsewhere). So a process whose clock
// is wrong, by minutes or by hours, takes no live lease and leaves no
// expired one standing. What a process does count on its own clock is
// a length of time only: the checks' time limit and the waits between
// looks.
//
// A run end that arrives while another process holds the lease:
//
//   - The same run end (the fingerprint the saved input carries) saves
//     nothing and starts nothing. It joins the save that process is
//     checking, which the saved input names, and its caller is answered
//     from the run's saved state, read every runChecksPoll: true when
//     the checks are marked finished for that very save, false when
//     they ended without the mark, when a later save of the run's end
//     replaced it (whatever that one's checks then did), when the
//     caller goes away, and when the time limit passes
//     (waitRunChecksElsewhere).
//   - A run end with other content is saved, replacing the input, and
//     leaves the holder's lease as it is. The holder's finished mark
//     then cannot apply: it names the input its checks ran for, and
//     every save writes an input no other save wrote (runEndInput.Save).
//     The new input's checks wait in this process, holding the memory
//     their request took, and start when a claim wins the lease after
//     the holder gave it up (awaitRunChecksLease). If this process
//     stops, or the wait passes the time limit, the background pass
//     runs them when the lease has expired.
//
// Attempts: the start a save makes itself is not counted, as before.
// Every start by a claim counts one against runChecksMaxAttempts,
// whether the background pass or a waiting request made it, and a claim
// is refused at the limit.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"mesedi/backend/internal/store"
)

// runChecksPoll is how often a run end waiting on another server
// process reads the run's saved state: one read of one row by its key.
const runChecksPoll = 500 * time.Millisecond

// runEndElsewhere is what the run's saved state says to a run end that
// this process is not already checking.
type runEndElsewhere int

const (
	// runEndLeaseOpen: no other process is running the run's checks.
	runEndLeaseOpen runEndElsewhere = iota
	// runEndHeldSame: another process is running them for this same
	// run end.
	runEndHeldSame
	// runEndHeldOther: another process is running them for a run end
	// with other content.
	runEndHeldOther
)

func (g *runChecksRegistry) leaseFor() time.Duration {
	if g.lease > 0 {
		return g.lease
	}
	return runChecksLease
}

func (g *runChecksRegistry) pollEvery() time.Duration {
	if g.poll > 0 {
		return g.poll
	}
	return runChecksPoll
}

// holder is this process's name as the holder of a run's lease: 96
// random bits, made on first use, so two processes of one server never
// share one.
func (g *runChecksRegistry) holder() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.id == "" {
		var b [12]byte
		_, _ = rand.Read(b[:]) // never fails: the runtime stops the program if the system has no randomness
		g.id = "srv_" + hex.EncodeToString(b[:])
	}
	return g.id
}

// nextSave names one save of a run's end: this process's name and a
// count, so no two saves by any process share one.
func (g *runChecksRegistry) nextSave() string {
	id := g.holder()
	g.mu.Lock()
	defer g.mu.Unlock()
	g.saves++
	return id + "." + strconv.FormatUint(g.saves, 10)
}

// heldElsewhere reports whether the run's saved state shows another
// process running its checks now: checks are owed, the row names a
// process that is not this one, and that process's last start is
// inside the lease. It is the reverse of the test the save and the
// claim make in the database, and reads the same clock: the lease's
// age as the store measured it when it read the row, not this
// process's clock against the stamp.
func (g *runChecksRegistry) heldElsewhere(state store.RunChecks) bool {
	return state.Input != "" && state.Holder != "" && state.Holder != g.holder() &&
		!state.AttemptedAt.IsZero() && state.LeaseAge < g.leaseFor()
}

// waitingState is whether run now holds the lease and when its wait
// for it ends.
func (g *runChecksRegistry) waitingState(run *runChecksRun) (started, held bool, deadline time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return run.started, run.held, run.deadline
}

// start marks run as started, with the lease held. When input is not
// empty the lease came from a claim, and the checks take the input and
// the deadline the claim gave. That input is the run's end as last
// saved: when another process saved it, the callers waiting here for
// their own save are told it was replaced.
func (g *runChecksRegistry) start(run *runChecksRun, in runEndInput, input string, deadline time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	run.held, run.started = true, true
	if input != "" {
		g.replace(run, in, input)
		run.deadline = deadline
	}
}

// savedRunEnd is the fingerprint a saved checks input carries and the
// name of the save that wrote it; each is empty when the input holds
// none.
func savedRunEnd(input string) (sent, save string) {
	var in struct {
		Sent string `json:"sent"`
		Save string `json:"save"`
	}
	if json.Unmarshal([]byte(input), &in) != nil {
		return "", ""
	}
	return in.Sent, in.Save
}

// sentOf is the fingerprint a saved checks input carries; empty when
// the input holds none.
func sentOf(input string) string {
	sent, _ := savedRunEnd(input)
	return sent
}

// runChecksState reads the run's saved checks state on a context of
// its own, for work no request waits on.
func (h *Handlers) runChecksState(projectID, executionID string) (store.RunChecks, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return h.Store.GetRunChecks(ctx, executionID, projectID)
}

// lookRunEndElsewhere reads the run's lease for a run end with the
// fingerprint sent. When another process is checking that same run
// end, save names the save it is checking, which the caller joins. A
// failed read counts as an open lease: the save that follows meets the
// same database and reports its own error, and it saves nothing if
// another process turns out to hold the lease.
func (h *Handlers) lookRunEndElsewhere(ctx context.Context, projectID, executionID, sent string) (look runEndElsewhere, save string) {
	state, err := h.Store.GetRunChecks(ctx, executionID, projectID)
	if err != nil || !h.runChecks.heldElsewhere(state) {
		return runEndLeaseOpen, ""
	}
	// A saved input that names no save cannot be joined: nothing would
	// say afterwards whether its checks or a later save's finished.
	if savedSent, savedBy := savedRunEnd(state.Input); sent != "" && savedSent == sent && savedBy != "" {
		return runEndHeldSame, savedBy
	}
	return runEndHeldOther, ""
}

// waitRunChecksElsewhere waits, for the caller of a run end that
// another server process is checking, until the run's saved state says
// how the checks of the save it joined ended, and reports whether they
// finished. It stops, with false, when the caller goes away and when
// the checks' time limit passes.
func (h *Handlers) waitRunChecksElsewhere(ctx context.Context, projectID, executionID, save string) bool {
	limit := time.NewTimer(h.runChecks.timeLimit())
	defer limit.Stop()
	tick := time.NewTicker(h.runChecks.pollEvery())
	defer tick.Stop()
	for {
		if settled, finished := h.runEndSettledElsewhere(ctx, projectID, executionID, save); settled {
			return finished
		}
		select {
		case <-ctx.Done():
			return false
		case <-limit.C:
			return false
		case <-tick.C:
		}
	}
}

// runEndSettledElsewhere is one look for waitRunChecksElsewhere. The
// caller is told its checks finished only when the finished mark names
// the save it joined. A run that shows as finished for another save
// was saved again and checked between two looks.
func (h *Handlers) runEndSettledElsewhere(ctx context.Context, projectID, executionID, save string) (settled, finished bool) {
	state, err := h.Store.GetRunChecks(ctx, executionID, projectID)
	_, savedBy := savedRunEnd(state.Input)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return true, false
	case err != nil:
		// The next look meets the same database; the wait has its limit.
		return false, false
	case !state.FinishedAt.IsZero():
		return true, state.FinishedSave == save
	case savedBy != save:
		// Replaced by a later save of the run's end: its checks decide.
		return true, false
	case !h.runChecks.heldElsewhere(state):
		// Ended without the mark, or the holder stopped: the run stays
		// not checked, and the background pass runs the checks again.
		return true, false
	}
	return false, false
}

// awaitRunChecksLease returns true when this process holds the run's
// lease and run's checks may start. For checks whose save took the
// lease that is at once. Checks whose save found the lease with
// another process wait here: they look at the run's saved state every
// runChecksPoll and claim the lease once its holder has given it up or
// stopped. It returns false, and the checks do not start here, when
// the run stops awaiting its checks (another process finished them) and
// when the wait passes the checks' deadline.
func (h *Handlers) awaitRunChecksLease(projectID, executionID, key string, run *runChecksRun) bool {
	if started, _, _ := h.runChecks.waitingState(run); started {
		return true
	}
	for {
		got, wait := h.tryRunChecksLease(projectID, executionID, key, run)
		if got || !wait {
			return got
		}
		// The next look: after the usual wait, at the deadline when that
		// comes first, or at once when a save in this process took the
		// lease.
		_, _, deadline := h.runChecks.waitingState(run)
		pause := h.runChecks.pollEvery()
		if left := time.Until(deadline); left < pause {
			pause = left
		}
		next := time.NewTimer(pause)
		select {
		case <-next.C:
		case <-run.wake:
			next.Stop()
		}
	}
}

// tryRunChecksLease is one look for awaitRunChecksLease, under the
// run's saving lock, so a save of the run's end in this process comes
// wholly before it or wholly after. got is whether the lease is held
// and the checks are marked as started; wait is whether to look again.
func (h *Handlers) tryRunChecksLease(projectID, executionID, key string, run *runChecksRun) (got, wait bool) {
	g := &h.runChecks
	unlock := g.lockRun(key)
	defer unlock()
	_, held, deadline := g.waitingState(run)
	if held {
		// A later save of the run's end, in this process, took the lease.
		g.start(run, runEndInput{}, "", time.Time{})
		return true, false
	}
	// This process's own clock, for a length of time only: the wait's
	// limit, and the limit of the checks a claim starts, counted from
	// before the claim so it ends before the lease the claim stamps.
	now := time.Now()
	if !now.Before(deadline) {
		h.Logger.Warn("run end checks: another server process held the run's checks past this run end's time limit; the background pass will run them",
			"execution_id", executionID, "limit", g.timeLimit().String())
		return false, false
	}
	state, err := h.runChecksState(projectID, executionID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return false, false
	case err != nil:
		h.Logger.Warn("run end checks: reading the run's checks state failed while waiting for its lease",
			"execution_id", executionID, "error", err.Error())
		return false, true
	case state.Input == "":
		// No checks are owed any more: another process finished them.
		return false, false
	case g.heldElsewhere(state):
		return false, true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	claim := store.RunChecksClaim{Holder: g.holder(), Length: g.leaseFor(), Released: true}
	claimed, won, err := h.Store.ClaimRunChecks(ctx, store.RunChecksRef{ProjectID: projectID, ExecutionID: executionID}, claim, runChecksMaxAttempts)
	if err != nil {
		h.Logger.Warn("run end checks: claiming the run's lease failed",
			"execution_id", executionID, "error", err.Error())
		return false, true
	}
	if !won {
		// Another process took it first, or the run's checks have been
		// started as often as they may.
		return false, state.Attempts < runChecksMaxAttempts
	}
	// The checks read the run as last saved: the input the claim gave.
	var in runEndInput
	if err := json.Unmarshal([]byte(claimed.Input), &in); err != nil {
		h.Logger.Error("run end checks: a run's saved checks input cannot be read; its checks cannot run",
			"execution_id", executionID, "project_id", projectID, "error", err.Error())
		h.releaseRunChecks(projectID, executionID)
		return false, false
	}
	g.start(run, in, claimed.Input, now.Add(g.timeLimit()))
	return true, false
}

// runChecksFinishedElsewhere reports whether the run's saved state
// shows its checks finished, and for which save of the run's end, for
// checks that never started here.
func (h *Handlers) runChecksFinishedElsewhere(projectID, executionID string) (finished bool, ranFor string) {
	state, err := h.runChecksState(projectID, executionID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			h.Logger.Warn("run end checks: reading the run's checks state failed",
				"execution_id", executionID, "error", err.Error())
		}
		return false, ""
	}
	return !state.FinishedAt.IsZero(), state.FinishedSave
}

// releaseRunChecks gives up this process's lease on the run. When the
// write fails the lease stays until it expires, and nothing else
// changes: a run end sent to another process meanwhile waits as if the
// checks were still running.
func (h *Handlers) releaseRunChecks(projectID, executionID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := h.Store.ReleaseRunChecks(ctx, executionID, projectID, h.runChecks.holder()); err != nil {
		h.Logger.Warn("run end checks: giving up the run's lease failed; it stays until it expires",
			"execution_id", executionID, "error", err.Error())
	}
}
