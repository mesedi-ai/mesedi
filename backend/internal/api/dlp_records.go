package api

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/dlp"
	"mesedi/backend/internal/store"
)

// Secrets in text written outside a report (outside review rounds 6 and
// 7, N24, N26 and N27; owner decisions F5 of 2 December and G1, G2 and G7
// of 3 December 2026). Every free-text field a client or a person writes
// is scanned with the same rules as reports:
//   - a run's own record: every text field, found by reflection so a field
//     added later is covered (executionTextExempt lists the exceptions and
//     why); a secret removed raises the data_leakage alert;
//   - names and text people type, in the customer API and the admin
//     tools, and every audit entry's metadata where entries are written;
//     a secret removed is noted in the audit log by field, never by value.
// Identifiers other records point to are refused, not rewritten, when a
// key rule matches them, unless the project allows key-shaped ids
// (keyShapedID). Fields whose job is to hold a secret, such as a
// webhook's signing secret, are not scanned: removing their value would
// break them.

// cleanRecordText removes secrets from one free-text value with the
// built-in rules (including the decoded pass) and the project's own
// patterns, and returns what it found.
func (h *Handlers) cleanRecordText(ctx context.Context, projectID, s string) (string, []dlp.Hit) {
	if h.DLPScanner == nil || s == "" {
		return s, nil
	}
	c := payloadCleaner{h: h, scanner: h.projectScanner(ctx, projectID)}
	if projectID != "" {
		c.custom, _ = h.loadCustomPatternsForDetector(ctx, projectID, "data_leakage")
	}
	cleaned, _ := c.text(s, true)
	return cleaned, c.hits
}

// cleanActorText is cleanRecordText with the built-in rules and the
// project's matching settings but not its custom patterns, for the
// actor's email on an audit entry: a project's own pattern for email
// addresses would otherwise hide who acted on every entry. The account
// keeps the exact address (batch 12 attack review; owner decision G2).
func (h *Handlers) cleanActorText(ctx context.Context, projectID, s string) string {
	if h.DLPScanner == nil || s == "" {
		return s
	}
	c := payloadCleaner{h: h, scanner: h.projectScanner(ctx, projectID)}
	cleaned, _ := c.text(s, true)
	return cleaned
}

// executionTextExempt lists the run record's text fields that are not
// cleaned, and why. A text field not listed here is cleaned; the guard
// test in dlp_records_round7_test.go fails if a field is added to the run
// record without being either cleaned or listed, and if a structured
// field (one holding other fields) is not listed with how it is checked.
var executionTextExempt = map[string]string{
	"execution_id":        "identifier other records point to; refused at ingest when key-shaped (keyShapedID)",
	"parent_execution_id": "identifier other records point to; refused at ingest when key-shaped (keyShapedID)",
	"project_id":          "set by the server from the authenticated key",
	"api_key_id":          "set by the server from the authenticated key",
	"failure_group_id":    "set by the server; ignored when a client sends it",
	"status":              "a closed set of values, checked on create and update",
	"report_chain_end":    "a hash, a key id and a signature, each kept only in its own form, with a key-shaped key id refused (endSignatureWellFormed, keyShapedID)",
}

