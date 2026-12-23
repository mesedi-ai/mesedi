package api

// A tool pin made with an API key can be held back until a signed-in
// person confirms it.
//
// A pin is the approved contract of a tool. While one exists for a half
// of the contract (the description, or the declared schema), the
// first-seen check and the history checks for that half are skipped:
// the pin is taken as the choice of whoever runs the project. A first
// pin can be made with a write or admin API key, and an agent may hold
// such a key. So an agent whose tool was changed could pin the changed
// description itself, and no alert would be raised.
//
// By default that stays as it is: everything a key can do today, it can
// still do. A project, or the operator for the whole server, can switch
// on a requirement instead:
//
//   - a project, with api_keys.key_pins_need_confirmation, set through
//     PUT /me/api-key-policy {"key_pins_need_confirmation": true};
//   - the operator, with MESEDI_KEY_PINS_NEED_CONFIRMATION=1, for every
//     project. A project cannot switch the operator's requirement off:
//     a request to switch the project's own setting off is then refused
//     with 400, since answering it 200 would say a change was made that
//     was not.
//
// With the requirement on, at each run end a pin silences the
// first-seen check and the history checks for its half only when one of
// these holds:
//
//   - a signed-in person made it;
//   - a signed-in person confirmed it (POST
//     /me/tool-pins/{tool_name}/{kind}/confirm, or by sending the same
//     hash again signed in);
//   - its hash equals the first-seen hash for that half, so it approves
//     nothing that was not there from the start.
//
// Any other pin is still accepted and still checked: a call that
// differs from it raises the pin's own alert. It just does not stand in
// for the other checks. When the pin's own check fires, the run stops
// there, so one change never raises two alerts.
//
// A pin made before the maker was recorded (migration 076) has no
// maker; under the requirement it counts as made with a key, since
// nothing says a person made it.
//
// Switching the requirement on strengthens monitoring, so an admin key
// may; switching it off weakens it, so only an admin signed in to the
// dashboard may. With the requirement off nothing here runs: no extra
// read is made at run end and every pin silences as before.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"

	"mesedi/backend/internal/store"
)

const (
	// apiKeysPinLockKey is the project setting, in the same group as
	// the other API key policy settings.
	apiKeysPinLockKey = "key_pins_need_confirmation"
	// apiKeysPinLockNote is how the setting is named to people.
	apiKeysPinLockNote             = apiKeysSettingGroup + "." + apiKeysPinLockKey
	keyPinsNeedConfirmationEnvName = "MESEDI_KEY_PINS_NEED_CONFIRMATION"
)

// serverKeyPinsNeedConfirmation is the operator's requirement, set once
// at start.
var serverKeyPinsNeedConfirmation atomic.Bool

// KeyPinsNeedConfirmationEnv names the operator's environment variable.
func KeyPinsNeedConfirmationEnv() string { return keyPinsNeedConfirmationEnvName }

// SetServerKeyPinsNeedConfirmation sets the operator's requirement for
// every project.
func SetServerKeyPinsNeedConfirmation(v bool) { serverKeyPinsNeedConfirmation.Store(v) }

// ServerKeyPinsNeedConfirmation reports the operator's requirement.
func ServerKeyPinsNeedConfirmation() bool { return serverKeyPinsNeedConfirmation.Load() }

// ParseKeyPinsNeedConfirmation reads the operator's value: 1 or true
// switches the requirement on, 0, false or empty leaves it off; anything
// else is an error.
func ParseKeyPinsNeedConfirmation(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "0", "false":
		return false, nil
	case "1", "true":
		return true, nil
	}
	return false, fmt.Errorf("%s must be 1 or 0, got %q", keyPinsNeedConfirmationEnvName, raw)
}

// keyPinsNeedConfirmation reports whether a pin made with a key must be
// confirmed before it silences anything for the project: on when the
// operator requires it or the project does.
func (h *Handlers) keyPinsNeedConfirmation(ctx context.Context, projectID string) (bool, error) {
	if serverKeyPinsNeedConfirmation.Load() {
		return true, nil
	}
	row, err := h.Store.GetProjectDetectorThreshold(ctx, projectID, apiKeysSettingGroup, apiKeysPinLockKey)
	if errors.Is(err, store.ErrNotFound) || (err == nil && row == nil) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	v, perr := parseBoolJSON(row.ValueJSON)
	if perr != nil {
		// Only this file writes the row; if it is unreadable, the safe
		// answer is on.
		h.Logger.Warn("stored "+apiKeysPinLockNote+" is not valid; treated as on",
			"project_id", projectID, "error", perr.Error())
		return true, nil
	}
	return v, nil
}

