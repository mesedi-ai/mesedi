package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mesedi/backend/internal/store"
)

// caller is who makes a request in these tests.
type caller struct {
	keyRole string // set: an API key with this role
	user    string // the member the request authenticates as
}

var (
	adminKey      = caller{keyRole: apiKeyRoleAdmin, user: "owner@example.test"}
	writeKey      = caller{keyRole: apiKeyRoleWrite, user: "owner@example.test"}
	signedInAdmin = caller{user: "owner@example.test"}
	signedInWrite = caller{user: "writer@example.test"}
)

// weakenCall is one request to one handler.
type weakenCall struct {
	method, path, body string
	values             map[string]string
	handler            func(*Handlers) http.HandlerFunc
}

func (c weakenCall) send(h *Handlers, who caller) *httptest.ResponseRecorder {
	req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
	req.Header.Set("Content-Type", "application/json")
	ctx := context.WithValue(req.Context(), ctxKeyProjectID, "proj_roles")
	if who.keyRole != "" {
		ctx = context.WithValue(ctx, ctxKeyAPIKeyID, "key_"+who.keyRole)
		ctx = context.WithValue(ctx, ctxKeyAPIKeyRole, who.keyRole)
	}
	if who.user != "" {
		ctx = context.WithValue(ctx, ctxKeyUserID, who.user)
	}
	req = req.WithContext(ctx)
	for k, v := range c.values {
		req.SetPathValue(k, v)
	}
	rec := httptest.NewRecorder()
	c.handler(h)(rec, req)
	return rec
}

// weakenCase is one change that weakens monitoring; ok is the status
// of a change let through. Every case acts on what seedWeakening made,
// so one store serves them all, in order; ownStore gives a case a store
// of its own (closing the account deletes the project, and its store
// must have no owner user id, whose organization close-account cannot
// delete while the org-defaults case needs it).
type weakenCase struct {
	name      string
	call      weakenCall
	ok        int
	adminOnly bool
	ownStore  bool
}

// newWeakenHandlers returns handlers over a fresh roles store.
func newWeakenHandlers(t *testing.T) *Handlers {
	t.Helper()
	return newHandlersOwned(t, "")
}

func newHandlersOwned(t *testing.T, ownerUserID string) *Handlers {
	t.Helper()
	st := openRolesStoreOwned(t, ownerUserID)
	h := &Handlers{Logger: quietLogger(), Store: st, HaltSubs: NewHaltSubscribers()}
	t.Cleanup(h.DrainDispatches)
	return h
}

// newSeededHandlers returns handlers over a store with everything the
// weakening cases act on. owned sets the project's owner user id, which
// the org defaults route needs to find the organization.
func newSeededHandlers(t *testing.T, owned bool) *Handlers {
	t.Helper()
	owner := ""
	if owned {
		owner = "owner@example.test"
	}
	h := newHandlersOwned(t, owner)
	seedWeakening(t, h)
	return h
}

