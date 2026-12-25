package api

// The server-wide memory budget (MESEDI_UPLOAD_MEMORY_MB) and how a
// request, or a background job, holds part of it (owner decisions of
// 21 December 2026, "Count all, optional limit", "Count, stream, one at
// a time" and "Half while others wait").
//
// Everything a request holds is charged to one account: its body as it
// is read, the zstd decoder, the checking of the body at its measured
// cost, and every read that loads a whole run. The account gives it all
// back when the request is answered.
//
//   - A charge that would take the total past the budget waits a short
//     time for memory, then is answered 429 with Retry-After.
//   - A project may hold at most its share of the budget (half unless
//     the operator sets MESEDI_UPLOAD_MEMORY_SHARE) while another
//     project holds memory or was refused memory in the last 10
//     seconds. A project alone may use all of it. Signed-out requests
//     together may hold at most an eighth of it. A signed-out charge
//     that could never fit in that eighth is not kept waiting: it is
//     refused with 413 and a message naming the limit, never 429
//     (prekey_body_memory.go).
//   - A charge larger than the whole budget, or larger than its
//     project's share while others ask, is checked alone (owner
//     decisions of 21 December, "Pause briefly, check alone" and "Cut
//     stalled work after 5 s"). It takes the alone turn; new work waits
//     while the work in progress finishes; whatever still holds memory
//     5 seconds later is cut off and answered 429, unless the operator
//     sets MESEDI_UPLOAD_MEMORY_WAIT_FOR_ALL=1; and it then runs with
//     nothing else holding memory. Every turn, run or given up, is
//     followed by a pause at least as long as the turn and never under 2
//     seconds, and a project does not take two turns in a row while
//     another asks for one. The memory it uses is its own measured cost,
//     which can be more than the budget; an operator or a project can
//     bound it with the run size limit (run_size_limit.go).
//   - A request is cut off only before it saves anything, so the 429 a
//     cut-off request gets is true when it says to send the request
//     again: nothing of it was saved. The store tells the request's
//     account before each save made for it (store.BeforeSaving). The
//     first save marks the request as past the cut (passCut): from
//     there on it is not cut off, it finishes what it began saving and
//     is answered as usual, and the request checked alone waits for it
//     as it does for a background job. A request cut off before its
//     first save is refused that save and every later one.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"mesedi/backend/internal/store"
)

const (
	uploadMemoryShareEnv     = "MESEDI_UPLOAD_MEMORY_SHARE"
	uploadMemoryShareDefault = 50
	// askWindow is how long a refused project still counts as asking.
	askWindow = time.Duration(uploadRetryAfterSec) * time.Second
	// minAloneGap is the least time other work has between two alone
	// turns.
	minAloneGap = 2 * time.Second
)

// memoryWait is how long a charge waits for memory before 429, and
// aloneWait how long a charge larger than the budget waits for its turn
// to run alone. Variables so tests can shorten them.
var (
	memoryWait = 5 * time.Second
	aloneWait  = 30 * time.Second
)

// uploadMemoryWaitForAllEnv keeps an alone turn waiting for all work in
// progress instead of cutting off what still holds memory 5 s in.
const uploadMemoryWaitForAllEnv = "MESEDI_UPLOAD_MEMORY_WAIT_FOR_ALL"

// UploadMemoryWaitForAllEnv names that setting for main.go and the docs.
func UploadMemoryWaitForAllEnv() string { return uploadMemoryWaitForAllEnv }

// UploadMemoryShareEnv names the share setting for main.go and the docs.
func UploadMemoryShareEnv() string { return uploadMemoryShareEnv }

// ParseUploadMemoryShare reads MESEDI_UPLOAD_MEMORY_SHARE: a whole
// percentage from 1 to 100; 100 lets a project use the whole budget even
// while others ask.
func ParseUploadMemoryShare(raw string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 1 || n > 100 {
		return 0, fmt.Errorf("want a whole percentage from 1 to 100, got %q", raw)
	}
	return n, nil
}

