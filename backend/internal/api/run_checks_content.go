package api

// Checks owed for content that reaches a run after it ended.
//
// The end-of-run checks read the whole run (run_checks.go). The
// request that ends a run starts them, but two kinds of content reach
// an ended run with no such request:
//
//   - a run record saved already ended (POST /executions with a final
//     status), which is how a tool that records each call as one
//     finished run sends every run, and
//   - an event saved to a run after it ended.
//
// So checks are owed whenever an ended run holds content newer than
// its last finished checks, whichever request saved it:
//
//   - The insert of a run saved already ended records, in the same
//     statement, what its checks need (endedRunInput) and when its
//     content came (store.CreateEndedExecutionSent).
//   - An upload that saves at least one event to an ended run records
//     the same in the transaction that saves the events
//     (store.LateContent). An upload whose events were all saved
//     before saves nothing and changes nothing.
//   - The run then awaits its checks like a run whose checks were
//     interrupted: its detail, the detector status route and its
//     export file say so, and the background pass runs the checks
//     (run_checks_scheduler.go). The pass takes the run once it has
//     received nothing more for runChecksQuiet, so a client that sends
//     a run record and then its events is checked once, after the last
//     of them.
//
// Nothing here starts a set of checks. It only marks the run, and the
// pass, the lease and the limits of run_checks_scheduler.go and
// run_checks_lease.go do the rest. Content that arrives while a run's
// checks are under way gives the run's saved input a new save name, so
// the finished mark of the checks under way does not apply and the
// pass runs the checks again (store/run_checks_content.go). A caller
// waiting on the checks under way is then told they did not finish.
//
// A process also notes when the content it saved comes due
// (runChecksDue), so its own pass looks then and does not leave the
// run to its next look a minute apart.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

const (
	// runChecksQuiet is how long an ended run must have received no
	// content before the background pass checks what it received after
	// its end. Long enough that a client's run record and the events it
	// sends right after are checked together; short enough that a
	// finding is not long in coming.
	runChecksQuiet = 30 * time.Second

	// runChecksDueSlack is how long after the quiet time this process's
	// pass looks for the content it saved: the quiet time is judged by
	// the database's clock from the moment the content was saved, and
	// the look is timed here from a moment after that.
	runChecksDueSlack = time.Second
)

func (g *runChecksRegistry) quietFor() time.Duration {
	if g.quiet > 0 {
		return g.quiet
	}
	return runChecksQuiet
}

// endedRunInput is what the checks of a run saved already ended read
// that its row does not hold, as saved with the run: the same reduction
// a run end gets (runEndInputOf), under a save name of its own. It
// carries no finding about secrets removed from the record's own text:
// the request that saves the record saves that finding itself, as it
// does for a run saved as started, so the finding does not depend on
// this input still being the run's when the checks run.
func (h *Handlers) endedRunInput(r *http.Request, exec *events.Execution) string {
	in := h.runEndInputOf(r, exec, nil, nil)
	in.Save = h.runChecks.nextSave()
	return in.encode()
}

// lateContent is what an upload gives the store so that an ended run it
// saves an event to awaits its checks again: a save name of its own,
// and the input for a run that has none on record, which tells the
// checks to read the run's end from its row.
func (h *Handlers) lateContent() *store.LateContent {
	save := h.runChecks.nextSave()
	return &store.LateContent{Save: save, NoRecord: runEndInput{Save: save, NoRunEnd: true}.encode()}
}

// lateContentSaved is called after an upload was saved. When the save
// marked ended runs as awaiting their checks, it says so in the log and
// notes when this process's pass should look for them.
func (h *Handlers) lateContentSaved(projectID string, late *store.LateContent) {
	if late == nil || len(late.Runs) == 0 {
		return
	}
	h.Logger.Info("events saved to runs that had ended; their end-of-run checks will run again",
		"project_id", projectID, "runs", len(late.Runs))
	h.runChecks.contentSaved()
}

// overtakenByContent reports whether the run awaits its checks for
// content that came after the checks claimed with input began: the
// run's saved input is no longer that one, and the time its content
// came is on record. A run end saved again meanwhile is not this case:
// it clears that time. A state that cannot be read counts as not
// overtaken.
func (h *Handlers) overtakenByContent(projectID, executionID, input string) bool {
	state, err := h.runChecksState(projectID, executionID)
	return err == nil && state.Input != "" && state.Input != input && !state.ContentAt.IsZero()
}

// contentSaved notes that this process just saved content to an ended
// run: its pass should look once the quiet time has passed.
func (g *runChecksRegistry) contentSaved() {
	g.due.note(time.Now().Add(g.quietFor() + runChecksDueSlack))
}

// runChecksDue is when this process's pass should next look for content
// that reached ended runs. It only brings a look forward: the pass
// looks every interval whatever is noted here, and a look that finds
// nothing costs one read of the list of waiting runs. All times are
// this process's own clock, used for lengths of time only. Its zero
// value is ready.
type runChecksDue struct {
	mu sync.Mutex
	// first is when the earliest content noted since the last look
	// comes due; zero when none was noted. latest is when the latest
	// content noted comes due.
	first, latest time.Time
	// changed tells a waiting pass that first was set. Made on first
	// use.
	changed chan struct{}
}

// signal returns the channel a waiting pass listens on.
func (d *runChecksDue) signal() chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.changed == nil {
		d.changed = make(chan struct{}, 1) // max: one signal, kept until read
	}
	return d.changed
}

// note records that content saved now comes due at `at`.
func (d *runChecksDue) note(at time.Time) {
	ch := d.signal()
	d.mu.Lock()
	if at.After(d.latest) {
		d.latest = at
	}
	set := d.first.IsZero()
	if set {
		d.first = at
	}
	d.mu.Unlock()
	if set {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// next is when the pass should look for late content; ok is false when
// none is noted.
func (d *runChecksDue) next() (at time.Time, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.first, !d.first.IsZero()
}

// looked is called as a pass starts at now. A look that comes before
// the earliest content is due changes nothing. Otherwise content due by
// now is that pass's, and content noted since comes due, at the latest,
// when the latest of it does, so that is when the next look is.
func (d *runChecksDue) looked(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.first.After(now) {
		return
	}
	d.first = time.Time{}
	if d.latest.After(now) {
		d.first = d.latest
	}
}

// storedReportChainEnd is the end the run declared for its report chain
// as the last check of the chain kept it, nil when none is on record.
func (h *Handlers) storedReportChainEnd(ctx context.Context, executionID, projectID string) (*events.ReportChainEnd, error) {
	kept, err := h.Store.GetReportChainStatus(ctx, executionID, projectID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && kept.EndHash == "") {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the run's report chain result: %w", err)
	}
	end := &events.ReportChainEnd{Hash: kept.EndHash}
	if kept.EndSignature != "" {
		end.Signature = &events.ReportSignature{KeyID: kept.EndKeyID, Sig: kept.EndSignature}
	}
	return end, nil
}
