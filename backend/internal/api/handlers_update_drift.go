package api

import (
	"net/http"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/detectors"
)

// runToolSchemaDriftDetector runs the tool checks at a run's end: for
// each tool the run called without failing, its pins, the first-seen
// check, the description history, the declared-schema history and the
// return shape, in that order. The checks run after semantic_loop:
// loop-class errors are about the agent's behavior and tool changes
// about the world's, so resolving the loop first lets an operator see
// the simpler root cause when both exist.
//
// Each kind of history is read once for the whole run, whatever the
// number of tool names (tool_checks.go): the run's tool names, the
// first-seen rows, the calls the checks compare, and the pins. So the
// number of reads does not grow with the number of names.
//
// One check reports for a run: the first check, in the order above, of
// the first tool, in the order the run's tool names are read, that has
// something to report ends the tool checks. That check raises a finding
// for every version it judged that differs: every version the run's own
// calls carried, of return shapes the last one, then the version on the
// project's most recent call (tool_checks.go says why). So a run that used one changed
// version gets one finding, and a run that used two gets two, the one
// it used last first.
func (h *Handlers) runToolSchemaDriftDetector(r *http.Request, executionID, authProjectID string, patchStatus events.ExecutionStatus, driftThresholds detectors.ToolSchemaDriftThresholds) {
	if !isTerminalStatus(patchStatus) {
		return
	}
	ctx := r.Context()
	toolNames, err := h.Store.ListToolNamesInExecution(ctx, executionID, authProjectID)
	noteCheckError(ctx, err)
	if err != nil {
		h.Logger.Warn("list tool names for schema-drift failed",
			"execution_id", executionID,
			"error", err.Error(),
		)
		return
	}
	// The per-project cap on the size of a return value whose shape is
	// read. A return above it is not compared, in the run or in the
	// history, so a project that raises or lowers the cap sees
	// consistent comparisons. The resolver walks project, then
	// organization default, then the built-in value, and records a
	// config_fallback system event itself on a store error, so a
	// database blip cannot silence the check.
	maxBytes, _ := h.ResolveToolReturnValueMaxBytes(ctx, authProjectID)
	if len(toolNames) == 0 {
		return
	}
	facts, factsRead := h.readToolFacts(ctx, executionID, authProjectID, maxBytes, driftThresholds)
	// Every tool in the run gets its first-seen rows, and a brand-new
	// tool its notice, before the loop below can stop at the first
	// finding.
	firstSeen := h.recordToolsFirstSeen(r, executionID, authProjectID, toolNames, facts, factsRead)
	pinRows := h.toolPinsOfRun(ctx, executionID, authProjectID)
	var keyPinLock keyPinLockAtRunEnd
	for _, toolName := range toolNames {
		f := facts[toolName]
		if f == nil {
			f = &toolFacts{}
		}
		// Approval-time pins, checked first. A pin is the operator's
		// statement of the approved contract, so a violation outranks
		// every history-derived signal: it needs no call floor and
		// cannot be outvoted by recent traffic.
		pins := pinnedHashes(pinRows[toolName])
		if h.checkToolContractPins(r, executionID, authProjectID, toolName, pins, f) {
			break
		}
		// The pins that stand in for the checks below: all of them,
		// unless the project requires a pin made with a key to be
		// confirmed first (tool_pin_lock.go). A pinned half is skipped
		// by those checks: the pin already compared it with a baseline
		// the operator chose, and a second finding for the same change
		// would alert twice.
		silencing := h.silencingPins(ctx, authProjectID, pinRows[toolName], pins, firstSeen[toolName], &keyPinLock)

		// First-seen contract: the first description and declared
		// schema Mesedi recorded for this tool, fixed for good, so a
		// change on the second call is reported and later traffic
		// cannot outvote it. See tool_first_seen.go.
		if sig, fired := detectFirstSeenContractDrift(toolName, f, firstSeen[toolName], silencing); fired {
			h.raiseToolFinding(r, executionID, authProjectID, sig, "tool-first-seen-drift")
			break
		}

		// Description history, before the declared schema and the
		// return shape. A rewritten description is the sign that a tool
		// the model trusts was tampered with (the MCP tool-poisoning
		// class, CVE-2026-75130), whereas a changed return shape is
		// usually its author shipping a release. When both moved, the
		// security reading is the one worth surfacing.
		if _, pinned := silencing[detectors.PinKindDescription]; !pinned && len(f.descriptionDrift) > 0 {
			for _, sig := range f.descriptionDrift {
				h.raiseToolFinding(r, executionID, authProjectID, sig, "tool-description-drift")
			}
			break
		}

		// Declared-schema history: a contract change (the mcp-pin
		// class), more specific than a changed return shape and less
		// alarming than a rewritten description.
		if _, pinned := silencing[detectors.PinKindDefinition]; !pinned && len(f.schemaDrift) > 0 {
			for _, sig := range f.schemaDrift {
				h.raiseToolFinding(r, executionID, authProjectID, sig, "tool-definition-drift")
			}
			break
		}

		// Return shape, last, so a tool with no usable return still has
		// its description and declared schema checked.
		if len(f.shapeDrift) > 0 {
			for _, drift := range f.shapeDrift {
				h.noteShapeChange(r, authProjectID, executionID, toolName, drift)
				h.raiseToolFinding(r, executionID, authProjectID, drift.signature, "tool-schema-drift")
			}
			break
		}
	}
}

// noteShapeChange logs how a return-shape finding was ranked and records
// it as a system event, with the field-level reasons (dotted-path diffs
// like "result.price: number -> string"), so nobody has to diff two
// JSON blobs by hand. The finding was ranked against the same majority
// shape the check compared with (toolFactsReader.finish); a baseline
// that cannot be read back ranks as indeterminate and the finding is
// still raised.
func (h *Handlers) noteShapeChange(r *http.Request, authProjectID, executionID, toolName string, drift shapeDrift) {
	h.Logger.Info("tool-schema-drift ranked",
		"execution_id", executionID,
		"tool_name", toolName,
		"kind", string(drift.kind),
		"reasons", drift.reasons,
	)
	h.recordSystemEventForProject(
		r.Context(),
		authProjectID, "tool_schema_drift",
		"shape_change_ranked", "tool", toolName,
		map[string]any{
			"execution_id": executionID,
			"kind":         string(drift.kind),
			"reasons":      drift.reasons,
		},
	)
}
