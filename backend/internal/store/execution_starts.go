package store

// A run's start sent again (migration 069): the handler reads who owns a
// run id and its start's fingerprint as sent before it saves a start.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// RunStart is what a saved run's start tells a resent one.
type RunStart struct {
	// ProjectID owns the run: always the project asked about, as run ids
	// are unique within a project, never across projects.
	ProjectID string
	// Sent is the SHA-256 of the start as sent; empty for a run started
	// before migration 069.
	Sent string
}

// runStart returns the saved start of projectID's run executionID, or
// nil when the project has no run with that id.
func (r digestRepo) runStart(ctx context.Context, executionID, projectID string) (*RunStart, error) {
	if r.pg && unstorableID(executionID) {
		return nil, nil
	}
	var rs RunStart
	err := r.db.QueryRowContext(ctx, r.q(`SELECT project_id, sent_sha256 FROM executions WHERE execution_id = ? AND project_id = ?`),
		executionID, projectID).Scan(&rs.ProjectID, &rs.Sent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("run start: %w", err)
	}
	return &rs, nil
}

func (s *SQLiteStore) GetRunStart(ctx context.Context, executionID, projectID string) (*RunStart, error) {
	return s.digests().runStart(ctx, executionID, projectID)
}

func (s *PostgresStore) GetRunStart(ctx context.Context, executionID, projectID string) (*RunStart, error) {
	return s.digests().runStart(ctx, executionID, projectID)
}
