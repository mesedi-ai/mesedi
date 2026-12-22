package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest"
	"mesedi/backend/internal/store"
)

// rawJSONOrNil carries a stored JSON string into the export without
// re-encoding it.
//
// nil, not an empty json.RawMessage: an empty RawMessage marshals to
// nothing and produces invalid JSON in the enclosing document, whereas
// nil combined with omitempty makes the field disappear, which is the
// honest rendering, since absent means "no offline proof was captured".
//
// Malformed stored JSON is dropped rather than emitted. A verifier
// handed a broken proof would report a verification failure, and the
// only true statement about a proof that will not parse is that there
// isn't one.
func rawJSONOrNil(s string) json.RawMessage {
	if s == "" || !json.Valid([]byte(s)) {
		return nil
	}
	return json.RawMessage(s)
}

// GET /me/chain/export, the file an auditor takes away.
//
// The governing rule, from attest/export.go: this emits DATA, not a claim.
// Mesedi assembles it, so nothing in it may be believed on Mesedi's
// say-so. Every field is either recomputable by the reader or checkable
// against the public transparency log. That is why the response carries
// execution digests rather than a count, and an inclusion proof rather
// than an assurance that the leaf was included.
//
// It also carries nothing about any other tenant. The proof exposes about
// log2(n) opaque sibling hashes; the leaves of other projects are read
// server-side to build it and never leave this process.

// MaxExportExecutions caps how many executions one export will digest.
//
// Digesting is the expensive part: each execution needs its events read
// and folded, which the checkpoint scheduler also does hourly. 20,000 is
// generous for a month of one project's activity and still bounded.
//
// REFUSES rather than truncating, for the reason that governs every cap
// in this system: a silently shortened export is indistinguishable from
// an export of a chain with executions missing, and telling those two
// apart is the entire product.
const MaxExportExecutions = 20000

// buildChainExport assembles one project's export over a sequence range.
//
// Kept separate from the handler so it can be tested against a store
// without an HTTP round trip, and so the handler stays about parsing and
// status codes rather than about evidence.
func (h *Handlers) buildChainExport(
	ctx context.Context, projectID string, fromSeq, toSeq uint64,
) (attest.ChainExport, error) {
	cps, err := h.Store.ListCheckpointRange(ctx, fromSeq, toSeq)
	if err != nil {
		return attest.ChainExport{}, err
	}
	// Leave out the checkpoints at the end of the range that are built but
	// not yet published. That is normal for seconds after each hour, and
	// for as long as anchoring is stalled; a pending anchor is not
	// tampering, and until 2026-11-16 the verifier reported it as a failure
	// (the outside review of 2026-11-15). Only the chain head can be unpublished,
	// because the scheduler builds nothing on an unanchored checkpoint, so
	// an unpublished checkpoint in the middle still fails verification.
	for len(cps) > 0 && cps[len(cps)-1].Anchor.LogEntryID == "" {
		cps = cps[:len(cps)-1]
	}
	if len(cps) == 0 {
		return attest.ChainExport{}, fmt.Errorf(
			"no published checkpoints in range [%d, %d]", fromSeq, toSeq)
	}

	// All tenants' leaves, because an inclusion proof needs the whole
	// level. This map does not leave the process.
	leavesBySeq, err := h.Store.ListCheckpointLeavesRange(ctx, fromSeq, toSeq)
	if err != nil {
		return attest.ChainExport{}, err
	}
	// Each checkpoint's OpenTimestamps receipts, the second anchor.
	timestampsBySeq, err := h.Store.ListCheckpointTimestamps(ctx, fromSeq, toSeq)
	if err != nil {
		return attest.ChainExport{}, fmt.Errorf("list checkpoint timestamps: %w", err)
	}

	// The cadence is measured from the data rather than assumed to be an
	// hour. A verifier told the wrong cadence would accept a chain that
	// had quietly changed it, and hardcoding CheckpointInterval here would
	// make this export lie about a chain built under a different one.
	interval := cps[0].Checkpoint.IntervalEnd.Sub(cps[0].Checkpoint.IntervalStart)
	if interval <= 0 {
		return attest.ChainExport{}, fmt.Errorf(
			"checkpoint %d has a non-positive interval", cps[0].Checkpoint.Seq)
	}

	out := attest.ChainExport{
		Format:          attest.ChainExportFormatV2,
		GeneratedAt:     time.Now().UTC(),
		ProjectID:       projectID,
		IntervalSeconds: int(interval.Seconds()),
	}

	// A run id has no length limit and the export holds every id it
	// lists until it is written, so every hour's ids are charged to the
	// request at once before any is read (text_list_memory.go).
	if ok, err := takeExportIDs(ctx, h.exportIDsSizer(projectID, cps, leavesBySeq)); err != nil {
		return attest.ChainExport{}, fmt.Errorf("size of the exported executions: %w", err)
	} else if !ok {
		return attest.ChainExport{}, errUploadMemory
	}

	totalExecutions := 0
	for _, ac := range cps {
		cp := ac.Checkpoint
		iv := attest.ExportedInterval{
			Checkpoint: cp,
			LogEntryID: ac.Anchor.LogEntryID,
			AnchoredAt: ac.Anchor.AnchoredAt,

			// Both carried verbatim, including when empty. An anchor with
			// no preimage cannot be checked against the log, and the
			// auditor has to be told that rather than left to infer it
			// from a mismatch that looks like tampering.
			LedgerBackend: ac.Anchor.LedgerBackend,
			LeafPreimage:  ac.Anchor.LeafPreimage,
			AnchorProof:   rawJSONOrNil(ac.Anchor.AnchorProofJSON),
			AnchorKind:    ac.Anchor.AnchorKind,
		}
		for _, r := range timestampsBySeq[cp.Seq] {
			iv.Timestamps = append(iv.Timestamps, attest.ExportedTimestamp{
				Calendar: r.CalendarURL, Receipt: r.Receipt, Complete: r.Complete})
		}

		all := leavesBySeq[cp.Seq]
		var mine *attest.TenantLeaf
		for i := range all {
			if all[i].ProjectID == projectID {
				mine = &all[i]
				break
			}
		}

		// No leaf means this project ran nothing in that hour. The
		// checkpoint is still exported, it is part of the chain and its
		// absence would be a gap, but with no leaf, proof or executions.
		if mine == nil {
			out.Intervals = append(out.Intervals, iv)
			continue
		}

		proof, err := attest.ProveTenantLeaf(cp, all, projectID)
		if err != nil {
			return attest.ChainExport{}, fmt.Errorf(
				"prove leaf for %s in checkpoint %d: %w", projectID, cp.Seq, err)
		}

		execs, unavailable, err := h.exportedExecutions(ctx, projectID, cp)
		if err != nil {
			return attest.ChainExport{}, fmt.Errorf(
				"executions for checkpoint %d: %w", cp.Seq, err)
		}

		totalExecutions += len(execs)
		if totalExecutions > MaxExportExecutions {
			return attest.ChainExport{}, fmt.Errorf(
				"this range covers more than %d executions. Request a shorter "+
					"range: a truncated export cannot be told apart from one with "+
					"executions missing", MaxExportExecutions)
		}

		leafCopy := *mine
		iv.Leaf = &leafCopy
		iv.Proof = &proof
		iv.Executions = execs
		iv.DigestsUnavailable = unavailable
		out.Intervals = append(out.Intervals, iv)
	}

	return out, nil
}

