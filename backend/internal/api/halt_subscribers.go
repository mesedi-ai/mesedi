// SSE remote-halt channel, backend infrastructure (sub-slice 21b.1).
//
// Two HTTP endpoints + an in-memory subscriber registry:
//
//	GET  /executions/{id}/halt-stream: Server-Sent Events. Opens a
//	  long-lived text/event-stream connection. The Python/TS SDK
//	  subscribes here when an execution is wrapped with a budget; the
//	  handler holds the connection open, sending periodic keepalive
//	  comments (`: keepalive\n\n`) until either a halt is requested
//	  for this execution, the client disconnects, or the connection
//	  reaches its lifetime cap. At the cap the stream says so before
//	  it closes (`event: stream-end`), so a client can tell a planned
//	  end, after which it connects again, from a lost connection.
//
//	POST /executions/{id}/halt: admin/dashboard-triggered.
//	  Body: {"reason": "..."}. Looks up all active subscribers for
//	  this execution_id in the in-memory registry and pushes a single
//	  `event: halt\ndata: {"reason":"..."}\n\n` to each. Returns 200
//	  with the count of subscribers notified, 404 if there are no
//	  active subscribers (execution probably already completed, or
//	  the SDK never subscribed).
//
// Cross-tenant isolation:
//
//	Run ids are unique within a project, not across projects, so a
//	subscription is keyed by (project_id, execution_id): a halt one
//	project sends reaches only that project's subscribers, even when
//	another project uses the same run id. A stream on another
//	project's run is answered exactly as a stream on a run that does
//	not exist yet, and a halt for either gets the same 404, so neither
//	endpoint tells whether an id exists in another project.
//
// Subscriber registry:
//
//	In-memory map[(project_id, execution_id)]list-of-channels, guarded by an
//	RWMutex. Each subscriber is a buffered Go channel that the SSE
//	handler reads from in a loop. When a halt is pushed via POST, we
//	send to every subscriber's channel (non-blocking; if any
//	subscriber's channel is full somehow, we just drop the message
//	for that subscriber, the alternative is blocking the POST
//	handler, which is worse).
//
//	Registry is per-process. Multi-instance backends would need
//	Redis-pubsub or similar; that's a future-slice problem.
//
//	When an SSE connection closes (client disconnect, halt sent,
//	execution terminates), the handler MUST deregister itself from
//	the registry. The defer pattern in HandleHaltStream guarantees
//	this even on panic.
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"mesedi/backend/internal/store"
)

// haltSubscriber is one open SSE connection waiting for a halt event.
// The channel receives the halt reason; the handler reads from it and
// writes the SSE frame on receive. Buffered size 1, a halt is a
// single-shot signal, no point queueing.
type haltSubscriber struct {
	ch chan string
}

// HaltSubscribers is the in-memory subscriber registry. One per
// Handlers struct (constructed in api.New(...)).
type HaltSubscribers struct {
	mu   sync.RWMutex
	subs map[haltKey][]*haltSubscriber

	// StreamMaxLifetime replaces the one hour a halt stream stays open
	// at most when set; tests shorten it. Set it before the server
	// takes a request.
	StreamMaxLifetime time.Duration
}

// haltKey names one run: run ids are unique within a project only.
type haltKey struct {
	projectID   string
	executionID string
}

// NewHaltSubscribers returns an initialized registry.
func NewHaltSubscribers() *HaltSubscribers {
	return &HaltSubscribers{
		subs: make(map[haltKey][]*haltSubscriber), // max: one entry per open halt stream, each closed within its one-hour lifetime
	}
}

// register adds a subscriber for projectID's run executionID and
// returns a cleanup function that must be deferred to remove the
// subscriber on exit.
func (h *HaltSubscribers) register(projectID, executionID string, sub *haltSubscriber) (cleanup func()) {
	key := haltKey{projectID: projectID, executionID: executionID}
	h.mu.Lock()
	h.subs[key] = append(h.subs[key], sub)
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		list := h.subs[key]
		out := list[:0]
		for _, s := range list {
			if s != sub {
				out = append(out, s)
			}
		}
		if len(out) == 0 {
			delete(h.subs, key)
		} else {
			h.subs[key] = out
		}
	}
}

