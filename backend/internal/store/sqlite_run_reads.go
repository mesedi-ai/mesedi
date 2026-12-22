package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// RunEventSize: see RunReadStore. Payloads are TEXT, so they are
// measured as bytes, not characters.
func (s *SQLiteStore) RunEventSize(ctx context.Context, executionID, projectID string, digestOnly bool) (RunSize, error) {
	filter := ""
	if digestOnly {
		filter = " AND after_digest = 0"
	}
	var size RunSize
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(LENGTH(CAST(payload AS BLOB))), 0)
		FROM events
		WHERE execution_id = ? AND project_id = ?`+filter,
		executionID, projectID).Scan(&size.Events, &size.PayloadBytes)
	if err != nil {
		return RunSize{}, fmt.Errorf("run event size: %w", err)
	}
	return size, nil
}

// LargestEventPayloadBytes: see RunReadStore.
func (s *SQLiteStore) LargestEventPayloadBytes(ctx context.Context, executionID, projectID string, n int) (int64, error) {
	var total int64
	err := s.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(l), 0) FROM (
			SELECT LENGTH(CAST(payload AS BLOB)) AS l
			FROM events
			WHERE execution_id = ? AND project_id = ? AND payload IS NOT NULL
			ORDER BY l DESC
			LIMIT ?
		)`, executionID, projectID, n).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("largest event payload bytes: %w", err)
	}
	return total, nil
}

// ListEventIDsForExecution: see RunReadStore.
func (s *SQLiteStore) ListEventIDsForExecution(ctx context.Context, executionID, projectID string, digestOnly bool) ([]string, error) {
	filter := ""
	if digestOnly {
		filter = " AND after_digest = 0"
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT event_id FROM events
		WHERE execution_id = ? AND project_id = ?`+filter+`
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
func (s *SQLiteStore) ListEventsForExecutionPage(ctx context.Context, executionID, projectID string, after EventPageCursor, limit int) ([]*events.Event, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("page limit must be positive, got %d", limit)
	}
	where := "execution_id = ? AND project_id = ?"
	args := []any{executionID, projectID} // any: database/sql query arguments
	if after.Started {
		where += " AND (sequence > ? OR (sequence = ? AND event_id > ?))"
		args = append(args, after.Sequence, after.Sequence, after.EventID)
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			event_id, execution_id, event_type, sequence,
			timestamp, duration_ms, payload
		FROM events
		WHERE `+where+`
		ORDER BY sequence ASC, event_id ASC
		LIMIT ?
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("query event page: %w", err)
	}
	defer rows.Close()
	out := make([]*events.Event, 0, limit)
	for rows.Next() {
		var (
			e            events.Event
			ts           string
			durationMs   sql.NullInt64
			payloadBytes []byte
		)
		if err := rows.Scan(
			&e.EventID, &e.ExecutionID, &e.EventType, &e.Sequence,
			&ts, &durationMs, &payloadBytes,
		); err != nil {
			return nil, err
		}
		e.Timestamp, _ = time.Parse(time.RFC3339, ts)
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
