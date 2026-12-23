package store

// Approval-time tool contract pins, SQLite implementation
// (migration 062). Matches postgres_tool_pins.go field-for-field.
//
// A pin replaces the history-derived baseline for one half of a
// tool's contract (kind "definition" for the declared input schema
// hash, kind "description" for the normalized description hash).
// The detector compares the current call's hash against the pin
// directly: no call floor, no majority vote, so a contract that
// flips on call three fires on call three instead of becoming its
// own baseline by call four. History-based detection is untouched
// for unpinned (tool, kind) pairs.
//
// The caller (API handler) is responsible for validating kind
// against the two known values and pinned_hash against the expected
// 64-hex-character format; the store accepts any strings so a
// future third kind drops in without a store change.

import (
	"context"
	"fmt"
	"time"
)

// ToolContractPin is one row of the tool_contract_pins table.
//
// MadeByKind and MadeByID say who pinned the hash the row holds now:
// a signed-in person (PinMadeByPerson, their user id) or an API key
// (PinMadeByAPIKey, the key's id, never the key). Both are empty for a
// pin made before the maker was recorded (migration 076). ConfirmedAt
// and ConfirmedBy are set when a signed-in person confirms the pin, and
// are empty until then. A project that requires pins made with a key to
// be confirmed reads these four at run end (internal/api/tool_pin_lock.go).
type ToolContractPin struct {
	ProjectID   string `json:"-"`
	ToolName    string `json:"tool_name"`
	Kind        string `json:"kind"`
	PinnedHash  string `json:"pinned_hash"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
	MadeByKind  string `json:"made_by_kind"`
	MadeByID    string `json:"made_by_id"`
	ConfirmedAt string `json:"confirmed_at"`
	ConfirmedBy string `json:"confirmed_by"`
}

// Who can make a pin.
const (
	PinMadeByPerson = "person"
	PinMadeByAPIKey = "api_key"
)

// PinMaker is who is pinning a hash: Kind is PinMadeByPerson or
// PinMadeByAPIKey, ID the person's user id or the key's id. The zero
// value records no maker.
type PinMaker struct {
	Kind string
	ID   string
}

// toolPinColumns are the columns every read of a whole pin row selects,
// in the order scanToolPin reads them.
const toolPinColumns = `project_id, tool_name, kind, pinned_hash, created_at, updated_at,
		        made_by_kind, made_by_id, confirmed_at, confirmed_by`

// toolPinOnConflict is what saving a pin does to a row that is already
// there, the same on both databases. The hash and the time are always
// taken. The maker and the confirmation describe the pinned hash, so:
//
//   - a different hash records the new maker and clears the confirmation;
//   - the same hash keeps the maker, and keeps a confirmation;
//   - the same hash sent by a signed-in person, over a pin a person
//     neither made nor confirmed, is that person confirming it.
const toolPinOnConflict = `ON CONFLICT (project_id, tool_name, kind) DO UPDATE SET
		   pinned_hash = excluded.pinned_hash,
		   updated_at  = excluded.updated_at,
		   made_by_kind = CASE WHEN tool_contract_pins.pinned_hash <> excluded.pinned_hash
		                       THEN excluded.made_by_kind ELSE tool_contract_pins.made_by_kind END,
		   made_by_id   = CASE WHEN tool_contract_pins.pinned_hash <> excluded.pinned_hash
		                       THEN excluded.made_by_id ELSE tool_contract_pins.made_by_id END,
		   confirmed_at = CASE WHEN tool_contract_pins.pinned_hash <> excluded.pinned_hash THEN ''
		                       WHEN tool_contract_pins.confirmed_at = ''
		                            AND tool_contract_pins.made_by_kind <> '` + PinMadeByPerson + `'
		                            AND excluded.made_by_kind = '` + PinMadeByPerson + `'
		                       THEN excluded.updated_at ELSE tool_contract_pins.confirmed_at END,
		   confirmed_by = CASE WHEN tool_contract_pins.pinned_hash <> excluded.pinned_hash THEN ''
		                       WHEN tool_contract_pins.confirmed_at = ''
		                            AND tool_contract_pins.made_by_kind <> '` + PinMadeByPerson + `'
		                            AND excluded.made_by_kind = '` + PinMadeByPerson + `'
		                       THEN excluded.made_by_id ELSE tool_contract_pins.confirmed_by END`

// toolPinRowsLimit bounds GetToolContractPinRows. A tool has one pin
// for each kind, and there are two kinds.
const toolPinRowsLimit = 16

// pinScanner is the part of *sql.Rows scanToolPin needs.
type pinScanner interface {
	Scan(dest ...any) error // any: the columns' destinations
}

// scanToolPin reads one row selected with toolPinColumns.
func scanToolPin(rows pinScanner) (*ToolContractPin, error) {
	p := &ToolContractPin{}
	if err := rows.Scan(
		&p.ProjectID, &p.ToolName, &p.Kind,
		&p.PinnedHash, &p.CreatedAt, &p.UpdatedAt,
		&p.MadeByKind, &p.MadeByID, &p.ConfirmedAt, &p.ConfirmedBy,
	); err != nil {
		return nil, fmt.Errorf("scan tool_contract_pin row: %w", err)
	}
	return p, nil
}

// GetToolContractPins returns kind -> pinned_hash for one tool,
// empty map when nothing is pinned. Single query on the primary
// key's leading columns; the drift detector calls this once per
// tool per execution close.
func (s *SQLiteStore) GetToolContractPins(
	ctx context.Context,
	projectID, toolName string,
) (map[string]string, error) {
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT kind, pinned_hash
		 FROM tool_contract_pins
		 WHERE project_id = ? AND tool_name = ?`,
		projectID, toolName,
	)
	if err != nil {
		return nil, fmt.Errorf("get tool_contract_pins: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var kind, hash string
		if err := rows.Scan(&kind, &hash); err != nil {
			return nil, fmt.Errorf("scan tool_contract_pin: %w", err)
		}
		out[kind] = hash
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows.Err on tool_contract_pins scan: %w", err)
	}
	return out, nil
}

