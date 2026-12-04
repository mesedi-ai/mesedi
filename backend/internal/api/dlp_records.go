package api

import (
	"context"
	"net/http"
	"sort"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/dlp"
)

// Secrets in text written outside a report (outside review round 6, N24;
// owner decision of 2 December 2026). Every free-text field a client or a
// person writes is scanned with the same rules as reports: a run's own
// record (tenant_id, input and output summaries, crash type), a project's
// name, a webhook's name, a custom pattern's description and an API key's
// name. Fields whose job is to hold a secret, such as a webhook's signing
// secret, are not scanned: removing their value would break them.

// cleanRecordText removes secrets from one free-text value with the
// built-in rules (including the decoded pass) and the project's own
// patterns, and returns what it found.
func (h *Handlers) cleanRecordText(ctx context.Context, projectID, s string) (string, []dlp.Hit) {
	if h.DLPScanner == nil || s == "" {
		return s, nil
	}
	c := payloadCleaner{h: h}
	if projectID != "" {
		c.custom, _ = h.loadCustomPatternsForDetector(ctx, projectID, "data_leakage")
	}
	cleaned, _ := c.text(s, true)
	return cleaned, c.hits
}

// cleanExecutionText cleans a run record's free-text fields in place and
// returns the names of the fields a secret was found in, sorted, and the
// hits.
func (h *Handlers) cleanExecutionText(ctx context.Context, exec *events.Execution) ([]string, []dlp.Hit) {
	var fields []string
	var all []dlp.Hit
	clean := func(name string, v *string) {
		if v == nil {
			return
		}
		cleaned, hits := h.cleanRecordText(ctx, exec.ProjectID, *v)
		if len(hits) > 0 {
			*v = cleaned
			fields = append(fields, name)
			all = append(all, hits...)
		}
	}
	clean("tenant_id", exec.TenantID)
	clean("input_summary", &exec.InputSummary)
	clean("output_summary", &exec.OutputSummary)
	clean("crash_type", &exec.CrashType)
	sort.Strings(fields)
	return fields, all
}

// alertOnExecutionText records a dlp_scan_result for secrets removed from
// a run's own record, so the data_leakage alert fires for them as it does
// for a report. The result names the run record as its parent; it is
// Mesedi's own note, so record_integrity does not count its sequence.
func (h *Handlers) alertOnExecutionText(ctx context.Context, exec *events.Execution, fields []string, hits []dlp.Hit) {
	if len(hits) == 0 {
		return
	}
	parent := dlpScanParent{ExecutionID: exec.ExecutionID, Type: "execution", Timestamp: time.Now().UTC()}
	result, err := buildDLPScanResult(parent, hits, dlp.HighestSeverity(hits), fields)
	if err != nil {
		h.Logger.Warn("dlp: build run-record scan result failed (record cleaned, no alert)",
			"execution_id", exec.ExecutionID, "error", err.Error())
		return
	}
	if err := h.Store.SaveEvents(ctx, []events.Event{result}); err != nil {
		h.Logger.Warn("dlp: save run-record scan result failed (record cleaned, no alert)",
			"execution_id", exec.ExecutionID, "error", err.Error())
	}
}

// cleanTypedText cleans one value a person typed (a project, webhook or
// API key name, a pattern description). When a secret was removed it
// records an audit event naming the field, never the value, so whoever
// reads the audit log learns a secret was typed there and can rotate it.
func (h *Handlers) cleanTypedText(r *http.Request, projectID, field, s string) string {
	cleaned, hits := h.cleanRecordText(r.Context(), projectID, s)
	if len(hits) == 0 {
		return s
	}
	// recordAuditEvent takes the project and the person from the
	// request, so the entry says who typed it.
	h.recordAuditEvent(r, "secret_removed", "field", field,
		map[string]any{"field": field, "rules": hitRuleIDs(hits)})
	return cleaned
}

// hitRuleIDs is the sorted list of rules that matched, each once.
func hitRuleIDs(hits []dlp.Hit) []string {
	seen := map[string]bool{}
	var ids []string
	for _, hit := range hits {
		if !seen[hit.RuleID] {
			seen[hit.RuleID] = true
			ids = append(ids, hit.RuleID)
		}
	}
	sort.Strings(ids)
	return ids
}
