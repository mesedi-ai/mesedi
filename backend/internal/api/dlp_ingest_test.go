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
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/detectors"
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

func (s *stubDLPStore) ListProjectDetectorThresholds(
	_ context.Context, _, _ string,
) ([]*store.DetectorThreshold, error) {
	return nil, nil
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
// user_message field contains the supplied secret.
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

// Every value of every report kind is scanned, as the SDKs scan it
// (outside review round 5, N13). spec/dlp_redaction_test_vectors.json
// holds the whole-report cases; this runs each through ingest.
func TestIngestRedactsEverySharedPayloadVector(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "spec", "dlp_redaction_test_vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		PayloadVectors []struct {
			Name          string   `json:"name"`
			EventType     string   `json:"event_type"`
			PayloadParts  []string `json:"payload_parts"`
			RedactedParts []string `json:"redacted_parts"`
			RuleIDs       []string `json:"rule_ids"`
		} `json:"payload_vectors"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	if len(spec.PayloadVectors) < 10 {
		t.Fatalf("the spec holds %d payload vectors; want at least 10", len(spec.PayloadVectors))
	}
	scanner, err := dlp.NewScanner(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handlers{Logger: quietLogger(), Store: &stubDLPStore{}, DLPScanner: scanner}
	for _, v := range spec.PayloadVectors {
		sent := events.Event{
			EventID: "evt_vec", ExecutionID: "exec_vec", EventType: events.EventType(v.EventType), Sequence: 1,
			Payload: json.RawMessage(strings.Join(v.PayloadParts, "")),
		}
		out, _ := h.applyDLPToBatch(context.Background(), "proj_test", []events.Event{sent})
		if got, want := jsonValue(t, out[0].Payload), jsonValue(t, []byte(strings.Join(v.RedactedParts, ""))); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: stored %s; spec %s", v.Name, out[0].Payload, strings.Join(v.RedactedParts, ""))
		}
		ids := []string{}
		if len(out) == 2 {
			var p events.DLPScanResultPayload
			if err := json.Unmarshal(out[1].Payload, &p); err != nil {
				t.Fatal(err)
			}
			for _, hit := range p.Hits {
				for i := 0; i < hit.Count; i++ {
					ids = append(ids, hit.RuleID)
				}
			}
			if len(p.Fields) == 0 {
				t.Errorf("%s: the alert names no field", v.Name)
			}
		}
		sort.Strings(ids)
		if !reflect.DeepEqual(ids, v.RuleIDs) {
			t.Errorf("%s: alert rules %v; spec %v", v.Name, ids, v.RuleIDs)
		}
	}
}

// A report already cleaned is stored unchanged when it is cleaned again, and
// its alert counts only the marks it already holds, as for a report an SDK
// cleaned (batch 12 third attack pass). The SDKs run the same check.
func TestIngestLeavesACleanedPayloadVectorAlone(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "spec", "dlp_redaction_test_vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		PayloadVectors []struct {
			Name          string   `json:"name"`
			EventType     string   `json:"event_type"`
			RedactedParts []string `json:"redacted_parts"`
		} `json:"payload_vectors"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	scanner, err := dlp.NewScanner(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handlers{Logger: quietLogger(), Store: &stubDLPStore{}, DLPScanner: scanner}
	for _, v := range spec.PayloadVectors {
		once := []byte(strings.Join(v.RedactedParts, ""))
		sent := events.Event{
			EventID: "evt_vec", ExecutionID: "exec_vec", EventType: events.EventType(v.EventType), Sequence: 1,
			Payload: json.RawMessage(once),
		}
		out, _ := h.applyDLPToBatch(context.Background(), "proj_test", []events.Event{sent})
		if !reflect.DeepEqual(jsonValue(t, out[0].Payload), jsonValue(t, once)) {
			t.Errorf("%s: cleaned again it became %s", v.Name, out[0].Payload)
		}
		counted := 0
		if len(out) == 2 {
			var p events.DLPScanResultPayload
			if err := json.Unmarshal(out[1].Payload, &p); err != nil {
				t.Fatal(err)
			}
			for _, hit := range p.Hits {
				counted += hit.Count
			}
		}
		if marks := strings.Count(string(once), "[REDACTED:"); counted != marks {
			t.Errorf("%s: the alert counts %d; the report holds %d marks", v.Name, counted, marks)
		}
	}
}

// jsonValue decodes JSON keeping numbers as their exact text.
func jsonValue(t *testing.T, b []byte) any { // any: a decoded JSON value for comparison
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any // any: see above
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("not JSON: %s: %v", b, err)
	}
	return v
}

