package store

// Whether a run's end-of-run checks finished (migration 075).
//
// A run's end is saved first and checked second. The save and the
// record of what the checks need are one statement (SaveRunEnd), so a
// run can never be saved as ended without the server also holding what
// it takes to check it later. The checks set checks_finished_at when
// they ran to the end with no database error; until then the run is an
// ended run awaiting its checks, and the background pass
// (api.RunChecksScheduler) finds it here and runs them.
//
// One run's checks run in one server process at a time (migration 077).
// The process that runs them holds the run's lease: its name is in
// checks_holder, put there by the statement that saved the run's end
// (SaveRunEnd) or by a claim (ClaimRunChecks), each one UPDATE that
// only one process can win for a given run and moment. The holder
// clears its name when its checks end (MarkRunChecksFinished,
// ReleaseRunChecks). A holder that stopped without doing so is passed
// over once its last start is as old as the lease is long.
//
// One clock stamps every lease and judges every lease, so the clocks of
// the server processes play no part:
//
//   - On Postgres it is the database's clock. The stamp is now() in the
//     statement that takes the lease, and "has this lease expired" is
//     decided in SQL against now(), or, for a caller that reads the
//     row, from RunChecks.LeaseAge, which the same SELECT computes from
//     now(). No statement here takes a time from the caller for either.
//     Each statement is its own transaction, so now() is the moment the
//     statement began.
//   - On SQLite the database is one file on one machine, so every
//     process that opens it reads that machine's clock, and the store
//     reads it here (checksClock) at each call. The caller gives no
//     time on SQLite either.
//
// The caller says only how long a lease lasts.
//
// The finished mark also records which save of the run's end its
// checks ran for (checks_finished_save, migration 078), so a caller
// that waited on those checks from another process can tell them from
// the checks of a run end saved after its own.
//
// Checks are also owed for content that reaches a run after it ended: a
// run saved already ended, and an event saved to an ended run
// (migration 079, run_checks_content.go). Such a run holds an input
// like any other run awaiting its checks, and the time its content
// came.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// awaitingChecks selects ended runs whose checks are still to finish.
// SaveRunEnd sets checks_input with a final status and clears
// checks_finished_at, and so do the insert of a run saved already ended
// and the save of an event to an ended run (run_checks_content.go);
// MarkRunChecksFinished sets one and clears the other; nothing else
// writes either. So a run awaits its checks exactly while it holds an
// input. It is the predicate of
// idx_executions_checks_unfinished, word for word, so every query that
// uses it reads that small index and not the table.
const awaitingChecks = `checks_input IS NOT NULL`

// RunChecks is what a run's row says about its end-of-run checks.
type RunChecks struct {
	// Ended is whether the run has a final status.
	Ended bool
	// FinishedAt is when the checks last ran to the end; zero when they
	// have not.
	FinishedAt time.Time
	// FinishedSave names the save of the run's end whose checks those
	// were, as the finished mark gave it; empty when the checks have not
	// finished, and for a run marked before migration 078.
	FinishedSave string
	// AttemptedAt is when the checks were last started, by the clock the
	// store stamps leases with; zero when never.
	AttemptedAt time.Time
	// LeaseAge is how long ago that was, measured by the same clock in
	// the same read; zero when the checks were never started. Whether a
	// lease is still live is decided from it, never by comparing
	// AttemptedAt with a clock of the caller's.
	LeaseAge time.Duration
	// Attempts counts the starts by a claim, the background pass's or a
	// waiting request's, since the run's end was last saved. The start a
	// save itself makes is not counted.
	Attempts int
	// Holder names the server process running the checks now; empty
	// when none is.
	Holder string
	// Input is what the run's end sent that the checks read, as saved by
	// SaveRunEnd, by the insert of a run saved already ended, or by the
	// save of an event to an ended run. A run awaits its checks exactly
	// while it holds one: it is empty once they finished, and for a run
	// whose end nobody recorded this way (not ended, ended before
	// migration 075, or saved already ended before migration 079).
	Input string
	// ContentAt is when content last reached the run after it ended (a
	// run record saved already ended, or an event saved to the ended
	// run), by the clock the store stamps leases with; zero when none
	// has since the run's end was last saved or its checks last
	// finished.
	ContentAt time.Time
}

