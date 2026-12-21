// Sorting an upload's events before any check runs: events naming a run
// outside the uploading project are refused, and events already saved
// are recognised by their fingerprint as sent (owner decisions of 18
// December 2026: "Refuse those events" and "Fingerprint as sent").
//
// A fingerprint is the SHA-256 of an event's bytes exactly as sent, with
// only insignificant whitespace removed, taken before validation fills
// a missing time and before secret removal or any check rewrites it, so
// a resend matches whatever the project's settings and the server's code
// are by then. The store keeps it with each event (migration 068) and
// compares it again when two copies arrive at once
// (store/event_repeats.go).

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// reasonRunNotInProject is the same whether the run belongs to another
// project or does not exist, so the answer reveals neither.
const reasonRunNotInProject = "its execution_id does not name a run of this project"

// decodeUpload reads an upload's array of events. Each event is decoded
// on its own, refusing unknown fields as decodeJSON does, and its
// fingerprint is taken from its own bytes as sent.
//
// The array is read one event at a time, so the upload is never held
// twice over, and an event whose payload is over the per-event limit
// keeps no copy of its payload: it is marked for refusal here, while
// the upload is unpacked, not after every event is decoded (outside
// review round 8, N34).
func decodeUpload(body io.Reader) ([]events.Event, []string, error) {
	dec := json.NewDecoder(body)
	tok, err := dec.Token()
	if err != nil {
		return nil, nil, err
	}
	if d, isDelim := tok.(json.Delim); !isDelim || d != '[' {
		return nil, nil, fmt.Errorf("an upload must be a JSON array of events")
	}
	var batch []events.Event
	var fps []string
	for i := 0; dec.More(); i++ {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, nil, err
		}
		var evt events.Event
		one := json.NewDecoder(bytes.NewReader(raw))
		one.DisallowUnknownFields()
		if err := one.Decode(&evt); err != nil {
			return nil, nil, fmt.Errorf("event %d: %w", i, err)
		}
		fp := ""
		switch {
		case idsRewritten(raw, eventIDFields...):
			fp = idRewrittenMark
		case payloadOverCap(&evt):
			fp = payloadTooLargeMark + strconv.Itoa(len(evt.Payload))
			evt.Payload = nil
		default:
			if fp, err = sentFingerprintOf(raw); err != nil {
				return nil, nil, fmt.Errorf("event %d: %w", i, err)
			}
		}
		batch, fps = append(batch, evt), append(fps, fp)
	}
	if _, err := dec.Token(); err != nil {
		return nil, nil, err
	}
	return batch, fps, nil
}

// payloadTooLargeMark stands in for the fingerprint of an event whose
// payload is over the per-event limit, followed by the payload's size.
const payloadTooLargeMark = "payload over the limit: "

// withoutRewrittenIDs takes out of an upload each event decodeUpload
// marked, whose id or type decoding changed or whose payload is over the
// per-event limit, and refuses it.
func withoutRewrittenIDs(batch []events.Event, fps []string) ([]events.Event, []string, []ingestRefusal) {
	var refused []ingestRefusal
	keepB, keepF := batch[:0:0], fps[:0:0]
	for i := range batch {
		if fps[i] == idRewrittenMark {
			refused = append(refused, ingestRefusal{EventID: batch[i].EventID, Reason: reasonIDRewritten})
			continue
		}
		if size, over := strings.CutPrefix(fps[i], payloadTooLargeMark); over {
			refused = append(refused, ingestRefusal{EventID: batch[i].EventID, Reason: fmt.Sprintf(
				"payload of %s bytes exceeds the %d byte limit", size, MaxEventPayloadBytes)})
			continue
		}
		keepB, keepF = append(keepB, batch[i]), append(keepF, fps[i])
	}
	return keepB, keepF, refused
}

// sentEvents is an upload's events after repeated copies inside the
// upload are folded, with what the store needs to know about them.
type sentEvents struct {
	batch   []events.Event
	info    store.SentInfo
	changed []string // ids sent twice in the upload with different content
}

// fingerprintUpload folds an upload's events by id: an event repeated
// identically inside one upload is kept once; one repeated with
// different content is reported in changed. Events without an id are
// left for validation to refuse one by one. It also notes which events
// came without a time, before validation fills one in.
func fingerprintUpload(batch []events.Event, fps []string) sentEvents {
	out := sentEvents{
		batch: make([]events.Event, 0, len(batch)),
		info: store.SentInfo{
			Sent:       make(map[string]string, len(batch)), // max: one entry per event in one upload
			ParentOf:   make(map[string]string),             // max: one entry per finding in one upload
			TimeFilled: make(map[string]bool),               // max: one entry per event in one upload
		},
	}
	for i := range batch {
		id := batch[i].EventID
		if id == "" {
			// Refused one by one by validation, never folded together.
			out.batch = append(out.batch, batch[i])
			continue
		}
		if prev, seen := out.info.Sent[id]; seen {
			if prev != fps[i] {
				out.changed = append(out.changed, id)
			}
			continue
		}
		out.info.Sent[id] = fps[i]
		if batch[i].Timestamp.IsZero() {
			out.info.TimeFilled[id] = true
		}
		out.batch = append(out.batch, batch[i])
	}
	return out
}

// resendSort is what skipResends leaves to check and save.
type resendSort struct {
	keep         []events.Event
	alreadySaved int
	changed      []string
}

