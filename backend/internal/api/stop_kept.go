package api

// A stop is kept on the run until the run ends (store/run_stop.go,
// migration 080).
//
// A stop used to be handed only to the stop streams open at that
// moment on the server process that took it. A stop sent while the
// agent's listener was between connections, not yet connected, or
// connected to another server process was lost: a person was answered
// 404, and a spending ceiling's stop was lost without a word.
//
// Now a stop is saved on the run first, and only then handed to the
// streams open on this process (keepAndSendStop). The server processes
// share only the database, so that is where a listener on another
// process finds it: every open stream reads its own run's row as it
// opens and then every haltStopCheckEvery (watchKeptStop), and sends
// the stop it finds as the same `halt` event. While the run is going,
// every new connection for the run is sent the stop right after the
// stream's first line, so an agent that connects again is stopped
// again. When the run has ended the stop is no longer sent; the row
// keeps when it was asked and when, if ever, it was first delivered.
//
// What the reads cost: one read of one row by its primary key for each
// open stream every haltStopCheckEvery, and at most haltStopCheckSlots
// of them at once in one process, whatever the number of open streams,
// so the streams' reads never take more than that many database
// connections from the requests beside them. Measured on 23 December
// 2026 on one machine, with 1,000 idle streams open on one process for
// 60 seconds (TestAThousandIdleStreamsReadTheirRunsWithinTheSlots with
// MESEDI_STOP_STREAM_MEASURE_SECONDS=60): 200 reads a second; on SQLite
// 0.4 ms a read on average and 2.7% of one processor; on Postgres 17 on
// the same machine 1.4 ms a read and 5.6% of one processor in this
// process. The database's own work for the reads was not measured.

import (
	"context"
	"errors"
	"time"
	"unicode/utf8"

	"mesedi/backend/internal/store"
)

const (
	// haltStopCheckEvery is how often an open stream reads its run's
	// row for a stop saved by another server process. It is the longest
	// a stop waits for a listener that is open on another process,
	// beside the time the read itself takes.
	haltStopCheckEvery = 5 * time.Second

	// haltStopCheckSlots is the most reads of a run's kept stop one
	// server process makes at once, for all its open streams together.
	haltStopCheckSlots = 8

	// haltStopReadTimeout ends one read of a run's kept stop. The stream
	// reads again at its next check.
	haltStopReadTimeout = 5 * time.Second

	// haltStopSaveTimeout ends the save that records a stop's first
	// delivery. It runs after the stop was written, when the listener
	// may already have left.
	haltStopSaveTimeout = 5 * time.Second

	// stopReasonMaxChars is the most characters of a stop's reason that
	// are kept, sent and logged. The reason is saved on the run and
	// sent to every connection of the run while it is going, so its
	// length has a limit. The stop itself is never refused for its
	// reason: a longer one is cut.
	stopReasonMaxChars = 1000
)

// cutStopReason returns the reason cut to its first stopReasonMaxChars
// characters. It is given the reason already cleaned of secrets, so a
// cut never leaves half a secret that no rule would match.
func cutStopReason(reason string) string {
	if utf8.RuneCountInString(reason) <= stopReasonMaxChars {
		return reason
	}
	chars := 0
	for i := range reason {
		if chars == stopReasonMaxChars {
			return reason[:i]
		}
		chars++
	}
	return reason
}

// stopOutcome is what became of one stop.
type stopOutcome struct {
	// Kept is whether the stop was saved on the run. False only for a
	// run that had already ended.
	Kept bool
	// Notified is how many stop streams open on this server process
	// were handed the stop now.
	Notified int
	// Stop is the run's stop state as the save left it: when the stop
	// was first asked, and whether the run had ended.
	Stop store.RunStop
}

// keepAndSendStop saves a stop on a run that is still going and then
// hands it to the stop streams of that run open on this server process.
// The save comes first, so a stop that reached a listener is always one
// that is kept, and a request stopped before it saved anything has sent
// nothing. For a run that has ended nothing is saved and nothing is
// sent. A run the project does not have is store.ErrNotFound. reason is
// used as given: the caller has cleaned and cut it.
func keepAndSendStop(ctx context.Context, st store.Store, subs *HaltSubscribers, projectID, executionID, reason string) (stopOutcome, error) {
	state, kept, err := st.KeepRunStop(ctx, executionID, projectID, reason, time.Now().UTC())
	if err != nil {
		return stopOutcome{}, err
	}
	out := stopOutcome{Kept: kept, Stop: state}
	if kept {
		out.Notified = subs.publish(projectID, executionID, reason)
	}
	return out, nil
}