// keyPinLockHeldByServer is the refusal of a request to switch the
// project's requirement off on a server whose operator requires it.
const keyPinLockHeldByServer = apiKeysPinLockKey + ": this server requires the confirmation of tool pins made with an " +
	"API key on every project (" + keyPinsNeedConfirmationEnvName + "), so a project cannot switch it off; " +
	"nothing in this request was changed. Leave " + apiKeysPinLockKey + " out, or send true"

// mayChangeKeyPinLock refuses a request to switch the requirement off
// in two cases, writes the refusal and returns false. An API key may
// not (403): its own pins would silence the other checks again. And
// nobody may while the operator requires it for every project (400):
// the requirement would stay on, so an answer of 200 would be untrue.
// The second is checked after the first, so a key is answered as it
// was. next is nil when the request does not change the setting.
func (h *Handlers) mayChangeKeyPinLock(w http.ResponseWriter, r *http.Request, next *bool) bool {
	if next == nil || *next {
		return true
	}
	if !signedInPerson(r.Context()) {
		writeError(w, http.StatusForbidden,
			"only an admin signed in to the dashboard can switch off the confirmation of tool pins made with "+
				"an API key; an API key cannot, because an agent may hold one. Sign in to the dashboard and "+
				"change it from the API keys page.")
		return false
	}
	if serverKeyPinsNeedConfirmation.Load() {
		writeError(w, http.StatusBadRequest, keyPinLockHeldByServer)
		return false
	}
	return true
}

