package api

// Reads that load a whole run are charged to the server's memory budget
// at their measured cost before the run is loaded (memory_budget.go;
// owner decision of 21 December 2026, "Count, stream, one at a time").
//
// Each factor is how many times the size of the run's saved event
// payloads the read raised the heap at its peak, measured on 21
// December 2026 with a run of 600 events of 30 KB and one of 6,600
// events (18 to 19 MB of payloads), rounded up with room to spare, plus
// runReadPerEvent for each event:
//
//   - a run's detail page (GET /executions/{id}), and the sample run a
//     failure group analysis reads: 6.1 times, charged 8;
//   - a run's end and the checks it starts: 1.7 times, charged 3;
//   - a run's digest, in a request or the hourly anchoring: 1.9 times,
//     charged 3.
//
// A run's export is written piece by piece instead (run_export.go).

import (
	"context"
	"net/http"
	"time"

	"mesedi/backend/internal/store"
)

// digestMemoryWait is how long the hourly anchoring waits for memory
// for one run before leaving the hour to the next tick.
const digestMemoryWait = 60 * time.Second

// runReadPerEvent is what each event of a run holds beyond its payload
// when the whole run is read: its record, its id and its chain record.
// Measured on 21 December 2026 with 20,000 signed reports of 7 bytes:
// 1,196 bytes each for the detail page, 1,465 for the run end, 1,686
// for the digest.
const runReadPerEvent = 2560

const (
	runDetailReadFactor = 8
	runEndReadFactor    = 3
	runDigestReadFactor = 3
)

// runReadCost is what reading the whole run holds: its saved payload
// bytes times factor, and runReadPerEvent for each event. An error
// reading the size is returned; the caller decides whether the read goes
// on.
func runReadCost(ctx context.Context, st store.Store, executionID, projectID string, digestOnly bool, factor int64) (int64, error) {
	size, err := st.RunEventSize(ctx, executionID, projectID, digestOnly)
	if err != nil {
		return 0, err
	}
	return size.PayloadBytes*factor + size.Events*runReadPerEvent, nil
}

// holdRunRead charges a whole-run read to the request for the rest of
// the request, waiting for memory as holdRequestMemory does. On false it
// has answered 429 and the run must not be read. When the run's size
// cannot be read, the read goes on uncharged and is logged: the read
// that follows meets the same database and reports its own error.
func (h *Handlers) holdRunRead(w http.ResponseWriter, r *http.Request, executionID, projectID string, digestOnly bool, factor int64) bool {
	_, ok := h.holdRunReadCharge(w, r, executionID, projectID, digestOnly, factor)
	return ok
}

// holdRunReadCharge is holdRunRead that also returns what it charged,
// zero when nothing was. A run's end hands that charge to its checks,
// which outlive the request (run_checks.go).
func (h *Handlers) holdRunReadCharge(w http.ResponseWriter, r *http.Request, executionID, projectID string, digestOnly bool, factor int64) (int64, bool) {
	if !budgetOn() {
		return 0, true
	}
	n, err := runReadCost(r.Context(), h.Store, executionID, projectID, digestOnly, factor)
	if err != nil {
		h.Logger.Warn("run size read failed; reading the run without charging its memory",
			"execution_id", executionID, "error", err.Error())
		return 0, true
	}
	if holdRequestMemory(w, r, n) {
		if requestMemAccount(r.Context()) == nil {
			return 0, true
		}
		return n, true
	}
	h.Logger.Warn("request answered busy: reading the whole run would pass the server's memory budget",
		"execution_id", executionID, "path", cleanPath(r.URL.Path), "charge_bytes", n)
	return 0, false
}

// takeRunRead charges one whole-run read to acct, waiting up to wait,
// and returns what it holds so the caller can give it back when the run
// is no longer held. acct may be nil (nothing is charged). ok is false
// when the memory did not come in time.
func takeRunRead(ctx context.Context, st store.Store, acct *memAccount, executionID, projectID string, digestOnly bool, factor int64, wait time.Duration) (held int64, ok bool, err error) {
	if acct == nil || !budgetOn() {
		return 0, true, nil
	}
	n, err := runReadCost(ctx, st, executionID, projectID, digestOnly, factor)
	if err != nil {
		return 0, false, err
	}
	if !acct.takeWait(ctx, n, wait) {
		return 0, false, nil
	}
	return n, true, nil
}

// requestMemAccount is the request's account, nil when it has none (a
// handler called directly, in a test).
func requestMemAccount(ctx context.Context) *memAccount {
	a, _ := ctx.Value(ctxKeyMemAccount).(*memAccount)
	return a
}
