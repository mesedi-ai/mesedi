package store

// Checks owed for content that reaches a run after it ended (migration
// 079).
//
// A run's end-of-run checks read the whole run. The save of a run's
// end (SaveRunEnd) records that they are owed, but a run saved already
// ended, and an event saved to a run after it ended, reach the run with
// no such save. So an ended run awaits its checks whenever it holds
// content its last finished checks did not see:
//
//   - A run record saved already ended carries a checks input from its
//     first statement (CreateEndedExecutionSent).
//   - An upload that saves at least one event to an ended run gives the
//     run a checks input again, in the transaction that saves the
//     events (SentInfo.Late, markLateContent). An upload that saved
//     nothing to the run changes nothing.
//
// Both stamp checks_content_at, by the clock that stamps leases, and
// count no attempts. The background pass takes such a run once that
// stamp is as old as the quiet time its claim names, so a client that
// sends a run record and then its events is checked once, after the
// last of them.
//
// Content can arrive while a set of checks is running. Those checks may
// not have read it, so they must not mark the run as checked. That
// follows from the rule the finished mark already has: it applies only
// to the very checks input its checks ran for, and every save writes an
// input no other save wrote. Late content rewrites the input under a
// new save name, so the mark of the checks under way does not apply,
// the run stays awaiting its checks, and the pass runs them again.
//
// What makes that hold on Postgres is a lock. The transaction that
// saves events locks the row of each run it saved an event to, before
// it reads whether that run has ended, and holds the lock until it
// commits. A save of the run's end waits for that lock: it either
// comes first, and the transaction sees an ended run and marks it, or
// comes after the commit, and its checks read the events. Without the
// lock a run could end, and be checked, between the transaction's look
// at the run and its commit, and those events would be saved to an
// ended run with nothing owed. Runs are locked in the order of their
// ids, after every event is saved, so two uploads cannot hold each
// other up. On SQLite one transaction writes at a time, which gives
// the same order of events without a lock.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// LateContent asks SaveEventsSent to record, for every ended run it
// saves an event to, that the run's checks are owed again. The upload
// handler sets it; the saves Mesedi makes for itself (a finding written
// by the checks) do not, so the checks never owe themselves a second
// run.
type LateContent struct {
	// Save names this save, as a save of a run's end is named: no other
	// save by any process has the same name. It takes the place of the
	// save name in the run's checks input, so the text of the input
	// changes and a finished mark for the checks under way cannot apply.
	Save string
	// NoRecord is the checks input written for an ended run that holds
	// none and never held one: a run that ended before the server kept
	// any. It carries Save.
	NoRecord string
	// Runs is filled in by the store: the ids of the ended runs this
	// save marked as awaiting their checks, in the order of their ids.
	Runs []string
}

// lateContentChunk is the most runs one read of markLateContent names.
const lateContentChunk = 500

// lateRun is what markLateContent reads of one run.
type lateRun struct {
	id          string
	status      string
	input, last sql.NullString
}

// withSave returns a checks input with its save name replaced. The
// input is a JSON object the API owns; the store reads nothing else of
// it. ok is false when input is not such an object.
func withSave(input, save string) (out string, ok bool) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal([]byte(input), &members); err != nil || members == nil {
		return "", false
	}
	name, err := json.Marshal(save)
	if err != nil {
		return "", false
	}
	members["save"] = name
	b, err := json.Marshal(members)
	if err != nil {
		return "", false
	}
	return string(b), true
}

// lateInput is the checks input an ended run gets when content reaches
// it: the input it awaits its checks with, or else the input of its
// last finished checks, under the new save name; and late.NoRecord for
// a run that has neither, or whose saved input cannot be read.
func lateInput(run lateRun, late *LateContent) string {
	for _, saved := range []sql.NullString{run.input, run.last} {
		if !saved.Valid {
			continue
		}
		if out, ok := withSave(saved.String, late.Save); ok {
			return out
		}
	}
	return late.NoRecord
}