// RunEndLease is how a run's end asks for the lease on the run's
// checks as it is saved.
type RunEndLease struct {
	// Holder names the server process that would run the checks.
	Holder string
	// Length is how long a lease lasts. One stamped that long ago or
	// longer, by the store's clock, has expired, whoever holds it.
	Length time.Duration
	// MustHold makes the save happen only if it takes the lease. When
	// another process holds it, nothing is saved and the answer is
	// ErrRunChecksHeld.
	MustHold bool
}

// RunChecksClaim is how a process asks for the lease on a run that
// awaits its checks.
type RunChecksClaim struct {
	// Holder names the server process that would run the checks.
	Holder string
	// Length is how long a lease lasts. One stamped that long ago or
	// longer, by the store's clock, has expired, whoever holds it.
	Length time.Duration
	// Released also takes a run no process holds, however lately its
	// checks were last started. A request waiting for the run asks this
	// way. The background pass does not, so it starts one run's checks
	// at most once every lease.
	Released bool
	// Quiet is how long a run must have received no content since it
	// ended before a claim that is not Released takes it. Such a claim
	// also takes, whatever the run's last start, a run that received
	// content after it ended, that no process holds, and that no claim
	// has started since that content came. So the background pass
	// checks late content once it has been quiet this long, and tries
	// again after a failure only once every lease, as for any run.
	Quiet time.Duration
}

// ErrRunChecksHeld is SaveRunEnd's answer when the lease had to be
// taken and another process holds it.
var ErrRunChecksHeld = errors.New("the run's checks are held by another process")

// RunChecksRef names one run awaiting its checks.
type RunChecksRef struct {
	ProjectID   string
	ExecutionID string
}

// RunChecksPage says which part of the runs awaiting their checks one
// listing reads. Projects are read in the order of their ids, which is
// the database's own order of them: the caller only ever hands back an
// id a listing gave it, and compares none itself.
type RunChecksPage struct {
	// AfterProject is the project id the listing starts after; empty to
	// start at the first project.
	AfterProject string
	// Projects is the most projects listed.
	Projects int
	// PerProject is the most runs listed of any one project.
	PerProject int
	// Quiet is the quiet time of the claims the listing is for
	// (RunChecksClaim.Quiet).
	Quiet time.Duration
}

// RunChecksCount is how many of a project's ended runs await their
// checks: Waiting ones the background pass will still try, Stopped ones
// it has tried as often as it may.
type RunChecksCount struct {
	Waiting int
	Stopped int
}

// runEndChecks is the part of a run's end that SaveRunEnd adds to the
// plain update.
type runEndChecks struct {
	input string
	lease RunEndLease
}

// checksClock is the clock the SQLite store stamps and judges leases
// by: this machine's. A SQLite database is one file on one machine, so
// every process that opens it reads the same clock here.
func checksClock() time.Time { return time.Now().UTC() }

// leaseMicros is a lease's length as Postgres is given it: whole
// microseconds, the precision of its clock.
func leaseMicros(length time.Duration) int64 { return length.Microseconds() }

// leaseOpen is true of a row whose lease the process named by the
// first value may take: no checks are owed, no process holds them, that
// process holds them already, or the holder's last start is as old as
// the lease is long. It is written once for each database and used by
// SaveRunEnd. On SQLite the second value is the store's clock less the
// lease's length; on Postgres it is the lease's length in microseconds,
// taken from the database's clock in the statement.
const (
	leaseOpenSQLite = `(checks_input IS NULL OR checks_holder IS NULL OR checks_holder = ?
		OR checks_attempted_at IS NULL OR checks_attempted_at <= ?)`
	leaseOpenPostgres = `(checks_input IS NULL OR checks_holder IS NULL OR checks_holder = $12
		OR checks_attempted_at IS NULL OR checks_attempted_at <= now() - $13::bigint * interval '1 microsecond')`
)

