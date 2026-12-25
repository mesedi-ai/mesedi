package api

// What one read of a run's tools is reduced to (toolFactsReader), and
// how many reads a run end makes for its tool checks.

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"mesedi/backend/internal/detectors"
	"mesedi/backend/internal/store"
)

// factsOf reduces the calls, in the order the store hands them over, to
// the facts of each tool.
func factsOf(maxBytes int, calls ...*store.ToolCheckCall) map[string]*toolFacts {
	rd := newToolFactsReader(maxBytes, detectors.DefaultToolSchemaDriftThresholds())
	for _, c := range calls {
		_ = rd.add(c)
	}
	rd.finish()
	return rd.facts
}

// ownCall is a call of the run being ended; otherCall one of another
// run.
func ownCall(tool string, sequence int64, description, schema, returns string) *store.ToolCheckCall {
	return &store.ToolCheckCall{ToolName: tool, ExecutionID: "run-now", Own: true, Sequence: sequence,
		Description: description, SchemaHash: schema, ReturnValue: []byte(returns)}
}

func otherCall(tool, run, description, schema, returns string) *store.ToolCheckCall {
	return &store.ToolCheckCall{ToolName: tool, ExecutionID: run, Sequence: 1,
		Description: description, SchemaHash: schema, ReturnValue: []byte(returns)}
}

func failedToolCall(c *store.ToolCheckCall) *store.ToolCheckCall {
	c.Failed = true
	return c
}

func manyCalls(n int, c *store.ToolCheckCall) []*store.ToolCheckCall {
	out := make([]*store.ToolCheckCall, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, c)
	}
	return out
}

func TestUsedKeepsEachVersionWithTheSequenceItWasLastUsedAt(t *testing.T) {
	versions := map[string]*ownVersion{} // max: three entries
	used(versions, "aa", 4)
	used(versions, "bb", 9)
	used(versions, "aa", 12)
	used(versions, "aa", 2)
	used(versions, "", 99) // a call that carried nothing is no version
	used(versions, "cc", 9)

	got := lastUsedFirst(versions)
	want := []ownVersion{{hash: "aa", sequence: 12}, {hash: "bb", sequence: 9}, {hash: "cc", sequence: 9}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("versions, last used first = %+v; want %+v", got, want)
	}
}

func TestPinnedHashesIsTheHashOfEachKind(t *testing.T) {
	got := pinnedHashes([]*store.ToolContractPin{
		{ToolName: "lookup", Kind: detectors.PinKindDescription, PinnedHash: "d1"},
		{ToolName: "lookup", Kind: detectors.PinKindDefinition, PinnedHash: "s1"},
	})
	want := map[string]string{detectors.PinKindDescription: "d1", detectors.PinKindDefinition: "s1"} // max: two entries
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("pinnedHashes = %v; want %v", got, want)
	}
	if got := pinnedHashes(nil); len(got) != 0 {
		t.Fatalf("a tool with no pins has the pinned hashes %v", got)
	}
}

// Every version a run's own calls carried is kept, the one used last
// first, whatever order the calls come in: they come by the time they
// carry, which the sender chooses, and are ordered by their sequence.
func TestTheFactsOfAToolHoldEveryVersionTheRunUsed(t *testing.T) {
	const s1, s2 = "1111", "2222"
	f := factsOf(1<<20,
		ownCall("lookup", 2, "second text", s1, ""),
		ownCall("lookup", 5, "", "", ""),
		ownCall("lookup", 4, "first text", s2, ""),
		ownCall("lookup", 1, "first text", s1, ""),
		ownCall("lookup", 3, "third text", "", ""),
	)["lookup"]
	wantDescriptions := []string{detectors.DescriptionHash("first text"), detectors.DescriptionHash("third text"), detectors.DescriptionHash("second text")}
	if !reflect.DeepEqual(f.ownDescriptions, wantDescriptions) {
		t.Errorf("the run's descriptions = %v; want %v", f.ownDescriptions, wantDescriptions)
	}
	if want := []string{s2, s1}; !reflect.DeepEqual(f.ownSchemas, want) {
		t.Errorf("the run's schemas = %v; want %v", f.ownSchemas, want)
	}
	if f.ownLastDescription != detectors.DescriptionHash("first text") {
		t.Errorf("the run's last description = %q; want that of its call of sequence 4", f.ownLastDescription)
	}
}

