package api

// The checks at the end of a run do not stop with their caller.
//
// PATCH /executions/{id} with a final status saves the status and then
// runs every check on the whole run (runEndChecks). The checks used to
// run on the request's own context: when the caller hung up, timed out,
// or was stopped for another project's turn alone, every database call
// after that failed, each failure was logged and passed over, the run
// stayed saved as ended, and nothing recorded that checks were skipped.
//
// Now:
//
//   - The save also records, in the same statement, what the checks
//     need from the request (runEndInput) and that they have not
//     finished (store.SaveRunEnd).
//   - The checks run on their own context, which does not end with the
//     caller, with their own time limit (runChecksTimeLimit) and their
//     own memory charge, held until they end.
//   - Any database error inside them is noted (noteCheckError). Only
//     when they ran to the end with none noted, inside the time limit,
//     is the run marked as checked (store.MarkRunChecksFinished).
//   - A run left ended but not checked (a crash, a restart, a database
//     error, the time limit) is found and checked by the background
//     pass (RunChecksScheduler, run_checks_scheduler.go).
//   - A run saved already ended, and a run that is saved an event after
//     it ended, await their checks in the same way and are checked by
//     the same pass (run_checks_content.go).
//   - A caller that waits is answered after the checks, as before, with
//     "checks_finished" true or false. It is true only when the checks
//     of the very save that caller made, or joined, ran to the end and
//     were marked: a caller whose run end was replaced by a later one
//     with other content, while its checks ran or before they started,
//     is told false (runEndWait). A caller that sends
//     "Prefer: respond-async" is answered once the status is saved.
//   - One run is never checked twice at once, in this process or in two
//     processes of one server. A run end sent again while its checks
//     run joins them when it is the same run end, saving nothing again;
//     one with other content is saved and checked right after them. In
//     this process the registry below sees to it; between processes the
//     run's lease does (run_checks_lease.go).
//   - A request checked alone may stop a run end only before anything
//     of it is saved (memAccount.passCut). After that the checks are
//     background work, which a turn alone waits for and never cuts.
//
// The request and the background pass run the checks the same way: from
// the run's saved row and its saved input (runChecksOnce). Nothing the
// checks read lives only in the request.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash/fnv"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/dlp"
	"mesedi/backend/internal/store"
)

const (
	// runChecksTimeLimit is the longest one run's checks may take,
	// counted from the save of the run's end. The slowest run end
	// measured so far, 1,900 tool calls of 28 KB on two cores, took 14
	// to 16 seconds. Five minutes is twenty times that: long enough that
	// a run the memory budget admits is not given up on a slow day,
	// short enough that checks stuck on a database that does not answer
	// give back their memory and are left to the background pass. When
	// the limit is reached the database calls still to come fail at
	// once, the run stays not checked, and the pass tries again.
	runChecksTimeLimit = 5 * time.Minute

	// runChecksLease is how long a started set of checks is left alone
	// by every other server process when the process running them never
	// says they ended: the time limit and a minute to spare. It is also
	// how long the background pass leaves a run between two starts.
	runChecksLease = runChecksTimeLimit + time.Minute

	// runChecksMaxAttempts is how many times one run's checks are
	// started by a claim, the background pass's or a waiting request's
	// (run_checks_lease.go), before the pass stops and logs an error.
	// The start a save of the run's end makes itself is not counted, and
	// a run end saved again starts the count afresh.
	runChecksMaxAttempts = 5

	// runEndCrashTypeMax is the longest crash type kept for the checks.
	// The only check that reads it compares it with the project's crash
	// allowlist, whose entries are at most this long, so a longer one
	// can match nothing.
	runEndCrashTypeMax = projectAllowlistKeyMaxLen

	// runEndBaseMax bounds the dashboard address kept for the checks on
	// a server with no configured dashboard address.
	runEndBaseMax = 255
)

