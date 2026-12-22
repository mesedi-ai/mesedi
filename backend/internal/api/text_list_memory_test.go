package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// countingTextStore counts the reads of lists of client text, so a test
// can tell that a request answered busy read none of them.
type countingTextStore struct {
	store.Store
	reads atomic.Int64
}

func (c *countingTextStore) ListAPIKeysForProject(ctx context.Context, projectID string) ([]*store.APIKey, error) {
	c.reads.Add(1)
	return c.Store.ListAPIKeysForProject(ctx, projectID)
}

func (c *countingTextStore) ListProjectWebhooksForProject(ctx context.Context, projectID string) ([]*store.ProjectWebhook, error) {
	c.reads.Add(1)
	return c.Store.ListProjectWebhooksForProject(ctx, projectID)
}

func (c *countingTextStore) ListEnabledProjectWebhooks(ctx context.Context, projectID string) ([]*store.ProjectWebhook, error) {
	c.reads.Add(1)
	return c.Store.ListEnabledProjectWebhooks(ctx, projectID)
}

func (c *countingTextStore) ListOrganizationInvites(ctx context.Context, orgID string, pendingOnly bool) ([]*store.OrganizationInvite, error) {
	c.reads.Add(1)
	return c.Store.ListOrganizationInvites(ctx, orgID, pendingOnly)
}

func (c *countingTextStore) ListToolContractPins(ctx context.Context, projectID string) ([]*store.ToolContractPin, error) {
	c.reads.Add(1)
	return c.Store.ListToolContractPins(ctx, projectID)
}

func (c *countingTextStore) ListAuditEventsByProject(ctx context.Context, projectID string, limit int) ([]*store.AuditEvent, error) {
	c.reads.Add(1)
	return c.Store.ListAuditEventsByProject(ctx, projectID, limit)
}

func (c *countingTextStore) ListFailureGroups(ctx context.Context, projectID string, opts store.ListFailureGroupsOpts) ([]*store.FailureGroup, error) {
	c.reads.Add(1)
	return c.Store.ListFailureGroups(ctx, projectID, opts)
}

func (c *countingTextStore) GetFailureGroupByClassSignature(ctx context.Context, projectID, failureClass, signature string) (*store.FailureGroup, error) {
	c.reads.Add(1)
	return c.Store.GetFailureGroupByClassSignature(ctx, projectID, failureClass, signature)
}

func (c *countingTextStore) ListExecutionDigests(ctx context.Context, projectID string, seq uint64) ([]store.ExecutionDigest, error) {
	c.reads.Add(1)
	return c.Store.ListExecutionDigests(ctx, projectID, seq)
}

func (c *countingTextStore) ListSealedExecutionIDs(ctx context.Context, projectID string, from, to time.Time) ([]string, error) {
	c.reads.Add(1)
	return c.Store.ListSealedExecutionIDs(ctx, projectID, from, to)
}

// textFixture is a project whose keys, webhooks, tool pins, audit
// events, failure groups' sample runs and organization invites each
// carry long text in a field with no length limit, made of "<", which JSON writes as six
// bytes. Its webhooks point at a receiver that counts what it is sent.
type textFixture struct {
	*chainHarness
	ctx       context.Context
	project   string
	counter   *countingTextStore
	signature string // the first failure group's signature
	received  atomic.Int64
}

func newTextFixture(t *testing.T, textBytes, items int) *textFixture {
	return newTextFixtureRuns(t, textBytes, items, textBytes)
}