// TriggerHalt is the exported convenience wrapper for publish. Used
// by the budget-ceiling scheduler when a tenant breach fires
// halt-fan-out across many executions. Returns the number of
// subscribers notified (same as publish).
func (h *HaltSubscribers) TriggerHalt(projectID, executionID, reason string) int {
	return h.publish(projectID, executionID, reason)
}

// publish pushes a halt reason to every subscriber for projectID's run
// executionID, never to another project's run with the same id.
// Returns the number of subscribers notified. Non-blocking, if a
// subscriber's channel is full (shouldn't happen with buffered
// size-1 + the handler reading immediately, but defensive), we drop
// rather than block the publisher.
func (h *HaltSubscribers) publish(projectID, executionID, reason string) int {
	h.mu.RLock()
	subs := h.subs[haltKey{projectID: projectID, executionID: executionID}]
	defer h.mu.RUnlock()

	count := 0
	for _, s := range subs {
		select {
		case s.ch <- reason:
			count++
		default:
			// Subscriber channel full, drop. With buffered size 1
			// and a single halt per execution lifecycle, this should
			// never fire; logging-or-dropping is the right tradeoff
			// vs blocking the POST.
		}
	}
	return count
}

// haltStreamKeepalive is how often a halt stream with nothing to say
// sends a comment line, so proxies and clients keep the connection.
const haltStreamKeepalive = 15 * time.Second

// haltStreamMaxLifetime is the longest one halt stream stays open. A
// run that goes on past it is covered by the SDK connecting again.
const haltStreamMaxLifetime = 1 * time.Hour

// haltStreamEndFrame is what a stream sends when it closes at its
// lifetime cap: a planned end, not a lost connection. A client that
// knows the event connects again at once and says nothing. It is a
// named event, which a client that knows only `halt` passes over like
// any event it does not know.
const haltStreamEndFrame = "event: stream-end\ndata: {\"reason\":\"max_lifetime\"}\n\n"

// haltFrame is the one event that stops a run.
func haltFrame(reason string) string {
	payload, _ := json.Marshal(map[string]string{"reason": reason})
	return fmt.Sprintf("event: halt\ndata: %s\n\n", payload)
}

// lifetimeEndFrame is the last thing a stream at its lifetime cap
// sends. The stream leaves the registry first (leave is its cleanup),
// so no halt can be handed to it after the look below: a halt
// published in the same moment as the cap is sent as the halt it is,
// and only a stream with no halt waiting announces a planned end.
func lifetimeEndFrame(sub *haltSubscriber, leave func()) string {
	leave()
	select {
	case reason := <-sub.ch:
		return haltFrame(reason)
	default:
		return haltStreamEndFrame
	}
}