// claimOpen is true of a row a claim may take.
//
// A claim that also takes released runs (a waiting request's): the
// run's last start is as old as the lease is long, or no process holds
// it.
//
// Any other claim (the background pass's): the run's last start is as
// old as the lease is long, or the run received content after it ended
// that no claim has started the checks for and no process holds it
// (claimLate); and, either way, that content has been quiet for the
// claim's quiet time. On SQLite the two values are the store's clock
// less the lease's length and less the quiet time; on Postgres they are
// those lengths in microseconds, taken from the database's clock in the
// statement: claimStalePostgres numbers them as the claim's statement
// does, listOpenPostgres as the listing's does.
const (
	claimLate             = `(checks_content_at IS NOT NULL AND checks_holder IS NULL AND checks_attempts = 0)`
	claimStaleSQLite      = `((checks_attempted_at IS NULL OR checks_attempted_at <= ? OR ` + claimLate + `) AND (checks_content_at IS NULL OR checks_content_at <= ?))`
	claimReleasedSQLite   = `(checks_attempted_at IS NULL OR checks_attempted_at <= ? OR checks_holder IS NULL)`
	claimStalePostgres    = `((checks_attempted_at IS NULL OR checks_attempted_at <= now() - $4::bigint * interval '1 microsecond' OR ` + claimLate + `) AND (checks_content_at IS NULL OR checks_content_at <= now() - $6::bigint * interval '1 microsecond'))`
	claimReleasedPostgres = `(checks_attempted_at IS NULL OR checks_attempted_at <= now() - $4::bigint * interval '1 microsecond' OR checks_holder IS NULL)`
	listOpenPostgres      = `((checks_attempted_at IS NULL OR checks_attempted_at <= now() - $2::bigint * interval '1 microsecond' OR ` + claimLate + `) AND (checks_content_at IS NULL OR checks_content_at <= now() - $6::bigint * interval '1 microsecond'))`
)

// waitingSince orders one project's runs awaiting their checks, longest
// waiting first: by the later of when content last reached the run after
// it ended and when its checks were last started. So a run whose checks
// were tried and did not finish goes behind the runs that waited all
// that time, and does not keep the front of its project's line.
const waitingSince = `CASE WHEN checks_content_at IS NULL OR checks_attempted_at > checks_content_at
				THEN checks_attempted_at ELSE checks_content_at END`

// runEndHeld reads SaveRunEnd's one returned row: whether the lease is
// now the asking process's. No row means the run is missing or, when
// the lease had to be taken, held by another process; exists tells
// which.
func runEndHeld(row *sql.Row, lease RunEndLease, exists func() (bool, error)) (bool, error) {
	var holder sql.NullString
	err := row.Scan(&holder)
	if errors.Is(err, sql.ErrNoRows) {
		if !lease.MustHold {
			return false, ErrNotFound
		}
		there, xErr := exists()
		if xErr != nil {
			return false, fmt.Errorf("save run end: %w", xErr)
		}
		if !there {
			return false, ErrNotFound
		}
		return false, ErrRunChecksHeld
	}
	if err != nil {
		return false, fmt.Errorf("save run end: %w", err)
	}
	return holder.String == lease.Holder, nil
}

// scanRunChecks reads one run's checks state. When ageMicros is set the
// row carries one more column, the lease's age in microseconds as the
// database measured it; otherwise the caller measures it.
func scanRunChecks(row *sql.Row, ageMicros *sql.NullInt64) (RunChecks, error) {
	var status string
	var finished, attempted, content sql.NullTime
	var input, holder, finishedSave sql.NullString
	var c RunChecks
	dest := []any{&status, &finished, &attempted, &c.Attempts, &input, &holder, &finishedSave, &content} // any: the row's columns, of the types above
	if ageMicros != nil {
		dest = append(dest, ageMicros)
	}
	if err := row.Scan(dest...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RunChecks{}, ErrNotFound
		}
		return RunChecks{}, fmt.Errorf("read run checks: %w", err)
	}
	c.Ended = events.ExecutionStatus(status).IsTerminal()
	if finished.Valid {
		c.FinishedAt = finished.Time.UTC()
	}
	if attempted.Valid {
		c.AttemptedAt = attempted.Time.UTC()
	}
	if content.Valid {
		c.ContentAt = content.Time.UTC()
	}
	c.Input, c.Holder, c.FinishedSave = input.String, holder.String, finishedSave.String
	return c, nil
}