// newTextFixtureRuns is newTextFixture with the runs' ids, and so the
// failure groups' sample run ids, sized apart from the other text.
func newTextFixtureRuns(t *testing.T, textBytes, items, runIDBytes int) *textFixture {
	t.Helper()
	c := newChainHarness(t)
	ctx := context.Background()
	f := &textFixture{chainHarness: c, project: "proj_text"}
	f.ctx = withProjectID(ctx, f.project)
	long := func(i int) string { return strings.Repeat("<", textBytes) + fmt.Sprint(i) }
	if err := c.st.CreateProject(ctx, &store.Project{ProjectID: f.project, Name: "text", Tier: "team",
		OwnerEmail: "owner@example.com", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.received.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	t.Cleanup(receiver.Close)
	c.h.WebhookClient = &http.Client{Timeout: 10 * time.Second}
	p, err := c.st.GetProject(ctx, f.project)
	if err != nil {
		t.Fatal(err)
	}
	org, err := c.h.bootstrapOrgForProject(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(-time.Hour)
	for i := 0; i < items; i++ {
		tag := fmt.Sprintf("text_%d", i)
		if err := c.st.CreateAPIKey(ctx, &store.APIKey{KeyID: "key_" + tag, ProjectID: f.project, KeyHash: "hash_" + tag,
			KeyPrefix: "msd_" + tag, Name: long(i), Role: "read"}); err != nil {
			t.Fatal(err)
		}
		if err := c.st.CreateProjectWebhook(ctx, &store.ProjectWebhook{WebhookID: "wh_" + tag, ProjectID: f.project, Name: long(i),
			URL: receiver.URL + "/" + strings.Repeat("a", textBytes) + fmt.Sprint(i), Secret: "s", Enabled: true, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if err := c.st.UpsertToolContractPin(ctx, f.project, long(i), "description", fmt.Sprintf("%064d", i)); err != nil {
			t.Fatal(err)
		}
		if err := c.st.CreateAuditEvent(ctx, &store.AuditEvent{EventID: "ev_" + tag, ProjectID: f.project, ActorKeyName: long(i),
			Action: "webhook.create", TargetType: "webhook", TargetID: long(i), MetadataJSON: `{"n":"` + long(i) + `"}`,
			CreatedAt: now.Add(time.Duration(i) * time.Second)}); err != nil {
			t.Fatal(err)
		}
		// A group keeps its signature shortened, but its sample run id
		// has no length limit.
		run := "run_" + tag + strings.Repeat("<", runIDBytes)
		if err := c.st.CreateExecution(ctx, &events.Execution{ExecutionID: run, ProjectID: f.project, Status: events.StatusCrashed,
			StartedAt: now}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.st.GroupToolFailure(ctx, run, f.project, long(i)); err != nil {
			t.Fatal(err)
		}
		if err := c.st.CreateOrganizationInvite(ctx, &store.OrganizationInvite{InviteID: "inv_" + tag, OrgID: org,
			Email: long(i) + "@example.com", Role: "read", Token: "tok_" + tag, InvitedByUserID: "owner@example.com",
			ExpiresAt: time.Now().UTC().Add(24 * time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	f.signature = long(0)
	f.counter = &countingTextStore{Store: c.st}
	c.h.Store = f.counter
	return f
}

func (f *textFixture) routes() []listRoute {
	h := f.h
	return []listRoute{
		{name: "api keys", handler: h.HandleListAPIKeys, method: http.MethodGet, path: "/api-keys"},
		{name: "webhooks", handler: h.HandleListWebhooks, method: http.MethodGet, path: "/webhooks"},
		{name: "organization", handler: h.HandleGetOrganization, method: http.MethodGet, path: "/me/organization"},
		{name: "invites", handler: h.HandleListInvites, method: http.MethodGet, path: "/me/organization/invites"},
		{name: "tool pins", handler: h.HandleListToolContractPins, method: http.MethodGet, path: "/me/tool-pins"},
		{name: "audit log", handler: h.HandleListAuditEvents, method: http.MethodGet, path: "/audit-log"},
		{name: "failure groups", handler: h.HandleListFailureGroups, method: http.MethodGet, path: "/failure-groups?limit=200&include_resolved=true"},
		{name: "stats", handler: h.HandleStats, method: http.MethodGet, path: "/stats"},
		{name: "savings", handler: h.HandleSavings, method: http.MethodGet, path: "/me/savings"},
		{name: "admin project detail", handler: h.HandleAdminGetProjectDetail, method: http.MethodGet, path: "/admin/projects/" + f.project, id: f.project, admin: true},
		{name: "admin project export", handler: h.HandleAdminExportProject, method: http.MethodGet, path: "/admin/projects/" + f.project + "/export", id: f.project, admin: true},
	}
}

func (f *textFixture) serve(rt listRoute) *httptest.ResponseRecorder {
	return (&listFixture{chainHarness: f.chainHarness, ctx: f.ctx}).serve(rt)
}

// holdMostMemory leaves a 1 MB budget with 124 KB free, held by another
// request of the same project, until the returned func runs.
func holdMostMemory(t *testing.T, project string) func() {
	t.Helper()
	leaveNoAloneTurns(t)
	withUploadMemory(t, 1)
	withMemoryWaits(t, 50*time.Millisecond)
	forgetAsking(t)
	holder := newMemAccount(project)
	if !holder.take(900 << 10) {
		t.Fatal("could not hold memory")
	}
	return func() {
		holder.close()
		forgetAsking(t)
		forgetAloneTurns()
		withUploadMemory(t, 64)
	}
}

// Every list of client text is charged before it is read. While the
// budget is in use each route is answered 429 with Retry-After and none
// of the lists is read. Once memory is free each succeeds, and all of it
// is given back.
func TestTextListsAreChargedBeforeTheyAreRead(t *testing.T) {
	f := newTextFixture(t, 8000, 3)
	start := uploadMemoryHeld(f.ctx)
	release := holdMostMemory(t, f.project)
	for _, rt := range f.routes() {
		before := f.counter.reads.Load()
		rec := f.serve(rt)
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "10" {
			t.Errorf("%s while the budget is in use: %d, Retry-After %q; want 429 with Retry-After 10 (%.200s)",
				rt.name, rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
		}
		if n := f.counter.reads.Load() - before; n != 0 {
			t.Errorf("%s answered busy after %d reads of client text; want none", rt.name, n)
		}
	}
	release()
	for _, rt := range f.routes() {
		before := f.counter.reads.Load()
		if rec := f.serve(rt); rec.Code != http.StatusOK {
			t.Errorf("%s with memory free: %d, want 200 (%.300s)", rt.name, rec.Code, rec.Body.String())
		}
		if f.counter.reads.Load() == before {
			t.Errorf("%s with memory free read nothing", rt.name)
		}
	}
	if got := uploadMemoryHeld(f.ctx); got != start {
		t.Errorf("memory not given back: %d held, want %d", got, start)
	}
}

// A failure group's webhook notification is charged to its own account
// before it reads the group or the webhooks, for its webhooks' text and
// for its signature, each of which may be long. While memory stays in
// use it reads nothing and sends nothing; once memory is free it
// notifies every webhook, and gives all of the memory back when it ends.
func TestAWebhookNotificationIsChargedBeforeItReads(t *testing.T) {
	for _, tc := range []struct {
		name           string
		webhookBytes   int
		signatureBytes int
	}{{"long webhooks", 8000, 10}, {"long signature", 10, 8000}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTextFixture(t, tc.webhookBytes, 3)
			// No group has this signature; the notification goes out
			// with what it was given.
			signature := strings.Repeat("<", tc.signatureBytes)
			prev := dispatchMemoryWait
			dispatchMemoryWait = 50 * time.Millisecond
			t.Cleanup(func() { dispatchMemoryWait = prev })
			start := uploadMemoryHeld(f.ctx)
			release := holdMostMemory(t, f.project)
			f.h.runFailureGroupDispatch(f.project, store.FailureClassToolFailures, signature, "https://app.example.com", false)
			if n, got := f.counter.reads.Load(), f.received.Load(); n != 0 || got != 0 {
				t.Errorf("while the budget is in use the notification made %d reads and sent %d; want none", n, got)
			}
			release()
			f.h.runFailureGroupDispatch(f.project, store.FailureClassToolFailures, signature, "https://app.example.com", false)
			if got := f.received.Load(); got != 3 {
				t.Errorf("with memory free %d webhooks were notified, want 3", got)
			}
			if got := uploadMemoryHeld(f.ctx); got != start {
				t.Errorf("memory not given back: %d held, want %d", got, start)
			}
		})
	}
}

// The admin project detail and export charge the project's webhooks and
// keys before reading them, also when its runs are short: while the
// budget is in use each is answered 429 and reads none of them.
func TestTheAdminProjectReadsChargeItsSettingsBeforeReadingThem(t *testing.T) {
	f := newTextFixtureRuns(t, 8000, 3, 1)
	release := holdMostMemory(t, f.project)
	for _, rt := range f.routes() {
		if !rt.admin {
			continue
		}
		before := f.counter.reads.Load()
		if rec := f.serve(rt); rec.Code != http.StatusTooManyRequests || f.counter.reads.Load() != before {
			t.Errorf("%s while the budget is in use: %d after %d reads of client text; want 429 and none",
				rt.name, rec.Code, f.counter.reads.Load()-before)
		}
	}
	release()
	for _, rt := range f.routes() {
		if rt.admin {
			if rec := f.serve(rt); rec.Code != http.StatusOK {
				t.Errorf("%s with memory free: %d", rt.name, rec.Code)
			}
		}
	}
}

// A chain export charges every run id it will list before it reads any,
// whether the ids come from the stored digests or, for an hour not yet
// backfilled, from the runs sealed in it. While the budget is in use it
// is answered 429 and reads no ids; once memory is free it succeeds.
func TestAChainExportChargesItsRunIDsBeforeReadingThem(t *testing.T) {
	for _, tc := range []struct {
		name      string
		preDigest bool
	}{{"stored digests", false}, {"sealed runs", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newChainFixture(t, tc.preDigest)
			f.runOne(strings.Repeat("<", 8000) + "a")
			head, err := f.st.LatestCheckpoint(f.ctx)
			if err != nil || head == nil {
				t.Fatalf("no checkpoint: %v", err)
			}
			counter := &countingTextStore{Store: f.st}
			f.h.Store = counter
			export := listRoute{name: "chain export", handler: f.h.HandleChainExport, method: http.MethodGet,
				path: fmt.Sprintf("/me/chain/export?from=1&to=%d", head.Seq)}
			fx := &listFixture{chainHarness: &chainHarness{h: f.h}, ctx: withProjectID(f.ctx, "proj")}
			start := uploadMemoryHeld(f.ctx)
			release := holdMostMemory(t, "proj")
			if rec := fx.serve(export); rec.Code != http.StatusTooManyRequests || counter.reads.Load() != 0 {
				t.Errorf("while the budget is in use: %d after %d reads of run ids; want 429 and none (%.200s)",
					rec.Code, counter.reads.Load(), rec.Body.String())
			}
			release()
			if rec := fx.serve(export); rec.Code != http.StatusOK || counter.reads.Load() == 0 {
				t.Errorf("with memory free: %d after %d reads (%.300s)", rec.Code, counter.reads.Load(), rec.Body.String())
			}
			if got := uploadMemoryHeld(f.ctx); got != start {
				t.Errorf("memory not given back: %d held, want %d", got, start)
			}
		})
	}
}
