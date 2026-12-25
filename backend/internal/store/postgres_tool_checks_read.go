package store

import (
	"context"
	"fmt"
)

// postgresRunToolNames is sqliteRunToolNames for Postgres (run id $1,
// project $2).
const postgresRunToolNames = `
		SELECT DISTINCT (readable_jsonb(payload)->>'tool_name')
		FROM tool_events
		WHERE execution_id = $1 AND project_id = $2
		  AND COALESCE(readable_jsonb(payload)->>'status', 'ok') != 'failed'`

// ToolFirstSeenOfRun: Postgres twin; see the interface doc.
func (s *PostgresStore) ToolFirstSeenOfRun(
	ctx context.Context,
	executionID, projectID string,
) (map[string]map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT tool_name, kind, hash FROM tool_first_seen
		WHERE project_id = $2 AND tool_name IN (`+postgresRunToolNames+`)`,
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

// ToolContractPinsOfRun: Postgres twin; see the interface doc.
func (s *PostgresStore) ToolContractPinsOfRun(
	ctx context.Context,
	executionID, projectID string,
) ([]*ToolContractPin, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+toolPinColumns+`
		FROM tool_contract_pins
		WHERE project_id = $2 AND tool_name IN (`+postgresRunToolNames+`)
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

// postgresToolCheckCalls is sqliteToolCheckCalls for Postgres: run id
// $1, project $2, how many recent calls $3.
//
// Each saved payload is read as JSON once for a row, in the inner SELECT
// the OFFSET 0 keeps apart. The marks of every tool are gathered into
// one JSON object, book, that the second pass looks each call's tool up
// in. That pass therefore joins nothing but that single row, and its
// cost cannot depend on how the planner would have chosen to join the
// calls with a row for each tool.
const postgresToolCheckCalls = `
		WITH calls AS MATERIALIZED (
			SELECT c.content->>'tool_name' AS tool,
			       c.called_at,
			       c.own,
			       COALESCE(c.content->>'status', 'ok') = 'failed' AS failed,
			       COALESCE(c.content->>'tool_description', '') <> '' AS described,
			       COALESCE(c.content->>'input_schema_hash', '') <> '' AS declared
			FROM (
				SELECT readable_jsonb(ev.payload) AS content,
				       ev.timestamp AS called_at,
				       ev.execution_id = $1 AS own
				FROM tool_events ev
				WHERE ev.project_id = $2
				OFFSET 0
			) c
			WHERE c.content->>'tool_name' IN (` + postgresRunToolNames + `)
		),
		placed AS (
			SELECT tool, called_at, own, failed, described, declared,
			       ROW_NUMBER() OVER (PARTITION BY tool, own ORDER BY called_at DESC) AS place,
			       ROW_NUMBER() OVER (PARTITION BY tool, own, failed ORDER BY called_at DESC) AS place_not_failed
			FROM calls
		),
		marks AS (
			SELECT tool,
			       MIN(CASE WHEN NOT own AND place <= $3 THEN called_at END) AS recent_from,
			       MIN(CASE WHEN NOT own AND NOT failed AND place_not_failed <= $3 THEN called_at END) AS returns_from,
			       MIN(called_at) AS first_call,
			       MIN(CASE WHEN described THEN called_at END) AS first_described,
			       MIN(CASE WHEN declared THEN called_at END) AS first_declared
			FROM placed
			GROUP BY tool
		),
		book AS MATERIALIZED (
			SELECT COALESCE(jsonb_object_agg(tool, jsonb_build_array(
			           recent_from, returns_from, first_call, first_described, first_declared)),
			       '{}'::jsonb) AS marks
			FROM marks
			WHERE tool IS NOT NULL
		)
		SELECT w.tool, w.execution_id, w.execution_id = $1, w.failed, w.sequence,
		       w.description, w.schema_hash, w.return_value
		FROM (
			SELECT c.content->>'tool_name' AS tool, c.called_at, c.execution_id, c.sequence,
			       COALESCE(c.content->>'status', 'ok') = 'failed' AS failed,
			       c.content->>'tool_description' AS description,
			       c.content->>'input_schema_hash' AS schema_hash,
			       c.content->>'return_value' AS return_value,
			       b.marks->(c.content->>'tool_name') AS mark
			FROM (
				SELECT readable_jsonb(ev.payload) AS content,
				       ev.timestamp AS called_at, ev.execution_id, ev.sequence
				FROM tool_events ev
				WHERE ev.project_id = $2
				OFFSET 0
			) c
			CROSS JOIN book b
			OFFSET 0
		) w
		WHERE w.mark IS NOT NULL
		  AND (w.execution_id = $1
		       OR w.called_at >= (w.mark->>0)::timestamptz
		       OR (w.called_at >= (w.mark->>1)::timestamptz AND NOT w.failed)
		       OR w.called_at = (w.mark->>2)::timestamptz
		       OR w.called_at = (w.mark->>3)::timestamptz
		       OR w.called_at = (w.mark->>4)::timestamptz)
		ORDER BY w.tool ASC, w.called_at DESC, w.sequence DESC, w.execution_id DESC`

// EachToolCallOfRunTools: Postgres twin; see the interface doc.
func (s *PostgresStore) EachToolCallOfRunTools(
	ctx context.Context,
	executionID, projectID string,
	recent int,
	each ToolCheckCallFunc,
) error {
	rows, err := s.db.QueryContext(ctx, postgresToolCheckCalls, executionID, projectID, recent)
	if err != nil {
		return fmt.Errorf("read the calls of a run's tools: %w", err)
	}
	defer rows.Close()
	if err := eachToolCheckCall(ctx, rows, each); err != nil {
		return fmt.Errorf("read the calls of a run's tools: %w", err)
	}
	return nil
}
