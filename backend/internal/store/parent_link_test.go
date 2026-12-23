package store

// Migration 070: a run's parent link is kept as sent with no rule that
// the parent exists (owner decision, 18 December 2026).

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

func sqliteNames(t *testing.T, s *SQLiteStore, kind string) []string {
	t.Helper()
	rows, err := s.db.Query(`SELECT name || ':' || COALESCE(sql, '') FROM sqlite_master WHERE type = ? AND tbl_name = 'executions'`, kind)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Running the SQLite rebuild over a table that holds runs, events and
// parent links keeps every row and index, and turns link checks back on.
func TestTheParentLinkRebuildKeepsEveryRowAndIndex(t *testing.T) {
	ctx := context.Background()
	s, err := OpenSQLite(":memory:", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UTC()
	if err := s.CreateProject(ctx, &Project{ProjectID: "p1", Name: "p", Tier: "hobby", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	parent := "exec-parent"
	tenant := "t1"
	if err := s.CreateExecution(ctx, &events.Execution{ExecutionID: parent, ProjectID: "p1", Status: events.StatusStarted, StartedAt: now, TenantID: &tenant, SDKVersion: "1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateExecutionSent(ctx, &events.Execution{ExecutionID: "exec-child", ProjectID: "p1", ParentExecutionID: &parent, Status: events.StatusStarted, StartedAt: now}, "fp-child"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveEvents(ctx, "p1", []events.Event{{EventID: "evt-1", ExecutionID: "exec-child", EventType: events.EventTypeToolCall, Sequence: 1, Timestamp: now, Payload: json.RawMessage(`{"a":1}`)}}); err != nil {
		t.Fatal(err)
	}
	beforeIdx := sqliteNames(t, s, "index")
	// Every index the runs table has is there (migration 071 added the
	// parent link's, 075 the one over runs awaiting their checks).
	want := []string{"idx_executions_api_key_started", "idx_executions_checks_unfinished", "idx_executions_failure_group", "idx_executions_parent_link", "idx_executions_paused_at",
		"idx_executions_project_started", "idx_executions_project_tenant", "idx_executions_sealed_at",
		"idx_executions_status", "idx_executions_unsealed", "sqlite_autoindex_executions_1"}
	if len(beforeIdx) != len(want) {
		t.Fatalf("indexes %v, want %v", beforeIdx, want)
	}
	for i := range want {
		if !strings.HasPrefix(beforeIdx[i], want[i]+":") {
			t.Fatalf("index %d is %q, want %s", i, beforeIdx[i], want[i])
		}
	}
	var beforeRows int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM executions`).Scan(&beforeRows); err != nil {
		t.Fatal(err)
	}

	// Migration 070 runs again through the store's own runner, with the
	// ones after it as an upgrade runs them, so a runner that wrapped
	// files in a transaction or used another connection, which would make
	// its rebuild delete every event, fails.
	if _, err := s.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version >= 70`); err != nil {
		t.Fatal(err)
	}
	if err := s.applyMigrations(ctx); err != nil {
		t.Fatal(err)
	}

	var afterRows, fkOn int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM executions`).Scan(&afterRows); err != nil || afterRows != beforeRows {
		t.Fatalf("rows %d -> %d (%v)", beforeRows, afterRows, err)
	}
	if err := s.db.QueryRow(`PRAGMA foreign_keys`).Scan(&fkOn); err != nil || fkOn != 1 {
		t.Fatalf("link checks after the rebuild: %d %v", fkOn, err)
	}
	if after := sqliteNames(t, s, "index"); len(after) != len(beforeIdx) {
		t.Fatalf("indexes %v -> %v", beforeIdx, after)
	} else {
		for i := range after {
			if after[i] != beforeIdx[i] {
				t.Fatalf("index changed: %q -> %q", beforeIdx[i], after[i])
			}
		}
	}
	child, err := s.GetExecution(ctx, "exec-child", "p1")
	if err != nil || child.ParentExecutionID == nil || *child.ParentExecutionID != parent {
		t.Fatalf("child: %+v %v", child, err)
	}
	if rs, err := s.GetRunStart(ctx, "exec-child", "p1"); err != nil || rs.Sent != "fp-child" {
		t.Fatalf("start: %+v %v", rs, err)
	}
	if n, err := s.CountEventsForExecution(ctx, "exec-child", "p1"); err != nil || n != 1 {
		t.Fatalf("events: %d %v", n, err)
	}
	rows, err := s.db.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatal(err)
	}
	if rows.Next() {
		t.Fatal("a link check fails after the rebuild")
	}
	rows.Close()
	// Events still need their run: a link check on them is back on.
	if err := s.SaveEvents(ctx, "p1", []events.Event{{EventID: "evt-x", ExecutionID: "exec-none", EventType: events.EventTypeToolCall, Sequence: 1, Timestamp: now, Payload: json.RawMessage(`{}`)}}); err == nil {
		t.Fatal("an event for a missing run was saved")
	}
}

// A parent in another project, or one that never arrived, is kept as
// sent; it blocks neither project's clean-up nor deletion, and an old
// parent with a young child is cleaned up.
func TestAParentLinkBlocksNoCleanUp(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			projA, runA, now := refusalFixture(t, c.st)
			projB, _, _ := refusalFixture(t, c.st)
			old := now.Add(-48 * time.Hour)
			oldParent := runA + "-old"
			missing := runA + "-never"
			for _, e := range []*events.Execution{
				{ExecutionID: oldParent, ProjectID: projA, Status: events.StatusStarted, StartedAt: old},
				{ExecutionID: runA + "-young", ProjectID: projA, ParentExecutionID: &oldParent, Status: events.StatusStarted, StartedAt: now},
				{ExecutionID: runA + "-orphan", ProjectID: projA, ParentExecutionID: &missing, Status: events.StatusStarted, StartedAt: now},
				{ExecutionID: runA + "-b", ProjectID: projB, ParentExecutionID: &runA, Status: events.StatusStarted, StartedAt: now},
			} {
				if err := c.st.CreateExecution(ctx, e); err != nil {
					t.Fatalf("%s: %v", e.ExecutionID, err)
				}
			}
			if n, err := c.st.DeleteExecutionsOlderThan(ctx, projA, now.Add(-24*time.Hour)); err != nil || n != 1 {
				t.Fatalf("clean-up: deleted %d, %v; want the old parent", n, err)
			}
			if err := c.st.DeleteProjectCascade(ctx, projA); err != nil {
				t.Fatalf("deleting project A while B links to its run: %v", err)
			}
			if b, err := c.st.GetExecution(ctx, runA+"-b", projB); err != nil || b == nil || b.ParentExecutionID == nil || *b.ParentExecutionID != runA {
				t.Fatalf("project B's run: %+v %v", b, err)
			}
		})
	}
}
