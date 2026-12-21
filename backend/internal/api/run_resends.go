package api

// A run's start sent again, by the same rules as a resent event (owner
// decision, 18 December 2026, "same rules as events"). An SDK sends a
// start again when it never heard the answer. A start sent again exactly
// as saved is answered as started, and the run is counted and alerted on
// once; a changed one is refused with 409, nothing changes, and the
// operator is alerted under MESEDI_CHANGED_EVENT_PAGE_MINUTES. Run ids
// are unique within a project, so a start under an id another project
// uses is a new run of this project, never refused or compared.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// runStartUnstorable refuses a run start or update this server's
// database cannot hold.
const runStartUnstorable = "this run's execution_id, parent_execution_id or tenant_id holds a NUL character or is too long for the database's index, so this server cannot store it"

// runStartChanged refuses a start sent again with different content.
const runStartChanged = "this run was already started with different content, so nothing was changed"

// refuseUncomparedEnds, set by the operator, refuses a start sent again
// for a run saved before migration 069 that matches every start field
// but not the run's end, as the server did before (owner decision, 21
// December 2026, "Answer it, setting keeps 409"). Off, it is answered:
// the run may have been updated since, and such runs never kept what
// was first sent, so an honest resend cannot be told from a changed one.
var refuseUncomparedEnds atomic.Bool

const refuseUncomparedEndsEnvName = "MESEDI_REFUSE_UNCOMPARED_RESENT_ENDS"

// RefuseUncomparedEndsEnv names the operator's environment variable.
func RefuseUncomparedEndsEnv() string { return refuseUncomparedEndsEnvName }

// SetRefuseUncomparedEnds sets the operator's choice.
func SetRefuseUncomparedEnds(v bool) { refuseUncomparedEnds.Store(v) }

// ParseRefuseUncomparedEnds reads the operator's value: 1 or true
// refuses, 0, false or empty answers; anything else is an error.
func ParseRefuseUncomparedEnds(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "0", "false":
		return false, nil
	case "1", "true":
		return true, nil
	}
	return false, fmt.Errorf("%s must be 1 or 0, got %q", refuseUncomparedEndsEnvName, raw)
}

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

// answerRepeatedStart answers a start whose run id is already saved in
// the same project (store.GetRunStart looks in that project only).
func (h *Handlers) answerRepeatedStart(w http.ResponseWriter, r *http.Request, exec *events.Execution, sent string, timeFilled bool, saved *store.RunStart, started time.Time) {
	readStart := time.Now()
	same, savedStatus, err := h.sameStart(r.Context(), exec, sent, timeFilled, saved)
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
		status := exec.Status
		if savedStatus != "" {
			status = savedStatus
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":           true,
			"execution_id": exec.ExecutionID,
			"status":       status,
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
// on. A start carrying its own end is compared on every field the saved
// run holds; when only the end differs, the run may have been updated
// since, so it is answered with the saved status and a warning in the
// log, unless the operator set refuseUncomparedEnds. savedStatus, when
// not empty, is the status to answer with.
func (h *Handlers) sameStart(ctx context.Context, exec *events.Execution, sent string, timeFilled bool, saved *store.RunStart) (matched bool, savedStatus events.ExecutionStatus, err error) {
	if saved.Sent != "" {
		return saved.Sent == sent, "", nil
	}
	old, err := h.Store.GetExecution(ctx, exec.ExecutionID, exec.ProjectID)
	if err != nil {
		return false, "", err
	}
	if old == nil {
		return false, "", store.ErrNotFound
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
		return startOnly, "", nil
	}
	sameEnd := (old.EndedAt == nil && cleaned.EndedAt == nil) ||
		(old.EndedAt != nil && cleaned.EndedAt != nil && at(*old.EndedAt).Equal(at(*cleaned.EndedAt)))
	if old.OutputSummary == cleaned.OutputSummary &&
		old.CrashSignature == cleaned.CrashSignature && old.Status == cleaned.Status && sameEnd &&
		old.DurationMs == cleaned.DurationMs && old.TotalTokensIn == cleaned.TotalTokensIn &&
		old.TotalTokensOut == cleaned.TotalTokensOut && old.EstimatedCostUSD == cleaned.EstimatedCostUSD {
		return true, "", nil
	}
	if refuseUncomparedEnds.Load() {
		return false, "", nil
	}
	h.Logger.Warn("run start sent again for a run saved before fingerprints; its end differs from the saved run, which may have been updated since, so it was answered with the saved status",
		"project_id", exec.ProjectID, "execution_id", h.shownID(ctx, exec.ProjectID, exec.ExecutionID),
		"setting", refuseUncomparedEndsEnvName)
	return true, old.Status, nil
}

// copyString copies a string a pointer holds.
func copyString(s *string) *string {
	if s == nil {
		return nil
	}
	v := *s
	return &v
}
