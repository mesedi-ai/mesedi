package store

// An event resent under an id that is already saved.
//
// An SDK sends an upload again when it never heard the answer: the
// connection dropped, or it stopped waiting just after the save. Until
// batch 14 the repeat broke the events table's unique id, the server
// answered 500 (paging the operator), and after four tries the SDK
// reported as lost an upload that was saved. Now an event resent exactly
// as it was saved is skipped and the save succeeds; an event resent with
// different content under a saved id is refused with ErrEventChanged and
// nothing of its batch is saved (owner decision, 18 December 2026).

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// RefusedKind says why the store refused one event of a batch.
type RefusedKind int

const (
	// RefusedIDTaken: the id is already used by another project's event;
	// event ids are unique across the whole server.
	RefusedIDTaken RefusedKind = iota + 1
	// RefusedRunGone: the event's run is no longer one of the project's
	// runs (it was removed after the upload's run check).
	RefusedRunGone
	// RefusedUnstorable: the event's id or type holds a NUL character
	// or is too long to index, which Postgres cannot store.
	RefusedUnstorable
)

// EventRefusedError refuses one event of a batch; nothing of the batch
// is saved, and the caller may save the batch again without that event.
type EventRefusedError struct {
	EventID string
	Kind    RefusedKind
}

func (e *EventRefusedError) Error() string {
	switch e.Kind {
	case RefusedIDTaken:
		return "an event's id is already used by another project's event"
	case RefusedRunGone:
		return "an event's run is not one of this project's runs"
	default:
		return "an event id or type holds a NUL character or is too long, which this database cannot store"
	}
}

// ErrEventChanged reports an event resent under an id that is already
// saved with different content.
var ErrEventChanged = errors.New("an event with this id is already saved with different content")

// EventChangedError names the changed event; errors.Is matches it to
// ErrEventChanged.
type EventChangedError struct{ EventID string }

func (e *EventChangedError) Error() string {
	return "event " + e.EventID + ": " + ErrEventChanged.Error()
}

// Is reports a match with ErrEventChanged.
func (e *EventChangedError) Is(target error) bool { return target == ErrEventChanged }

// WrittenByMesedi is the fingerprint saved with an event Mesedi writes
// itself (a finding), so an event a client sends under a finding's id is
// recognised as changed before any check runs, never as a resend.
const WrittenByMesedi = "written-by-mesedi"

// sentFingerprint is what an event's sent_sha256 column holds: its
// fingerprint as sent, WrittenByMesedi for an event the handler did not
// receive from the client, and "" when the caller keeps no fingerprints.
func sentFingerprint(info SentInfo, id string) string {
	if info.Sent == nil {
		return ""
	}
	if fp, sent := info.Sent[id]; sent {
		return fp
	}
	return WrittenByMesedi
}

// lockOrder returns batch with the client's events sorted by id, then
// Mesedi's findings in their order (each after its own event), so every
// save takes row locks in one order.
func lockOrder(batch []events.Event, info SentInfo) []events.Event {
	out := make([]events.Event, 0, len(batch))
	var findings []events.Event
	for _, e := range batch {
		if _, isFinding := info.ParentOf[e.EventID]; isFinding {
			findings = append(findings, e)
		} else {
			out = append(out, e)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].EventID < out[j].EventID })
	return append(out, findings...)
}

// unstorableID reports an id Postgres cannot hold in any case: one with
// a NUL character, which a text column refuses. Whether a long id fits
// an index only Postgres can tell, as it compresses an entry before
// checking its size: a run is tried (tooLongToIndex), an event probed
// (eventsTooLongToIndex).
func unstorableID(id string) bool {
	return strings.ContainsRune(id, 0)
}

// ErrUnstorable refuses a run this database cannot hold: an id holding a
// NUL character or too long to index. Its other text is repaired.
var ErrUnstorable = errors.New("this run holds an id this database cannot store")

// SentInfo is what the upload handler knows about a batch beyond its
// events (ingest_resends.go).
type SentInfo struct {
	// Sent maps an event id to the SHA-256 of the event's bytes as sent
	// (migration 068). Events missing from it keep none.
	Sent map[string]string
	// ParentOf maps a finding Mesedi wrote (a dlp_scan_result or an
	// injection_scan_result) to the event it was found in. A finding is
	// saved only when that event is saved by the same call, so a resent
	// or repeated event never gets a second finding.
	ParentOf map[string]string
	// TimeFilled names events sent without a time, which the server
	// filled in; a saved copy cannot be compared on its time.
	TimeFilled map[string]bool
}

