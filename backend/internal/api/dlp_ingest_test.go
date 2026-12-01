// Unit tests for applyDLPToBatch sibling-event emission. The key
// invariant under test: sibling dlp_scan_result events fire for ANY
// hit severity (critical, high, OR medium). Pre-Wave-3.B the
// ingest layer hardcoded `critical OR high` gating, which silently
// suppressed the medium tier even for customers who explicitly
// opted into it via data_leakage.severity_policy=["critical","high",
// "medium"]. The fix lets sibling events flow for all severities;
// promotion to failure_group is gated downstream at the handler via
// FindFirstDLPSignalForSeverities (which honors the per-project
// AllowedSeverities knob).
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/dlp"
	"mesedi/backend/internal/store"
)

// stubDLPStore is the narrowest Store implementation that
// applyDLPToBatch reaches: only ListProjectPatterns is called (to
// load custom patterns). All other methods panic if invoked ,
// applyDLPToBatch must not exercise any other store path.
type stubDLPStore struct {
	store.Store
}

func (s *stubDLPStore) ListProjectPatterns(
	_ context.Context, _ string, _ string, _ bool,
) ([]*store.ProjectPattern, error) {
	return nil, nil
}

// buildHandlersForDLPTest constructs a Handlers ready to call
// applyDLPToBatch. The scanner is built from a single synthetic
// medium-severity rule so the test doesn't depend on the
// production rule list (which currently has zero medium-severity
// rules; if a medium-severity rule ships later this test stays
// stable because it uses its own rule).
func buildHandlersForDLPTest(t *testing.T) *Handlers {
	t.Helper()
	scanner, err := dlp.NewScanner([]dlp.Rule{
		{
			ID:       "test_medium_secret",
			Label:    "Synthetic medium-severity rule for tests",
			Severity: dlp.SeverityMedium,
			Pattern:  `TESTMEDSECRET_[A-Z0-9]{8}`,
		},
	})
	if err != nil {
		t.Fatalf("dlp.NewScanner: %v", err)
	}
	return &Handlers{
		Logger:     quietLogger(),
		Store:      &stubDLPStore{},
		DLPScanner: scanner,
	}
}

// makeLLMCallEvent constructs a minimal llm_call event whose
// user_message field contains the supplied secret. applyDLPToBatch
// scans user_message per dlp_ingest.go scanFieldKeys.
func makeLLMCallEvent(secret string) events.Event {
	payload, _ := json.Marshal(map[string]any{
		"user_message": "please process " + secret + " for me",
	})
	return events.Event{
		EventID:     "evt_test_1",
		ExecutionID: "exec_test_1",
		EventType:   events.EventTypeLLMCall,
		Sequence:    1,
		Payload:     payload,
	}
}

// Test_applyDLPToBatch_MediumHit_EmitsSibling pins the .B
// behavior: a medium-severity hit produces a dlp_scan_result sibling
// event. The previous behavior hardcoded `critical OR high` gating
// which silently dropped medium hits before the per-project
// AllowedSeverities knob could be consulted.
func Test_applyDLPToBatch_MediumHit_EmitsSibling(t *testing.T) {
	h := buildHandlersForDLPTest(t)
	batch := []events.Event{makeLLMCallEvent("TESTMEDSECRET_ABCD1234")}

	out, _ := h.applyDLPToBatch(context.Background(), "proj_test", batch)

	// Find the sibling dlp_scan_result event.
	var sibling *events.Event
	for i := range out {
		if out[i].EventType == events.EventTypeDLPScanResult {
			sibling = &out[i]
			break
		}
	}
	if sibling == nil {
		t.Fatalf("expected dlp_scan_result sibling event for medium hit; got %d events of types: %v",
			len(out), eventTypes(out))
	}

	var payload events.DLPScanResultPayload
	if err := json.Unmarshal(sibling.Payload, &payload); err != nil {
		t.Fatalf("decode sibling payload: %v", err)
	}
	if payload.HighestSeverity != string(dlp.SeverityMedium) {
		t.Errorf("sibling highest_severity = %q, want %q",
			payload.HighestSeverity, dlp.SeverityMedium)
	}
	if payload.HitCount == 0 {
		t.Errorf("sibling hit_count = 0, want > 0")
	}
}