// cleanExecutionText cleans every text field of a run record in place,
// except those in executionTextExempt, and returns the names of the
// fields a secret was found in, sorted, and the hits. A field longer
// than the project's summary limit, when it has one, is cut to it after
// it is checked (summary_limit.go).
func (h *Handlers) cleanExecutionText(ctx context.Context, exec *events.Execution) ([]string, []dlp.Hit) {
	var fields []string
	var all []dlp.Hit
	limit := projectSummaryLimitBytes(ctx, h.Store, h.Logger, exec.ProjectID)
	v := reflect.ValueOf(exec).Elem()
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		name := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]
		if name == "" || name == "-" {
			continue
		}
		if _, exempt := executionTextExempt[name]; exempt {
			continue
		}
		f := v.Field(i)
		var target reflect.Value
		switch {
		case f.Kind() == reflect.String:
			target = f
		case f.Kind() == reflect.Pointer && f.Type().Elem().Kind() == reflect.String && !f.IsNil():
			target = f.Elem()
		default:
			continue
		}
		// Checked whole first, so a secret the cut would split is still
		// found; checked again after a cut, since the cut end can make a
		// shape a secret check matches.
		cleaned, hits := h.cleanRecordText(ctx, exec.ProjectID, target.String())
		if cut, wasCut := cutToSummaryLimit(cleaned, limit); wasCut {
			recut, more := h.cleanRecordText(ctx, exec.ProjectID, cut)
			cleaned, hits = recut, append(hits, more...)
			target.SetString(cleaned)
		}
		if len(hits) > 0 {
			target.SetString(cleaned)
			fields = append(fields, name)
			all = append(all, hits...)
		}
	}
	sort.Strings(fields)
	return fields, all
}

// wideScanners hold the scanners for the two wider-matching settings,
// built once each: [0] cards only, [1] names only, [2] both.
var wideScanners = [3]func() (*dlp.Scanner, error){
	sync.OnceValues(func() (*dlp.Scanner, error) { return dlp.NewScanner(dlp.WideRules(true, false)) }),
	sync.OnceValues(func() (*dlp.Scanner, error) { return dlp.NewScanner(dlp.WideRules(false, true)) }),
	sync.OnceValues(func() (*dlp.Scanner, error) { return dlp.NewScanner(dlp.WideRules(true, true)) }),
}

// projectScanner is the scanner for a project's choice of the two
// wider-matching settings (data_leakage.cards_in_numbers_and_ids and
// data_leakage.wide_key_names, both off by default; owner decisions of
// 4 December 2026). With neither on, or no project, it is the server's
// own scanner.
func (h *Handlers) projectScanner(ctx context.Context, projectID string) *dlp.Scanner {
	if projectID == "" {
		return h.DLPScanner
	}
	cards := h.projectBool(ctx, projectID, "data_leakage", "cards_in_numbers_and_ids")
	names := h.projectBool(ctx, projectID, "data_leakage", "wide_key_names")
	i := -1
	switch {
	case cards && names:
		i = 2
	case cards:
		i = 0
	case names:
		i = 1
	}
	if i < 0 {
		return h.DLPScanner
	}
	s, err := wideScanners[i]()
	if err != nil {
		h.Logger.Error("wider scanner failed to build; using the default rules", "error", err.Error())
		return h.DLPScanner
	}
	return s
}

// projectBool reads a bool per-project setting, falling back to its
// registered default when it is unset or unreadable.
func (h *Handlers) projectBool(ctx context.Context, projectID, detector, key string) bool {
	spec, ok := LookupDetectorThresholdSpec(detector, key)
	if !ok {
		return false
	}
	def, _ := spec.Default.(bool)
	if projectID == "" {
		return def
	}
	rows, err := h.Store.ListProjectDetectorThresholds(ctx, projectID, detector)
	noteCheckError(ctx, err)
	if err != nil {
		h.Logger.Warn("setting read failed; using default", "project_id", projectID, "key", key, "error", err.Error())
		return def
	}
	for _, row := range rows {
		if row.ThresholdKey != key {
			continue
		}
		if v, perr := spec.Parse(row.ValueJSON, ""); perr == nil {
			if b, isBool := v.(bool); isBool {
				return b
			}
		}
	}
	return def
}

// keyShapedID reports whether an identifier matches a key rule and the
// project has not allowed key-shaped ids (data_leakage.allow_key_shaped_ids,
// off by default; owner decision G7). Such an id is refused rather than
// rewritten, because other records point to it.
func (h *Handlers) keyShapedID(ctx context.Context, projectID, id string) bool {
	return h.keyShapedIDChecker(ctx, projectID)(id)
}

