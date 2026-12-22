package store

import (
	"context"
	"time"
)

// TextListReadStore measures, before they are made, the other reads of
// many records that return client text with no length limit when it is
// saved: key names, webhook names and addresses, invite emails, tool
// names, audit details, failure group signatures, and the run ids of a
// chain export. As in RunListReadStore, each size runs the very query
// its read runs and returns its rows and the bytes of their text.
type TextListReadStore interface {
	// APIKeysForProjectSize measures ListAPIKeysForProject.
	APIKeysForProjectSize(ctx context.Context, projectID string) (ListSize, error)

	// ProjectWebhooksSize measures ListProjectWebhooksForProject.
	ProjectWebhooksSize(ctx context.Context, projectID string) (ListSize, error)

	// EnabledProjectWebhooksSize measures ListEnabledProjectWebhooks.
	EnabledProjectWebhooksSize(ctx context.Context, projectID string) (ListSize, error)

	// OrganizationInvitesSize measures ListOrganizationInvites.
	OrganizationInvitesSize(ctx context.Context, orgID string, pendingOnly bool) (ListSize, error)

	// ToolContractPinsSize measures ListToolContractPins.
	ToolContractPinsSize(ctx context.Context, projectID string) (ListSize, error)

	// AuditEventsByProjectSize measures ListAuditEventsByProject.
	AuditEventsByProjectSize(ctx context.Context, projectID string, limit int) (ListSize, error)

	// FailureGroupsSize measures ListFailureGroups.
	FailureGroupsSize(ctx context.Context, projectID string, opts ListFailureGroupsOpts) (ListSize, error)

	// ExecutionDigestsSize measures ListExecutionDigests.
	ExecutionDigestsSize(ctx context.Context, projectID string, seq uint64) (ListSize, error)

	// SealedExecutionIDsSize measures ListSealedExecutionIDs.
	SealedExecutionIDsSize(ctx context.Context, projectID string, from, to time.Time) (ListSize, error)

	// RequestLogSize measures ListRequestLog; a request's path has no
	// length limit beyond the server's header limit.
	RequestLogSize(ctx context.Context, filter RequestLogFilter) (ListSize, error)
}
