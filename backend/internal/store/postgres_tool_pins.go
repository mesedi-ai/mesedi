package store

// Approval-time tool contract pins, Postgres implementation
// (migration 062). Twin of sqlite_tool_pins.go: same shape, same
// contract, $1/$2 placeholders instead of ?, and the struct and
// rationale live in the SQLite file.

import (
	"context"
	"fmt"
	"time"
)

// GetToolContractPins returns kind -> pinned_hash for one tool,
// empty map when nothing is pinned.
func (s *PostgresStore) GetToolContractPins(
	ctx context.Context,
	projectID, toolName string,
) (map[string]string, error) {
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT kind, pinned_hash
		 FROM tool_contract_pins
		 WHERE project_id = $1 AND tool_name = $2`,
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
// ordered by tool_name then kind.
func (s *PostgresStore) ListToolContractPins(
	ctx context.Context,
	projectID string,
) ([]*ToolContractPin, error) {
	rows, err := s.db.QueryContext(ctx, pgToolPinsQuery,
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

// pgToolPinsQuery is ListToolContractPins's query ($1 project id),
// shared with ToolContractPinsSize.
const pgToolPinsQuery = `SELECT ` + toolPinColumns + `
		 FROM tool_contract_pins
		 WHERE project_id = $1
		 ORDER BY tool_name ASC, kind ASC`

// GetToolContractPinRows returns the whole pin rows of one tool, with
// who made and who confirmed each, ordered by kind.
func (s *PostgresStore) GetToolContractPinRows(
	ctx context.Context,
	projectID, toolName string,
) ([]*ToolContractPin, error) {
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT `+toolPinColumns+`
		 FROM tool_contract_pins
		 WHERE project_id = $1 AND tool_name = $2
		 ORDER BY kind ASC
		 LIMIT $3`,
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
// (projectID, toolName, kind), with no maker recorded.
func (s *PostgresStore) UpsertToolContractPin(
	ctx context.Context,
	projectID, toolName, kind, pinnedHash string,
) error {
	return s.UpsertToolContractPinBy(ctx, projectID, toolName, kind, pinnedHash, PinMaker{})
}

// UpsertToolContractPinBy is UpsertToolContractPin with who is pinning
// the hash; what it does to a pin that is already there is in
// toolPinOnConflict.
func (s *PostgresStore) UpsertToolContractPinBy(
	ctx context.Context,
	projectID, toolName, kind, pinnedHash string,
	by PinMaker,
) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(
		ctx,
		`INSERT INTO tool_contract_pins
		   (project_id, tool_name, kind, pinned_hash, created_at, updated_at, made_by_kind, made_by_id)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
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
func (s *PostgresStore) ConfirmToolContractPin(
	ctx context.Context,
	projectID, toolName, kind, pinnedHash, confirmedBy string,
) error {
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := s.db.ExecContext(
		ctx,
		`UPDATE tool_contract_pins
		 SET confirmed_by = CASE WHEN confirmed_at = '' THEN $1 ELSE confirmed_by END,
		     confirmed_at = CASE WHEN confirmed_at = '' THEN $2 ELSE confirmed_at END
		 WHERE project_id = $3 AND tool_name = $4 AND kind = $5 AND pinned_hash = $6`,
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
// row matched.
func (s *PostgresStore) DeleteToolContractPin(
	ctx context.Context,
	projectID, toolName, kind string,
) error {
	res, err := s.db.ExecContext(
		ctx,
		`DELETE FROM tool_contract_pins
		 WHERE project_id = $1 AND tool_name = $2 AND kind = $3`,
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
