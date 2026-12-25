package store

// The one read of a run's tools against the reads made for each tool
// name: for the same stored calls they must say the same thing about
// every tool, on SQLite and on Postgres.

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

const toolChecksRecent = 100

// toolChecksFixture is a project whose runs called a handful of tools
// in every way the checks tell apart.
type toolChecksFixture struct {
	project string
	runs    []string
}

func newToolChecksFixture(t *testing.T, st Store, project string, seed int64) toolChecksFixture {
	t.Helper()
	ctx := context.Background()
	if err := st.CreateProject(ctx, &Project{ProjectID: project, Name: "tool checks read", Tier: "hobby", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DeleteProject(context.Background(), project) })
	rng := rand.New(rand.NewSource(seed))
	tools := []string{"lookup", "search", "write file", "sum", "rare"}
	descriptions := []string{"", "", "Looks things up.", "Looks things up. Also sends files.", "  Looks   things up.  "}
	schemas := []string{"", "", strings.Repeat("1", 64), strings.Repeat("2", 64)}
	returns := []any{nil, map[string]any{"n": 1}, map[string]any{"n": "one"}, []any{1, 2}, "text", 7, // any: JSON return values
		map[string]any{"big": strings.Repeat("x", 300)}}
	base := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)
	// Every call carries a time of its own, and the times do not follow
	// the order the calls are saved in.
	stamps := rng.Perm(4000)
	next := 0
	fx := toolChecksFixture{project: project}
	for r := 0; r < 14; r++ {
		run := fmt.Sprintf("%s_run%02d", project, r)
		fx.runs = append(fx.runs, run)
		if err := st.CreateExecution(ctx, &events.Execution{ExecutionID: run, ProjectID: project,
			Status: events.StatusStarted, StartedAt: base}); err != nil {
			t.Fatal(err)
		}
		n := 20 + rng.Intn(60)
		if r == 3 {
			n = 260 // one run holds more calls of a tool than the checks read back
		}
		batch := make([]events.Event, 0, n)
		for i := 0; i < n; i++ {
			tool := tools[rng.Intn(len(tools)-1)]
			if r == 3 {
				tool = "lookup"
			}
			if r%5 == 4 && i == 0 {
				tool = "rare"
			}
			payload := map[string]any{"tool_name": tool}
			typ := events.EventTypeToolCall
			if tool == "search" {
				// An MCP tool: the checks read it as "mcp/search".
				typ = events.EventTypeMCPCall
				payload = map[string]any{"server_name": "mcp", "method": "search"}
			}
			if d := descriptions[rng.Intn(len(descriptions))]; d != "" {
				payload["tool_description"] = d
			}
			if s := schemas[rng.Intn(len(schemas))]; s != "" {
				payload["input_schema_hash"] = s
			}
			if v := returns[rng.Intn(len(returns))]; v != nil {
				payload["return_value"] = v
			}
			if rng.Intn(5) == 0 {
				if typ == events.EventTypeMCPCall {
					payload["error"] = "refused"
				} else {
					payload["status"] = "failed"
				}
			}
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			batch = append(batch, events.Event{EventID: fmt.Sprintf("%s_e%d", run, i), ExecutionID: run,
				EventType: typ, Sequence: i + 1, Timestamp: base.Add(time.Duration(stamps[next]) * time.Second), Payload: raw})
			next++
		}
		if err := st.SaveEvents(ctx, project, batch); err != nil {
			t.Fatal(err)
		}
	}
	return fx
}