// SetUploadMemoryShare sets a project's share of the budget, in percent.
func SetUploadMemoryShare(pct int) {
	uploadMemory.mu.Lock()
	defer uploadMemory.mu.Unlock()
	uploadMemory.sharePct = int64(pct)
}

// memBudget is the budget and what is held against it.
type memBudget struct {
	mu        sync.Mutex
	budget    int64                // bytes, 0 for none
	sharePct  int64                // a project's most, in percent, while another asks
	held      int64                // bytes held now, by every account
	byProject map[string]int64     // max: one entry per party holding memory now
	asked     map[string]time.Time // max: one entry per party refused in the last askWindow
	holders   map[*memAccount]bool // max: one entry per account holding memory now
	changed   chan struct{}        // closed and replaced whenever memory is given back
	// waitForAll keeps an alone turn waiting for every piece of work in
	// progress, however long, instead of cutting it off.
	waitForAll bool

	turn       *memAccount          // the account whose alone turn it is: draining, then running alone
	turnStart  time.Time            // when that turn began to drain
	aloneSince time.Time            // when the account running alone started
	nextAlone  time.Time            // the earliest the next alone turn may start
	lastAlone  string               // the party of the last alone turn
	aloneAsked map[string]time.Time // max: one entry per party that asked for an alone turn in the last askWindow
}

var uploadMemory = &memBudget{
	budget:     uploadMemoryDefault * 1024 * 1024,
	sharePct:   uploadMemoryShareDefault,
	byProject:  make(map[string]int64),
	asked:      make(map[string]time.Time),
	holders:    make(map[*memAccount]bool),
	changed:    make(chan struct{}),
	aloneAsked: make(map[string]time.Time),
}

// SetUploadMemoryMB sets the server-wide budget; 0 removes it.
func SetUploadMemoryMB(mb int) {
	uploadMemory.mu.Lock()
	defer uploadMemory.mu.Unlock()
	uploadMemory.budget = int64(mb) * 1024 * 1024
	uploadMemory.notifyLocked()
}

// SetUploadMemoryWaitForAll makes an alone turn wait for every piece of
// work in progress to finish, as it did before such work was cut off
// (MESEDI_UPLOAD_MEMORY_WAIT_FOR_ALL=1).
func SetUploadMemoryWaitForAll(on bool) {
	uploadMemory.mu.Lock()
	defer uploadMemory.mu.Unlock()
	uploadMemory.waitForAll = on
}

// budgetOn reports whether the server-wide budget applies.
func budgetOn() bool {
	uploadMemory.mu.Lock()
	defer uploadMemory.mu.Unlock()
	return uploadMemory.budget > 0
}

// uploadMemoryHeld is what every account holds now; for tests.
func uploadMemoryHeld(context.Context) int64 {
	uploadMemory.mu.Lock()
	defer uploadMemory.mu.Unlock()
	return uploadMemory.held
}

func (m *memBudget) notifyLocked() {
	close(m.changed)
	m.changed = make(chan struct{})
}

// The parties that are not a project. Project ids never contain a
// space, so these cannot collide with one.
const (
	partySignedOut = "(signed out)"
	partyOperator  = "(operator)"
)

// signedOutShareDiv bounds what signed-out requests hold together: an
// eighth of the budget, whoever else is asking. Their bodies are small
// (PublicRequestBodyLimit), and without a bound connections that stop
// sending could hold the whole budget against every project.
const signedOutShareDiv = 8