// ListToolContractPins returns every pin row for the project,
// ordered by tool_name then kind, for the dashboard listing.
func (s *SQLiteStore) ListToolContractPins(
	ctx context.Context,
	projectID string,
) ([]*ToolContractPin, error) {
	rows, err := s.db.QueryContext(ctx, sqliteToolPinsQuery,
		projectID,
	)
	if err != nil {
		return nil, fmt.Errorf("list tool_contract_pins: %w", err)
	}
	defer rows.Close()
	var out []*ToolContractPin
	for rows.Next() {
		p, err := scanToolPin(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows.Err on tool_contract_pins list: %w", err)
	}
	return out, nil
}

// sqliteToolPinsQuery is ListToolContractPins's query (project id),
// shared with ToolContractPinsSize.
const sqliteToolPinsQuery = `SELECT ` + toolPinColumns + `
		 FROM tool_contract_pins
		 WHERE project_id = ?
		 ORDER BY tool_name ASC, kind ASC`

// GetToolContractPinRows returns the whole pin rows of one tool, with
// who made and who confirmed each, ordered by kind.
func (s *SQLiteStore) GetToolContractPinRows(
	ctx context.Context,
	projectID, toolName string,
) ([]*ToolContractPin, error) {
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT `+toolPinColumns+`
		 FROM tool_contract_pins
		 WHERE project_id = ? AND tool_name = ?
		 ORDER BY kind ASC
		 LIMIT ?`,
		projectID, toolName, toolPinRowsLimit,
	)
	if err != nil {
		return nil, fmt.Errorf("get tool_contract_pin rows: %w", err)
	}
	defer rows.Close()
	var out []*ToolContractPin
	for rows.Next() {
		p, err := scanToolPin(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows.Err on tool_contract_pin rows: %w", err)
	}
	return out, nil
}

// UpsertToolContractPin records the approved contract hash for
// (projectID, toolName, kind), replacing any existing pin for the
// same triple, with no maker recorded (see UpsertToolContractPinBy).
func (s *SQLiteStore) UpsertToolContractPin(
	ctx context.Context,
	projectID, toolName, kind, pinnedHash string,
) error {
	return s.UpsertToolContractPinBy(ctx, projectID, toolName, kind, pinnedHash, PinMaker{})
}

// UpsertToolContractPinBy is UpsertToolContractPin with who is pinning
// the hash; what it does to a pin that is already there is in
// toolPinOnConflict.
func (s *SQLiteStore) UpsertToolContractPinBy(
	ctx context.Context,
	projectID, toolName, kind, pinnedHash string,
	by PinMaker,
) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(
		ctx,
		`INSERT INTO tool_contract_pins
		   (project_id, tool_name, kind, pinned_hash, created_at, updated_at, made_by_kind, made_by_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 `+toolPinOnConflict,
		projectID, toolName, kind, pinnedHash, now, now, by.Kind, by.ID,
	)
	if err != nil {
		return fmt.Errorf("upsert tool_contract_pin: %w", err)
	}
	return nil
}

// ConfirmToolContractPin records that confirmedBy, a signed-in person,
// confirmed the pin, provided it still pins pinnedHash; a pin already
// confirmed keeps its first confirmation. Returns ErrNotFound when no
// pin for that tool and kind holds that hash.
func (s *SQLiteStore) ConfirmToolContractPin(
	ctx context.Context,
	projectID, toolName, kind, pinnedHash, confirmedBy string,
) error {
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := s.db.ExecContext(
		ctx,
		`UPDATE tool_contract_pins
		 SET confirmed_by = CASE WHEN confirmed_at = '' THEN ? ELSE confirmed_by END,
		     confirmed_at = CASE WHEN confirmed_at = '' THEN ? ELSE confirmed_at END
		 WHERE project_id = ? AND tool_name = ? AND kind = ? AND pinned_hash = ?`,
		confirmedBy, now, projectID, toolName, kind, pinnedHash,
	)
	if err != nil {
		return fmt.Errorf("confirm tool_contract_pin: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("confirm tool_contract_pin rows-affected: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteToolContractPin removes a pin. Returns ErrNotFound when no
// row matched, so a caller cannot distinguish another project's pin
// from an absent one.
func (s *SQLiteStore) DeleteToolContractPin(
	ctx context.Context,
	projectID, toolName, kind string,
) error {
	res, err := s.db.ExecContext(
		ctx,
		`DELETE FROM tool_contract_pins
		 WHERE project_id = ? AND tool_name = ? AND kind = ?`,
		projectID, toolName, kind,
	)
	if err != nil {
		return fmt.Errorf("delete tool_contract_pin: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete tool_contract_pin rows-affected: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
