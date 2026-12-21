package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/dlp"
	"mesedi/backend/internal/store"
)

// Secrets in text written outside a report: a run's own record and names
// people type (outside review round 6, N24).

func recordsFixture(t *testing.T) (*Handlers, *store.SQLiteStore, string) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := store.OpenSQLite(":memory:", logger)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	const projectID = "proj_records"
	if err := st.CreateProject(context.Background(), &store.Project{ProjectID: projectID, Name: "records", Tier: "hobby", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	scanner, err := dlp.NewScanner(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handlers{Logger: logger, Store: st, HaltSubs: NewHaltSubscribers(), DLPScanner: scanner}
	t.Cleanup(func() { h.DrainDispatches(); _ = st.Close() })
	return h, st, projectID
}

func recordToken() string { return "gh" + "p_" + strings.Repeat("r", 36) }

func runRecordAlert(t *testing.T, st *store.SQLiteStore, projectID, executionID string) *events.DLPScanResultPayload {
	t.Helper()
	evts, err := st.ListEventsForExecution(context.Background(), executionID, projectID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evts {
		if e.EventType == events.EventTypeDLPScanResult {
			var p events.DLPScanResultPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				t.Fatal(err)
			}
			if p.ParentEventType == "execution" {
				return &p
			}
		}
	}
	return nil
}

func TestARunsOwnRecordIsCleanedAndAlerts(t *testing.T) {
	h, st, projectID := recordsFixture(t)
	tok := recordToken()
	body := `{"execution_id":"exec_rec","status":"started","tenant_id":"cust ` + tok + `","input_summary":"prompt with ` + tok + `"}`
	req := httptest.NewRequest(http.MethodPost, "/executions", strings.NewReader(body))
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyProjectID, projectID))
	rec := httptest.NewRecorder()
	h.HandleCreateExecution(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("create returned %d: %s", rec.Code, rec.Body.String())
	}
	exec, err := st.GetExecution(context.Background(), "exec_rec", projectID)
	if err != nil {
		t.Fatal(err)
	}
	if exec.TenantID == nil || strings.Contains(*exec.TenantID, tok) || strings.Contains(exec.InputSummary, tok) {
		t.Fatalf("the run record stores the secret: tenant %v, input %q", exec.TenantID, exec.InputSummary)
	}
	if !strings.Contains(exec.InputSummary, "[REDACTED:github_personal_token]") {
		t.Errorf("input summary %q lacks the mark", exec.InputSummary)
	}
	alert := runRecordAlert(t, st, projectID, "exec_rec")
	if alert == nil {
		t.Fatal("no data_leakage scan result for the run record")
	}
	if strings.Join(alert.Fields, ",") != "input_summary,tenant_id" {
		t.Errorf("alert fields %v; want input_summary and tenant_id", alert.Fields)
	}
}

func TestARunsRecordIsCleanedOnUpdateToo(t *testing.T) {
	h, st, projectID := recordsFixture(t)
	tok := recordToken()
	if err := st.CreateExecution(context.Background(), &events.Execution{
		ExecutionID: "exec_upd", ProjectID: projectID, Status: events.StatusStarted, StartedAt: time.Now().UTC().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPatch, "/executions/exec_upd", strings.NewReader(`{"status":"completed","output_summary":"answer `+tok+`"}`))
	req.SetPathValue("id", "exec_upd")
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyProjectID, projectID))
	rec := httptest.NewRecorder()
	h.HandleUpdateExecution(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH returned %d: %s", rec.Code, rec.Body.String())
	}
	exec, err := st.GetExecution(context.Background(), "exec_upd", projectID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(exec.OutputSummary, tok) {
		t.Fatalf("output summary stores the secret: %q", exec.OutputSummary)
	}
	if alert := runRecordAlert(t, st, projectID, "exec_upd"); alert == nil || strings.Join(alert.Fields, ",") != "output_summary" {
		t.Errorf("alert %+v; want one naming output_summary", alert)
	}
	h.DrainDispatches()
	groups, err := st.ListFailureGroups(context.Background(), projectID, store.ListFailureGroupsOpts{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	leak := false
	for _, g := range groups {
		if g.FailureClass == store.FailureClassDataLeakage {
			leak = true
		}
	}
	if !leak {
		t.Errorf("the run closed with a secret removed from its record, but no data_leakage group opened; groups %d", len(groups))
	}
}

func TestANameTypedWithASecretIsCleanedAndAudited(t *testing.T) {
	h, st, projectID := recordsFixture(t)
	tok := recordToken()
	r := newJSONRequest(t, http.MethodPost, "/api-keys", projectID, "admin@example.com", map[string]any{"name": "deploy " + tok})
	w := httptest.NewRecorder()
	h.HandleCreateAPIKey(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("create key returned %d: %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), tok) {
		t.Fatalf("the reply echoes the secret: %s", w.Body.String())
	}
	keys, err := st.ListAPIKeysForProject(context.Background(), projectID)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if strings.Contains(k.Name, tok) {
			t.Fatalf("the key name stores the secret: %q", k.Name)
		}
	}
	audit, err := st.ListAuditEventsByProject(context.Background(), projectID, 20)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range audit {
		if strings.Contains(a.MetadataJSON, tok) {
			t.Fatalf("an audit entry stores the secret: %s", a.MetadataJSON)
		}
		if a.Action == "secret_removed" && a.TargetID == "api_key_name" && a.ActorEmail == "admin@example.com" {
			found = true
		}
	}
	if !found {
		t.Errorf("no secret_removed audit entry for the key name; got %d entries", len(audit))
	}
}
