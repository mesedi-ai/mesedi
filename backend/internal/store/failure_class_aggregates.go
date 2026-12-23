package store

// Anonymized failure_class aggregates for monthly LinkedIn trend
// reports. See migrations/027_failure_class_aggregates.sql
// for design + privacy rationale.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// FailureClassAggregateRow is one row of the
// failure_class_aggregates table. Shape returned to the founder
// LinkedIn-drafting surface; never surfaced to customer-facing
// dashboards because the cross-tenant aggregate would itself be
// information disclosure.
type FailureClassAggregateRow struct {
	PeriodYearMonth         string    `json:"period_year_month"`
	FailureClass            string    `json:"failure_class"`
	DistinctTenantsCount    int       `json:"distinct_tenants_count"`
	DistinctProjectsCount   int       `json:"distinct_projects_count"`
	FailureGroupsCount      int       `json:"failure_groups_count"`
	AffectedExecutionsCount int64     `json:"affected_executions_count"`
	AggregatedAt            time.Time `json:"aggregated_at"`
}

// --- SQLite impl --------------------------------------------------

// AggregateFailureClassesForMonth recomputes the per-class counts
// for the given "YYYY-MM" period and upserts them into the
// failure_class_aggregates table. Idempotent: running twice for
// the same period replaces the row with fresh counts.
//
// startInclusive + endExclusive define the window; the caller is
// expected to pass the first-instant-of-month and
// first-instant-of-next-month so the boundary math stays in api/.
//
// Performance: one GROUP BY scan of failure_groups joined with
// projects. The dataset is small (1 row per failure_group) so this
// is a cheap query even at scale.
func (s *SQLiteStore) AggregateFailureClassesForMonth(
	ctx context.Context,
	period string,
	startInclusive time.Time,
	endExclusive time.Time,
) (int, error) {
	if period == "" {
		return 0, errors.New("period required (YYYY-MM)")
	}
	// SELECT into temp, then UPSERT one row at a time. Doing it in
	// a single INSERT ... SELECT works on both drivers but the
	// loop is clearer and the row count is small.
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			fg.failure_class,
			COUNT(DISTINCT p.tenant_id) AS distinct_tenants,
			COUNT(DISTINCT fg.project_id) AS distinct_projects,
			COUNT(*) AS group_count,
			COALESCE(SUM(fg.affected_executions), 0) AS affected_execs
		FROM failure_groups fg
		JOIN projects p ON p.project_id = fg.project_id
		WHERE fg.first_seen >= ? AND fg.first_seen < ?
		GROUP BY fg.failure_class
	`, startInclusive.UTC().Format(time.RFC3339), endExclusive.UTC().Format(time.RFC3339))
	if err != nil {
		return 0, fmt.Errorf("aggregate failure classes: %w", err)
	}
	// Every count is read and the read closed before any is written:
	// SQLite here has one connection, and a write waiting on it while
	// this read still held it hung every database request.
	counts, err := readAggregateCounts(rows)
	if err != nil {
		return 0, err
	}
	now := time.Now().UTC()
	if err := writeAggregateCounts(ctx, s.db, `
				INSERT OR REPLACE INTO failure_class_aggregates (
					period_year_month, failure_class,
					distinct_tenants_count, distinct_projects_count,
					failure_groups_count, affected_executions_count,
					aggregated_at
				)
				VALUES (?, ?, ?, ?, ?, ?, ?)
			`, period, counts, now); err != nil {
		return 0, fmt.Errorf("upsert aggregate: %w", err)
	}
	return len(counts), nil
}

// aggregateCount is one failure class's counts for a month.
type aggregateCount struct {
	class                     string
	tenants, projects, groups int
	execs                     int64
}

// writeAggregateCounts saves every count in one transaction with
// upsert, whose arguments are the period, the count's fields and now.
func writeAggregateCounts(ctx context.Context, db savingDB, upsert, period string, counts []aggregateCount, now time.Time) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	for _, c := range counts {
		if _, err := tx.ExecContext(ctx, upsert, period, c.class, c.tenants, c.projects, c.groups, c.execs, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// readAggregateCounts reads every row and closes rows, so the caller
// writes only after the read has let go of its connection.
func readAggregateCounts(rows *sql.Rows) ([]aggregateCount, error) {
	defer rows.Close()
	var out []aggregateCount
	for rows.Next() {
		var c aggregateCount
		if err := rows.Scan(&c.class, &c.tenants, &c.projects, &c.groups, &c.execs); err != nil {
			return nil, fmt.Errorf("scan aggregate row: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read aggregate rows: %w", err)
	}
	return out, nil
}

// ListFailureClassAggregates returns aggregates ordered period DESC,
// failure_class ASC. Pass kAnonymity > 0 to drop rows below the
// threshold (recommended for any caller that will surface the data
// publicly). kAnonymity = 0 returns everything for internal review.
// Limit caps the number of rows; pass 0 for the default (500).
func (s *SQLiteStore) ListFailureClassAggregates(
	ctx context.Context, kAnonymity, limit int,
) ([]*FailureClassAggregateRow, error) {
	if limit <= 0 {
		limit = 500
	}
	q := `
		SELECT period_year_month, failure_class,
		       distinct_tenants_count, distinct_projects_count,
		       failure_groups_count, affected_executions_count,
		       aggregated_at
		FROM failure_class_aggregates
		WHERE distinct_tenants_count >= ?
		ORDER BY period_year_month DESC, failure_class ASC
		LIMIT ?
	`
	rows, err := s.db.QueryContext(ctx, q, kAnonymity, limit)
	if err != nil {
		return nil, fmt.Errorf("list failure class aggregates: %w", err)
	}
	defer rows.Close()
	return scanFailureClassAggregateRows(rows)
}

// --- Postgres impl ------------------------------------------------

// AggregateFailureClassesForMonth is the Postgres twin.
func (s *PostgresStore) AggregateFailureClassesForMonth(
	ctx context.Context,
	period string,
	startInclusive time.Time,
	endExclusive time.Time,
) (int, error) {
	if period == "" {
		return 0, errors.New("period required (YYYY-MM)")
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			fg.failure_class,
			COUNT(DISTINCT p.tenant_id) AS distinct_tenants,
			COUNT(DISTINCT fg.project_id) AS distinct_projects,
			COUNT(*) AS group_count,
			COALESCE(SUM(fg.affected_executions), 0) AS affected_execs
		FROM failure_groups fg
		JOIN projects p ON p.project_id = fg.project_id
		WHERE fg.first_seen >= $1 AND fg.first_seen < $2
		GROUP BY fg.failure_class
	`, startInclusive.UTC().Format(time.RFC3339), endExclusive.UTC().Format(time.RFC3339))
	if err != nil {
		return 0, fmt.Errorf("aggregate failure classes (postgres): %w", err)
	}
	// Read and closed before writing, as in the SQLite twin, so the
	// write never needs a second connection while the read holds one.
	counts, err := readAggregateCounts(rows)
	if err != nil {
		return 0, err
	}
	now := time.Now().UTC()
	if err := writeAggregateCounts(ctx, s.db, `
				INSERT INTO failure_class_aggregates (
					period_year_month, failure_class,
					distinct_tenants_count, distinct_projects_count,
					failure_groups_count, affected_executions_count,
					aggregated_at
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7)
				ON CONFLICT (period_year_month, failure_class) DO UPDATE SET
					distinct_tenants_count = EXCLUDED.distinct_tenants_count,
					distinct_projects_count = EXCLUDED.distinct_projects_count,
					failure_groups_count = EXCLUDED.failure_groups_count,
					affected_executions_count = EXCLUDED.affected_executions_count,
					aggregated_at = EXCLUDED.aggregated_at
			`, period, counts, now); err != nil {
		return 0, fmt.Errorf("upsert aggregate (postgres): %w", err)
	}
	return len(counts), nil
}

