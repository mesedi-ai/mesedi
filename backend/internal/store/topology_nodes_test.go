package store

// A parent link is kept as sent (migration 070), so links can loop. The
// run tree shows each run once, and the handoff check reads each run's
// handoffs once.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

func TestLinksThatLoopShowEachRunOnce(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			proj, run, now := refusalFixture(t, c.st)
			a, b, self := run+"-a", run+"-b", run+"-self"
			for _, e := range []*events.Execution{
				{ExecutionID: a, ProjectID: proj, ParentExecutionID: &b, Status: events.StatusStarted, StartedAt: now},
				{ExecutionID: b, ProjectID: proj, ParentExecutionID: &a, Status: events.StatusStarted, StartedAt: now.Add(time.Second)},
				{ExecutionID: self, ProjectID: proj, ParentExecutionID: &self, Status: events.StatusStarted, StartedAt: now},
			} {
				if err := c.st.CreateExecution(ctx, e); err != nil {
					t.Fatalf("%s: %v", e.ExecutionID, err)
				}
			}
			nodes, err := c.st.GetExecutionTopology(ctx, proj, a, 8)
			if err != nil {
				t.Fatal(err)
			}
			if len(nodes) != 2 || nodes[0].ExecutionID != b || nodes[0].Depth != -1 || nodes[1].ExecutionID != a || nodes[1].Depth != 0 {
				t.Fatalf("loop of two: %+v", nodes)
			}
			if nodes, err = c.st.GetExecutionTopology(ctx, proj, self, 8); err != nil || len(nodes) != 1 {
				t.Fatalf("run naming itself: %+v %v", nodes, err)
			}
			handoff := json.RawMessage(`{"from_agent":"x","to_agent":"y"}`)
			if err := c.st.SaveEvents(ctx, proj, []events.Event{{EventID: "evt-h-" + a, ExecutionID: b, EventType: events.EventTypeAgentHandoff, Sequence: 1, Timestamp: now, Payload: handoff}}); err != nil {
				t.Fatal(err)
			}
			edges, err := c.st.ListHandoffEdgesInTopology(ctx, a, proj, 8)
			if err != nil || len(edges) != 1 {
				t.Fatalf("handoffs read %d times, want once: %v", len(edges), err)
			}
		})
	}
}

// Each run is kept at the depth nearest the run asked about, an ancestor
// before a descendant at the same distance, ordered by depth then start.
func TestOneNodePerRunKeepsTheNearestDepth(t *testing.T) {
	t0 := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	in := []TopologyNode{
		{ExecutionID: "b", Depth: -3, StartedAt: t0}, {ExecutionID: "a", Depth: -2, StartedAt: t0},
		{ExecutionID: "b", Depth: 1, StartedAt: t0}, {ExecutionID: "a", Depth: 0, StartedAt: t0},
		{ExecutionID: "b", Depth: -1, StartedAt: t0}, {ExecutionID: "c", Depth: 1, StartedAt: t0.Add(-time.Second)},
	}
	got := oneNodePerRun(in)
	want := []struct {
		id    string
		depth int
	}{{"b", -1}, {"a", 0}, {"c", 1}}
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
	for i, w := range want {
		if got[i].ExecutionID != w.id || got[i].Depth != w.depth {
			t.Fatalf("node %d: %+v, want %s at %d", i, got[i], w.id, w.depth)
		}
	}
}

func TestHoldsNULEscapeFindsOnlyTheEscape(t *testing.T) {
	for in, want := range map[string]bool{
		`{"a":"\u0000"}`:    true,
		`{"a":"x\\\u0000"}`: true,
		`{"a":"\\u0000"}`:   false,
		`{"a":"\u0001"}`:    false,
		`{"a":"\u00000"}`:   true,
		`{"a":"u0000"}`:     false,
		`{"a":"\\\\u0000"}`: false,
		`{"a":"\"\u0000"}`:  true,
	} {
		if got := HoldsNULEscape([]byte(in)); got != want {
			t.Errorf("%s: got %v, want %v", in, got, want)
		}
	}
	// Read in pieces, split anywhere, it is still found.
	whole := `{"k":"ab\u0000cd"}`
	for cut := 0; cut <= len(whole); cut++ {
		var n NULEscapeScan
		n.Scan([]byte(whole[:cut]))
		n.Scan([]byte(whole[cut:]))
		if !n.Found {
			t.Fatalf("split at %d: not found", cut)
		}
	}
}
