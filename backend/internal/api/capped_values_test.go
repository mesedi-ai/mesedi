package api

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// A webhook window larger than its column holds is refused with 400, not
// a server error; the largest it holds is kept.
func TestAWebhookWindowBeyondItsColumnIsRefused(t *testing.T) {
	for window, want := range map[int]int{math.MaxInt32 + 1: http.StatusBadRequest, 3000000000: http.StatusBadRequest, math.MaxInt32: http.StatusOK} {
		h := newCaptureHandlers(&auditCaptureStubStore{})
		body := map[string]any{"name": "w", "url": "https://example.com/webhook", "enabled_classes": []string{"crashes"},
			"enabled": true, "recurrence_mode": "throttled", "recurrence_window_seconds": window}
		w := httptest.NewRecorder()
		h.HandleCreateWebhook(w, newJSONRequest(t, http.MethodPost, "/webhooks", "proj-window", "a@example.com", body))
		if w.Code != want {
			t.Errorf("window %d: %d %s, want %d", window, w.Code, w.Body.String(), want)
		}
	}
}

// Daily spend adds up to the largest float64 at most: a reply cannot
// carry an infinity.
func TestDailySpendSumsStopAtTheLargestValue(t *testing.T) {
	if got := cappedSum(math.MaxFloat64, math.MaxFloat64); got != math.MaxFloat64 {
		t.Fatalf("%v", got)
	}
	if got := cappedSum(-math.MaxFloat64, -math.MaxFloat64); got != -math.MaxFloat64 {
		t.Fatalf("%v", got)
	}
	if got := cappedSum(0.25, 0.5); got != 0.75 {
		t.Fatalf("%v", got)
	}
}

// thresholdReadCounter counts reads of a project's detector settings.
type thresholdReadCounter struct {
	store.Store
	reads atomic.Int64
}

func (s *thresholdReadCounter) ListProjectDetectorThresholds(ctx context.Context, projectID, detector string) ([]*store.DetectorThreshold, error) {
	s.reads.Add(1)
	return s.Store.ListProjectDetectorThresholds(ctx, projectID, detector)
}

// An upload reads the project's settings the same number of times
// however many events it holds, so a large upload of refused events
// costs no database read per event.
func TestAnUploadReadsSettingsOncePerUploadNotPerEvent(t *testing.T) {
	reads := func(n int) int64 {
		c := newChainHarness(t)
		counter := &thresholdReadCounter{Store: c.h.Store}
		c.h.Store = counter
		var batch []events.Event
		for i := 0; i < n; i++ {
			// An unknown type is refused in validation, after the id
			// check.
			e := toolEvent(fmt.Sprintf("%s_n%d", c.exec, i), c.exec, i, `{}`)
			e.EventType = "not_a_type"
			batch = append(batch, e)
		}
		postAs(t, c, c.project, encodeUpload(t, batch...))
		return counter.reads.Load()
	}
	few, many := reads(5), reads(500)
	if many != few {
		t.Fatalf("settings read %d times for 5 events and %d for 500", few, many)
	}
}

// One run whose model calls claim the largest cost must leave every
// reply that carries it readable: the run, the run list and the savings
// report, on both databases.
func TestARunClaimingTheLargestCostLeavesEveryReplyReadable(t *testing.T) {
	for _, name := range []string{"sqlite", "postgres"} {
		t.Run(name, func(t *testing.T) {
			c, project, run := harnessOn(t, name == "postgres")
			a := uploadRaw(t, c, project, `[`+
				`{"event_id":"`+run+`_c1","execution_id":"`+run+`","event_type":"llm_call","sequence":1,"timestamp":"2026-12-18T12:00:00Z","payload":{"model":"my-own-model","estimated_cost_usd":1.7e308}},`+
				`{"event_id":"`+run+`_c2","execution_id":"`+run+`","event_type":"llm_call","sequence":2,"timestamp":"2026-12-18T12:00:01Z","payload":{"model":"my-own-model","estimated_cost_usd":1.7e308}}]`)
			if a.Accepted != 2 {
				t.Fatalf("%+v", a)
			}
			call := func(method, path, body string, handler http.HandlerFunc) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, path, strings.NewReader(body))
				req.SetPathValue("id", run)
				req = req.WithContext(context.WithValue(req.Context(), ctxKeyProjectID, project))
				rec := httptest.NewRecorder()
				handler(rec, req)
				return rec
			}
			if rec := call(http.MethodPatch, "/executions/"+run, `{"status":"completed"}`, c.h.HandleUpdateExecution); rec.Code != http.StatusOK {
				t.Fatalf("end: %d %s", rec.Code, rec.Body)
			}
			got, err := c.h.Store.GetExecution(context.Background(), run, project)
			if err != nil || got.EstimatedCostUSD != math.MaxFloat64 {
				t.Fatalf("saved cost %v %v, want the largest value", got.EstimatedCostUSD, err)
			}
			for path, handler := range map[string]http.HandlerFunc{"/executions/" + run: c.h.HandleGetExecution,
				"/executions?limit=100": c.h.HandleListExecutions, "/me/savings": c.h.HandleSavings} {
				rec := call(http.MethodGet, path, "", handler)
				var reply map[string]json.RawMessage
				if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &reply) != nil || strings.Contains(rec.Body.String(), "encode failed") {
					t.Fatalf("%s: %d %.200s", path, rec.Code, rec.Body)
				}
			}
		})
	}
}