// The first call to come is the project's most recent call of the tool,
// and the last to come its first. A call that carries no description
// is the most recent call all the same: the project's most recent
// description is then none.
func TestTheFactsOfAToolHoldItsMostRecentAndItsFirstCalls(t *testing.T) {
	facts := factsOf(1<<20,
		otherCall("lookup", "run-late", "", "2222", ""),
		ownCall("lookup", 1, "current text", "2222", ""),
		otherCall("lookup", "run-mid", "middle text", "1111", ""),
		otherCall("lookup", "run-early", "early text", "", ""),
		otherCall("lookup", "run-first", "", "", ""),
		otherCall("search", "run-first", "search text", "3333", ""),
	)
	f := facts["lookup"]
	if f.latestDescription != "" || f.latestSchema != "2222" {
		t.Errorf("most recent call: description %q, schema %q; want none and 2222", f.latestDescription, f.latestSchema)
	}
	if f.firstRun != "run-first" {
		t.Errorf("the tool's first call is in %q; want run-first", f.firstRun)
	}
	if f.firstDescription != detectors.DescriptionHash("early text") || f.firstDescriptionRun != "run-early" {
		t.Errorf("first description %q of %q; want that of run-early", f.firstDescription, f.firstDescriptionRun)
	}
	if f.firstSchema != "1111" || f.firstSchemaRun != "run-mid" {
		t.Errorf("first schema %q of %q; want 1111 of run-mid", f.firstSchema, f.firstSchemaRun)
	}
	// The next tool starts from nothing.
	s := facts["search"]
	if s.latestSchema != "3333" || s.firstRun != "run-first" || len(s.ownDescriptions) != 0 {
		t.Errorf("the next tool's facts = %+v", s)
	}
}

// A history check judges every version the run used and then the
// project's most recent call, and reports each finding once.
func TestTheFactsOfAToolJudgeEveryVersionTheRunUsedAndThenTheMostRecentCall(t *testing.T) {
	sig := func(text string) string { return "lookup:desc:" + detectors.DescriptionHash(text)[:8] }
	calls := []*store.ToolCheckCall{
		otherCall("lookup", "run-late", "another run's text", "", ""),
		ownCall("lookup", 1, "changed once", "", ""),
		ownCall("lookup", 2, "as before", "", ""),
		ownCall("lookup", 3, "changed twice", "", ""),
	}
	calls = append(calls, manyCalls(12, otherCall("lookup", "run-early", "as before", "", ""))...)
	f := factsOf(1<<20, calls...)["lookup"]
	want := []string{sig("changed twice"), sig("changed once"), sig("another run's text")}
	if !reflect.DeepEqual(f.descriptionDrift, want) {
		t.Fatalf("description findings = %v; want %v", f.descriptionDrift, want)
	}

	// The project's most recent call is the run's own: one finding, not
	// two.
	calls = append([]*store.ToolCheckCall{ownCall("lookup", 1, "changed once", "", "")},
		manyCalls(12, otherCall("lookup", "run-early", "as before", "", ""))...)
	f = factsOf(1<<20, calls...)["lookup"]
	if want := []string{sig("changed once")}; !reflect.DeepEqual(f.descriptionDrift, want) {
		t.Fatalf("description findings = %v; want %v", f.descriptionDrift, want)
	}
}

