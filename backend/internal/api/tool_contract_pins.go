package api

// Approval-time tool contract pins: detection hot path plus the REST
// surface (migration 062, store methods in sqlite_tool_pins.go).
//
// Why this exists, in one paragraph: the history-based description
// and definition drift checks need ten calls of baseline, and that
// baseline is built from the traffic itself, so a tool whose
// contract flips on call three is invisible at call three and IS
// the majority by roughly call four. The 2026-09-15 radar named
// this the sharpest open finding. A pin replaces the baseline with
// the operator's approved hash, so the first deviating call fires.
//
// Endpoint surface, all project-scoped through the existing auth
// middleware (ProjectIDFromContext), riding privateHandler's global
// rate limiting with no per-tier cap or tier gating: pins are a
// safety control and every tier gets them.
//
//	GET    /me/tool-pins
//	    → 200 { "pins": [ {tool_name, kind, pinned_hash,
//	            created_at, updated_at, made_by_kind, made_by_id,
//	            confirmed_at, confirmed_by}, ... ] }
//	    made_by_kind is "person" or "api_key" (empty for a pin made
//	    before the maker was recorded); confirmed_at is empty until
//	    a signed-in person confirms the pin.
//
//	PUT    /me/tool-pins/{tool_name}/{kind}
//	    Body: { "pinned_hash": "<64 hex chars>" }
//	    → 200 with the upserted pin
//	    → 400 on unknown kind or malformed hash
//
//	DELETE /me/tool-pins/{tool_name}/{kind}
//	    → 204 on success, 404 when no pin existed
//
//	POST   /me/tool-pins/{tool_name}/{kind}/confirm
//	    A signed-in person confirms a pin (tool_pin_lock.go).
//
// Set and delete both write an audit_event: a pin decides what the
// drift detector treats as the approved contract, so changing one
// is a security-relevant act that belongs in the customer-visible
// audit trail.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"mesedi/backend/internal/detectors"
	"mesedi/backend/internal/store"
)

// checkToolContractPins compares one tool's pins with the run at its
// end. Each pin is compared with every version of its half the run's
// own calls carried, the description versions before the declared
// schemas and within a half the one used last first; each version that
// differs raises the pin's alert. The run's own calls are what is
// judged, so the comparison does not depend on the time a call is
// stamped with nor on what another run did to the tool meanwhile.
//
// Then comes the second look, at the project's most recent call of the
// tool whichever run made it: description before declared schema, and
// at most one alert, raised unless the same alert was just raised for
// one of the run's own versions.
//
// Returns true when any alert was raised (each grouped and notified),
// so the caller ends the run's tool checks there: no other check then
// reports the same change a second time.
func (h *Handlers) checkToolContractPins(
	r *http.Request,
	executionID, authProjectID, toolName string,
	pins map[string]string,
	f *toolFacts,
) bool {
	if len(pins) == 0 {
		return false
	}
	halves := []struct {
		kind   string
		own    []string
		latest string
	}{
		{detectors.PinKindDescription, f.ownDescriptions, f.latestDescription},
		{detectors.PinKindDefinition, f.ownSchemas, f.latestSchema},
	}
	raised := map[string]bool{} // max: one entry per version the run used, and one
	for _, half := range halves {
		pinnedHash, ok := pins[half.kind]
		if !ok {
			continue
		}
		for _, version := range half.own {
			sig, fired := detectors.DetectPinnedContractDrift(toolName, half.kind, version, pinnedHash)
			if !fired || raised[sig] {
				continue
			}
			raised[sig] = true
			h.raiseToolFinding(r, executionID, authProjectID, sig, "tool-contract-pin")
		}
	}
	for _, half := range halves {
		pinnedHash, ok := pins[half.kind]
		if !ok {
			continue
		}
		// An empty hash (a call from an SDK that sends none, a tool
		// with no declared schema) is inconclusive, not a violation;
		// DetectPinnedContractDrift declines on it.
		sig, fired := detectors.DetectPinnedContractDrift(toolName, half.kind, half.latest, pinnedHash)
		if !fired {
			continue
		}
		if !raised[sig] {
			raised[sig] = true
			h.raiseToolFinding(r, executionID, authProjectID, sig, "tool-contract-pin")
		}
		break
	}
	return len(raised) > 0
}

// raiseToolFinding saves one finding of the tool checks for the run and
// asks for its notification. what names the check in the log.
func (h *Handlers) raiseToolFinding(r *http.Request, executionID, projectID, signature, what string) {
	isNew, gErr := h.Store.GroupToolSchemaDrift(r.Context(), executionID, projectID, signature)
	if gErr != nil {
		h.Logger.Warn(what+" grouping failed (continuing)",
			"execution_id", executionID,
			"signature", signature,
			"error", gErr.Error(),
		)
	}
	h.maybeFireWebhook(r, projectID, store.FailureClassToolSchemaDrift, signature, isNew, gErr)
}

// validPinKind reports whether kind is one of the two contract
// halves a pin can cover.
func validPinKind(kind string) bool {
	return kind == detectors.PinKindDefinition ||
		kind == detectors.PinKindDescription
}

