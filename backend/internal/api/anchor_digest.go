package api

// How a run's digest is built for its hourly anchor. From 30 November
// 2026 the anchor covers each report's chain record and signature
// (attest.AlgorithmV2), so a run file whose signatures were deleted no
// longer rebuilds the anchored digest (the outside review's round 4,
// finding N1). Hours anchored earlier keep the first method.

import (
	"context"
	"fmt"

	"github.com/mesedi-ai/mesedi/backend/attest"
	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// chainRecordsForDigest returns the chain record the server stored for
// each of a run's reports, keyed by event id. A report with no record
// (an older SDK) is digested with empty chain fields.
func chainRecordsForDigest(ctx context.Context, st store.Store, executionID, projectID string) (map[string]attest.ChainRecord, error) {
	rows, listErr := st.ListReportChainRows(ctx, executionID, projectID)
	if listErr != nil {
		return nil, fmt.Errorf("chain records for %s: %w", executionID, listErr)
	}
	// One entry per report of this one run, and only for this call: the
	// size cap is the run's own report count, and nothing outlives it.
	out := make(map[string]attest.ChainRecord, len(rows))
	for _, r := range rows {
		out[r.EventID] = attest.ChainRecord{Prev: r.PrevHash, Hash: r.Hash, KeyID: r.KeyID, Signature: r.Signature}
	}
	return out, nil
}

// anchoredMethodDigest builds a run's digest the way its anchor did: the
// method stored with the anchored digest, or the current method for a
// run whose hour is not anchored yet. A digest built any other way would
// not match the published anchor, and its proofs would prove nothing.
func anchoredMethodDigest(ctx context.Context, st store.Store, executionID, projectID string, evts []*events.Event) (attest.Digest, error) {
	alg, found, lookupErr := st.ExecutionDigestAlgorithm(ctx, executionID, projectID)
	if lookupErr != nil {
		return attest.Digest{}, lookupErr
	}
	if found && alg == attest.AlgorithmV1 {
		return attest.Compute(executionID, evts)
	}
	chain, chainErr := chainRecordsForDigest(ctx, st, executionID, projectID)
	if chainErr != nil {
		return attest.Digest{}, chainErr
	}
	return attest.ComputeV2(executionID, evts, chain)
}
