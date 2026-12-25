package api

// The declared-schema half of the tool_schema_drift detector's history
// check: a tool whose declared input schema changes while its
// description stays the same. The counterpart of
// tool_description_drift.go, under the same rules: the run being judged
// takes no part in the counts, and a call without a declared schema is
// skipped, so calls from before an SDK sent one form no baseline.
//
// The SDKs send a schema's hash only where a declared schema exists:
// MCP tools and framework adapters. A plain decorated function declares
// none and sends nothing, and this check then has nothing to compare.

import "mesedi/backend/internal/detectors"

// judgeSchemas compares each declared schema the run's own calls
// carried, the last used first, and then the one the project's most
// recent call carried, with the tool's history. judged holds the
// signatures already reported for this tool.
func (rd *toolFactsReader) judgeSchemas(f *toolFacts, judged map[string]bool) {
	for _, hash := range append(append([]string{}, f.ownSchemas...), f.latestSchema) {
		sig, fired := detectors.DetectToolDefinitionDrift(rd.tool, hash, rd.schemas, rd.thresholds)
		if fired && !judged[sig] {
			judged[sig] = true
			f.schemaDrift = append(f.schemaDrift, sig)
		}
	}
}
