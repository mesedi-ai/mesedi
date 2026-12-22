package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// RunEventSize: see RunReadStore. Payloads are TEXT, so they are
// measured as bytes, not characters.
func (s *PostgresStore) RunEventSize(ctx context.Context, executionID, projectID string, digestOnly bool) (RunSize, error) {
	filter := ""
	if digestOnly {
		filter = " AND NOT after_digest"
	}
	var size RunSize
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*)::bigint, COALESCE(SUM(octet_length(payload)), 0)::bigint
		FROM events
		WHERE execution_id = $1 AND project_id = $2`+filter,
		executionID, projectID).Scan(&size.Events, &size.PayloadBytes)
	if err != nil {
		return RunSize{}, fmt.Errorf("run event size: %w", err)
	}
	return size, nil
}

// LargestEventPayloadBytes: see RunReadStore.
func (s *PostgresStore) LargestEventPayloadBytes(ctx context.Context, executionID, projectID string, n int) (int64, error) {
	var total int64
	err := s.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(l), 0)::bigint FROM (
			SELECT octet_length(payload) AS l
			FROM events
			WHERE execution_id = $1 AND project_id = $2 AND payload IS NOT NULL
			ORDER BY l DESC
			LIMIT $3
		) AS largest`, executionID, projectID, n).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("largest event payload bytes: %w", err)
	}
	return total, nil
}

// ListEventIDsForExecution: see RunReadStore.
func (s *PostgresStore) ListEventIDsForExecution(ctx context.Context, executionID, projectID string, digestOnly bool) ([]string, error) {
	filter := ""
	if digestOnly {
		filter = " AND NOT after_digest"
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT event_id FROM events
		WHERE execution_id = $1 AND project_id = $2`+filter+`
		ORDER BY sequence ASC, event_id ASC
	`, executionID, projectID)
	if err != nil {
		return nil, fmt.Errorf("query event ids: %w", err)
	}
	defer rows.Close()
	var out []string // max: one id per event of one run
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ListEventsForExecutionPage: see RunReadStore.
func (s *PostgresStore) ListEventsForExecutionPage(ctx context.Context, executionID, projectID string, after EventPageCursor, limit int) ([]*events.Event, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("page limit must be positive, got %d", limit)
	}
	where := "execution_id = $1 AND project_id = $2"
	args := []any{executionID, projectID} // any: database/sql query arguments
	next := 3
	if after.Started {
		where += fmt.Sprintf(" AND (sequence, event_id) > ($%d, $%d)", next, next+1)
		args = append(args, after.Sequence, after.EventID)
		next += 2
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			event_id, execution_id, event_type, sequence,
			timestamp, duration_ms, payload
		FROM events
		WHERE `+where+`
		ORDER BY sequence ASC, event_id ASC
		LIMIT $`+fmt.Sprint(next), args...)
	if err != nil {
		return nil, fmt.Errorf("query event page: %w", err)
	}
	defer rows.Close()
	out := make([]*events.Event, 0, limit)
	for rows.Next() {
		var (
			e            events.Event
			durationMs   sql.NullInt64
			payloadBytes []byte
		)
		if err := rows.Scan(
			&e.EventID, &e.ExecutionID, &e.EventType, &e.Sequence,
			&e.Timestamp, &durationMs, &payloadBytes,
		); err != nil {
			return nil, err
		}
		if durationMs.Valid {
			e.DurationMs = durationMs.Int64
		}
		if len(payloadBytes) > 0 {
			e.Payload = json.RawMessage(payloadBytes)
		}
		out = append(out, &e)
	}
	return out, rows.Err()
}
