package store

import (
	"context"
	"time"
)

// APIKeysForProjectSize: see TextListReadStore.
func (s *PostgresStore) APIKeysForProjectSize(ctx context.Context, projectID string) (ListSize, error) {
	return pgListSize(ctx, s.db, pgAPIKeysForProjectQuery, []any{projectID}, apiKeyListTextColumns...) // any: query arguments of mixed types
}

// ProjectWebhooksSize: see TextListReadStore.
func (s *PostgresStore) ProjectWebhooksSize(ctx context.Context, projectID string) (ListSize, error) {
	return pgListSize(ctx, s.db, pgProjectWebhooksQuery, []any{projectID}, webhookListTextColumns...) // any: query arguments of mixed types
}

// EnabledProjectWebhooksSize: see TextListReadStore.
func (s *PostgresStore) EnabledProjectWebhooksSize(ctx context.Context, projectID string) (ListSize, error) {
	return pgListSize(ctx, s.db, pgEnabledWebhooksQuery, []any{projectID}, enabledWebhookTextColumns...) // any: query arguments of mixed types
}

// OrganizationInvitesSize: see TextListReadStore.
func (s *PostgresStore) OrganizationInvitesSize(ctx context.Context, orgID string, pendingOnly bool) (ListSize, error) {
	query, args := pgInvitesQuery(orgID, pendingOnly, time.Now().UTC())
	return pgListSize(ctx, s.db, query, args, inviteListTextColumns...)
}

// ToolContractPinsSize: see TextListReadStore.
func (s *PostgresStore) ToolContractPinsSize(ctx context.Context, projectID string) (ListSize, error) {
	return pgListSize(ctx, s.db, pgToolPinsQuery, []any{projectID}, toolPinListTextColumns...) // any: query arguments of mixed types
}

// AuditEventsByProjectSize: see TextListReadStore.
func (s *PostgresStore) AuditEventsByProjectSize(ctx context.Context, projectID string, limit int) (ListSize, error) {
	return pgListSize(ctx, s.db, pgAuditEventsQuery, []any{projectID, auditListLimit(limit)}, auditEventListTextColumns...) // any: query arguments of mixed types
}

// FailureGroupsSize: see TextListReadStore.
func (s *PostgresStore) FailureGroupsSize(ctx context.Context, projectID string, opts ListFailureGroupsOpts) (ListSize, error) {
	query, args := pgFailureGroupsQuery(projectID, opts)
	return pgListSize(ctx, s.db, query, args, failureGroupListTextColumns...)
}

// ExecutionDigestsSize: see TextListReadStore.
func (s *PostgresStore) ExecutionDigestsSize(ctx context.Context, projectID string, seq uint64) (ListSize, error) {
	return pgListSize(ctx, s.db, s.digests().q(executionDigestsQuery), []any{projectID, int64(seq)}, digestListTextColumns...) // any: query arguments of mixed types
}

// SealedExecutionIDsSize: see TextListReadStore.
func (s *PostgresStore) SealedExecutionIDsSize(ctx context.Context, projectID string, from, to time.Time) (ListSize, error) {
	if err := sealedIDsRange(projectID, from, to); err != nil {
		return ListSize{}, err
	}
	return pgListSize(ctx, s.db, pgSealedIDsQuery, []any{projectID, from.UTC(), to.UTC()}, "execution_id") // any: query arguments of mixed types
}
