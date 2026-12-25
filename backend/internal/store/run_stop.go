package store

// A stop kept on the run it was asked of (migration 080).
//
// A stop for a running agent is saved on the run's row before it is
// handed to any listener, so it is not lost when no listener is
// connected to the server process that took it. Every open stop stream
// reads its own run's row, on whichever process it is open, so a stop
// saved by one process reaches a listener on another, and a listener
// that connects later reads it as it connects.
//
// A stop is kept only on a run that is still going, and it waits for
// delivery exactly while the run has one and has no final status. The
// test of "still going" is in the statement that saves the stop, so a
// run that ends in the same moment either has the stop or does not, and
// the caller is told which. Nothing is cleared when the run ends: the
// row keeps when the stop was first asked and when, if ever, it was
// first delivered.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// runStillGoing is true of a run with no final status. The statuses are
// those events.ExecutionStatus.IsTerminal names;
// TestAStopIsKeptOnlyOnARunThatIsStillGoing holds the two together.
const runStillGoing = `status NOT IN ('completed', 'crashed', 'halted', 'timeout', 'validation_failed')`

// RunStop is what a run's row says about a stop asked of it.
type RunStop struct {
	// Ended is whether the run has a final status.
	Ended bool
	// RequestedAt is when a stop was first asked of the run while it
	// was going; zero when none was.
	RequestedAt time.Time
	// Reason is the reason of the latest stop asked; empty when none
	// was.
	Reason string
	// DeliveredAt is when the server first wrote the stop to a
	// listener's connection; zero when it has not.
	DeliveredAt time.Time
}

// Kept reports whether the run holds a stop that a listener connecting
// now is to be sent: one was asked and the run is still going.
func (s RunStop) Kept() bool { return !s.RequestedAt.IsZero() && !s.Ended }

// scanRunStop reads one run's stop state from a row of its status, when
// the stop was asked, its reason and when it was delivered.
func scanRunStop(row *sql.Row) (RunStop, error) {
	var status string
	var requested, delivered sql.NullTime
	var reason sql.NullString
	if err := row.Scan(&status, &requested, &reason, &delivered); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RunStop{}, ErrNotFound
		}
		return RunStop{}, fmt.Errorf("read run stop: %w", err)
	}
	s := RunStop{Ended: events.ExecutionStatus(status).IsTerminal(), Reason: reason.String}
	if requested.Valid {
		s.RequestedAt = requested.Time.UTC()
	}
	if delivered.Valid {
		s.DeliveredAt = delivered.Time.UTC()
	}
	return s, nil
}

// keptRunStop reads KeepRunStop's one returned row into a stop of a run
// that is still going. No row means the run is missing or has ended;
// read tells which.
func keptRunStop(row *sql.Row, reason string, read func() (RunStop, error)) (RunStop, bool, error) {
	var requested, delivered sql.NullTime
	err := row.Scan(&requested, &delivered)
	if errors.Is(err, sql.ErrNoRows) {
		state, rErr := read()
		if rErr != nil {
			return RunStop{}, false, rErr
		}
		if !state.Ended {
			// Going again by the time it was read: nothing was saved, and
			// saying "ended" would be untrue.
			return RunStop{}, false, fmt.Errorf("keep run stop: the run changed state while the stop was saved")
		}
		return state, false, nil
	}
	if err != nil {
		return RunStop{}, false, fmt.Errorf("keep run stop: %w", err)
	}
	s := RunStop{Reason: reason}
	if requested.Valid {
		s.RequestedAt = requested.Time.UTC()
	}
	if delivered.Valid {
		s.DeliveredAt = delivered.Time.UTC()
	}
	return s, true, nil
}

// ─────────────────────────────────────────────────────────────────────
// SQLite impl
// ─────────────────────────────────────────────────────────────────────

// KeepRunStop: see ExecutionStore.
func (s *SQLiteStore) KeepRunStop(ctx context.Context, executionID, projectID, reason string, at time.Time) (RunStop, bool, error) {
	row := s.db.QueryRowContext(ctx, `
		UPDATE executions SET stop_requested_at = COALESCE(stop_requested_at, ?), stop_reason = ?
		WHERE execution_id = ? AND project_id = ? AND `+runStillGoing+`
		RETURNING stop_requested_at, stop_delivered_at
	`, at.UTC(), reason, executionID, projectID)
	return keptRunStop(row, reason, func() (RunStop, error) { return s.GetRunStop(ctx, executionID, projectID) })
}

// GetRunStop: see ExecutionStore.
func (s *SQLiteStore) GetRunStop(ctx context.Context, executionID, projectID string) (RunStop, error) {
	return scanRunStop(s.db.QueryRowContext(ctx, `
		SELECT status, stop_requested_at, stop_reason, stop_delivered_at
		FROM executions WHERE execution_id = ? AND project_id = ?
	`, executionID, projectID))
}

// MarkRunStopDelivered: see ExecutionStore.
func (s *SQLiteStore) MarkRunStopDelivered(ctx context.Context, executionID, projectID string, at time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE executions SET stop_delivered_at = ?
		WHERE execution_id = ? AND project_id = ?
		  AND stop_requested_at IS NOT NULL AND stop_delivered_at IS NULL`,
		at.UTC(), executionID, projectID)
	if err != nil {
		return false, fmt.Errorf("mark run stop delivered: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ─────────────────────────────────────────────────────────────────────
// Postgres impl
// ─────────────────────────────────────────────────────────────────────

// KeepRunStop is the Postgres twin.
func (s *PostgresStore) KeepRunStop(ctx context.Context, executionID, projectID, reason string, at time.Time) (RunStop, bool, error) {
	row := s.db.QueryRowContext(ctx, `
		UPDATE executions SET stop_requested_at = COALESCE(stop_requested_at, $1), stop_reason = $2
		WHERE execution_id = $3 AND project_id = $4 AND `+runStillGoing+`
		RETURNING stop_requested_at, stop_delivered_at
	`, at.UTC(), reason, executionID, projectID)
	return keptRunStop(row, reason, func() (RunStop, error) { return s.GetRunStop(ctx, executionID, projectID) })
}

// GetRunStop is the Postgres twin.
func (s *PostgresStore) GetRunStop(ctx context.Context, executionID, projectID string) (RunStop, error) {
	return scanRunStop(s.db.QueryRowContext(ctx, `
		SELECT status, stop_requested_at, stop_reason, stop_delivered_at
		FROM executions WHERE execution_id = $1 AND project_id = $2
	`, executionID, projectID))
}

// MarkRunStopDelivered is the Postgres twin.
func (s *PostgresStore) MarkRunStopDelivered(ctx context.Context, executionID, projectID string, at time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE executions SET stop_delivered_at = $1
		WHERE execution_id = $2 AND project_id = $3
		  AND stop_requested_at IS NOT NULL AND stop_delivered_at IS NULL`,
		at.UTC(), executionID, projectID)
	if err != nil {
		return false, fmt.Errorf("mark run stop delivered (postgres): %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}