// A reply that cannot be encoded is a server error, never a 200, and
// rounding the largest amount keeps it finite.
func TestAReplyThatCannotBeEncodedIsAServerError(t *testing.T) {
	rr := httptest.NewRecorder()
	writeJSON(rr, http.StatusOK, map[string]float64{"x": math.Inf(1)})
	if rr.Code != http.StatusInternalServerError || !strings.Contains(rr.Body.String(), "encode failed") {
		t.Fatalf("%d %s", rr.Code, rr.Body)
	}
	if got := round2(math.MaxFloat64); got != math.MaxFloat64 {
		t.Fatalf("round2 of the largest value: %v", got)
	}
	if got := round2(math.Inf(1)); got != math.MaxFloat64 {
		t.Fatalf("round2 of an infinity: %v", got)
	}
	if got := round2(1005.004); got != 1005 {
		t.Fatalf("round2 changed an ordinary amount: %v", got)
	}
	if got := finiteUSD(math.NaN()); got != 0 {
		t.Fatalf("not a number read as %v", got)
	}
}

// Two projects of one owner, each with a run claiming the largest cost:
// the organisation report still answers, and the budget alert still
// goes out with a number, since neither total becomes an infinity.
func TestTotalsAcrossAnOwnersProjectsStopAtTheLargestValue(t *testing.T) {
	const first, second = "proj_big_a", "proj_big_b"
	h, st := newHandlerCoverageHarness(t, first)
	ctx := context.Background()
	now := time.Now().UTC()
	// Two projects with a run this month and two with a run last month,
	// each run claiming the largest cost: the month to date, the last 24
	// hours and the month before each add up two of them.
	lastMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -3)
	for p, started := range map[string]time.Time{first: now, second: now, "proj_big_c": lastMonth, "proj_big_d": lastMonth} {
		if p != first {
			if err := st.CreateProject(ctx, &store.Project{ProjectID: p, Name: p, Tier: "hobby",
				OwnerUserID: "owner@example.com", OwnerEmail: "owner@example.com", CreatedAt: now}); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.CreateExecution(ctx, &events.Execution{ExecutionID: "run_" + p, ProjectID: p,
			Status: events.StatusCompleted, StartedAt: started, EstimatedCostUSD: math.MaxFloat64}); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	h.HandleOrgRollup(rec, coverageRequest("GET", "/me/org-rollup", "", first))
	var reply map[string]any
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &reply) != nil || reply["project_count"] != float64(4) {
		t.Fatalf("organisation report: %d %.300s", rec.Code, rec.Body)
	}
	for _, period := range []string{"mtd", "prior_month", "last_24h"} {
		totals, _ := reply[period].(map[string]any)
		if totals["total_cost_usd"] != math.MaxFloat64 {
			t.Errorf("%s total is %v, want the largest value", period, totals["total_cost_usd"])
		}
	}

	got := make(chan map[string]any, 1)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		got <- body
	}))
	defer hook.Close()
	ceiling := &store.TenantBudgetCeiling{OwnerUserID: "owner@example.com", MonthlyCeilingUSD: 10, BreachAction: "warn",
		NotifyWebhookURL: hook.URL, CreatedAt: now, UpdatedAt: now}
	s := &BudgetCeilingScheduler{Store: st, Logger: quietLogger(), WebhookHTTP: hook.Client()}
	s.evaluate(ctx, ceiling)
	select {
	case body := <-got:
		if body["burn_usd"] != math.MaxFloat64 {
			t.Fatalf("budget alert burn %v, want the largest value", body["burn_usd"])
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the budget alert was never sent")
	}
}

// The cost of a run is the capped sum of its model calls.
func TestARunsCostStopsAtTheLargestValue(t *testing.T) {
	call := func(id string) *events.Event {
		return &events.Event{EventID: id, EventType: events.EventTypeLLMCall,
			Payload: json.RawMessage(`{"model":"my-own-model","estimated_cost_usd":1.7e308}`)}
	}
	if total, _ := computeExecutionCost([]*events.Event{call("a"), call("b")}, nil); total != math.MaxFloat64 {
		t.Fatalf("total %v, want the largest value", total)
	}
}
