// Execution creation and event ingest.
// Split out of handlers.go on 2026-09-12; every declaration moved verbatim.
package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// HandleCreateExecution accepts an Execution at the agent's entry point
// and records the start of a run. Phase 1 implementation just validates
// shape and logs; Phase 1.5 persists to Postgres.
func (h *Handlers) HandleCreateExecution(w http.ResponseWriter, r *http.Request) {
	received := time.Now()
	var exec events.Execution
	sent, err := decodeRunStart(r.Body, &exec)
	if errors.Is(err, errIDRewritten) {
		writeError(w, http.StatusBadRequest, runIDRewritten)
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	// Text Postgres cannot keep is repaired before any check reads it
	// (store.RepairRunText); SQLite keeps it as sent.
	h.Store.RepairRunText(&exec)
	if exec.ExecutionID == "" {
		writeError(w, http.StatusBadRequest, "execution_id is required")
		return
	}

	// Auth-attached project_id is the source of truth. If the request
	// body provided one and it doesn't match, reject, this catches
	// SDK bugs where the wrong API key was used for the wrong project.
	authProjectID, ok := ProjectIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "no project context (auth middleware not engaged)")
		return
	}
	if exec.ProjectID != "" && exec.ProjectID != authProjectID {
		writeError(w, http.StatusForbidden,
			"project_id in body does not match authenticated project")
		return
	}
	exec.ProjectID = authProjectID

	// Stamp the authenticated API key onto the execution. This
	// is the only place the column is set; the SDK never supplies it
	// (the api_key_id field on the wire is server-stamped and any
	// body-supplied value is overwritten here). Without this, the
	// Terms commitment to "share the information we have about the
	// key's recent use" on a compromise report cannot be honored
	// per-key, only per-project.
	if authKeyID, hasKey := APIKeyIDFromContext(r.Context()); hasKey && authKeyID != "" {
		k := authKeyID
		exec.APIKeyID = &k
	} else {
		// A session has no API key: a body-supplied value is never kept,
		// or a client could name another key as the run's source.
		exec.APIKeyID = nil
	}

	if exec.Status == "" {
		exec.Status = events.StatusStarted
	}
	timeFilled := exec.StartedAt.IsZero()
	if timeFilled {
		exec.StartedAt = time.Now().UTC()
	}

	// A start sent again, as an SDK that missed the answer sends it, is
	// answered before any check, the billing cap or any count, so a
	// setting changed since cannot refuse it (run_resends.go).
	lookupStart := time.Now()
	if saved, err := h.Store.GetRunStart(r.Context(), exec.ExecutionID, exec.ProjectID); err != nil {
		if h.senderLeftDuringSave(w, r, exec.ProjectID, err, lookupStart) {
			return
		}
		h.Logger.Error("read run start failed", "project_id", exec.ProjectID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not read this run: "+err.Error())
		return
	} else if saved != nil {
		h.answerRepeatedStart(w, r, &exec, sent, timeFilled, saved, received)
		return
	}

	if runTimesOutOfRange(exec.StartedAt, exec.EndedAt) {
		writeError(w, http.StatusBadRequest, runTimeOutOfRange)
		return
	}
	if !validExecutionStatus(exec.Status) {
		writeError(w, http.StatusBadRequest, "status must be one of started, awaiting_human, completed, crashed, halted, timeout, validation_failed")
		return
	}
	// Identifiers other records point to are refused, not rewritten,
	// when a key rule matches them (owner decision G7).
	if h.keyShapedID(r.Context(), exec.ProjectID, exec.ExecutionID) ||
		(exec.ParentExecutionID != nil && h.keyShapedID(r.Context(), exec.ProjectID, *exec.ParentExecutionID)) {
		writeError(w, http.StatusBadRequest, keyShapedIDMessage)
		return
	}
	// Billing cap enforcement (Mesedi pricing alignment).
	//
	// Before persisting the execution, check whether the project's
	// per-period paid-overage cost has already crossed billing_cap_usd.
	// When it has, silent-drop the execution with 402 + a structured
	// "billing cap reached" message so the SDK can surface it without
	// retrying. Enterprise tier is exempt (no per-execution overage).
	//
	// The cap check uses the current row, so a request arriving while
	// the meter is exactly at the cap will be accepted; the *next*
	// request after the increment is the one that gets blocked. That's
	// the desired behavior: the customer never pays past the cap,
	// modulo a single-execution slop on the boundary. A server that
	// takes no payments applies no cap (plan_limits.go).
	if proj, err := h.Store.GetProject(r.Context(), authProjectID); err == nil && proj != nil {
		if blocked, capUSD, costUSD := capExceeded(proj); blocked && h.planLimitsApply() {
			h.Logger.Info("ingest blocked: billing cap reached",
				"project_id", authProjectID,
				"tier", proj.Tier,
				"cost_usd", costUSD,
				"cap_usd", capUSD,
			)
			writeError(w, http.StatusPaymentRequired,
				fmt.Sprintf("billing cap reached ($%.2f of $%.2f). New executions are paused until the next billing period or until the cap is raised.", costUSD, capUSD))
			return
		}
	}

	// The run's own record is free text the client wrote; secrets in it
	// are removed before it is stored (outside review round 6, N24).
	secretFields, secretHits := h.cleanExecutionText(r.Context(), &exec)

	// A run saved already ended may never be sent a run end, so its
	// end-of-run checks are owed from this save on: the same statement
	// records what they need, and the background pass runs them
	// (run_checks_content.go).
	endedInput := ""
	if exec.Status.IsTerminal() {
		endedInput = h.endedRunInput(r, &exec)
	}
	saveStart := time.Now()
	var created bool
	if endedInput != "" {
		created, err = h.Store.CreateEndedExecutionSent(r.Context(), &exec, sent, endedInput)
	} else {
		created, err = h.Store.CreateExecutionSent(r.Context(), &exec, sent)
	}
	if errors.Is(err, store.ErrUnstorable) {
		writeError(w, http.StatusBadRequest, runStartUnstorable)
		return
	}
	if err != nil {
		if h.senderLeftDuringSave(w, r, exec.ProjectID, err, saveStart) {
			return
		}
		h.Logger.Error("create execution failed",
			"execution_id", exec.ExecutionID,
			"error", err.Error(),
		)
		writeError(w, http.StatusInternalServerError, "persist failed: "+err.Error())
		return
	}
	if !created {
		// Saved by another request since the check above: answered by
		// the same rules, and counted and alerted on only once.
		saved, err := h.Store.GetRunStart(r.Context(), exec.ExecutionID, exec.ProjectID)
		if err != nil && h.senderLeftDuringSave(w, r, exec.ProjectID, err, saveStart) {
			return
		}
		if err != nil || saved == nil {
			h.Logger.Error("read run start failed", "project_id", exec.ProjectID)
			writeError(w, http.StatusInternalServerError, "could not read this run")
			return
		}
		h.answerRepeatedStart(w, r, &exec, sent, timeFilled, saved, received)
		return
	}

	// The run is saved: its alert and count go ahead even if the sender
	// has left, as a resend is answered without repeating them.
	done, cancelDone := context.WithTimeout(context.WithoutCancel(r.Context()), afterSaveLimit)
	defer cancelDone()
	h.alertOnExecutionText(done, &exec, secretFields, secretHits)
	if endedInput != "" {
		// This process's pass looks for the run once it has been quiet.
		h.runChecks.contentSaved()
	}

	// , increment the per-period execution counter. Best-effort:
	// a failure here logs a warning but does not propagate to the
	// caller. Counting must never block ingest. Enforcement (Hobby
	// silent-drop, Pro overage metering) lands in a follow-up slice
	// that gates on this counter before the CreateExecution call.
	if err := h.Store.IncrementExecutionsThisPeriod(done, exec.ProjectID); err != nil {
		h.Logger.Warn("increment executions counter failed (continuing)",
			"project_id", exec.ProjectID,
			"error", err.Error(),
		)
	}

	h.Logger.Info("execution created",
		"execution_id", exec.ExecutionID,
		"project_id", exec.ProjectID,
		"status", exec.Status,
		"started_at", exec.StartedAt.Format(time.RFC3339),
		"sdk_language", exec.SDKLanguage,
	)

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"execution_id": exec.ExecutionID,
		"status":       exec.Status,
	})
}

