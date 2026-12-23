package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// plainIDBytes is the longest id or event type that always fits
// Postgres's btree index entries (2704 bytes at most, with the number or
// time stored beside it). A longer one fits only if Postgres compresses
// it enough, which only Postgres can tell.
const plainIDBytes = 2000

// tooLongToIndex reports Postgres refusing an index entry too large to
// keep (program_limit_exceeded, as "index row size exceeds maximum").
func tooLongToIndex(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "54000"
}

// noTempTables reports Postgres refusing a temporary table for lack of
// the privilege (insufficient_privilege).
func noTempTables(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42501"
}

// eventsTooLongToIndex returns the events of batch holding an id or type
// that Postgres cannot index. Each event with one longer than
// plainIDBytes is tried against a temporary table indexed exactly as the
// events table is, in a transaction that is always rolled back, so an
// event is refused only when Postgres itself would refuse it and every
// event the released server kept is kept. Each try's savepoint is
// released, so they never nest. A database user who may not create
// temporary tables (Postgres allows it by default) gets no answer: the
// events are saved as the released server saved them.
//
// The transaction is begun on the handle underneath, without the notice
// a save gives (save_notice.go): nothing of it is kept, and an upload
// that has only asked this question has saved nothing yet.
func (s *PostgresStore) eventsTooLongToIndex(ctx context.Context, batch []events.Event) (map[string]bool, error) {
	out := map[string]bool{} // max: one entry per event of the batch
	long := make([]events.Event, 0, len(batch))
	for _, e := range batch {
		if len(e.EventID) > plainIDBytes || len(e.ExecutionID) > plainIDBytes || len(e.EventType) > plainIDBytes {
			long = append(long, e)
		}
	}
	if len(long) == 0 {
		return out, nil
	}
	tx, err := s.db.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("index probe: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE mesedi_index_probe (event_id text, execution_id text, sequence bigint, event_type text, "timestamp" timestamptz) ON COMMIT DROP`); err != nil {
		if noTempTables(err) {
			s.logger.Warn("index probe: the database user may not create temporary tables; long ids are not checked before saving")
			return out, nil
		}
		return nil, fmt.Errorf("index probe: %w", err)
	}
	for _, q := range []string{
		`CREATE INDEX ON mesedi_index_probe (event_id)`,
		`CREATE INDEX ON mesedi_index_probe (execution_id, sequence)`,
		`CREATE INDEX ON mesedi_index_probe (event_type, "timestamp")`,
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return nil, fmt.Errorf("index probe: %w", err)
		}
	}
	for _, e := range long {
		if _, err := tx.ExecContext(ctx, `SAVEPOINT probe`); err != nil {
			return nil, fmt.Errorf("index probe: %w", err)
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO mesedi_index_probe VALUES ($1, $2, $3, $4, $5)`,
			e.EventID, e.ExecutionID, int64(e.Sequence), string(e.EventType), e.Timestamp)
		switch {
		case tooLongToIndex(err):
			out[e.EventID] = true
		case err != nil:
			return nil, fmt.Errorf("index probe: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT probe; RELEASE SAVEPOINT probe`); err != nil {
			return nil, fmt.Errorf("index probe: %w", err)
		}
	}
	return out, nil
}