// runEndInput is what a run's end sent that its checks read and the
// run's own row does not hold as sent. It is saved with the status, so
// the background pass checks the run with the same input its request
// had. Every text in it is bounded, and was cleaned of secrets or
// checked against its own form before it came here.
type runEndInput struct {
	// Sent is the SHA-256 of the run end as sent, after cleaning. Two
	// run ends with the same one are the same run end.
	Sent string `json:"sent"`
	// Save names the one save this input was written by, so no two
	// saves leave the same text and checks can be marked finished only
	// for the very save they ran for. Set when the run end is saved.
	Save             string  `json:"save,omitempty"`
	DurationMs       int64   `json:"duration_ms,omitempty"`
	EstimatedCostUSD float64 `json:"estimated_cost_usd,omitempty"`
	// CrashSignatureSent says the end carried a crash signature; the
	// signature itself is the row's.
	CrashSignatureSent bool                   `json:"crash_signature_sent,omitempty"`
	CrashType          string                 `json:"crash_type,omitempty"`
	ReportChainEnd     *events.ReportChainEnd `json:"report_chain_end,omitempty"`
	// DashboardBase is the address the request implied for links in
	// notifications, kept only when the server has none configured.
	DashboardBase string `json:"dashboard_base,omitempty"`
	// SecretsFound is the finding to save when secrets were removed
	// from the run end's own text: the rules that matched and the names
	// of the fields, never the text.
	SecretsFound *runEndFinding `json:"secrets_found,omitempty"`
	// NoRunEnd says no run end is on record for the run: it ended before
	// the server kept what a run's end sent, and was saved an event
	// since (run_checks_content.go). The checks then read the run's end
	// from its row.
	NoRunEnd bool `json:"no_run_end,omitempty"`
}

// runEndFinding is a dlp_scan_result for the run's own record, built
// when the run end was cleaned and saved by the checks. Its id is fixed
// here, so checks that run again save the same event, not a second one.
type runEndFinding struct {
	EventID string          `json:"event_id"`
	At      time.Time       `json:"at"`
	Payload json.RawMessage `json:"payload"`
}

// runEndInputOf reduces a run end to what its checks read, in the forms
// the checks would keep anyway. Call it before the end time is filled
// in, so the same run end sent twice has the same fingerprint.
//
//   - A crash type too long to match an allowlist entry is dropped.
//   - A declared end whose fingerprint is not one is dropped, as the
//     report chain check ignores it.
//   - A declared end's signature that is malformed, or whose key id
//     looks like a key, is replaced by an empty one, which the report
//     chain check reads the same way: malformed, and not kept.
func (h *Handlers) runEndInputOf(r *http.Request, patch *events.Execution, secretFields []string, secretHits []dlp.Hit) runEndInput {
	in := runEndInput{
		DurationMs:         patch.DurationMs,
		EstimatedCostUSD:   patch.EstimatedCostUSD,
		CrashSignatureSent: patch.CrashSignature != "",
	}
	if sent, err := json.Marshal(patch); err == nil {
		sum := sha256.Sum256(sent)
		in.Sent = hex.EncodeToString(sum[:])
	}
	if len(patch.CrashType) <= runEndCrashTypeMax {
		in.CrashType = patch.CrashType
	}
	if end := patch.ReportChainEnd; end != nil && hexFingerprint.MatchString(end.Hash) {
		kept := &events.ReportChainEnd{Hash: end.Hash}
		if end.Signature != nil {
			kept.Signature = &events.ReportSignature{}
			if endSignatureWellFormed(end.Signature) && !h.keyShapedID(r.Context(), patch.ProjectID, end.Signature.KeyID) {
				kept.Signature.KeyID, kept.Signature.Sig = end.Signature.KeyID, end.Signature.Sig
			}
		}
		in.ReportChainEnd = kept
	}
	if h.DashboardURL == "" {
		if base := cleanLogText(h.resolveDashboardBase(r)); len(base) <= runEndBaseMax {
			in.DashboardBase = base
		}
	}
	if len(secretHits) > 0 {
		parent := dlpScanParent{ExecutionID: patch.ExecutionID, Type: "execution", Timestamp: time.Now().UTC()}
		result, err := buildDLPScanResult(parent, secretHits, dlp.HighestSeverity(secretHits), secretFields)
		if err != nil {
			h.Logger.Warn("dlp: build run-record scan result failed (record cleaned, no alert)",
				"execution_id", patch.ExecutionID, "error", err.Error())
		} else {
			in.SecretsFound = &runEndFinding{
				EventID: result.EventID,
				At:      result.Timestamp.UTC().Truncate(time.Microsecond),
				Payload: result.Payload,
			}
		}
	}
	return in
}

// encode is the input as saved. The fields are few and of fixed types,
// so encoding cannot fail.
func (in runEndInput) encode() string {
	b, _ := json.Marshal(in)
	return string(b)
}

type ctxKeyRunChecksT struct{}

var ctxKeyRunChecks ctxKeyRunChecksT

// runChecksNote is carried by the context a run's checks run on. It
// records whether any database call failed, and holds the dashboard
// address for links in the notifications the checks send.
type runChecksNote struct {
	failed atomic.Bool
	base   string
}

