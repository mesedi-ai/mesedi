package store

import (
	"context"
	"time"
)

// RunListReadStore measures a read of many run records before it is
// made, so the request can charge it to the server's memory budget: a
// run's text (its crash signature, SDK version, ids) has no length limit
// when it is saved, so a short list can still hold a great deal.
//
// Each size method runs the very query its read runs (the same filters,
// order, limit and offset, built by the same function) and returns how
// many rows it returns and the bytes of the text in them.
type RunListReadStore interface {
	// ListExecutionsSize measures ListExecutions.
	ListExecutionsSize(ctx context.Context, projectID string, q string, limit, offset int) (ListSize, error)

	// ListExecutionsByFailureGroupSize measures
	// ListExecutionsByFailureGroup.
	ListExecutionsByFailureGroupSize(ctx context.Context, groupID string, limit, offset int) (ListSize, error)

	// ListExecutionsByAPIKeySize measures ListExecutionsByAPIKey.
	ListExecutionsByAPIKeySize(ctx context.Context, keyID string, t1, t2 time.Time, limit int) (ListSize, error)

	// ExecutionTopologySize measures GetExecutionTopology: every row
	// its walk returns, before a run reached twice is kept once.
	ExecutionTopologySize(ctx context.Context, projectID, executionID string, maxDepth int) (ListSize, error)

	// CostByTenantSize measures GetCostByTenant: its rows and the
	// bytes of their tenant ids.
	CostByTenantSize(ctx context.Context, projectID string, since, until time.Time, limit int) (ListSize, error)

	// DeliveriesForWebhookSize measures ListDeliveriesForWebhook,
	// whose signature column holds a run's crash signature.
	DeliveriesForWebhookSize(ctx context.Context, webhookID string, limit int) (ListSize, error)

	// ListActiveExecutionIDs returns the ids of projectID's runs still
	// in progress (status started), newest first, as
	// ListActiveExecutionsByProject finds them but without their text.
	ListActiveExecutionIDs(ctx context.Context, projectID string) ([]string, error)
}

// ListSize is how many rows a read returns and the bytes of the text
// they carry.
type ListSize struct {
	Rows      int64
	TextBytes int64
}
