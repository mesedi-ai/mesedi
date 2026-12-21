package store

// Resent events on SQLite and, when MESEDI_TEST_POSTGRES_DSN is set, on
// Postgres: an identical repeat is skipped, a changed one is refused and
// takes nothing of its batch with it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

func TestAResentEventIsSkippedWhenIdenticalAndRefusedWhenChanged(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			sfx := fmt.Sprintf("%d", time.Now().UnixNano())
			exec := "exec-rep-" + sfx
			now := time.Now().UTC()
			project := "proj-rep-" + sfx
			if err := c.st.CreateProject(ctx, &Project{ProjectID: project, Name: "repeats", Tier: "hobby",
				CreatedAt: now}); err != nil {
				t.Fatal(err)
			}
			if err := c.st.CreateExecution(ctx, &events.Execution{ExecutionID: exec, ProjectID: project,
				Status: events.StatusStarted, StartedAt: now}); err != nil {
				t.Fatal(err)
			}
			const dur = int64(42) // 0 is stored as no duration
			ev := func(n int, payload string, d int64) events.Event {
				return events.Event{EventID: fmt.Sprintf("%s-%d", exec, n), ExecutionID: exec,
					EventType: events.EventTypeToolCall, Sequence: n,
					Timestamp:  now.Add(time.Duration(n)*time.Second + 1234*time.Nanosecond),
					DurationMs: d, Payload: json.RawMessage(payload)}
			}
			first := []events.Event{ev(1, `{"tool_name":"a"}`, dur), ev(2, `{"tool_name":"b"}`, 0)}
			if err := c.st.SaveEvents(ctx, project, first); err != nil {
				t.Fatal(err)
			}
			// The same upload again, as an SDK that missed the answer sends it.
			if err := c.st.SaveEvents(ctx, project, first); err != nil {
				t.Fatalf("an identical resend was refused: %v", err)
			}
			// A resend that also carries a new event saves the new one.
			if err := c.st.SaveEvents(ctx, project, append(first, ev(3, `{"tool_name":"c"}`, 0))); err != nil {
				t.Fatalf("an identical resend with a new event was refused: %v", err)
			}
			// Any change under a saved id is refused, and the batch's new
			// event is not saved with it.
			for name, changed := range map[string]events.Event{
				"payload":     ev(1, `{"tool_name":"z"}`, dur),
				"duration":    ev(1, `{"tool_name":"a"}`, 7),
				"no duration": ev(1, `{"tool_name":"a"}`, 0),
				"sequence":    func() events.Event { e := ev(1, `{"tool_name":"a"}`, dur); e.Sequence = 9; return e }(),
				"time": func() events.Event {
					e := ev(1, `{"tool_name":"a"}`, dur)
					e.Timestamp = e.Timestamp.Add(time.Microsecond)
					return e
				}(),
				"type": func() events.Event {
					e := ev(1, `{"tool_name":"a"}`, dur)
					e.EventType = events.EventTypeLLMCall
					return e
				}(),
			} {
				err := c.st.SaveEvents(ctx, project, []events.Event{ev(4, `{"tool_name":"d"}`, 0), changed})
				if !errors.Is(err, ErrEventChanged) {
					t.Fatalf("%s changed: got %v, want ErrEventChanged", name, err)
				}
			}
			saved, err := c.st.ListEventsForExecution(ctx, exec, project)
			if err != nil {
				t.Fatal(err)
			}
			if len(saved) != 3 {
				t.Fatalf("%d events saved, want 3 (each once, none from a refused batch)", len(saved))
			}
			if string(saved[0].Payload) != `{"tool_name":"a"}` {
				t.Fatalf("a refused resend changed the saved event: %s", saved[0].Payload)
			}
		})
	}
}