// noteCheckError records a failed database call made for a run's
// end-of-run checks, so the run is not marked as checked. It does
// nothing for a nil error, for store.ErrNotFound (an answer, not a
// failure) and outside a run's checks, so shared helpers call it
// unconditionally.
func noteCheckError(ctx context.Context, err error) {
	if err == nil || errors.Is(err, store.ErrNotFound) {
		return
	}
	if n, ok := ctx.Value(ctxKeyRunChecks).(*runChecksNote); ok {
		n.failed.Store(true)
	}
}

// runChecksBase is the dashboard address kept for a run's checks, empty
// outside them.
func runChecksBase(ctx context.Context) string {
	if n, ok := ctx.Value(ctxKeyRunChecks).(*runChecksNote); ok {
		return n.base
	}
	return ""
}

// runChecksRun is one set of checks for one run: running, or waiting
// for the set before it to end.
type runChecksRun struct {
	in    runEndInput
	input string // in, encoded: what was saved with the status
	// deadline is when these checks stop: the time limit after the save
	// they belong to. Counted from the save and not from their start,
	// so checks that waited behind another set never run past the lease
	// the save took.
	deadline time.Time
	acct     *memAccount // the checks' own memory charge, given back when they end
	done     chan struct{}
	// finished is whether the run was marked as checked, and ranFor the
	// name of the save of the run's end whose checks that mark was for.
	// Both are read after done is closed. A caller is told its checks
	// finished only when ranFor names the save it made or joined
	// (runEndWait).
	finished bool
	ranFor   string
	// replaced is closed, and a new one put in its place, each time a
	// later run end takes the place of the one these checks were waiting
	// to run for, so the callers of the one replaced are answered at
	// once. nil for checks the background pass started. Read and written
	// under the registry's lock.
	replaced chan struct{}
	// held is whether this process holds the run's lease for these
	// checks. started is whether they are running or have run; until
	// then a later save of the run's end replaces their input, and they
	// read the run as last saved. Both are read and written under the
	// registry's lock.
	held, started bool
	// wake tells checks waiting for another process's lease that a
	// later save in this process took it, so they need not wait for
	// their next look. nil for checks that never wait.
	wake chan struct{}
}

// runChecksSlot is one run's place in the registry.
type runChecksSlot struct {
	running *runChecksRun
	next    *runChecksRun // waiting for running to end; nil when none
}

// runChecksRegistry holds the checks running in this process, so one
// run is never checked twice at once here. Its zero value is ready.
type runChecksRegistry struct {
	// saving serialises, for one run, "save the end and decide who
	// checks it" against "mark the checks finished and leave". Without
	// it a run end saved between a set of checks' mark and its leaving
	// would join checks whose mark it had just undone. A fixed number
	// of locks, picked by the run's id: runs that share one only wait.
	saving [256]sync.Mutex

	mu   sync.Mutex
	runs map[string]*runChecksSlot // max: one entry per run whose checks are running or waiting in this process
	wg   sync.WaitGroup

	// id names this process as the holder of a run's lease: random, made
	// on first use. saves numbers this process's saves of run ends.
	id    string
	saves uint64

	// limit replaces runChecksTimeLimit when a test sets it; lease, poll
	// and quiet replace runChecksLease, runChecksPoll and runChecksQuiet.
	limit, lease, poll, quiet time.Duration

	// due is when this process's pass should next look for content that
	// reached ended runs (run_checks_content.go).
	due runChecksDue
}

func (g *runChecksRegistry) timeLimit() time.Duration {
	if g.limit > 0 {
		return g.limit
	}
	return runChecksTimeLimit
}

func runChecksKey(projectID, executionID string) string {
	return projectID + "\x00" + executionID
}

// lockRun takes the run's saving lock and returns its release.
func (g *runChecksRegistry) lockRun(key string) func() {
	f := fnv.New32a()
	_, _ = f.Write([]byte(key))
	l := &g.saving[f.Sum32()%uint32(len(g.saving))]
	l.Lock()
	return l.Unlock
}

// runEndWait is what one caller of a run end waits on.
type runEndWait struct {
	// run is the checks that are to check the run end the caller sent;
	// nil when another server process is running them, or none are.
	run *runChecksRun
	// save names the save of the run's end the caller made or joined.
	save string
	// replaced is closed when a later run end takes that save's place
	// before its checks start.
	replaced <-chan struct{}
}

// finished reports, once the checks have ended, whether they finished
// for the save this caller waits on. Checks that finished for a later
// save of the run's end are not this caller's.
func (w runEndWait) finished() bool {
	return w.run.finished && w.save != "" && w.run.ranFor == w.save
}

