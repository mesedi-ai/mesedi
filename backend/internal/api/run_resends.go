package api

// A run's start sent again, by the same rules as a resent event (owner
// decision, 18 December 2026, "same rules as events"). An SDK sends a
// start again when it never heard the answer. A start sent again exactly
// as saved is answered as started, and the run is counted and alerted on
// once; a changed one is refused with 409, nothing changes, and the
// operator is alerted under MESEDI_CHANGED_EVENT_PAGE_MINUTES; a run id
// another project uses is refused with no alert.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// runIDUsedElsewhere refuses a start whose run id another project uses;
// run ids are unique across the whole server.
const runIDUsedElsewhere = "this execution_id is already used; start the run with a new id"

// runStartUnstorable refuses a run start or update this server's
// database cannot hold.
const runStartUnstorable = "this run's execution_id, parent_execution_id or tenant_id holds a NUL character or is too long for the database's index, so this server cannot store it"

// runStartChanged refuses a start sent again with different content.
const runStartChanged = "this run was already started with different content, so nothing was changed"

// sentFingerprintOf is the SHA-256 of a JSON value's compacted bytes as
// sent: the fingerprint resent events (migration 068) and run starts
// (migration 069) are recognised by.
func sentFingerprintOf(raw []byte) (string, error) {
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return "", err
	}
	sum := sha256.Sum256(compact.Bytes())
	return hex.EncodeToString(sum[:]), nil
}

// decodeRunStart reads a run's start, refusing unknown fields as
// decodeJSON does, and fingerprints it as sent.
func decodeRunStart(body io.Reader, exec *events.Execution) (string, error) {
	var raw json.RawMessage
	if err := json.NewDecoder(body).Decode(&raw); err != nil {
		return "", err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(exec); err != nil {
		return "", err
	}
	if idsRewritten(raw, runIDFields...) {
		return "", errIDRewritten
	}
	return sentFingerprintOf(raw)
}

// answerRepeatedStart answers a start whose run id is already saved.
func (h *Handlers) answerRepeatedStart(w http.ResponseWriter, r *http.Request, exec *events.Execution, sent string, timeFilled bool, saved *store.RunStart, started time.Time) {
	if saved.ProjectID != exec.ProjectID {
		h.Logger.Warn("run start refused: its id is used by another project", "project_id", exec.ProjectID)
		writeError(w, http.StatusConflict, runIDUsedElsewhere)
		return
	}
	readStart := time.Now()
	same, err := h.sameStart(r.Context(), exec, sent, timeFilled, saved)
	if err != nil {
		if h.senderLeftDuringSave(w, r, exec.ProjectID, err, readStart) {
			return
		}
		h.Logger.Error("read run failed", "project_id", exec.ProjectID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not read this run")
		return
	}
	switch {
	case same:
		h.Logger.Info("run start sent again; answered as started", "project_id", exec.ProjectID,
			"execution_id", h.shownID(r.Context(), exec.ProjectID, exec.ExecutionID))
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":           true,
			"execution_id": exec.ExecutionID,
			"status":       exec.Status,
		})
	default:
		h.Logger.Error("run start refused: the run changed", "project_id", exec.ProjectID, "cause", pageCauseClient)
		if changedEventPages.allow(exec.ProjectID, time.Now()) {
			fireAlertWebhook(r, http.StatusConflict, time.Since(started).Milliseconds(), exec.ProjectID, h.Logger)
		}
		writeError(w, http.StatusConflict, runStartChanged)
	}
}

// sameStart reports whether a start sent again is the saved one: by
// fingerprint, or, for a run started before migration 069, by what the
// saved run still shows of its start. The fields only a start sets must
// match: parent run, tenant, SDK version and language, input summary as
// cleaned, and start time unless the server filled it in. A plain start
// (status started, nothing of an end) then matches whatever the run has
// become since, as an SDK's start may be sent again after its run moved
// on; any other start must match every field the saved run holds, so a
// start claiming an end the run does not show is a changed one.
func (h *Handlers) sameStart(ctx context.Context, exec *events.Execution, sent string, timeFilled bool, saved *store.RunStart) (bool, error) {
	if saved.Sent != "" {
		return saved.Sent == sent, nil
	}
	old, err := h.Store.GetExecution(ctx, exec.ExecutionID)
	if err != nil {
		return false, err
	}
	if old == nil {
		return false, store.ErrNotFound
	}
	// The saved run was cleaned as it was saved, so this one is compared
	// cleaned too; its own fields are copied first, pointers included.
	// The saved copy is cleaned again with today's rules, so a rule added
	// since the run started cannot make an identical start look changed.
	h.cleanExecutionText(ctx, old)
	cleaned := *exec
	cleaned.ParentExecutionID = copyString(exec.ParentExecutionID)
	cleaned.TenantID = copyString(exec.TenantID)
	cleaned.APIKeyID = copyString(exec.APIKeyID)
	cleaned.FailureGroupID = copyString(exec.FailureGroupID)
	h.cleanExecutionText(ctx, &cleaned)
	same := func(a, b *string) bool { return (a == nil && b == nil) || (a != nil && b != nil && *a == *b) }
	at := func(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }
	startOnly := same(old.ParentExecutionID, cleaned.ParentExecutionID) && same(old.TenantID, cleaned.TenantID) &&
		old.SDKVersion == cleaned.SDKVersion && old.SDKLanguage == cleaned.SDKLanguage &&
		old.InputSummary == cleaned.InputSummary &&
		(timeFilled || at(old.StartedAt).Equal(at(exec.StartedAt)))
	plainStart := cleaned.Status == events.StatusStarted && cleaned.EndedAt == nil && cleaned.DurationMs == 0 &&
		cleaned.TotalTokensIn == 0 && cleaned.TotalTokensOut == 0 && cleaned.EstimatedCostUSD == 0 &&
		cleaned.OutputSummary == "" && cleaned.CrashSignature == ""
	if !startOnly || plainStart {
		return startOnly, nil
	}
	sameEnd := (old.EndedAt == nil && cleaned.EndedAt == nil) ||
		(old.EndedAt != nil && cleaned.EndedAt != nil && at(*old.EndedAt).Equal(at(*cleaned.EndedAt)))
	return old.OutputSummary == cleaned.OutputSummary &&
		old.CrashSignature == cleaned.CrashSignature && old.Status == cleaned.Status && sameEnd &&
		old.DurationMs == cleaned.DurationMs && old.TotalTokensIn == cleaned.TotalTokensIn &&
		old.TotalTokensOut == cleaned.TotalTokensOut && old.EstimatedCostUSD == cleaned.EstimatedCostUSD, nil
}

// copyString copies a string a pointer holds.
func copyString(s *string) *string {
	if s == nil {
		return nil
	}
	v := *s
	return &v
}