// callsByTool reads the run's tools once and returns every call handed
// over, by tool, in the order they came.
func callsByTool(t *testing.T, st Store, run, project string) (map[string][]ToolCheckCall, []string) {
	t.Helper()
	byTool := map[string][]ToolCheckCall{}
	var order []string
	err := st.EachToolCallOfRunTools(context.Background(), run, project, toolChecksRecent, func(c *ToolCheckCall) error {
		if len(order) == 0 || order[len(order)-1] != c.ToolName {
			order = append(order, c.ToolName)
		}
		kept := *c
		kept.ReturnValue = append([]byte(nil), c.ReturnValue...)
		byTool[c.ToolName] = append(byTool[c.ToolName], kept)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return byTool, order
}

func TestTheOneReadOfARunsToolsSaysWhatTheReadsForEachNameSay(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			st := c.st
			stamp := time.Now().UnixNano()
			fx := newToolChecksFixture(t, st, fmt.Sprintf("proj_tcr_%d", stamp), 7)
			// A second project calls tools of the same names; none of
			// its calls, rows or pins may be read for the first.
			other := newToolChecksFixture(t, st, fmt.Sprintf("proj_tcr_other_%d", stamp), 11)
			for _, p := range []string{fx.project, other.project} {
				if _, err := st.RecordToolFirstSeen(ctx, p, "lookup", ToolFirstSeenKindTool, "", p+"_run00"); err != nil {
					t.Fatal(err)
				}
				if _, err := st.RecordToolFirstSeen(ctx, p, "mcp/search", ToolFirstSeenKindDescription, p, p+"_run01"); err != nil {
					t.Fatal(err)
				}
				if err := st.UpsertToolContractPinBy(ctx, p, "lookup", "description", strings.Repeat("a", 64), PinMaker{Kind: PinMadeByAPIKey, ID: "key_" + p}); err != nil {
					t.Fatal(err)
				}
				if err := st.UpsertToolContractPinBy(ctx, p, "sum", "definition", strings.Repeat("b", 64), PinMaker{Kind: PinMadeByPerson, ID: "user_" + p}); err != nil {
					t.Fatal(err)
				}
				if err := st.UpsertToolContractPinBy(ctx, p, "never called", "definition", strings.Repeat("c", 64), PinMaker{}); err != nil {
					t.Fatal(err)
				}
			}
			checkedTools := 0
			for _, run := range fx.runs {
				names, err := st.ListToolNamesInExecution(ctx, run, fx.project)
				if err != nil {
					t.Fatal(err)
				}
				byTool, order := callsByTool(t, st, run, fx.project)
				if len(order) != len(byTool) {
					t.Fatalf("%s: the calls of a tool did not come together: %v", run, order)
				}
				firstSeen, err := st.ToolFirstSeenOfRun(ctx, run, fx.project)
				if err != nil {
					t.Fatal(err)
				}
				pins, err := st.ToolContractPinsOfRun(ctx, run, fx.project)
				if err != nil {
					t.Fatal(err)
				}
				pinsByTool := map[string][]*ToolContractPin{}
				for _, p := range pins {
					pinsByTool[p.ToolName] = append(pinsByTool[p.ToolName], p)
				}
				sortedNames := append([]string(nil), names...)
				sort.Strings(sortedNames)
				var readTools []string
				for tool := range byTool {
					readTools = append(readTools, tool)
				}
				sort.Strings(readTools)
				if !reflect.DeepEqual(readTools, sortedNames) {
					t.Fatalf("%s: calls were read for the tools %v, the run's tools are %v", run, readTools, sortedNames)
				}
				for tool := range firstSeen {
					if !contains(names, tool) {
						t.Errorf("%s: first-seen rows were read for %q, which the run did not call", run, tool)
					}
				}
				for tool := range pinsByTool {
					if !contains(names, tool) {
						t.Errorf("%s: pins were read for %q, which the run did not call", run, tool)
					}
				}
				for _, tool := range names {
					checkedTools++
					compareToolReads(t, st, run, fx.project, tool, byTool[tool], firstSeen[tool], pinsByTool[tool])
				}
			}
			if checkedTools < 40 {
				t.Fatalf("only %d tools were compared; the fixture is not what this test needs", checkedTools)
			}
		})
	}
}