// exportedExecutions returns one project's execution digests for one
// checkpoint, in the order its leaf's root was folded over.
//
// The STORED digests (migration 063, 2026-11-16): the values anchored
// with the checkpoint. Until then this recomputed them from current
// events, so one late event (the outside review of 2026-11-15) or a retention
// purge (E4) made an honest export report tampering. Executions whose
// records retention has since deleted keep their stored digest and are
// marked records_deleted.
//
// A leaf sealed before migration 063 has stored digests only where the
// history backfill could prove them. One it could not is returned with
// the recorded reason and no digests. One not yet visited by the
// backfill (it runs at scheduler start) falls back to recomputing, which
// is what every export did before this change.
func (h *Handlers) exportedExecutions(
	ctx context.Context, projectID string, cp attest.Checkpoint,
) ([]attest.ExportedExecution, string, error) {
	stored, err := h.Store.ListExecutionDigests(ctx, projectID, cp.Seq)
	if err != nil {
		return nil, "", fmt.Errorf("stored digests: %w", err)
	}
	if len(stored) > 0 {
		ids := make([]string, len(stored))
		for i, d := range stored {
			ids[i] = d.ExecutionID
		}
		exists, err := h.Store.ExistingExecutionIDs(ctx, projectID, ids)
		if err != nil {
			return nil, "", fmt.Errorf("check retained executions: %w", err)
		}
		// Events that arrived after the hour was anchored are kept but not
		// covered by its digest. The export says so per run, because the
		// export, not the dashboard, is what an auditor holds (the outside
		// review's round 2, 17 November 2026).
		late, err := h.Store.CountEventsAfterDigest(ctx, projectID, ids)
		if err != nil {
			return nil, "", fmt.Errorf("count events after anchoring: %w", err)
		}
		// Each run's report-chain verdict, so the auditor sees which runs
		// are signed and can ask for their single-run files.
		chain, err := h.Store.ListReportChainStatuses(ctx, projectID, ids)
		if err != nil {
			return nil, "", fmt.Errorf("report chain statuses: %w", err)
		}
		out := make([]attest.ExportedExecution, len(stored))
		for i, d := range stored {
			out[i] = attest.ExportedExecution{
				ExecutionID:          d.ExecutionID,
				DigestRoot:           d.Root,
				RecordsDeleted:       !exists[d.ExecutionID],
				EventsAfterAnchoring: late[d.ExecutionID],
				ReportChain:          chain[d.ExecutionID],
			}
		}
		return out, "", nil
	}

	if reason, found, err := h.Store.GetDigestHistoryGap(ctx, cp.Seq, projectID); err != nil {
		return nil, "", fmt.Errorf("digest history gap: %w", err)
	} else if found {
		return nil, reason, nil
	}

	// Not yet backfilled: recompute, in the order the leaf was built.
	ids, err := h.Store.ListSealedExecutionIDs(ctx, projectID, cp.IntervalStart, cp.IntervalEnd)
	if err != nil {
		return nil, "", fmt.Errorf("list sealed executions: %w", err)
	}
	out := make([]attest.ExportedExecution, 0, len(ids))
	acct := requestMemAccount(ctx)
	for _, execID := range ids {
		// One run is held at a time, charged while it is
		// (run_read_memory.go).
		held, ok, err := takeRunRead(ctx, h.Store, acct, execID, projectID, true, runDigestReadFactor, memoryWait)
		if err != nil {
			return nil, "", fmt.Errorf("size of %s: %w", execID, err)
		}
		if !ok {
			return nil, "", errUploadMemory
		}
		evts, err := h.Store.ListDigestEventsForExecution(ctx, execID, projectID)
		if err != nil {
			acct.give(held)
			return nil, "", fmt.Errorf("events for %s: %w", execID, err)
		}
		// ComputeForChain, not Compute: an execution with no events must
		// still appear (the 2026-09-04 stall). Refuse rather than omit an
		// execution: an export missing one the leaf counts is exactly the
		// omission this system exists to make visible.
		d, err := attest.ComputeForChain(execID, evts)
		if err != nil {
			return nil, "", fmt.Errorf("digest execution %s: %w", execID, err)
		}
		out = append(out, attest.ExportedExecution{ExecutionID: execID, DigestRoot: d.Root})
		acct.give(held)
	}
	return out, "", nil
}

