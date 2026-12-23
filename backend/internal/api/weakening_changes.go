package api

// Changes that weaken monitoring need a person signed in to the
// dashboard, unless API keys are allowed to make them.
//
// An API key can be held by the agent being watched, so a key alone
// must not be able to switch the watching down (outside review round
// 8, N35; owner decision of 20 December 2026). The changes covered:
// retention changes, deleting a webhook, adding to or editing an
// allowlist entry, detector settings and custom patterns, lowering a
// failure class's severity, switching off or raising the request size
// limit, org-wide detector defaults, replacing or deleting a tool
// contract pin, downgrading the plan (which cuts retention) and
// closing the account. The other direction of each (a shorter
// allowlist, turning a scan on, a stricter threshold, adding a
// webhook or a pin) stays as it was.
//
// The same rule covers handing out the power to make those changes,
// which would otherwise get round it (owner decision of 21 December
// 2026): making an admin or write key, inviting a member (any role)
// and changing a member's role. Removing a member and revoking an
// invite take power away and stay as they were.
//
// A person signed in is a request with a session and no API key
// (UserIDFromContext set, APIKeyIDFromContext empty), the same test
// requireSignedInAdmin uses. The existing role checks still apply
// either way: this is on top of them.
//
// API keys may make these changes when the project allows it (the
// api_keys.may_weaken_monitoring setting, which only an admin signed
// in to the dashboard can turn on) or, when the project has not set
// it, when the server's operator made that the default for every
// project with MESEDI_API_KEYS_MAY_WEAKEN=1. That default is for
// self-hosters and for anyone who signs in to the dashboard by
// pasting a key instead of with a session.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"

	"mesedi/backend/internal/store"
)

const (
	// The project setting lives in the per-project settings table
	// under this group and key. It is not in the detector threshold
	// registry, so the generic threshold routes cannot change it.
	apiKeysSettingGroup = "api_keys"
	apiKeysMayWeakenKey = "may_weaken_monitoring"
	// apiKeysRevokeLockKey, when true, makes revoking a key that can
	// send need a person signed in to the dashboard (owner decision of
	// 21 December 2026, "Keep it, project can lock it"). Off by
	// default: an admin key revokes any key, as before.
	apiKeysRevokeLockKey    = "revoking_sending_keys_needs_sign_in"
	apiKeysMayWeakenEnvName = "MESEDI_API_KEYS_MAY_WEAKEN"
)

// serverAPIKeysMayWeaken is the operator's default, set once at start.
var serverAPIKeysMayWeaken atomic.Bool

// APIKeysMayWeakenEnv names the operator's environment variable.
func APIKeysMayWeakenEnv() string { return apiKeysMayWeakenEnvName }

// SetServerAPIKeysMayWeaken sets the operator's default for projects
// that have not set api_keys.may_weaken_monitoring themselves.
func SetServerAPIKeysMayWeaken(v bool) { serverAPIKeysMayWeaken.Store(v) }

// ParseAPIKeysMayWeaken reads the operator's value: 1 or true allows,
// 0, false or empty does not; anything else is an error, so a typo
// leaves the safe default instead of a guess.
func ParseAPIKeysMayWeaken(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "0", "false":
		return false, nil
	case "1", "true":
		return true, nil
	}
	return false, fmt.Errorf("%s must be 1 or 0, got %q", apiKeysMayWeakenEnvName, raw)
}

// signedInPerson reports a request from a person signed in to the
// dashboard: a session, and no API key.
func signedInPerson(ctx context.Context) bool {
	if keyID, viaKey := APIKeyIDFromContext(ctx); viaKey && keyID != "" {
		return false
	}
	userID, ok := UserIDFromContext(ctx)
	return ok && userID != ""
}

// apiKeysMayWeaken reports whether API keys may make weakening changes
// for the project, and whether that came from the project's own
// setting (false: the operator's default).
func (h *Handlers) apiKeysMayWeaken(ctx context.Context, projectID string) (allowed, projectSet bool, err error) {
	row, err := h.Store.GetProjectDetectorThreshold(ctx, projectID, apiKeysSettingGroup, apiKeysMayWeakenKey)
	if errors.Is(err, store.ErrNotFound) || (err == nil && row == nil) {
		return serverAPIKeysMayWeaken.Load(), false, nil
	}
	if err != nil {
		return false, false, err
	}
	v, perr := parseBoolJSON(row.ValueJSON)
	if perr != nil {
		// Only this file writes the row, so this cannot happen; if it
		// does, the safe answer is no.
		h.Logger.Warn("stored api_keys.may_weaken_monitoring is not valid; API keys may not weaken",
			"project_id", projectID, "error", perr.Error())
		return false, true, nil
	}
	return v, true, nil
}