// skipResends runs before any check, validation included: an event
// already saved in projectID with the same fingerprint is answered as
// saved and skipped, and one saved with a different fingerprint is
// listed in changed. An event saved before migration 068 has no
// fingerprint; it is kept, and the store compares its content when it is
// saved again.
func (h *Handlers) skipResends(ctx context.Context, projectID string, batch []events.Event, sent map[string]string) (resendSort, error) {
	var out resendSort
	ids := make([]string, 0, len(batch))
	for _, e := range batch {
		if e.EventID != "" {
			ids = append(ids, e.EventID)
		}
	}
	saved, err := h.Store.SentFingerprints(ctx, projectID, ids)
	if err != nil {
		return out, err
	}
	out.keep = make([]events.Event, 0, len(batch))
	for _, e := range batch {
		was, isSaved := saved[e.EventID]
		switch {
		case e.EventID == "" || !isSaved || was == "":
			out.keep = append(out.keep, e)
		case was == sent[e.EventID]:
			out.alreadySaved++
		default:
			out.changed = append(out.changed, e.EventID)
		}
	}
	return out, nil
}

// refuseForeignEvents runs after validation. It refuses each event whose
// run is not one of projectID's runs (one reason whether the run is
// another project's or does not exist); the rest are kept. Event ids are
// unique within a project, so an id another project uses is no reason
// to refuse an event, and the answer never tells whether it does.
func (h *Handlers) refuseForeignEvents(ctx context.Context, projectID string, batch []events.Event) ([]events.Event, []ingestRefusal, error) {
	// Events this database cannot keep are refused first, all at once,
	// before any lookup or check spends time on them.
	unstorable, err := h.Store.UnstorableEvents(ctx, batch)
	if err != nil {
		return nil, nil, err
	}
	runs := make([]string, 0, len(batch))
	for _, e := range batch {
		if unstorable[e.EventID] {
			continue
		}
		runs = append(runs, e.ExecutionID)
	}
	owned, err := h.Store.OwnedExecutionIDs(ctx, projectID, uniqueStrings(runs))
	if err != nil {
		return nil, nil, err
	}
	keep := make([]events.Event, 0, len(batch))
	var refused []ingestRefusal
	foreignRuns := 0
	for _, e := range batch {
		switch {
		case unstorable[e.EventID]:
			refused = append(refused, ingestRefusal{EventID: e.EventID, Reason: reasonIDUnstorable})
		case !owned[e.ExecutionID]:
			refused = append(refused, ingestRefusal{EventID: e.EventID, Reason: reasonRunNotInProject})
			foreignRuns++
		default:
			keep = append(keep, e)
		}
	}
	if len(refused) > 0 {
		h.Logger.Warn("events refused: cannot be stored, or run not in the uploading project",
			"project_id", projectID, "run_not_in_project", foreignRuns, "cannot_store", len(unstorable))
	}
	return keep, refused, nil
}

// withoutEvent drops an event, and every finding Mesedi wrote for it,
// from a batch about to be saved.
func withoutEvent(batch []events.Event, id string, parentOf map[string]string) []events.Event {
	out := batch[:0:0]
	for _, e := range batch {
		if e.EventID == id || parentOf[e.EventID] == id {
			continue
		}
		out = append(out, e)
	}
	return out
}

// linkFindings records, for each finding Mesedi wrote beside an event in
// this upload, the event it was found in, so the store saves a finding
// only with its event (store.SentInfo.ParentOf). Findings are the events
// not sent by the client.
func linkFindings(batch []events.Event, info store.SentInfo) {
	for _, e := range batch {
		if _, sentByClient := info.Sent[e.EventID]; sentByClient {
			continue
		}
		var p struct {
			ParentEventID string `json:"parent_event_id"`
		}
		if json.Unmarshal(e.Payload, &p) == nil && p.ParentEventID != "" {
			info.ParentOf[e.EventID] = p.ParentEventID
		}
	}
}

// reasonIDUnstorable refuses an event whose ids Postgres cannot keep
// (store.UnstorableEvents). Its content is repaired, never refused.
const reasonIDUnstorable = "its event_id, execution_id or event_type holds a NUL character or is too long for the database's index, so this server cannot store it"

// storeRefusalReason is the reply's reason for an event the store
// refused alone.
func storeRefusalReason(kind store.RefusedKind) string {
	switch kind {
	case store.RefusedRunGone:
		return reasonRunNotInProject
	default:
		return reasonIDUnstorable
	}
}

// shownID is an event id as a reply or log may repeat it: an id the
// project's rules call key-shaped is never repeated (owner decision G7).
func (h *Handlers) shownID(ctx context.Context, projectID, id string) string {
	if h.keyShapedID(ctx, projectID, id) {
		return ""
	}
	return id
}

// changedEventsDetail names up to five changed event ids for the 409,
// never repeating one that looks like a key.
func (h *Handlers) changedEventsDetail(ctx context.Context, projectID string, ids []string) string {
	shown := make([]string, 0, 5)
	for _, id := range ids {
		if len(shown) == 5 {
			break
		}
		if h.keyShapedID(ctx, projectID, id) {
			id = "(an id that looks like a key)"
		}
		shown = append(shown, id)
	}
	detail := "events " + strings.Join(shown, ", ")
	if len(ids) > len(shown) {
		detail += fmt.Sprintf(" and %d more", len(ids)-len(shown))
	}
	return detail
}

// patternMatch is one custom pattern that matched in one event; it is
// counted only once that event is saved.
type patternMatch struct {
	EventID   string
	PatternID string
}

// patternsOfSaved returns the distinct patterns that matched in events
// inserted now.
func patternsOfSaved(matches []patternMatch, inserted map[string]bool) []string {
	var ids []string
	for _, m := range matches {
		if inserted[m.EventID] {
			ids = append(ids, m.PatternID)
		}
	}
	return uniqueStrings(ids)
}
