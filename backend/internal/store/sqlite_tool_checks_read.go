package store

import (
	"context"
	"fmt"
)

// sqliteRunToolNames selects the names of the tools a run called
// without failing (run id ?1, project ?2), as ListToolNamesInExecution
// does.
const sqliteRunToolNames = `
		SELECT DISTINCT json_extract(payload, '$.tool_name')
		FROM tool_events
		WHERE execution_id = ?1 AND project_id = ?2
		  AND COALESCE(json_extract(payload, '$.status'), 'ok') != 'failed'`

// ToolFirstSeenOfRun: see the interface doc.
func (s *SQLiteStore) ToolFirstSeenOfRun(
	ctx context.Context,
	executionID, projectID string,
) (map[string]map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT tool_name, kind, hash FROM tool_first_seen
		WHERE project_id = ?2 AND tool_name IN (`+sqliteRunToolNames+`)`,
		executionID, projectID)
	if err != nil {
		return nil, fmt.Errorf("read the first-seen rows of a run's tools: %w", err)
	}
	defer rows.Close()
	out := map[string]map[string]string{}
	for rows.Next() {
		var tool, kind, hash string
		if err := rows.Scan(&tool, &kind, &hash); err != nil {
			return nil, fmt.Errorf("scan tool_first_seen: %w", err)
		}
		if out[tool] == nil {
			out[tool] = map[string]string{}
		}
		out[tool][kind] = hash
	}
	return out, rows.Err()
}

// ToolContractPinsOfRun: see the interface doc.
func (s *SQLiteStore) ToolContractPinsOfRun(
	ctx context.Context,
	executionID, projectID string,
) ([]*ToolContractPin, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+toolPinColumns+`
		FROM tool_contract_pins
		WHERE project_id = ?2 AND tool_name IN (`+sqliteRunToolNames+`)
		ORDER BY tool_name ASC, kind ASC`,
		executionID, projectID)
	if err != nil {
		return nil, fmt.Errorf("read the pins of a run's tools: %w", err)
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
	return out, rows.Err()
}

// sqliteReadablePayload is an event's payload, or NULL when SQLite's
// JSON functions cannot read it: they refuse one nested more than 1,000
// deep, which is saved like any other. Such an event is a call of no
// tool, so it cannot stop the read for every later run of its project.
// The guard is on every read of the payload, because SQLite may test
// the conditions of a query in any order.
const sqliteReadablePayload = `CASE WHEN json_valid(ev.payload) THEN ev.payload END`

// sqliteToolCheckCalls is EachToolCallOfRunTools' query: run id ?1,
// project ?2, how many recent calls ?3.
//
// calls holds one narrow row for every call in the project of a tool the
// run used, so the ranking sorts no descriptions and no return values.
// marks finds, for each tool, the time of the oldest call the checks
// still read among other runs' calls, and among those that did not
// fail, and the times of the tool's first call, first described call
// and first call with a declared schema. Only the calls at or after the
// first mark, the calls that did not fail at or after the second, the
// calls at those first times, and the run's own are then read in full,
// so a tool with many failed calls has no more of them read than the
// recent ones. An event always belongs to a run of its own project (the
// table's foreign key), so the project is read from the event. A
// payload SQLite cannot read as JSON is left out
// (sqliteReadablePayload).
const sqliteToolCheckCalls = `
		WITH calls AS MATERIALIZED (
			SELECT json_extract(` + sqliteReadablePayload + `, '$.tool_name') AS tool,
			       ev.timestamp AS called_at,
			       ev.execution_id = ?1 AS own,
			       COALESCE(json_extract(` + sqliteReadablePayload + `, '$.status'), 'ok') = 'failed' AS failed,
			       COALESCE(json_extract(` + sqliteReadablePayload + `, '$.tool_description'), '') <> '' AS described,
			       COALESCE(json_extract(` + sqliteReadablePayload + `, '$.input_schema_hash'), '') <> '' AS declared
			FROM tool_events ev
			WHERE ev.project_id = ?2
			  AND json_extract(` + sqliteReadablePayload + `, '$.tool_name') IN (` + sqliteRunToolNames + `)
		),
		placed AS (
			SELECT tool, called_at, own, failed, described, declared,
			       ROW_NUMBER() OVER (PARTITION BY tool, own ORDER BY called_at DESC) AS place,
			       ROW_NUMBER() OVER (PARTITION BY tool, own, failed ORDER BY called_at DESC) AS place_not_failed
			FROM calls
		),
		marks AS MATERIALIZED (
			SELECT tool,
			       MIN(CASE WHEN NOT own AND place <= ?3 THEN called_at END) AS recent_from,
			       MIN(CASE WHEN NOT own AND NOT failed AND place_not_failed <= ?3 THEN called_at END) AS returns_from,
			       MIN(called_at) AS first_call,
			       MIN(CASE WHEN described THEN called_at END) AS first_described,
			       MIN(CASE WHEN declared THEN called_at END) AS first_declared
			FROM placed
			GROUP BY tool
		)
		SELECT m.tool, ev.execution_id, ev.execution_id = ?1,
		       COALESCE(json_extract(` + sqliteReadablePayload + `, '$.status'), 'ok') = 'failed',
		       ev.sequence,
		       json_extract(` + sqliteReadablePayload + `, '$.tool_description'),
		       json_extract(` + sqliteReadablePayload + `, '$.input_schema_hash'),
		       json_extract(` + sqliteReadablePayload + `, '$.return_value')
		FROM tool_events ev
		JOIN marks m ON m.tool = json_extract(` + sqliteReadablePayload + `, '$.tool_name')
		WHERE ev.project_id = ?2
		  AND (ev.execution_id = ?1
		       OR ev.timestamp >= m.recent_from
		       OR (ev.timestamp >= m.returns_from
		           AND COALESCE(json_extract(` + sqliteReadablePayload + `, '$.status'), 'ok') != 'failed')
		       OR ev.timestamp = m.first_call
		       OR ev.timestamp = m.first_described
		       OR ev.timestamp = m.first_declared)
		ORDER BY m.tool ASC, ev.timestamp DESC, ev.sequence DESC, ev.execution_id DESC`

// EachToolCallOfRunTools: see the interface doc.
func (s *SQLiteStore) EachToolCallOfRunTools(
	ctx context.Context,
	executionID, projectID string,
	recent int,
	each ToolCheckCallFunc,
) error {
	rows, err := s.db.QueryContext(ctx, sqliteToolCheckCalls, executionID, projectID, recent)
	if err != nil {
		return fmt.Errorf("read the calls of a run's tools: %w", err)
	}
	defer rows.Close()
	if err := eachToolCheckCall(ctx, rows, each); err != nil {
		return fmt.Errorf("read the calls of a run's tools: %w", err)
	}
	return nil
}