// ─────────────────────────────────────────────────────────────────────
// SQLite impl
// ─────────────────────────────────────────────────────────────────────

// SaveRunEnd: see ExecutionStore.
func (s *SQLiteStore) SaveRunEnd(ctx context.Context, e *events.Execution, checksInput string, lease RunEndLease) (bool, error) {
	return s.updateExecution(ctx, e, &runEndChecks{input: checksInput, lease: lease})
}

// GetRunChecks: see ExecutionStore.
func (s *SQLiteStore) GetRunChecks(ctx context.Context, executionID, projectID string) (RunChecks, error) {
	c, err := scanRunChecks(s.db.QueryRowContext(ctx, `
		SELECT status, checks_finished_at, checks_attempted_at, checks_attempts, checks_input, checks_holder,
		       checks_finished_save, checks_content_at
		FROM executions WHERE execution_id = ? AND project_id = ?
	`, executionID, projectID), nil)
	if err != nil {
		return RunChecks{}, err
	}
	if !c.AttemptedAt.IsZero() {
		c.LeaseAge = checksClock().Sub(c.AttemptedAt)
	}
	return c, nil
}

// MarkRunChecksFinished: see ExecutionStore.
func (s *SQLiteStore) MarkRunChecksFinished(ctx context.Context, executionID, projectID, checksInput, save string, at time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE executions SET checks_finished_at = ?, checks_finished_save = NULLIF(?, ''),
			checks_last_input = checks_input, checks_content_at = NULL,
			checks_input = NULL, checks_holder = NULL
		WHERE execution_id = ? AND project_id = ? AND checks_input = ?`,
		at.UTC(), save, executionID, projectID, checksInput)
	if err != nil {
		return false, fmt.Errorf("mark run checks finished: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ClaimRunChecks: see ExecutionStore.
func (s *SQLiteStore) ClaimRunChecks(ctx context.Context, ref RunChecksRef, claim RunChecksClaim, maxAttempts int) (RunChecks, bool, error) {
	var c RunChecks
	var input sql.NullString
	now := checksClock()
	args := []any{now, claim.Holder, ref.ExecutionID, ref.ProjectID, maxAttempts, now.Add(-claim.Length)} // any: the statement's values, of the column types
	open := claimReleasedSQLite
	if !claim.Released {
		open = claimStaleSQLite
		args = append(args, now.Add(-claim.Quiet))
	}
	err := s.db.QueryRowContext(ctx, `
		UPDATE executions SET checks_attempts = checks_attempts + 1, checks_attempted_at = ?,
			checks_holder = NULLIF(?, '')
		WHERE execution_id = ? AND project_id = ? AND `+awaitingChecks+`
		  AND checks_attempts < ?
		  AND `+open+`
		RETURNING checks_input, checks_attempts
	`, args...).Scan(&input, &c.Attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return RunChecks{}, false, nil
	}
	if err != nil {
		return RunChecks{}, false, fmt.Errorf("claim run checks: %w", err)
	}
	c.Ended, c.AttemptedAt, c.Input, c.Holder = true, now, input.String, claim.Holder
	return c, true, nil
}

// ReleaseRunChecks: see ExecutionStore.
func (s *SQLiteStore) ReleaseRunChecks(ctx context.Context, executionID, projectID, holder string) error {
	if _, err := s.db.ExecContext(ctx, `
		UPDATE executions SET checks_holder = NULL
		WHERE execution_id = ? AND project_id = ? AND checks_holder = ?`,
		executionID, projectID, holder); err != nil {
		return fmt.Errorf("release run checks: %w", err)
	}
	return nil
}

// ListRunsAwaitingChecks: see ExecutionStore.
func (s *SQLiteStore) ListRunsAwaitingChecks(ctx context.Context, lease time.Duration, maxAttempts int, page RunChecksPage) ([]RunChecksRef, error) {
	now := checksClock()
	rows, err := s.db.QueryContext(ctx, `
		SELECT project_id, execution_id FROM (
			SELECT project_id, execution_id,
			       ROW_NUMBER() OVER (PARTITION BY project_id ORDER BY `+waitingSince+` ASC, execution_id ASC) AS turn,
			       DENSE_RANK() OVER (ORDER BY project_id ASC) AS place
			FROM executions
			WHERE `+awaitingChecks+` AND checks_attempts < ?
			  AND `+claimStaleSQLite+`
			  AND project_id > ?
		) AS waiting
		WHERE turn <= ? AND place <= ?
		ORDER BY project_id ASC, turn ASC
	`, maxAttempts, now.Add(-lease), now.Add(-page.Quiet), page.AfterProject, page.PerProject, page.Projects)
	if err != nil {
		return nil, fmt.Errorf("list runs awaiting checks: %w", err)
	}
	return scanRunChecksRefs(rows)
}

// CountRunsAwaitingChecks: see ExecutionStore.
func (s *SQLiteStore) CountRunsAwaitingChecks(ctx context.Context, projectID string, maxAttempts int) (RunChecksCount, error) {
	var c RunChecksCount
	err := s.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(CASE WHEN checks_attempts < ? THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN checks_attempts >= ? THEN 1 ELSE 0 END), 0)
		FROM executions
		WHERE project_id = ? AND `+awaitingChecks,
		maxAttempts, maxAttempts, projectID).Scan(&c.Waiting, &c.Stopped)
	if err != nil {
		return RunChecksCount{}, fmt.Errorf("count runs awaiting checks: %w", err)
	}
	return c, nil
}