// validPinHash reports whether s looks like the SHA-256 hex both
// SDK-computed hashes use: exactly 64 characters, hex alphabet.
// Case-insensitive on input; callers store the lowercased form so
// comparisons against SDK output (lowercase hex) never miss on
// case.
func validPinHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'f':
		case c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}

// HandleListToolContractPins returns every pin for the caller's
// project.
func (h *Handlers) HandleListToolContractPins(w http.ResponseWriter, r *http.Request) {
	authProjectID, ok := ProjectIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "no project context")
		return
	}
	// A tool's name has no length limit; the list is charged before it
	// is read (text_list_memory.go).
	if !h.holdListRead(w, r, "tool pins", func(ctx context.Context) (store.ListSize, error) {
		return h.Store.ToolContractPinsSize(ctx, authProjectID)
	}, textListFactor) {
		return
	}
	pins, err := h.Store.ListToolContractPins(r.Context(), authProjectID)
	if err != nil {
		h.Logger.Error("list tool_contract_pins failed",
			"project_id", authProjectID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not list tool pins")
		return
	}
	if pins == nil {
		pins = []*store.ToolContractPin{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"pins": pins})
}

// HandleSetToolContractPin upserts the approved contract hash for
// (tool, kind).
func (h *Handlers) HandleSetToolContractPin(w http.ResponseWriter, r *http.Request) {
	if !h.requireRole(w, r, "write") {
		return
	}
	authProjectID, ok := ProjectIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "no project context")
		return
	}
	toolName := r.PathValue("tool_name")
	kind := r.PathValue("kind")
	if toolName == "" {
		writeError(w, http.StatusBadRequest, "tool_name is required")
		return
	}
	// A pin is found again by its tool name, so a name that looks like a
	// key is refused, as run ids are (owner decision G7); it was stored
	// as sent (batch 12 attack review).
	if h.keyShapedID(r.Context(), authProjectID, toolName) {
		writeError(w, http.StatusBadRequest, keyShapedIDMessage)
		return
	}
	if !validPinKind(kind) {
		writeError(w, http.StatusBadRequest,
			"kind must be 'definition' or 'description'")
		return
	}
	var body struct {
		PinnedHash string `json:"pinned_hash"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if !validPinHash(body.PinnedHash) {
		writeError(w, http.StatusBadRequest,
			"pinned_hash must be 64 hex characters (SHA-256)")
		return
	}
	pinnedHash := strings.ToLower(body.PinnedHash)
	// A first pin adds a check of its own, and it also takes the place
	// of the first-seen check and the history checks for that half of
	// the contract. So a first pin whose hash differs from the first-seen
	// one approves a changed tool. A key may still make one, as before;
	// a project or the operator can require that a signed-in person
	// confirm it before it silences those checks (tool_pin_lock.go).
	// Replacing a pin with a different hash approves a changed tool
	// too, so it weakens monitoring; a store error counts as replacing,
	// so the check fails closed.
	existing, perr := h.Store.GetToolContractPins(r.Context(), authProjectID, toolName)
	if old, pinned := existing[kind]; (perr != nil || (pinned && old != pinnedHash)) &&
		!h.requireMayWeaken(w, r, "Replacing a tool contract pin") {
		return
	}
	if err := h.Store.UpsertToolContractPinBy(
		r.Context(), authProjectID, toolName, kind, pinnedHash, pinMakerOf(r.Context()),
	); err != nil {
		h.Logger.Error("upsert tool_contract_pin failed",
			"project_id", authProjectID, "tool_name", toolName,
			"kind", kind, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not save tool pin")
		return
	}
	h.recordAuditEvent(r, "tool_contract_pin_set", "tool", toolName,
		map[string]any{"kind": kind, "pinned_hash": pinnedHash})
	writeJSON(w, http.StatusOK, map[string]any{
		"tool_name":   toolName,
		"kind":        kind,
		"pinned_hash": pinnedHash,
	})
}

// HandleDeleteToolContractPin removes a pin, reverting that (tool,
// kind) to history-based drift detection.
func (h *Handlers) HandleDeleteToolContractPin(w http.ResponseWriter, r *http.Request) {
	if !h.requireRole(w, r, "write") {
		return
	}
	if !h.requireMayWeaken(w, r, "Deleting a tool contract pin") {
		return
	}
	authProjectID, ok := ProjectIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "no project context")
		return
	}
	toolName := r.PathValue("tool_name")
	kind := r.PathValue("kind")
	if toolName == "" || !validPinKind(kind) {
		writeError(w, http.StatusBadRequest, "unknown tool_name or kind")
		return
	}
	err := h.Store.DeleteToolContractPin(r.Context(), authProjectID, toolName, kind)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no pin for that tool and kind")
		return
	}
	if err != nil {
		h.Logger.Error("delete tool_contract_pin failed",
			"project_id", authProjectID, "tool_name", toolName,
			"kind", kind, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not delete tool pin")
		return
	}
	h.recordAuditEvent(r, "tool_contract_pin_deleted", "tool", toolName,
		map[string]any{"kind": kind})
	w.WriteHeader(http.StatusNoContent)
}
