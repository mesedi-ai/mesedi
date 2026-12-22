package api

// Reads that load many run records are charged to the server's memory
// budget at their measured cost before they read (memory_budget.go;
// owner decision of 21 December 2026, "Count all"). A run's text (its
// crash signature, SDK version and language, ids, tenant id) has no
// length limit when it is saved, so even a list of a few runs can hold
// a great deal: 25 runs carrying 8 MB of crash signature and SDK version
// each once took one GET /executions to 1,109 MB of heap, charged
// nothing.
//
// Before each such read the store measures exactly the rows the read
// will return (store.RunListReadStore), and the request is charged
// listReadFactor times their text plus listReadPerRow for each row.
// Nothing is refused for being long; a read larger than the budget runs
// alone, as every other charge does.
//
// FACTORS (measured on 21 December 2026 by
// TestEachListReadsChargeCoversTheMemoryItUses, with text made of "<",
// which JSON writes as six bytes, the costliest character to answer):
//
//   - text: at its peak the run list held 23.9 times its text, a
//     failure group's runs 21.8, the admin project export 22.5 (with
//     each run's events at their own charge), the admin project detail
//     19.3, the topology 19.2, cost by tenant and a webhook's deliveries
//     16.8, the compromised key report 10.6 and the AI explanation's
//     sample runs 8.2; charged 32 for every one;
//   - rows: 200 short runs held 921 bytes a row, a topology of 5,000
//     runs 1,519 and an export of 5,000 short runs 1,376; charged
//     2,048 a row.

import (
	"context"
	"net/http"
	"time"

	"mesedi/backend/internal/store"
)

const (
	listReadFactor = 32
	listReadPerRow = 2048
)

// listSizer measures a read before it is made.
type listSizer func(ctx context.Context) (store.ListSize, error)

// listReadCost is what holding the rows a read returns costs.
func listReadCost(size store.ListSize, factor int64) int64 {
	return listCostAt(size, factor, listReadPerRow)
}

// listCostAt is listReadCost for work measured at its own cost a row.
func listCostAt(size store.ListSize, factor, perRow int64) int64 {
	return size.TextBytes*factor + size.Rows*perRow
}

// holdListRead charges a read of many records to the request for the
// rest of the request, waiting for memory as holdRequestMemory does. On
// false it has answered 429 and the read must not be made. A request
// with no memory account (a handler called directly) holds nothing, so
// nothing is measured. When the size cannot be read, the read goes on
// uncharged and is logged: the read that follows meets the same
// database and reports its own error.
func (h *Handlers) holdListRead(w http.ResponseWriter, r *http.Request, what string, size listSizer, factor int64) bool {
	if !budgetOn() || requestMemAccount(r.Context()) == nil {
		return true
	}
	sz, err := size(r.Context())
	if err != nil {
		h.Logger.Warn("list size read failed; reading the list without charging its memory",
			"list", what, "error", err.Error())
		return true
	}
	n := listReadCost(sz, factor)
	if holdRequestMemory(w, r, n) {
		return true
	}
	h.Logger.Warn("request answered busy: the list would pass the server's memory budget",
		"list", what, "path", cleanPath(r.URL.Path), "rows", sz.Rows, "charge_bytes", n)
	return false
}

// takeListRead charges a read of many records to acct, waiting up to
// wait, and returns what it holds. acct may be nil (nothing is
// charged). ok is false when the memory did not come in time; err is
// the size read's error, in which case nothing is charged.
func takeListRead(ctx context.Context, acct *memAccount, size listSizer, factor int64, wait time.Duration) (held int64, ok bool, err error) {
	return takeListReadAt(ctx, acct, size, factor, listReadPerRow, wait)
}

// takeListReadAt is takeListRead for work measured at its own cost a
// row.
func takeListReadAt(ctx context.Context, acct *memAccount, size listSizer, factor, perRow int64, wait time.Duration) (held int64, ok bool, err error) {
	if acct == nil || !budgetOn() {
		return 0, true, nil
	}
	sz, err := size(ctx)
	if err != nil {
		return 0, false, err
	}
	n := listCostAt(sz, factor, perRow)
	if !acct.takeWait(ctx, n, wait) {
		return 0, false, nil
	}
	return n, true, nil
}

// chargeExportDeliveries charges every webhook's delivery log to the
// export's account before any is read. On false it has answered 429.
func (h *Handlers) chargeExportDeliveries(ctx context.Context, w http.ResponseWriter, acct *memAccount, projectID string, hooks []*store.ProjectWebhook) bool {
	for _, wh := range hooks {
		webhookID := wh.WebhookID
		_, ok, err := takeListRead(ctx, acct, func(ctx context.Context) (store.ListSize, error) {
			return h.Store.DeliveriesForWebhookSize(ctx, webhookID, 100_000)
		}, listReadFactor, memoryWait)
		if err == nil && !ok {
			h.Logger.Warn("admin export answered busy: the webhook delivery logs would pass the server's memory budget",
				"project_id", projectID, "webhook_id", webhookID)
			writeUploadMemoryBusy(w)
			return false
		}
	}
	return true
}