func scanRunChecksRefs(rows *sql.Rows) ([]RunChecksRef, error) {
	defer rows.Close()
	var out []RunChecksRef
	for rows.Next() {
		var r RunChecksRef
		if err := rows.Scan(&r.ProjectID, &r.ExecutionID); err != nil {
			return nil, fmt.Errorf("scan run awaiting checks: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list runs awaiting checks: %w", err)
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────────────
// Postgres impl
// ─────────────────────────────────────────────────────────────────────

// SaveRunEnd is the Postgres twin.
func (s *PostgresStore) SaveRunEnd(ctx context.Context, e *events.Execution, checksInput string, lease RunEndLease) (bool, error) {
	return s.updateExecution(ctx, e, &runEndChecks{input: checksInput, lease: lease})
}

// GetRunChecks is the Postgres twin. The lease's age is measured by the
// database's clock in the same read.
func (s *PostgresStore) GetRunChecks(ctx context.Context, executionID, projectID string) (RunChecks, error) {
	var age sql.NullInt64
	c, err := scanRunChecks(s.db.QueryRowContext(ctx, `
		SELECT status, checks_finished_at, checks_attempted_at, checks_attempts, checks_input, checks_holder,
		       checks_finished_save, checks_content_at,
		       (EXTRACT(EPOCH FROM (now() - checks_attempted_at)) * 1000000)::bigint
		FROM executions WHERE execution_id = $1 AND project_id = $2
	`, executionID, projectID), &age)
	if err != nil {
		return RunChecks{}, err
	}
	if age.Valid {
		c.LeaseAge = time.Duration(age.Int64) * time.Microsecond
	}
	return c, nil
}

// MarkRunChecksFinished is the Postgres twin.
func (s *PostgresStore) MarkRunChecksFinished(ctx context.Context, executionID, projectID, checksInput, save string, at time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE executions SET checks_finished_at = $1, checks_finished_save = NULLIF($5, ''),
			checks_last_input = checks_input, checks_content_at = NULL,
			checks_input = NULL, checks_holder = NULL
		WHERE execution_id = $2 AND project_id = $3 AND checks_input = $4`,
		at.UTC(), executionID, projectID, checksInput, save)
	if err != nil {
		return false, fmt.Errorf("mark run checks finished (postgres): %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ClaimRunChecks is the Postgres twin. The stamp and the test of the
// lease are both the database's clock, in the one statement.
func (s *PostgresStore) ClaimRunChecks(ctx context.Context, ref RunChecksRef, claim RunChecksClaim, maxAttempts int) (RunChecks, bool, error) {
	var c RunChecks
	var input sql.NullString
	var stamped time.Time
	args := []any{ref.ExecutionID, ref.ProjectID, maxAttempts, leaseMicros(claim.Length), claim.Holder} // any: the statement's values, of the column types
	open := claimReleasedPostgres
	if !claim.Released {
		open = claimStalePostgres
		args = append(args, quietMicros(claim.Quiet))
	}
	err := s.db.QueryRowContext(ctx, `
		UPDATE executions SET checks_attempts = checks_attempts + 1, checks_attempted_at = now(),
			checks_holder = NULLIF($5, '')
		WHERE execution_id = $1 AND project_id = $2 AND `+awaitingChecks+`
		  AND checks_attempts < $3
		  AND `+open+`
		RETURNING checks_input, checks_attempts, checks_attempted_at
	`, args...).Scan(&input, &c.Attempts, &stamped)
	if errors.Is(err, sql.ErrNoRows) {
		return RunChecks{}, false, nil
	}
	if err != nil {
		return RunChecks{}, false, fmt.Errorf("claim run checks (postgres): %w", err)
	}
	c.Ended, c.AttemptedAt, c.Input, c.Holder = true, stamped.UTC(), input.String, claim.Holder
	return c, true, nil
}

// ReleaseRunChecks is the Postgres twin.
func (s *PostgresStore) ReleaseRunChecks(ctx context.Context, executionID, projectID, holder string) error {
	if _, err := s.db.ExecContext(ctx, `
		UPDATE executions SET checks_holder = NULL
		WHERE execution_id = $1 AND project_id = $2 AND checks_holder = $3`,
		executionID, projectID, holder); err != nil {
		return fmt.Errorf("release run checks (postgres): %w", err)
	}
	return nil
}

// ListRunsAwaitingChecks is the Postgres twin.
func (s *PostgresStore) ListRunsAwaitingChecks(ctx context.Context, lease time.Duration, maxAttempts int, page RunChecksPage) ([]RunChecksRef, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT project_id, execution_id FROM (
			SELECT project_id, execution_id,
			       ROW_NUMBER() OVER (PARTITION BY project_id ORDER BY `+waitingSince+` ASC NULLS FIRST, execution_id ASC) AS turn,
			       DENSE_RANK() OVER (ORDER BY project_id ASC) AS place
			FROM executions
			WHERE `+awaitingChecks+` AND checks_attempts < $1
			  AND `+listOpenPostgres+`
			  AND project_id > $3
		) AS waiting
		WHERE turn <= $4 AND place <= $5
		ORDER BY project_id ASC, turn ASC
	`, maxAttempts, leaseMicros(lease), page.AfterProject, page.PerProject, page.Projects, quietMicros(page.Quiet))
	if err != nil {
		return nil, fmt.Errorf("list runs awaiting checks (postgres): %w", err)
	}
	return scanRunChecksRefs(rows)
}

// CountRunsAwaitingChecks is the Postgres twin.
func (s *PostgresStore) CountRunsAwaitingChecks(ctx context.Context, projectID string, maxAttempts int) (RunChecksCount, error) {
	var c RunChecksCount
	err := s.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(CASE WHEN checks_attempts < $1 THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN checks_attempts >= $1 THEN 1 ELSE 0 END), 0)
		FROM executions
		WHERE project_id = $2 AND `+awaitingChecks,
		maxAttempts, projectID).Scan(&c.Waiting, &c.Stopped)
	if err != nil {
		return RunChecksCount{}, fmt.Errorf("count runs awaiting checks (postgres): %w", err)
	}
	return c, nil
}
