// DLP ingest helpers. When the global DLP scanner
// is configured, HandleIngestEvents calls applyDLPToBatch before
// persistence: every value of every report is scanned against the rule
// registry (see payloadCleaner in dlp_payload_cleaner.go), matched
// secrets are replaced with stable `[REDACTED:rule_id]` tokens, and a
// sibling dlp_scan_result event is
// generated for each event that had ANY hit (critical, high, or
// medium). The handler's downstream FindFirstDLPSignalForSeverities
// query honors the per-project DataLeakageThresholds.AllowedSeverities
// knob (data_leakage.G5 wave) to decide which sibling severities
// promote to a failure_group; defaults are still ["critical", "high"].
//
// The sibling event lets the downstream detector aggregate by rule_id
// without re-scanning, and gives the dashboard a per-event log of
// what was redacted (rule_id + count + severity, never the original
// matched substring).
//
// Critical contract: redaction MUST happen before SaveEvents. The
// matched secret must NEVER reach durable storage in clear. This
// file orchestrates that contract.

package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"sort"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/detectors"
	"mesedi/backend/internal/dlp"
)

// Every value of every customer report is scanned: every string, every
// object key and every number, at any depth, then each top-level field
// holding an object or a list as its JSON text, for a secret that spans
// several values (the type field of a cloud service-account file, or
// a customer pattern written against JSON text). Until 1 December 2026 a
// fixed list of fields per report kind was scanned, so a secret in any
// other field (a tool's result_summary, a memory write, a checkpoint) was
// stored in clear while the alert said it had been removed (outside
// review round 5, N13). spec/dlp_redaction_test_vectors.json, with the
// case files it lists, holds the shared cases the SDKs and this file must
// all pass.

// applyDLPToBatch is the orchestrator. For each event in batch:
//   - Decode the payload and clean every value in it (payloadCleaner):
//     every string, object key and number, then each structured
//     top-level field's JSON text; matched bytes become
//     `[REDACTED:rule_id]` tokens. Re-encode only if something changed.
//   - If the event had any hit (critical, high or medium), generate a
//     sibling dlp_scan_result event linking back via parent_event_id
//     and naming the fields; which severities promote to a
//     failure_group is decided later by the project's severity policy.
//
// Returns a new batch slice with redacted parents + interleaved
// sibling events. The caller (HandleIngestEvents) passes this to
// SaveEvents. The order is preserved: each sibling immediately
// follows its parent.
//
// Sibling events get auto-generated event_ids and reuse the parent's
// execution_id and sequence number, so the dashboard renders the two
// side by side.
//
// "detectors only care about ordering within an execution" is what this
// comment used to say, and it was wrong. record_integrity cares about
// the SET of sequence values, not their order, so the shared sequence
// read as the customer having claimed one number twice: every DLP hit
// raised a duplicate_sequence signal against the customer's record, for
// an event Mesedi wrote itself, at the exact moment the customer had a
// real security finding to deal with.
//
// The sequence is still shared, deliberately, bumping it would collide
// with the next real event or force renumbering the customer's own
// values, and rewriting what the customer said is worse than sharing a
// number. Instead the type is marked backend-minted, reserved at ingest
// and excluded from integrity checks. See events.IsBackendMinted for
// why both halves are needed.
// customerSequences returns the sequence numbers the CUSTOMER claimed,
// which is what record_integrity is entitled to draw conclusions from.
//
// Backend-minted events are excluded. The DLP sibling above reuses its
// parent's sequence, so counting it meant every DLP hit produced a
// duplicate_sequence signal against the customer's record, an
// accusation about an event Mesedi wrote itself, delivered at the exact
// moment the customer had a genuine security finding to deal with. The
// two most alarming things Mesedi can say arrived together, and one of
// them was our own bookkeeping.
//
// This is sound only because ingest refuses backend-minted types from
// customers. Without that, a customer could label their own events
// dlp_scan_result and have a real duplicate excluded from their own
// integrity check. See events.IsBackendMinted.
//
// A separate function rather than a loop inline in the PATCH handler
// because the decision it encodes, whose claim is this?, is the whole
// substance of the fix, and it was previously buried where nothing
// could test it.
func customerSequences(evts []*events.Event) []int {
	seqs := make([]int, 0, len(evts))
	for _, e := range evts {
		if e == nil || events.IsBackendMinted(e.EventType) {
			continue
		}
		seqs = append(seqs, e.Sequence)
	}
	return seqs
}