// ListFailureClassAggregates is the Postgres twin.
func (s *PostgresStore) ListFailureClassAggregates(
	ctx context.Context, kAnonymity, limit int,
) ([]*FailureClassAggregateRow, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT period_year_month, failure_class,
		       distinct_tenants_count, distinct_projects_count,
		       failure_groups_count, affected_executions_count,
		       aggregated_at
		FROM failure_class_aggregates
		WHERE distinct_tenants_count >= $1
		ORDER BY period_year_month DESC, failure_class ASC
		LIMIT $2
	`, kAnonymity, limit)
	if err != nil {
		return nil, fmt.Errorf("list failure class aggregates (postgres): %w", err)
	}
	defer rows.Close()
	return scanFailureClassAggregateRows(rows)
}

// --- shared scan helper -------------------------------------------

func scanFailureClassAggregateRows(rows *sql.Rows) ([]*FailureClassAggregateRow, error) {
	out := make([]*FailureClassAggregateRow, 0, 16)
	for rows.Next() {
		r := &FailureClassAggregateRow{}
		if err := rows.Scan(
			&r.PeriodYearMonth, &r.FailureClass,
			&r.DistinctTenantsCount, &r.DistinctProjectsCount,
			&r.FailureGroupsCount, &r.AffectedExecutionsCount,
			&r.AggregatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan aggregate row: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
