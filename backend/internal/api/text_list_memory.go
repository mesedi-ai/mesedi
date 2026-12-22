package api

// The other lists that return client text with no length limit when it
// is saved are charged to the server's memory budget before they are
// read, as run lists are (run_list_memory.go): key names, webhook names
// and addresses, invite emails, tool names, audit details, failure
// group signatures and sample run ids, and the run ids of a chain
// export. The store measures exactly the rows each read returns
// (store.TextListReadStore) and the request is charged textListFactor
// times their text plus listReadPerRow for each row. Nothing is refused
// for being long; a read larger than the budget runs alone.
//
// A failure group's webhook notification runs after the answer, so it
// is charged to its own account for as long as it runs: its crash
// signature, which it holds and writes once for each webhook, and every
// enabled webhook it reads.
//
// FACTORS (measured on 21 December 2026 by
// TestEachTextListsChargeCoversTheMemoryItUses, four runs, one of them
// beside the whole suite, the highest of each kept, with text made of
// "<", which JSON writes as six bytes):
//
//   - the lists: at its peak the invites held 30.6 times their text, a
//     list of failure groups 24.9, the audit log 24.7, the API keys
//     24.6, the tool pins 23.4, the admin project detail 21.9, the admin
//     project export 14.7 and the webhooks 14.5; the organization, stats
//     and savings, which only count or sum, at most 1.0. 1,000 short
//     items held at most 2,190 bytes a row, within their text and rows'
//     charge. Charged textListFactor, 48, and listReadPerRow;
//   - a webhook notification held 25.1 times its webhooks' text and
//     signature, and 7,332 bytes for each of 1,000 webhooks: charged
//     textListFactor and dispatchPerWebhook;
//   - a chain export held 38.2 times its run ids (stored digests) and
//     33.8 (sealed runs), and 4,329 bytes a run for 2,000 sealed runs:
//     charged exportIDFactor and exportIDPerRow.
//
// The measurement moves with the garbage collector's timing by up to
// half again under load, so each charge keeps that much above its peak.

import (
	"context"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest"
	"mesedi/backend/internal/store"
)

const (
	textListFactor     = 48
	dispatchPerWebhook = 16384
	exportIDFactor     = 48
	exportIDPerRow     = 8192
)

// dispatchMemoryWait is how long a webhook notification waits for
// memory before it is given up and logged. It runs after the answer,
// so it can wait longer than a request; dispatchTimeout bounds it.
var dispatchMemoryWait = 30 * time.Second

// sumSizes measures several reads as one charge.
func sumSizes(sizers ...listSizer) listSizer {
	return func(ctx context.Context) (store.ListSize, error) {
		var total store.ListSize
		for _, size := range sizers {
			sz, err := size(ctx)
			if err != nil {
				return store.ListSize{}, err
			}
			total.Rows += sz.Rows
			total.TextBytes += sz.TextBytes
		}
		return total, nil
	}
}

// failureGroupsSizer measures a ListFailureGroups read.
func (h *Handlers) failureGroupsSizer(projectID string, opts store.ListFailureGroupsOpts) listSizer {
	return func(ctx context.Context) (store.ListSize, error) {
		return h.Store.FailureGroupsSize(ctx, projectID, opts)
	}
}

// projectSettingsSizer measures a project's webhooks and API keys.
func (h *Handlers) projectSettingsSizer(projectID string) listSizer {
	return sumSizes(
		func(ctx context.Context) (store.ListSize, error) {
			return h.Store.ProjectWebhooksSize(ctx, projectID)
		},
		func(ctx context.Context) (store.ListSize, error) {
			return h.Store.APIKeysForProjectSize(ctx, projectID)
		},
	)
}

// takeDispatchMemory charges a failure group's webhook notification to
// acct before it reads anything: its signature, and every enabled
// webhook. ok is false when the memory did not come in time; err is the
// size read's error, in which case nothing is charged.
func (h *Handlers) takeDispatchMemory(ctx context.Context, acct *memAccount, projectID, signature string) (ok bool, err error) {
	_, ok, err = takeListReadAt(ctx, acct, func(ctx context.Context) (store.ListSize, error) {
		hooks, err := h.Store.EnabledProjectWebhooksSize(ctx, projectID)
		if err != nil {
			return store.ListSize{}, err
		}
		// The group row read back is one more row, holding the
		// signature again.
		hooks.Rows++
		hooks.TextBytes += int64(len(signature))
		return hooks, nil
	}, textListFactor, dispatchPerWebhook, dispatchMemoryWait)
	return ok, err
}

// exportIDsSizer measures the run ids a chain export lists: for each
// checkpoint holding the project's leaf, its stored digests, or when
// none are stored, the runs sealed in its hour. It is measured once for
// the whole export, because the export holds every id until it is
// written, and one charge can run alone when it is larger than the
// budget where a charge added to one already held cannot.
func (h *Handlers) exportIDsSizer(projectID string, cps []store.AnchoredCheckpoint, leavesBySeq map[uint64][]attest.TenantLeaf) listSizer {
	return func(ctx context.Context) (store.ListSize, error) {
		var total store.ListSize
		for _, ac := range cps {
			cp := ac.Checkpoint
			if !hasLeafFor(leavesBySeq[cp.Seq], projectID) {
				continue
			}
			sz, err := h.Store.ExecutionDigestsSize(ctx, projectID, cp.Seq)
			if err == nil && sz.Rows == 0 {
				sz, err = h.Store.SealedExecutionIDsSize(ctx, projectID, cp.IntervalStart, cp.IntervalEnd)
			}
			if err != nil {
				return store.ListSize{}, err
			}
			total.Rows += sz.Rows
			total.TextBytes += sz.TextBytes
		}
		return total, nil
	}
}

// hasLeafFor reports whether a checkpoint's leaves hold the project's.
func hasLeafFor(leaves []attest.TenantLeaf, projectID string) bool {
	for i := range leaves {
		if leaves[i].ProjectID == projectID {
			return true
		}
	}
	return false
}

// takeExportIDs charges a chain export's run ids to its request for
// the rest of the request. ok is false when the memory did not come in
// time.
func takeExportIDs(ctx context.Context, size listSizer) (ok bool, err error) {
	_, ok, err = takeListReadAt(ctx, requestMemAccount(ctx), size, exportIDFactor, exportIDPerRow, memoryWait)
	return ok, err
}