// seedWeakening makes a webhook, an allowlist entry, a custom pattern,
// a tool pin, a raised severity, a stored detector setting and a
// lowered upload size limit, so each case starts from a state where its
// change loosens something.
func seedWeakening(t *testing.T, h *Handlers) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	if err := h.Store.CreateProjectWebhook(ctx, &store.ProjectWebhook{
		WebhookID: "wh_roles", ProjectID: "proj_roles", URL: "https://example.com/hook", Secret: "s",
		EnabledClasses: []string{"crashes"}, Enabled: true, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.Store.CreateProjectAllowlistEntry(ctx, &store.AllowlistEntry{
		AllowlistID: "al_roles", ProjectID: "proj_roles", Detector: "crashes", AllowlistKey: "SeededError",
		Reason: "r", CreatedAt: now.Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.Store.CreateProjectPattern(ctx, &store.ProjectPattern{
		PatternID: "pat_roles", ProjectID: "proj_roles", Detector: "prompt_injection", Pattern: "ignore all",
		Severity: "high", Description: "d", Enabled: true, CreatedAt: now.Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.Store.UpsertToolContractPin(ctx, "proj_roles", "search", "description", strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	if err := h.Store.UpsertProjectClassSeverity(ctx, &store.ProjectClassSeverity{
		ProjectID: "proj_roles", FailureClass: "drift", Severity: "critical"}); err != nil {
		t.Fatal(err)
	}
	setProjectThreshold(t, h, "loops", "step_count_threshold", "10")
	setProjectThreshold(t, h, "requests", "body_limit_mb", "2")
	if err := h.Store.UpdateProjectBillingCap(ctx, "proj_roles", 50); err != nil {
		t.Fatal(err)
	}
	if err := h.Store.UpsertTenantBudgetCeiling(ctx, &store.TenantBudgetCeiling{
		OwnerUserID: "owner@example.test", MonthlyCeilingUSD: 100, BreachAction: "halt",
		NotifyEmail: "ops@example.com", NotifyWebhookURL: "https://example.com/alert"}); err != nil {
		t.Fatal(err)
	}
}

// ceilingCall sets the budget ceiling.
func ceilingCall(body string) weakenCall {
	return weakenCall{"PUT", "/me/budget-ceiling", body, nil,
		func(h *Handlers) http.HandlerFunc { return h.HandleUpsertBudgetCeiling }}
}

// capCall sets the spending cap.
func capCall(body string) weakenCall {
	return weakenCall{"PUT", "/billing/cap", body, nil,
		func(h *Handlers) http.HandlerFunc { return h.HandleUpdateBillingCap }}
}

func setProjectThreshold(t *testing.T, h *Handlers, detector, key, value string) {
	t.Helper()
	if err := h.Store.SetProjectDetectorThreshold(context.Background(), "proj_roles", detector, key, value); err != nil {
		t.Fatal(err)
	}
}

func weakeningCases() []weakenCase {
	th := func(method, detector, key, body string) weakenCall {
		handler := func(h *Handlers) http.HandlerFunc { return h.HandleSetDetectorThreshold }
		if method == "DELETE" {
			handler = func(h *Handlers) http.HandlerFunc { return h.HandleDeleteDetectorThreshold }
		}
		return weakenCall{method, "/me/detector-thresholds/" + detector + "/" + key, body,
			map[string]string{"detector": detector, "threshold_key": key}, handler}
	}
	return []weakenCase{
		{name: "retention change", ok: 200, call: weakenCall{"PUT", "/me/retention", `{"retention_days":7}`, nil,
			func(h *Handlers) http.HandlerFunc { return h.HandleSetRetention }}},
		{name: "delete webhook", ok: 200, call: weakenCall{"DELETE", "/webhooks/wh_roles", "",
			map[string]string{"id": "wh_roles"}, func(h *Handlers) http.HandlerFunc { return h.HandleDeleteWebhook }}},
		{name: "add allowlist entry", ok: 201, call: weakenCall{"POST", "/me/allowlist/crashes",
			`{"allowlist_key":"KnownError","reason":"r"}`, map[string]string{"detector": "crashes"},
			func(h *Handlers) http.HandlerFunc { return h.HandleCreateAllowlist }}},
		{name: "edit allowlist entry", ok: 200, call: weakenCall{"PATCH", "/me/allowlist/crashes/al_roles",
			`{"allowlist_key":"Known","reason":"r"}`, map[string]string{"detector": "crashes", "allowlist_id": "al_roles"},
			func(h *Handlers) http.HandlerFunc { return h.HandleUpdateAllowlist }}},
		{name: "add custom pattern", ok: 201, call: weakenCall{"POST", "/me/pattern-config/data_leakage",
			`{"pattern":"order-[0-9]+","severity":"low","description":"d"}`, map[string]string{"detector": "data_leakage"},
			func(h *Handlers) http.HandlerFunc { return h.HandleCreatePatternConfig }}},
		{name: "edit custom pattern", ok: 200, call: weakenCall{"PATCH", "/me/pattern-config/prompt_injection/pat_roles",
			`{"pattern":"ignore","severity":"low","description":"d","enabled":false}`,
			map[string]string{"detector": "prompt_injection", "pattern_id": "pat_roles"},
			func(h *Handlers) http.HandlerFunc { return h.HandleUpdatePatternConfig }}},
		{name: "delete custom pattern", ok: 204, call: weakenCall{"DELETE", "/me/pattern-config/prompt_injection/pat_roles", "",
			map[string]string{"detector": "prompt_injection", "pattern_id": "pat_roles"},
			func(h *Handlers) http.HandlerFunc { return h.HandleDeletePatternConfig }}},
		{name: "detector setting", ok: 200, call: th("PUT", "loops", "step_count_threshold", `{"value":200}`)},
		{name: "reset detector setting", ok: 204, call: th("DELETE", "loops", "step_count_threshold", "")},
		{name: "data leakage allowlist setting", ok: 200, call: th("PUT", "data_leakage", "allow_key_shaped_ids", `{"value":true}`)},
		{name: "switch the size limit off", ok: 200, call: th("PUT", "requests", "body_limit_mb", `{"value":0}`)},
		{name: "raise the size limit", ok: 200, call: th("PUT", "requests", "body_limit_mb", `{"value":16}`)},
		{name: "reset a lowered size limit", ok: 204, call: th("DELETE", "requests", "body_limit_mb", "")},
		{name: "turn the tool output scan off", ok: 200, call: th("PUT", "prompt_injection", "scan_tool_output", `{"value":false}`)},
		{name: "lower a severity", ok: 200, call: weakenCall{"PUT", "/me/class-severities/crashes", `{"severity":"info"}`,
			map[string]string{"class": "crashes"}, func(h *Handlers) http.HandlerFunc { return h.HandleUpsertClassSeverity }}},
		{name: "reset a raised severity", ok: 200, call: weakenCall{"DELETE", "/me/class-severities/drift", "",
			map[string]string{"class": "drift"}, func(h *Handlers) http.HandlerFunc { return h.HandleDeleteClassSeverity }}},
		{name: "raise provider_incident threshold", ok: 200, call: weakenCall{"PUT", "/me/provider-incident-config", `{"min_tenants":9}`, nil,
			func(h *Handlers) http.HandlerFunc { return h.HandleSetProviderIncidentConfig }}},
		{name: "raise time_budget threshold", ok: 200, call: weakenCall{"PUT", "/me/time-budget-config", `{"threshold_ms":120000}`, nil,
			func(h *Handlers) http.HandlerFunc { return h.HandleSetTimeBudgetConfig }}},
		{name: "raise cost_velocity threshold", ok: 200, call: weakenCall{"PUT", "/me/cost-velocity-config", `{"threshold_usd":9000}`, nil,
			func(h *Handlers) http.HandlerFunc { return h.HandleSetCostVelocityConfig }}},
		{name: "change cost_velocity rate window", ok: 200, call: weakenCall{"PUT", "/me/cost-velocity-rate-config",
			`{"threshold_usd_per_min":0.10,"window_minutes":59}`, nil,
			func(h *Handlers) http.HandlerFunc { return h.HandleSetCostVelocityRateConfig }}},
		{name: "lower stored tool return size", ok: 200, call: weakenCall{"PUT", "/me/tool-return-value-config", `{"max_bytes":1}`, nil,
			func(h *Handlers) http.HandlerFunc { return h.HandleSetToolReturnValueConfig }}},
		{name: "replace a tool pin", ok: 200, call: weakenCall{"PUT", "/me/tool-pins/search/description",
			`{"pinned_hash":"` + strings.Repeat("b", 64) + `"}`, map[string]string{"tool_name": "search", "kind": "description"},
			func(h *Handlers) http.HandlerFunc { return h.HandleSetToolContractPin }}},
		{name: "delete a tool pin", ok: 204, call: weakenCall{"DELETE", "/me/tool-pins/search/description", "",
			map[string]string{"tool_name": "search", "kind": "description"},
			func(h *Handlers) http.HandlerFunc { return h.HandleDeleteToolContractPin }}},
		{name: "org-wide detector default", ok: 200, adminOnly: true, call: weakenCall{"PUT", "/me/organization/defaults",
			`{"default_key":"time_budget_ms","value":120000}`, nil,
			func(h *Handlers) http.HandlerFunc { return h.HandlePutOrgDefault }}},
		{name: "lower the spending cap", ok: 200, adminOnly: true, call: capCall(`{"cap_usd":1}`)},
		{name: "budget ceiling warns instead of halting", ok: 200, adminOnly: true, call: ceilingCall(
			`{"monthly_ceiling_usd":100,"breach_action":"warn","notify_email":"ops@example.com","notify_webhook_url":"https://example.com/alert"}`)},
		{name: "raise the budget ceiling", ok: 200, adminOnly: true, call: ceilingCall(
			`{"monthly_ceiling_usd":500,"breach_action":"halt","notify_email":"ops@example.com","notify_webhook_url":"https://example.com/alert"}`)},
		{name: "send the budget alert elsewhere", ok: 200, adminOnly: true, call: ceilingCall(
			`{"monthly_ceiling_usd":100,"breach_action":"halt","notify_email":"other@example.com","notify_webhook_url":"https://example.com/alert"}`)},
		{name: "send the budget webhook elsewhere", ok: 200, adminOnly: true, call: ceilingCall(
			`{"monthly_ceiling_usd":100,"breach_action":"halt","notify_email":"ops@example.com","notify_webhook_url":"https://example.com/other"}`)},
		// Not on Team, so a let-through downgrade answers 409.
		{name: "downgrade", ok: 409, adminOnly: true, call: weakenCall{"POST", "/billing/downgrade", "", nil,
			func(h *Handlers) http.HandlerFunc { return h.HandleDowngradeToHobby }}},
		{name: "close the account", ok: 200, adminOnly: true, ownStore: true, call: weakenCall{"POST", "/billing/close-account", "", nil,
			func(h *Handlers) http.HandlerFunc { return h.HandleCloseAccount }}},
		// Billing is not configured in tests, so a let-through call answers 503.
		{name: "open the billing portal", ok: 503, adminOnly: true, call: weakenCall{"POST", "/billing/portal", "", nil,
			func(h *Handlers) http.HandlerFunc { return h.HandleCreatePortal }}},
		{name: "remove the saved card", ok: 503, adminOnly: true, call: weakenCall{"POST", "/billing/payment-method/remove", "", nil,
			func(h *Handlers) http.HandlerFunc { return h.HandleRemovePaymentMethod }}},
	}
}

func refusedAsWeakening(rec *httptest.ResponseRecorder) bool {
	return rec.Code == http.StatusForbidden && strings.Contains(rec.Body.String(), "weakens monitoring") &&
		strings.Contains(rec.Body.String(), "Sign in to the dashboard")
}

// Every change that weakens monitoring is refused for a write or admin
// API key by default, with a message saying what to do. A refused
// change changes nothing, so one seeded store serves every case.
func TestWeakeningChangesRefuseAPIKeysByDefault(t *testing.T) {
	withBodyCeiling(t, 64) // raising the size limit stays possible below the ceiling
	h := newSeededHandlers(t, true)
	for _, c := range weakeningCases() {
		keys := []caller{adminKey, writeKey}
		if c.adminOnly {
			keys = keys[:1]
		}
		for _, who := range keys {
			if rec := c.call.send(h, who); !refusedAsWeakening(rec) {
				t.Errorf("%s by the %s key: %d %s", c.name, who.keyRole, rec.Code, rec.Body.String())
			}
		}
	}
}

// acceptEach sends every case as who, in order, over one seeded store
// (and a store of its own for a case that needs one), after prepare.
func acceptEach(t *testing.T, who caller, what string, prepare func(h *Handlers)) {
	t.Helper()
	shared := newSeededHandlers(t, true)
	prepare(shared)
	for _, c := range weakeningCases() {
		h := shared
		if c.ownStore {
			h = newSeededHandlers(t, false)
			prepare(h)
		}
		if rec := c.call.send(h, who); rec.Code != c.ok {
			t.Errorf("%s %s: %d %s, want %d", c.name, what, rec.Code, rec.Body.String(), c.ok)
		}
	}
}

// The same changes go through for an admin signed in to the dashboard.
func TestWeakeningChangesAcceptASignedInAdmin(t *testing.T) {
	withBodyCeiling(t, 64) // raising the size limit stays possible below the ceiling
	acceptEach(t, signedInAdmin, "signed in", func(*Handlers) {})
}

// When the project allows it, an admin key makes them, and the role
// checks still apply.
func TestWeakeningChangesAcceptAPIKeysWhenTheProjectAllows(t *testing.T) {
	withBodyCeiling(t, 64) // raising the size limit stays possible below the ceiling
	allow := func(h *Handlers) { setProjectThreshold(t, h, apiKeysSettingGroup, apiKeysMayWeakenKey, "true") }
	acceptEach(t, adminKey, "by an admin key, project allows", allow)
	h := newWeakenHandlers(t)
	allow(h)
	call := weakeningCases()[0].call
	if rec := call.send(h, caller{keyRole: apiKeyRoleRead, user: "owner@example.test"}); rec.Code != http.StatusForbidden ||
		!strings.Contains(rec.Body.String(), "write role required") {
		t.Errorf("a read key changed retention when API keys may weaken: %d %s", rec.Code, rec.Body.String())
	}
}

// The operator's default lets API keys make them on a project that has
// not decided; a project that turned it off is still refused.
func TestWeakeningChangesFollowTheOperatorDefault(t *testing.T) {
	withBodyCeiling(t, 64) // raising the size limit stays possible below the ceiling
	SetServerAPIKeysMayWeaken(true)
	t.Cleanup(func() { SetServerAPIKeysMayWeaken(false) })
	acceptEach(t, adminKey, "by an admin key, operator allows", func(*Handlers) {})
	h := newWeakenHandlers(t)
	setProjectThreshold(t, h, apiKeysSettingGroup, apiKeysMayWeakenKey, "false")
	if rec := weakeningCases()[0].call.send(h, adminKey); !refusedAsWeakening(rec) {
		t.Errorf("a project that turned it off let an admin key change retention: %d %s", rec.Code, rec.Body.String())
	}
}

// The stricter direction of each change stays open to API keys.
func TestStrengtheningChangesStayOpenToAPIKeys(t *testing.T) {
	withBodyCeiling(t, 64) // raising the size limit stays possible below the ceiling
	th := func(method, detector, key, body string) weakenCall {
		handler := func(h *Handlers) http.HandlerFunc { return h.HandleSetDetectorThreshold }
		if method == "DELETE" {
			handler = func(h *Handlers) http.HandlerFunc { return h.HandleDeleteDetectorThreshold }
		}
		return weakenCall{method, "/me/detector-thresholds/" + detector + "/" + key, body,
			map[string]string{"detector": detector, "threshold_key": key}, handler}
	}
	cases := []struct {
		name  string
		call  weakenCall
		setup func(t *testing.T, h *Handlers)
		ok    int
	}{
		{"add a webhook", weakenCall{"POST", "/webhooks",
			`{"name":"h","url":"https://example.com/hook","enabled_classes":["crashes"],"enabled":true}`, nil,
			func(h *Handlers) http.HandlerFunc { return h.HandleCreateWebhook }}, nil, 200},
		{"delete an allowlist entry", weakenCall{"DELETE", "/me/allowlist/crashes/al_roles", "",
			map[string]string{"detector": "crashes", "allowlist_id": "al_roles"},
			func(h *Handlers) http.HandlerFunc { return h.HandleDeleteAllowlist }},
			func(t *testing.T, h *Handlers) {
				if err := h.Store.CreateProjectAllowlistEntry(context.Background(), &store.AllowlistEntry{
					AllowlistID: "al_roles", ProjectID: "proj_roles", Detector: "crashes", AllowlistKey: "K",
					Reason: "r", CreatedAt: time.Now().UTC().Format(time.RFC3339)}); err != nil {
					t.Fatal(err)
				}
			}, 204},
		{"lower the size limit", th("PUT", "requests", "body_limit_mb", `{"value":4}`), nil, 200},
		{"set a limit where it was off", th("PUT", "requests", "body_limit_mb", `{"value":64}`),
			func(t *testing.T, h *Handlers) { setProjectThreshold(t, h, "requests", "body_limit_mb", "0") }, 200},
		{"turn the tool output scan on", th("PUT", "prompt_injection", "scan_tool_output", `{"value":true}`), nil, 200},
		{"change scan lanes", th("PUT", "requests", "scan_lanes", `{"value":2}`), nil, 200},
		{"raise a severity", weakenCall{"PUT", "/me/class-severities/drift", `{"severity":"critical"}`,
			map[string]string{"class": "drift"}, func(h *Handlers) http.HandlerFunc { return h.HandleUpsertClassSeverity }}, nil, 200},
		{"lower provider_incident threshold", weakenCall{"PUT", "/me/provider-incident-config", `{"min_tenants":1}`, nil,
			func(h *Handlers) http.HandlerFunc { return h.HandleSetProviderIncidentConfig }}, nil, 200},
		{"lower cost_velocity threshold", weakenCall{"PUT", "/me/cost-velocity-config", `{"threshold_usd":0.01}`, nil,
			func(h *Handlers) http.HandlerFunc { return h.HandleSetCostVelocityConfig }}, nil, 200},
		{"lower time_budget threshold", weakenCall{"PUT", "/me/time-budget-config", `{"threshold_ms":1000}`, nil,
			func(h *Handlers) http.HandlerFunc { return h.HandleSetTimeBudgetConfig }}, nil, 200},
		{"add a tool pin", weakenCall{"PUT", "/me/tool-pins/search/description",
			`{"pinned_hash":"` + strings.Repeat("c", 64) + `"}`, map[string]string{"tool_name": "search", "kind": "description"},
			func(h *Handlers) http.HandlerFunc { return h.HandleSetToolContractPin }}, nil, 200},
	}
	// One store, in order; each setup runs just before its case.
	h := newWeakenHandlers(t)
	for _, c := range cases {
		if c.setup != nil {
			c.setup(t, h)
		}
		if rec := c.call.send(h, writeKey); rec.Code != c.ok {
			t.Errorf("%s by a write key: %d %s, want %d", c.name, rec.Code, rec.Body.String(), c.ok)
		}
	}
}

func policyCall(method, body string) weakenCall {
	handler := func(h *Handlers) http.HandlerFunc { return h.HandleGetAPIKeyPolicy }
	if method == "PUT" {
		handler = func(h *Handlers) http.HandlerFunc { return h.HandleSetAPIKeyPolicy }
	}
	return weakenCall{method, "/me/api-key-policy", body, nil, handler}
}

// Only an admin signed in to the dashboard can allow API keys to weaken
// monitoring; an admin key can turn it off again.
func TestOnlyASignedInAdminCanAllowAPIKeysToWeaken(t *testing.T) {
	h := newWeakenHandlers(t)
	on := policyCall("PUT", `{"may_weaken_monitoring":true}`)
	if rec := on.send(h, adminKey); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "signed in") {
		t.Errorf("an admin key turned it on: %d %s", rec.Code, rec.Body.String())
	}
	if rec := on.send(h, signedInWrite); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "admin role required") {
		t.Errorf("a signed-in write member turned it on: %d %s", rec.Code, rec.Body.String())
	}
	if rec := policyCall("GET", "").send(h, adminKey); !strings.Contains(rec.Body.String(), `"may_weaken_monitoring":false`) {
		t.Errorf("after the refusals it reads %s", rec.Body.String())
	}
	if rec := on.send(h, signedInAdmin); rec.Code != http.StatusOK {
		t.Fatalf("a signed-in admin could not turn it on: %d %s", rec.Code, rec.Body.String())
	}
	var got map[string]any
	rec := policyCall("GET", "").send(h, writeKey)
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got["may_weaken_monitoring"] != true || got["project_set"] != true {
		t.Errorf("after a signed-in admin turned it on it reads %s", rec.Body.String())
	}
	if rec := weakeningCases()[0].call.send(h, adminKey); rec.Code != http.StatusOK {
		t.Errorf("an admin key could not change retention once allowed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := policyCall("PUT", `{"may_weaken_monitoring":false}`).send(h, adminKey); rec.Code != http.StatusOK {
		t.Errorf("an admin key could not turn it off: %d %s", rec.Code, rec.Body.String())
	}
	if rec := weakeningCases()[0].call.send(h, adminKey); !refusedAsWeakening(rec) {
		t.Errorf("an admin key changed retention after it was turned off: %d %s", rec.Code, rec.Body.String())
	}
}

func TestParseAPIKeysMayWeaken(t *testing.T) {
	for raw, want := range map[string]bool{"": false, "0": false, "false": false, "1": true, " TRUE ": true} {
		if got, err := ParseAPIKeysMayWeaken(raw); err != nil || got != want {
			t.Errorf("%q: got %v %v, want %v", raw, got, err, want)
		}
	}
	if _, err := ParseAPIKeysMayWeaken("yes"); err == nil {
		t.Error(`"yes" was accepted`)
	}
}

// The stricter direction of the spending cap and budget ceiling stays
// open to an admin API key: a higher cap or none, a lower ceiling,
// halting where it warned, and a ceiling where there was none.
func TestStricterSpendingAndBudgetChangesStayOpenToAPIKeys(t *testing.T) {
	h := newSeededHandlers(t, true)
	for _, c := range []struct {
		name string
		call weakenCall
	}{
		{"raise the spending cap", capCall(`{"cap_usd":100}`)},
		{"switch the spending cap off", capCall(`{"cap_usd":0}`)},
		{"lower the budget ceiling", ceilingCall(
			`{"monthly_ceiling_usd":50,"breach_action":"halt","notify_email":"ops@example.com","notify_webhook_url":"https://example.com/alert"}`)},
	} {
		if rec := c.call.send(h, adminKey); rec.Code != http.StatusOK {
			t.Errorf("%s by an admin key: %d %s, want 200", c.name, rec.Code, rec.Body.String())
		}
	}
	fresh := newHandlersOwned(t, "owner@example.test")
	if rec := ceilingCall(`{"monthly_ceiling_usd":100,"breach_action":"warn"}`).send(fresh, adminKey); rec.Code != http.StatusOK {
		t.Errorf("a first budget ceiling by an admin key: %d %s, want 200", rec.Code, rec.Body.String())
	}
	if rec := ceilingCall(`{"monthly_ceiling_usd":100,"breach_action":"halt"}`).send(fresh, adminKey); rec.Code != http.StatusOK {
		t.Errorf("halting where it warned, by an admin key: %d %s, want 200", rec.Code, rec.Body.String())
	}
}

// storeKey saves a key of role for the roles project and returns its id.
func storeKey(t *testing.T, h *Handlers, id, role string) string {
	t.Helper()
	_, hash, prefix, err := MintAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Store.CreateAPIKey(context.Background(), &store.APIKey{
		KeyID: id, ProjectID: "proj_roles", KeyHash: hash, KeyPrefix: prefix,
		UserID: "owner@example.test", Role: role,
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

func revokeCall(id string) weakenCall {
	return weakenCall{"DELETE", "/api-keys/" + id, "", map[string]string{"id": id},
		func(h *Handlers) http.HandlerFunc { return h.HandleRevokeAPIKey }}
}

// An admin key revokes any key while the project has not locked it.
// Only a signed-in admin turns the lock on or off; with it on, an admin
// key cannot revoke a key that can send, a view-only key still can, and
// a signed-in admin revokes any key.
func TestAProjectCanLockRevokingSendingKeysToSignedInPeople(t *testing.T) {
	h := newWeakenHandlers(t)
	storeKey(t, h, "key_admin_a", apiKeyRoleAdmin)
	storeKey(t, h, "key_admin_b", apiKeyRoleAdmin)
	send1 := storeKey(t, h, "key_send_1", apiKeyRoleIngest)
	send2 := storeKey(t, h, "key_send_2", apiKeyRoleIngest)
	write1 := storeKey(t, h, "key_write_1", apiKeyRoleWrite)
	view1 := storeKey(t, h, "key_read_1", apiKeyRoleRead)

	if rec := revokeCall(send1).send(h, adminKey); rec.Code != http.StatusOK {
		t.Fatalf("an admin key could not revoke a send-only key with the lock off: %d %s", rec.Code, rec.Body.String())
	}

	lock := policyCall("PUT", `{"revoking_sending_keys_needs_sign_in":true}`)
	if rec := lock.send(h, adminKey); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "signed in") {
		t.Errorf("an admin key turned the lock on: %d %s", rec.Code, rec.Body.String())
	}
	if rec := lock.send(h, signedInWrite); rec.Code != http.StatusForbidden {
		t.Errorf("a signed-in write member turned the lock on: %d %s", rec.Code, rec.Body.String())
	}
	if rec := lock.send(h, signedInAdmin); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"revoking_sending_keys_needs_sign_in":true`) ||
		!strings.Contains(rec.Body.String(), `"may_weaken_monitoring":false`) {
		t.Fatalf("a signed-in admin could not turn the lock on: %d %s", rec.Code, rec.Body.String())
	}

	for _, id := range []string{send2, write1} {
		if rec := revokeCall(id).send(h, adminKey); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "Sign in to the dashboard") {
			t.Errorf("an admin key revoked %s with the lock on: %d %s", id, rec.Code, rec.Body.String())
		}
	}
	if rec := revokeCall(view1).send(h, adminKey); rec.Code != http.StatusOK {
		t.Errorf("an admin key could not revoke a view-only key with the lock on: %d %s", rec.Code, rec.Body.String())
	}
	if rec := revokeCall(send2).send(h, signedInAdmin); rec.Code != http.StatusOK {
		t.Errorf("a signed-in admin could not revoke a send-only key with the lock on: %d %s", rec.Code, rec.Body.String())
	}

	unlock := policyCall("PUT", `{"revoking_sending_keys_needs_sign_in":false}`)
	if rec := unlock.send(h, adminKey); rec.Code != http.StatusForbidden {
		t.Errorf("an admin key turned the lock off: %d %s", rec.Code, rec.Body.String())
	}
	if rec := unlock.send(h, signedInAdmin); rec.Code != http.StatusOK {
		t.Fatalf("a signed-in admin could not turn the lock off: %d %s", rec.Code, rec.Body.String())
	}
	if rec := revokeCall(write1).send(h, adminKey); rec.Code != http.StatusOK {
		t.Errorf("an admin key could not revoke a write key with the lock off again: %d %s", rec.Code, rec.Body.String())
	}
}

// keyCall makes a key on the project's own key route.
func keyCall(body string) weakenCall {
	return weakenCall{"POST", "/api-keys", body, nil,
		func(h *Handlers) http.HandlerFunc { return h.HandleCreateAPIKey }}
}

// inviteCall invites a member.
func inviteCall(body string) weakenCall {
	return weakenCall{"POST", "/me/organization/invites", body, nil,
		func(h *Handlers) http.HandlerFunc { return h.HandleCreateInvite }}
}

// memberRoleCall changes a member's role.
func memberRoleCall(user, role string) weakenCall {
	return weakenCall{"PATCH", "/me/organization/members/" + user, `{"role":"` + role + `"}`,
		map[string]string{"user": user}, func(h *Handlers) http.HandlerFunc { return h.HandleUpdateMemberRole }}
}

// grantCases hand out power over monitoring: each would let a key get
// round requireMayWeaken if a key alone could do it.
func grantCases() []weakenCase {
	return []weakenCase{
		{name: "make an admin key", ok: 200, call: keyCall(`{"name":"k","role":"admin"}`)},
		{name: "make a write key", ok: 200, call: keyCall(`{"name":"k","role":"WRITE"}`)},
		{name: "invite a reader", ok: 200, call: inviteCall(`{"email":"new-reader@example.test","role":"read"}`)},
		{name: "invite an admin", ok: 200, call: inviteCall(`{"email":"new-admin@example.test","role":"admin"}`)},
		{name: "invite with no role named", ok: 200, call: inviteCall(`{"email":"new-default@example.test"}`)},
		{name: "raise a member's role", ok: 200, call: memberRoleCall("reader@example.test", "admin")},
		{name: "lower a member's role", ok: 200, call: memberRoleCall("writer@example.test", "read")},
	}
}

// newGrantHandlers returns handlers over a roles store on the Team plan,
// where invites are open.
func newGrantHandlers(t *testing.T) *Handlers {
	t.Helper()
	h := newHandlersOwned(t, "owner@example.test")
	if err := h.Store.UpdateProjectTier(context.Background(), "proj_roles", TierTeam, nil); err != nil {
		t.Fatal(err)
	}
	return h
}

func refusedAsGrant(rec *httptest.ResponseRecorder) bool {
	return rec.Code == http.StatusForbidden && strings.Contains(rec.Body.String(), "so an API key cannot do it on its own") &&
		strings.Contains(rec.Body.String(), "Sign in to the dashboard")
}

// grantState is what the grant cases change: the keys, the pending
// invites and the members' roles.
func grantState(t *testing.T, h *Handlers) string {
	t.Helper()
	ctx := context.Background()
	keys, err := h.Store.ListAPIKeysForProject(ctx, "proj_roles")
	if err != nil {
		t.Fatal(err)
	}
	invites, err := h.Store.ListOrganizationInvites(ctx, "org_roles", true)
	if err != nil {
		t.Fatal(err)
	}
	members, err := h.Store.ListOrganizationMembers(ctx, "org_roles")
	if err != nil {
		t.Fatal(err)
	}
	out := ""
	for _, m := range members {
		out += m.UserID + "=" + m.Role + " "
	}
	b, _ := json.Marshal(map[string]any{"keys": len(keys), "invites": len(invites), "members": out})
	return string(b)
}

// An admin key alone cannot make an admin or write key, invite anyone
// or change a member's role, and a refused request changes nothing.
func TestGrantingPowerRefusesAPIKeysByDefault(t *testing.T) {
	h := newGrantHandlers(t)
	before := grantState(t, h)
	for _, c := range grantCases() {
		if rec := c.call.send(h, adminKey); !refusedAsGrant(rec) {
			t.Errorf("%s by an admin key: %d %s", c.name, rec.Code, rec.Body.String())
		}
	}
	if after := grantState(t, h); after != before {
		t.Errorf("refused requests changed something: before %s, after %s", before, after)
	}
}

// acceptGrants sends every grant case as who over fresh handlers, after
// prepare, and checks each went through.
func acceptGrants(t *testing.T, who caller, what string, prepare func(h *Handlers)) {
	t.Helper()
	h := newGrantHandlers(t)
	prepare(h)
	for _, c := range grantCases() {
		if rec := c.call.send(h, who); rec.Code != c.ok {
			t.Errorf("%s %s: %d %s, want %d", c.name, what, rec.Code, rec.Body.String(), c.ok)
		}
	}
}

// The same actions go through for an admin signed in to the dashboard.
func TestGrantingPowerAcceptsASignedInAdmin(t *testing.T) {
	acceptGrants(t, signedInAdmin, "signed in", func(*Handlers) {})
}

// When the project allows API keys to make changes that weaken
// monitoring, or the operator made that the default, an admin key may
// do them too.
func TestGrantingPowerAcceptsAPIKeysWhenAllowed(t *testing.T) {
	acceptGrants(t, adminKey, "by an admin key, project allows", func(h *Handlers) {
		setProjectThreshold(t, h, apiKeysSettingGroup, apiKeysMayWeakenKey, "true")
	})
	SetServerAPIKeysMayWeaken(true)
	t.Cleanup(func() { SetServerAPIKeysMayWeaken(false) })
	acceptGrants(t, adminKey, "by an admin key, operator allows", func(*Handlers) {})
}

// Making a read or send-only key, removing a member and revoking an
// invite hand no one power over monitoring, so an admin key still does
// them alone.
func TestActionsThatGiveOutNoPowerStayOpenToAdminKeys(t *testing.T) {
	h := newGrantHandlers(t)
	for _, role := range []string{apiKeyRoleRead, apiKeyRoleIngest} {
		if rec := keyCall(`{"name":"k","role":"`+role+`"}`).send(h, adminKey); rec.Code != http.StatusOK {
			t.Errorf("making a key of role %s by an admin key: %d %s", role, rec.Code, rec.Body.String())
		}
	}
	if rec := inviteCall(`{"email":"pending@example.test","role":"read"}`).send(h, signedInAdmin); rec.Code != http.StatusOK {
		t.Fatalf("a signed-in admin could not invite: %d %s", rec.Code, rec.Body.String())
	}
	invites, err := h.Store.ListOrganizationInvites(context.Background(), "org_roles", true)
	if err != nil || len(invites) != 1 {
		t.Fatalf("invites: %v %v", invites, err)
	}
	inviteID := invites[0].InviteID
	revoke := weakenCall{"DELETE", "/me/organization/invites/" + inviteID, "", map[string]string{"invite": inviteID},
		func(h *Handlers) http.HandlerFunc { return h.HandleRevokeInvite }}
	if rec := revoke.send(h, adminKey); rec.Code != http.StatusOK {
		t.Errorf("revoking an invite by an admin key: %d %s", rec.Code, rec.Body.String())
	}
	remove := weakenCall{"DELETE", "/me/organization/members/reader@example.test", "",
		map[string]string{"user": "reader@example.test"}, func(h *Handlers) http.HandlerFunc { return h.HandleRemoveMember }}
	if rec := remove.send(h, adminKey); rec.Code != http.StatusOK {
		t.Errorf("removing a member by an admin key: %d %s", rec.Code, rec.Body.String())
	}
}

// storedKeyRole returns the role saved for the key a create call made.
func storedKeyRole(t *testing.T, h *Handlers, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var got struct {
		KeyID string `json:"key_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.KeyID == "" {
		t.Fatalf("no key id in %s (%v)", rec.Body.String(), err)
	}
	keys, err := h.Store.ListAPIKeysForProject(context.Background(), "proj_roles")
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if k.KeyID == got.KeyID {
			return k.Role
		}
	}
	t.Fatalf("key %s not saved", got.KeyID)
	return ""
}

// A key made on POST /api-keys without naming a role is send-only, for
// a signed-in admin and for an admin key alike, with no body at all
// and with a blank role.
func TestAKeyMadeWithoutARoleIsSendOnly(t *testing.T) {
	h := newGrantHandlers(t)
	for _, c := range []struct {
		body string
		who  caller
	}{
		{`{"name":"agent"}`, signedInAdmin},
		{``, signedInAdmin},
		{`{"name":"agent","role":"  "}`, adminKey},
		{`{"name":"agent"}`, adminKey},
	} {
		rec := keyCall(c.body).send(h, c.who)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"role":"ingest"`) {
			t.Fatalf("%q: %d %s", c.body, rec.Code, rec.Body.String())
		}
		if role := storedKeyRole(t, h, rec); role != apiKeyRoleIngest {
			t.Errorf("%q: stored role %q, want ingest", c.body, role)
		}
	}
}