// waitOn is a caller's wait on run as it stands. Call with the
// registry's lock held.
func (g *runChecksRegistry) waitOn(run *runChecksRun) runEndWait {
	return runEndWait{run: run, save: run.in.Save, replaced: run.replaced}
}

// replace gives checks that have not started the input of a later save
// of the run's end, and tells the callers of the save replaced. Call
// with the registry's lock held.
func (g *runChecksRegistry) replace(run *runChecksRun, in runEndInput, input string) {
	if run.replaced != nil && in.Save != run.in.Save {
		close(run.replaced)
		run.replaced = make(chan struct{}) // max: one per waiting set of checks, closed when a later run end takes its place
	}
	run.in, run.input = in, input
}

// sameAs returns the wait on the checks that already serve a run end
// with this fingerprint: the ones running, unless another run end was
// saved after them, and then the ones waiting. Its run is nil when
// there are none, and for an empty fingerprint.
func (g *runChecksRegistry) sameAs(key, sent string) runEndWait {
	if sent == "" {
		return runEndWait{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	slot := g.runs[key]
	switch {
	case slot == nil:
		return runEndWait{}
	case slot.next != nil:
		if slot.next.in.Sent == sent {
			return g.waitOn(slot.next)
		}
	case slot.running.in.Sent == sent:
		return g.waitOn(slot.running)
	}
	return runEndWait{}
}

// enter places a run end that was just saved; deadline is when its
// checks stop, and held is whether that save took the run's lease for
// this process. It returns the caller's wait on the checks that will
// check it and whether the caller must start their worker (false when
// this run has one here already). n bytes of what from holds, the
// run-end read, go to the checks that will use them. Call with the
// run's saving lock held.
func (g *runChecksRegistry) enter(key, projectID string, in runEndInput, deadline time.Time, held bool, from *memAccount, n int64) (wait runEndWait, start bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.runs == nil {
		g.runs = make(map[string]*runChecksSlot) // max: see the field
	}
	slot := g.runs[key]
	if slot != nil {
		// Checks that have not started, waiting behind the ones running
		// here or for another process's lease, read the run as last
		// saved: they take this input and serve this caller. The callers
		// of the run end they were waiting to run for are told it was
		// replaced: its content will not be checked.
		waiting := slot.next
		if waiting == nil && !slot.running.started {
			waiting = slot.running
		}
		if waiting != nil {
			g.replace(waiting, in, in.encode())
			waiting.deadline = deadline
			waiting.held = held
			if held && waiting.wake != nil {
				select {
				case waiting.wake <- struct{}{}:
				default:
				}
			}
			from.give(n)
			return g.waitOn(waiting), false
		}
	}
	run := &runChecksRun{
		in: in, input: in.encode(),
		deadline: deadline,
		acct:     newMemAccount(projectID),
		done:     make(chan struct{}),
		held:     held,
		wake:     make(chan struct{}, 1), // max: one signal, kept until read
		replaced: make(chan struct{}),    // max: one per waiting set of checks, closed when a later run end takes its place
	}
	from.moveTo(run.acct, n)
	if slot != nil {
		slot.next = run
		return g.waitOn(run), false
	}
	// The first set of a run that holds the lease starts at once. One
	// that does not waits in its worker (awaitRunChecksLease).
	run.started = held
	g.runs[key] = &runChecksSlot{running: run}
	g.wg.Add(1)
	return g.waitOn(run), true
}

// claim places checks started by the background pass, or reports false
// when this process is already checking the run. Call with the run's
// saving lock held.
func (g *runChecksRegistry) claim(key string, run *runChecksRun) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.runs == nil {
		g.runs = make(map[string]*runChecksSlot) // max: see the field
	}
	if g.runs[key] != nil {
		return false
	}
	g.runs[key] = &runChecksSlot{running: run}
	g.wg.Add(1)
	return true
}

// busy reports whether this process is checking the run now.
func (g *runChecksRegistry) busy(key string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.runs[key] != nil
}

// leave ends the running checks' place and returns the checks waiting
// behind them, or nil. Those start now when this process holds the
// run's lease for them, and otherwise wait for it in the worker. Call
// with the run's saving lock held.
func (g *runChecksRegistry) leave(key string) *runChecksRun {
	g.mu.Lock()
	defer g.mu.Unlock()
	slot := g.runs[key]
	if slot == nil {
		return nil
	}
	if slot.next == nil {
		delete(g.runs, key)
		return nil
	}
	slot.running, slot.next = slot.next, nil
	slot.running.started = slot.running.held
	return slot.running
}

// RunChecksView is what GET /executions/{id} says about an ended run's
// end-of-run checks.
type RunChecksView struct {
	// Finished is whether every check ran to the end.
	Finished bool `json:"finished"`
	// FinishedAt is when they did. For a run that ended before this
	// was recorded (migration 075) it is the run's own end time.
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	// Waiting is whether the checks are still to finish and will be
	// run, by the request that ended the run, a request waiting for the
	// run's lease, or the background pass. A run saved already ended,
	// and a run that was saved an event after its checks finished, wait
	// in this way too.
	Waiting bool `json:"waiting"`
	// Stopped is whether the checks have been started by a claim as
	// often as they may; they then run only when the run's end is sent
	// again or an event is saved to the run.
	Stopped bool `json:"stopped"`
}

func runChecksViewOf(state store.RunChecks) RunChecksView {
	v := RunChecksView{}
	switch {
	case !state.FinishedAt.IsZero():
		at := state.FinishedAt
		v.Finished, v.FinishedAt = true, &at
	case state.Input == "":
		// Ended with no record of its checks: a run that ended, or was
		// saved already ended, on a server older than the record of
		// them.
	case state.Attempts >= runChecksMaxAttempts:
		v.Stopped = true
	default:
		v.Waiting = true
	}
	return v
}

// unfinished reports whether the checks are known not to have finished:
// still to be run, or stopped at the attempt limit. False for checks
// that finished and for a run with no record of its checks.
func (v RunChecksView) unfinished() bool {
	return !v.Finished && (v.Waiting || v.Stopped)
}

// runChecksViewFor reads where an ended run's checks stand. The run's
// detail and the run's export file both say what it returns, so the two
// cannot disagree.
func (h *Handlers) runChecksViewFor(ctx context.Context, executionID, projectID string) (RunChecksView, error) {
	state, err := h.Store.GetRunChecks(ctx, executionID, projectID)
	if err != nil {
		return RunChecksView{}, err
	}
	return runChecksViewOf(state), nil
}

// WaitRunChecks returns when no run's checks are running in this
// process. For tests: the checks outlive the request that started them.
func (h *Handlers) WaitRunChecks() { h.runChecks.wg.Wait() }

// prefersRespondAsync reports whether the request asked, with the
// Prefer header (RFC 7240), to be answered before the work is done.
func prefersRespondAsync(r *http.Request) bool {
	for _, line := range r.Header.Values("Prefer") {
		for _, pref := range strings.Split(line, ",") {
			name, _, _ := strings.Cut(pref, ";")
			if strings.EqualFold(strings.TrimSpace(name), "respond-async") {
				return true
			}
		}
	}
	return false
}

// endRun is PATCH /executions/{id} for a final status, after the
// request was checked and the run was found in a state that may end.
func (h *Handlers) endRun(w http.ResponseWriter, r *http.Request, patch, current *events.Execution, secretFields []string, secretHits []dlp.Hit) {
	in := h.runEndInputOf(r, patch, secretFields, secretHits)
	key := runChecksKey(patch.ProjectID, patch.ExecutionID)
	acct := requestMemAccount(r.Context())

	// The same run end, sent again while its checks run, joins them: it
	// reads nothing, so it is charged nothing, and saves nothing again.
	// That holds when they run in this process (the registry) and when
	// they run in another (the run's saved state, run_checks_lease.go).
	// Either way the caller waits on one save of the run's end: its own,
	// or the one it joined.
	wait := h.runChecks.sameAs(key, in.Sent)
	look, joined := runEndLeaseOpen, ""
	var charge int64
	if wait.run == nil {
		look, joined = h.lookRunEndElsewhere(r.Context(), patch.ProjectID, patch.ExecutionID, in.Sent)
	}
	if wait.run == nil && look != runEndHeldSame {
		// A run's end reads the whole run for its checks. The memory is
		// held before anything is saved, so a run end answered busy
		// changes nothing and can be sent again (run_read_memory.go).
		n, ok := h.holdRunReadCharge(w, r, patch.ExecutionID, patch.ProjectID, false, runEndReadFactor)
		if !ok {
			return
		}
		charge = n
	}
	// The last point where a request checked alone may stop this one:
	// nothing is saved yet. From here on it is not cut off.
	if !acct.passCut() {
		writeUploadMemoryBusy(w)
		return
	}
	if wait.run == nil && look != runEndHeldSame {
		var ok bool
		if wait, joined, ok = h.saveRunEnd(w, r, patch, current, in, look, acct, charge); !ok {
			return
		}
	}

	// Answered at once when the caller asked for that, and otherwise
	// when the checks end, when a later run end takes this one's place
	// before its checks start, or when the caller goes away. The checks
	// go on either way. A wait with no run here is the same run end
	// being checked by another process: its caller waits on the run's
	// saved state.
	finished := false
	switch {
	case prefersRespondAsync(r):
		w.Header().Set("Preference-Applied", "respond-async")
	case wait.run == nil:
		finished = h.waitRunChecksElsewhere(r.Context(), patch.ProjectID, patch.ExecutionID, joined)
	default:
		select {
		case <-wait.run.done:
			finished = wait.finished()
		case <-wait.replaced:
		case <-r.Context().Done():
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"execution_id":    patch.ExecutionID,
		"status":          patch.Status,
		"checks_finished": finished,
	})
}

// saveRunEnd saves the run's final status with what its checks need and
// starts the checks, or queues them behind the ones running here, or
// leaves them to wait for the lease another process holds. The save
// and that choice happen under the run's saving lock. look is what the
// caller saw of the run's lease. On false it has answered the request.
// A wait with no run, with true, is the same run end, found being
// checked by another process: nothing was saved, and joined names the
// save that process is checking.
func (h *Handlers) saveRunEnd(w http.ResponseWriter, r *http.Request, patch, current *events.Execution, in runEndInput, look runEndElsewhere, acct *memAccount, charge int64) (wait runEndWait, joined string, ok bool) {
	key := runChecksKey(patch.ProjectID, patch.ExecutionID)
	unlock := h.runChecks.lockRun(key)
	defer unlock()
	// Two copies of one run end can both pass the first look. The
	// second one in joins here.
	if same := h.runChecks.sameAs(key, in.Sent); same.run != nil {
		acct.give(charge)
		return same, "", true
	}
	now := time.Now().UTC()
	if current.Status == events.StatusAwaitingHuman {
		// Ended while paused. Flush accumulated paused time first by
		// resuming (which writes total_paused_ms and clears paused_at),
		// then save the end. The resume is a synthetic internal
		// transition; from the customer's perspective the run went from
		// paused to ended in one PATCH.
		if err := h.Store.ResumeExecution(r.Context(), patch.ExecutionID, patch.ProjectID, now); err != nil {
			h.Logger.Error("flush paused time before terminal failed",
				"execution_id", patch.ExecutionID,
				"error", err.Error(),
			)
			writeError(w, http.StatusInternalServerError, "lifecycle flush failed: "+err.Error())
			return runEndWait{}, "", false
		}
	}
	// Default to ended_at = now so legacy SDKs that don't supply it
	// still get a sensible value.
	if patch.EndedAt == nil {
		patch.EndedAt = &now
	}
	// The save takes the run's lease in the same statement when no other
	// process holds it. When the look found the lease open the save must
	// take it: if another process took it since, nothing is saved and
	// this run end looks again, so two copies of one run end that reach
	// two processes at the same moment are still checked once. The store
	// stamps the lease and judges the other process's by its own clock;
	// this process says only how long a lease lasts.
	in.Save = h.runChecks.nextSave()
	lease := store.RunEndLease{
		Holder:   h.runChecks.holder(),
		Length:   h.runChecks.leaseFor(),
		MustHold: look == runEndLeaseOpen,
	}
	// The checks' time limit is counted on this process's own clock,
	// from a moment before the save, so it ends before the lease the
	// save stamps does.
	deadline := time.Now().Add(h.runChecks.timeLimit())
	held, err := h.Store.SaveRunEnd(r.Context(), patch, in.encode(), lease)
	if errors.Is(err, store.ErrRunChecksHeld) {
		if again, save := h.lookRunEndElsewhere(r.Context(), patch.ProjectID, patch.ExecutionID, in.Sent); again == runEndHeldSame {
			acct.give(charge)
			return runEndWait{}, save, true
		}
		lease.MustHold = false
		held, err = h.Store.SaveRunEnd(r.Context(), patch, in.encode(), lease)
	}
	if err != nil {
		if errors.Is(err, store.ErrUnstorable) {
			writeError(w, http.StatusBadRequest, runStartUnstorable)
			return runEndWait{}, "", false
		}
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "execution not found: "+patch.ExecutionID)
			return runEndWait{}, "", false
		}
		h.Logger.Error("update execution failed",
			"execution_id", patch.ExecutionID,
			"error", err.Error(),
		)
		writeError(w, http.StatusInternalServerError, "persist failed: "+err.Error())
		return runEndWait{}, "", false
	}
	wait, start := h.runChecks.enter(key, patch.ProjectID, in, deadline, held, acct, charge)
	if start {
		go h.runChecksWorker(patch.ProjectID, patch.ExecutionID, wait.run)
	}
	return wait, "", true
}