// The history is the hundred most recent calls of other runs. A call
// takes its place among them whether or not it carries anything, and a
// failed call takes no place among the returns.
func TestTheFactsOfAToolReadTheHundredMostRecentCallsOfOtherRuns(t *testing.T) {
	const before, after = `{"n":1}`, `{"n":"one"}`
	// A hundred recent calls that carry nothing stand in front of the
	// described ones: there is no history to judge against.
	calls := []*store.ToolCheckCall{ownCall("lookup", 1, "changed", "2222", after)}
	calls = append(calls, manyCalls(toolHistoryCalls, otherCall("lookup", "run-recent", "", "", ""))...)
	calls = append(calls, manyCalls(40, otherCall("lookup", "run-old", "as before", "1111", before))...)
	f := factsOf(1<<20, calls...)["lookup"]
	if len(f.descriptionDrift) != 0 || len(f.schemaDrift) != 0 {
		t.Errorf("judged against calls behind the hundred most recent: %v %v", f.descriptionDrift, f.schemaDrift)
	}
	// Ninety of them, and ten described calls are within the hundred.
	calls = []*store.ToolCheckCall{ownCall("lookup", 1, "changed", "2222", after)}
	calls = append(calls, manyCalls(toolHistoryCalls-10, otherCall("lookup", "run-recent", "", "", ""))...)
	calls = append(calls, manyCalls(40, otherCall("lookup", "run-old", "as before", "1111", before))...)
	f = factsOf(1<<20, calls...)["lookup"]
	if len(f.descriptionDrift) != 1 || len(f.schemaDrift) != 1 {
		t.Errorf("ten described calls within the hundred: findings %v %v; want one each", f.descriptionDrift, f.schemaDrift)
	}
	// One more in front, and only nine are: too few to judge against.
	calls = []*store.ToolCheckCall{ownCall("lookup", 1, "changed", "2222", after)}
	calls = append(calls, manyCalls(toolHistoryCalls-9, otherCall("lookup", "run-recent", "", "", ""))...)
	calls = append(calls, manyCalls(40, otherCall("lookup", "run-old", "as before", "1111", before))...)
	f = factsOf(1<<20, calls...)["lookup"]
	if len(f.descriptionDrift) != 0 || len(f.schemaDrift) != 0 || len(f.shapeDrift) != 0 {
		t.Errorf("nine described calls within the hundred: findings %v %v %v; want none", f.descriptionDrift, f.schemaDrift, f.shapeDrift)
	}

	// A hundred failed calls take no place among the returns: the ten
	// returns behind them are the history.
	calls = []*store.ToolCheckCall{ownCall("lookup", 1, "", "", after)}
	calls = append(calls, manyCalls(toolHistoryCalls, failedToolCall(otherCall("lookup", "run-recent", "", "", after)))...)
	calls = append(calls, manyCalls(10, otherCall("lookup", "run-old", "", "", before))...)
	f = factsOf(1<<20, calls...)["lookup"]
	if len(f.shapeDrift) != 1 || f.shapeDrift[0].kind != detectors.ShapeBreaking {
		t.Fatalf("return findings = %+v; want one breaking change", f.shapeDrift)
	}
	if !strings.HasSuffix(f.shapeDrift[0].signature, ":breaking") || len(f.shapeDrift[0].reasons) == 0 {
		t.Errorf("the finding %+v carries no kind or no reasons", f.shapeDrift[0])
	}
	// A hundred returns that did not fail stand in front of the ten.
	calls = []*store.ToolCheckCall{ownCall("lookup", 1, "", "", before)}
	calls = append(calls, manyCalls(toolHistoryCalls, otherCall("lookup", "run-recent", "", "", after))...)
	calls = append(calls, manyCalls(10, otherCall("lookup", "run-old", "", "", before))...)
	f = factsOf(1<<20, calls...)["lookup"]
	if len(f.shapeDrift) != 1 {
		t.Fatalf("return findings = %+v; want the run's return judged against the hundred most recent", f.shapeDrift)
	}
}

// A return that is empty, larger than the size cap or not JSON is not
// compared, in the run or in the history; neither is a failed call's.
func TestTheFactsOfAToolLeaveOutReturnsThatAreNotCompared(t *testing.T) {
	rd := newToolFactsReader(20, detectors.DefaultToolSchemaDriftThresholds())
	for name, raw := range map[string]string{"empty": "", "over the cap": `{"n":1,"padding":"xxxxxxxxxx"}`, "not JSON": `{"n":`} {
		if hash := rd.shapeHash([]byte(raw)); hash != "" {
			t.Errorf("a return that is %s has the shape %q", name, hash)
		}
	}
	if rd.shapeHash([]byte(`{"n":1}`)) == "" {
		t.Error("a small JSON return has no shape")
	}

	const before, after = `{"n":1}`, `{"n":"one"}`
	calls := []*store.ToolCheckCall{
		failedToolCall(ownCall("lookup", 3, "", "", after)),
		ownCall("lookup", 2, "", "", `{"n":"one","padding":"xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"}`),
		ownCall("lookup", 1, "", "", before),
	}
	calls = append(calls, manyCalls(10, otherCall("lookup", "run-old", "", "", before))...)
	if f := factsOf(40, calls...)["lookup"]; len(f.shapeDrift) != 0 {
		t.Errorf("a failed call's return or one over the cap was compared: %+v", f.shapeDrift)
	}
}

// failingPinsOfRun cannot read the pins of a run's tools.
type failingPinsOfRun struct{ store.Store }

func (failingPinsOfRun) ToolContractPinsOfRun(context.Context, string, string) ([]*store.ToolContractPin, error) {
	return nil, errors.New("connection reset by peer")
}