// weakeningRefused is the refusal, saying what to do instead.
func weakeningRefused(change string) string {
	return change + " weakens monitoring, so an API key cannot do it: an agent may hold the key. " +
		"Sign in to the dashboard and make the change there, or ask an admin to allow API keys " +
		"to make this change (the API keys page, signed in)."
}

// grantRefused is the refusal for handing out power over monitoring:
// making an admin or write key, inviting a member, changing a member's
// role. what says what the action gives out ("Making an admin key
// gives out the power to weaken monitoring").
func grantRefused(what string) string {
	return what + ", so an API key cannot do it on its own: an agent may hold the key. " +
		"Sign in to the dashboard and do it there, or ask an admin to allow API keys " +
		"to make changes that weaken monitoring (the API keys page, signed in)."
}

// requireMayWeaken admits a change that weakens monitoring only from a
// person signed in to the dashboard, or from an API key when the
// project or the server allows it. It writes the refusal and returns
// false otherwise. Call it after the handler's own role check; change
// names the change in the refusal ("Deleting a webhook").
func (h *Handlers) requireMayWeaken(w http.ResponseWriter, r *http.Request, change string) bool {
	return h.requireSignedInUnlessKeysMayWeaken(w, r, weakeningRefused(change))
}

// requireMayGrant is requireMayWeaken for an action that hands out
// power over monitoring instead of weakening it directly: an API key
// that could make a new admin key, or bring in a person who signs in,
// would get round requireMayWeaken. The same rule applies, with a
// refusal that says what the action gives out (see grantRefused).
func (h *Handlers) requireMayGrant(w http.ResponseWriter, r *http.Request, what string) bool {
	return h.requireSignedInUnlessKeysMayWeaken(w, r, grantRefused(what))
}

// requireSignedInUnlessKeysMayWeaken is the rule behind requireMayWeaken
// and requireMayGrant; refusal is the 403 message.
func (h *Handlers) requireSignedInUnlessKeysMayWeaken(w http.ResponseWriter, r *http.Request, refusal string) bool {
	if signedInPerson(r.Context()) {
		return true
	}
	projectID, ok := ProjectIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "no project context")
		return false
	}
	allowed, _, err := h.apiKeysMayWeaken(r.Context(), projectID)
	if err != nil {
		h.Logger.Error("read api_keys.may_weaken_monitoring failed", "project_id", projectID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not read whether API keys may make this change")
		return false
	}
	if !allowed {
		writeError(w, http.StatusForbidden, refusal)
		return false
	}
	return true
}

// revokeLocked reports whether the project requires a signed-in person
// to revoke a key that can send.
func (h *Handlers) revokeLocked(ctx context.Context, projectID string) (bool, error) {
	row, err := h.Store.GetProjectDetectorThreshold(ctx, projectID, apiKeysSettingGroup, apiKeysRevokeLockKey)
	if errors.Is(err, store.ErrNotFound) || (err == nil && row == nil) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	v, perr := parseBoolJSON(row.ValueJSON)
	if perr != nil {
		// Only this file writes the row; if it is unreadable, the
		// safe answer is locked.
		h.Logger.Warn("stored api_keys.revoking_sending_keys_needs_sign_in is not valid; treated as on",
			"project_id", projectID, "error", perr.Error())
		return true, nil
	}
	return v, nil
}

