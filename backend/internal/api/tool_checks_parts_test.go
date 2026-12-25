package api

// The parts of the tool checks at a run's end, each on its own: the
// first-seen comparison, the saving of first-seen rows, the saving of a
// finding and the note of a ranked shape change.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"mesedi/backend/internal/detectors"
	"mesedi/backend/internal/store"
)

// The first-seen check judges the run's last call that carried a
// description, and its last call that carried a schema, description
// first; a pinned half is skipped. An earlier version of the run is not
// judged by this check.
func TestTheFirstSeenComparisonJudgesTheRunsLastVersions(t *testing.T) {
	const firstSchema, newSchema = "1111", "2222"
	first, moved := detectors.DescriptionHash("first text"), detectors.DescriptionHash("moved text")
	firstSeen := map[string]string{ // max: two entries
		store.ToolFirstSeenKindDescription: first,
		store.ToolFirstSeenKindDefinition:  firstSchema,
	}
	descriptionPinned := map[string]string{detectors.PinKindDescription: moved} // max: one entry
	cases := []struct {
		name      string
		f         toolFacts
		firstSeen map[string]string
		pins      map[string]string
		want      string
	}{
		{"nothing recorded as first seen", toolFacts{ownLastDescription: moved, ownSchemas: []string{newSchema}}, nil, nil, ""},
		{"as first seen", toolFacts{ownLastDescription: first, ownSchemas: []string{firstSchema}}, firstSeen, nil, ""},
		{"the description moved", toolFacts{ownLastDescription: moved, ownSchemas: []string{firstSchema}}, firstSeen, nil,
			"lookup:first:desc:" + moved[:8]},
		{"the schema moved", toolFacts{ownLastDescription: first, ownSchemas: []string{newSchema, firstSchema}}, firstSeen, nil,
			"lookup:first:def:" + newSchema},
		{"both moved: the description is reported", toolFacts{ownLastDescription: moved, ownSchemas: []string{newSchema}}, firstSeen, nil,
			"lookup:first:desc:" + moved[:8]},
		{"both moved, the description pinned: the schema is reported", toolFacts{ownLastDescription: moved, ownSchemas: []string{newSchema}},
			firstSeen, descriptionPinned, "lookup:first:def:" + newSchema},
		{"the run carried neither", toolFacts{}, firstSeen, nil, ""},
		{"an earlier version moved, the last is as first seen",
			toolFacts{ownLastDescription: first, ownDescriptions: []string{first, moved}, ownSchemas: []string{firstSchema, newSchema}}, firstSeen, nil, ""},
	}
	for _, c := range cases {
		got, fired := detectFirstSeenContractDrift("lookup", &c.f, c.firstSeen, c.pins)
		if got != c.want || fired != (c.want != "") {
			t.Errorf("%s: (%q, %v); want %q", c.name, got, fired, c.want)
		}
	}
}

// checkRequest is a request as a run's checks hold one, and the note
// that records a failed database call.
func checkRequest() (*http.Request, *runChecksNote) {
	note := &runChecksNote{}
	r := httptest.NewRequest(http.MethodPatch, "/executions/x", nil)
	return r.WithContext(context.WithValue(r.Context(), ctxKeyRunChecks, note)), note
}

