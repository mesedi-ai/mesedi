package store

// Run and event ids are unique within a project, not across the server
// (migration 073, owner decision of 20 December 2026). Two projects can
// hold the same run id and the same event ids, each sees only its own,
// and each project's own resend rules are unchanged.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// twoProjectsOneRunID makes two projects that each start a run under the
// same id, with different content, and returns both projects and the id.
func twoProjectsOneRunID(t *testing.T, st Store) (projA, projB, run string, now time.Time) {
	t.Helper()
	ctx := context.Background()
	sfx := fmt.Sprintf("%d", time.Now().UnixNano())
	projA, projB, run, now = "proj-ida-"+sfx, "proj-idb-"+sfx, "exec-shared-"+sfx, time.Now().UTC().Truncate(time.Second)
	for _, p := range []string{projA, projB} {
		if err := st.CreateProject(ctx, &Project{ProjectID: p, Name: p, Tier: "hobby", CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	tenantA, tenantB := "tenant-a", "tenant-b"
	if created, err := st.CreateExecutionSent(ctx, &events.Execution{ExecutionID: run, ProjectID: projA, Status: events.StatusStarted,
		StartedAt: now, SDKVersion: "a", TenantID: &tenantA, InputSummary: "from A"}, "fp-start-a"); err != nil || !created {
		t.Fatalf("project A's start: %v %v", created, err)
	}
	if created, err := st.CreateExecutionSent(ctx, &events.Execution{ExecutionID: run, ProjectID: projB, Status: events.StatusStarted,
		StartedAt: now, SDKVersion: "b", TenantID: &tenantB, InputSummary: "from B"}, "fp-start-b"); err != nil || !created {
		t.Fatalf("project B's start under A's run id: %v %v, want a new run", created, err)
	}
	return projA, projB, run, now
}

// Two projects start a run and send events under the same ids; every
// read, write and clean-up of one project leaves the other's untouched.
func TestTheSameIDsInTwoProjectsAreKeptApart(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			projA, projB, run, now := twoProjectsOneRunID(t, c.st)
			ev := func(n int, content string) events.Event {
				return events.Event{EventID: fmt.Sprintf("%s-e%d", run, n), ExecutionID: run, EventType: events.EventTypeToolCall,
					Sequence: n, Timestamp: now, Payload: json.RawMessage(`{"tool_name":"` + content + `","status":"failed"}`)}
			}
			a1, b1 := ev(1, "from-a"), ev(1, "from-b")
			if ins, err := c.st.SaveEventsSent(ctx, projA, []events.Event{a1}, SentInfo{Sent: map[string]string{a1.EventID: "fp-a"}}); err != nil || !ins[a1.EventID] {
				t.Fatalf("project A's event: %v %v", ins, err)
			}
			if ins, err := c.st.SaveEventsSent(ctx, projB, []events.Event{b1, ev(2, "from-b")}, SentInfo{Sent: map[string]string{b1.EventID: "fp-b"}}); err != nil || !ins[b1.EventID] || len(ins) != 2 {
				t.Fatalf("project B's events under A's ids: %v %v", ins, err)
			}

			// Each project reads only its own run and events.
			for _, w := range []struct {
				proj, sdk, start, tool string
				events                 int
			}{{projA, "a", "fp-start-a", "from-a", 1}, {projB, "b", "fp-start-b", "from-b", 2}} {
				got, err := c.st.GetExecution(ctx, run, w.proj)
				if err != nil || got.ProjectID != w.proj || got.SDKVersion != w.sdk {
					t.Fatalf("%s's run: %+v %v", w.proj, got, err)
				}
				rs, err := c.st.GetRunStart(ctx, run, w.proj)
				if err != nil || rs == nil || rs.Sent != w.start || rs.ProjectID != w.proj {
					t.Fatalf("%s's start: %+v %v", w.proj, rs, err)
				}
				saved, err := c.st.ListEventsForExecution(ctx, run, w.proj)
				if err != nil || len(saved) != w.events {
					t.Fatalf("%s's events: %d %v, want %d", w.proj, len(saved), err, w.events)
				}
				for _, e := range saved {
					if !strings.Contains(string(e.Payload), w.tool) {
						t.Fatalf("%s reads another project's event: %s", w.proj, e.Payload)
					}
				}
				if n, err := c.st.CountEventsForExecution(ctx, run, w.proj); err != nil || n != w.events {
					t.Fatalf("%s's event count: %d %v", w.proj, n, err)
				}
				calls, err := c.st.ListAllToolCallPayloads(ctx, run, w.proj)
				if err != nil || len(calls) != w.events {
					t.Fatalf("%s's tool calls: %d %v", w.proj, len(calls), err)
				}
				for _, p := range calls {
					if !strings.Contains(string(p), w.tool) {
						t.Fatalf("%s reads another project's tool call: %s", w.proj, p)
					}
				}
				if failed, _, err := c.st.FindFirstFailedTool(ctx, run, w.proj); err != nil || failed != w.tool {
					t.Fatalf("%s's first failed tool: %q %v", w.proj, failed, err)
				}
				fps, err := c.st.SentFingerprints(ctx, w.proj, []string{a1.EventID})
				if err != nil || fps[a1.EventID] != "fp-"+w.sdk {
					t.Fatalf("%s's fingerprints: %v %v", w.proj, fps, err)
				}
			}
			if got, err := c.st.ExistingExecutionIDs(ctx, projB, []string{run, run + "-none"}); err != nil || len(got) != 1 || !got[run] {
				t.Fatalf("project B's existing runs: %v %v", got, err)
			}

			// Each project's own resend rules are unchanged.
			if ins, err := c.st.SaveEventsSent(ctx, projB, []events.Event{b1}, SentInfo{Sent: map[string]string{b1.EventID: "fp-b"}}); err != nil || len(ins) != 0 {
				t.Fatalf("project B's identical resend: inserted %v, %v; want none and no error", ins, err)
			}
			changed := ev(1, "changed")
			if _, err := c.st.SaveEventsSent(ctx, projB, []events.Event{changed}, SentInfo{Sent: map[string]string{b1.EventID: "fp-changed"}}); !errors.Is(err, ErrEventChanged) {
				t.Fatalf("project B's changed resend: got %v, want ErrEventChanged", err)
			}
			if err := c.st.CreateExecution(ctx, &events.Execution{ExecutionID: run, ProjectID: projB, Status: events.StatusStarted, StartedAt: now}); err == nil {
				t.Fatal("project B saved its own run id twice")
			}

			// Writes to project B's run leave project A's as it was.
			bRun, err := c.st.GetExecution(ctx, run, projB)
			if err != nil {
				t.Fatal(err)
			}
			end := now.Add(time.Minute)
			bRun.Status, bRun.EndedAt, bRun.OutputSummary = events.StatusCompleted, &end, "done in B"
			if err := c.st.UpdateExecution(ctx, bRun); err != nil {
				t.Fatal(err)
			}
			if err := c.st.SetExecutionCost(ctx, run, projB, 9.5); err != nil {
				t.Fatal(err)
			}
			if _, err := c.st.GroupCrashedExecution(ctx, run, projB, "crash in B"); err != nil {
				t.Fatal(err)
			}
			if err := c.st.SaveReportChainRows(ctx, []ReportChainRow{{EventID: b1.EventID, ExecutionID: run, ProjectID: projB,
				PrevHash: "p", Hash: "h-b", PayloadSHA256: "s"}}); err != nil {
				t.Fatal(err)
			}
			if err := c.st.SetReportChainStatus(ctx, ReportChainStatusRow{ExecutionID: run, ProjectID: projB, Status: "broken"}); err != nil {
				t.Fatal(err)
			}
			aRun, err := c.st.GetExecution(ctx, run, projA)
			if err != nil || aRun.Status != events.StatusStarted || aRun.OutputSummary != "" || aRun.EstimatedCostUSD != 0 ||
				(aRun.FailureGroupID != nil && *aRun.FailureGroupID != "") || aRun.InputSummary != "from A" {
				t.Fatalf("project A's run after B's writes: %+v %v", aRun, err)
			}
			if rows, err := c.st.ListReportChainRows(ctx, run, projA); err != nil || len(rows) != 0 {
				t.Fatalf("project A's chain rows after B's: %v %v", rows, err)
			}
			if signed, err := c.st.ExecutionHasSignedReports(ctx, run, projA); err != nil || signed {
				t.Fatalf("project A signed after B's chain rows: %v %v", signed, err)
			}
			if row, err := c.st.GetReportChainStatus(ctx, run, projA); !errors.Is(err, ErrNotFound) {
				t.Fatalf("project A's chain status after B's: %+v %v", row, err)
			}
			if got, err := c.st.ListReportChainStatuses(ctx, projA, []string{run}); err != nil || len(got) != 0 {
				t.Fatalf("project A's chain statuses: %v %v", got, err)
			}
			if rows, err := c.st.ListReportChainRows(ctx, run, projB); err != nil || len(rows) != 1 || rows[0].Hash != "h-b" {
				t.Fatalf("project B's chain rows: %v %v", rows, err)
			}

			// Clean-up and closing project B take nothing of project A's.
			if _, err := c.st.DeleteExecutionsOlderThan(ctx, projB, now.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			if _, err := c.st.GetExecution(ctx, run, projB); !errors.Is(err, ErrNotFound) {
				t.Fatalf("project B's run after its clean-up: %v", err)
			}
			if n, err := c.st.CountEventsForExecution(ctx, run, projA); err != nil || n != 1 {
				t.Fatalf("project A's events after B's clean-up: %d %v", n, err)
			}
			if err := c.st.DeleteProjectCascade(ctx, projB); err != nil {
				t.Fatal(err)
			}
			if got, err := c.st.GetExecution(ctx, run, projA); err != nil || got.ProjectID != projA {
				t.Fatalf("project A's run after B closed: %+v %v", got, err)
			}
			if saved, err := c.st.ListEventsForExecution(ctx, run, projA); err != nil || len(saved) != 1 || !strings.Contains(string(saved[0].Payload), "from-a") {
				t.Fatalf("project A's events after B closed: %v %v", saved, err)
			}
		})
	}
}

// The tables migration 073 rebuilds, with the column that orders rows.
var idTables = []struct{ name, order string }{
	{"executions", "execution_id"},
	{"events", "event_id"},
	{"execution_failure_groups", "execution_id"},
	{"execution_digests", "execution_id"},
	{"report_chain", "event_id"},
	{"report_chain_status", "execution_id"},
}

// migrationTarget is one database brought to the schema before
// migration 073, with a way to run 073 and read rows back.
type migrationTarget struct {
	name    string
	db      *sql.DB
	pg      bool
	migrate func() error
	reads   *int
}

func (m migrationTarget) q(s string) string {
	if !m.pg {
		return s
	}
	n := 0
	var b strings.Builder
	for _, r := range s {
		if r == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// snapshot reads every row of a table as column name to text.
func (m migrationTarget) snapshot(t *testing.T, table, order string) []map[string]string {
	t.Helper()
	// The text differs on every read, so Postgres plans each read afresh
	// rather than reuse a plan made before the migration changed the table.
	*m.reads++
	rows, err := m.db.Query(fmt.Sprintf(`SELECT * FROM %s ORDER BY %s -- read %d`, table, order, *m.reads))
	if err != nil {
		t.Fatalf("read %s: %v", table, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]string
	for rows.Next() {
		vals := make([]any, len(cols)) // any: every column of the row, whatever its type
		ptrs := make([]any, len(cols)) // any: Scan takes pointers of any type
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		row := make(map[string]string, len(cols)) // max: one entry per column of the table
		for i, col := range cols {
			switch v := vals[i].(type) {
			case nil:
				row[col] = "NULL"
			case []byte:
				row[col] = string(v)
			case time.Time:
				row[col] = v.UTC().Format(time.RFC3339Nano)
			default:
				row[col] = fmt.Sprint(v)
			}
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// preMigrationTargets returns SQLite, and Postgres when
// MESEDI_TEST_POSTGRES_DSN is set, each migrated to just before 073.
// Version 73 is recorded as applied before the store opens, so the
// store's own runner stops before it; deleting the record and running
// the runner again applies 073 exactly as an upgrade does.
//
// Versions 75 and 77 to 80 are held back with it: they add columns to
// the runs table, which 073 rebuilds on SQLite with the columns that
// table has at 073. Applied before 073 here, those columns would be lost
// to the rebuild, which no upgrade can do, since all of them always run
// after 073.
func preMigrationTargets(t *testing.T) []migrationTarget {
	t.Helper()
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	path := filepath.Join(t.TempDir(), "pre073.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP);
		INSERT INTO schema_migrations (version) VALUES (73), (75), (77), (78), (79), (80)`); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	sq, err := OpenSQLite("file:"+path, logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sq.Close() })
	targets := []migrationTarget{{name: "sqlite", db: sq.db.DB, reads: new(int), migrate: func() error {
		if _, err := sq.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version IN (73, 75, 77, 78, 79, 80)`); err != nil {
			return err
		}
		return sq.applyMigrations(ctx)
	}}}

	dsn := os.Getenv("MESEDI_TEST_POSTGRES_DSN")
	if dsn == "" {
		return targets
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	dbName := fmt.Sprintf("pre073_%d", time.Now().UnixNano())
	if _, err := admin.Exec(`CREATE DATABASE ` + dbName); err != nil {
		t.Fatalf("create database: %v", err)
	}
	u, err := url.Parse(dsn)
	if err != nil || u.Scheme == "" {
		t.Fatalf("MESEDI_TEST_POSTGRES_DSN is not a URL, so this test cannot name a fresh database: %v", err)
	}
	u.Path = "/" + dbName
	fresh := u.String()
	seed, err := sql.Open("pgx", fresh)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Exec(`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW())`); err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Exec(`INSERT INTO schema_migrations (version) VALUES (73), (75), (77), (78), (79), (80)`); err != nil {
		t.Fatal(err)
	}
	_ = seed.Close()
	pg, err := OpenPostgres(fresh, logger)
	if err != nil {
		t.Fatalf("open the pre-073 database: %v", err)
	}
	t.Cleanup(func() {
		_ = pg.Close()
		_, _ = admin.Exec(`DROP DATABASE IF EXISTS ` + dbName)
	})
	return append(targets, migrationTarget{name: "postgres", db: pg.db.DB, pg: true, reads: new(int), migrate: func() error {
		if _, err := pg.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version IN (73, 75, 77, 78, 79, 80)`); err != nil {
			return err
		}
		return pg.applyMigrations(ctx)
	}})
}

// Migration 073 keeps every row and every column of each table it
// rebuilds, fills each event's and each problem-group link's project
// from its run, and then lets a second project use the same ids.
func TestMigration073KeepsEveryRowAndColumn(t *testing.T) {
	for _, m := range preMigrationTargets(t) {
		t.Run(m.name, func(t *testing.T) {
			ctx := context.Background()
			at := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
			ts := func(sec int) any { // any: SQLite keeps the text it is given, Postgres a time
				v := at.Add(time.Duration(sec) * time.Second)
				if m.pg {
					return v
				}
				return v.Format("2006-01-02 15:04:05.000000000+00:00")
			}
			exec := func(q string, args ...any) { // any: query arguments of mixed types
				t.Helper()
				if _, err := m.db.ExecContext(ctx, m.q(q), args...); err != nil {
					t.Fatalf("%v\n%s", err, q)
				}
			}
			for _, p := range []string{"proj-m1", "proj-m2"} {
				exec(`INSERT INTO projects (project_id, name) VALUES (?, ?)`, p, "name "+p)
			}
			exec(`INSERT INTO checkpoints (seq, format, prev_checkpoint_hash, prev_log_entry_id, interval_start, interval_end, tenant_leaf_count,
				merkle_root, cumulative_count, created_at_unattested, hash, anchored_at, log_entry_id, ledger_backend, leaf_preimage, anchor_proof_json, anchor_kind)
				VALUES (?, 'f', 'prev', 'ple', ?, ?, 2, 'root', 2, ?, 'cp-hash', ?, 'le', 'lb', 'lp', '{}', 'k')`,
				7, ts(0), ts(3600), ts(3601), ts(3602))
			exec(`INSERT INTO failure_groups (group_id, project_id, failure_class, signature, first_seen, last_seen, event_count, affected_executions,
				cost_wasted_usd, sample_execution_id, analysis_markdown, analyzed_at, analysis_model, severity_hint, resolved_at, resolved_by, analysis_playbook_signature)
				VALUES ('grp-1', 'proj-m1', 'crash', 'sig', 'fs', 'ls', 3, 2, 1.5, 'run-1', 'md', ?, 'model', 'high', ?, 'who', 'pbs')`, ts(10), ts(11))
			for i, r := range []struct{ id, proj, parent string }{{"run-1", "proj-m1", ""}, {"run-2", "proj-m1", "run-1"}, {"run-3", "proj-m2", "run-1"}} {
				var parent any // any: NULL or the parent's id
				if r.parent != "" {
					parent = r.parent
				}
				exec(`INSERT INTO executions (execution_id, project_id, parent_execution_id, status, started_at, ended_at, duration_ms, total_tokens_in,
					total_tokens_out, estimated_cost_usd, input_summary, output_summary, crash_signature, sdk_version, sdk_language, created_at,
					failure_group_id, tenant_id, paused_at, total_paused_ms, pause_count, api_key_id, sealed_at, sent_sha256)
					VALUES (?, ?, ?, 'completed', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
					r.id, r.proj, parent, ts(i), ts(i+60), 60000+i, 100+i, 200+i, 0.25+float64(i), "in "+r.id, "out "+r.id, "crash "+r.id,
					"1."+r.id, "go", ts(i+1), "grp-1", "tenant "+r.id, ts(i+2), 5+i, 1+i, "key "+r.id, ts(i+3), "fp "+r.id)
				for n := 1; n <= 2; n++ {
					after := n == 2
					exec(`INSERT INTO events (event_id, execution_id, event_type, sequence, timestamp, duration_ms, payload, created_at, after_digest, sent_sha256)
						VALUES (?, ?, 'tool_call', ?, ?, ?, ?, ?, ?, ?)`,
						fmt.Sprintf("%s-e%d", r.id, n), r.id, n, ts(i*10+n), 10*n, fmt.Sprintf(`{"tool_name":"t%d","run":"%s"}`, n, r.id), ts(i*10+n+1), after, "efp "+r.id)
					exec(`INSERT INTO report_chain (event_id, execution_id, project_id, prev_hash, hash, payload_sha256, key_id, signature, recorded_at)
						VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
						fmt.Sprintf("%s-e%d", r.id, n), r.id, r.proj, "prev", fmt.Sprintf("h-%s-%d", r.id, n), "psha", "kid", "sig", "rec")
				}
				exec(`INSERT INTO execution_failure_groups (execution_id, group_id, is_primary, classified_at) VALUES (?, 'grp-1', ?, ?)`, r.id, i == 0, ts(i+20))
				exec(`INSERT INTO execution_digests (execution_id, project_id, checkpoint_seq, position, root, leaf_count, algorithm, created_at)
					VALUES (?, ?, 7, ?, ?, 2, 'v2', ?)`, r.id, r.proj, i, "root "+r.id, ts(i+30))
				exec(`INSERT INTO report_chain_status (execution_id, project_id, status, detail, end_hash, end_key_id, end_signature, checked_at)
					VALUES (?, ?, 'ok', 'd', 'eh', 'ek', 'es', 'ca')`, r.id, r.proj)
			}

			before := map[string][]map[string]string{} // max: one entry per rebuilt table
			for _, tb := range idTables {
				before[tb.name] = m.snapshot(t, tb.name, tb.order)
				if len(before[tb.name]) == 0 {
					t.Fatalf("no rows seeded in %s", tb.name)
				}
			}
			if err := m.migrate(); err != nil {
				t.Fatalf("migration 073: %v", err)
			}
			projectOf := map[string]string{"run-1": "proj-m1", "run-2": "proj-m1", "run-3": "proj-m2"} // max: the three seeded runs
			for _, tb := range idTables {
				after := m.snapshot(t, tb.name, tb.order)
				if len(after) != len(before[tb.name]) {
					t.Fatalf("%s: %d rows before, %d after", tb.name, len(before[tb.name]), len(after))
				}
				for i, row := range before[tb.name] {
					for col, v := range row {
						if after[i][col] != v {
							t.Fatalf("%s row %d column %s: %q before, %q after", tb.name, i, col, v, after[i][col])
						}
					}
					var added []string
					for col := range after[i] {
						if _, had := row[col]; !had {
							added = append(added, col)
						}
					}
					sort.Strings(added)
					wantAdded := []string(nil)
					if tb.name == "events" || tb.name == "execution_failure_groups" {
						wantAdded = []string{"project_id"}
					}
					// Migrations 075 and 077 to 080 run after 073 in the
					// same upgrade and add where a run's checks stand, who
					// runs them, which save they finished for, when content
					// last arrived after the run's end, what the last
					// finished checks read, and the stop kept on the run.
					if tb.name == "executions" {
						wantAdded = []string{"checks_attempted_at", "checks_attempts", "checks_content_at", "checks_finished_at", "checks_finished_save", "checks_holder", "checks_input", "checks_last_input", "stop_delivered_at", "stop_reason", "stop_requested_at"}
					}
					if !reflect.DeepEqual(added, wantAdded) {
						t.Fatalf("%s gained columns %v, want %v", tb.name, added, wantAdded)
					}
					if after[i]["project_id"] != projectOf[after[i]["execution_id"]] {
						t.Fatalf("%s row %d: project %q for run %s, want %q", tb.name, i, after[i]["project_id"], after[i]["execution_id"], projectOf[after[i]["execution_id"]])
					}
				}
			}

			// After the migration a second project uses the same run and
			// event ids, and the tool_events view reads each project's own.
			exec(`INSERT INTO executions (execution_id, project_id, status, started_at) VALUES ('run-1', 'proj-m2', 'started', ?)`, ts(500))
			exec(`INSERT INTO events (event_id, project_id, execution_id, event_type, sequence, timestamp, payload) VALUES ('run-1-e1', 'proj-m2', 'run-1', 'tool_call', 1, ?, '{"tool_name":"other"}')`, ts(501))
			exec(`INSERT INTO report_chain (event_id, execution_id, project_id, prev_hash, hash, payload_sha256, recorded_at) VALUES ('run-1-e1', 'run-1', 'proj-m2', 'p', 'h', 's', 'r')`)
			exec(`INSERT INTO report_chain_status (execution_id, project_id, status, checked_at) VALUES ('run-1', 'proj-m2', 'ok', 'c')`)
			exec(`INSERT INTO execution_failure_groups (execution_id, project_id, group_id, classified_at) VALUES ('run-1', 'proj-m2', 'grp-1', ?)`, ts(502))
			exec(`INSERT INTO execution_digests (execution_id, project_id, checkpoint_seq, position, root, leaf_count, algorithm, created_at) VALUES ('run-1', 'proj-m2', 7, 9, 'r', 1, 'v2', ?)`, ts(503))
			var tool string
			if err := m.db.QueryRowContext(ctx, m.q(`SELECT payload FROM tool_events WHERE project_id = ? AND execution_id = 'run-1'`), "proj-m2").Scan(&tool); err != nil || !strings.Contains(tool, "other") {
				t.Fatalf("tool_events for the second project: %q %v", tool, err)
			}
			if _, err := m.db.ExecContext(ctx, m.q(`INSERT INTO events (event_id, project_id, execution_id, event_type, sequence, timestamp) VALUES ('x', 'proj-m2', 'run-2', 'tool_call', 1, ?)`), ts(504)); err == nil {
				t.Fatal("an event was saved for a run its project does not have")
			}
			if !m.pg {
				var fk int
				if err := m.db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
					t.Fatalf("link checks after 073: %d %v", fk, err)
				}
				rows, err := m.db.Query(`PRAGMA foreign_key_check`)
				if err != nil {
					t.Fatal(err)
				}
				if rows.Next() {
					t.Fatal("a link check fails after 073")
				}
				rows.Close()
			}
			// Running it again changes nothing.
			if err := m.migrate(); err != nil {
				t.Fatalf("migration 073 again: %v", err)
			}
			if n := len(m.snapshot(t, "events", "project_id, event_id")); n != len(before["events"])+1 {
				t.Fatalf("events after a second run: %d", n)
			}
		})
	}
}