// Test_applyDLPToBatch_NoHits_NoSibling pins the unchanged behavior:
// when there are zero hits, no sibling event is generated. Guards
// against accidental over-emission during the gating-removal change.
func Test_applyDLPToBatch_NoHits_NoSibling(t *testing.T) {
	h := buildHandlersForDLPTest(t)
	clean, _ := json.Marshal(map[string]any{
		"user_message": "no secrets here, just a normal message",
	})
	batch := []events.Event{{
		EventID:     "evt_test_2",
		ExecutionID: "exec_test_2",
		EventType:   events.EventTypeLLMCall,
		Sequence:    1,
		Payload:     clean,
	}}

	out, _ := h.applyDLPToBatch(context.Background(), "proj_test", batch)

	for _, e := range out {
		if e.EventType == events.EventTypeDLPScanResult {
			t.Errorf("expected NO sibling event for hit-free batch; got one with payload: %s",
				string(e.Payload))
		}
	}
}

func eventTypes(evts []events.Event) []string {
	out := make([]string, len(evts))
	for i, e := range evts {
		out[i] = string(e.EventType)
	}
	return out
}

// An MCP call's arguments and answer are scanned and redacted like an
// ordinary tool call's (radar gap G29, 17 November 2026). Until then an
// MCP call was not in scanFieldKeys, so a secret in it was stored raw.
func Test_applyDLPToBatch_MCPCallIsScannedAndRedacted(t *testing.T) {
	h := buildHandlersForDLPTest(t)
	raw, _ := json.Marshal(map[string]any{
		"server_name":  "crm",
		"method":       "lookup",
		"arguments":    map[string]any{"token": "TESTMEDSECRET_ABCD1234"},
		"return_value": "ok",
	})
	batch := []events.Event{{EventID: "e-mcp", ExecutionID: "exec_test", EventType: events.EventTypeMCPCall,
		Sequence: 1, Timestamp: time.Now(), Payload: raw}}
	out, _ := h.applyDLPToBatch(context.Background(), "proj_test", batch)

	var sibling *events.DLPScanResultPayload
	for i := range out {
		if out[i].EventType == events.EventTypeMCPCall && bytes.Contains(out[i].Payload, []byte("TESTMEDSECRET_ABCD1234")) {
			t.Fatalf("the secret survived in the stored MCP call: %s", out[i].Payload)
		}
		if out[i].EventType == events.EventTypeDLPScanResult {
			var p events.DLPScanResultPayload
			if err := json.Unmarshal(out[i].Payload, &p); err != nil {
				t.Fatal(err)
			}
			sibling = &p
		}
	}
	if sibling == nil || sibling.ScanLayer != "mcp_call" || sibling.ParentEventType != string(events.EventTypeMCPCall) {
		t.Fatalf("scan result for the MCP call = %+v; want one with scan layer mcp_call", sibling)
	}
}

// From 30 November 2026 the SDKs remove secrets before signing. A report
// that arrives already redacted must raise the same alert, and must not
// be rewritten, or its fingerprint would no longer match.
func Test_applyDLPToBatch_SDKRedactedSecretStillAlertsAndIsLeftAsSent(t *testing.T) {
	scanner, err := dlp.NewScanner(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handlers{Logger: quietLogger(), Store: &stubDLPStore{}, DLPScanner: scanner}
	sent := makeLLMCallEvent("[REDACTED:aws_access_key] and [REDACTED:custom-p1] and [REDACTED:made_up]")
	original := append([]byte(nil), sent.Payload...)

	out, _ := h.applyDLPToBatch(context.Background(), "proj_test", []events.Event{sent})

	if len(out) != 2 || out[1].EventType != events.EventTypeDLPScanResult {
		t.Fatalf("want the report and one dlp_scan_result; got %v", eventTypes(out))
	}
	if string(out[0].Payload) != string(original) {
		t.Errorf("an already-redacted report was rewritten:\n%s\n%s", original, out[0].Payload)
	}
	var p events.DLPScanResultPayload
	if err := json.Unmarshal(out[1].Payload, &p); err != nil {
		t.Fatal(err)
	}
	if p.HitCount != 1 || p.HighestSeverity != string(dlp.SeverityCritical) || p.Hits[0].RuleID != "aws_access_key" {
		t.Errorf("scan result %+v; want one critical aws_access_key hit, custom and unknown marks ignored", p)
	}
}

// The SDKs scan the same fields as ingest; spec/dlp_redaction_test_vectors.json
// says which, and this test holds the backend to it.
func TestIngestScansTheFieldsTheSharedSpecNames(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "spec", "dlp_redaction_test_vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Fields map[string][]string `json:"fields"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for typ, keys := range scanFieldKeys {
		got[string(typ)] = keys
	}
	if !reflect.DeepEqual(got, spec.Fields) {
		t.Fatalf("ingest scans %v; the shared spec says %v", got, spec.Fields)
	}
}
