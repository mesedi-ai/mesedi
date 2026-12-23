package store

// The sizes measured before the reads that return client text
// (store_text_lists.go), on SQLite and on Postgres: each equals the
// bytes of text in exactly the rows its read returns, counted in bytes,
// with the read's filters and limits, and never another project's or
// organization's rows.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest"
	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

func classesText(classes []string) int {
	if len(classes) == 0 {
		return 0
	}
	b, _ := json.Marshal(classes)
	return len(b)
}

func TestTextListSizesMatchTheirReadsOnBothDatabases(t *testing.T) {
	sq, err := OpenSQLite(":memory:", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = sq.Close() })
	pg := newTestPostgresStore(t)
	for _, tg := range []struct {
		name string
		st   Store
		db   *sql.DB
		ph   func(n int) string
	}{
		{"sqlite", sq, sq.db.DB, func(int) string { return "?" }},
		{"postgres", pg, pg.db.DB, func(n int) string { return fmt.Sprintf("$%d", n) }},
	} {
		t.Run(tg.name, func(t *testing.T) {
			ctx := context.Background()
			sfx := fmt.Sprintf("%d", time.Now().UnixNano())
			proj, other := "proj-tl-"+sfx, "proj-tl-other-"+sfx
			now := time.Now().UTC().Truncate(time.Second)
			for _, p := range []string{proj, other} {
				if err := tg.st.CreateProject(ctx, &Project{ProjectID: p, Name: p, Tier: "hobby", CreatedAt: now}); err != nil {
					t.Fatal(err)
				}
			}
			long := func(n int) string { return strings.Repeat("é<", n) }
			for i := 0; i < 4; i++ {
				for _, p := range []string{proj, other} {
					tag := fmt.Sprintf("%s-%s-%d", p, sfx, i)
					if err := tg.st.CreateAPIKey(ctx, &APIKey{KeyID: "key-" + tag, ProjectID: p, KeyHash: "hash-" + tag,
						KeyPrefix: "msd_" + fmt.Sprint(i), Name: long(30 * i), Role: "read"}); err != nil {
						t.Fatal(err)
					}
					if err := tg.st.CreateProjectWebhook(ctx, &ProjectWebhook{WebhookID: "wh-" + tag, ProjectID: p, Name: long(20 * i),
						URL: "https://hooks.example.com/" + long(10*i), Secret: "secret-" + long(i), AuthToken: long(3 * i),
						EnabledClasses: []string{"crashes", long(i + 1)}, Enabled: i != 2, CreatedAt: now.Add(time.Duration(i) * time.Second)}); err != nil {
						t.Fatal(err)
					}
					if err := tg.st.UpsertToolContractPinBy(ctx, p, "tool-"+long(25*i), "description", fmt.Sprintf("%064d", i),
						PinMaker{Kind: PinMadeByAPIKey, ID: "key-" + long(i)}); err != nil {
						t.Fatal(err)
					}
					if err := tg.st.CreateAuditEvent(ctx, &AuditEvent{EventID: "ev-" + tag, ProjectID: p, ActorKeyID: "k",
						ActorKeyName: long(5 * i), Action: "webhook.create", TargetType: "webhook", TargetID: long(7 * i),
						MetadataJSON: `{"n":"` + long(40*i) + `"}`, CreatedAt: now.Add(time.Duration(i) * time.Second)}); err != nil {
						t.Fatal(err)
					}
				}
				run := fmt.Sprintf("run-tl-%s-%d", sfx, i)
				if err := tg.st.CreateExecution(ctx, &events.Execution{ExecutionID: run, ProjectID: proj,
					Status: events.StatusCrashed, StartedAt: now}); err != nil {
					t.Fatal(err)
				}
				if _, err := tg.st.GroupToolFailure(ctx, run, proj, "sig-"+long(50*i)); err != nil {
					t.Fatal(err)
				}
			}

			// API keys.
			keys, err := tg.st.ListAPIKeysForProject(ctx, proj)
			if err != nil {
				t.Fatal(err)
			}
			var want int64
			for _, k := range keys {
				want += int64(len(k.KeyID) + len(k.ProjectID) + len(k.KeyPrefix) + len(k.Name) + len(k.Scope) + len(k.ExpiresAt) + len(k.Source) + len(k.Role))
			}
			if size, err := tg.st.APIKeysForProjectSize(ctx, proj); err != nil || size.Rows != int64(len(keys)) || size.TextBytes != want || len(keys) != 4 {
				t.Errorf("api keys: size %+v, %v; want %d rows, %d bytes", size, err, len(keys), want)
			}

			// Webhooks, all and enabled.
			hooks, err := tg.st.ListProjectWebhooksForProject(ctx, proj)
			if err != nil {
				t.Fatal(err)
			}
			want = 0
			for _, w := range hooks {
				want += int64(len(w.WebhookID) + len(w.ProjectID) + len(w.Name) + len(w.URL) + classesText(w.EnabledClasses) +
					len(w.SeverityFilter) + len(w.RecurrenceMode))
			}
			if size, err := tg.st.ProjectWebhooksSize(ctx, proj); err != nil || size.Rows != int64(len(hooks)) || size.TextBytes != want || len(hooks) != 4 {
				t.Errorf("webhooks: size %+v, %v; want %d rows, %d bytes", size, err, len(hooks), want)
			}
			enabled, err := tg.st.ListEnabledProjectWebhooks(ctx, proj)
			if err != nil {
				t.Fatal(err)
			}
			want = 0
			for _, w := range enabled {
				want += int64(len(w.WebhookID) + len(w.ProjectID) + len(w.Name) + len(w.URL) + len(w.Secret) + len(w.AuthToken) +
					classesText(w.EnabledClasses) + len(w.SeverityFilter) + len(w.RecurrenceMode))
			}
			if size, err := tg.st.EnabledProjectWebhooksSize(ctx, proj); err != nil || size.Rows != int64(len(enabled)) || size.TextBytes != want || len(enabled) != 3 {
				t.Errorf("enabled webhooks: size %+v, %v; want %d rows, %d bytes", size, err, len(enabled), want)
			}

			// Tool pins.
			pins, err := tg.st.ListToolContractPins(ctx, proj)
			if err != nil {
				t.Fatal(err)
			}
			want = 0
			for _, p := range pins {
				want += int64(len(p.ProjectID) + len(p.ToolName) + len(p.Kind) + len(p.PinnedHash) +
					len(p.MadeByKind) + len(p.MadeByID) + len(p.ConfirmedBy))
			}
			if size, err := tg.st.ToolContractPinsSize(ctx, proj); err != nil || size.Rows != int64(len(pins)) || size.TextBytes != want || len(pins) != 4 {
				t.Errorf("tool pins: size %+v, %v; want %d rows, %d bytes", size, err, len(pins), want)
			}

			// The audit log, with its limit and its default.
			for _, limit := range []int{0, 2, 100} {
				evs, err := tg.st.ListAuditEventsByProject(ctx, proj, limit)
				if err != nil {
					t.Fatal(err)
				}
				want = 0
				for _, e := range evs {
					want += int64(len(e.EventID) + len(e.ProjectID) + len(e.ActorKeyID) + len(e.ActorKeyName) + len(e.ActorEmail) +
						len(e.Action) + len(e.TargetType) + len(e.TargetID) + len(e.MetadataJSON) + len(e.ProjectNameSnapshot))
				}
				if size, err := tg.st.AuditEventsByProjectSize(ctx, proj, limit); err != nil || size.Rows != int64(len(evs)) || size.TextBytes != want {
					t.Errorf("audit log limit %d: size %+v, %v; want %d rows, %d bytes", limit, size, err, len(evs), want)
				}
			}

			// Failure groups, with search, paging and resolved ones.
			for _, opts := range []ListFailureGroupsOpts{{Limit: 1000, IncludeResolved: true}, {Limit: 2, Offset: 1}, {Q: "sig-é", Limit: 10}, {Limit: 10, Offset: 10}} {
				groups, err := tg.st.ListFailureGroups(ctx, proj, opts)
				if err != nil {
					t.Fatal(err)
				}
				want = 0
				for _, g := range groups {
					want += int64(len(g.GroupID) + len(g.ProjectID) + len(g.FailureClass) + len(g.Signature) + len(g.SampleExecutionID))
					for _, p := range []*string{g.AnalysisMarkdown, g.AnalysisModel, g.AnalysisPlaybookSignature, g.SeverityHint, g.ResolvedBy} {
						want += int64(strPtrLen(p))
					}
				}
				if opts.Limit == 1000 && len(groups) != 4 {
					t.Fatalf("fixture: %d failure groups, want 4", len(groups))
				}
				if size, err := tg.st.FailureGroupsSize(ctx, proj, opts); err != nil || size.Rows != int64(len(groups)) || size.TextBytes != want {
					t.Errorf("failure groups %+v: size %+v, %v; want %d rows, %d bytes", opts, size, err, len(groups), want)
				}
			}

			// Invites, pending and all, of one organization.
			for _, org := range []string{"org-tl-" + sfx, "org-tl-other-" + sfx} {
				if err := tg.st.CreateOrganization(ctx, &Organization{OrgID: org, Name: org, CreatedByUserID: "u", CreatedAt: now, UpdatedAt: now}); err != nil {
					t.Fatal(err)
				}
				for i := 0; i < 3; i++ {
					expires := now.Add(time.Hour)
					if i == 2 {
						expires = now.Add(-time.Hour)
					}
					if err := tg.st.CreateOrganizationInvite(ctx, &OrganizationInvite{InviteID: fmt.Sprintf("inv-%s-%d", org, i), OrgID: org,
						Email: long(15*i+1) + "@example.com", Role: "read", Token: fmt.Sprintf("tok-%s-%d", org, i),
						InvitedByUserID: "u", ExpiresAt: expires}); err != nil {
						t.Fatal(err)
					}
				}
			}
			for _, pending := range []bool{true, false} {
				invites, err := tg.st.ListOrganizationInvites(ctx, "org-tl-"+sfx, pending)
				if err != nil {
					t.Fatal(err)
				}
				want = 0
				for _, inv := range invites {
					want += int64(len(inv.InviteID) + len(inv.OrgID) + len(inv.Email) + len(inv.Role) + len(inv.InvitedByUserID) + len(inv.AcceptedByUserID))
				}
				if size, err := tg.st.OrganizationInvitesSize(ctx, "org-tl-"+sfx, pending); err != nil || size.Rows != int64(len(invites)) || size.TextBytes != want {
					t.Errorf("invites pending=%v: size %+v, %v; want %d rows, %d bytes", pending, size, err, len(invites), want)
				}
			}

			// The runs sealed in an hour, and a checkpoint's stored
			// digests written as the anchoring writes them.
			for _, p := range []string{proj, other} {
				for i := 0; i < 3; i++ {
					run := fmt.Sprintf("sealed-%s-%s-%d", long(20*i), p, i)
					if err := tg.st.CreateExecution(ctx, &events.Execution{ExecutionID: run, ProjectID: p, Status: events.StatusCompleted, StartedAt: now}); err != nil {
						t.Fatal(err)
					}
					if _, err := tg.db.ExecContext(ctx, fmt.Sprintf("UPDATE executions SET sealed_at = %s WHERE project_id = %s AND execution_id = %s",
						tg.ph(1), tg.ph(2), tg.ph(3)), now.Add(time.Duration(i)*time.Minute), p, run); err != nil {
						t.Fatal(err)
					}
				}
			}
			cp, leaf, stored := digestChain(t, cascadeTarget{name: tg.name, db: tg.db, st: tg.st, postgre: tg.name == "postgres"})
			if err := tg.st.InsertCheckpointWithDigests(ctx, cp, []attest.TenantLeaf{leaf}, map[string][]ExecutionDigest{leaf.ProjectID: stored}); err != nil {
				t.Fatal(err)
			}
			if size, err := tg.st.ExecutionDigestsSize(ctx, proj, cp.Seq); err != nil || size != (ListSize{}) {
				t.Errorf("another project's stored digests were measured: %+v, %v", size, err)
			}
			digests, err := tg.st.ListExecutionDigests(ctx, leaf.ProjectID, cp.Seq)
			if err != nil {
				t.Fatal(err)
			}
			want = 0
			for _, d := range digests {
				want += int64(len(d.ExecutionID) + len(d.ProjectID) + len(d.Root) + len(d.Algorithm))
			}
			if size, err := tg.st.ExecutionDigestsSize(ctx, leaf.ProjectID, cp.Seq); err != nil || size.Rows != int64(len(digests)) || size.TextBytes != want || len(digests) != 3 {
				t.Errorf("stored digests: size %+v, %v; want %d rows, %d bytes", size, err, len(digests), want)
			}
			for _, w := range [][2]time.Time{{now, now.Add(time.Hour)}, {now.Add(time.Minute), now.Add(2 * time.Minute)}} {
				ids, err := tg.st.ListSealedExecutionIDs(ctx, proj, w[0], w[1])
				if err != nil {
					t.Fatal(err)
				}
				want = 0
				for _, id := range ids {
					want += int64(len(id))
				}
				if size, err := tg.st.SealedExecutionIDsSize(ctx, proj, w[0], w[1]); err != nil || size.Rows != int64(len(ids)) || size.TextBytes != want || len(ids) == 0 {
					t.Errorf("sealed ids %v: size %+v, %v; want %d rows, %d bytes", w, size, err, len(ids), want)
				}
			}
			if _, err := tg.st.SealedExecutionIDsSize(ctx, proj, now, now); err == nil {
				t.Error("an empty sealed range was measured; the read refuses it")
			}

			// The request log of one key, in a window, with its limit.
			key := "key-rl-" + sfx
			for i := 0; i < 6; i++ {
				for _, k := range []string{key, "key-rl-other-" + sfx} {
					if err := tg.st.CreateRequestLog(ctx, &RequestLog{ProjectID: proj, APIKeyID: k, IPAddress: "203.0.113." + fmt.Sprint(i),
						Method: "GET", Path: "/executions/" + long(60*i+1), StatusCode: 200,
						ReceivedAt: now.Add(time.Duration(i) * time.Minute)}); err != nil {
						t.Fatal(err)
					}
				}
			}
			for _, f := range []RequestLogFilter{{APIKeyID: key, Limit: 5000}, {APIKeyID: key, Limit: 2},
				{APIKeyID: key, T1: now.Add(2 * time.Minute), T2: now.Add(4 * time.Minute), Limit: 10}} {
				rows, err := tg.st.ListRequestLog(ctx, f)
				if err != nil {
					t.Fatal(err)
				}
				want = 0
				for _, r := range rows {
					want += int64(len(r.ProjectID) + len(r.APIKeyID) + len(r.IPAddress) + len(r.Method) + len(r.Path))
				}
				if size, err := tg.st.RequestLogSize(ctx, f); err != nil || size.Rows != int64(len(rows)) || size.TextBytes != want || len(rows) == 0 {
					t.Errorf("request log %+v: size %+v, %v; want %d rows, %d bytes", f, size, err, len(rows), want)
				}
			}
			if _, err := tg.st.RequestLogSize(ctx, RequestLogFilter{}); err == nil {
				t.Error("a request log with no key was measured; the read refuses it")
			}
		})
	}
}