// saveKeyPinLock stores the project's requirement and audits the
// change. It writes the failure and returns false when it cannot.
func (h *Handlers) saveKeyPinLock(w http.ResponseWriter, r *http.Request, projectID string, next *bool) bool {
	if next == nil {
		return true
	}
	if err := h.Store.SetProjectDetectorThreshold(r.Context(), projectID,
		apiKeysSettingGroup, apiKeysPinLockKey, strconv.FormatBool(*next)); err != nil {
		h.Logger.Error("set "+apiKeysPinLockNote+" failed", "project_id", projectID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not save the API key policy")
		return false
	}
	h.recordAuditEvent(r, AuditAPIKeyPolicySet, "project_setting", apiKeysPinLockNote,
		map[string]any{"value": *next})
	return true
}

// pinMakerOf says who is making a pin with this request: the signed-in
// person, or else the API key.
func pinMakerOf(ctx context.Context) store.PinMaker {
	if signedInPerson(ctx) {
		userID, _ := UserIDFromContext(ctx)
		return store.PinMaker{Kind: store.PinMadeByPerson, ID: userID}
	}
	keyID, _ := APIKeyIDFromContext(ctx)
	return store.PinMaker{Kind: store.PinMadeByAPIKey, ID: keyID}
}

// pinSilences reports whether, under the requirement, the pin stands in
// for the first-seen check and the history checks of its half.
// firstSeenHash is the tool's first-seen hash for that half, empty when
// none is recorded.
func pinSilences(p *store.ToolContractPin, firstSeenHash string) bool {
	return p.MadeByKind == store.PinMadeByPerson ||
		p.ConfirmedAt != "" ||
		(firstSeenHash != "" && p.PinnedHash == firstSeenHash)
}

// keyPinLockAtRunEnd remembers the project's requirement for one run
// end, so it is read once however many tools the run used, and not at
// all when none of them is pinned.
type keyPinLockAtRunEnd struct {
	read bool
	on   bool
}

// silencingPins returns the pins of the tool that stand in for the
// first-seen check and the history checks. With the requirement off
// that is every pin, with no further read. With it on, only the pins
// pinSilences accepts; a failed read silences none, so the other checks
// run.
func (h *Handlers) silencingPins(
	ctx context.Context,
	projectID, toolName string,
	pins, firstSeen map[string]string,
	lock *keyPinLockAtRunEnd,
) map[string]string {
	if len(pins) == 0 {
		return pins
	}
	if !lock.read {
		on, err := h.keyPinsNeedConfirmation(ctx, projectID)
		noteCheckError(ctx, err)
		if err != nil {
			h.Logger.Warn("read "+apiKeysPinLockNote+" failed; pins made with a key are held back for this run",
				"project_id", projectID, "error", err.Error())
			on = true
		}
		lock.read, lock.on = true, on
	}
	if !lock.on {
		return pins
	}
	silencing := map[string]string{}
	rows, err := h.Store.GetToolContractPinRows(ctx, projectID, toolName)
	noteCheckError(ctx, err)
	if err != nil {
		h.Logger.Warn("read tool pin makers failed; no pin of this tool silences another check for this run",
			"project_id", projectID, "tool_name", toolName, "error", err.Error())
		return silencing
	}
	for _, p := range rows {
		// The pin the run was checked against, and no other.
		if pins[p.Kind] == p.PinnedHash && pinSilences(p, firstSeen[p.Kind]) {
			silencing[p.Kind] = p.PinnedHash
		}
	}
	return silencing
}

// HandleConfirmToolContractPin records a signed-in person's
// confirmation of a pin, after which the pin silences the first-seen
// check and the history checks even where pins made with a key must be
// confirmed.
//
//	POST /me/tool-pins/{tool_name}/{kind}/confirm
//	    Body: { "pinned_hash": "<64 hex chars>" }, the hash being
//	    confirmed, so a pin replaced since it was looked at is not
//	    confirmed by mistake.
//	    → 200 with the pin
//	    → 403 from an API key
//	    → 404 when there is no pin for that tool and kind
//	    → 409 when the pin holds another hash now
//
// Write role, as for making a pin, and a signed-in person always: the
// setting that lets API keys make weakening changes does not apply,
// since a person looking is the whole point. Confirming again changes
// nothing and answers the same. Each confirmation is audited.
func (h *Handlers) HandleConfirmToolContractPin(w http.ResponseWriter, r *http.Request) {
	if !h.requireRole(w, r, "write") {
		return
	}
	if !signedInPerson(r.Context()) {
		writeError(w, http.StatusForbidden,
			"only a person signed in to the dashboard can confirm a tool pin; an API key cannot, "+
				"because an agent may hold one. Sign in to the dashboard and confirm it there.")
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
	var body struct {
		PinnedHash string `json:"pinned_hash"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if !validPinHash(body.PinnedHash) {
		writeError(w, http.StatusBadRequest,
			"pinned_hash must be the 64 hex characters (SHA-256) of the pin being confirmed")
		return
	}
	pinnedHash := strings.ToLower(body.PinnedHash)
	userID, _ := UserIDFromContext(r.Context())

	pin, err := h.toolPin(r.Context(), authProjectID, toolName, kind)
	if err == nil && pin == nil {
		writeError(w, http.StatusNotFound, "no pin for that tool and kind")
		return
	}
	if err == nil {
		// The store confirms the pin only while it holds this hash.
		err = h.Store.ConfirmToolContractPin(r.Context(), authProjectID, toolName, kind, pinnedHash, userID)
	}
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusConflict,
			"the pin for this tool holds a different hash from the one sent, so nothing was confirmed; "+
				"read the pin again and confirm the hash it holds now")
		return
	}
	if err == nil {
		pin, err = h.toolPin(r.Context(), authProjectID, toolName, kind)
	}
	if err != nil || pin == nil {
		h.Logger.Error("confirm tool_contract_pin failed",
			"project_id", authProjectID, "tool_name", toolName, "kind", kind, "error", fmt.Sprint(err))
		writeError(w, http.StatusInternalServerError, "could not confirm the tool pin")
		return
	}
	h.recordAuditEvent(r, "tool_contract_pin_confirmed", "tool", toolName,
		map[string]any{"kind": kind, "pinned_hash": pinnedHash})
	writeJSON(w, http.StatusOK, pin)
}

// toolPin returns the tool's pin for kind, nil when there is none.
func (h *Handlers) toolPin(ctx context.Context, projectID, toolName, kind string) (*store.ToolContractPin, error) {
	rows, err := h.Store.GetToolContractPinRows(ctx, projectID, toolName)
	if err != nil {
		return nil, err
	}
	for _, p := range rows {
		if p.Kind == kind {
			return p, nil
		}
	}
	return nil, nil
}