func parseSeq(raw string) (uint64, error) {
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("must be a positive whole number")
	}
	return n, nil
}

// HandleChainExport serves the calling project's chain export.
//
//	GET /me/chain/export?from=<seq>&to=<seq>
//	→ 200 application/json, an attest.ChainExport
//	→ 400 on a bad or oversized range
//	→ 404 when the range holds no checkpoints
//
// The project comes from the API key, never from a parameter. There is no
// way to ask for someone else's export because there is nowhere to say
// whose export you want.
//
// RATE LIMIT POSTURE: all tiers, bounded by cost rather than by count.
//
// This is the most expensive read the API serves. A full range digests up
// to MaxExportExecutions executions, each requiring its events read and
// folded, so a caller looping it could do more work than the hourly
// checkpoint scheduler does. It is bounded three ways: the shared
// per-project rate limiter on the private chain, MaxCheckpointRange at
// 744 intervals, and MaxExportExecutions at 20,000 executions, both
// refusing rather than truncating.
//
// Deliberately NOT gated to a paid tier. An agency's ability to verify
// the records it is legally required to retain must not depend on what it
// pays us, that is the one thing in this product that would be indefensible
// to charge for. Revisit the limits if the work becomes a problem; do not
// revisit who is allowed to check their own evidence.
func (h *Handlers) HandleChainExport(w http.ResponseWriter, r *http.Request) {
	authProjectID, ok := ProjectIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "no project context")
		return
	}

	q := r.URL.Query()
	fromSeq, err := parseSeq(q.Get("from"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "from: "+err.Error())
		return
	}
	toSeq, err := parseSeq(q.Get("to"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "to: "+err.Error())
		return
	}

	// Checked here as well as in the store, using the store's own
	// validator rather than a second copy of the rules. Rejecting at the
	// boundary means an obviously bad range never reaches the database,
	// and the caller gets the same message either way.
	if err := store.ValidateCheckpointRange(fromSeq, toSeq); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	export, err := h.buildChainExport(r.Context(), authProjectID, fromSeq, toSeq)
	if errors.Is(err, errUploadMemory) {
		writeUploadMemoryBusy(w)
		return
	}
	if err != nil {
		// The range errors are the caller's to fix and say so plainly;
		// anything else is ours and must not leak internals.
		h.Logger.Warn("chain export failed",
			"project_id", authProjectID, "from", fromSeq, "to", toSeq,
			"error", err.Error())
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, export)
}
