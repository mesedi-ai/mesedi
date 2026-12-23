package store

import (
	"context"
	"time"
)

// The text columns each list returns. Times are left to the charge for
// each row.
var (
	apiKeyListTextColumns       = []string{"key_id", "project_id", "key_prefix", "name", "scope", "expires_at", "source", "role"}
	webhookListTextColumns      = []string{"webhook_id", "project_id", "name", "url", "enabled_classes", "severity_filter", "recurrence_mode"}
	enabledWebhookTextColumns   = []string{"webhook_id", "project_id", "name", "url", "secret", "auth_token", "enabled_classes", "severity_filter", "recurrence_mode"}
	inviteListTextColumns       = []string{"invite_id", "org_id", "email", "role", "invited_by_user_id", "accepted_by_user_id"}
	toolPinListTextColumns      = []string{"project_id", "tool_name", "kind", "pinned_hash", "made_by_kind", "made_by_id", "confirmed_by"}
	auditEventListTextColumns   = []string{"event_id", "project_id", "actor_key_id", "actor_key_name", "actor_email", "action", "target_type", "target_id", "metadata_json", "project_name_snapshot"}
	failureGroupListTextColumns = []string{"group_id", "project_id", "failure_class", "signature", "sample_execution_id", "analysis_markdown", "analysis_model", "analysis_playbook_signature", "severity_hint", "resolved_by"}
	digestListTextColumns       = []string{"execution_id", "project_id", "root", "algorithm"}
)

// auditListLimit is the limit ListAuditEventsByProject reads with.
func auditListLimit(limit int) int {
	if limit <= 0 {
		return 100
	}
	return limit
}

// APIKeysForProjectSize: see TextListReadStore.
func (s *SQLiteStore) APIKeysForProjectSize(ctx context.Context, projectID string) (ListSize, error) {
	return sqliteListSize(ctx, s.db, sqliteAPIKeysForProjectQuery, []any{projectID}, apiKeyListTextColumns...) // any: query arguments of mixed types
}

// ProjectWebhooksSize: see TextListReadStore.
func (s *SQLiteStore) ProjectWebhooksSize(ctx context.Context, projectID string) (ListSize, error) {
	return sqliteListSize(ctx, s.db, sqliteProjectWebhooksQuery, []any{projectID}, webhookListTextColumns...) // any: query arguments of mixed types
}

// EnabledProjectWebhooksSize: see TextListReadStore.
func (s *SQLiteStore) EnabledProjectWebhooksSize(ctx context.Context, projectID string) (ListSize, error) {
	return sqliteListSize(ctx, s.db, sqliteEnabledWebhooksQuery, []any{projectID}, enabledWebhookTextColumns...) // any: query arguments of mixed types
}

// OrganizationInvitesSize: see TextListReadStore.
func (s *SQLiteStore) OrganizationInvitesSize(ctx context.Context, orgID string, pendingOnly bool) (ListSize, error) {
	query, args := sqliteInvitesQuery(orgID, pendingOnly, time.Now().UTC())
	return sqliteListSize(ctx, s.db, query, args, inviteListTextColumns...)
}

// ToolContractPinsSize: see TextListReadStore.
func (s *SQLiteStore) ToolContractPinsSize(ctx context.Context, projectID string) (ListSize, error) {
	return sqliteListSize(ctx, s.db, sqliteToolPinsQuery, []any{projectID}, toolPinListTextColumns...) // any: query arguments of mixed types
}

// AuditEventsByProjectSize: see TextListReadStore.
func (s *SQLiteStore) AuditEventsByProjectSize(ctx context.Context, projectID string, limit int) (ListSize, error) {
	return sqliteListSize(ctx, s.db, sqliteAuditEventsQuery, []any{projectID, auditListLimit(limit)}, auditEventListTextColumns...) // any: query arguments of mixed types
}

// FailureGroupsSize: see TextListReadStore.
func (s *SQLiteStore) FailureGroupsSize(ctx context.Context, projectID string, opts ListFailureGroupsOpts) (ListSize, error) {
	query, args := sqliteFailureGroupsQuery(projectID, opts)
	return sqliteListSize(ctx, s.db, query, args, failureGroupListTextColumns...)
}

// ExecutionDigestsSize: see TextListReadStore.
func (s *SQLiteStore) ExecutionDigestsSize(ctx context.Context, projectID string, seq uint64) (ListSize, error) {
	return sqliteListSize(ctx, s.db, s.digests().q(executionDigestsQuery), []any{projectID, int64(seq)}, digestListTextColumns...) // any: query arguments of mixed types
}

// SealedExecutionIDsSize: see TextListReadStore.
func (s *SQLiteStore) SealedExecutionIDsSize(ctx context.Context, projectID string, from, to time.Time) (ListSize, error) {
	if err := sealedIDsRange(projectID, from, to); err != nil {
		return ListSize{}, err
	}
	return sqliteListSize(ctx, s.db, sqliteSealedIDsQuery, []any{projectID, from.UTC(), to.UTC()}, "execution_id") // any: query arguments of mixed types
}
