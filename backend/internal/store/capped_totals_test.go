package store

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// Runs claiming the largest tokens and cost never break the reports that
// add them up: each total stops at the largest value its type holds.
func TestTotalsOfHugeRunsStopAtTheLargestValue(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			proj, run, now := refusalFixture(t, c.st)
			tenant := "tenant-huge"
			for _, id := range []string{run + "-a", run + "-b"} {
				if err := c.st.CreateExecution(ctx, &events.Execution{ExecutionID: id, ProjectID: proj, Status: events.StatusStarted,
					StartedAt: now, TotalTokensIn: math.MaxInt64, TotalTokensOut: math.MaxInt64, EstimatedCostUSD: math.MaxFloat64,
					TenantID: &tenant}); err != nil {
					t.Fatal(err)
				}
				if _, err := c.st.GroupCrashedExecution(ctx, id, proj, "huge crash"); err != nil {
					t.Fatal(err)
				}
			}
			groups, err := c.st.ListFailureGroups(ctx, proj, ListFailureGroupsOpts{Limit: 10})
			if err != nil || len(groups) != 1 {
				t.Fatalf("failure groups: %d %v", len(groups), err)
			}
			g := groups[0]
			if g.TotalTokensIn == nil || *g.TotalTokensIn != math.MaxInt64 || g.TotalTokens == nil || *g.TotalTokens != math.MaxInt64 ||
				g.CostWastedUSD == nil || *g.CostWastedUSD != math.MaxFloat64 {
				t.Fatalf("group totals: %+v", g)
			}
			if one, err := c.st.GetFailureGroup(ctx, g.GroupID); err != nil || one == nil {
				t.Fatalf("one group: %v", err)
			}
			if _, err := json.Marshal(groups); err != nil {
				t.Fatalf("group reply: %v", err)
			}
			rows, err := c.st.GetCostByTenant(ctx, proj, now.Add(-time.Hour), now.Add(time.Hour), 10)
			if err != nil || len(rows) == 0 {
				t.Fatalf("cost by tenant: %v %v", rows, err)
			}
			if _, err := json.Marshal(rows); err != nil {
				t.Fatalf("tenant reply: %v", err)
			}
			if cost, n, err := c.st.SumExecutionCostByProjectSince(ctx, proj, now.Add(-time.Hour)); err != nil || cost != math.MaxFloat64 || n != 3 {
				t.Fatalf("cost since: %v %d %v", cost, n, err)
			}
		})
	}
}

// Model calls whose content claims numbers no type holds, or text where
// a number belongs, never break the daily spend report.
func TestSpendReadsAnyNumberInEventContent(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			_, run, now := refusalFixture(t, c.st)
			proj := ""
			if e, err := c.st.GetExecution(ctx, run); err == nil {
				proj = e.ProjectID
			}
			var batch []events.Event
			for i, p := range []string{
				`{"model":"m","input_tokens":1e400,"output_tokens":"lots","estimated_cost_usd":1.7976931348623157e308}`,
				`{"model":"m","input_tokens":-1e400,"estimated_cost_usd":1.7976931348623157e308}`,
				`{"model":"m","input_tokens":12,"output_tokens":3,"estimated_cost_usd":"1e999999"}`,
				`{"model":"m","input_tokens":{"a":1},"estimated_cost_usd":0.25}`,
			} {
				batch = append(batch, events.Event{EventID: run + "-llm" + string(rune('a'+i)), ExecutionID: run, EventType: events.EventTypeLLMCall,
					Sequence: i, Timestamp: now, Payload: json.RawMessage(p)})
			}
			if _, err := c.st.SaveEventsSent(ctx, batch, SentInfo{Sent: map[string]string{}}); err != nil {
				t.Fatal(err)
			}
			calls, err := c.st.ListLLMCallCostsInRange(ctx, proj, now.Add(-time.Hour), now.Add(time.Hour))
			if err != nil || len(calls) != 4 {
				t.Fatalf("calls: %d %v", len(calls), err)
			}
			byID := map[int]LLMCallCost{}
			for _, cl := range calls {
				byID[cl.InputTokens] = cl
			}
			if a, ok := byID[math.MaxInt]; !ok || a.OutputTokens != 0 || a.EstimatedCostUSD != math.MaxFloat64 {
				t.Fatalf("huge call: %+v", calls)
			}
			if _, ok := byID[math.MinInt]; !ok {
				t.Fatalf("negative huge call: %+v", calls)
			}
			if b, ok := byID[12]; !ok || b.OutputTokens != 3 || b.EstimatedCostUSD != math.MaxFloat64 {
				t.Fatalf("text cost beyond range: %+v", calls)
			}
		})
	}
	if cappedTokenSum(math.MaxInt64, 1) != math.MaxInt64 || cappedTokenSum(math.MinInt64, -1) != math.MinInt64 || cappedTokenSum(2, 3) != 5 {
		t.Fatal("cappedTokenSum")
	}
	if finiteNumber(math.NaN()) != 0 || eventNumber(nil) != 0 || eventNumber([]byte("2.5")) != 2.5 || eventNumber(int64(7)) != 7 {
		t.Fatal("eventNumber")
	}
}