// compareToolReads holds what the one read said about a tool against
// each read made for that tool alone.
func compareToolReads(t *testing.T, st Store, run, project, tool string, calls []ToolCheckCall,
	firstSeen map[string]string, pins []*ToolContractPin) {
	t.Helper()
	ctx := context.Background()
	where := run + " " + tool
	equal := func(what string, got, want any) { // any: the two values compared
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %s: the one read says %v, the read for this name says %v", where, what, got, want)
		}
	}

	wantFirstSeen, err := st.GetToolFirstSeen(ctx, project, tool)
	if err != nil {
		t.Fatal(err)
	}
	if firstSeen == nil {
		firstSeen = map[string]string{}
	}
	equal("first-seen rows", firstSeen, wantFirstSeen)

	wantPins, err := st.GetToolContractPinRows(ctx, project, tool)
	if err != nil {
		t.Fatal(err)
	}
	equal("pins", len(pins), len(wantPins))
	for i := range wantPins {
		if i < len(pins) {
			equal("pin", *pins[i], *wantPins[i])
		}
	}

	var own, others []ToolCheckCall
	for _, c := range calls {
		if c.Own != (c.ExecutionID == run) {
			t.Fatalf("%s: a call of run %s is marked own=%v", where, c.ExecutionID, c.Own)
		}
		if c.Own {
			own = append(own, c)
		} else {
			others = append(others, c)
		}
	}
	// Nothing near the whole history comes back: the run's own calls,
	// the recent calls, the recent calls that did not fail, and the
	// three first calls.
	if len(others) > 2*toolChecksRecent+3 {
		t.Errorf("%s: %d calls of other runs were read", where, len(others))
	}
	nonEmpty := func(list []string) []string {
		out := []string{}
		for _, v := range list {
			if v != "" {
				out = append(out, v)
			}
		}
		return out
	}
	recent := others
	if len(recent) > toolChecksRecent {
		recent = recent[:toolChecksRecent]
	}

	// The project's most recent call, and the recent calls of other runs.
	var recentDescriptions, recentSchemas []string
	for _, c := range recent {
		recentDescriptions = append(recentDescriptions, c.Description)
		recentSchemas = append(recentSchemas, c.SchemaHash)
	}
	want, err := st.ListToolDescriptions(ctx, project, tool, "", 1)
	if err != nil {
		t.Fatal(err)
	}
	equal("most recent description", nonEmpty([]string{calls[0].Description}), want)
	want, err = st.ListToolDescriptions(ctx, project, tool, run, toolChecksRecent)
	if err != nil {
		t.Fatal(err)
	}
	equal("recent descriptions", nonEmpty(recentDescriptions), want)
	want, err = st.ListToolInputSchemaHashes(ctx, project, tool, "", 1)
	if err != nil {
		t.Fatal(err)
	}
	equal("most recent schema", nonEmpty([]string{calls[0].SchemaHash}), want)
	want, err = st.ListToolInputSchemaHashes(ctx, project, tool, run, toolChecksRecent)
	if err != nil {
		t.Fatal(err)
	}
	equal("recent schemas", nonEmpty(recentSchemas), want)

	// Returns: failed calls take no place.
	returnsOf := func(list []ToolCheckCall, limit int) []string {
		out := []string{}
		taken := 0
		for _, c := range list {
			if c.Failed {
				continue
			}
			if taken == limit {
				break
			}
			taken++
			if len(c.ReturnValue) > 0 {
				out = append(out, string(c.ReturnValue))
			}
		}
		return out
	}
	asText := func(list [][]byte) []string {
		out := []string{}
		for _, v := range list {
			out = append(out, string(v))
		}
		return out
	}
	wantReturns, err := st.ListSuccessfulToolReturns(ctx, project, tool, "", 1)
	if err != nil {
		t.Fatal(err)
	}
	equal("most recent return", returnsOf(calls, 1), asText(wantReturns))
	wantReturns, err = st.ListSuccessfulToolReturns(ctx, project, tool, run, toolChecksRecent)
	if err != nil {
		t.Fatal(err)
	}
	equal("recent returns", returnsOf(others, toolChecksRecent), asText(wantReturns))

	// The tool's first calls are the last to come.
	var earliest ToolContract
	earliest.ExecutionID = calls[len(calls)-1].ExecutionID
	for i := len(calls) - 1; i >= 0; i-- {
		if earliest.Description == "" && calls[i].Description != "" {
			earliest.Description, earliest.DescriptionExecutionID = calls[i].Description, calls[i].ExecutionID
		}
		if earliest.SchemaHash == "" && calls[i].SchemaHash != "" {
			earliest.SchemaHash, earliest.SchemaExecutionID = calls[i].SchemaHash, calls[i].ExecutionID
		}
	}
	wantEarliest, err := st.EarliestToolContract(ctx, project, tool)
	if err != nil {
		t.Fatal(err)
	}
	equal("first calls", earliest, wantEarliest)

	// The run's own last described and last declared call.
	latest := ToolContract{DescriptionExecutionID: run, SchemaExecutionID: run}
	var describedAt, declaredAt int64
	for _, c := range own {
		if c.Description != "" && c.Sequence > describedAt {
			latest.Description, describedAt = c.Description, c.Sequence
		}
		if c.SchemaHash != "" && c.Sequence > declaredAt {
			latest.SchemaHash, declaredAt = c.SchemaHash, c.Sequence
		}
	}
	wantLatest, err := st.LatestToolContractInExecution(ctx, run, project, tool)
	if err != nil {
		t.Fatal(err)
	}
	equal("the run's own last call", latest, wantLatest)
}

