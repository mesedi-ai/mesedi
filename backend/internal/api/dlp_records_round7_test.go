package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
	"mesedi/backend/internal/webhooks"
)

// The outside review's round 7 (N26, N27, N28 rest) and owner decisions
// G1, G2, G7, G8 and G9 of 3 December 2026.

func token7() string { return "gh" + "p_" + strings.Repeat("t", 36) }

// Every text field of the run record is cleaned unless it is listed as
// exempt with a reason, and every exempt entry names a real field: a field
// added to the run record later fails here until it is one or the other.
func TestEveryRunTextFieldIsCleanedOrExempt(t *testing.T) {
	h, _, projectID := recordsFixture(t)
	exec := events.Execution{ProjectID: projectID}
	v := reflect.ValueOf(&exec).Elem()
	typ := v.Type()
	seen := map[string]bool{}
	var cleanedFields []string
	for i := 0; i < typ.NumField(); i++ {
		name := strings.Split(typ.Field(i).Tag.Get("json"), ",")[0]
		f := v.Field(i)
		isText := f.Kind() == reflect.String || (f.Kind() == reflect.Pointer && f.Type().Elem().Kind() == reflect.String)
		if name == "" || name == "-" {
			continue
		}
		if !isText {
			// A structured field holds text the reflection pass does not
			// reach, so it must be listed with how it is checked (the
			// run end's key id and signature were stored as sent, batch
			// 12 attack review). Numbers, booleans and times hold none.
			ft := f.Type()
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			plain := ft == reflect.TypeOf(time.Time{})
			switch ft.Kind() {
			case reflect.Bool, reflect.Int, reflect.Int64, reflect.Float64:
				plain = true
			}
			if !plain {
				seen[name] = true
				if _, listed := executionTextExempt[name]; !listed {
					t.Errorf("structured run field %q is neither cleaned nor listed in executionTextExempt with how it is checked", name)
				}
			}
			continue
		}
		seen[name] = true
		if _, exempt := executionTextExempt[name]; exempt {
			continue
		}
		cleanedFields = append(cleanedFields, name)
		val := "note " + token7()
		if f.Kind() == reflect.String {
			f.SetString(val)
		} else {
			p := reflect.New(f.Type().Elem())
			p.Elem().SetString(val)
			f.Set(p)
		}
	}
	for name := range executionTextExempt {
		if !seen[name] {
			t.Errorf("executionTextExempt lists %q, which is not a field of the run record", name)
		}
	}
	got, _ := h.cleanExecutionText(context.Background(), &exec)
	if strings.Join(got, ",") == "" || len(got) != len(cleanedFields) {
		t.Fatalf("cleaned fields %v; want all of %v", got, cleanedFields)
	}
	for i := 0; i < typ.NumField(); i++ {
		f := v.Field(i)
		if f.Kind() == reflect.String && strings.Contains(f.String(), token7()) {
			t.Errorf("field %s still holds the key", typ.Field(i).Name)
		}
		if f.Kind() == reflect.Pointer && !f.IsNil() && f.Type().Elem().Kind() == reflect.String && strings.Contains(f.Elem().String(), token7()) {
			t.Errorf("field %s still holds the key", typ.Field(i).Name)
		}
	}
}

// The crash signature is cleaned before the run is grouped, so neither
// the run nor its problem group holds the key (round 7, N26).
func TestACrashSignatureIsCleanedBeforeItIsGrouped(t *testing.T) {
	h, st, projectID := recordsFixture(t)
	if err := st.CreateExecution(context.Background(), &events.Execution{
		ExecutionID: "exec_crash7", ProjectID: projectID, Status: events.StatusStarted, StartedAt: time.Now().UTC().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPatch, "/executions/exec_crash7", strings.NewReader(`{"status":"crashed","crash_signature":"sig2 `+token7()+`"}`))
	req.SetPathValue("id", "exec_crash7")
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyProjectID, projectID))
	rec := httptest.NewRecorder()
	h.HandleUpdateExecution(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH returned %d: %s", rec.Code, rec.Body.String())
	}
	h.DrainDispatches()
	exec, err := st.GetExecution(context.Background(), "exec_crash7", projectID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(exec.CrashSignature, token7()) {
		t.Fatalf("the run stores the key in its crash signature: %q", exec.CrashSignature)
	}
	groups, err := st.ListFailureGroups(context.Background(), projectID, store.ListFailureGroupsOpts{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range groups {
		if strings.Contains(g.Signature, token7()) {
			t.Fatalf("problem group %s holds the key in its signature %q", g.FailureClass, g.Signature)
		}
	}
	if alert := runRecordAlert(t, st, projectID, "exec_crash7"); alert == nil || !strings.Contains(strings.Join(alert.Fields, ","), "crash_signature") {
		t.Errorf("no run-record alert naming crash_signature: %+v", alert)
	}
}

func createRun(t *testing.T, h *Handlers, projectID, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/executions", strings.NewReader(body))
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyProjectID, projectID))
	rec := httptest.NewRecorder()
	h.HandleCreateExecution(rec, req)
	return rec
}