// MaxEventPayloadBytes caps the JSON-serialized byte count of a
// single event's Payload field at the ingest boundary.
// Defense-in-depth against SDKs that did not (or could not) apply
// the same cap client-side: pre-v0.4 SDKs, direct curl/custom HTTP
// integrations, and the rare case of a customer deliberately
// disabling SDK-side truncation. Matches the SDK default
// `DEFAULT_MAX_PAYLOAD_BYTES`; the SDK should always reach this
// before the backend does, but the backend still enforces so a
// single oversized event from any source cannot bloat the
// executions / events tables.
//
// Per-event, not per-batch: a legitimate 100-event batch with
// 32 KB payloads each totals ~3.2 MB on the wire, which is fine.
const MaxEventPayloadBytes = 32 * 1024

// payloadOverCap returns true iff the event's serialized payload
// exceeds the backend's hard cap. Extracted as a tiny named helper so
// the unit test can drive it without standing up the full ingest
// handler.
func payloadOverCap(evt *events.Event) bool {
	return len(evt.Payload) > MaxEventPayloadBytes
}

// HandleIngestEvents accepts a batch of Events. Batching is required ,
// the SDK buffers events client-side and flushes in groups of ~100, so
// the ingest path is array-shaped from day one. A single-event POST is
// accepted as a 1-element array; rejecting non-array bodies catches
// SDK bugs early.
func (h *Handlers) HandleIngestEvents(w http.ResponseWriter, r *http.Request) {
	//  the DLP layer now consumes per-project custom
	// patterns, so the ingest path needs the authenticated
	// project_id at the top. Existing event-level project_id checks
	// downstream still apply.
	authProjectID, ok := ProjectIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "no project context")
		return
	}
	// The body is counted as it is read, after decompression, so the
	// time kept for checking it in line matches what is checked
	// (scan_lane_wait.go). Each event is fingerprinted from its bytes as
	// sent (ingest_resends.go).
	counted := &countingBody{ReadCloser: r.Body}
	r.Body = counted
	// Checking the events takes memory beyond the body; the size limit
	// middleware holds it from the server's memory budget as one amount
	// before the handler runs (bodyCheckCharge).
	batch, fps, err := decodeUpload(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	batch, fps, idsRefused := withoutRewrittenIDs(batch, fps)
	for i := range idsRefused {
		idsRefused[i].EventID = h.shownID(r.Context(), authProjectID, idsRefused[i].EventID)
	}
	bodyDone := time.Now()
	if len(idsRefused) > 0 {
		h.Logger.Warn("events refused while unpacking: an id could not be kept as sent, or a payload is over the per-event limit",
			"project_id", authProjectID, "events", len(idsRefused))
	}
	if len(batch) == 0 {
		if len(idsRefused) > 0 {
			// Every event was refused for its id: each is listed with
			// its reason, like any other refused event.
			writeIngestReply(w, 0, idsRefused)
			return
		}
		writeError(w, http.StatusBadRequest, "empty event batch")
		return
	}

	// Each event's fingerprint as sent, before anything changes it
	// (ingest_resends.go). An event sent twice in this upload with
	// different content refuses the upload before anything is saved.
	up := fingerprintUpload(batch, fps)
	if len(up.changed) > 0 {
		h.refuseChangedEvents(w, r, authProjectID, h.changedEventsDetail(r.Context(), authProjectID, up.changed)+" sent twice in this upload with different content", bodyDone, pageCauseClient)
		return
	}

	// Events already saved are answered as saved and skipped before any
	// check runs, validation included, so a resend repeats no finding,
	// count or alarm. An event saved with a different fingerprint
	// refuses the whole upload.
	resends, err := h.skipResends(r.Context(), authProjectID, up.batch, up.info.Sent)
	if err != nil {
		if h.senderLeftDuringSave(w, r, authProjectID, err, bodyDone) {
			return
		}
		h.Logger.Error("sort upload failed", "project_id", authProjectID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not read this project's saved events: "+err.Error())
		return
	}
	if len(resends.changed) > 0 {
		h.refuseChangedEvents(w, r, authProjectID, h.changedEventsDetail(r.Context(), authProjectID, resends.changed)+" already saved with different content", bodyDone, pageCauseClient)
		return
	}

	// First pass: validate and defaulting. Reject malformed events
	// individually so a single bad event in a batch doesn't poison the
	// whole transaction.
	// The project's settings are read once for the whole upload.
	accepted, refused := validateIngestBatch(resends.keep, h.Logger, h.keyShapedIDChecker(r.Context(), authProjectID))
	refused = append(idsRefused, refused...)

	// An upload writes only into its own project's runs, and an id
	// another project already uses is refused for that event alone.
	accepted, foreign, err := h.refuseForeignEvents(r.Context(), authProjectID, accepted)
	if err != nil {
		if h.senderLeftDuringSave(w, r, authProjectID, err, bodyDone) {
			return
		}
		h.Logger.Error("sort upload failed", "project_id", authProjectID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not read this project's runs: "+err.Error())
		return
	}
	refused = append(refused, foreign...)
	// An event that would take its run past the run size limit, when
	// one is set, is refused for that event alone (run_size_limit.go).
	accepted, oversized, releaseRuns, err := h.refuseOverRunSize(r.Context(), authProjectID, accepted)
	defer releaseRuns()
	if err != nil {
		if h.senderLeftDuringSave(w, r, authProjectID, err, bodyDone) {
			return
		}
		h.Logger.Error("sort upload failed", "project_id", authProjectID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not read the size of this project's runs: "+err.Error())
		return
	}
	refused = append(refused, oversized...)
	if len(accepted) == 0 {
		writeIngestReply(w, resends.alreadySaved, refused)
		return
	}

	// Report chaining and signing, before anything rewrites a payload:
	// each chained report is fingerprinted exactly as received, and a
	// signed run refuses unsigned or badly signed reports. See
	// report_chain.go.
	accepted, chainRows, chainRefused := h.prepareReportChain(r.Context(), authProjectID, accepted)
	refused = append(refused, chainRefused...)

	// Content Postgres cannot keep or read back (a NUL character, half a
	// character, bytes that are not UTF-8, a number beyond its range) is
	// repaired here, after each event is fingerprinted as sent and before
	// any check reads it, so every check sees the event and it is kept
	// (owner decision of 18 December 2026). SQLite keeps it as sent.
	if n := h.Store.RepairEvents(accepted); n > 0 {
		h.Logger.Info("event content repaired for this database", "project_id", authProjectID, "repairs", n)
	}

	// The checks below are the most expensive part of an upload, so
	// they run in one of the project's scan lanes: a project's heavy
	// uploads queue behind each other (scan_lanes.go).
	// An upload whose sender has gone is answered 499, not 5xx: nobody
	// is left to read the answer, and a 5xx pages the operator
	// (middleware.go), so a client that queues uploads and disconnects
	// could otherwise set off a page per upload.
	// An upload whose stated wait no longer leaves room for its check
	// is answered 429 with Retry-After, which the SDKs resend after
	// (scan_lane_wait.go): checking it now would be wasted work.
	leaveLane, laneErr := h.enterScanLaneWithin(r, authProjectID, bodyDone, counted.n)
	if errors.Is(laneErr, errLineWaitTooLong) {
		h.Logger.Warn("upload answered busy: its stated wait leaves no room for its check",
			"project_id", authProjectID, "body_bytes", counted.n)
		w.Header().Set("Retry-After", strconv.Itoa(busyRetryAfterSeconds))
		writeError(w, http.StatusTooManyRequests, fmt.Sprintf(
			"this project's earlier uploads are still being checked, and this upload could not be checked within the time its sender waits; try again in %d seconds",
			busyRetryAfterSeconds))
		return
	}
	if laneErr != nil {
		h.Logger.Warn("upload abandoned while waiting for a scan lane",
			"project_id", authProjectID, "error", laneErr.Error())
		writeError(w, statusClientClosedRequest,
			"the request ended while waiting for this project's earlier uploads to be checked; send it again")
		return
	}
	// leaveLane is safe to call twice; the deferred call frees the lane
	// if a check panics, so the project is never left waiting forever.
	defer leaveLane()

	// +  scan + redact outbound LLM /
	// tool payloads against the DLP rule registry (built-ins) plus
	// the project's custom data_leakage patterns. Matched secrets
	// are replaced with `[REDACTED:rule_id]` tokens; high / critical
	// hits also generate a sibling dlp_scan_result event that the
	// data_leakage detector consumes downstream. Nil scanner (local
	// dev) leaves the batch unchanged.
	var customMatched []patternMatch
	accepted, customMatched = h.applyDLPToBatch(r.Context(), authProjectID, accepted)

	// Injected instructions in what tools and MCP servers returned, or
	// in their descriptions. Runs after redaction so the recorded
	// excerpt never holds a secret. See tool_output_injection.go.
	var injectionMatched []patternMatch
	accepted, injectionMatched = h.scanToolOutputForInjection(r.Context(), authProjectID, accepted)
	leaveLane()
	if err := r.Context().Err(); err != nil {
		// The sender has gone, so the checks stopped early and the
		// batch may be only partly checked: save nothing. The SDK sends
		// the batch again, and it is checked in full then.
		h.Logger.Warn("upload abandoned during its checks; nothing saved",
			"project_id", authProjectID, "error", err.Error())
		writeError(w, statusClientClosedRequest,
			"the request ended while this upload was being checked; nothing was saved; send it again")
		return
	}
	// The last point where a request checked alone may stop this
	// upload: its checks are done and nothing of it is saved yet. An
	// upload stopped before here is answered 429 and saves nothing.
	// From here on it is not cut off, so a stop cannot land between the
	// two saves below and leave the chain rows saved behind an answer
	// that says to send the upload again (memAccount.passCut, as a
	// run's end does in run_checks.go).
	if !requestMemAccount(r.Context()).passCut() {
		h.Logger.Warn("upload stopped for a request checked alone before anything of it was saved",
			"project_id", authProjectID)
		writeUploadMemoryBusy(w)
		return
	}
	// Chain rows go first. A batch whose events then fail to save is
	// retried by the SDK, and the rows are idempotent; the completion
	// check counts only rows whose report was stored.
	saveStart := time.Now()
	if err := h.Store.SaveReportChainRows(r.Context(), chainRows); err != nil {
		if h.senderLeftDuringSave(w, r, authProjectID, err, saveStart) {
			return
		}
		h.Logger.Error("save report chain failed", "error", err.Error(), "batch_size", len(chainRows))
		writeError(w, http.StatusInternalServerError, "persist failed: "+err.Error())
		return
	}

	// Each finding Mesedi wrote is saved only with its event, so two
	// copies of one upload arriving at once, or a resent event saved
	// before fingerprints were kept, never add a second finding.
	linkFindings(accepted, up.info)
	// A run that has ended and is saved an event here awaits its
	// end-of-run checks again, recorded in the same transaction
	// (run_checks_content.go).
	up.info.Late = h.lateContent()
	inserted, err := h.Store.SaveEventsSent(r.Context(), authProjectID, accepted, up.info)
	// An event the store refuses alone (a run removed since the check
	// above, or an id the database cannot store) is refused and logged;
	// the rest is saved again without it and its findings.
	// Refusals at the save are rare (two uploads racing); each costs one
	// more save, and a sender who left stops them.
	for tries := 0; err != nil && tries < len(batch) && r.Context().Err() == nil; tries++ {
		var one *store.EventRefusedError
		if !errors.As(err, &one) {
			break
		}
		reason := storeRefusalReason(one.Kind)
		h.Logger.Warn("event refused as it was saved", "project_id", authProjectID, "reason", reason)
		refused = append(refused, ingestRefusal{EventID: h.shownID(r.Context(), authProjectID, one.EventID), Reason: reason})
		accepted = withoutEvent(accepted, one.EventID, up.info.ParentOf)
		inserted, err = h.Store.SaveEventsSent(r.Context(), authProjectID, accepted, up.info)
	}
	if pending := (*store.EventRefusedError)(nil); errors.As(err, &pending) && r.Context().Err() != nil {
		err = r.Context().Err() // the sender left while refusals were saved again
	}
	if err != nil {
		// The store's own comparison, for two copies arriving at once
		// and events saved before fingerprints were kept.
		var changed *store.EventChangedError
		if errors.As(err, &changed) {
			h.refuseChangedEvents(w, r, authProjectID, h.changedEventsDetail(r.Context(), authProjectID, []string{changed.EventID})+" already saved with different content", saveStart, pageCauseStore)
			return
		}
		if h.senderLeftDuringSave(w, r, authProjectID, err, saveStart) {
			return
		}
		h.Logger.Error("save events failed", "error", err.Error(), "batch_size", len(accepted))
		writeError(w, http.StatusInternalServerError, "persist failed: "+err.Error())
		return
	}

	// Increment match_count once per matched custom pattern_id (de-dup;
	// a single pattern firing 10 times in one batch should bump the
	// counter once, not ten times, the dashboard "this rule is doing
	// work" signal is more useful as "fired on N executions" than
	// "matched N times across executions"). Counted only for events
	// saved now, so an abandoned upload, a resend and a second copy
	// arriving at once are not counted again.
	// The events are saved: their counts go ahead even if the sender has
	// left, as a resend is answered without repeating them.
	afterSave, cancelAfterSave := context.WithTimeout(context.WithoutCancel(r.Context()), afterSaveLimit)
	defer cancelAfterSave()
	h.lateContentSaved(authProjectID, up.info.Late)
	for _, pid := range patternsOfSaved(customMatched, inserted) {
		h.incrementCustomPatternMatch(afterSave, authProjectID, pid)
	}
	for _, pid := range patternsOfSaved(injectionMatched, inserted) {
		h.incrementCustomPatternMatch(afterSave, authProjectID, pid)
	}

	saved := make([]events.Event, 0, len(accepted))
	sentSaved := 0
	for _, evt := range accepted {
		if _, sentByClient := up.info.Sent[evt.EventID]; sentByClient {
			sentSaved++
		}
		if !inserted[evt.EventID] {
			continue
		}
		saved = append(saved, evt)
		h.Logger.Info("event ingested",
			"event_id", evt.EventID,
			"execution_id", evt.ExecutionID,
			"event_type", evt.EventType,
			"sequence", evt.Sequence,
			"duration_ms", evt.DurationMs,
			"payload_bytes", len(evt.Payload),
		)
	}
	if len(saved) > 0 {
		h.signalEventsAfterDigest(r.WithContext(afterSave), authProjectID, saved)
	}

	// accepted counts the client's own events that are saved, now or
	// before (an SDK's resend), never the findings Mesedi wrote.
	writeIngestReply(w, sentSaved+resends.alreadySaved, refused)
}

// writeIngestReply answers a saved upload. accepted counts events saved
// now and events already saved before (an SDK's resend). Each refused
// report and why are listed; SDKs that predate that field read only the
// status code, so adding it breaks none of them.
func writeIngestReply(w http.ResponseWriter, accepted int, refused []ingestRefusal) {
	reply := map[string]any{
		"ok":       true,
		"accepted": accepted,
		"rejected": len(refused),
	}
	if len(refused) > 0 {
		reply["refused"] = refused
	}
	writeJSON(w, http.StatusOK, reply)
}

// refuseChangedEvents answers 409 for an upload holding an event whose
// content differs from what is saved, or from another copy in the same
// upload: nothing of its events is saved, and the operator is paged,
// because a saved event should never change; pages for this cause are
// limited per project (changed_event_pages.go), the log never is. 409
// is permanent to the SDKs, so they do not send it again.
func (h *Handlers) refuseChangedEvents(w http.ResponseWriter, r *http.Request, projectID, detail string, started time.Time, cause string) {
	detail = h.cleanText(r.Context(), detail)
	h.Logger.Error("upload refused: an event changed", "project_id", projectID, "cause", cause, "detail", detail)
	if changedEventPages.allow(projectID, time.Now()) {
		fireAlertWebhook(r, http.StatusConflict, time.Since(started).Milliseconds(), projectID, h.Logger)
	}
	writeError(w, http.StatusConflict,
		"an event in this upload differs from one already saved or sent with the same id, so none of this upload's events were saved: "+detail)
}

// RecordIntegritySigAfterDigest is the record_integrity signature for an
// execution that received events after its digest was stored with its
// checkpoint, that is, after its record was anchored.
const RecordIntegritySigAfterDigest = "record_integrity:events_after_anchoring"

// signalEventsAfterDigest groups every execution in the batch that now
// holds events which arrived after its digest was stored. Those events are
// kept but sit outside the anchored record (Robert's decision, 2026-11-16;
// the outside review of 2026-11-15), and the customer is told so through the
// record_integrity class rather than finding out from a failed export.
// Best effort: a grouping error is logged and the ingest still succeeds.
//
// One count query per batch, not one per run: this runs on every ingest,
// and almost always finds nothing.
func (h *Handlers) signalEventsAfterDigest(r *http.Request, projectID string, batch []events.Event) {
	seen := make(map[string]bool, len(batch)) // max: one entry per event in this batch
	ids := make([]string, 0, len(batch))
	for _, evt := range batch {
		if !seen[evt.ExecutionID] {
			seen[evt.ExecutionID] = true
			ids = append(ids, evt.ExecutionID)
		}
	}
	late, err := h.Store.CountEventsAfterDigest(r.Context(), projectID, ids)
	if err != nil {
		h.Logger.Warn("count events after digest failed (continuing)", "error", err.Error())
		return
	}
	// One grouping write per run that did receive late events, normally
	// none; in ids order so the log reads in arrival order.
	for _, id := range ids {
		if n := late[id]; n > 0 {
			h.groupEventsAfterAnchoring(r, projectID, id, n)
		}
	}
}

// groupEventsAfterAnchoring records one execution's late events as a
// record_integrity group and fires the class's webhook when it is new.
func (h *Handlers) groupEventsAfterAnchoring(r *http.Request, projectID, executionID string, n int) {
	isNew, gErr := h.Store.GroupRecordIntegrity(r.Context(), executionID, projectID, RecordIntegritySigAfterDigest)
	if gErr != nil {
		h.Logger.Warn("record-integrity grouping failed (continuing)",
			"execution_id", executionID, "signature", RecordIntegritySigAfterDigest, "error", gErr.Error())
		return
	}
	h.Logger.Info("record integrity signal",
		"execution_id", executionID, "signature", RecordIntegritySigAfterDigest, "events_after_anchoring", n)
	h.maybeFireWebhook(r, projectID, store.FailureClassRecordIntegrity, RecordIntegritySigAfterDigest, isNew, gErr)
}

// saveHangLimit is how long a save may run before a cut-off save is
// read as the database's fault rather than the sender's. Saves of an
// upload take milliseconds; one still running after this long means
// the database is not answering.
var saveHangLimit = 5 * time.Second

// afterSaveLimit bounds the counts, alerts and alarms that go ahead after
// a save even when the sender has left: they are not stopped by the
// sender, so they are stopped by this instead of waiting as long as the
// database does.
const afterSaveLimit = 30 * time.Second

// senderLeftDuringSave answers 499 when a save failed only because the
// sender had already gone: the save ran on the request's context, so it
// was cancelled with it, and the transaction saved nothing. Nobody is
// left to read the answer, and a 5xx would page the operator
// (middleware.go) for every upload whose sender gave up. The SDK sends
// the batch again; saved chain rows are idempotent and the events were
// not saved.
//
// It does not answer when the save failed for another reason, or when
// the save had already run past saveHangLimit: a database that hangs
// until every sender gives up is a fault, and the caller's 5xx pages
// the operator for it. Reports whether it answered.
func (h *Handlers) senderLeftDuringSave(w http.ResponseWriter, r *http.Request, projectID string, err error, saveStart time.Time) bool {
	if r.Context().Err() == nil || !errors.Is(err, context.Canceled) {
		return false
	}
	if time.Since(saveStart) > saveHangLimit {
		return false
	}
	h.Logger.Warn("request abandoned while it was being saved; send it again",
		"project_id", projectID, "error", err.Error())
	writeError(w, statusClientClosedRequest,
		"the request ended while it was being saved; send it again")
	return true
}
