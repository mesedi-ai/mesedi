package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// sqliteListSize runs query, a read of many rows, as a measurement: how
// many rows it returns and the bytes of the named text columns in them.
// Text is measured as bytes, not characters.
func sqliteListSize(ctx context.Context, db *sql.DB, query string, args []any, cols ...string) (ListSize, error) { // any: query arguments of mixed types
	var size ListSize
	err := db.QueryRowContext(ctx, sqliteListSizeQuery(query, cols), args...).Scan(&size.Rows, &size.TextBytes)
	if err != nil {
		return ListSize{}, fmt.Errorf("list size: %w", err)
	}
	return size, nil
}

// sqliteListSizeQuery wraps query in a count of its rows and a sum of the
// byte lengths of the named columns.
func sqliteListSizeQuery(query string, cols []string) string {
	lengths := make([]string, len(cols))
	for i, c := range cols {
		lengths[i] = fmt.Sprintf("COALESCE(LENGTH(CAST(%s AS BLOB)), 0)", c)
	}
	return `
		SELECT COUNT(*), COALESCE(SUM(` + strings.Join(lengths, " + ") + `), 0)
		FROM (` + query + `) AS sized`
}

// The text columns each run list returns.
var (
	runListTextColumns      = []string{"execution_id", "project_id", "status", "sdk_language", "sdk_version", "crash_signature"}
	runForensicTextColumns  = []string{"execution_id", "project_id", "parent_execution_id", "status", "input_summary", "output_summary", "crash_signature", "sdk_version", "sdk_language"}
	runTopologyTextColumns  = []string{"execution_id", "parent_execution_id", "status", "sdk_language", "failure_group_id"}
	deliveryListTextColumns = []string{"delivery_id", "webhook_id", "project_id", "failure_class", "signature", "group_id", "status", "error", "response_body"}
)

// ListExecutionsSize: see RunListReadStore.
func (s *SQLiteStore) ListExecutionsSize(ctx context.Context, projectID string, q string, limit, offset int) (ListSize, error) {
	query, args := sqliteListExecutionsQuery(projectID, q, limit, offset)
	return sqliteListSize(ctx, s.db, query, args, runListTextColumns...)
}

// ListExecutionsByFailureGroupSize: see RunListReadStore.
func (s *SQLiteStore) ListExecutionsByFailureGroupSize(ctx context.Context, groupID string, limit, offset int) (ListSize, error) {
	return sqliteListSize(ctx, s.db, sqliteExecutionsByFailureGroupQuery, []any{groupID, limit, offset}, runListTextColumns...) // any: query arguments of mixed types
}

// ListExecutionsByAPIKeySize: see RunListReadStore.
func (s *SQLiteStore) ListExecutionsByAPIKeySize(ctx context.Context, keyID string, t1, t2 time.Time, limit int) (ListSize, error) {
	query, args := sqliteExecutionsByAPIKeyQuery(keyID, t1, t2, limit)
	return sqliteListSize(ctx, s.db, query, args, runForensicTextColumns...)
}

// ExecutionTopologySize: see RunListReadStore.
func (s *SQLiteStore) ExecutionTopologySize(ctx context.Context, projectID, executionID string, maxDepth int) (ListSize, error) {
	return sqliteListSize(ctx, s.db, sqliteTopologyQuery, sqliteTopologyArgs(projectID, executionID, maxDepth), runTopologyTextColumns...)
}

// CostByTenantSize: see RunListReadStore.
func (s *SQLiteStore) CostByTenantSize(ctx context.Context, projectID string, since, until time.Time, limit int) (ListSize, error) {
	query, args := sqliteCostByTenantQuery(projectID, since, until, limit)
	return sqliteListSize(ctx, s.db, query, args, "tenant_id")
}

// DeliveriesForWebhookSize: see RunListReadStore.
func (s *SQLiteStore) DeliveriesForWebhookSize(ctx context.Context, webhookID string, limit int) (ListSize, error) {
	return sqliteListSize(ctx, s.db, sqliteDeliveriesQuery, []any{webhookID, sqliteDeliveriesLimit(limit)}, deliveryListTextColumns...) // any: query arguments of mixed types
}

// ListActiveExecutionIDs: see RunListReadStore.
func (s *SQLiteStore) ListActiveExecutionIDs(ctx context.Context, projectID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT execution_id
		FROM executions
		WHERE project_id = ? AND status = ?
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
