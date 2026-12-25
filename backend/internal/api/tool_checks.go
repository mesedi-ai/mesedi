package api

// What the tool checks at a run's end know about each tool, gathered in
// one read of the run's tools.
//
// Asking the database about one tool name at a time walks the project's
// tool calls once for every name, so a run end would cost names times
// calls. The checks (handlers_update_drift.go) instead read the run's
// tools once (store.EachToolCallOfRunTools) and reduce each tool's
// calls, as they come, to the few facts the checks compare. No more
// than one call and one tool's counts are held at a time, and what is
// kept for a tool afterwards is a handful of hashes and signatures.
//
// Two kinds of version of a tool are judged:
//
//   - every version the run's own calls carried: each different
//     description and each different declared schema. These are read
//     from the run's own calls and do not depend on the time a call is
//     stamped with, which the sender chooses, nor on what another run
//     did to the tool meanwhile;
//   - the version the project's most recent call of the tool carried,
//     whichever run made it: a second look. It can link a finding to a
//     run that ended just after another run's changed call.
//
// The first-seen check is one exception: it judges the run's last call
// that carried a description, and its last call that carried a schema.
//
// The return shape is the other: the run's last return is judged, and
// then the project's most recent one. A description and a schema are
// what a tool declares and stay as they are until somebody changes
// them. A return answers one question, and a tool nobody changed
// returns an empty list, or leaves a field out, now and then. Judging
// every return would raise a finding for most runs that call such a
// tool often, and that finding would end the run's tool checks before
// the next tool's.

import (
	"context"
	"sort"

	"mesedi/backend/internal/detectors"
	"mesedi/backend/internal/store"
)

// toolHistoryCalls is how many of a tool's most recent calls in other
// runs the three history checks read. One number for all three, so "ten
// calls of history" means the same for a description, a declared schema
// and a return shape.
const toolHistoryCalls = 100

// shapeChangeReasonsKept is how many reasons of a ranked shape change
// are logged and recorded.
const shapeChangeReasonsKept = 10

// toolFacts is what one run end knows about one tool.
type toolFacts struct {
	// The tool's first call in the project, its first call with a
	// description and its first with a declared schema: the run each
	// belongs to and the hash it carried. firstDescription is empty
	// when that first description is nothing but spaces.
	firstRun            string
	firstDescription    string
	firstDescriptionRun string
	firstSchema         string
	firstSchemaRun      string

	// What the project's most recent call of the tool carried, empty
	// where it carried none.
	latestDescription string
	latestSchema      string

	// Every different description hash and declared-schema hash the
	// run's own calls carried, the one used last first.
	ownDescriptions []string
	ownSchemas      []string
	// The hash of the description on the run's last call that carried
	// one, which the first-seen check judges.
	ownLastDescription string

	// The findings of the three history checks, for every version the
	// run used (of returns, the last) and then for the project's most
	// recent call, in the order they are raised.
	descriptionDrift []string
	schemaDrift      []string
	shapeDrift       []shapeDrift
}

// shapeDrift is one finding of the return-shape check, ranked.
type shapeDrift struct {
	signature string
	kind      detectors.ShapeChangeKind
	reasons   []string
}

// ownVersion is a version the run's own calls carried and the highest
// sequence it was used at.
type ownVersion struct {
	hash     string
	sequence int64
	shape    string // a return's shape as text; empty for the other kinds
}

// toolFactsReader reduces the calls of a run's tools, as the store
// hands them over tool by tool, to a toolFacts for each tool.
type toolFactsReader struct {
	maxBytes   int
	thresholds detectors.ToolSchemaDriftThresholds
	facts      map[string]*toolFacts // max: one entry per tool the run used

	// The tool being read.
	tool            string
	cur             *toolFacts
	calls           int
	others          int
	othersNotFailed int
	described       bool
	lastDescribedAt int64
	haveLatestShape bool
	latestShape     ownVersion
	// Counts over the most recent calls of other runs.
	descriptions map[string]int    // max: toolHistoryCalls entries
	schemas      map[string]int    // max: toolHistoryCalls entries
	shapes       map[string]int    // max: toolHistoryCalls entries
	shapeText    map[string]string // max: toolHistoryCalls entries
	// The versions the run's own calls carried, by hash.
	ownDescriptions map[string]*ownVersion // max: one entry per call of the run
	ownSchemas      map[string]*ownVersion // max: one entry per call of the run
	// The shape of the run's last return that did not fail, by
	// sequence; its hash is empty when that return is not compared.
	haveOwnShape bool
	ownShape     ownVersion
}