// A key-shaped run id is refused by default and accepted when the project
// turns on data_leakage.allow_key_shaped_ids (owner decision G7). The
// refusal never repeats the id.
func TestAKeyShapedRunIDIsRefusedUnlessTheProjectAllowsIt(t *testing.T) {
	h, st, projectID := recordsFixture(t)
	rec := createRun(t, h, projectID, `{"execution_id":"`+token7()+`","status":"started"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "looks like a key") || strings.Contains(rec.Body.String(), token7()) {
		t.Fatalf("got %d %s; want 400 naming the rule, not the id", rec.Code, rec.Body.String())
	}
	if err := st.SetProjectDetectorThreshold(context.Background(), projectID, "data_leakage", "allow_key_shaped_ids", "true"); err != nil {
		t.Fatal(err)
	}
	if rec := createRun(t, h, projectID, `{"execution_id":"`+token7()+`","status":"started"}`); rec.Code != http.StatusOK {
		t.Fatalf("with the setting on: got %d %s; want 200", rec.Code, rec.Body.String())
	}
	if rec := createRun(t, h, projectID, `{"execution_id":"exec-0123456789ab","status":"started"}`); rec.Code != http.StatusOK {
		t.Fatalf("an SDK-style id: got %d %s", rec.Code, rec.Body.String())
	}
}

// Report ids and types that look like a key are refused at ingest, one
// report at a time, without repeating them.
func TestAKeyShapedReportIDOrTypeIsRefusedAtIngest(t *testing.T) {
	h, _, projectID := recordsFixture(t)
	check := func(id string) bool { return h.keyShapedID(context.Background(), projectID, id) }
	ok := events.Event{EventID: "evt-0123456789ab", ExecutionID: "exec-0123456789ab", EventType: events.EventTypeToolCall, Sequence: 1, Payload: []byte(`{}`)}
	badID, badType, noRun := ok, ok, ok
	badID.EventID = token7()
	badType.EventID, badType.EventType = "evt-0123456789ac", events.EventType(token7())
	// A key-shaped id on a report refused for a missing field is not
	// repeated either (batch 12 attack review, second pass).
	noRun.EventID, noRun.ExecutionID = token7(), ""
	accepted, refused := validateIngestBatch([]events.Event{ok, badID, badType, noRun}, quietLogger(), check)
	if len(accepted) != 1 || len(refused) != 3 {
		t.Fatalf("accepted %d, refused %d; want 1 and 3", len(accepted), len(refused))
	}
	for _, r := range refused {
		if strings.Contains(r.EventID+r.Reason, token7()) {
			t.Fatalf("the refusal repeats the id: %+v", r)
		}
	}
}

func TestARunStatusIsCheckedOnCreate(t *testing.T) {
	h, _, projectID := recordsFixture(t)
	if rec := createRun(t, h, projectID, `{"execution_id":"exec-0123456789ad","status":"bogus `+token7()+`"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("got %d; want 400 for an unknown status", rec.Code)
	}
}

// A session has no API key, so a body-supplied api_key_id is not kept.
func TestABodySuppliedAPIKeyIDIsNotKept(t *testing.T) {
	h, st, projectID := recordsFixture(t)
	if rec := createRun(t, h, projectID, `{"execution_id":"exec-0123456789ae","status":"started","api_key_id":"key-someone-else"}`); rec.Code != http.StatusOK {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
	exec, err := st.GetExecution(context.Background(), "exec-0123456789ae", projectID)
	if err != nil {
		t.Fatal(err)
	}
	if exec.APIKeyID != nil {
		t.Fatalf("api_key_id kept as %q", *exec.APIKeyID)
	}
}

// Every text value of an audit entry's metadata is cleaned where entries
// are written, whatever handler writes them (owner decision G2): the
// reason typed when resolving a problem group is the likeliest case.
func TestAuditMetadataIsCleanedWhereEntriesAreWritten(t *testing.T) {
	h, st, projectID := recordsFixture(t)
	r := newJSONRequest(t, http.MethodPost, "/x", projectID, "admin@example.com", nil)
	h.recordAuditEvent(r, "failure_group.resolved", "failure_group", "fg1", map[string]any{
		"reason": "rotated " + token7(),
		"nested": map[string]any{"k": []any{token7()}},
		token7(): "as a key",
	})
	audit, err := st.ListAuditEventsByProject(context.Background(), projectID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(audit) == 0 {
		t.Fatal("no audit entry written")
	}
	for _, a := range audit {
		if strings.Contains(a.MetadataJSON, token7()) {
			t.Fatalf("an audit entry holds the key: %s", a.MetadataJSON)
		}
	}
}

// Allowlist reasons and keys are cleaned and the removal audited.
func TestAllowlistTextIsCleaned(t *testing.T) {
	h, st, projectID := recordsFixture(t)
	r := newJSONRequest(t, http.MethodPost, "/me/allowlist/crashes", projectID, "admin@example.com", map[string]any{
		"allowlist_key": "ValueError", "reason": "known, token was " + token7(),
	})
	r.SetPathValue("detector", "crashes")
	w := httptest.NewRecorder()
	h.HandleCreateAllowlist(w, r)
	if w.Code >= 300 {
		t.Fatalf("create allowlist: %d %s", w.Code, w.Body.String())
	}
	entries, err := st.ListProjectAllowlist(context.Background(), projectID, "crashes")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || strings.Contains(entries[0].Reason, token7()) {
		t.Fatalf("allowlist entries %+v; want one with the reason cleaned", entries)
	}
}

// A custom pattern that is itself a key is refused; a pattern that
// describes a key's shape is accepted.
func TestACustomPatternThatIsAKeyIsRefused(t *testing.T) {
	h, _, projectID := recordsFixture(t)
	post := func(pattern string) *httptest.ResponseRecorder {
		r := newJSONRequest(t, http.MethodPost, "/me/pattern-config/data_leakage", projectID, "admin@example.com", map[string]any{
			"pattern": pattern, "severity": "high", "description": "test",
		})
		r.SetPathValue("detector", "data_leakage")
		w := httptest.NewRecorder()
		h.HandleCreatePatternConfig(w, r)
		return w
	}
	if w := post(token7()); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Write the shape, not the value") {
		t.Fatalf("a literal key pattern: got %d %s; want 400 with the message", w.Code, w.Body.String())
	}
	if w := post(`acme_[A-Za-z0-9]{32}`); w.Code >= 300 {
		t.Fatalf("a shape pattern: got %d %s; want it accepted", w.Code, w.Body.String())
	}
}

// The halt reason reaches the agent cleaned.
func TestAHaltReasonIsCleaned(t *testing.T) {
	h, st, projectID := recordsFixture(t)
	if err := st.CreateExecution(context.Background(), &events.Execution{
		ExecutionID: "exec_halt7", ProjectID: projectID, Status: events.StatusStarted, StartedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	sub := &haltSubscriber{ch: make(chan string, 1)}
	cleanup := h.HaltSubs.register(projectID, "exec_halt7", sub)
	defer cleanup()
	r := newJSONRequest(t, http.MethodPost, "/executions/exec_halt7/halt", projectID, "", map[string]any{"reason": "stop, key " + token7()})
	r.SetPathValue("id", "exec_halt7")
	w := httptest.NewRecorder()
	h.HandleTriggerHalt(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("halt: %d %s", w.Code, w.Body.String())
	}
	if got := <-sub.ch; strings.Contains(got, token7()) || !strings.Contains(got, "[REDACTED:") {
		t.Fatalf("the agent received %q", got)
	}
}

func TestWebhookAddressCopiesShowTheHostOnly(t *testing.T) {
	slack := "https://hooks.slack.com/services/T000/B000/" + strings.Repeat("x", 24)
	if got := webhooks.HostOnly(slack); got != "https://hooks.slack.com/..." {
		t.Errorf("HostOnly = %q", got)
	}
	if got := webhooks.HostOnly("https://example.com"); got != "https://example.com" {
		t.Errorf("HostOnly of a bare host = %q", got)
	}
	if got := webhooks.HostOnly("not a url"); got != "(address hidden)" {
		t.Errorf("HostOnly of junk = %q", got)
	}
	msg := `Post "` + slack + `": dial tcp: connection refused`
	if got := webhooks.HideURL(slack, msg); strings.Contains(got, "B000") || !strings.Contains(got, "hooks.slack.com/...") {
		t.Errorf("HideURL = %q", got)
	}
}

// Budget alert settings are checked like every other email and address.
func TestBudgetAlertSettingsAreChecked(t *testing.T) {
	logger := quietLogger()
	st, err := store.OpenSQLite(":memory:", logger)
	if err != nil {
		t.Fatal(err)
	}
	const projectID = "proj_budget7"
	if err := st.CreateProject(context.Background(), &store.Project{ProjectID: projectID, Name: "b", Tier: "production", OwnerUserID: "owner-1", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	h := &Handlers{Logger: logger, Store: st, HaltSubs: NewHaltSubscribers()}
	t.Cleanup(func() { h.DrainDispatches(); _ = st.Close() })
	put := func(body map[string]any) int {
		r := newJSONRequest(t, http.MethodPut, "/me/budget-ceiling", projectID, "admin@example.com", body)
		w := httptest.NewRecorder()
		h.HandleUpsertBudgetCeiling(w, r)
		return w.Code
	}
	if code := put(map[string]any{"monthly_ceiling_usd": 10, "notify_email": "not an email"}); code != http.StatusBadRequest {
		t.Errorf("bad email: %d; want 400", code)
	}
	if code := put(map[string]any{"monthly_ceiling_usd": 10, "notify_webhook_url": "ftp://example.com/x"}); code != http.StatusBadRequest {
		t.Errorf("non-http address: %d; want 400", code)
	}
	if code := put(map[string]any{"monthly_ceiling_usd": 10, "notify_email": "ops@example.com", "notify_webhook_url": "https://example.com/hook"}); code >= 300 {
		t.Errorf("valid settings: %d", code)
	}
}

// Request paths are cleaned before they are stored or logged.
func TestARequestPathIsCleaned(t *testing.T) {
	if got := cleanPath("/me/tool-contract-pins/" + token7()); strings.Contains(got, token7()) || !strings.Contains(got, "[REDACTED:") {
		t.Fatalf("cleanPath = %q", got)
	}
	if got := cleanPath("/executions/exec-0123456789ab"); got != "/executions/exec-0123456789ab" {
		t.Fatalf("an ordinary path changed: %q", got)
	}
}

// The keys of a threshold setting's map are cleaned before the setting is
// checked and stored: a key-shaped model name is never stored.
func TestThresholdSettingKeysAreCleaned(t *testing.T) {
	h, st, projectID := recordsFixture(t)
	r := newJSONRequest(t, http.MethodPut, "/me/detector-thresholds/context_overflow/custom_model_windows", projectID, "admin@example.com",
		map[string]any{"value": map[string]any{token7(): 100000}})
	r.SetPathValue("detector", "context_overflow")
	r.SetPathValue("threshold_key", "custom_model_windows")
	w := httptest.NewRecorder()
	h.HandleSetDetectorThreshold(w, r)
	rows, err := st.ListProjectDetectorThresholds(context.Background(), projectID, "context_overflow")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if strings.Contains(row.ValueJSON, token7()) {
			t.Fatalf("the setting stores the key (reply %d): %s", w.Code, row.ValueJSON)
		}
	}
	if strings.Contains(w.Body.String(), token7()) {
		t.Fatalf("the reply repeats the key: %s", w.Body.String())
	}
}

// Notes typed in the admin tools are cleaned before they are stored.
func TestAnAdminNoteIsCleaned(t *testing.T) {
	h, st, projectID := recordsFixture(t)
	if err := st.CreateBillingEvent(context.Background(), &store.BillingEvent{
		EventID: "be7", ProjectID: projectID, Kind: "dispute", Severity: "high", StripeObjectID: "dp_1", ReceivedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	r := newJSONRequest(t, http.MethodPost, "/admin/billing-events/be7/resolve", "", "", map[string]any{"note": "refunded, card key " + token7()})
	r.SetPathValue("id", "be7")
	w := httptest.NewRecorder()
	h.HandleAdminResolveBillingEvent(w, r)
	if w.Code >= 300 {
		t.Fatalf("resolve: %d %s", w.Code, w.Body.String())
	}
	be, err := st.GetBillingEvent(context.Background(), "be7")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(be.ResolutionNote, token7()) || !strings.Contains(be.ResolutionNote, "[REDACTED:") {
		t.Fatalf("resolution note %q", be.ResolutionNote)
	}
}

// The browser name stored on a sign-in session is cleaned (both the
// sign-in and the two-factor paths store it through sessionUserAgent).
func TestASessionUserAgentIsCleaned(t *testing.T) {
	h, _, _ := recordsFixture(t)
	if got := h.sessionUserAgent(context.Background(), "curl/8 "+token7()); strings.Contains(got, token7()) {
		t.Fatalf("sessionUserAgent = %q", got)
	}
	if got := h.sessionUserAgent(context.Background(), "Mozilla/5.0 (Macintosh)"); got != "Mozilla/5.0 (Macintosh)" {
		t.Fatalf("an ordinary user agent changed: %q", got)
	}
}

// An audit entry's target id is cleaned where entries are written too:
// some routes take it from the request path, such as the class-severity
// delete, which was written as sent (batch 12 attack review). A tool pin
// whose name looks like a key is refused, as run ids are (G7).
func TestAuditTargetsAreCleanedAndKeyShapedToolPinsRefused(t *testing.T) {
	h, st, projectID := recordsFixture(t)
	r := newJSONRequest(t, http.MethodDelete, "/me/class-severities/x", projectID, "admin@example.com", nil)
	r.SetPathValue("class", token7())
	rec := httptest.NewRecorder()
	h.HandleDeleteClassSeverity(rec, r)
	h.recordAuditEventForProject(context.Background(), projectID, "admin@example.com", "x", "y", "id "+token7(), nil)

	pin := newJSONRequest(t, http.MethodPut, "/me/tool-pins/x/definition", projectID, "admin@example.com",
		map[string]any{"pinned_hash": strings.Repeat("ab", 32)})
	pin.SetPathValue("tool_name", token7())
	pin.SetPathValue("kind", "definition")
	prec := httptest.NewRecorder()
	h.HandleSetToolContractPin(prec, pin)
	if prec.Code != http.StatusBadRequest || strings.Contains(prec.Body.String(), token7()) {
		t.Fatalf("key-shaped tool pin: %d %s", prec.Code, prec.Body.String())
	}

	audit, err := st.ListAuditEventsByProject(context.Background(), projectID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(audit) < 2 {
		t.Fatalf("%d audit entries written; want 2", len(audit))
	}
	for _, a := range audit {
		if strings.Contains(a.TargetID, token7()) || strings.Contains(a.MetadataJSON, token7()) {
			t.Fatalf("an audit entry holds the key: target %q", a.TargetID)
		}
	}
}

// Client-supplied text bound for logs: an email address hiding a key is
// logged with the key replaced, an ordinary one as it is, and the client
// IP headers are kept only when they hold an IP address (batch 12 attack
// review).
func TestLogTextAndClientIPAreChecked(t *testing.T) {
	if got := cleanLogText(token7() + "@example.com"); strings.Contains(got, token7()) || !strings.HasSuffix(got, "@example.com") {
		t.Errorf("cleanLogText kept the key: %q", got)
	}
	if got := cleanLogText("ana@example.com"); got != "ana@example.com" {
		t.Errorf("an ordinary address changed: %q", got)
	}
	cases := []struct{ fly, xff, want string }{
		{"203.0.113.9", "", "203.0.113.9"},
		{"note " + token7(), "198.51.100.7, 10.0.0.1", "198.51.100.7"},
		{"", token7() + ", 10.0.0.1", "192.0.2.1"},
		{"", "2001:db8::1", "2001:db8::1"},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = "192.0.2.1:5555"
		if c.fly != "" {
			r.Header.Set("Fly-Client-IP", c.fly)
		}
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if got := clientIP(r); got != c.want {
			t.Errorf("clientIP(fly %q, xff %q) = %q; want %q", c.fly, c.xff, got, c.want)
		}
	}
}

// A custom pattern that spells a key through regex syntax is refused as
// one written out is; a shape is accepted (batch 12 attack review).
func TestPatternsThatSpellAKeyAreRefused(t *testing.T) {
	h, _, _ := recordsFixture(t)
	key := token7()
	for _, p := range []string{
		key,
		"gh[p]_" + key[4:],
		"(?:ghp)_" + key[4:],
		key[:len(key)-1] + "[" + key[len(key)-1:] + "]",
		"(?:ghp|xyz)_" + key[4:],
		`\x67hp_` + key[4:],
		"(?i)GHP_" + key[4:],
	} {
		if !h.patternHoldsKey(p) {
			t.Errorf("pattern %q spells a key and was accepted", p)
		}
	}
	for _, p := range []string{
		"ghp_[A-Za-z0-9]{36}",
		`(?:ghp|gho)_[A-Za-z0-9]{36}`,
		`internal-[a-z]+-token-\d{6}`,
		`CUST-\d{8}`,
	} {
		if h.patternHoldsKey(p) {
			t.Errorf("shape %q was refused", p)
		}
	}
}

// The audit copy of the actor's email is cleaned of key shapes on every
// path that writes an entry; an ordinary address is kept exactly, and a
// project's own pattern for email addresses does not hide who acted
// (batch 12 attack review; owner decision G2).
func TestTheAuditActorEmailIsCleanedOfKeys(t *testing.T) {
	h, st, projectID := recordsFixture(t)
	if err := st.CreateProjectPattern(context.Background(), &store.ProjectPattern{
		PatternID: "pat_mail", ProjectID: projectID, Detector: "data_leakage",
		Pattern: `[a-z0-9.+]+@example\.com`, Severity: "high", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	keyed := "ops+" + token7() + "@example.com"
	r := newJSONRequest(t, http.MethodDelete, "/me/class-severities/x", projectID, keyed, nil)
	r.SetPathValue("class", "x")
	h.HandleDeleteClassSeverity(httptest.NewRecorder(), r)
	h.recordAuditEventForProject(context.Background(), projectID, keyed, "x", "y", "z", nil)
	h.recordAuditEventForProject(context.Background(), projectID, "admin@example.com", "x", "y", "z", nil)

	audit, err := st.ListAuditEventsByProject(context.Background(), projectID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(audit) != 3 {
		t.Fatalf("%d audit entries written; want 3", len(audit))
	}
	plain := 0
	for _, a := range audit {
		if strings.Contains(a.ActorEmail, token7()) {
			t.Errorf("an audit entry holds the key in its actor: %q", a.ActorEmail)
		}
		if a.ActorEmail == "admin@example.com" {
			plain++
		}
	}
	if plain != 1 {
		t.Errorf("the ordinary address was not kept exactly: %v", audit)
	}
}

// Sign-in writes its own audit entry; its copy of the address is cleaned
// too, while the key it mints keeps the exact address.
func TestTheSigninAuditEmailIsCleanedOfKeys(t *testing.T) {
	h, st, _ := recordsFixture(t)
	keyed := "ops+" + token7() + "@example.com"
	if err := st.CreateProject(context.Background(), &store.Project{
		ProjectID: "proj_signin", Name: "s", Tier: "hobby", OwnerEmail: keyed, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	h.SigninSecret = "test-secret"
	r := httptest.NewRequest(http.MethodPost, "/signin",
		strings.NewReader(`{"email":"`+keyed+`","source":"magic_link"}`))
	r.Header.Set("X-Mesedi-Signin-Secret", "test-secret")
	rec := httptest.NewRecorder()
	h.HandleSignin(rec, r)
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("signin: %d %s", rec.Code, rec.Body.String())
	}
	audit, err := st.ListAuditEventsByProject(context.Background(), "proj_signin", 10)
	if err != nil || len(audit) != 1 {
		t.Fatalf("audit entries %v, %v; want one", audit, err)
	}
	if strings.Contains(audit[0].ActorEmail, token7()) || audit[0].ActorEmail == "" {
		t.Errorf("the sign-in audit entry's actor is %q", audit[0].ActorEmail)
	}
}

// An error reply never repeats a key from the request: a decoding error
// quotes the client's field names and values (batch 12 attack review,
// third pass).
func TestAnErrorReplyDoesNotRepeatAKey(t *testing.T) {
	body := `[{"event_id":"e1","execution_id":"x","event_type":"llm_call","` + token7() + `":1}]`
	r := httptest.NewRequest(http.MethodPost, "/v1/events", strings.NewReader(body))
	var batch []events.Event
	err := decodeJSON(r, &batch)
	if err == nil || !strings.Contains(err.Error(), token7()) {
		t.Fatalf("the decoding error should quote the field for this test to mean anything: %v", err)
	}
	rec := httptest.NewRecorder()
	writeError(rec, http.StatusBadRequest, "invalid JSON: "+err.Error())
	if strings.Contains(rec.Body.String(), token7()) || !strings.Contains(rec.Body.String(), "unknown field") {
		t.Fatalf("reply: %s", rec.Body.String())
	}
}
