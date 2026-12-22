package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// pgListSize runs query, a read of many rows, as a measurement: how many
// rows it returns and the bytes of the named text columns in them. Text
// is measured as bytes, not characters.
func pgListSize(ctx context.Context, db *sql.DB, query string, args []any, cols ...string) (ListSize, error) { // any: query arguments of mixed types
	var size ListSize
	err := db.QueryRowContext(ctx, pgListSizeQuery(query, cols), args...).Scan(&size.Rows, &size.TextBytes)
	if err != nil {
		return ListSize{}, fmt.Errorf("list size: %w", err)
	}
	return size, nil
}

// pgListSizeQuery wraps query in a count of its rows and a sum of the
// byte lengths of the named columns.
func pgListSizeQuery(query string, cols []string) string {
	lengths := make([]string, len(cols))
	for i, c := range cols {
		lengths[i] = fmt.Sprintf("COALESCE(octet_length((%s)::text), 0)", c)
	}
	return `
		SELECT COUNT(*)::bigint, COALESCE(SUM(` + strings.Join(lengths, " + ") + `), 0)::bigint
		FROM (` + query + `) AS sized`
}

// ListExecutionsSize: see RunListReadStore.
func (s *PostgresStore) ListExecutionsSize(ctx context.Context, projectID string, q string, limit, offset int) (ListSize, error) {
	query, args := pgListExecutionsQuery(projectID, q, limit, offset)
	return pgListSize(ctx, s.db, query, args, runListTextColumns...)
}

// ListExecutionsByFailureGroupSize: see RunListReadStore.
func (s *PostgresStore) ListExecutionsByFailureGroupSize(ctx context.Context, groupID string, limit, offset int) (ListSize, error) {
	return pgListSize(ctx, s.db, pgExecutionsByFailureGroupQuery, []any{groupID, limit, offset}, runListTextColumns...) // any: query arguments of mixed types
}

// ListExecutionsByAPIKeySize: see RunListReadStore.
func (s *PostgresStore) ListExecutionsByAPIKeySize(ctx context.Context, keyID string, t1, t2 time.Time, limit int) (ListSize, error) {
	query, args := pgExecutionsByAPIKeyQuery(keyID, t1, t2, limit)
	return pgListSize(ctx, s.db, query, args, runForensicTextColumns...)
}

// ExecutionTopologySize: see RunListReadStore.
func (s *PostgresStore) ExecutionTopologySize(ctx context.Context, projectID, executionID string, maxDepth int) (ListSize, error) {
	return pgListSize(ctx, s.db, pgTopologyQuery, pgTopologyArgs(projectID, executionID, maxDepth), runTopologyTextColumns...)
}

// CostByTenantSize: see RunListReadStore.
func (s *PostgresStore) CostByTenantSize(ctx context.Context, projectID string, since, until time.Time, limit int) (ListSize, error) {
	query, args := pgCostByTenantQuery(projectID, since, until, limit)
	return pgListSize(ctx, s.db, query, args, "tenant_id")
}

// DeliveriesForWebhookSize: see RunListReadStore.
func (s *PostgresStore) DeliveriesForWebhookSize(ctx context.Context, webhookID string, limit int) (ListSize, error) {
	return pgListSize(ctx, s.db, pgDeliveriesQuery, []any{webhookID, pgDeliveriesLimit(limit)}, deliveryListTextColumns...) // any: query arguments of mixed types
}

// ListActiveExecutionIDs: see RunListReadStore.
func (s *PostgresStore) ListActiveExecutionIDs(ctx context.Context, projectID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT execution_id
		FROM executions
		WHERE project_id = $1 AND status = $2
		ORDER BY started_at DESC
	`, projectID, string(events.StatusStarted))
	if err != nil {
		return nil, fmt.Errorf("query active execution ids: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan active execution id: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