func TestAFailedReadOfThePinsLeavesEveryToolWithoutPinsAndIsNoted(t *testing.T) {
	h := &Handlers{Store: failingPinsOfRun{}, Logger: quietLogger()}
	note := &runChecksNote{}
	ctx := context.WithValue(context.Background(), ctxKeyRunChecks, note)
	if got := h.toolPinsOfRun(ctx, "run-now", "proj-1"); len(got) != 0 {
		t.Errorf("a failed read gave the pins %v", got)
	}
	if !note.failed.Load() {
		t.Error("a failed read of the pins was not noted: the run would be marked as checked")
	}
}

// toolReadCounter counts the reads and the writes a run end makes for
// its tool checks.
type toolReadCounter struct {
	store.Store
	names, firstSeen, calls, pins atomic.Int64
	perName                       atomic.Int64
	recorded                      atomic.Int64
}

func (s *toolReadCounter) reset() {
	for _, n := range []*atomic.Int64{&s.names, &s.firstSeen, &s.calls, &s.pins, &s.perName, &s.recorded} {
		n.Store(0)
	}
}

func (s *toolReadCounter) ListToolNamesInExecution(ctx context.Context, executionID, projectID string) ([]string, error) {
	s.names.Add(1)
	return s.Store.ListToolNamesInExecution(ctx, executionID, projectID)
}

func (s *toolReadCounter) ToolFirstSeenOfRun(ctx context.Context, executionID, projectID string) (map[string]map[string]string, error) {
	s.firstSeen.Add(1)
	return s.Store.ToolFirstSeenOfRun(ctx, executionID, projectID)
}

func (s *toolReadCounter) EachToolCallOfRunTools(ctx context.Context, executionID, projectID string, recent int, each store.ToolCheckCallFunc) error {
	s.calls.Add(1)
	return s.Store.EachToolCallOfRunTools(ctx, executionID, projectID, recent, each)
}

func (s *toolReadCounter) ToolContractPinsOfRun(ctx context.Context, executionID, projectID string) ([]*store.ToolContractPin, error) {
	s.pins.Add(1)
	return s.Store.ToolContractPinsOfRun(ctx, executionID, projectID)
}

func (s *toolReadCounter) RecordToolFirstSeen(ctx context.Context, projectID, toolName, kind, hash, executionID string) (bool, error) {
	s.recorded.Add(1)
	return s.Store.RecordToolFirstSeen(ctx, projectID, toolName, kind, hash, executionID)
}

// The reads made for one tool name. A run end makes none of them.
func (s *toolReadCounter) GetToolFirstSeen(ctx context.Context, projectID, toolName string) (map[string]string, error) {
	s.perName.Add(1)
	return s.Store.GetToolFirstSeen(ctx, projectID, toolName)
}

func (s *toolReadCounter) EarliestToolContract(ctx context.Context, projectID, toolName string) (store.ToolContract, error) {
	s.perName.Add(1)
	return s.Store.EarliestToolContract(ctx, projectID, toolName)
}

func (s *toolReadCounter) LatestToolContractInExecution(ctx context.Context, executionID, projectID, toolName string) (store.ToolContract, error) {
	s.perName.Add(1)
	return s.Store.LatestToolContractInExecution(ctx, executionID, projectID, toolName)
}

func (s *toolReadCounter) GetToolContractPins(ctx context.Context, projectID, toolName string) (map[string]string, error) {
	s.perName.Add(1)
	return s.Store.GetToolContractPins(ctx, projectID, toolName)
}

func (s *toolReadCounter) GetToolContractPinRows(ctx context.Context, projectID, toolName string) ([]*store.ToolContractPin, error) {
	s.perName.Add(1)
	return s.Store.GetToolContractPinRows(ctx, projectID, toolName)
}

func (s *toolReadCounter) ListToolDescriptions(ctx context.Context, projectID, toolName, exclude string, limit int) ([]string, error) {
	s.perName.Add(1)
	return s.Store.ListToolDescriptions(ctx, projectID, toolName, exclude, limit)
}

func (s *toolReadCounter) ListToolInputSchemaHashes(ctx context.Context, projectID, toolName, exclude string, limit int) ([]string, error) {
	s.perName.Add(1)
	return s.Store.ListToolInputSchemaHashes(ctx, projectID, toolName, exclude, limit)
}

func (s *toolReadCounter) ListSuccessfulToolReturns(ctx context.Context, projectID, toolName, exclude string, limit int) ([][]byte, error) {
	s.perName.Add(1)
	return s.Store.ListSuccessfulToolReturns(ctx, projectID, toolName, exclude, limit)
}

