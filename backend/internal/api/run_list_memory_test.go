package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/anthropic"
	"mesedi/backend/internal/store"
)

// countingListStore counts the reads of many run records, so a test can
// tell that a read answered busy read nothing.
type countingListStore struct {
	store.Store
	reads      atomic.Int64
	deliveries atomic.Int64
}

func (c *countingListStore) ListExecutions(ctx context.Context, projectID, q string, limit, offset int) ([]*events.Execution, error) {
	c.reads.Add(1)
	return c.Store.ListExecutions(ctx, projectID, q, limit, offset)
}

func (c *countingListStore) ListExecutionsByFailureGroup(ctx context.Context, groupID string, limit, offset int) ([]*events.Execution, error) {
	c.reads.Add(1)
	return c.Store.ListExecutionsByFailureGroup(ctx, groupID, limit, offset)
}

func (c *countingListStore) ListExecutionsByAPIKey(ctx context.Context, keyID string, t1, t2 time.Time, limit int) ([]*events.Execution, error) {
	c.reads.Add(1)
	return c.Store.ListExecutionsByAPIKey(ctx, keyID, t1, t2, limit)
}

func (c *countingListStore) GetExecutionTopology(ctx context.Context, projectID, executionID string, maxDepth int) ([]store.TopologyNode, error) {
	c.reads.Add(1)
	return c.Store.GetExecutionTopology(ctx, projectID, executionID, maxDepth)
}

func (c *countingListStore) GetCostByTenant(ctx context.Context, projectID string, since, until time.Time, limit int) ([]store.TenantCostRow, error) {
	c.reads.Add(1)
	return c.Store.GetCostByTenant(ctx, projectID, since, until, limit)
}

func (c *countingListStore) ListDeliveriesForWebhook(ctx context.Context, webhookID string, limit int) ([]*store.WebhookDelivery, error) {
	c.reads.Add(1)
	c.deliveries.Add(1)
	return c.Store.ListDeliveriesForWebhook(ctx, webhookID, limit)
}

// listFixture is a project whose runs carry long text in every field
// with no length limit: five runs under one parent, in one failure
// group, by one key, each with its own tenant, and a webhook with five
// deliveries carrying long signatures.
type listFixture struct {
	*chainHarness
	ctx     context.Context
	counter *countingListStore
	seed    string
	group   string
	webhook string
	keyID   string
	ai      atomic.Int64 // calls to the AI service
}

func newListFixture(t *testing.T, textBytes int) *listFixture {
	return newListFixtureSized(t, textBytes, textBytes)
}