// runChecksWorker runs one run's checks, then any that queued behind
// them, one set at a time, and gives up the run's place when none wait.
// A set starts only while this process holds the run's lease: one whose
// save found the lease with another process waits for it first
// (awaitRunChecksLease). It runs on no request's context:
// runChecksOnce bounds each set with ctx.Done() of its own deadline.
func (h *Handlers) runChecksWorker(projectID, executionID string, run *runChecksRun) {
	defer h.runChecks.wg.Done()
	key := runChecksKey(projectID, executionID)
	for run != nil {
		held := h.awaitRunChecksLease(projectID, executionID, key, run)
		ok := held && h.runChecksOnce(projectID, executionID, run)

		unlock := h.runChecks.lockRun(key)
		finished, marked, ranFor := false, false, ""
		if held {
			finished, marked, ranFor = h.markRunChecked(projectID, executionID, run.input, run.in.Save, ok)
		} else {
			// Never started here: another process checked the run, or
			// the wait for its lease ran out. The saved state says which,
			// and for which save of the run's end.
			finished, ranFor = h.runChecksFinishedElsewhere(projectID, executionID)
		}
		next := h.runChecks.leave(key)
		if held && !marked && (next == nil || !next.started) {
			// The lease is given up when the checks end without the
			// mark, which ends it itself, unless the set waiting behind
			// them holds it by its own save.
			h.releaseRunChecks(projectID, executionID)
		}
		unlock()

		run.acct.close()
		run.finished, run.ranFor = finished, ranFor
		close(run.done)
		if finished && held {
			h.emitRunTrace(projectID, executionID)
		}
		run = next
	}
}