// RunStopView is what GET /executions/{id} says, under "stop", about a
// stop asked of the run. A run no stop was asked of has no such member.
type RunStopView struct {
	// RequestedAt is when a stop was first asked of the run.
	RequestedAt time.Time `json:"requested_at"`
	// Reason is the reason of the latest stop asked, cleaned of secrets.
	Reason string `json:"reason"`
	// Waiting is whether the stop is still to reach a listener: the run
	// is going and no listener has been sent it.
	Waiting bool `json:"waiting"`
	// Delivered is whether the server wrote the stop to a listener's
	// connection.
	Delivered bool `json:"delivered"`
	// DeliveredAt is when it first did.
	DeliveredAt *time.Time `json:"delivered_at,omitempty"`
}

// runStopViewOf is the view of a run's stop state, or nil when no stop
// was asked of the run.
func runStopViewOf(state store.RunStop) *RunStopView {
	if state.RequestedAt.IsZero() {
		return nil
	}
	v := &RunStopView{RequestedAt: state.RequestedAt, Reason: state.Reason}
	if !state.DeliveredAt.IsZero() {
		at := state.DeliveredAt
		v.Delivered, v.DeliveredAt = true, &at
	}
	v.Waiting = state.Kept() && !v.Delivered
	return v
}

// startStopWatch starts the stream's reads of its run's kept stop and
// returns the function that ends them and waits until they have ended,
// which the stream calls before it returns. So no read outlives its
// stream.
func (h *Handlers) startStopWatch(ctx context.Context, projectID, executionID string, sub *haltSubscriber) (stop func()) {
	if h.Store == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	ended := make(chan struct{}) // closed once, when the reads have ended; max one per open stream
	go func() {
		defer close(ended)
		h.watchKeptStop(ctx, projectID, executionID, sub)
	}()
	return func() {
		cancel()
		<-ended
	}
}

// watchKeptStop reads the run's kept stop at once and then every
// haltStopCheckEvery until ctx ends, and hands the first stop it finds
// to the stream, which sends it and ends. The first read is what sends
// a stop kept before the stream opened right after the stream's first
// line; the later ones find a stop saved since by another server
// process. A run the project does not have yet (the SDK may open the
// stream before the run's start is saved) has no stop, and is read
// again at the next check.
func (h *Handlers) watchKeptStop(ctx context.Context, projectID, executionID string, sub *haltSubscriber) {
	every := haltStopCheckEvery
	if h.HaltStopCheckEvery > 0 {
		every = h.HaltStopCheckEvery
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	warned := false
	for {
		state, err := h.readKeptStop(ctx, projectID, executionID)
		switch {
		case err == nil && state.Kept():
			if !state.DeliveredAt.IsZero() {
				sub.recorded.Store(true)
			}
			select {
			case sub.ch <- state.Reason:
			default:
				// A stop handed over by this process is already waiting
				// in the stream's channel; the stream sends that one.
			}
			return
		case err != nil && ctx.Err() == nil && !errors.Is(err, store.ErrNotFound) && !warned:
			// Said once for a stream, not at every check: the next check
			// reads again.
			warned = true
			h.Logger.Warn("stop stream could not read its run's kept stop; it reads again at its next check",
				"project_id", projectID, "execution_id", cleanLogText(executionID), "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// readKeptStop is one read of a run's stop state, taking one of the
// process's haltStopCheckSlots for as long as the read lasts.
func (h *Handlers) readKeptStop(ctx context.Context, projectID, executionID string) (store.RunStop, error) {
	select {
	case h.HaltSubs.checkSlots <- struct{}{}:
	case <-ctx.Done():
		return store.RunStop{}, ctx.Err()
	}
	defer func() { <-h.HaltSubs.checkSlots }()
	ctx, cancel := context.WithTimeout(ctx, haltStopReadTimeout)
	defer cancel()
	return h.Store.GetRunStop(ctx, executionID, projectID)
}

// noteStopDelivered records on the run that its stop was written to a
// listener, the first time that happens. The listener may leave the
// moment it has the stop, which ends its request, so the save does not
// end with the request; it has its own time limit. A save that fails
// leaves the run's record saying the stop is still waiting, and is
// logged.
func (h *Handlers) noteStopDelivered(ctx context.Context, projectID, executionID string, sub *haltSubscriber) {
	if h.Store == nil || sub.recorded.Load() {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), haltStopSaveTimeout)
	defer cancel()
	if _, err := h.Store.MarkRunStopDelivered(ctx, executionID, projectID, time.Now().UTC()); err != nil {
		h.Logger.Warn("a stop was sent to a listener, but its delivery could not be recorded on the run",
			"project_id", projectID, "execution_id", cleanLogText(executionID), "error", err.Error())
	}
}