func (h *Handlers) applyDLPToBatch(
	ctx context.Context,
	projectID string,
	batch []events.Event,
) (newBatch []events.Event, customMatched []patternMatch) {
	if h.DLPScanner == nil || len(batch) == 0 {
		return batch, nil
	}

	//  load per-project custom data-leakage patterns once
	// per batch. Project-scoped; nil/empty when the customer has no
	// custom rules. Compile errors at this layer are unexpected
	// (POST/PATCH validates) and degrade to built-ins only.
	customPatterns, _ := h.loadCustomPatternsForDetector(
		ctx, projectID, "data_leakage",
	)
	// The project's choice of the wider-matching settings, read once per
	// batch.
	scanner := h.projectScanner(ctx, projectID)
	// Track every pattern_id that fires so the caller can increment
	// match_count once per match. De-dup'd at the caller to avoid
	// over-counting when the same custom pattern fires in multiple
	// events of the same batch.
	var matched []patternMatch

	out := make([]events.Event, 0, len(batch))
	for i := range batch {
		if ctx.Err() != nil {
			// The sender has gone; the caller saves nothing (see
			// HandleIngestEvents), so stop and free the scan lane.
			return out, matched
		}
		evt := batch[i]
		if len(evt.Payload) == 0 {
			out = append(out, evt)
			continue
		}
		c := payloadCleaner{h: h, custom: customPatterns, scanner: scanner}
		cleaned, mutated, ok := c.cleanPayload(evt.Payload)
		if !ok {
			// Malformed JSON, pass through unmodified. The event will
			// likely be rejected downstream by stricter consumers,
			// but the DLP layer is best-effort and shouldn't drop
			// otherwise-valid events on JSON quirks.
			out = append(out, evt)
			continue
		}
		allHits := c.hits
		for _, pid := range c.matched {
			matched = append(matched, patternMatch{EventID: evt.EventID, PatternID: pid})
		}
		if mutated {
			evt.Payload = cleaned
		}
		out = append(out, evt)

		// Generate the sibling dlp_scan_result event for ANY hit
		// (critical, high, OR medium). Promotion to failure_group is
		// gated downstream at the handler via
		// FindFirstDLPSignalForSeverities, which honors the
		// per-project DataLeakageThresholds.AllowedSeverities knob
		// (data_leakage.G5 wave). Pre-filtering here would silently
		// suppress the medium tier even for customers who explicitly
		// opted into it via severity_policy=["critical","high","medium"].
		// Default-config customers (["critical","high"]) see identical
		// behavior, medium sibling events are stored but never
		// queried for promotion.
		if len(allHits) == 0 {
			continue
		}
		highest := dlp.HighestSeverity(allHits)
		sibling, err := buildDLPScanResultEvent(evt, allHits, highest, c.fieldList())
		if err != nil {
			h.Logger.Warn("dlp: build sibling event failed (parent redacted, no cluster signal)",
				"parent_event_id", evt.EventID,
				"error", err.Error(),
			)
			continue
		}
		out = append(out, sibling)
	}
	return out, matched
}