// HandleHaltStream is the SSE endpoint. Long-lived connection.
// Sends `: keepalive` comments every 15s to keep proxies / clients
// from timing the connection out. Closes when:
//   - the execution's halt is published (sends `event: halt\ndata: ...`)
//   - the client disconnects
//   - the per-connection max-lifetime timer fires (sends
//     `event: stream-end` first; the SDK connects again)
func (h *Handlers) HandleHaltStream(w http.ResponseWriter, r *http.Request) {
	executionID := r.PathValue("id")
	if executionID == "" {
		writeError(w, http.StatusBadRequest, "execution_id path parameter required")
		return
	}
	authProjectID, ok := ProjectIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "no project context")
		return
	}

	// No lookup of the run: the SDK's async shipper may start this
	// stream before the run's start is saved (wrap() queues the start
	// and opens the stream at once), so a stream on a run that does not
	// exist yet is accepted. The subscription is keyed by the caller's
	// project and the run id, so it waits for a halt from the caller's
	// own project only; a run of another project with the same id is
	// a different run, and a stream on it is answered exactly as a
	// stream on a run that does not exist, revealing nothing. If the
	// run NEVER appears, the subscription burns its keepalive timer
	// and exits cleanly.

	// SSE headers. Content-Type is required; Cache-Control and
	// Connection are belt-and-suspenders against intermediaries that
	// would otherwise buffer or close.
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // nginx + cloudflare hint
	w.WriteHeader(http.StatusOK)

	// The flush goes through http.ResponseController, which follows
	// Unwrap through every middleware wrapper to the connection; a type
	// check on w alone failed once a wrapper without Flush was added,
	// and every halt stream answered "streaming unsupported".
	flusher := http.NewResponseController(w)
	if err := flusher.Flush(); err != nil {
		h.Logger.Warn("halt stream cannot flush through the response writer", "project_id", authProjectID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	sub := &haltSubscriber{ch: make(chan string, 1)}
	cleanup := h.HaltSubs.register(authProjectID, executionID, sub)
	defer cleanup()

	// Send an initial comment so the client knows the connection is
	// live and registered. Comments in SSE start with `:` and are
	// ignored by client parsers, they just keep the connection warm.
	if _, err := fmt.Fprintf(w, ": subscribed execution=%s\n\n", executionID); err != nil {
		return
	}
	if flusher.Flush() != nil {
		return
	}

	keepaliveInterval := haltStreamKeepalive
	if h.HaltStreamKeepalive > 0 {
		keepaliveInterval = h.HaltStreamKeepalive
	}
	// Hard cap on connection lifetime, SDK should re-subscribe past
	// this. 1 hour matches typical agent execution upper bound; longer
	// runs that need halt-channel coverage will see the SDK reconnect.
	maxLifetime := haltStreamMaxLifetime
	if h.HaltSubs.StreamMaxLifetime > 0 {
		maxLifetime = h.HaltSubs.StreamMaxLifetime
	}
	lifetime := time.NewTimer(maxLifetime)
	defer lifetime.Stop()

	ticker := time.NewTicker(keepaliveInterval)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			// Client disconnected or the request was cancelled.
			// Nobody is there to tell; cleanup runs via defer.
			return
		case <-lifetime.C:
			// The lifetime cap: a planned end. The stream says so
			// before it closes, so the client does not take it for a
			// lost connection.
			if _, err := fmt.Fprint(w, lifetimeEndFrame(sub, cleanup)); err != nil {
				return
			}
			_ = flusher.Flush()
			return
		case reason := <-sub.ch:
			// Halt was published for this execution. Send the SSE
			// frame and return, this is a one-shot signal; we don't
			// keep the connection open for further events.
			if _, err := fmt.Fprint(w, haltFrame(reason)); err != nil {
				return
			}
			if flusher.Flush() != nil {
				return
			}
			return
		case <-ticker.C:
			// Keepalive, comment frame, ignored by client.
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			if flusher.Flush() != nil {
				return
			}
		}
	}
}

// HandleTriggerHalt is the admin/dashboard-triggered endpoint that
// pushes a halt to all subscribers for an execution. Body:
//
//	{"reason": "optional human-readable string"}
//
// Returns:
//
//	200 OK { "ok": true, "notified": N }: N >= 1 subscribers
//	404 Not Found: no active subscribers
//	                                         (execution probably done,
//	                                         or SDK never subscribed)
func (h *Handlers) HandleTriggerHalt(w http.ResponseWriter, r *http.Request) {
	if !h.requireRole(w, r, "write") {
		return
	}
	executionID := r.PathValue("id")
	if executionID == "" {
		writeError(w, http.StatusBadRequest, "execution_id path parameter required")
		return
	}
	authProjectID, ok := ProjectIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "no project context")
		return
	}

	// The run is looked up in the caller's project only: another
	// project's run with this id and a run that does not exist get the
	// same 404.
	if _, err := h.Store.GetExecution(r.Context(), executionID, authProjectID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "execution not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var body struct {
		Reason string `json:"reason"`
	}
	if r.ContentLength > 0 {
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
			return
		}
	}
	if body.Reason == "" {
		body.Reason = "halt requested via API"
	}
	// The reason is text a person typed; it reaches the agent and a log
	// line, so it is cleaned of secrets first.
	body.Reason, _ = h.cleanRecordText(r.Context(), authProjectID, body.Reason)

	notified := h.HaltSubs.publish(authProjectID, executionID, body.Reason)
	if notified == 0 {
		writeError(w, http.StatusNotFound, "no active halt-stream subscribers for this execution")
		return
	}

	h.Logger.Info("halt published",
		"execution_id", executionID,
		"reason", body.Reason,
		"subscribers_notified", notified,
	)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"notified": notified,
	})
}