// keyShapedIDChecker reads the project's settings once and checks any
// number of ids with them, so an upload of many events reads them once,
// not once per id.
func (h *Handlers) keyShapedIDChecker(ctx context.Context, projectID string) func(id string) bool {
	if h.DLPScanner == nil {
		return func(string) bool { return false }
	}
	scanner := h.projectScanner(ctx, projectID)
	allowed, read := false, false
	return func(id string) bool {
		if id == "" {
			return false
		}
		if _, hits := scanner.ScanAndRedactDecoded(id); len(hits) == 0 {
			return false
		}
		if !read {
			allowed, read = h.projectBool(ctx, projectID, "data_leakage", "allow_key_shaped_ids"), true
		}
		return !allowed
	}
}

// keyShapedIDMessage is the refusal text; it never repeats the id.
const keyShapedIDMessage = "This id looks like a key; use a random id. A project can allow key-shaped ids with the data_leakage.allow_key_shaped_ids setting."

// cleanAuditMetadata cleans every text value in an audit entry's
// metadata, at any depth, keys included (owner decision G2): the audit log
// is clean by construction whatever handler writes to it.
func (h *Handlers) cleanAuditMetadata(ctx context.Context, projectID string, metadata map[string]any) map[string]any { // any: audit metadata of whatever shape the caller passes
	if metadata == nil || h.DLPScanner == nil {
		return metadata
	}
	raw, err := json.Marshal(metadata)
	if err != nil {
		return metadata
	}
	c := payloadCleaner{h: h, scanner: h.projectScanner(ctx, projectID)}
	if projectID != "" {
		c.custom, _ = h.loadCustomPatternsForDetector(ctx, projectID, "data_leakage")
	}
	cleaned, changed, ok := c.cleanPayload(raw)
	if !ok || !changed {
		return metadata
	}
	var out map[string]any // any: the cleaned metadata
	if err := json.Unmarshal(cleaned, &out); err != nil {
		return metadata
	}
	return out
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
	// Saved with the written-by-Mesedi mark, as every finding is, so a
	// client event under its id is refused as changed before any check.
	if _, err := h.Store.SaveEventsSent(ctx, exec.ProjectID, []events.Event{result}, store.SentInfo{Sent: map[string]string{}}); err != nil {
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

// validExecutionStatus reports whether s is one of the run states.
func validExecutionStatus(s events.ExecutionStatus) bool {
	switch s {
	case events.StatusStarted, events.StatusAwaitingHuman, events.StatusCompleted,
		events.StatusCrashed, events.StatusHalted, events.StatusTimeout, events.StatusValidationFailed:
		return true
	}
	return false
}

// cleanText cleans one value with the built-in rules only, for text that
// belongs to no project yet or to Mesedi's own admin tools.
func (h *Handlers) cleanText(ctx context.Context, s string) string {
	cleaned, _ := h.cleanRecordText(ctx, "", s)
	return cleaned
}

// cleanJSONText cleans every text value and key of a JSON value a person
// typed, notes a removal in the audit log by field, and returns the JSON
// text to store (unchanged when nothing was found).
func (h *Handlers) cleanJSONText(r *http.Request, projectID, field, raw string) string {
	if h.DLPScanner == nil {
		return raw
	}
	c := payloadCleaner{h: h, scanner: h.projectScanner(r.Context(), projectID)}
	if projectID != "" {
		c.custom, _ = h.loadCustomPatternsForDetector(r.Context(), projectID, "data_leakage")
	}
	cleaned, changed, ok := c.cleanPayload(json.RawMessage(raw))
	if !ok || !changed {
		return raw
	}
	h.recordAuditEvent(r, "secret_removed", "field", field,
		map[string]any{"field": field, "rules": hitRuleIDs(c.hits)})
	return string(cleaned)
}

// sessionUserAgent is the browser name stored on a sign-in session,
// cleaned of secrets: it is text the client sends (owner decision G2).
func (h *Handlers) sessionUserAgent(ctx context.Context, ua string) string {
	return h.cleanText(ctx, ua)
}
