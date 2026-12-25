// Execution write path: create, pause, resume, update, events, cost.
// Split out of sqlite.go on 2026-09-12; every declaration moved verbatim.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

func (s *SQLiteStore) CreateExecution(ctx context.Context, e *events.Execution) error {
	_, err := s.insertExecution(ctx, e, "", false, "")
	return err
}

// CreateExecutionSent saves a run's start with its fingerprint as sent
// and reports whether it was saved now; a run id already saved is left
// as it is and reported as not created (migration 069).
func (s *SQLiteStore) CreateExecutionSent(ctx context.Context, e *events.Execution, sent string) (bool, error) {
	return s.insertExecution(ctx, e, sent, true, "")
}

// insertExecution saves a run's record. A run saved already ended with
// a checksInput awaits its end-of-run checks from this statement on:
// the input and the time its content came are part of the row it
// inserts (run_checks_content.go).
func (s *SQLiteStore) insertExecution(ctx context.Context, e *events.Execution, sent string, skipSaved bool, checksInput string) (bool, error) {
	conflict := ""
	if skipSaved {
		conflict = "ON CONFLICT (project_id, execution_id) DO NOTHING"
	}
	input, contentAt := endedChecks(false, e, checksInput)
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO executions (
			execution_id, project_id, parent_execution_id, status,
			started_at, ended_at, duration_ms,
			total_tokens_in, total_tokens_out, estimated_cost_usd,
			input_summary, output_summary, crash_signature,
			sdk_version, sdk_language, tenant_id, api_key_id, sent_sha256,
			checks_input, checks_content_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`+conflict,
		e.ExecutionID, e.ProjectID, nullStringPtr(e.ParentExecutionID), e.Status,
		e.StartedAt, nullTime(e.EndedAt), nullInt64(e.DurationMs),
		nullInt(e.TotalTokensIn), nullInt(e.TotalTokensOut), nullFloat(e.EstimatedCostUSD),
		nullString(e.InputSummary), nullString(e.OutputSummary), nullString(e.CrashSignature),
		nullString(e.SDKVersion), nullString(e.SDKLanguage), nullStringPtr(e.TenantID),
		nullStringPtr(e.APIKeyID), sent,
		input, contentAt,
	)
	if err != nil {
		return false, fmt.Errorf("insert execution: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("insert execution: %w", err)
	}
	return n == 1, nil
}

// PauseExecution transitions a started execution into the
// awaiting_human state. Atomic: the WHERE clause
// guarantees the transition only succeeds from `started`; if the
// execution is in any other state, RowsAffected is 0 and we
// translate that into ErrInvalidLifecycleTransition (vs. plain
// ErrNotFound). pause_count is incremented unconditionally on the
// successful transition so the hitl_rejection_spike detector
// can read it as cumulative HITL cycle count without further
// computation.
func (s *SQLiteStore) PauseExecution(ctx context.Context, executionID, projectID string, pausedAt time.Time) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE executions SET
			status      = 'awaiting_human',
			paused_at   = ?,
			pause_count = pause_count + 1
		WHERE execution_id = ?
		  AND project_id   = ?
		  AND status       = 'started'
	`, pausedAt, executionID, projectID)
	if err != nil {
		return fmt.Errorf("pause execution: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		// Distinguish "execution does not exist in this project"
		// from "execution exists but is not in `started` state".
		var status sql.NullString
		qErr := s.db.QueryRowContext(ctx, `
			SELECT status FROM executions
			WHERE execution_id = ? AND project_id = ?
		`, executionID, projectID).Scan(&status)
		if errors.Is(qErr, sql.ErrNoRows) {
			return ErrNotFound
		}
		if qErr != nil {
			return fmt.Errorf("pause execution status probe: %w", qErr)
		}
		return ErrInvalidLifecycleTransition
	}
	return nil
}

// ResumeExecution transitions an awaiting_human execution back to
// started. Computes (resumedAt - paused_at) in
// milliseconds and adds it to total_paused_ms, then clears
// paused_at. SQLite stores TIMESTAMP as ISO8601 text; the
// (resumedAt - paused_at) arithmetic is performed in Go after
// reading the prior paused_at, then written in the same statement
// to keep the operation a single round-trip. We read the prior
// paused_at via a returning sub-select pattern (SQLite supports
// this in 3.35+; the deployed binary is well past that).
func (s *SQLiteStore) ResumeExecution(ctx context.Context, executionID, projectID string, resumedAt time.Time) error {
	// Read prior paused_at to compute delta. Doing this in two
	// statements rather than one expression keeps SQLite's
	// julianday() arithmetic out of the write path (its precision
	// is documented as "to within milliseconds" but loses fidelity
	// at millisecond granularity for very short pauses).
	var pausedAt sql.NullTime
	var status sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT paused_at, status FROM executions
		WHERE execution_id = ? AND project_id = ?
	`, executionID, projectID).Scan(&pausedAt, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("resume execution status probe: %w", err)
	}
	if status.String != "awaiting_human" || !pausedAt.Valid {
		return ErrInvalidLifecycleTransition
	}
	deltaMs := resumedAt.Sub(pausedAt.Time).Milliseconds()
	if deltaMs < 0 {
		// Clock skew defensive: a backwards delta would corrupt
		// total_paused_ms. Treat as zero rather than abort the
		// resume; the agent should not stay paused due to wall
		// clock issues.
		deltaMs = 0
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE executions SET
			status          = 'started',
			paused_at       = NULL,
			total_paused_ms = total_paused_ms + ?
		WHERE execution_id = ?
		  AND project_id   = ?
		  AND status       = 'awaiting_human'
	`, deltaMs, executionID, projectID)
	if err != nil {
		return fmt.Errorf("resume execution: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		// Raced with another writer; the status changed between
		// our probe and our update.
		return ErrInvalidLifecycleTransition
	}
	return nil
}

func (s *SQLiteStore) UpdateExecution(ctx context.Context, e *events.Execution) error {
	_, err := s.updateExecution(ctx, e, nil)
	return err
}

// updateExecution is UpdateExecution and, when end is set, SaveRunEnd:
// the same statement also records what the run's checks need, marks
// them as not finished, and takes the lease on them when it is open
// (run_checks.go). It reports whether the lease is now the asking
// process's; always false for a plain update.
func (s *SQLiteStore) updateExecution(ctx context.Context, e *events.Execution, end *runEndChecks) (bool, error) {
	args := []any{ // any: the statement's values, of the column types below
		string(e.Status), nullTime(e.EndedAt), nullInt64(e.DurationMs),
		nullInt(e.TotalTokensIn), nullInt(e.TotalTokensOut), nullFloat(e.EstimatedCostUSD),
		e.OutputSummary, e.CrashSignature,
	}
	const fields = `
		UPDATE executions SET
			status              = COALESCE(NULLIF(?, ''), status),
			ended_at            = COALESCE(?, ended_at),
			duration_ms         = COALESCE(?, duration_ms),
			total_tokens_in     = COALESCE(?, total_tokens_in),
			total_tokens_out    = COALESCE(?, total_tokens_out),
			estimated_cost_usd  = COALESCE(?, estimated_cost_usd),
			output_summary      = COALESCE(NULLIF(?, ''), output_summary),
			crash_signature     = COALESCE(NULLIF(?, ''), crash_signature)`
	if end == nil {
		args = append(args, e.ExecutionID, e.ProjectID)
		res, err := s.db.ExecContext(ctx, fields+`
		WHERE execution_id = ? AND project_id = ?
	`, args...)
		if err != nil {
			return false, fmt.Errorf("update execution: %w", err)
		}
		rows, _ := res.RowsAffected()
		if rows == 0 {
			return false, ErrNotFound
		}
		return false, nil
	}
	// One statement: the status, what the checks need, and the lease.
	// Every right-hand side reads the row as it was before the update.
	// The lease is stamped with this machine's clock, read here, and
	// judged against it; the caller gives only its length
	// (run_checks.go).
	now := checksClock()
	holder, stale := end.lease.Holder, now.Add(-end.lease.Length)
	args = append(args, end.input,
		holder, stale, now,
		holder, stale, holder,
		e.ExecutionID, e.ProjectID)
	must := ""
	if end.lease.MustHold {
		must = ` AND ` + leaseOpenSQLite
		args = append(args, holder, stale)
	}
	row := s.db.QueryRowContext(ctx, fields+`,
			checks_finished_at  = NULL,
			checks_finished_save = NULL,
			checks_attempts     = 0,
			checks_content_at   = NULL,
			checks_input        = ?,
			checks_attempted_at = CASE WHEN `+leaseOpenSQLite+` THEN ? ELSE checks_attempted_at END,
			checks_holder       = CASE WHEN `+leaseOpenSQLite+` THEN NULLIF(?, '') ELSE checks_holder END
		WHERE execution_id = ? AND project_id = ?`+must+`
		RETURNING checks_holder
	`, args...)
	return runEndHeld(row, end.lease, func() (bool, error) {
		var n int
		err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM executions WHERE execution_id = ? AND project_id = ?`,
			e.ExecutionID, e.ProjectID).Scan(&n)
		return n > 0, err
	})
}

func (s *SQLiteStore) GetExecution(ctx context.Context, executionID, projectID string) (*events.Execution, error) {
	e := &events.Execution{}
	var parent, inputSum, outputSum, crashSig, sdkVer, sdkLang, failureGroupID, tenantID, apiKeyID sql.NullString
	var endedAt, pausedAt sql.NullTime
	var durationMs, tokensIn, tokensOut, totalPausedMs sql.NullInt64
	var pauseCount sql.NullInt64
	var costUSD sql.NullFloat64
	err := s.db.QueryRowContext(ctx, `
		SELECT
			execution_id, project_id, parent_execution_id, status,
			started_at, ended_at, duration_ms,
			total_tokens_in, total_tokens_out, estimated_cost_usd,
			input_summary, output_summary, crash_signature,
			sdk_version, sdk_language, failure_group_id, tenant_id,
			paused_at, total_paused_ms, pause_count, api_key_id
		FROM executions WHERE execution_id = ? AND project_id = ?
	`, executionID, projectID).Scan(
		&e.ExecutionID, &e.ProjectID, &parent, &e.Status,
		&e.StartedAt, &endedAt, &durationMs,
		&tokensIn, &tokensOut, &costUSD,
		&inputSum, &outputSum, &crashSig,
		&sdkVer, &sdkLang, &failureGroupID, &tenantID,
		&pausedAt, &totalPausedMs, &pauseCount, &apiKeyID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if parent.Valid {
		v := parent.String
		e.ParentExecutionID = &v
	}
	if endedAt.Valid {
		t := endedAt.Time
		e.EndedAt = &t
	}
	if durationMs.Valid {
		e.DurationMs = durationMs.Int64
	}
	if tokensIn.Valid {
		e.TotalTokensIn = int(tokensIn.Int64)
	}
	if tokensOut.Valid {
		e.TotalTokensOut = int(tokensOut.Int64)
	}
	if costUSD.Valid {
		e.EstimatedCostUSD = finiteNumber(costUSD.Float64)
	}
	if inputSum.Valid {
		e.InputSummary = inputSum.String
	}
	if outputSum.Valid {
		e.OutputSummary = outputSum.String
	}
	if crashSig.Valid {
		e.CrashSignature = crashSig.String
	}
	if sdkVer.Valid {
		e.SDKVersion = sdkVer.String
	}
	if sdkLang.Valid {
		e.SDKLanguage = sdkLang.String
	}
	if failureGroupID.Valid {
		v := failureGroupID.String
		e.FailureGroupID = &v
	}
	if tenantID.Valid {
		v := tenantID.String
		e.TenantID = &v
	}
	if pausedAt.Valid {
		t := pausedAt.Time
		e.PausedAt = &t
	}
	if totalPausedMs.Valid {
		e.TotalPausedMs = totalPausedMs.Int64
	}
	if pauseCount.Valid {
		e.PauseCount = int(pauseCount.Int64)
	}
	if apiKeyID.Valid {
		v := apiKeyID.String
		e.APIKeyID = &v
	}
	return e, nil
}

// SaveEventsSent saves a batch with what the upload handler knows about
// it (SentInfo) and returns the ids it inserted now. An id already saved
// is skipped when it is the same event and refused with ErrEventChanged
// when it is not; a finding whose event was not inserted now is skipped.
func (s *SQLiteStore) SaveEventsSent(ctx context.Context, projectID string, batch []events.Event, info SentInfo) (map[string]bool, error) {
	inserted := make(map[string]bool, len(batch)) // max: one entry per event in the batch
	if len(batch) == 0 {
		return inserted, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() // safe to call after Commit, becomes a no-op

	// after_digest: an event for an execution whose digest is already
	// stored arrived after its record was anchored. It is kept but sits
	// outside the anchored record (Robert's decision, 2026-11-16; outside
	// the outside review of 2026-11-15). Timestamps are truncated to microseconds, the
	// precision Postgres keeps, so the stored value is the hashed value on
	// both databases (the outside review of 2026-11-15).
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO events (event_id, project_id, execution_id, event_type, sequence, timestamp, duration_ms, payload, after_digest, sent_sha256)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, EXISTS (SELECT 1 FROM execution_digests WHERE project_id = ? AND execution_id = ?), ?)
		ON CONFLICT (project_id, event_id) DO NOTHING
	`)
	if err != nil {
		return nil, fmt.Errorf("prepare event insert: %w", err)
	}
	defer stmt.Close()

	for i := range batch {
		evt := &batch[i]
		if parent, isFinding := info.ParentOf[evt.EventID]; isFinding && !inserted[parent] {
			continue
		}
		payload := []byte(evt.Payload)
		if len(payload) == 0 {
			payload = []byte("null")
		}
		if !json.Valid(payload) {
			return nil, fmt.Errorf("event %s: invalid JSON payload", evt.EventID)
		}
		ts := evt.Timestamp.UTC().Truncate(time.Microsecond)
		res, err := stmt.ExecContext(ctx,
			evt.EventID, projectID, evt.ExecutionID, evt.EventType, evt.Sequence,
			ts, nullInt64(evt.DurationMs), string(payload),
			projectID, evt.ExecutionID, sentFingerprint(info, evt.EventID),
		)
		if err != nil {
			return nil, fmt.Errorf("insert event %s: %w", evt.EventID, err)
		}
		// A resent event: skipped when identical, refused when changed
		// (event_repeats.go).
		if n, err := res.RowsAffected(); err != nil {
			return nil, fmt.Errorf("insert event %s: %w", evt.EventID, err)
		} else if n == 0 {
			if err := checkRepeatedEvent(ctx, tx, false, projectID, evt, ts, string(payload), info); err != nil {
				return nil, err
			}
		} else {
			inserted[evt.EventID] = true
		}
	}
	// An ended run that was saved an event awaits its checks again
	// (run_checks_content.go).
	if err := markLateContent(ctx, tx, false, projectID, batch, inserted, info.Late); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit events: %w", err)
	}
	return inserted, nil
}

// SetExecutionCost writes a computed estimated_cost_usd onto an
// execution row. No-op if cost is non-positive (we don't want to
// overwrite an existing positive cost with 0 from a model whose
// pricing isn't in the table). Used by the post-PATCH cost aggregator
// in HandleUpdateExecution.
func (s *SQLiteStore) SetExecutionCost(
	ctx context.Context,
	executionID, projectID string,
	cost float64,
) error {
	if cost <= 0 {
		return nil
	}
	_, err := s.db.ExecContext(
		ctx,
		`UPDATE executions SET estimated_cost_usd = ? WHERE execution_id = ? AND project_id = ?`,
		finiteNumber(cost),
		executionID, projectID,
	)
	if err != nil {
		return fmt.Errorf("set execution cost: %w", err)
	}
	return nil
}