// runsOf returns the distinct ids of the runs that had an event
// inserted, in the order of their ids.
func runsOf(batch []events.Event, inserted map[string]bool) []string {
	seen := make(map[string]bool, len(batch)) // max: one entry per event in the batch
	var ids []string
	for i := range batch {
		if id := batch[i].ExecutionID; inserted[batch[i].EventID] && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// readLateRuns reads, inside the transaction that saved the events,
// the status and checks inputs of the runs named, in the order of
// their ids. On Postgres it locks each row until the transaction ends
// (see the top of this file).
func readLateRuns(ctx context.Context, tx *sql.Tx, pg bool, projectID string, ids []string) ([]lateRun, error) {
	args := make([]any, 0, len(ids)+1) // any: the statement's values, the project id and the run ids
	args = append(args, projectID)
	marks := make([]string, 0, len(ids))
	for i, id := range ids {
		args = append(args, id)
		if pg {
			marks = append(marks, fmt.Sprintf("$%d", i+2))
		} else {
			marks = append(marks, "?")
		}
	}
	first, lock := "?", ""
	if pg {
		first, lock = "$1", " FOR NO KEY UPDATE"
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT execution_id, status, checks_input, checks_last_input
		FROM executions
		WHERE project_id = `+first+` AND execution_id IN (`+strings.Join(marks, ", ")+`)
		ORDER BY execution_id ASC`+lock, args...)
	if err != nil {
		return nil, fmt.Errorf("read runs for late content: %w", err)
	}
	defer rows.Close()
	var out []lateRun
	for rows.Next() {
		var r lateRun
		if err := rows.Scan(&r.id, &r.status, &r.input, &r.last); err != nil {
			return nil, fmt.Errorf("read runs for late content: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read runs for late content: %w", err)
	}
	return out, nil
}

// markLateRun records that one ended run awaits its checks again, with
// input, and stamps when its content came by the clock that stamps
// leases. The lease and its last start stay as they are: checks under
// way go on, and their finished mark does not apply.
func markLateRun(ctx context.Context, tx *sql.Tx, pg bool, projectID, runID, input string) error {
	// One statement, written for each database: Postgres stamps with
	// its own clock, SQLite with this machine's.
	statement := `
		UPDATE executions SET checks_input = ?, checks_finished_at = NULL, checks_finished_save = NULL,
			checks_attempts = 0, checks_content_at = ?
		WHERE execution_id = ? AND project_id = ?`
	args := []any{input, checksClock(), runID, projectID} // any: the statement's values, of the column types
	if pg {
		statement = `
		UPDATE executions SET checks_input = $1, checks_finished_at = NULL, checks_finished_save = NULL,
			checks_attempts = 0, checks_content_at = clock_timestamp()
		WHERE execution_id = $2 AND project_id = $3`
		args = []any{input, runID, projectID} // any: the statement's values, of the column types
	}
	if _, err := tx.ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("mark run for late content: %w", err)
	}
	return nil
}

// markLateContent is the part of SaveEventsSent that SentInfo.Late asks
// for. It runs inside the transaction, after every event is saved, for
// the runs that had an event inserted: each one that has ended is given
// a checks input again (lateInput) and listed in late.Runs.
func markLateContent(ctx context.Context, tx *sql.Tx, pg bool, projectID string, batch []events.Event, inserted map[string]bool, late *LateContent) error {
	if late == nil {
		return nil
	}
	late.Runs = nil
	ids := runsOf(batch, inserted)
	for len(ids) > 0 {
		n := min(len(ids), lateContentChunk)
		runs, err := readLateRuns(ctx, tx, pg, projectID, ids[:n])
		if err != nil {
			return err
		}
		ids = ids[n:]
		for _, run := range runs {
			if !events.ExecutionStatus(run.status).IsTerminal() {
				continue
			}
			if err := markLateRun(ctx, tx, pg, projectID, run.id, lateInput(run, late)); err != nil {
				return err
			}
			late.Runs = append(late.Runs, run.id)
		}
	}
	return nil
}

// endedChecks is what an insert of a run saved already ended adds to
// the plain insert: the checks input, and the time its content came.
// The time is nil on Postgres, where the statement reads the database's
// clock.
func endedChecks(pg bool, e *events.Execution, checksInput string) (input sql.NullString, contentAt sql.NullTime) {
	if checksInput == "" || !e.Status.IsTerminal() {
		return input, contentAt
	}
	input = sql.NullString{String: checksInput, Valid: true}
	if !pg {
		contentAt = sql.NullTime{Time: checksClock(), Valid: true}
	}
	return input, contentAt
}

// CreateEndedExecutionSent: see ExecutionStore.
func (s *SQLiteStore) CreateEndedExecutionSent(ctx context.Context, e *events.Execution, sent, checksInput string) (bool, error) {
	return s.insertExecution(ctx, e, sent, true, checksInput)
}

// CreateEndedExecutionSent is the Postgres twin.
func (s *PostgresStore) CreateEndedExecutionSent(ctx context.Context, e *events.Execution, sent, checksInput string) (bool, error) {
	return s.insertExecution(ctx, e, sent, true, checksInput)
}

// quietMicros is a quiet time as Postgres is given it: whole
// microseconds, the precision of its clock.
func quietMicros(quiet time.Duration) int64 { return quiet.Microseconds() }
