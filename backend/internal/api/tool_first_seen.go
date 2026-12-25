package api

// First-seen tool contracts, and the new-tool notice.
//
// The history checks (tool_description_drift.go, tool_definition_drift.go)
// need ten calls and a majority, so a tool whose description changes on
// its second call goes unseen, and once the changed text is the majority
// it is the baseline. Pins close that for tools an operator approved.
// This closes it for every other tool: the first description and the
// first declared-schema hash Mesedi records for a tool are kept
// (tool_first_seen, migration 066) and any run whose calls differ is
// reported, from the first such run.
//
// The first-seen value is set once, from the oldest call Mesedi holds,
// and never moves. To accept a changed tool an operator pins the new
// version; the pin then replaces this baseline for that half of the
// contract. The ten-call history check, its setting and pins all stay.
//
// The first run that uses a tool Mesedi has never seen in the project
// gets an info-level new_tool notice, linked to the run without ever
// becoming its classification.

import (
	"context"
	"net/http"

	"mesedi/backend/internal/detectors"
	"mesedi/backend/internal/store"
)

// recordToolsFirstSeen makes sure every tool in the run has its
// first-seen rows, raising the new_tool notice for any tool whose first
// call in the project is in this run. It runs over every tool before
// any drift check, because the drift loop stops at the first finding
// and a tool it never reached would otherwise miss its notice.
//
// The rows of all the run's tools are read once, and once more when
// any row was missing: what was written is read back and not trusted,
// because when another run wrote a row first, its value is the
// baseline, not ours. facts holds each tool's oldest calls;
// factsRead is false when they could not be read, and then no row is
// written at this run end.
//
// Errors cost the signal, never the request: a failed read returns what
// is known, and the drift check then has nothing to compare.
func (h *Handlers) recordToolsFirstSeen(
	r *http.Request,
	executionID, projectID string,
	toolNames []string,
	facts map[string]*toolFacts,
	factsRead bool,
) map[string]map[string]string {
	ctx := r.Context()
	firstSeen, err := h.Store.ToolFirstSeenOfRun(ctx, executionID, projectID)
	noteCheckError(ctx, err)
	if err != nil {
		h.Logger.Warn("read tool first-seen failed",
			"project_id", projectID, "execution_id", executionID, "error", err.Error())
		return map[string]map[string]string{}
	}
	if !factsRead {
		return firstSeen
	}
	var newTools []string
	missing := false
	for _, toolName := range toolNames {
		complete, isNew := h.recordToolFirstSeen(ctx, projectID, executionID, toolName, firstSeen[toolName], facts[toolName])
		missing = missing || !complete
		if isNew {
			newTools = append(newTools, toolName)
		}
	}
	if missing {
		again, err := h.Store.ToolFirstSeenOfRun(ctx, executionID, projectID)
		noteCheckError(ctx, err)
		if err == nil {
			firstSeen = again
		}
	}
	for _, toolName := range newTools {
		created, gErr := h.Store.GroupNewTool(ctx, executionID, projectID, toolName)
		if gErr != nil {
			h.Logger.Warn("new-tool notice grouping failed (continuing)",
				"execution_id", executionID,
				"tool_name", toolName,
				"error", gErr.Error())
		}
		h.maybeFireWebhook(r, projectID, store.FailureClassNewTool, toolName, created, gErr)
	}
	return firstSeen
}

// recordToolFirstSeen fills the tool's missing first-seen rows from its
// oldest stored calls. complete is true when no row was missing. isNew
// is true only for the run that wrote the tool's "tool" row and holds
// its first call, so two runs finishing together raise one notice
// between them.
func (h *Handlers) recordToolFirstSeen(
	ctx context.Context,
	projectID, executionID, toolName string,
	firstSeen map[string]string,
	f *toolFacts,
) (complete, isNew bool) {
	_, haveTool := firstSeen[store.ToolFirstSeenKindTool]
	_, haveDesc := firstSeen[store.ToolFirstSeenKindDescription]
	_, haveDef := firstSeen[store.ToolFirstSeenKindDefinition]
	if haveTool && haveDesc && haveDef {
		return true, false
	}
	if f == nil {
		f = &toolFacts{}
	}

	record := func(kind, hash, fromExecution string) bool {
		inserted, err := h.Store.RecordToolFirstSeen(ctx, projectID, toolName, kind, hash, fromExecution)
		noteCheckError(ctx, err)
		if err != nil {
			h.Logger.Warn("record tool first-seen failed",
				"project_id", projectID, "tool_name", toolName, "kind", kind, "error", err.Error())
			return false
		}
		return inserted
	}

	if !haveTool {
		origin := f.firstRun
		if origin == "" {
			origin = executionID
		}
		isNew = record(store.ToolFirstSeenKindTool, "", origin) && origin == executionID
	}
	if !haveDesc && f.firstDescription != "" {
		record(store.ToolFirstSeenKindDescription, f.firstDescription, f.firstDescriptionRun)
	}
	if !haveDef && f.firstSchema != "" {
		record(store.ToolFirstSeenKindDefinition, f.firstSchema, f.firstSchemaRun)
	}
	return false, isNew
}

// detectFirstSeenContractDrift compares this run's description and
// declared schema for the tool against its first-seen values,
// description first (the tool-poisoning reading outranks a schema
// change). The run's last call that carried a description is the one
// judged, and its last call that carried a schema. A pinned half is
// skipped: the pin is the operator's chosen baseline and already
// checked it.
func detectFirstSeenContractDrift(
	toolName string,
	f *toolFacts,
	firstSeen, pins map[string]string,
) (signature string, detected bool) {
	if len(firstSeen) == 0 {
		return "", false
	}
	lastSchema := ""
	if len(f.ownSchemas) > 0 {
		lastSchema = f.ownSchemas[0]
	}
	checks := []struct {
		kind    string
		current string
	}{
		{detectors.PinKindDescription, f.ownLastDescription},
		{detectors.PinKindDefinition, lastSchema},
	}
	for _, c := range checks {
		if _, pinned := pins[c.kind]; pinned {
			continue
		}
		if sig, fired := detectors.DetectFirstSeenContractDrift(
			toolName, c.kind, c.current, firstSeen[c.kind],
		); fired {
			return sig, true
		}
	}
	return "", false
}