func newToolFactsReader(maxBytes int, thresholds detectors.ToolSchemaDriftThresholds) *toolFactsReader {
	return &toolFactsReader{maxBytes: maxBytes, thresholds: thresholds, facts: map[string]*toolFacts{}}
}

// add takes the next call. Calls of one tool come together, most recent
// first.
func (rd *toolFactsReader) add(c *store.ToolCheckCall) error {
	if rd.cur == nil || c.ToolName != rd.tool {
		rd.finish()
		rd.tool, rd.cur = c.ToolName, &toolFacts{}
		rd.calls, rd.others, rd.othersNotFailed = 0, 0, 0
		rd.described, rd.lastDescribedAt = false, 0
		rd.haveLatestShape, rd.latestShape = false, ownVersion{}
		rd.descriptions, rd.schemas, rd.shapes = map[string]int{}, map[string]int{}, map[string]int{}
		rd.shapeText = map[string]string{}
		rd.ownDescriptions, rd.ownSchemas = map[string]*ownVersion{}, map[string]*ownVersion{}
		rd.haveOwnShape, rd.ownShape = false, ownVersion{}
	}
	f := rd.cur
	description := detectors.DescriptionHash(c.Description)

	// The first call to come is the project's most recent call of the
	// tool, and the first that did not fail carries its most recent
	// return.
	if rd.calls == 0 {
		f.latestDescription, f.latestSchema = description, c.SchemaHash
	}
	rd.calls++
	if !c.Failed && !rd.haveLatestShape {
		rd.haveLatestShape = true
		if hash := rd.shapeHash(c.ReturnValue); hash != "" {
			rd.latestShape = ownVersion{hash: hash, shape: detectors.ReturnShape(c.ReturnValue)}
		}
	}

	if c.Own {
		used(rd.ownDescriptions, description, c.Sequence)
		used(rd.ownSchemas, c.SchemaHash, c.Sequence)
		if !c.Failed && (!rd.haveOwnShape || c.Sequence > rd.ownShape.sequence) {
			rd.haveOwnShape, rd.ownShape = true, ownVersion{sequence: c.Sequence}
			if hash := rd.shapeHash(c.ReturnValue); hash != "" {
				rd.ownShape.hash, rd.ownShape.shape = hash, detectors.ReturnShape(c.ReturnValue)
			}
		}
		if c.Description != "" && (!rd.described || c.Sequence > rd.lastDescribedAt) {
			f.ownLastDescription, rd.described, rd.lastDescribedAt = description, true, c.Sequence
		}
	} else {
		// The history is other runs' calls only, so a run is judged
		// against what came before it and its own changed call is never
		// part of its own baseline. A call takes its place among the
		// most recent whether or not it carries anything; one that
		// carries nothing is not counted, so calls from an SDK that
		// sends no description, or of a tool that declares no schema,
		// cannot form a baseline that makes every later call look
		// changed.
		if rd.others < toolHistoryCalls {
			rd.others++
			if description != "" {
				rd.descriptions[description]++
			}
			if c.SchemaHash != "" {
				rd.schemas[c.SchemaHash]++
			}
		}
		if !c.Failed && rd.othersNotFailed < toolHistoryCalls {
			rd.othersNotFailed++
			if hash := rd.shapeHash(c.ReturnValue); hash != "" {
				rd.shapes[hash]++
				if _, known := rd.shapeText[hash]; !known {
					rd.shapeText[hash] = detectors.ReturnShape(c.ReturnValue)
				}
			}
		}
	}

	// The last call to come is the tool's first; the last to come with
	// a description, or with a schema, is the first that carried one.
	f.firstRun = c.ExecutionID
	if c.Description != "" {
		f.firstDescription, f.firstDescriptionRun = description, c.ExecutionID
	}
	if c.SchemaHash != "" {
		f.firstSchema, f.firstSchemaRun = c.SchemaHash, c.ExecutionID
	}
	return nil
}

// shapeHash returns the hash of a return value's shape, empty for no
// return, one larger than the project's size cap and one that is not
// JSON: none of those is compared.
func (rd *toolFactsReader) shapeHash(raw []byte) string {
	if len(raw) == 0 || len(raw) > rd.maxBytes {
		return ""
	}
	return detectors.ReturnShapeHash(raw)
}