// markRunChecked records, when ok says the checks ran to the end, that
// they finished for the save of the run's end named save. finished is
// false when they did not, when the mark could not be written, and when
// the run's end was saved again since and those checks are still to
// run. marked is whether the mark was written, which also ends this
// process's lease on the run. ranFor names the save whose checks the
// run's finished mark is for: save when this mark was written, and a
// later save's name when that one's checks have already finished.
func (h *Handlers) markRunChecked(projectID, executionID, input, save string, ok bool) (finished, marked bool, ranFor string) {
	if !ok {
		return false, false, ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	marked, err := h.Store.MarkRunChecksFinished(ctx, executionID, projectID, input, save, time.Now().UTC())
	if err != nil {
		h.Logger.Warn("run end checks: ran to the end, but marking them finished failed; the background pass will run them again",
			"execution_id", executionID, "error", err.Error())
		return false, false, ""
	}
	if marked {
		return true, true, save
	}
	// Not applied: the run's end was saved again since, by this process
	// or another. Its own checks decide; if they already finished, so
	// has this run, for that later save.
	state, err := h.Store.GetRunChecks(ctx, executionID, projectID)
	if err != nil {
		h.Logger.Warn("run end checks: reading the run's checks state failed",
			"execution_id", executionID, "error", err.Error())
		return false, false, ""
	}
	return !state.FinishedAt.IsZero(), false, state.FinishedSave
}

// runChecksOnce runs the whole set of checks for one run on a context
// of its own and reports whether they ran to the end with no database
// error before their deadline. A panic in a check is logged and counts
// as not finished: no request is there to contain it, and it must not
// take the server down.
func (h *Handlers) runChecksOnce(projectID, executionID string, run *runChecksRun) (ok bool) {
	note := &runChecksNote{base: run.in.DashboardBase}
	ctx, cancel := context.WithDeadline(context.Background(), run.deadline)
	defer cancel()
	ctx = context.WithValue(ctx, ctxKeyRunChecks, note)
	ctx = context.WithValue(ctx, ctxKeyProjectID, projectID)
	// Anything in the checks that charges memory charges the checks'
	// own account, never the request's, which is closed when the caller
	// is answered.
	ctx = context.WithValue(ctx, ctxKeyMemAccount, run.acct)
	defer func() {
		if p := recover(); p != nil {
			h.Logger.Error("run end checks: a check panicked; the run stays not checked",
				"execution_id", executionID, "project_id", projectID, "panic", p)
			ok = false
		}
	}()

	row, err := h.Store.GetExecution(ctx, executionID, projectID)
	if err != nil {
		h.Logger.Warn("run end checks: reading the run failed",
			"execution_id", executionID, "error", err.Error())
		return false
	}
	if !row.Status.IsTerminal() {
		return false
	}
	if f := run.in.SecretsFound; f != nil {
		// Saved with the written-by-Mesedi mark, as every finding is, so
		// a client event under its id is refused as changed before any
		// check. Before the checks, so the data leakage check sees it.
		finding := events.Event{
			EventID:     f.EventID,
			ExecutionID: executionID,
			EventType:   events.EventTypeDLPScanResult,
			Timestamp:   f.At,
			Payload:     f.Payload,
		}
		if _, err := h.Store.SaveEventsSent(ctx, projectID, []events.Event{finding}, store.SentInfo{Sent: map[string]string{}}); err != nil {
			noteCheckError(ctx, err)
			h.Logger.Warn("dlp: save run-record scan result failed (record cleaned, no alert yet)",
				"execution_id", executionID, "error", err.Error())
		}
	}
	// The run end as its request sent it: the row, with what the row
	// does not hold as sent taken from the saved input.
	// A run with no run end on record is checked with what its row
	// holds.
	patch := *row
	if !run.in.NoRunEnd {
		patch.DurationMs = run.in.DurationMs
		patch.EstimatedCostUSD = run.in.EstimatedCostUSD
		if !run.in.CrashSignatureSent {
			patch.CrashSignature = ""
		}
		patch.CrashType = run.in.CrashType
		patch.ReportChainEnd = run.in.ReportChainEnd
	} else {
		// The end the run declared for its report chain is in the
		// result of the chain's earlier check. Without it a signed run
		// would read as one that declared no end, and that result
		// would lose it.
		end, err := h.storedReportChainEnd(ctx, executionID, projectID)
		if err != nil {
			h.Logger.Warn("run end checks: the run's declared end could not be read, so the run is not checked now; the background pass will run the checks again",
				"execution_id", executionID, "error", err.Error())
			return false
		}
		patch.ReportChainEnd = end
	}
	now := time.Now().UTC()
	if patch.EndedAt == nil {
		patch.EndedAt = &now
	}
	// The effective (working-time) duration: the wall-clock duration
	// the SDK supplied less the time the run spent paused, which the
	// row holds in full once the run has ended. Detectors that gate on
	// "the agent worked for too long" use it, so a wait for a person
	// does not trip them.
	effectiveDurationMs := patch.DurationMs - row.TotalPausedMs
	if effectiveDurationMs < 0 {
		// Defensive: SDK clock skew or pause arithmetic drift.
		effectiveDurationMs = patch.DurationMs
	}
	req := (&http.Request{
		Method: http.MethodPatch,
		URL:    &url.URL{Path: "/executions/" + executionID},
		Header: http.Header{},
	}).WithContext(ctx)
	h.runEndChecks(req, executionID, projectID, &patch, row, effectiveDurationMs, row.TotalPausedMs, now)

	if ctx.Err() != nil {
		h.Logger.Warn("run end checks: stopped at their time limit; the background pass will run them again",
			"execution_id", executionID, "limit", h.runChecks.timeLimit().String())
		return false
	}
	if note.failed.Load() {
		h.Logger.Warn("run end checks: a database call failed, so the run is not marked as checked; the background pass will run them again",
			"execution_id", executionID)
		return false
	}
	return true
}

// emitRunTrace sends the run to the configured OpenTelemetry collector
// once its checks have finished, so the trace carries what they found
// (the failure group the checks set, among others). Best effort: a
// failure is logged and nothing else changes.
func (h *Handlers) emitRunTrace(projectID, executionID string) {
	if !h.OTel.Enabled() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// After the answer, so charged to its own account and given back
	// when the emission ends (run_read_memory.go).
	acct := newMemAccount(projectID)
	defer acct.close()
	if _, ok, mErr := takeRunRead(ctx, h.Store, acct, executionID, projectID, false, runDetailReadFactor, 30*time.Second); mErr != nil || !ok {
		h.Logger.Warn("otel: emission skipped: the run's size could not be read or the server's memory budget stayed in use",
			"execution_id", executionID)
		return
	}
	finalExec, gErr := h.Store.GetExecution(ctx, executionID, projectID)
	if gErr != nil {
		h.Logger.Warn("otel: load execution for emission failed",
			"execution_id", executionID,
			"error", gErr.Error(),
		)
		return
	}
	evts, eErr := h.Store.ListEventsForExecution(ctx, executionID, projectID)
	if eErr != nil {
		h.Logger.Warn("otel: load events for emission failed",
			"execution_id", executionID,
			"error", eErr.Error(),
		)
		return
	}
	h.OTel.Emit(ctx, finalExec, evts)
}
