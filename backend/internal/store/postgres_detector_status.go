package store

// Postgres twin of sqlite_detector_status.go. Same query semantics
// using the jsonb-cast operator path (readable_jsonb(payload)->>'<key>')
// matching the existing tool-history queries (ListSuccessfulToolReturns,
// ListToolNamesInExecution).

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// CountCheckpointEventsForProject, Postgres twin.
func (s *PostgresStore) CountCheckpointEventsForProject(
	ctx context.Context,
	projectID string,
) (count int, lastAt *time.Time, err error) {
	if projectID == "" {
		return 0, nil, fmt.Errorf("projectID required")
	}
	var ts sql.NullTime
	row := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) AS cnt, MAX(ev.timestamp) AS last_at
		FROM events ev
		JOIN executions ex ON ex.project_id = ev.project_id AND ex.execution_id = ev.execution_id
		WHERE ex.project_id = $1
		  AND ev.event_type = 'checkpoint'
	`, projectID)
	if err = row.Scan(&count, &ts); err != nil {
		return 0, nil, fmt.Errorf("count checkpoint events: %w", err)
	}
	if ts.Valid {
		t := ts.Time
		lastAt = &t
	}
	return count, lastAt, nil
}

// CountLLMCallsByProviderSince, Postgres twin. See SQLite version
// for semantics. .
func (s *PostgresStore) CountLLMCallsByProviderSince(
	ctx context.Context,
	projectID string,
	since time.Time,
) (map[string]int, error) {
	if projectID == "" {
		return nil, fmt.Errorf("projectID required")
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT COALESCE(readable_jsonb(ev.payload)->>'provider', '') AS provider,
		       COUNT(*) AS cnt
		FROM readable_events ev
		JOIN executions ex ON ex.project_id = ev.project_id AND ex.execution_id = ev.execution_id
		WHERE ex.project_id = $1
		  AND ev.event_type = 'llm_call'
		  AND ev.timestamp >= $2
		GROUP BY provider
	`, projectID, since)
	if err != nil {
		return nil, fmt.Errorf("count llm_calls by provider: %w", err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var provider string
		var cnt int
		if err := rows.Scan(&provider, &cnt); err != nil {
			return nil, fmt.Errorf("scan provider count: %w", err)
		}
		if provider == "" {
			continue
		}
		out[provider] = cnt
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate provider counts: %w", err)
	}
	return out, nil
}

// ListToolCallCountsForProject, Postgres twin.
func (s *PostgresStore) ListToolCallCountsForProject(
	ctx context.Context,
	projectID string,
) ([]ToolCallCount, error) {
	if projectID == "" {
		return nil, fmt.Errorf("projectID required")
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT (readable_jsonb(ev.payload)->>'tool_name') AS tool_name,
		       COUNT(*) AS call_count
		FROM tool_events ev
		JOIN executions ex ON ex.project_id = ev.project_id AND ex.execution_id = ev.execution_id
		WHERE ex.project_id = $1
		  AND COALESCE(readable_jsonb(ev.payload)->>'status', 'ok') != 'failed'
		  AND (readable_jsonb(ev.payload)->>'tool_name') IS NOT NULL
		GROUP BY (readable_jsonb(ev.payload)->>'tool_name')
		ORDER BY call_count DESC, tool_name ASC
	`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list tool call counts: %w", err)
	}
	defer rows.Close()
	out := []ToolCallCount{}
	for rows.Next() {
		var tc ToolCallCount
		var name sql.NullString
		if err := rows.Scan(&name, &tc.CallCount); err != nil {
			return nil, fmt.Errorf("scan tool call count: %w", err)
		}
		if !name.Valid || name.String == "" {
			continue
		}
		tc.ToolName = name.String
		out = append(out, tc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate tool call counts: %w", err)
	}
	return out, nil
}