// checkRepeatedEvent is called when an event's insert saved nothing
// because its id was already saved. When both the saved event and this
// one carry a fingerprint as sent, those decide. Otherwise, for an event
// saved before migration 068, the saved row is compared with this one's
// run, type, sequence, duration, payload and, unless the server filled
// it in, time. It returns nil when the saved event is the same, and
// ErrEventChanged, naming the id, when it is not.
//
// The handler recognises resends by fingerprint before any check runs
// (HandleIngestEvents), so this is the backstop: two copies of one
// upload arriving at once, and events saved before migration 068.
func checkRepeatedEvent(ctx context.Context, tx *sql.Tx, pg bool, evt *events.Event, ts any, payload string, info SentInfo) error { // any: the time as each database takes it, time.Time or text
	// Ids are unique across the whole server: an id saved in another
	// project's run is not a resend; the upload refuses that event alone.
	owners := `SELECT COALESCE((SELECT x.project_id FROM executions x WHERE x.execution_id = e.execution_id), ''),
		COALESCE((SELECT y.project_id FROM executions y WHERE y.execution_id = ?), '')
		FROM events e WHERE e.event_id = ?`
	if pg {
		owners = `SELECT COALESCE((SELECT x.project_id FROM executions x WHERE x.execution_id = e.execution_id), ''),
		COALESCE((SELECT y.project_id FROM executions y WHERE y.execution_id = $1), '')
		FROM events e WHERE e.event_id = $2`
	}
	var savedIn, sentIn string
	if err := tx.QueryRowContext(ctx, owners, evt.ExecutionID, evt.EventID).Scan(&savedIn, &sentIn); err != nil {
		return fmt.Errorf("compare repeated event %s: %w", evt.EventID, err)
	}
	if sentIn == "" {
		return &EventRefusedError{EventID: evt.EventID, Kind: RefusedRunGone}
	}
	if savedIn != sentIn {
		return &EventRefusedError{EventID: evt.EventID, Kind: RefusedIDTaken}
	}
	sent := sentFingerprint(info, evt.EventID)
	if sent != "" {
		q := "SELECT sent_sha256 FROM events WHERE event_id = ?"
		if pg {
			q = "SELECT sent_sha256 FROM events WHERE event_id = $1"
		}
		var saved string
		if err := tx.QueryRowContext(ctx, q, evt.EventID).Scan(&saved); err != nil {
			return fmt.Errorf("compare repeated event %s: %w", evt.EventID, err)
		}
		if saved != "" {
			if saved != sent {
				return &EventChangedError{EventID: evt.EventID}
			}
			return nil
		}
	}
	q := `SELECT COUNT(*) FROM events WHERE event_id = ? AND execution_id = ? AND event_type = ?
		AND sequence = ? AND duration_ms IS ? AND payload = ?`
	if pg {
		q = `SELECT COUNT(*) FROM events WHERE event_id = $1 AND execution_id = $2 AND event_type = $3
		AND sequence = $4 AND duration_ms IS NOT DISTINCT FROM $5 AND payload = $6`
	}
	args := []any{evt.EventID, evt.ExecutionID, evt.EventType, evt.Sequence, nullInt64(evt.DurationMs), payload} // any: query arguments of mixed types
	if !info.TimeFilled[evt.EventID] {
		if pg {
			q += " AND timestamp = $7"
		} else {
			q += " AND timestamp = ?"
		}
		args = append(args, ts)
	}
	var same int
	if err := tx.QueryRowContext(ctx, q, args...).Scan(&same); err != nil {
		return fmt.Errorf("compare repeated event %s: %w", evt.EventID, err)
	}
	if same == 0 {
		return &EventChangedError{EventID: evt.EventID}
	}
	return nil
}