// newListFixtureSized is newListFixture with the deliveries' signatures
// sized apart from the runs' text.
func newListFixtureSized(t *testing.T, textBytes, signatureBytes int) *listFixture {
	t.Helper()
	c := newChainHarness(t)
	ctx := context.Background()
	f := &listFixture{chainHarness: c, ctx: withProjectID(ctx, c.project), keyID: "key_lists_admin"}
	long := func(i int) string { return strings.Repeat("<", textBytes) + string(rune('a'+i)) }
	if err := c.st.CreateAPIKey(ctx, &store.APIKey{KeyID: f.keyID, ProjectID: c.project, KeyHash: "hash_lists",
		KeyPrefix: "msd_lists", Scope: "admin"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(-time.Hour)
	var ids []string
	for i := 0; i < 5; i++ {
		id := "run_lists_" + string(rune('a'+i))
		ids = append(ids, id)
		tenant := long(i)
		e := &events.Execution{ExecutionID: id, ProjectID: c.project, Status: events.StatusCrashed,
			StartedAt: now.Add(time.Duration(i) * time.Minute), CrashSignature: long(i), SDKVersion: long(i),
			SDKLanguage: long(i), TenantID: &tenant, APIKeyID: &f.keyID}
		if i > 0 {
			e.ParentExecutionID = &ids[0]
		}
		if err := c.st.CreateExecution(ctx, e); err != nil {
			t.Fatal(err)
		}
		if _, err := c.st.GroupToolFailure(ctx, id, c.project, "sig_lists"); err != nil {
			t.Fatal(err)
		}
	}
	f.seed = ids[0]
	f.addRequests(t, f.keyID, textBytes)
	group, err := c.st.GetFailureGroupByClassSignature(ctx, c.project, store.FailureClassToolFailures, "sig_lists")
	if err != nil {
		t.Fatal(err)
	}
	f.group = group.GroupID
	f.webhook = "wh_lists"
	if err := c.st.CreateProjectWebhook(ctx, &store.ProjectWebhook{WebhookID: f.webhook, ProjectID: c.project, Name: "n",
		URL: "https://hooks.example.com/x", Secret: "s", Enabled: true, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if err := c.st.RecordWebhookDelivery(ctx, &store.WebhookDelivery{WebhookID: f.webhook, ProjectID: c.project,
			FailureClass: "crashes", Signature: strings.Repeat("<", signatureBytes), GroupID: f.group, Attempt: 1, Status: "failed",
			CreatedAt: now.Add(time.Duration(i) * time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.ai.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"the runs crashed"}],"usage":{"input_tokens":1,"output_tokens":1},"stop_reason":"end_turn"}`)
	}))
	t.Cleanup(ai.Close)
	c.h.Anthropic = anthropic.New("sk-test-lists", ai.URL, "")
	f.counter = &countingListStore{Store: c.st}
	c.h.Store = f.counter
	return f
}

// addRequests saves five requests of the key in its recent-use window,
// each with a path of pathBytes.
func (f *listFixture) addRequests(t *testing.T, keyID string, pathBytes int) {
	t.Helper()
	for i := 0; i < 5; i++ {
		if err := f.st.CreateRequestLog(context.Background(), &store.RequestLog{ProjectID: f.project, APIKeyID: keyID,
			Method: "GET", Path: "/executions/" + strings.Repeat("<", pathBytes), StatusCode: 200,
			ReceivedAt: time.Now().UTC().Add(-time.Duration(i+1) * time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
}

// listRoute is one read of many run records, as its route calls it.
type listRoute struct {
	name    string
	handler func(http.ResponseWriter, *http.Request)
	method  string
	path    string
	id      string
	admin   bool
	body    []byte
}

func (f *listFixture) routes() []listRoute {
	h := f.h
	return []listRoute{
		{name: "run list", handler: h.HandleListExecutions, method: http.MethodGet, path: "/executions?limit=200"},
		{name: "failure group runs", handler: h.HandleListExecutionsInFailureGroup, method: http.MethodGet, path: "/failure-groups/" + f.group + "/executions", id: f.group},
		{name: "topology", handler: h.HandleGetExecutionTopology, method: http.MethodGet, path: "/executions/" + f.seed + "/topology?depth=32", id: f.seed},
		{name: "cost by tenant", handler: h.HandleReportCostByTenant, method: http.MethodGet, path: "/reports/cost-by-tenant?limit=200"},
		{name: "webhook deliveries", handler: h.HandleListWebhookDeliveries, method: http.MethodGet, path: "/webhooks/" + f.webhook + "/deliveries?limit=200", id: f.webhook},
		{name: "AI explanation", handler: h.HandleAnalyzeFailureGroup, method: http.MethodPost, path: "/failure-groups/" + f.group + "/analyze?regenerate=1", id: f.group},
		{name: "admin project detail", handler: h.HandleAdminGetProjectDetail, method: http.MethodGet, path: "/admin/projects/" + f.project, id: f.project, admin: true},
		{name: "admin project export", handler: h.HandleAdminExportProject, method: http.MethodGet, path: "/admin/projects/" + f.project + "/export", id: f.project, admin: true},
	}
}

func (f *listFixture) serve(rt listRoute) *httptest.ResponseRecorder {
	ctx := f.ctx
	if rt.admin {
		ctx = context.WithValue(context.Background(), ctxKeyAdminAuthMethod, AdminAuthMethodLegacyToken)
	}
	req := httptest.NewRequest(rt.method, rt.path, bytes.NewReader(rt.body)).WithContext(ctx)
	if rt.id != "" {
		req.SetPathValue("id", rt.id)
	}
	rec := httptest.NewRecorder()
	if rt.admin {
		// The admin routes reach their handlers with no memory account
		// (a GET has no body to charge); each makes its own.
		rt.handler(rec, req)
		return rec
	}
	_, w, req, done := memAccountFor(rec, req)
	defer done()
	rt.handler(w, req)
	return rec
}

// forgetAloneTurns lets the next charge larger than the budget take its
// turn at once: an alone turn that a held budget refused makes the next
// wait a gap, a request already holding memory does not wait, and a
// party that asked for a turn makes the last party's next one wait.
func forgetAloneTurns() {
	uploadMemory.mu.Lock()
	uploadMemory.nextAlone = time.Time{}
	uploadMemory.lastAlone = ""
	clear(uploadMemory.aloneAsked)
	uploadMemory.mu.Unlock()
}

// leaveNoAloneTurns forgets, when the test ends, the alone turns it
// asked for, so they do not hold back a later test's.
func leaveNoAloneTurns(t *testing.T) {
	t.Helper()
	t.Cleanup(forgetAloneTurns)
}

// Every read of many run records is charged before it reads. While the
// budget is in use each is answered 429 with Retry-After, and none of
// the records is read and nothing is sent to the AI service. Once memory
// is free each succeeds, and all of it is given back.
func TestListReadsAreChargedBeforeTheRecordsAreRead(t *testing.T) {
	leaveNoAloneTurns(t)
	f := newListFixture(t, 2000)
	withUploadMemory(t, 1)
	withMemoryWaits(t, 50*time.Millisecond)
	forgetAsking(t)
	start := uploadMemoryHeld(f.ctx)
	holder := newMemAccount(f.project)
	if !holder.take(900 << 10) {
		t.Fatal("could not hold memory")
	}
	for _, rt := range f.routes() {
		before := f.counter.reads.Load()
		rec := f.serve(rt)
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "10" {
			t.Errorf("%s while the budget is in use: %d, Retry-After %q; want 429 with Retry-After 10 (%.200s)",
				rt.name, rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
		}
		if n := f.counter.reads.Load() - before; n != 0 {
			t.Errorf("%s answered busy after %d reads of many run records; want none", rt.name, n)
		}
	}
	if n := f.ai.Load(); n != 0 {
		t.Errorf("the AI service was called %d times while memory was busy", n)
	}
	holder.close()
	forgetAsking(t)
	forgetAloneTurns()
	// Free memory, enough that no read needs a turn alone: a request
	// that already holds memory cannot wait for one (memory_budget.go).
	withUploadMemory(t, 64)
	for _, rt := range f.routes() {
		before := f.counter.reads.Load()
		if rec := f.serve(rt); rec.Code != http.StatusOK {
			t.Errorf("%s with memory free: %d, want 200 (%.300s)", rt.name, rec.Code, rec.Body.String())
		}
		if f.counter.reads.Load() == before {
			t.Errorf("%s with memory free read nothing", rt.name)
		}
	}
	if n := f.ai.Load(); n != 1 {
		t.Errorf("the AI service was called %d times with memory free, want 1", n)
	}
	f.h.DrainDispatches()
	if got := uploadMemoryHeld(f.ctx); got != start {
		t.Errorf("memory not given back: %d held, want %d", got, start)
	}
}

// Marking a key compromised protects the project at once, whatever the
// memory: the key is revoked and the project suspended. Its runs are
// charged before they are read; while memory stays in use the report
// says they were left out and none is read, and once memory is free the
// report holds them. All memory is given back.
func TestACompromisedKeysReportChargesItsRunsAfterProtecting(t *testing.T) {
	leaveNoAloneTurns(t)
	f := newListFixture(t, 2000)
	withUploadMemory(t, 1)
	withMemoryWaits(t, 50*time.Millisecond)
	prevWait := reportMemoryWait
	reportMemoryWait = 50 * time.Millisecond
	t.Cleanup(func() { reportMemoryWait = prevWait })
	forgetAsking(t)
	start := uploadMemoryHeld(f.ctx)
	mark := func() adminMarkKeyCompromisedResponse {
		t.Helper()
		rec := f.serve(listRoute{handler: f.h.HandleAdminMarkKeyCompromised, method: http.MethodPost,
			path: "/admin/api-keys/" + f.keyID + "/mark-compromised", id: f.keyID, admin: true, body: []byte(`{}`)})
		var resp adminMarkKeyCompromisedResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &resp) != nil {
			t.Fatalf("mark compromised: %d %s", rec.Code, rec.Body.String())
		}
		return resp
	}

	holder := newMemAccount(f.project)
	if !holder.take(900 << 10) {
		t.Fatal("could not hold memory")
	}
	before := f.counter.reads.Load()
	resp := mark()
	if resp.ExecutionsOmitted == "" || len(resp.Executions) != 0 || f.counter.reads.Load() != before {
		t.Errorf("while memory is busy: omitted %q, %d runs, %d reads; want the runs left out, said so, none read",
			resp.ExecutionsOmitted, len(resp.Executions), f.counter.reads.Load()-before)
	}
	if resp.RequestLogOmitted == "" || len(resp.RequestLog) != 0 {
		t.Errorf("while memory is busy: request log omitted %q, %d requests; want them left out and said so",
			resp.RequestLogOmitted, len(resp.RequestLog))
	}
	if _, err := f.st.GetAPIKeyByID(f.ctx, f.keyID); err == nil {
		t.Error("the key was not revoked while memory was busy")
	}
	holder.close()
	forgetAsking(t)

	// Another admin key with the same runs, now with memory free.
	f.keyID = "key_lists_admin_2"
	if err := f.st.CreateAPIKey(f.ctx, &store.APIKey{KeyID: f.keyID, ProjectID: f.project, KeyHash: "hash_lists_2",
		KeyPrefix: "msd_lists2", Scope: "admin"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"run_lists_f", "run_lists_g"} {
		if err := f.st.CreateExecution(f.ctx, &events.Execution{ExecutionID: id, ProjectID: f.project, Status: events.StatusCrashed,
			StartedAt: time.Now().UTC().Add(-time.Minute), CrashSignature: strings.Repeat("<", 2000), APIKeyID: &f.keyID}); err != nil {
			t.Fatal(err)
		}
	}
	f.addRequests(t, f.keyID, 2000)
	resp = mark()
	if resp.ExecutionsOmitted != "" || len(resp.Executions) != 2 {
		t.Errorf("with memory free: omitted %q, %d runs; want both runs", resp.ExecutionsOmitted, len(resp.Executions))
	}
	if resp.RequestLogOmitted != "" || len(resp.RequestLog) != 5 {
		t.Errorf("with memory free: request log omitted %q, %d requests; want all 5", resp.RequestLogOmitted, len(resp.RequestLog))
	}
	if got := uploadMemoryHeld(f.ctx); got != start {
		t.Errorf("memory not given back: %d held, want %d", got, start)
	}
}

// The export charges every webhook's delivery log before reading any:
// with runs of short text and deliveries of long signatures, while the
// budget is in use the export reads the runs, then is answered 429
// without reading a delivery.
func TestTheExportChargesDeliveriesBeforeReadingThem(t *testing.T) {
	leaveNoAloneTurns(t)
	f := newListFixtureSized(t, 10, 8000)
	withUploadMemory(t, 1)
	withMemoryWaits(t, 50*time.Millisecond)
	forgetAsking(t)
	start := uploadMemoryHeld(f.ctx)
	holder := newMemAccount(f.project)
	if !holder.take(900 << 10) {
		t.Fatal("could not hold memory")
	}
	export := f.routes()[7]
	rec := f.serve(export)
	if rec.Code != http.StatusTooManyRequests || f.counter.reads.Load() == 0 || f.counter.deliveries.Load() != 0 {
		t.Errorf("export while the budget is in use: %d, %d reads, %d delivery reads; want 429 after the runs, before any delivery",
			rec.Code, f.counter.reads.Load(), f.counter.deliveries.Load())
	}
	holder.close()
	forgetAsking(t)
	forgetAloneTurns()
	if rec := f.serve(export); rec.Code != http.StatusOK || f.counter.deliveries.Load() != 1 {
		t.Errorf("export with memory free: %d, %d delivery reads", rec.Code, f.counter.deliveries.Load())
	}
	if got := uploadMemoryHeld(f.ctx); got != start {
		t.Errorf("memory not given back: %d held, want %d", got, start)
	}
}

// haltOnlyStore refuses the read that loads every active run's text:
// the halt fan-out needs only their ids.
type haltOnlyStore struct {
	store.Store
}

func (haltOnlyStore) ListActiveExecutionsByProject(context.Context, string) ([]*events.Execution, error) {
	panic("the halt fan-out loaded every active run's text")
}

// A budget breach halts every run still in progress in each of the
// owner's projects, and only those, reading their ids alone.
func TestTheBudgetHaltReachesEveryActiveRunByIDAlone(t *testing.T) {
	c := newChainHarness(t)
	ctx := context.Background()
	if err := c.st.CreateProject(ctx, &store.Project{ProjectID: "proj_halt_b", Name: "b", Tier: "hobby", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	type run struct {
		project, id string
		active      bool
	}
	runs := []run{{c.project, c.exec, true}, {c.project, "run_halt_done", false}, {"proj_halt_b", "run_halt_b1", true},
		{"proj_halt_b", "run_halt_b2", true}, {"proj_halt_b", "run_halt_b3", false}}
	for _, r := range runs[1:] {
		status := events.StatusStarted
		if !r.active {
			status = events.StatusCompleted
		}
		if err := c.st.CreateExecution(ctx, &events.Execution{ExecutionID: r.id, ProjectID: r.project, Status: status,
			StartedAt: time.Now().UTC(), CrashSignature: strings.Repeat("<", 1000)}); err != nil {
			t.Fatal(err)
		}
	}
	subs := NewHaltSubscribers()
	got := map[string]chan string{}
	for _, r := range runs {
		ch := make(chan string, 1)
		defer subs.register(r.project, r.id, &haltSubscriber{ch: ch})()
		got[r.project+"/"+r.id] = ch
	}
	s := &BudgetCeilingScheduler{Store: haltOnlyStore{c.st}, Logger: quietLogger(), HaltSubs: subs}
	s.haltAllTenantExecutions(ctx, &store.TenantBudgetCeiling{OwnerUserID: "owner"},
		[]*store.Project{{ProjectID: c.project}, {ProjectID: "proj_halt_b"}})
	for _, r := range runs {
		select {
		case reason := <-got[r.project+"/"+r.id]:
			if !r.active {
				t.Errorf("%s/%s ended, but was halted (%s)", r.project, r.id, reason)
			}
		default:
			if r.active {
				t.Errorf("%s/%s is in progress, but was not halted", r.project, r.id)
			}
		}
	}
}