// A cost saved as an infinity by an earlier release is read back as the
// largest value, and a new one is saved as the largest value, so a reply
// carrying the run can always be encoded.
func TestACostSavedAsInfinityIsReadAsTheLargestValue(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		ctx := context.Background()
		proj, run, now := refusalFixture(t, c.st)
		inf := `UPDATE executions SET estimated_cost_usd = 9e999 WHERE execution_id = ?`
		if c.postgre {
			inf = `UPDATE executions SET estimated_cost_usd = 'Infinity' WHERE execution_id = $1`
		}
		check := func(step string) {
			t.Helper()
			got, err := c.st.GetExecution(ctx, run)
			if err != nil || got.EstimatedCostUSD != math.MaxFloat64 {
				t.Fatalf("%s %s: one run reads %v %v", c.name, step, got.EstimatedCostUSD, err)
			}
			list, err := c.st.ListExecutions(ctx, proj, "", 10, 0)
			if err != nil || len(list) != 1 || list[0].EstimatedCostUSD != math.MaxFloat64 {
				t.Fatalf("%s %s: the list reads %+v %v", c.name, step, list, err)
			}
			byKey, err := c.st.ListExecutionsByAPIKey(ctx, "key-"+run, now.Add(-time.Hour), now.Add(time.Hour), 10)
			if err != nil || len(byKey) != 1 || byKey[0].EstimatedCostUSD != math.MaxFloat64 {
				t.Fatalf("%s %s: the list by key reads %+v %v", c.name, step, byKey, err)
			}
		}
		if _, err := c.db.Exec(c.q(`UPDATE executions SET api_key_id = ? WHERE execution_id = ?`), "key-"+run, run); err != nil {
			t.Fatal(err)
		}
		if _, err := c.db.Exec(inf, run); err != nil {
			t.Fatal(err)
		}
		check("saved as an infinity")
		if _, err := c.db.Exec(c.q(`UPDATE executions SET estimated_cost_usd = 1 WHERE execution_id = ?`), run); err != nil {
			t.Fatal(err)
		}
		if err := c.st.SetExecutionCost(ctx, run, math.Inf(1)); err != nil {
			t.Fatal(err)
		}
		var raw float64
		if err := c.db.QueryRow(c.q(`SELECT estimated_cost_usd FROM executions WHERE execution_id = ?`), run).Scan(&raw); err != nil || raw != math.MaxFloat64 {
			t.Fatalf("%s: an infinity was saved as %v %v", c.name, raw, err)
		}
		check("set to an infinity")
	}
}

// A cost an earlier release saved as "not a number" counts as nothing in
// a total, as it does when the run is read alone.
func TestACostThatIsNotANumberAddsNothingToATotal(t *testing.T) {
	_, pg := pgTarget(t)
	ctx := context.Background()
	proj, run, now := refusalFixture(t, pg)
	if err := pg.CreateExecution(ctx, &events.Execution{ExecutionID: run + "-b", ProjectID: proj, Status: events.StatusCompleted,
		StartedAt: now, EstimatedCostUSD: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.db.Exec(`UPDATE executions SET estimated_cost_usd = 'NaN' WHERE execution_id = $1`, run); err != nil {
		t.Fatal(err)
	}
	if total, _, err := pg.SumExecutionCostByProjectSince(ctx, proj, now.Add(-time.Hour)); err != nil || total != 2 {
		t.Fatalf("total %v %v, want 2", total, err)
	}
	if got, err := pg.GetExecution(ctx, run); err != nil || got.EstimatedCostUSD != 0 {
		t.Fatalf("the run alone reads %v %v, want 0", got.EstimatedCostUSD, err)
	}
}
