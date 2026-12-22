package store

import (
	"context"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// RunReadStore reads one run's saved events by size and in pages, so a
// request can charge a whole-run read to the server's memory budget
// before making it, and an export can be written without holding the
// whole run.
type RunReadStore interface {
	// RunEventSize returns how many events the run has saved and the
	// total size in bytes of their payloads. digestOnly counts only the
	// events its digest covers (see ListDigestEventsForExecution).
	RunEventSize(ctx context.Context, executionID, projectID string, digestOnly bool) (RunSize, error)

	// LargestEventPayloadBytes returns the total size in bytes of the
	// run's n largest event payloads: the most any n of its events hold.
	LargestEventPayloadBytes(ctx context.Context, executionID, projectID string, n int) (int64, error)

	// ListEventIDsForExecution returns the ids of the run's events in
	// the order ListEventsForExecutionPage reads them, without payloads.
	ListEventIDsForExecution(ctx context.Context, executionID, projectID string, digestOnly bool) ([]string, error)

	// ListEventsForExecutionPage returns up to limit of the run's
	// events after the cursor, ordered by sequence and then event id. A
	// zero cursor starts at the first event; the last event of a page
	// is the cursor for the next.
	ListEventsForExecutionPage(ctx context.Context, executionID, projectID string, after EventPageCursor, limit int) ([]*events.Event, error)
}

// RunSize is how many events a run has saved and the bytes their
// payloads take.
type RunSize struct {
	Events       int64
	PayloadBytes int64
}

// EventPageCursor marks where a page of a run's events ends. Started
// false means before the first event.
type EventPageCursor struct {
	Started  bool
	Sequence int
	EventID  string
}

// CursorAfter is the cursor that continues after e.
func CursorAfter(e *events.Event) EventPageCursor {
	return EventPageCursor{Started: true, Sequence: e.Sequence, EventID: e.EventID}
}