// used notes that the run used a version at a sequence.
func used(versions map[string]*ownVersion, hash string, sequence int64) {
	if hash == "" {
		return
	}
	v := versions[hash]
	if v == nil {
		versions[hash] = &ownVersion{hash: hash, sequence: sequence}
		return
	}
	if sequence > v.sequence {
		v.sequence = sequence
	}
}

// lastUsedFirst orders versions by the sequence each was last used at,
// the latest first.
func lastUsedFirst(versions map[string]*ownVersion) []ownVersion {
	out := make([]ownVersion, 0, len(versions))
	for _, v := range versions {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].sequence != out[j].sequence {
			return out[i].sequence > out[j].sequence
		}
		return out[i].hash < out[j].hash
	})
	return out
}

// finish judges the tool just read against its history and keeps its
// facts.
func (rd *toolFactsReader) finish() {
	if rd.cur == nil {
		return
	}
	f := rd.cur
	for _, v := range lastUsedFirst(rd.ownDescriptions) {
		f.ownDescriptions = append(f.ownDescriptions, v.hash)
	}
	for _, v := range lastUsedFirst(rd.ownSchemas) {
		f.ownSchemas = append(f.ownSchemas, v.hash)
	}

	// Each history check judges every version the run used (of returns,
	// the last), then the project's most recent call, and reports a
	// signature once.
	judged := map[string]bool{} // max: one entry per version the run used, and one
	rd.judgeDescriptions(f, judged)
	rd.judgeSchemas(f, judged)
	dominant, _, _ := detectors.DominantShape(rd.shapes)
	for _, v := range []ownVersion{rd.ownShape, rd.latestShape} {
		sig, fired := detectors.DetectSchemaDriftWithThresholds(rd.tool, v.hash, rd.shapes, rd.thresholds)
		if !fired {
			continue
		}
		// A removed or retyped field is not the same event as an added
		// one: the kind rides the signature, so breaking and compatible
		// changes form separate groups an operator can route apart.
		change := detectors.ClassifyShapeChange(rd.shapeText[dominant], v.shape)
		sig = sig + ":" + string(change.Kind)
		if judged[sig] {
			continue
		}
		judged[sig] = true
		reasons := change.Reasons
		if len(reasons) > shapeChangeReasonsKept {
			reasons = reasons[:shapeChangeReasonsKept]
		}
		f.shapeDrift = append(f.shapeDrift, shapeDrift{signature: sig, kind: change.Kind, reasons: reasons})
	}
	rd.facts[rd.tool] = f
	rd.cur = nil
}

// readToolFacts reads the run's tools once. ok is false when the read
// failed: the error is noted, so the run is left not checked, and no
// check that compares calls has anything to compare for this run end.
func (h *Handlers) readToolFacts(
	ctx context.Context,
	executionID, projectID string,
	maxBytes int,
	thresholds detectors.ToolSchemaDriftThresholds,
) (facts map[string]*toolFacts, ok bool) {
	rd := newToolFactsReader(maxBytes, thresholds)
	err := h.Store.EachToolCallOfRunTools(ctx, executionID, projectID, toolHistoryCalls, rd.add)
	noteCheckError(ctx, err)
	if err != nil {
		h.Logger.Warn("read the calls of the run's tools failed; no tool check compares calls for this run end",
			"execution_id", executionID, "error", err.Error())
		return map[string]*toolFacts{}, false
	}
	rd.finish()
	return rd.facts, true
}

// toolPinsOfRun reads the pins of the run's tools once, by tool. A
// failed read is noted and leaves every tool without pins: no pin is
// checked and none stands in for another check.
func (h *Handlers) toolPinsOfRun(ctx context.Context, executionID, projectID string) map[string][]*store.ToolContractPin {
	byTool := map[string][]*store.ToolContractPin{} // max: one entry per pinned tool the run used
	rows, err := h.Store.ToolContractPinsOfRun(ctx, executionID, projectID)
	noteCheckError(ctx, err)
	if err != nil {
		h.Logger.Warn("read the pins of the run's tools failed (continuing without pins)",
			"execution_id", executionID, "error", err.Error())
		return byTool
	}
	for _, p := range rows {
		byTool[p.ToolName] = append(byTool[p.ToolName], p)
	}
	return byTool
}

// pinnedHashes is kind -> pinned hash of one tool's pins.
func pinnedHashes(rows []*store.ToolContractPin) map[string]string {
	pins := map[string]string{} // max: one entry per kind of pin
	for _, p := range rows {
		pins[p.Kind] = p.PinnedHash
	}
	return pins
}
