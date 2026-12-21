package store

import (
	"context"
	"fmt"
	"time"
)

// ListLLMCallCostsInRange: see the interface doc.
func (s *SQLiteStore) ListLLMCallCostsInRange(ctx context.Context, projectID string, from, to time.Time) ([]LLMCallCost, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT e.timestamp,
		       COALESCE(json_extract(e.payload, '$.model'), ''),
		       COALESCE(json_extract(e.payload, '$.provider'), ''),
		       json_extract(e.payload, '$.input_tokens'),
		       json_extract(e.payload, '$.output_tokens'),
		       json_extract(e.payload, '$.estimated_cost_usd')
		FROM events e
		JOIN executions x ON x.project_id = e.project_id AND x.execution_id = e.execution_id
		WHERE x.project_id = ?
		  AND e.event_type = 'llm_call'
		  AND e.timestamp >= ?
		  AND e.timestamp < ?
	`, projectID, from.UTC(), to.UTC()) // time.Time bounds, never Format(...)
	if err != nil {
		return nil, fmt.Errorf("list llm call costs: %w", err)
	}
	defer rows.Close()
	var out []LLMCallCost
	for rows.Next() {
		var c LLMCallCost
		var ts string
		// Numbers are converted here, whatever type the content gave
		// them, so a value no number type holds never fails the report
		// (capped_totals.go).
		var in, outTok, est any // any: SQLite returns a number in content as an integer, a real or text
		if err := rows.Scan(&ts, &c.Model, &c.Provider, &in, &outTok, &est); err != nil {
			return nil, fmt.Errorf("scan llm call cost: %w", err)
		}
		c.At, _ = time.Parse(time.RFC3339, ts)
		c.InputTokens, c.OutputTokens = tokenCount(eventNumber(in)), tokenCount(eventNumber(outTok))
		c.EstimatedCostUSD = eventNumber(est)
		out = append(out, c)
	}
	return out, rows.Err()
}