// With fingerprints as sent (migration 068) the fingerprints decide: a
// resend whose saved text differs only because it was cleaned
// differently is still the same event, and a different fingerprint is
// refused. An event saved without one falls back to its content. Only
// the project's own runs and events are found.
func TestAResentEventIsJudgedByItsFingerprintAsSent(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			sfx := fmt.Sprintf("%d", time.Now().UnixNano())
			now := time.Now().UTC()
			mk := func(project, exec string) {
				if err := c.st.CreateProject(ctx, &Project{ProjectID: project, Name: "fp", Tier: "hobby", CreatedAt: now}); err != nil {
					t.Fatal(err)
				}
				if err := c.st.CreateExecution(ctx, &events.Execution{ExecutionID: exec, ProjectID: project,
					Status: events.StatusStarted, StartedAt: now}); err != nil {
					t.Fatal(err)
				}
			}
			project, exec := "proj-fp-"+sfx, "exec-fp-"+sfx
			other, otherExec := "proj-fpo-"+sfx, "exec-fpo-"+sfx
			mk(project, exec)
			mk(other, otherExec)
			ev := func(n int, payload string) events.Event {
				return events.Event{EventID: fmt.Sprintf("%s-%d", exec, n), ExecutionID: exec,
					EventType: events.EventTypeToolCall, Sequence: n, Timestamp: now,
					Payload: json.RawMessage(payload)}
			}
			e1 := ev(1, `{"k":"[REDACTED:a]"}`)
			if err := saveSent(ctx, c.st, project, []events.Event{e1}, SentInfo{Sent: map[string]string{e1.EventID: "fp-1"}}); err != nil {
				t.Fatal(err)
			}
			cleanedOtherwise := ev(1, `{"k":"[REDACTED:b]"}`)
			if err := saveSent(ctx, c.st, project, []events.Event{cleanedOtherwise}, SentInfo{Sent: map[string]string{e1.EventID: "fp-1"}}); err != nil {
				t.Fatalf("same fingerprint, cleaned differently: %v", err)
			}
			if err := saveSent(ctx, c.st, project, []events.Event{e1}, SentInfo{Sent: map[string]string{e1.EventID: "fp-2"}}); !errors.Is(err, ErrEventChanged) {
				t.Fatalf("different fingerprint: got %v, want ErrEventChanged", err)
			}
			// Saved before fingerprints were kept: content decides.
			legacy := ev(2, `{"k":"v"}`)
			if err := c.st.SaveEvents(ctx, project, []events.Event{legacy}); err != nil {
				t.Fatal(err)
			}
			if err := saveSent(ctx, c.st, project, []events.Event{legacy}, SentInfo{Sent: map[string]string{legacy.EventID: "fp-3"}}); err != nil {
				t.Fatalf("identical resend of an event saved without a fingerprint: %v", err)
			}
			if err := saveSent(ctx, c.st, project, []events.Event{ev(2, `{"k":"w"}`)}, SentInfo{Sent: map[string]string{legacy.EventID: "fp-3"}}); !errors.Is(err, ErrEventChanged) {
				t.Fatalf("changed resend of an event saved without a fingerprint: got %v", err)
			}
			saved, err := c.st.ListEventsForExecution(ctx, exec, project)
			if err != nil {
				t.Fatal(err)
			}
			if len(saved) != 2 || string(saved[0].Payload) != `{"k":"[REDACTED:a]"}` {
				t.Fatalf("saved events changed: %d events, first %s", len(saved), saved[0].Payload)
			}

			// A legacy event sent without a time: the server filled a new
			// time in, so its saved copy is compared without it.
			noTime := ev(3, `{"k":"t"}`)
			if err := c.st.SaveEvents(ctx, project, []events.Event{noTime}); err != nil {
				t.Fatal(err)
			}
			later := noTime
			later.Timestamp = now.Add(time.Minute)
			if err := saveSent(ctx, c.st, project, []events.Event{later}, SentInfo{TimeFilled: map[string]bool{noTime.EventID: true}}); err != nil {
				t.Fatalf("resend of a legacy event whose time the server filled: %v", err)
			}
			if err := saveSent(ctx, c.st, project, []events.Event{later}, SentInfo{}); !errors.Is(err, ErrEventChanged) {
				t.Fatalf("a legacy event with a different time it was sent with: got %v", err)
			}
			// A finding is saved only with its event: never for an event
			// already saved, always for one inserted now.
			finding := func(n int, parent string) events.Event {
				return events.Event{EventID: fmt.Sprintf("%s-f%d", exec, n), ExecutionID: exec,
					EventType: events.EventTypeDLPScanResult, Sequence: 1, Timestamp: now,
					Payload: json.RawMessage(`{"parent_event_id":"` + parent + `"}`)}
			}
			fresh := ev(4, `{"k":"new"}`)
			got, err := c.st.SaveEventsSent(ctx, project, []events.Event{e1, finding(1, e1.EventID), fresh, finding(2, fresh.EventID)},
				SentInfo{Sent: map[string]string{e1.EventID: "fp-1", fresh.EventID: "fp-4"},
					ParentOf: map[string]string{exec + "-f1": e1.EventID, exec + "-f2": fresh.EventID}})
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 2 || !got[fresh.EventID] || !got[exec+"-f2"] {
				t.Fatalf("inserted %v, want the new event and its finding only", got)
			}
			saved, err = c.st.ListEventsForExecution(ctx, exec, project)
			if err != nil {
				t.Fatal(err)
			}
			if len(saved) != 5 {
				t.Fatalf("%d events saved, want 5 (no finding for the resent event)", len(saved))
			}

			fps, err := c.st.SentFingerprints(ctx, project, []string{e1.EventID, legacy.EventID, "nope"})
			if err != nil {
				t.Fatal(err)
			}
			if len(fps) != 2 || fps[e1.EventID] != "fp-1" || fps[legacy.EventID] != "" {
				t.Fatalf("own fingerprints: %v", fps)
			}
			if fps, err := c.st.SentFingerprints(ctx, other, []string{e1.EventID}); err != nil || len(fps) != 0 {
				t.Fatalf("another project found this project's event: %v %v", fps, err)
			}
			owned, err := c.st.OwnedExecutionIDs(ctx, project, []string{exec, otherExec, "missing"})
			if err != nil {
				t.Fatal(err)
			}
			if len(owned) != 1 || !owned[exec] {
				t.Fatalf("owned runs: %v, want only %s", owned, exec)
			}
			if got, err := c.st.OwnedExecutionIDs(ctx, project, nil); err != nil || len(got) != 0 {
				t.Fatalf("no ids: %v %v", got, err)
			}
			// Event ids are unique within a project: another project's
			// event under the same id, with other content and another
			// fingerprint, is a new event of that project, saved there,
			// and neither project sees the other's.
			theirs := events.Event{EventID: e1.EventID, ExecutionID: otherExec, EventType: events.EventTypeToolCall,
				Sequence: 1, Timestamp: now, Payload: json.RawMessage(`{"k":"theirs"}`)}
			ins, err := c.st.SaveEventsSent(ctx, other, []events.Event{theirs}, SentInfo{Sent: map[string]string{e1.EventID: "fp-theirs"}})
			if err != nil || !ins[e1.EventID] {
				t.Fatalf("another project's event under a used id: inserted %v, err %v; want it saved", ins, err)
			}
			if fps, err := c.st.SentFingerprints(ctx, other, []string{e1.EventID}); err != nil || fps[e1.EventID] != "fp-theirs" {
				t.Fatalf("the other project's own fingerprint: %v %v", fps, err)
			}
			if fps, err := c.st.SentFingerprints(ctx, project, []string{e1.EventID}); err != nil || fps[e1.EventID] != "fp-1" {
				t.Fatalf("this project's fingerprint after the other's save: %v %v", fps, err)
			}
			theirSaved, err := c.st.ListEventsForExecution(ctx, otherExec, other)
			if err != nil || len(theirSaved) != 1 || string(theirSaved[0].Payload) != `{"k":"theirs"}` {
				t.Fatalf("the other project's events: %v %v", theirSaved, err)
			}
		})
	}
}

// saveSent saves through SaveEventsSent, keeping only its error.
func saveSent(ctx context.Context, st Store, projectID string, batch []events.Event, info SentInfo) error {
	_, err := st.SaveEventsSent(ctx, projectID, batch, info)
	return err
}