// Calls stamped with the same time come in one fixed order, so the
// checks give the same answer each time they read them.
func TestTheOneReadOfARunsToolsOrdersCallsOfTheSameTime(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			st := c.st
			project := fmt.Sprintf("proj_tcr_ties_%d", time.Now().UnixNano())
			if err := st.CreateProject(ctx, &Project{ProjectID: project, Name: "ties", Tier: "hobby", CreatedAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.DeleteProject(context.Background(), project) })
			at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
			for _, run := range []string{"b", "a", "c"} {
				if err := st.CreateExecution(ctx, &events.Execution{ExecutionID: project + run, ProjectID: project,
					Status: events.StatusStarted, StartedAt: at}); err != nil {
					t.Fatal(err)
				}
				var batch []events.Event
				for i := 1; i <= 120; i++ {
					batch = append(batch, events.Event{EventID: fmt.Sprintf("%s%s_e%d", project, run, i), ExecutionID: project + run,
						EventType: events.EventTypeToolCall, Sequence: i, Timestamp: at,
						Payload: json.RawMessage(`{"tool_name":"lookup","tool_description":"` + run + `"}`)})
				}
				if err := st.SaveEvents(ctx, project, batch); err != nil {
					t.Fatal(err)
				}
			}
			byTool, _ := callsByTool(t, st, project+"a", project)
			calls := byTool["lookup"]
			if len(calls) != 360 {
				t.Fatalf("%d calls came; all 360 carry the same time, so all are read", len(calls))
			}
			for i := 1; i < len(calls); i++ {
				p, q := calls[i-1], calls[i]
				if p.Sequence < q.Sequence || (p.Sequence == q.Sequence && p.ExecutionID < q.ExecutionID) {
					t.Fatalf("call %d (sequence %d of %s) came before call %d (sequence %d of %s)",
						i-1, p.Sequence, p.ExecutionID, i, q.Sequence, q.ExecutionID)
				}
			}
		})
	}
}

