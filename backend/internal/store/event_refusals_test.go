package store

// Events the store refuses one by one, on SQLite and, when
// MESEDI_TEST_POSTGRES_DSN is set, on Postgres (eighth outside review of
// batch 14).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

func refusalFixture(t *testing.T, st Store) (string, string, time.Time) {
	t.Helper()
	ctx := context.Background()
	sfx := fmt.Sprintf("%d", time.Now().UnixNano())
	project, run, now := "proj-ref-"+sfx, "exec-ref-"+sfx, time.Now().UTC()
	if err := st.CreateProject(ctx, &Project{ProjectID: project, Name: "refusals", Tier: "hobby", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateExecution(ctx, &events.Execution{ExecutionID: run, ProjectID: project,
		Status: events.StatusStarted, StartedAt: now}); err != nil {
		t.Fatal(err)
	}
	return project, run, now
}

// A saved id sent again naming a run that no longer exists is refused
// because of the run, never as an id another project uses.
func TestAResendNamingAMissingRunIsRefusedForTheRun(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			_, run, now := refusalFixture(t, c.st)
			e := events.Event{EventID: run + "-1", ExecutionID: run, EventType: events.EventTypeToolCall,
				Sequence: 1, Timestamp: now, Payload: json.RawMessage(`{}`)}
			if err := saveSent(ctx, c.st, []events.Event{e}, SentInfo{Sent: map[string]string{e.EventID: "fp"}}); err != nil {
				t.Fatal(err)
			}
			e.ExecutionID = run + "-gone"
			err := saveSent(ctx, c.st, []events.Event{e}, SentInfo{Sent: map[string]string{e.EventID: "fp"}})
			var one *EventRefusedError
			if !errors.As(err, &one) || one.Kind != RefusedRunGone || one.EventID != e.EventID {
				t.Fatalf("got %v, want a RefusedRunGone refusal", err)
			}
		})
	}
}

// Findings, the events Mesedi writes itself, are saved with the
// WrittenByMesedi mark, so SentFingerprints tells them from a client's.
func TestFindingsAreSavedWrittenByMesedi(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			project, run, now := refusalFixture(t, c.st)
			mine := events.Event{EventID: run + "-c", ExecutionID: run, EventType: events.EventTypeToolCall,
				Sequence: 1, Timestamp: now, Payload: json.RawMessage(`{}`)}
			finding := events.Event{EventID: run + "-f", ExecutionID: run, EventType: events.EventTypeDLPScanResult,
				Sequence: 2, Timestamp: now, Payload: json.RawMessage(`{}`)}
			info := SentInfo{Sent: map[string]string{mine.EventID: "fp-c"}, ParentOf: map[string]string{finding.EventID: mine.EventID}}
			if err := saveSent(ctx, c.st, []events.Event{mine, finding}, info); err != nil {
				t.Fatal(err)
			}
			got, err := c.st.SentFingerprints(ctx, project, []string{mine.EventID, finding.EventID})
			if err != nil || got[mine.EventID] != "fp-c" || got[finding.EventID] != WrittenByMesedi {
				t.Fatalf("fingerprints %v %v", got, err)
			}
		})
	}
}

// On Postgres an id holding a NUL character is refused alone, and the
// lookups the upload makes match nothing for it instead of failing.
func TestPostgresRefusesIDsItCannotStore(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		if c.name != "postgres" {
			continue
		}
		ctx := context.Background()
		project, run, now := refusalFixture(t, c.st)
		bad := run + "\x00x"
		if got, err := c.st.SentFingerprints(ctx, project, []string{bad, run}); err != nil || len(got) != 0 {
			t.Fatalf("fingerprints: %v %v", got, err)
		}
		if got, err := c.st.OwnedExecutionIDs(ctx, project, []string{bad, run}); err != nil || !got[run] || got[bad] {
			t.Fatalf("owned: %v %v", got, err)
		}
		if got, err := c.st.EventIDsUsedElsewhere(ctx, project, []string{bad}); err != nil || len(got) != 0 {
			t.Fatalf("used elsewhere: %v %v", got, err)
		}
		e := events.Event{EventID: bad, ExecutionID: run, EventType: events.EventTypeToolCall,
			Sequence: 1, Timestamp: now, Payload: json.RawMessage(`{}`)}
		err := saveSent(ctx, c.st, []events.Event{e}, SentInfo{Sent: map[string]string{bad: "fp"}})
		var one *EventRefusedError
		if !errors.As(err, &one) || one.Kind != RefusedUnstorable || !strings.Contains(one.Error(), "cannot store") {
			t.Fatalf("got %v, want a RefusedUnstorable refusal", err)
		}
		return
	}
	t.Skip("MESEDI_TEST_POSTGRES_DSN not set")
}