// A tool's missing first-seen rows are written from its oldest calls.
// The tool is new for the run that holds its first call and wrote its
// row, and for no other.
func TestSavingAToolsFirstSeenRows(t *testing.T) {
	onToolChecksDatabases(t, func(t *testing.T, g *toolChecksRig) {
		ctx := context.Background()
		g.open("first")
		g.open("later")
		first, later := g.id("first"), g.id("later")
		text := detectors.DescriptionHash("first text")
		rows := func(tool string) map[string]string {
			t.Helper()
			got, err := g.base.GetToolFirstSeen(ctx, g.project, tool)
			if err != nil {
				t.Fatal(err)
			}
			return got
		}

		// Its first call is in another run: the rows are written, and
		// the tool is not new for this run.
		f := &toolFacts{firstRun: first, firstDescription: text, firstDescriptionRun: first, firstSchema: "1111", firstSchemaRun: later}
		if complete, isNew := g.h.recordToolFirstSeen(ctx, g.project, later, "lookup", nil, f); complete || isNew {
			t.Errorf("a tool first called in another run: complete %v, new %v; want neither", complete, isNew)
		}
		want := map[string]string{ // max: three entries
			store.ToolFirstSeenKindTool: "", store.ToolFirstSeenKindDescription: text, store.ToolFirstSeenKindDefinition: "1111"}
		if got := rows("lookup"); !reflect.DeepEqual(got, want) {
			t.Errorf("the rows written = %v; want %v", got, want)
		}
		// Every row is there: nothing is written, and the rows another
		// run wrote stay as they are.
		other := &toolFacts{firstRun: later, firstDescription: detectors.DescriptionHash("other text"), firstDescriptionRun: later}
		if complete, isNew := g.h.recordToolFirstSeen(ctx, g.project, later, "lookup", rows("lookup"), other); !complete || isNew {
			t.Errorf("a tool with all its rows: complete %v, new %v; want complete and not new", complete, isNew)
		}
		if complete, isNew := g.h.recordToolFirstSeen(ctx, g.project, later, "lookup", nil, other); complete || isNew {
			t.Errorf("a tool whose rows another run wrote first: complete %v, new %v; want neither", complete, isNew)
		}
		if got := rows("lookup"); !reflect.DeepEqual(got, want) {
			t.Errorf("rows already written were replaced: %v; want %v", got, want)
		}

		// Its first call is in this run: the tool is new, once. It
		// carried no description and no schema, so only its own row is
		// written.
		if complete, isNew := g.h.recordToolFirstSeen(ctx, g.project, first, "search", nil, &toolFacts{firstRun: first}); complete || !isNew {
			t.Errorf("a tool first called in this run: complete %v, new %v; want new", complete, isNew)
		}
		if _, isNew := g.h.recordToolFirstSeen(ctx, g.project, first, "search", nil, &toolFacts{firstRun: first}); isNew {
			t.Error("the tool was new a second time")
		}
		if got, want := rows("search"), map[string]string{store.ToolFirstSeenKindTool: ""}; !reflect.DeepEqual(got, want) { // max: one entry
			t.Errorf("the rows of a tool that carried nothing = %v; want %v", got, want)
		}
		// With nothing known of its calls, the run that asks is taken
		// for the one that holds its first call.
		if _, isNew := g.h.recordToolFirstSeen(ctx, g.project, later, "sum", nil, nil); !isNew {
			t.Error("a tool with no known calls was not new for the run that asked")
		}

		// A save that fails is noted, and the tool is not new.
		g.fail(failRecord)
		note := &runChecksNote{}
		noted := context.WithValue(ctx, ctxKeyRunChecks, note)
		if _, isNew := g.h.recordToolFirstSeen(noted, g.project, first, "rare", nil, &toolFacts{firstRun: first}); isNew || !note.failed.Load() {
			t.Errorf("a failed save: new %v, noted %v; want not new and noted", isNew, note.failed.Load())
		}
	})
}

// A finding of the tool checks is saved for the run and its webhook
// sent; a save that fails is noted, so the run is left not checked.
func TestRaisingAToolFindingSavesItForTheRun(t *testing.T) {
	onToolChecksDatabases(t, func(t *testing.T, g *toolChecksRig) {
		g.open("x")
		r, note := checkRequest()
		g.h.raiseToolFinding(r, g.id("x"), g.project, "lookup:pin:desc:0a0a0a0a", "tool-contract-pin")
		g.h.raiseToolFinding(r, g.id("x"), g.project, "lookup:pin:desc:0b0b0b0b", "tool-contract-pin")
		g.h.DrainDispatches()
		g.wantFindings("x", "lookup:pin:desc:0a0a0a0a", "lookup:pin:desc:0b0b0b0b")
		g.mu.Lock()
		sent := len(g.delivered)
		g.mu.Unlock()
		if sent != 2 || note.failed.Load() {
			t.Errorf("two findings sent %d webhooks, a failure noted: %v; want 2 and none", sent, note.failed.Load())
		}

		g.fail(failGrouping)
		g.h.raiseToolFinding(r, g.id("x"), g.project, "lookup:pin:desc:0c0c0c0c", "tool-contract-pin")
		g.h.DrainDispatches()
		g.wantFindings("x", "lookup:pin:desc:0a0a0a0a", "lookup:pin:desc:0b0b0b0b")
		if !note.failed.Load() {
			t.Error("a finding that could not be saved was not noted: the run would be marked as checked")
		}
	})
}

// A ranked shape change is recorded as a system event with its kind.
func TestNotingAShapeChangeRecordsItsKind(t *testing.T) {
	onToolChecksDatabases(t, func(t *testing.T, g *toolChecksRig) {
		g.open("x")
		r, _ := checkRequest()
		g.h.noteShapeChange(r, g.project, g.id("x"), "lookup", shapeDrift{
			signature: "lookup:dbefa976:breaking", kind: detectors.ShapeBreaking, reasons: []string{"n: number -> string"}})
		g.log.mu.Lock()
		ranked := append([]string(nil), g.log.ranked...)
		g.log.mu.Unlock()
		if want := []string{"lookup: breaking"}; !reflect.DeepEqual(ranked, want) {
			t.Errorf("ranked shape changes recorded = %v; want %v", ranked, want)
		}
	})
}
