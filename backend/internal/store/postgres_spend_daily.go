package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// ListLLMCallCostsInRange: Postgres twin; see the interface doc.
func (s *PostgresStore) ListLLMCallCostsInRange(ctx context.Context, projectID string, from, to time.Time) ([]LLMCallCost, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT e.timestamp,
		       COALESCE(readable_jsonb(e.payload)->>'model', ''),
		       COALESCE(readable_jsonb(e.payload)->>'provider', ''),
		       readable_jsonb(e.payload)->>'input_tokens',
		       readable_jsonb(e.payload)->>'output_tokens',
		       readable_jsonb(e.payload)->>'estimated_cost_usd'
		FROM readable_events e
		JOIN executions x ON x.project_id = e.project_id AND x.execution_id = e.execution_id
		WHERE x.project_id = $1
		  AND e.event_type = 'llm_call'
		  AND e.timestamp >= $2
		  AND e.timestamp < $3
	`, projectID, from.UTC(), to.UTC())
	if err != nil {
		return nil, fmt.Errorf("list llm call costs: %w", err)
	}
	defer rows.Close()
	var out []LLMCallCost
	for rows.Next() {
		var c LLMCallCost
		// Numbers are read as text and converted here, so a value no
		// number type holds never fails the report (capped_totals.go).
		var in, outTok, est sql.NullString
		if err := rows.Scan(&c.At, &c.Model, &c.Provider, &in, &outTok, &est); err != nil {
			return nil, fmt.Errorf("scan llm call cost: %w", err)
		}
		// UTC, as SQLite returns it: the report buckets calls by UTC day.
		c.At = c.At.UTC()
		c.InputTokens, c.OutputTokens = tokenCount(eventNumber(in.String)), tokenCount(eventNumber(outTok.String))
		c.EstimatedCostUSD = eventNumber(est.String)
		out = append(out, c)
	}
	return out, rows.Err()
}