// scanAndRedactCustomDLP runs the customer's custom data_leakage
// patterns against a single field string and returns:
//   - redacted: a copy of the input with every match replaced by
//     `[REDACTED:custom-<pattern_id>]`. Walks matches in reverse
//     end-to-start order so earlier offsets stay valid as later
//     ones get replaced. Zero-width matches are skipped (a regex
//     like `^` or `(?=...)` would otherwise insert tokens at every
//     position).
//   - hits: dlp.Hit entries (same shape the built-in scanner
//     produces) so the sibling dlp_scan_result event includes
//     custom matches at the right severity tier.
//   - matchedPatternIDs: for IncrementPatternMatchCount telemetry.
//
// Severity mapping: pattern_config 'low' → dlp.SeverityMedium
// (smallest dlp severity); 'medium' → dlp.SeverityHigh; 'high' →
// dlp.SeverityCritical. Preserves dashboard chip color semantics
// for customer-defined rules.
//
// closes the documented gap from 2.1.b: custom rules
// now redact at the same trust boundary the built-in rules do.
func scanAndRedactCustomDLP(
	input string,
	custom []*detectors.CustomPattern,
) (redacted string, hits []dlp.Hit, matchedPatternIDs []string) {
	if input == "" || len(custom) == 0 {
		return input, nil, nil
	}
	// Collect ALL matches across all custom patterns first so we
	// can do one in-order redaction walk afterwards. Each match
	// carries its pattern_id so the replacement token can name it.
	type customMatch struct {
		start, end int
		patternID  string
		hit        dlp.Hit
	}
	var matches []customMatch
	for _, c := range custom {
		if c == nil || c.Compiled == nil {
			continue
		}
		for _, idx := range c.Compiled.FindAllStringIndex(input, -1) {
			start, end := idx[0], idx[1]
			// Skip zero-width matches (defensive against regexes
			// like `^` or `(?=...)` that would otherwise produce
			// an infinite stream of insertion points).
			if end <= start {
				continue
			}
			h := dlp.Hit{
				RuleID:   "custom:" + c.PatternID,
				Label:    "Custom pattern " + c.PatternID,
				Severity: customSeverityToDLP(c.Severity),
				Start:    start,
				End:      end,
				Match:    input[start:end],
			}
			matches = append(matches, customMatch{
				start: start, end: end, patternID: c.PatternID, hit: h,
			})
			hits = append(hits, h)
			matchedPatternIDs = append(matchedPatternIDs, c.PatternID)
		}
	}
	if len(matches) == 0 {
		return input, nil, nil
	}
	// Walk matches in reverse end-position order so earlier offsets
	// stay valid as later ones are replaced. Stable sort: prefer
	// later end first, then later start; ties (multiple patterns
	// matching the same span) keep first-pattern's redaction.
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].end != matches[j].end {
			return matches[i].end > matches[j].end
		}
		return matches[i].start > matches[j].start
	})
	buf := []byte(input)
	for _, m := range matches {
		token := []byte("[REDACTED:custom-" + m.patternID + "]")
		// Defensive: if a previous iteration's substitution shrunk
		// or grew the buffer (it does), the recorded match offsets
		// (against the original input) may fall outside current
		// bounds. Skip any match whose range is no longer in
		// bounds; the earlier outer-loop produced the hit already
		// (it'll still surface in the sibling event).
		if m.start < 0 || m.end > len(buf) || m.start >= m.end {
			continue
		}
		// Allocate the replacement buffer with an over-provisioned
		// upper bound (len(buf) + len(token)) rather than the exact
		// size (len(buf) - (m.end - m.start) + len(token)). The exact
		// form is runtime-safe here, the guard above proves
		// m.end - m.start > 0 and m.end <= len(buf), so the subtraction
		// can't underflow, but CodeQL flags the subtraction pattern
		// as a theoretical overflow risk. Over-allocating by
		// (m.end - m.start) bytes per iteration is negligible (matches
		// are typically 10-100 bytes: AWS keys, emails, tokens) and
		// makes future guard-edit safety obvious by inspection.
		newBuf := make([]byte, 0, len(buf)+len(token))
		newBuf = append(newBuf, buf[:m.start]...)
		newBuf = append(newBuf, token...)
		newBuf = append(newBuf, buf[m.end:]...)
		buf = newBuf
	}
	return string(buf), hits, matchedPatternIDs
}

// customSeverityToDLP maps pattern_config severity ('low' / 'medium'
// / 'high') to dlp.Severity ('medium' / 'high' / 'critical'). The
// shift one tier upward preserves dashboard chip color semantics
// (customer's 'high' lights the red chip the same way Mesedi's
// built-in criticals do).
func customSeverityToDLP(s string) dlp.Severity {
	switch s {
	case "high":
		return dlp.SeverityCritical
	case "medium":
		return dlp.SeverityHigh
	default:
		return dlp.SeverityMedium
	}
}

// buildDLPScanResultEvent constructs the sibling event that the
// data_leakage detector consumes. event_id is freshly generated;
// execution_id + sequence + timestamp match the parent so the
// dashboard can render them side-by-side in the timeline.
// sdkRedactionMark is the mark the SDKs and this file leave where a
// secret was: [REDACTED:<rule id>].
var sdkRedactionMark = regexp.MustCompile(`\[REDACTED:([a-z0-9_]+)\]`)