// memAccount is what one request or one background job holds.
type memAccount struct {
	project   string // the party: a project id, partySignedOut or partyOperator
	signedOut bool
	held      int64  // guarded by uploadMemory.mu
	isAlone   bool   // guarded by uploadMemory.mu: running alone now
	aloneBase int64  // guarded by uploadMemory.mu: what it held before its charge checked alone
	cut       func() // ends a request's work, reading and writing; nil for a background job
	wasCut    bool   // guarded by uploadMemory.mu
	// endWork ends the request's work alone (its context), without
	// touching its connection; nil for a background job.
	endWork func()
	// pastCut is set once a request has begun saving: before its first
	// save, whichever route it is (beforeSaving), and by a run's end
	// and an event upload themselves just before theirs. From there on
	// it is not cut off. Guarded by uploadMemory.mu.
	pastCut bool
	// preKeyBody is the size of the body of a request made before
	// there is a key, which is charged at preKeyCheckFactor
	// (prekey_body_memory.go); 0 for every other request. Set before
	// the handler runs and read only by the request itself.
	preKeyBody int64
}

type ctxKeyMemAccountT struct{}

var ctxKeyMemAccount ctxKeyMemAccountT

// memAccountFor returns the request's account, making one when the
// request has none yet, with the writer and request the rest of the
// chain must use. done gives back everything the account holds; it does
// nothing when the account was already there, since whoever made it
// gives it back.
//
// A request's account can be cut off while an alone turn waits for it
// (cutStalled), as long as the request has saved nothing: its work is
// ended (its context is cancelled), a read of its body that is waiting
// on the client is ended, and, unless it had already succeeded, it is
// answered 429 with Retry-After (cutAnswer), so the sender tries
// again; nothing of it was saved and nothing of it is saved afterwards
// (beforeSaving). Its connection ends with its answer, and the sender's
// next request opens a new one (cut_off_connection.go). A request that
// had begun its answer before the cut came has a second to finish
// writing it and keeps its connection.
func memAccountFor(w http.ResponseWriter, r *http.Request) (acct *memAccount, outW http.ResponseWriter, out *http.Request, done func()) {
	if a, ok := r.Context().Value(ctxKeyMemAccount).(*memAccount); ok {
		return a, w, r, func() {}
	}
	a := newMemAccount("")
	a.project, a.signedOut = requestParty(r)
	ctx, cancel := context.WithCancelCause(r.Context())
	line := newCutLine(w)
	answer := &cutAnswer{ResponseWriter: w, acct: a, line: line}
	a.endWork = func() { cancel(errMemoryCutOff) }
	a.cut = func() {
		line.stop()
		cancel(errMemoryCutOff)
	}
	// The memory is given back before the connection is ended
	// (cutLine.end), so that keeps nothing from the request that waits.
	done = func() {
		a.close()
		cancel(nil)
		line.end(answer.whole())
	}
	// Every save the store makes for this request tells the account
	// first, so the request is cut off only before it saves anything.
	ctx = store.BeforeSaving(context.WithValue(ctx, ctxKeyMemAccount, a), a.beforeSaving)
	return a, answer, r.WithContext(ctx), done
}

// requestParty is the party a request's memory is counted against: its
// project, the operator, or the signed-out requests together.
func requestParty(r *http.Request) (party string, signedOut bool) {
	if projectID, _ := ProjectIDFromContext(r.Context()); projectID != "" {
		return projectID, false
	}
	if _, operator := r.Context().Value(ctxKeyAdminAuthMethod).(string); operator {
		return partyOperator, false
	}
	return partySignedOut, true
}

// errMemoryCutOff is the cause a cut-off request's context ends with.
var errMemoryCutOff = errors.New("cut off so that a request checked alone could start")

// errCutBeforeSaving is what a save gets when its request was cut off
// before the save began. It reads as the request's context having
// ended, which it has, so a handler treats it as it treats any save
// that its ended request stopped.
var errCutBeforeSaving = fmt.Errorf("the request was cut off before this save began, so it was not made: %w", context.Canceled)

// beforeSaving is what the store calls before each save made for the
// account's request (store.BeforeSaving). The first call is the last
// point where the request may be cut off (passCut); every later call
// finds it already past that point. A request that was cut off before
// is refused the save: it is answered 429, which tells its sender that
// nothing of it was saved. Its context is ended here as well, in case
// the save is reached before the cut has ended it.
func (a *memAccount) beforeSaving() error {
	if a.passCut() {
		return nil
	}
	if a.endWork != nil {
		a.endWork()
	}
	return errCutBeforeSaving
}