// Two uploads holding the same new ids in opposite order can deadlock on
// Postgres; the one Postgres cancels is saved again, so both succeed.
func TestOppositeOrderCopiesAreSavedWithoutAnError(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			_, run, now := refusalFixture(t, c.st)
			for round := range 15 {
				batch := make([]events.Event, 30)
				sent := map[string]string{}
				for i := range batch {
					id := fmt.Sprintf("%s-r%d-%d", run, round, i)
					batch[i] = events.Event{EventID: id, ExecutionID: run, EventType: events.EventTypeToolCall,
						Sequence: round*100 + i, Timestamp: now, Payload: json.RawMessage(`{}`)}
					sent[id] = "fp-" + id
				}
				reversed := make([]events.Event, len(batch))
				for i := range batch {
					reversed[len(batch)-1-i] = batch[i]
				}
				var wg sync.WaitGroup
				errs := make([]error, 2)
				for i, b := range [][]events.Event{batch, reversed} {
					wg.Add(1)
					go func() {
						defer wg.Done()
						errs[i] = saveSent(ctx, c.st, b, SentInfo{Sent: sent})
					}()
				}
				wg.Wait()
				if errs[0] != nil || errs[1] != nil {
					t.Fatalf("round %d: %v / %v", round, errs[0], errs[1])
				}
			}
		})
	}
}

// The refusal and changed-event errors say what happened, and a changed
// event still matches ErrEventChanged.
func TestStoreRefusalErrorsReadPlainly(t *testing.T) {
	for kind, want := range map[RefusedKind]string{RefusedIDTaken: "another project", RefusedRunGone: "not one of this project's runs", RefusedUnstorable: "cannot store"} {
		if got := (&EventRefusedError{EventID: "x", Kind: kind}).Error(); !strings.Contains(got, want) || strings.Contains(got, "x") && kind != RefusedUnstorable && strings.Contains(got, " x") {
			t.Fatalf("kind %d: %q", kind, got)
		}
	}
	changed := &EventChangedError{EventID: "evt-1"}
	if !errors.Is(changed, ErrEventChanged) || !strings.Contains(changed.Error(), "evt-1") {
		t.Fatalf("changed: %v", changed)
	}
}

// A run's start is saved once with its fingerprint; a second save of the
// id leaves the run as it is (migration 069).
func TestARunStartIsSavedOnceWithItsFingerprint(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			project, run, now := refusalFixture(t, c.st)
			if rs, err := c.st.GetRunStart(ctx, run); err != nil || rs == nil || rs.ProjectID != project || rs.Sent != "" {
				t.Fatalf("a run started without a fingerprint: %+v %v", rs, err)
			}
			fresh := &events.Execution{ExecutionID: run + "-new", ProjectID: project, Status: events.StatusStarted, StartedAt: now, SDKVersion: "1"}
			if created, err := c.st.CreateExecutionSent(ctx, fresh, "fp-1"); err != nil || !created {
				t.Fatalf("first save: %v %v", created, err)
			}
			again := *fresh
			again.SDKVersion = "2"
			if created, err := c.st.CreateExecutionSent(ctx, &again, "fp-2"); err != nil || created {
				t.Fatalf("second save: %v %v, want not created", created, err)
			}
			rs, err := c.st.GetRunStart(ctx, fresh.ExecutionID)
			if err != nil || rs == nil || rs.Sent != "fp-1" {
				t.Fatalf("start: %+v %v", rs, err)
			}
			if saved, err := c.st.GetExecution(ctx, fresh.ExecutionID); err != nil || saved.SDKVersion != "1" {
				t.Fatalf("the run changed: %+v %v", saved, err)
			}
			if rs, err := c.st.GetRunStart(ctx, run+"-none"); err != nil || rs != nil {
				t.Fatalf("missing run: %+v %v", rs, err)
			}
			if rs, err := c.st.GetRunStart(ctx, run+"\x00"); err != nil || rs != nil {
				t.Fatalf("an id holding NUL: %+v %v", rs, err)
			}
			if err := c.st.CreateExecution(ctx, fresh); err == nil {
				t.Fatal("CreateExecution saved a run id twice")
			}
		})
	}
}