// requireMayRevoke refuses an API key revoking a key that can send when
// the project locked that to signed-in people. It writes the refusal
// and returns false; targetRole is the role of the key being revoked.
func (h *Handlers) requireMayRevoke(w http.ResponseWriter, r *http.Request, projectID, targetRole string) bool {
	if targetRole == apiKeyRoleRead || signedInPerson(r.Context()) {
		return true
	}
	locked, err := h.revokeLocked(r.Context(), projectID)
	if err != nil {
		h.Logger.Error("read api_keys.revoking_sending_keys_needs_sign_in failed", "project_id", projectID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not read whether API keys may revoke this key")
		return false
	}
	if locked {
		writeError(w, http.StatusForbidden,
			"this project lets only a person signed in to the dashboard revoke a key that can send, "+
				"because an agent may hold an admin key and revoking its own key would stop its monitoring. "+
				"Sign in to the dashboard and revoke the key from the API keys page.")
		return false
	}
	return true
}

// HandleGetAPIKeyPolicy reports whether API keys may make changes that
// weaken monitoring for the calling project, and whether revoking a key
// that can send needs a signed-in person.
//
//	GET /me/api-key-policy
//	→ 200 {"may_weaken_monitoring": bool, "project_set": bool,
//	       "server_default": bool, "signed_in": bool,
//	       "revoking_sending_keys_needs_sign_in": bool,
//	       "key_pins_need_confirmation": bool,
//	       "key_pins_need_confirmation_server": bool}
//
// key_pins_need_confirmation is whether a tool pin made with a key must
// be confirmed by a signed-in person before it silences other checks
// (tool_pin_lock.go); the _server field is the operator's requirement,
// which a project cannot switch off.
func (h *Handlers) HandleGetAPIKeyPolicy(w http.ResponseWriter, r *http.Request) {
	projectID, ok := ProjectIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "no project context")
		return
	}
	allowed, projectSet, err := h.apiKeysMayWeaken(r.Context(), projectID)
	if err != nil {
		h.Logger.Error("read api_keys.may_weaken_monitoring failed", "project_id", projectID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not read the API key policy")
		return
	}
	locked, err := h.revokeLocked(r.Context(), projectID)
	if err != nil {
		h.Logger.Error("read api_keys.revoking_sending_keys_needs_sign_in failed", "project_id", projectID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not read the API key policy")
		return
	}
	pinsHeld, err := h.keyPinsNeedConfirmation(r.Context(), projectID)
	if err != nil {
		h.Logger.Error("read "+apiKeysPinLockNote+" failed", "project_id", projectID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not read the API key policy")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"may_weaken_monitoring":               allowed,
		"project_set":                         projectSet,
		"server_default":                      serverAPIKeysMayWeaken.Load(),
		"signed_in":                           signedInPerson(r.Context()),
		"revoking_sending_keys_needs_sign_in": locked,
		"key_pins_need_confirmation":          pinsHeld,
		"key_pins_need_confirmation_server":   ServerKeyPinsNeedConfirmation(),
	})
}

// HandleSetAPIKeyPolicy sets the project's api_keys.may_weaken_monitoring,
// api_keys.revoking_sending_keys_needs_sign_in and
// api_keys.key_pins_need_confirmation; any of them.
//
//	PUT /me/api-key-policy  {"may_weaken_monitoring": bool,
//	                         "revoking_sending_keys_needs_sign_in": bool,
//	                         "key_pins_need_confirmation": bool}
//
// Admin only. Turning may_weaken_monitoring on lets an API key weaken
// monitoring, so only an admin signed in to the dashboard may do that;
// turning it off strengthens, so an admin key may too. The revoke lock
// changes only from an admin signed in to the dashboard, either way.
// key_pins_need_confirmation is the other way round from the first:
// turning it on strengthens, so an admin key may; turning it off needs
// an admin signed in to the dashboard, and is refused with 400 while
// the operator requires it for every project (tool_pin_lock.go).
// Each change is audited.
func (h *Handlers) HandleSetAPIKeyPolicy(w http.ResponseWriter, r *http.Request) {
	if !h.requireRole(w, r, "admin") {
		return
	}
	projectID, ok := ProjectIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "no project context")
		return
	}
	var body struct {
		MayWeaken  *bool `json:"may_weaken_monitoring"`
		RevokeLock *bool `json:"revoking_sending_keys_needs_sign_in"`
		PinLock    *bool `json:"key_pins_need_confirmation"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if body.MayWeaken == nil && body.RevokeLock == nil && body.PinLock == nil {
		writeError(w, http.StatusBadRequest,
			"may_weaken_monitoring, revoking_sending_keys_needs_sign_in or key_pins_need_confirmation (true or false) is required")
		return
	}
	if !h.mayChangeKeyPinLock(w, r, body.PinLock) {
		return
	}
	if body.RevokeLock != nil && !signedInPerson(r.Context()) {
		writeError(w, http.StatusForbidden,
			"only an admin signed in to the dashboard can change whether revoking a key that can send "+
				"needs a signed-in person; an API key cannot, because an agent may hold one. Sign in to "+
				"the dashboard and change it from the API keys page.")
		return
	}
	if body.RevokeLock != nil {
		if err := h.Store.SetProjectDetectorThreshold(r.Context(), projectID,
			apiKeysSettingGroup, apiKeysRevokeLockKey, strconv.FormatBool(*body.RevokeLock)); err != nil {
			h.Logger.Error("set api_keys.revoking_sending_keys_needs_sign_in failed", "project_id", projectID, "error", err.Error())
			writeError(w, http.StatusInternalServerError, "could not save the API key policy")
			return
		}
		h.recordAuditEvent(r, AuditAPIKeyPolicySet, "project_setting",
			apiKeysSettingGroup+"."+apiKeysRevokeLockKey, map[string]any{"value": *body.RevokeLock})
	}
	if !h.saveKeyPinLock(w, r, projectID, body.PinLock) {
		return
	}
	if body.MayWeaken == nil {
		h.HandleGetAPIKeyPolicy(w, r)
		return
	}
	if *body.MayWeaken && !signedInPerson(r.Context()) {
		writeError(w, http.StatusForbidden,
			"only an admin signed in to the dashboard can allow API keys to make changes that "+
				"weaken monitoring; an API key cannot, because an agent may hold one. Sign in to "+
				"the dashboard and turn it on from the API keys page.")
		return
	}
	value := strconv.FormatBool(*body.MayWeaken)
	if err := h.Store.SetProjectDetectorThreshold(r.Context(), projectID,
		apiKeysSettingGroup, apiKeysMayWeakenKey, value); err != nil {
		h.Logger.Error("set api_keys.may_weaken_monitoring failed", "project_id", projectID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not save the API key policy")
		return
	}
	h.recordAuditEvent(r, AuditAPIKeyPolicySet, "project_setting",
		apiKeysSettingGroup+"."+apiKeysMayWeakenKey, map[string]any{"value": *body.MayWeaken})
	h.HandleGetAPIKeyPolicy(w, r)
}

// thresholdChangeWeakens reports whether setting one per-project
// setting from the detector threshold registry to next weakens
// monitoring. Every detector setting does, in either direction,
// except the few whose stricter direction is plain:
//
//   - requests.body_limit_mb: lowering the request size limit is
//     stricter; switching it off (0) or raising it weakens.
//   - prompt_injection.scan_tool_output: turning the scan on is
//     stricter; turning it off weakens.
//   - requests.summary_limit_kb, requests.run_size_limit_mb and
//     requests.record_body_limit_mb: turning one on or lowering it
//     weakens, since text, events or run records that would
//     have been kept are then cut or refused; raising it or switching
//     it off (0) does not.
//   - the other requests.* settings (scan lanes, the upload speed
//     floor) govern how uploads are received, not what is watched,
//     and stay as they were.
func (h *Handlers) thresholdChangeWeakens(ctx context.Context, projectID string, spec *DetectorThresholdSpec, next any) bool { // any: the parsed value, whose type the setting decides
	switch {
	case spec.Detector == requestBodyLimitGroup && spec.ThresholdKey == requestBodyLimitKey:
		mb, isInt := next.(int)
		if !isInt {
			return true
		}
		return bodyLimitLooser(projectBodyLimitBytes(ctx, h.Store, h.Logger, projectID), int64(mb)*1024*1024)
	case spec.Detector == requestBodyLimitGroup &&
		(spec.ThresholdKey == summaryLimitKey || spec.ThresholdKey == runSizeLimitKey ||
			spec.ThresholdKey == recordBodyLimitKey):
		n, isInt := next.(int)
		if !isInt {
			return true
		}
		current := projectIntSetting(ctx, h.Store, h.Logger, projectID, spec.ThresholdKey, 0)
		return n > 0 && (current <= 0 || n < current)
	case spec.Detector == requestBodyLimitGroup:
		return false
	case spec.Detector == "prompt_injection" && spec.ThresholdKey == "scan_tool_output":
		on, isBool := next.(bool)
		return !isBool || !on
	}
	return true
}

// bodyLimitLooser reports whether a request size limit of next bytes is
// looser than current; 0 is no limit, the loosest.
func bodyLimitLooser(current, next int64) bool {
	if current == 0 {
		return false
	}
	return next == 0 || next > current
}

// billingCapStopsSooner reports whether a new spending cap stops
// recording runs sooner than the current one: a positive cap where
// there was none, or a lower one. 0 means no cap.
func billingCapStopsSooner(current, next float64) bool {
	return next > 0 && (current <= 0 || next < current)
}

// budgetCeilingLooser reports whether a budget ceiling change weakens
// it: warning where it halted, a higher ceiling, or an alert sent to a
// different email or address than the one set.
func budgetCeilingLooser(prev, next *store.TenantBudgetCeiling) bool {
	return (prev.BreachAction == "halt" && next.BreachAction != "halt") ||
		next.MonthlyCeilingUSD > prev.MonthlyCeilingUSD ||
		(prev.NotifyEmail != "" && next.NotifyEmail != prev.NotifyEmail) ||
		(prev.NotifyWebhookURL != "" && next.NotifyWebhookURL != prev.NotifyWebhookURL)
}