// cutAnswer answers a request that was cut off: an answer that is not a
// success (the 499 or 5xx its handler gives when its work is ended)
// becomes 429 with Retry-After, and the handler's own body is dropped.
// A success, or a refusal of the request itself (4xx), stands. Whatever
// the answer of a request cut off before it began, it says that the
// connection ends with it (cutLine.answering).
type cutAnswer struct {
	http.ResponseWriter
	acct     *memAccount
	line     *cutLine // nil for an answer made without memAccountFor
	wrote    bool
	replaced bool
	// stated is the length the answer's headers state, -1 for none, and
	// written what the handler has written of it.
	stated, written int64
}

func (c *cutAnswer) WriteHeader(code int) {
	if c.wrote {
		if !c.replaced {
			c.ResponseWriter.WriteHeader(code)
		}
		return
	}
	c.wrote = true
	cut := c.acct.cutOff()
	if c.line != nil {
		c.line.answering(cut)
	}
	if (code == statusClientClosedRequest || code >= 500) && cut {
		c.replaced = true
		writeUploadMemoryBusy(c.ResponseWriter)
		return
	}
	c.stated = -1
	if n, err := strconv.ParseInt(c.Header().Get("Content-Length"), 10, 64); err == nil {
		c.stated = n
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *cutAnswer) Write(b []byte) (int, error) {
	if !c.wrote {
		c.WriteHeader(http.StatusOK)
	}
	if c.replaced {
		return len(b), nil
	}
	n, err := c.ResponseWriter.Write(b)
	c.written += int64(n)
	return n, err
}

// whole reports whether the answer is all there: the busy answer put
// in the handler's place, which is written in one piece with its
// length, or an answer of the handler's that stated its length and has
// written all of it. Such an answer needs nothing more from the server
// to be complete on the wire.
func (c *cutAnswer) whole() bool {
	return c.wrote && (c.replaced || (c.stated >= 0 && c.written == c.stated))
}

// Flush, FlushError and Unwrap keep streaming answers and
// http.ResponseController working through the wrapper. The flush goes
// through a ResponseController, which follows Unwrap down to the
// connection: the writer wrapped here is often another wrapper (the
// request log's), and asking only that one for http.Flusher sent
// nothing, so a stream's first bytes waited in the server's buffer
// until the handler wrote more than the buffer holds. A replaced
// answer was written whole by writeUploadMemoryBusy; nothing of the
// handler's is flushed after it.
func (c *cutAnswer) Flush() { _ = c.FlushError() }

// FlushError is Flush that reports why the flush did not reach the
// connection; http.ResponseController prefers it. A flush before any
// answer begins the answer, as the server's own flush does, and it
// begins here so that the request's line knows.
func (c *cutAnswer) FlushError() error {
	if c.replaced {
		return nil
	}
	if !c.wrote {
		c.WriteHeader(http.StatusOK)
	}
	return http.NewResponseController(c.ResponseWriter).Flush()
}

func (c *cutAnswer) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// newMemAccount is an account for a background job; close it when the
// job ends.
func newMemAccount(projectID string) *memAccount { return &memAccount{project: projectID} }

// cutOff reports whether the account's request was cut off to let an
// alone turn start.
func (a *memAccount) cutOff() bool {
	if a == nil {
		return false
	}
	uploadMemory.mu.Lock()
	defer uploadMemory.mu.Unlock()
	return a.wasCut
}

// take holds n bytes now, or reports false. Refusals are remembered, so
// that other projects keep to their share while this one asks.
func (a *memAccount) take(n int64) bool {
	m := uploadMemory
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.takeLocked(a, n, time.Now())
}

// capLocked is the most a's party may hold now: an eighth of the budget
// for signed-out requests; for anyone else the share while another party
// asks, and otherwise the whole budget.
func (m *memBudget) capLocked(a *memAccount, now time.Time) int64 {
	if a.signedOut {
		return m.budget / signedOutShareDiv
	}
	if m.sharePct < 100 && m.othersAskingLocked(a.project, now) {
		return m.budget * m.sharePct / 100
	}
	return m.budget
}

func (m *memBudget) takeLocked(a *memAccount, n int64, now time.Time) bool {
	if n < 0 {
		n = 0
	}
	if m.budget > 0 && !a.isAlone {
		// While an alone turn drains, new work waits; work already in
		// progress (holding memory) may go on and finish.
		refuse := m.turn != nil && m.turn != a && a.held == 0
		if !refuse && m.held+n > m.budget {
			refuse = true
		}
		if !refuse && m.byProject[a.project]+n > m.capLocked(a, now) {
			refuse = true
		}
		if refuse {
			m.asked[a.project] = now
			return false
		}
	}
	if n == 0 {
		return true
	}
	m.held += n
	m.byProject[a.project] += n
	a.held += n
	m.holders[a] = true
	return true
}

// othersAskingLocked reports whether a party other than p holds memory
// now or was refused memory within askWindow. Old refusals are forgotten
// as it looks.
func (m *memBudget) othersAskingLocked(p string, now time.Time) bool {
	for q, held := range m.byProject {
		if q != p && held > 0 {
			return true
		}
	}
	asking := false
	for q, at := range m.asked {
		if now.Sub(at) > askWindow {
			delete(m.asked, q)
			continue
		}
		if q != p {
			asking = true
		}
	}
	return asking
}

// give returns n of what the account holds. A nil account holds
// nothing.
func (a *memAccount) give(n int64) {
	if a == nil {
		return
	}
	m := uploadMemory
	m.mu.Lock()
	defer m.mu.Unlock()
	m.giveLocked(a, n)
}

func (m *memBudget) giveLocked(a *memAccount, n int64) {
	if n > a.held {
		n = a.held
	}
	if n <= 0 {
		return
	}
	a.held -= n
	m.held -= n
	m.byProject[a.project] -= n
	if m.byProject[a.project] <= 0 {
		delete(m.byProject, a.project)
	}
	if a.held == 0 {
		delete(m.holders, a)
	}
	// An alone turn ends when its charge is given back, even when the
	// account holds other memory still; a request or job that goes on
	// (an export of several large runs, the hourly fold) asks again for
	// its next large run, after the pause.
	if a.isAlone && a.held <= a.aloneBase {
		m.endAloneLocked(a, time.Now())
	}
	m.notifyLocked()
}

// close gives back everything the account holds and ends its alone turn.
func (a *memAccount) close() {
	if a == nil {
		return
	}
	m := uploadMemory
	m.mu.Lock()
	defer m.mu.Unlock()
	m.giveLocked(a, a.held)
	m.endAloneLocked(a, time.Now())
}

// endAloneLocked ends a's turn, whether it ran alone or gave up while
// draining. Other work then has at least as long as the turn took, and
// never less than minAloneGap, before the next turn begins to drain.
func (m *memBudget) endAloneLocked(a *memAccount, now time.Time) {
	a.isAlone = false
	if m.turn != a {
		return
	}
	gap := now.Sub(m.turnStart)
	if gap < minAloneGap {
		gap = minAloneGap
	}
	m.nextAlone = now.Add(gap)
	m.lastAlone = a.project
	m.turn = nil
	m.notifyLocked()
}

// neverFitsLocked reports a signed-out charge that no wait can bring:
// with what its request holds already it is more than the eighth
// signed-out requests may hold together, and a signed-out request is
// never checked alone.
func (m *memBudget) neverFitsLocked(a *memAccount, n int64) bool {
	return m.budget > 0 && a.signedOut && a.held+n > m.budget/signedOutShareDiv
}

// neverFits is neverFitsLocked for a caller that has to choose between
// "busy, try again" and "too large": a charge takeWait refused is
// answered 413 when this reports true, since trying again cannot help.
func (a *memAccount) neverFits(n int64) bool {
	uploadMemory.mu.Lock()
	defer uploadMemory.mu.Unlock()
	return uploadMemory.neverFitsLocked(a, n)
}

// takeWait holds n bytes, waiting for memory as long as wait allows. A
// charge more than the whole budget, or more than its party's share
// while others ask, is checked alone (takeAlone). It reports false when
// the memory did not come in time or ctx ended, and at once, without
// waiting, for a signed-out charge that could never fit (neverFits).
func (a *memAccount) takeWait(ctx context.Context, n int64, wait time.Duration) bool {
	if a.take(n) {
		return true
	}
	m := uploadMemory
	m.mu.Lock()
	needsAlone := m.budget > 0 && !a.signedOut && (n > m.budget || n > m.capLocked(a, time.Now()))
	never := m.neverFitsLocked(a, n)
	m.mu.Unlock()
	if never {
		return false
	}
	if needsAlone {
		if wait < aloneWait {
			wait = aloneWait
		}
		return a.takeAlone(ctx, n, wait)
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		m.mu.Lock()
		if m.takeLocked(a, n, time.Now()) {
			m.mu.Unlock()
			return true
		}
		changed := m.changed
		m.mu.Unlock()
		select {
		case <-changed:
		case <-deadline.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

// aloneUnfairLocked reports whether p had the last alone turn while
// another party asked for one within askWindow; that party goes first.
func (m *memBudget) aloneUnfairLocked(p string, now time.Time) bool {
	if m.lastAlone != p {
		return false
	}
	for q, at := range m.aloneAsked {
		if now.Sub(at) > askWindow {
			delete(m.aloneAsked, q)
			continue
		}
		if q != p {
			return true
		}
	}
	return false
}

// takeAlone takes the alone turn, holds back new work while the work in
// progress finishes, and then holds n with nothing else holding memory.
//
//   - A request that already holds memory may wait for the turn: if
//     another turn drains first, it is cut off like any other holder, so
//     the two cannot hold each other up. A background job and a
//     request that has begun saving, which cannot be cut off, and every
//     account when the operator keeps turns waiting for all work, are
//     refused at once instead, since waiting they would hold memory the
//     turn has to wait for.
//   - Work still holding memory memoryWait after the drain began is cut
//     off (its work is ended, a read of its body that is waiting on the
//     client is ended, unless it had succeeded its answer is 429, and
//     its connection ends with its answer), unless the
//     operator set MESEDI_UPLOAD_MEMORY_WAIT_FOR_ALL. Background jobs
//     and requests that have begun saving are never cut; they finish.
func (a *memAccount) takeAlone(ctx context.Context, n int64, wait time.Duration) bool {
	m := uploadMemory
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		m.mu.Lock()
		now := time.Now()
		if m.turn == nil && !now.Before(m.nextAlone) && !m.aloneUnfairLocked(a.project, now) {
			m.turn, m.turnStart = a, now
			delete(m.aloneAsked, a.project)
			m.mu.Unlock()
			break
		}
		m.aloneAsked[a.project] = now
		if a.held > 0 && (a.cut == nil || a.pastCut || m.waitForAll) {
			m.mu.Unlock()
			return false
		}
		changed := m.changed
		pause := time.Until(m.nextAlone)
		m.mu.Unlock()
		if pause <= 0 || pause > wait {
			pause = wait
		}
		t := time.NewTimer(pause)
		select {
		case <-changed:
		case <-t.C:
		case <-deadline.C:
			t.Stop()
			return false
		case <-ctx.Done():
			t.Stop()
			return false
		}
		t.Stop()
	}
	cutAt := time.NewTimer(memoryWait)
	defer cutAt.Stop()
	for {
		m.mu.Lock()
		if m.held == a.held {
			a.isAlone, a.aloneBase = true, a.held
			m.aloneSince = time.Now()
			m.takeLocked(a, n, m.aloneSince)
			m.mu.Unlock()
			return true
		}
		changed := m.changed
		m.mu.Unlock()
		select {
		case <-changed:
		case <-cutAt.C:
			m.cutStalled(a)
		case <-deadline.C:
			a.endTurn()
			return false
		case <-ctx.Done():
			a.endTurn()
			return false
		}
	}
}

// cutStalled cuts off every request other than the turn's own that
// still holds memory and has not begun saving, unless the operator
// keeps the turn waiting for all.
func (m *memBudget) cutStalled(turn *memAccount) {
	m.mu.Lock()
	if m.waitForAll {
		m.mu.Unlock()
		return
	}
	var cuts []func()
	for h := range m.holders {
		if h != turn && h.cut != nil && !h.wasCut && !h.pastCut {
			h.wasCut = true
			cuts = append(cuts, h.cut)
		}
	}
	m.mu.Unlock()
	for _, cut := range cuts {
		cut()
	}
}

// passCut marks the account's request as past the point where a
// request checked alone may cut it off, and reports false when it was
// cut off already. It is called before a request saves anything: by
// the store's notice for every route (beforeSaving), and by a run's
// end and an event upload themselves, which answer 429 at once when
// they were cut off. A request that was cut off answers 429 with
// nothing of it saved, and one that was not is never cut off
// afterwards, so what it started saving is finished. A nil account (a
// handler called directly) was never cut.
func (a *memAccount) passCut() bool {
	if a == nil {
		return true
	}
	uploadMemory.mu.Lock()
	defer uploadMemory.mu.Unlock()
	if a.wasCut {
		return false
	}
	a.pastCut = true
	return true
}

// moveTo moves n bytes of what the account holds to dst, an account of
// the same party, without giving them back in between: a run's end
// hands the memory for its checks to the checks, which outlive the
// request. When the bytes were checked alone, the alone turn moves with
// them and ends when dst gives them back. Either account may be nil;
// then nothing moves.
func (a *memAccount) moveTo(dst *memAccount, n int64) {
	if a == nil || dst == nil {
		return
	}
	m := uploadMemory
	m.mu.Lock()
	defer m.mu.Unlock()
	if n > a.held {
		n = a.held
	}
	if n <= 0 {
		return
	}
	a.held -= n
	m.byProject[a.project] -= n
	if m.byProject[a.project] <= 0 {
		delete(m.byProject, a.project)
	}
	if a.held == 0 {
		delete(m.holders, a)
	}
	dst.held += n
	m.byProject[dst.project] += n
	m.holders[dst] = true
	if a.isAlone && a.held <= a.aloneBase {
		a.isAlone = false
		dst.isAlone, dst.aloneBase = true, dst.held-n
		if m.turn == a {
			m.turn = dst
		}
	}
}

// endTurn gives up an alone turn that did not start.
func (a *memAccount) endTurn() {
	m := uploadMemory
	m.mu.Lock()
	defer m.mu.Unlock()
	m.endAloneLocked(a, time.Now())
}

// holdRequestMemory charges n bytes to the request's account for the
// rest of the request, waiting as takeWait does. On false it has
// answered: 429 when the memory is in use, and 413 when the request is
// signed out and the charge could never fit (neverFits), so that no
// sender is told to try again a request that cannot succeed.
func holdRequestMemory(w http.ResponseWriter, r *http.Request, n int64) bool {
	a, ok := r.Context().Value(ctxKeyMemAccount).(*memAccount)
	if !ok {
		// Every route that charges memory runs behind memAccountFor; a
		// handler called without it holds nothing rather than leaking.
		return true
	}
	if a.takeWait(r.Context(), n, memoryWait) {
		return true
	}
	if a.neverFits(n) {
		writeSignedOutNeverFits(w)
		return false
	}
	writeUploadMemoryBusy(w)
	return false
}
