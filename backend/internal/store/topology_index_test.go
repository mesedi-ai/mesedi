package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// The walk down a run tree on Postgres looks children up through the
// parent link's index, never by reading every run of the project, even
// when one run has many children, which tempts the planner into reading
// them all. A fresh table of its own gives the planner the statistics
// that caused it (measured: a tree 32 deep took 2.3 s on 390,000 runs).
func TestTheTreeWalkUsesTheParentLinkIndex(t *testing.T) {
	var pg *PostgresStore
	for _, c := range cascadeTargets(t) {
		if c.postgre {
			pg = c.st.(*PostgresStore)
		}
	}
	if pg == nil {
		t.Skip("MESEDI_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	conn, err := pg.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	schema := fmt.Sprintf("walk_%d", time.Now().UnixNano())
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%.60s: %v", q, err)
		}
	}
	exec(`CREATE SCHEMA ` + schema)
	defer func() { _, _ = conn.ExecContext(ctx, `DROP SCHEMA `+schema+` CASCADE`) }()
	defer func() { _, _ = conn.ExecContext(ctx, `SET search_path TO DEFAULT`) }()
	// The copy keeps every index, the parent link's hash index included,
	// under names Postgres gives it (executions_parent_execution_id_idx).
	exec(`CREATE TABLE ` + schema + `.executions (LIKE public.executions INCLUDING ALL)`)
	exec(`SET search_path TO ` + schema)
	exec(`INSERT INTO executions (execution_id, project_id, status, started_at, parent_execution_id)
		SELECT 'r-' || g, 'p', 'completed', NOW(),
		       CASE WHEN g > 1 AND g <= 33 THEN 'r-' || (g-1) WHEN g > 100000 THEN 'r-50' END
		FROM generate_series(1, 150000) g`)
	exec(`ANALYZE executions`)
	plan := func(seed string) string {
		rows, err := conn.QueryContext(ctx, "EXPLAIN (ANALYZE, COSTS OFF) "+pgTopologyQuery, seed, "p", "p", -32, seed, "p", "p", 32)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, line)
		}
		return strings.Join(lines, "\n")
	}
	for _, seed := range []string{"r-1", "r-9000"} {
		if text := plan(seed); strings.Contains(text, "Seq Scan on executions c") || !strings.Contains(text, "parent_execution_id_idx") {
			t.Fatalf("from %s the walk down reads every run:\n%s", seed, text)
		}
	}
}