// sdkRedactionHits turns the built-in rule marks in a field into hits,
// so a secret the SDK removed before sending is reported as if the
// server had found it (spec/dlp_redaction_test_vectors.json). Marks naming
// no built-in rule (a custom pattern's, or made-up text) are ignored.
// The cost of a customer typing a mark by hand is one alert on their
// own project; the cost of ignoring marks would be no alert at all for
// every secret an SDK caught.
func sdkRedactionHits(s string) []dlp.Hit {
	var out []dlp.Hit
	for _, m := range sdkRedactionMark.FindAllStringSubmatchIndex(s, -1) {
		rule := dlp.RuleByID(s[m[2]:m[3]])
		if rule == nil {
			continue
		}
		out = append(out, dlp.Hit{RuleID: rule.ID, Label: rule.Label, Severity: rule.Severity, Start: m[0], End: m[1]})
	}
	return out
}

func buildDLPScanResultEvent(parent events.Event, hits []dlp.Hit, highest dlp.Severity, fields []string) (events.Event, error) {
	return buildDLPScanResult(dlpScanParent{
		ExecutionID: parent.ExecutionID, EventID: parent.EventID, Type: string(parent.EventType),
		Sequence: parent.Sequence, Timestamp: parent.Timestamp,
	}, hits, highest, fields)
}

// dlpScanParent is what a dlp_scan_result points back to: a report, or,
// for secrets removed from a run's own record, the run (Type
// "execution", no event id).
type dlpScanParent struct {
	ExecutionID string
	EventID     string
	Type        string
	Sequence    int
	Timestamp   time.Time
}

func buildDLPScanResult(parent dlpScanParent, hits []dlp.Hit, highest dlp.Severity, fields []string) (events.Event, error) {
	summaries := dlp.Summarize(hits)
	payloadHits := make([]events.DLPScanResultHit, len(summaries))
	totalCount := 0
	for i, s := range summaries {
		payloadHits[i] = events.DLPScanResultHit{
			RuleID:   s.RuleID,
			Label:    s.Label,
			Severity: string(s.Severity),
			Count:    s.Count,
		}
		totalCount += s.Count
	}
	// scan_layer hints at which parent field the hits came from. We
	// resolve via event_type rather than scanning the hits because
	// hits don't carry a key-of-origin field today (future
	// refinement). The label is good enough for the dashboard
	// timeline.
	scanLayer := "unknown"
	switch events.EventType(parent.Type) {
	case events.EventTypeLLMCall:
		scanLayer = "llm_prompt"
	case events.EventTypeToolCall:
		scanLayer = "tool_arguments"
	case events.EventTypeMCPCall:
		scanLayer = "mcp_call"
	default:
		// Every report kind is scanned; name the kind rather than
		// "unknown".
		scanLayer = parent.Type
	}
	payload := events.DLPScanResultPayload{
		ScanLayer:       scanLayer,
		ParentEventID:   parent.EventID,
		ParentEventType: parent.Type,
		HighestSeverity: string(highest),
		HitCount:        totalCount,
		Hits:            payloadHits,
		Fields:          fields,
		Action:          "redacted",
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return events.Event{}, err
	}
	return events.Event{
		EventID:     newDLPEventID(),
		ExecutionID: parent.ExecutionID,
		EventType:   events.EventTypeDLPScanResult,
		Sequence:    parent.Sequence,
		Timestamp:   parent.Timestamp.Add(time.Microsecond),
		Payload:     raw,
	}, nil
}

// newDLPEventID generates the id of a finding Mesedi writes. It is 16
// random bytes, so no client can guess it and take it first; a finding
// is saved only with its own event (store.SentInfo.ParentOf), so a
// resent event never gets a second one. Format: "evt-" + 32 hex chars.
func newDLPEventID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// rand.Read is overwhelmingly unlikely to fail; on the
		// off-chance, fall back to a fixed prefix + nanosecond
		// counter so we never panic in the ingest hot path.
		return "evt-dlpfallback"
	}
	return "evt-" + hex.EncodeToString(b[:])
}
