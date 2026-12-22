package api

// requests.summary_limit_kb: an optional limit on how long a run's
// summaries and other text fields may be (owner decision of 21
// December 2026, "Count all, optional limit"). Off by
// default: every run start and end is kept as sent, its checking charged
// to the server's memory budget at its measured cost (memory_budget.go).
//
// With the limit on, a longer field is checked whole for secrets, cut to
// the limit, ending with a note that says so, checked again and saved
// (dlp_records.go). The run is still recorded, and a secret in the text
// past the limit is still reported; only that text is not kept. Turning
// the limit on or lowering it discards text that would have been kept,
// so it counts as weakening monitoring (weakening_changes.go).

import (
	"context"
	"fmt"
	"log/slog"
	"unicode/utf8"

	"mesedi/backend/internal/store"
)

const (
	summaryLimitKey   = "summary_limit_kb"
	summaryLimitMinKB = 1
	summaryLimitMaxKB = 1024 * 1024
)

// summaryCutNote ends a field cut to the limit.
const summaryCutNote = " [cut to this project's summary limit, requests.summary_limit_kb]"

func init() {
	registerThresholdSpec(&DetectorThresholdSpec{
		Detector:     requestBodyLimitGroup,
		ThresholdKey: summaryLimitKey,
		ValueType:    "int",
		Description: "The longest a run's input_summary, output_summary or " +
			"other text field may be, in kilobytes. A longer field is " +
			"checked whole for secrets, then cut to the limit, ending with " +
			"a note that says so, and saved; the run is still recorded. 0, the default, " +
			"keeps every field as sent. Turning it on or lowering it " +
			"counts as weakening monitoring. Range 0, or 1 to 1048576.",
		Default: 0,
		Parse: func(valueJSON, _ string) (any, error) { // any: the registry's Parse signature, shared by every spec
			v, err := parseIntJSON(valueJSON)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", summaryLimitKey, err)
			}
			if v != 0 {
				if err := boundInt(v, summaryLimitMinKB, summaryLimitMaxKB, summaryLimitKey); err != nil {
					return nil, fmt.Errorf("%w (or 0 for no limit)", err)
				}
			}
			return v, nil
		},
	})
}

// projectSummaryLimitBytes is the project's summary limit in bytes, 0
// for none.
func projectSummaryLimitBytes(ctx context.Context, st store.Store, logger *slog.Logger, projectID string) int {
	return projectIntSetting(ctx, st, logger, projectID, summaryLimitKey, 0) * 1024
}

// cutToSummaryLimit cuts s to at most limit bytes, the note included,
// at a character boundary. A text already within the limit, a cut one
// included, is returned unchanged, so cutting twice changes nothing.
func cutToSummaryLimit(s string, limit int) (string, bool) {
	if limit <= 0 || len(s) <= limit {
		return s, false
	}
	keep := limit - len(summaryCutNote)
	if keep < 0 {
		keep = 0
	}
	for keep > 0 && !utf8.RuneStart(s[keep]) {
		keep--
	}
	return s[:keep] + summaryCutNote, true
}