// sentFingerprints returns, for each of ids saved in one of projectID's
// runs, its fingerprint as sent; an event saved before migration 068 maps
// to "". Ids not saved, or saved in another project's run, are absent.
func (r digestRepo) sentFingerprints(ctx context.Context, projectID string, ids []string) (map[string]string, error) {
	out := make(map[string]string) // max: one entry per id asked about
	if len(ids) == 0 {
		return out, nil
	}
	sub, param, err := r.idsParam(ids)
	if err != nil {
		return nil, err
	}
	rows, err := r.db.QueryContext(ctx, r.q(`SELECT e.event_id, e.sent_sha256 FROM events e
		JOIN executions x ON x.execution_id = e.execution_id
		WHERE x.project_id = ? AND e.event_id IN (`+sub+`)`), projectID, param)
	if err != nil {
		return nil, fmt.Errorf("sent fingerprints: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, sent string
		if err := rows.Scan(&id, &sent); err != nil {
			return nil, fmt.Errorf("sent fingerprints scan: %w", err)
		}
		out[id] = sent
	}
	return out, rows.Err()
}

func (s *SQLiteStore) SentFingerprints(ctx context.Context, projectID string, ids []string) (map[string]string, error) {
	return s.digests().sentFingerprints(ctx, projectID, ids)
}

func (s *PostgresStore) SentFingerprints(ctx context.Context, projectID string, ids []string) (map[string]string, error) {
	return s.digests().sentFingerprints(ctx, projectID, ids)
}

// SaveEvents saves a batch whose events carry no fingerprint as sent.
func (s *SQLiteStore) SaveEvents(ctx context.Context, batch []events.Event) error {
	_, err := s.SaveEventsSent(ctx, batch, SentInfo{})
	return err
}

// SaveEvents saves a batch whose events carry no fingerprint as sent.
func (s *PostgresStore) SaveEvents(ctx context.Context, batch []events.Event) error {
	_, err := s.SaveEventsSent(ctx, batch, SentInfo{})
	return err
}

// ownedExecutionIDs returns which of ids name runs of projectID.
func (r digestRepo) ownedExecutionIDs(ctx context.Context, projectID string, ids []string) (map[string]bool, error) {
	out := make(map[string]bool) // max: one entry per id asked about
	if len(ids) == 0 {
		return out, nil
	}
	sub, param, err := r.idsParam(ids)
	if err != nil {
		return nil, err
	}
	rows, err := r.db.QueryContext(ctx, r.q(`SELECT execution_id FROM executions
		WHERE project_id = ? AND execution_id IN (`+sub+`)`), projectID, param)
	if err != nil {
		return nil, fmt.Errorf("owned execution ids: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("owned execution ids scan: %w", err)
		}
		out[id] = true
	}
	return out, rows.Err()
}

func (s *SQLiteStore) OwnedExecutionIDs(ctx context.Context, projectID string, ids []string) (map[string]bool, error) {
	return s.digests().ownedExecutionIDs(ctx, projectID, ids)
}

func (s *PostgresStore) OwnedExecutionIDs(ctx context.Context, projectID string, ids []string) (map[string]bool, error) {
	return s.digests().ownedExecutionIDs(ctx, projectID, ids)
}

// eventIDsUsedElsewhere returns which of ids are saved in runs of
// projects other than projectID.
func (r digestRepo) eventIDsUsedElsewhere(ctx context.Context, projectID string, ids []string) (map[string]bool, error) {
	out := make(map[string]bool) // max: one entry per id asked about
	if len(ids) == 0 {
		return out, nil
	}
	sub, param, err := r.idsParam(ids)
	if err != nil {
		return nil, err
	}
	rows, err := r.db.QueryContext(ctx, r.q(`SELECT e.event_id FROM events e
		JOIN executions x ON x.execution_id = e.execution_id
		WHERE x.project_id <> ? AND e.event_id IN (`+sub+`)`), projectID, param)
	if err != nil {
		return nil, fmt.Errorf("event ids used elsewhere: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("event ids used elsewhere scan: %w", err)
		}
		out[id] = true
	}
	return out, rows.Err()
}

func (s *SQLiteStore) EventIDsUsedElsewhere(ctx context.Context, projectID string, ids []string) (map[string]bool, error) {
	return s.digests().eventIDsUsedElsewhere(ctx, projectID, ids)
}

func (s *PostgresStore) EventIDsUsedElsewhere(ctx context.Context, projectID string, ids []string) (map[string]bool, error) {
	return s.digests().eventIDsUsedElsewhere(ctx, projectID, ids)
}
