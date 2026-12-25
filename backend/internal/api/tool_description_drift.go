package api

// The description half of the tool_schema_drift detector's history
// check: whether a version of a tool's description differs from what
// most of the tool's recent calls in other runs carried.
//
// The calls are read and counted in tool_checks.go. The run being
// judged takes no part in the counts, so the baseline is earlier runs
// and not the run itself. A call without a description is skipped and
// never counted.
//
// See internal/detectors/tool_schema_drift.go for why a changed
// description is a separate signal from a changed return shape.

import "mesedi/backend/internal/detectors"

// judgeDescriptions compares each description the run's own calls
// carried, the last used first, and then the one the project's most
// recent call carried, with the tool's history. judged holds the
// signatures already reported for this tool.
func (rd *toolFactsReader) judgeDescriptions(f *toolFacts, judged map[string]bool) {
	for _, hash := range append(append([]string{}, f.ownDescriptions...), f.latestDescription) {
		sig, fired := detectors.DetectDescriptionDrift(rd.tool, hash, rd.descriptions, rd.thresholds)
		if fired && !judged[sig] {
			judged[sig] = true
			f.descriptionDrift = append(f.descriptionDrift, sig)
		}
	}
}