// The alert names the field a secret was in, and a field outside the old
// list raises it: before 1 December 2026 a tool's result_summary was not
// scanned, so the secret was stored and no alert said so.
func Test_applyDLPToBatch_ResultSummaryIsScannedAndNamed(t *testing.T) {
	scanner, err := dlp.NewScanner(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handlers{Logger: quietLogger(), Store: &stubDLPStore{}, DLPScanner: scanner}
	payload, _ := json.Marshal(map[string]any{
		"tool_name": "fetch", "status": "ok", "result_summary": "{'token': 'AKIA" + "ABCDEFGHIJKLMNOP'}",
		"return_value": map[string]any{"n": 1},
	})
	sent := events.Event{EventID: "evt_rs", ExecutionID: "exec_rs", EventType: events.EventTypeToolCall, Sequence: 1, Payload: payload}
	out, _ := h.applyDLPToBatch(context.Background(), "proj_test", []events.Event{sent})
	if len(out) != 2 {
		t.Fatalf("want the report and its alert; got %v", eventTypes(out))
	}
	if bytes.Contains(out[0].Payload, []byte("AKIA"+"ABCDEFGHIJKLMNOP")) {
		t.Fatalf("the secret was stored: %s", out[0].Payload)
	}
	var p events.DLPScanResultPayload
	if err := json.Unmarshal(out[1].Payload, &p); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(p.Fields, []string{"result_summary"}) {
		t.Errorf("alert fields %v; want [result_summary]", p.Fields)
	}
}

// A project pattern written against a structured field's JSON text still
// matches, as it did when only whole fields were scanned: keeping every
// match made before 1 December 2026 is part of scanning every value.
func Test_applyDLPToBatch_ProjectPatternOnJSONTextStillMatches(t *testing.T) {
	custom := []*detectors.CustomPattern{{PatternID: "pw", Pattern: `"password":"[^"]+"`, Severity: "high", Compiled: regexp.MustCompile(`"password":"[^"]+"`)}}
	c := payloadCleaner{h: &Handlers{DLPScanner: mustScanner(t)}, custom: custom}
	raw := []byte(`{"arguments":{"password":"hunter2","user":"a"},"n":12345678901234567890}`)
	out, changed, ok := c.cleanPayload(raw)
	if !ok || !changed {
		t.Fatalf("changed=%v ok=%v; want a change", changed, ok)
	}
	if bytes.Contains(out, []byte("hunter2")) {
		t.Fatalf("the password was stored: %s", out)
	}
	if !bytes.Contains(out, []byte("12345678901234567890")) {
		t.Errorf("a large number was not kept exactly: %s", out)
	}
}

func mustScanner(t *testing.T) *dlp.Scanner {
	t.Helper()
	s, err := dlp.NewScanner(nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// A secret sent as a field's name is removed from the report, and the
// alert names that field by its mark: before 3 December 2026 the alert
// listed the name as sent, so the record of the removal stored the secret
// (outside review round 6, N20).
func Test_applyDLPToBatch_ASecretFieldNameIsListedByItsMark(t *testing.T) {
	token := "gh" + "p_" + strings.Repeat("f", 36)
	payload := []byte(`{"tool_name":"k","status":"ok","` + token + `":"value","n":1}`)
	h := &Handlers{Logger: quietLogger(), Store: &stubDLPStore{}, DLPScanner: mustScanner(t)}
	sent := events.Event{EventID: "evt_k", ExecutionID: "exec_k", EventType: events.EventTypeToolCall, Sequence: 1, Payload: payload}
	out, _ := h.applyDLPToBatch(context.Background(), "proj_test", []events.Event{sent})
	if len(out) != 2 {
		t.Fatalf("want the report and its alert; got %v", eventTypes(out))
	}
	for _, e := range out {
		if bytes.Contains(e.Payload, []byte(token)) {
			t.Fatalf("%s stores the secret: %s", e.EventType, e.Payload)
		}
	}
	var p events.DLPScanResultPayload
	if err := json.Unmarshal(out[1].Payload, &p); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(p.Fields, []string{"[REDACTED:github_personal_token]"}) {
		t.Errorf("alert fields %v; want the mark", p.Fields)
	}
}
