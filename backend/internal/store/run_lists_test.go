package store

// The sizes measured before a read of many run records
// (store_run_lists.go), on SQLite and on Postgres: each equals the
// bytes of text in exactly the rows its read returns, counted in bytes
// rather than characters, with the read's filters, order, limit and
// offset, and never another project's rows.

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

type topologyRowsReader interface {
	executionTopologyRows(ctx context.Context, projectID, executionID string, maxDepth int) ([]TopologyNode, error)
}

func runListText(e *events.Execution) int64 {
	return int64(len(e.ExecutionID) + len(e.ProjectID) + len(e.Status) + len(e.SDKLanguage) + len(e.SDKVersion) + len(e.CrashSignature))
}

func strPtrLen(p *string) int {
	if p == nil {
		return 0
	}
	return len(*p)
}

func TestRunListSizesMatchTheirReadsOnBothDatabases(t *testing.T) {
	sq, err := OpenSQLite(":memory:", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = sq.Close() })
	pg := newTestPostgresStore(t)
	for _, tg := range []struct {
		name string
		st   Store
	}{{"sqlite", sq}, {"postgres", pg}} {
		t.Run(tg.name, func(t *testing.T) {
			ctx := context.Background()
			sfx := fmt.Sprintf("%d", time.Now().UnixNano())
			proj, other := "proj-rl-"+sfx, "proj-rl-other-"+sfx
			key, otherKey := "key-rl-"+sfx, "key-rl-other-"+sfx
			now := time.Now().UTC().Truncate(time.Second)
			for _, p := range []string{proj, other} {
				if err := tg.st.CreateProject(ctx, &Project{ProjectID: p, Name: p, Tier: "hobby", CreatedAt: now}); err != nil {
					t.Fatal(err)
				}
			}
			// Nine runs in the project: a chain root, children and
			// grandchildren, two-byte characters in their text, some
			// by the key, some in a failure group, three tenants.
			ids := make([]string, 9)
			for i := range ids {
				ids[i] = fmt.Sprintf("run-é-%s-%d", sfx, i)
			}
			parentOf := map[int]int{1: 0, 2: 0, 3: 1, 4: 1, 5: 2, 6: 5, 7: 6}
			for i, id := range ids {
				e := &events.Execution{ExecutionID: id, ProjectID: proj, Status: events.StatusCrashed,
					StartedAt:      now.Add(time.Duration(i) * time.Minute),
					CrashSignature: strings.Repeat("é<", 40*i+1), SDKVersion: strings.Repeat("v", 13*i),
					SDKLanguage: "python", InputSummary: strings.Repeat("ü", i), OutputSummary: "out"}
				if p, ok := parentOf[i]; ok {
					e.ParentExecutionID = &ids[p]
				}
				tenant := fmt.Sprintf("tenant-ñ-%d-%s", i%3, strings.Repeat("t", i%3*50))
				e.TenantID = &tenant
				if i%2 == 0 {
					e.APIKeyID = &key
				}
				if err := tg.st.CreateExecution(ctx, e); err != nil {
					t.Fatal(err)
				}
				if i >= 3 {
					if _, err := tg.st.GroupToolFailure(ctx, id, proj, "sig-rl"); err != nil {
						t.Fatal(err)
					}
				}
			}
			// Another project's runs, with large text, the same parent
			// id and another key: no size of this project counts them.
			for i := 0; i < 3; i++ {
				tenant := "tenant-ñ-0-"
				oid := fmt.Sprintf("other-%s-%d", sfx, i)
				if err := tg.st.CreateExecution(ctx, &events.Execution{ExecutionID: oid, ProjectID: other,
					Status: events.StatusCrashed, StartedAt: now, CrashSignature: strings.Repeat("x", 5000),
					ParentExecutionID: &ids[0], TenantID: &tenant, APIKeyID: &otherKey}); err != nil {
					t.Fatal(err)
				}
				if _, err := tg.st.GroupToolFailure(ctx, oid, other, "sig-rl"); err != nil {
					t.Fatal(err)
				}
			}

			// The run list, with search and paging.
			for _, c := range []struct {
				q             string
				limit, offset int
			}{{"", 200, 0}, {"", 3, 2}, {"", 5, 7}, {"run-é", 4, 1}, {"zzz", 10, 0}, {"", 10, 50}} {
				list, err := tg.st.ListExecutions(ctx, proj, c.q, c.limit, c.offset)
				if err != nil {
					t.Fatal(err)
				}
				var want int64
				for _, e := range list {
					want += runListText(e)
				}
				size, err := tg.st.ListExecutionsSize(ctx, proj, c.q, c.limit, c.offset)
				if err != nil || size.Rows != int64(len(list)) || size.TextBytes != want {
					t.Errorf("run list %+v: size %+v, %v; want %d rows, %d bytes", c, size, err, len(list), want)
				}
			}
			if list, _ := tg.st.ListExecutions(ctx, proj, "", 200, 0); len(list) != 9 {
				t.Fatalf("the project lists %d runs, want 9", len(list))
			}

			// A failure group's runs, with paging.
			group, err := tg.st.GetFailureGroupByClassSignature(ctx, proj, FailureClassToolFailures, "sig-rl")
			if err != nil {
				t.Fatal(err)
			}
			for _, pg := range [][2]int{{200, 0}, {2, 1}, {3, 0}, {5, 10}} {
				list, err := tg.st.ListExecutionsByFailureGroup(ctx, group.GroupID, pg[0], pg[1])
				if err != nil {
					t.Fatal(err)
				}
				var want int64
				for _, e := range list {
					want += runListText(e)
				}
				size, err := tg.st.ListExecutionsByFailureGroupSize(ctx, group.GroupID, pg[0], pg[1])
				if err != nil || size.Rows != int64(len(list)) || size.TextBytes != want {
					t.Errorf("group runs %v: size %+v, %v; want %d rows, %d bytes", pg, size, err, len(list), want)
				}
			}

			// The key's runs, in a window.
			for _, c := range []struct {
				t1, t2 time.Time
				limit  int
			}{{time.Time{}, time.Time{}, 0}, {now.Add(2 * time.Minute), now.Add(6 * time.Minute), 1000}, {time.Time{}, time.Time{}, 2}} {
				list, err := tg.st.ListExecutionsByAPIKey(ctx, key, c.t1, c.t2, c.limit)
				if err != nil {
					t.Fatal(err)
				}
				var want int64
				for _, e := range list {
					want += runListText(e) + int64(strPtrLen(e.ParentExecutionID)+len(e.InputSummary)+len(e.OutputSummary))
				}
				size, err := tg.st.ListExecutionsByAPIKeySize(ctx, key, c.t1, c.t2, c.limit)
				if err != nil || size.Rows != int64(len(list)) || size.TextBytes != want {
					t.Errorf("key runs %+v: size %+v, %v; want %d rows, %d bytes", c, size, err, len(list), want)
				}
			}

			// The topology: every row the walk returns, before a run
			// reached twice is kept once.
			for _, c := range []struct {
				seed  int
				depth int
			}{{0, 8}, {5, 8}, {6, 1}, {3, 32}} {
				rows, err := tg.st.(topologyRowsReader).executionTopologyRows(ctx, proj, ids[c.seed], c.depth)
				if err != nil {
					t.Fatal(err)
				}
				var want int64
				for _, n := range rows {
					want += int64(len(n.ExecutionID) + strPtrLen(n.ParentExecutionID) + len(n.Status) + len(n.SDKLanguage) + strPtrLen(n.FailureGroupID))
				}
				size, err := tg.st.ExecutionTopologySize(ctx, proj, ids[c.seed], c.depth)
				if err != nil || size.Rows != int64(len(rows)) || size.TextBytes != want || len(rows) == 0 {
					t.Errorf("topology %+v: size %+v, %v; want %d rows, %d bytes", c, size, err, len(rows), want)
				}
			}

			// Cost by tenant, in a window and with a limit.
			for _, c := range []struct {
				since, until time.Time
				limit        int
			}{{time.Time{}, time.Time{}, 200}, {now.Add(time.Minute), now.Add(5 * time.Minute), 200}, {time.Time{}, time.Time{}, 2}, {time.Time{}, time.Time{}, 0}} {
				rows, err := tg.st.GetCostByTenant(ctx, proj, c.since, c.until, c.limit)
				if err != nil {
					t.Fatal(err)
				}
				var want int64
				for _, r := range rows {
					want += int64(len(r.TenantID))
				}
				size, err := tg.st.CostByTenantSize(ctx, proj, c.since, c.until, c.limit)
				if err != nil || size.Rows != int64(len(rows)) || size.TextBytes != want {
					t.Errorf("cost by tenant %+v: size %+v, %v; want %d rows, %d bytes", c, size, err, len(rows), want)
				}
			}

			// A webhook's deliveries, whose signature holds a crash
			// signature; another webhook's are not counted.
			for _, w := range []struct{ id, project string }{{"wh-rl-" + sfx, proj}, {"wh-rl-other-" + sfx, other}} {
				if err := tg.st.CreateProjectWebhook(ctx, &ProjectWebhook{WebhookID: w.id, ProjectID: w.project, Name: "n",
					URL: "https://hooks.example.com/x", Secret: "s", Enabled: true, CreatedAt: now}); err != nil {
					t.Fatal(err)
				}
				for i := 0; i < 6; i++ {
					if err := tg.st.RecordWebhookDelivery(ctx, &WebhookDelivery{WebhookID: w.id, ProjectID: w.project,
						FailureClass: "crashes", Signature: strings.Repeat("é", 100*i), GroupID: "grp",
						Attempt: 1, Status: "failed", Error: strings.Repeat("e", i), ResponseBody: "body",
						CreatedAt: now.Add(time.Duration(i) * time.Second)}); err != nil {
						t.Fatal(err)
					}
				}
			}
			for _, limit := range []int{0, 3, 50, 10_000} {
				list, err := tg.st.ListDeliveriesForWebhook(ctx, "wh-rl-"+sfx, limit)
				if err != nil {
					t.Fatal(err)
				}
				var want int64
				for _, d := range list {
					want += int64(len(d.DeliveryID) + len(d.WebhookID) + len(d.ProjectID) + len(d.FailureClass) + len(d.Signature) +
						len(d.GroupID) + len(d.Status) + len(d.Error) + len(d.ResponseBody))
				}
				size, err := tg.st.DeliveriesForWebhookSize(ctx, "wh-rl-"+sfx, limit)
				if err != nil || size.Rows != int64(len(list)) || size.TextBytes != want {
					t.Errorf("deliveries limit %d: size %+v, %v; want %d rows, %d bytes", limit, size, err, len(list), want)
				}
			}

			// The runs still in progress, by id alone, as the full read
			// finds them; another project's are not among them.
			for _, i := range []int{1, 4, 8} {
				if err := tg.st.UpdateExecution(ctx, &events.Execution{ExecutionID: ids[i], ProjectID: proj, Status: events.StatusStarted}); err != nil {
					t.Fatal(err)
				}
			}
			if err := tg.st.CreateExecution(ctx, &events.Execution{ExecutionID: "other-active-" + sfx, ProjectID: other,
				Status: events.StatusStarted, StartedAt: now}); err != nil {
				t.Fatal(err)
			}
			full, err := tg.st.ListActiveExecutionsByProject(ctx, proj)
			if err != nil {
				t.Fatal(err)
			}
			got, err := tg.st.ListActiveExecutionIDs(ctx, proj)
			if err != nil || len(got) != len(full) || len(got) != 3 {
				t.Fatalf("active ids %v, %v; want the %d the full read finds", got, err, len(full))
			}
			for i := range full {
				if got[i] != full[i].ExecutionID {
					t.Errorf("active id %d is %q, want %q", i, got[i], full[i].ExecutionID)
				}
			}
		})
	}
}