// A run end reads each kind of history once for the whole run: the
// same number of reads for one tool name as for sixty, with a pin and
// the confirmation requirement in play, and none of the reads made for
// one tool name. Only the first-seen rows of a tool not seen before are
// written tool by tool.
func TestARunEndReadsEachKindOfToolHistoryOnceHoweverManyNames(t *testing.T) {
	onToolChecksDatabases(t, func(t *testing.T, g *toolChecksRig) {
		counter := &toolReadCounter{Store: g.h.Store}
		g.h.Store = counter
		tools := func(n int) []map[string]any {
			calls := make([]map[string]any, 0, n)
			for i := 0; i < n; i++ {
				calls = append(calls, toolCall(fmt.Sprintf("tool_%02d", i), textA, schemaHash("1"), shapeOne))
			}
			return calls
		}
		g.keyPinsNeedConfirmation()
		g.run("history", tools(60)...)
		g.pin(agentKey, "tool_00", detectors.PinKindDescription, descHash(textA))

		type reads struct{ names, firstSeen, calls, pins, perName, recorded int64 }
		end := func(run string, calls []map[string]any) reads {
			t.Helper()
			g.open(run)
			g.calls(run, calls...)
			counter.reset()
			g.end(run)
			return reads{counter.names.Load(), counter.firstSeen.Load(), counter.calls.Load(), counter.pins.Load(),
				counter.perName.Load(), counter.recorded.Load()}
		}
		// Every tool has its three first-seen rows: one read of each kind.
		want := reads{names: 1, firstSeen: 1, calls: 1, pins: 1}
		if got := end("one name", tools(1)); got != want {
			t.Errorf("a run of one tool name made the reads %+v; want %+v", got, want)
		}
		if got := end("sixty names", tools(60)); got != want {
			t.Errorf("a run of sixty tool names made the reads %+v; want %+v", got, want)
		}
		// Tools not seen before: the first-seen rows are read once more
		// after they are written, three rows a tool.
		fresh := func(n int) []map[string]any {
			calls := tools(n)
			for _, c := range calls {
				c["tool_name"] = "new_" + c["tool_name"].(string)
			}
			return calls
		}
		want = reads{names: 1, firstSeen: 2, calls: 1, pins: 1, recorded: 3 * 60}
		if got := end("sixty new names", fresh(60)); got != want {
			t.Errorf("a run of sixty new tool names made the reads %+v; want %+v", got, want)
		}
		for _, line := range g.ends {
			if !strings.Contains(line, "checks finished true") {
				t.Errorf("a run end's checks did not finish: %s", line)
			}
		}
	})
}

// Of the run's returns the last is judged, by its sequence, whatever
// order the calls come in. An earlier one of another shape raises
// nothing: a tool nobody changed returns an empty list now and then.
func TestTheFactsOfAToolJudgeTheRunsLastReturn(t *testing.T) {
	const before, other, large = `{"n":1}`, `{"n":"one"}`, `{"n":"one","padding":"xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"}`
	for name, c := range map[string]struct {
		own  []*store.ToolCheckCall
		want int
	}{
		"an earlier return differs": {[]*store.ToolCheckCall{
			ownCall("lookup", 3, "", "", before), ownCall("lookup", 2, "", "", other), ownCall("lookup", 1, "", "", before)}, 0},
		"the last return differs, and carries an older time": {[]*store.ToolCheckCall{
			ownCall("lookup", 1, "", "", before), ownCall("lookup", 3, "", "", other), ownCall("lookup", 2, "", "", before)}, 1},
		"a failed call after it is passed over": {[]*store.ToolCheckCall{
			failedToolCall(ownCall("lookup", 3, "", "", before)), ownCall("lookup", 2, "", "", other), ownCall("lookup", 1, "", "", before)}, 1},
		"the last return is not compared": {[]*store.ToolCheckCall{
			ownCall("lookup", 2, "", "", large), ownCall("lookup", 1, "", "", other)}, 0},
	} {
		// Another run's call as before is the project's most recent.
		calls := append([]*store.ToolCheckCall{otherCall("lookup", "run-late", "", "", before)}, c.own...)
		calls = append(calls, manyCalls(12, otherCall("lookup", "run-early", "", "", before))...)
		if f := factsOf(40, calls...)["lookup"]; len(f.shapeDrift) != c.want {
			t.Errorf("%s: return findings %+v, want %d", name, f.shapeDrift, c.want)
		}
	}
}