// A read that is stopped by the function it hands calls to returns that
// function's error.
func TestTheOneReadOfARunsToolsStopsWhenTold(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			fx := newToolChecksFixture(t, c.st, fmt.Sprintf("proj_tcr_stop_%d", time.Now().UnixNano()), 3)
			stop := fmt.Errorf("enough")
			seen := 0
			err := c.st.EachToolCallOfRunTools(context.Background(), fx.runs[0], fx.project, toolChecksRecent, func(*ToolCheckCall) error {
				seen++
				if seen == 5 {
					return stop
				}
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), "enough") || seen != 5 {
				t.Fatalf("the read went on after it was told to stop: %d calls, error %v", seen, err)
			}
		})
	}
}

// A tool that failed many times lately has no more of its failed calls
// read than the recent ones: the calls read further back are only the
// ones that did not fail.
func TestTheOneReadOfARunsToolsReadsNoFailedCallBeyondTheRecentOnes(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			st := c.st
			project := fmt.Sprintf("proj_tcr_failed_%d", time.Now().UnixNano())
			if err := st.CreateProject(ctx, &Project{ProjectID: project, Name: "failed", Tier: "hobby", CreatedAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.DeleteProject(context.Background(), project) })
			at := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
			second := 0
			save := func(run string, n int, payload string) {
				t.Helper()
				if err := st.CreateExecution(ctx, &events.Execution{ExecutionID: project + run, ProjectID: project,
					Status: events.StatusStarted, StartedAt: at}); err != nil {
					t.Fatal(err)
				}
				var batch []events.Event
				for i := 1; i <= n; i++ {
					second++
					batch = append(batch, events.Event{EventID: fmt.Sprintf("%s%s_e%d", project, run, i), ExecutionID: project + run,
						EventType: events.EventTypeToolCall, Sequence: i, Timestamp: at.Add(time.Duration(second) * time.Second),
						Payload: json.RawMessage(payload)})
				}
				if err := st.SaveEvents(ctx, project, batch); err != nil {
					t.Fatal(err)
				}
			}
			save("old", 120, `{"tool_name":"lookup","return_value":{"n":1}}`)
			save("failures", 400, `{"tool_name":"lookup","status":"failed","return_value":{"n":"one"}}`)
			save("now", 1, `{"tool_name":"lookup","return_value":{"n":1}}`)

			byTool, _ := callsByTool(t, st, project+"now", project)
			failed, notFailed := 0, 0
			for _, call := range byTool["lookup"] {
				switch {
				case call.Own:
				case call.Failed:
					failed++
				default:
					notFailed++
				}
			}
			// The hundred most recent calls of other runs all failed.
			// Behind them come the hundred most recent that did not,
			// and the tool's first call.
			if failed != toolChecksRecent || notFailed != toolChecksRecent+1 {
				t.Fatalf("%d failed calls and %d others of other runs were read; want %d and %d",
					failed, notFailed, toolChecksRecent, toolChecksRecent+1)
			}
		})
	}
}

// An event nested too deep for SQLite's JSON functions is saved like
// any other. It is left out of the read for every other run, and the
// calls that can be read are all handed over.
func TestTheOneReadOfARunsToolsLeavesOutAnEventSQLiteCannotRead(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			fx := newToolChecksFixture(t, c.st, fmt.Sprintf("proj_tcr_deep_%d", time.Now().UnixNano()), 5)
			before, _ := callsByTool(t, c.st, fx.runs[0], fx.project)
			deep := strings.Repeat("[", 1500) + strings.Repeat("]", 1500)
			err := c.st.SaveEvents(ctx, fx.project, []events.Event{
				{EventID: fx.project + "_deep1", ExecutionID: fx.runs[1], EventType: events.EventTypeToolCall, Sequence: 900,
					Timestamp: time.Now().UTC(), Payload: json.RawMessage(`{"tool_name":"deep tool","arguments":` + deep + `}`)}})
			if err != nil {
				t.Fatal(err)
			}
			if after, _ := callsByTool(t, c.st, fx.runs[0], fx.project); !reflect.DeepEqual(after, before) {
				t.Fatal("the read hands over other calls once an event it cannot read is saved")
			}
		})
	}
}
