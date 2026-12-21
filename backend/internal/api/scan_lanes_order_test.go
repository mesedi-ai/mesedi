package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// waitingFor reports how many checks wait in the project's line (tests).
func (s *scanLanes) waitingFor(projectID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l := s.byProject[projectID]; l != nil {
		return len(l.waiting)
	}
	return 0
}

// untilWaiting waits until n checks wait in the project's line.
func untilWaiting(t *testing.T, s *scanLanes, projectID string, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for s.waitingFor(projectID) != n {
		if time.Now().After(deadline) {
			t.Fatalf("%d checks waiting, want %d", s.waitingFor(projectID), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// Waiting checks enter in the order they arrived, so no upload can be
// passed over again and again until its sender gives up.
func TestWaitingChecksEnterInArrivalOrder(t *testing.T) {
	var s scanLanes
	hold, err := s.enter(context.Background(), "p", 1)
	if err != nil {
		t.Fatal(err)
	}
	const n = 20
	var mu sync.Mutex
	var order []int
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			leave, err := s.enter(context.Background(), "p", 1)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			order = append(order, i)
			mu.Unlock()
			leave()
		}()
		untilWaiting(t, &s, "p", i+1)
	}
	hold()
	wg.Wait()
	for i, got := range order {
		if got != i {
			t.Fatalf("checks entered in the order %v, want arrival order", order)
		}
	}
	if s.active() != 0 {
		t.Fatal("the line left an entry behind")
	}
}

// A check that arrives just as a lane frees does not take it from one
// already waiting.
func TestANewCheckDoesNotPassOneAlreadyWaiting(t *testing.T) {
	for attempt := range 20 {
		var s scanLanes
		hold, err := s.enter(context.Background(), "p", 1)
		if err != nil {
			t.Fatal(err)
		}
		entered := make(chan struct{})
		release := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			leave, err := s.enter(context.Background(), "p", 1)
			if err != nil {
				t.Error(err)
				return
			}
			close(entered)
			<-release
			leave()
		}()
		untilWaiting(t, &s, "p", 1)
		hold()
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		leave, err := s.enter(ctx, "p", 1)
		cancel()
		if err == nil {
			leave()
			t.Fatalf("attempt %d: a new check took the lane from one already waiting", attempt)
		}
		<-entered
		close(release)
		<-done
		if s.active() != 0 {
			t.Fatalf("attempt %d: the line left an entry behind", attempt)
		}
	}
}

// tripStore ends the request at a chosen store call, as a sender that
// gives up at that moment would, and counts pattern match increments.
type tripStore struct {
	store.Store
	tripOn     string // "save", "slow save", "failing save" or "injection settings"
	cancel     context.CancelFunc
	increments atomic.Int64
}

func (s *tripStore) SaveEventsSent(ctx context.Context, projectID string, batch []events.Event, info store.SentInfo) (map[string]bool, error) {
	switch s.tripOn {
	case "save":
		s.cancel()
	case "slow save":
		time.Sleep(2 * saveHangLimit)
		s.cancel()
	case "failing save":
		s.cancel()
		return nil, errors.New("disk full")
	}
	return s.Store.SaveEventsSent(ctx, projectID, batch, info)
}

func (s *tripStore) ListProjectDetectorThresholds(ctx context.Context, projectID, detector string) ([]*store.DetectorThreshold, error) {
	if s.tripOn == "injection settings" && detector == "prompt_injection" {
		s.cancel()
	}
	return s.Store.ListProjectDetectorThresholds(ctx, projectID, detector)
}

func (s *tripStore) IncrementPatternMatchCount(ctx context.Context, projectID, patternID string, delta int) error {
	s.increments.Add(1)
	return s.Store.IncrementPatternMatchCount(ctx, projectID, patternID, delta)
}

// postTrip sends one tool call whose answer holds text, with the store
// set to end the request at tripOn ("" ends nothing).
func postTrip(t *testing.T, c *chainHarness, tripOn, eventID, text string) (*httptest.ResponseRecorder, *tripStore) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKeyProjectID, c.project))
	t.Cleanup(cancel)
	ts := &tripStore{Store: c.st, tripOn: tripOn, cancel: cancel}
	c.h.Store = ts
	t.Cleanup(func() { c.h.Store = c.st })
	ret, _ := json.Marshal(map[string]string{"tool_name": "lookup", "return_value": text})
	e := events.Event{EventID: eventID, ExecutionID: c.exec, EventType: events.EventTypeToolCall,
		Sequence: 1, Timestamp: time.Now().UTC(), Payload: ret}
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode([]events.Event{e}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	c.h.HandleIngestEvents(rec, httptest.NewRequest("POST", "/events", &body).WithContext(ctx))
	return rec, ts
}

// A sender that gives up while its checked upload is being saved is
// answered 499, which does not page the operator, and nothing is saved.
func TestASenderLeavingDuringTheSaveIsAnswered499(t *testing.T) {
	c := newChainHarness(t)
	rec, _ := postTrip(t, c, "save", c.exec+"_save", "plain answer")
	if rec.Code != 499 || !strings.Contains(rec.Body.String(), "being saved") {
		t.Fatalf("got %d %s, want 499 naming the save", rec.Code, rec.Body.String())
	}
	saved, err := c.st.ListEventsForExecution(context.Background(), c.exec, c.project)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != 0 {
		t.Fatalf("%d events saved from an upload whose sender had gone", len(saved))
	}
}

// A save cut off when the sender leaves is still a server fault, answered
// 500 so the operator is paged, when the save had hung past the limit or
// failed for a reason of its own: a database that never answers must not
// pass as senders giving up.
func TestASaveFaultIsAnswered500EvenWhenTheSenderLeft(t *testing.T) {
	old := saveHangLimit
	saveHangLimit = 50 * time.Millisecond
	t.Cleanup(func() { saveHangLimit = old })
	for _, trip := range []string{"slow save", "failing save"} {
		c := newChainHarness(t)
		rec, _ := postTrip(t, c, trip, c.exec+"_fault", "plain answer")
		if rec.Code != 500 {
			t.Fatalf("%s: got %d %s, want 500", trip, rec.Code, rec.Body.String())
		}
	}
}

// A custom pattern's match count moves only for an upload checked in
// full: an abandoned upload and its resend are not both counted.
func TestAnAbandonedUploadCountsNoPatternMatch(t *testing.T) {
	c := newChainHarness(t)
	if err := c.st.CreateProjectPattern(context.Background(), &store.ProjectPattern{
		PatternID: "pat_hit", ProjectID: c.project, Detector: "data_leakage",
		Pattern: `CUSTOMHIT_[0-9]{4}`, Severity: "high", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	for _, trip := range []string{"injection settings", "save"} {
		rec, ts := postTrip(t, c, trip, c.exec+"_gone", "found CUSTOMHIT_1234 here")
		if rec.Code != 499 {
			t.Fatalf("upload abandoned at %s: got %d %s, want 499", trip, rec.Code, rec.Body.String())
		}
		if n := ts.increments.Load(); n != 0 {
			t.Fatalf("an upload abandoned at %s counted %d pattern matches", trip, n)
		}
	}
	rec, ts := postTrip(t, c, "", c.exec+"_kept", "found CUSTOMHIT_1234 here")
	if rec.Code >= 300 {
		t.Fatalf("full upload: got %d %s", rec.Code, rec.Body.String())
	}
	if n := ts.increments.Load(); n != 1 {
		t.Fatalf("a fully checked upload counted %d pattern matches, want 1", n)
	}
}

// enterAsync enters the project's line in the background and reports
// when the check gets its lane; the lane is held until t ends.
func enterAsync(t *testing.T, s *scanLanes, ctx context.Context, lanes int) <-chan error {
	t.Helper()
	got := make(chan error, 1)
	go func() {
		leave, err := s.enter(ctx, "p", lanes)
		if err == nil {
			t.Cleanup(leave)
		}
		got <- err
	}()
	return got
}

// When the line moves, the check now first is woken even though no
// lane was freed: after the first check enters, or gives up waiting, a
// check behind it that read a higher lane count must not wait for an
// unrelated lane to free.
func TestTheNextInLineIsWokenWhenTheLineMoves(t *testing.T) {
	// Which woken check takes the lock first is up to the scheduler, so
	// this runs many times: the second is stuck only in the runs where
	// it looks before the first has entered.
	for range 300 {
		t.Run("the first enters", func(t *testing.T) {
			theFirstEntersThenTheSecond(t)
		})
	}
	t.Run("the first gives up", func(t *testing.T) {
		var s scanLanes
		hold, err := s.enter(context.Background(), "p", 1)
		if err != nil {
			t.Fatal(err)
		}
		defer hold()
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		a := enterAsync(t, &s, ctx, 1)
		untilWaiting(t, &s, "p", 1)
		b := enterAsync(t, &s, context.Background(), 2)
		untilWaiting(t, &s, "p", 2)
		if err := <-a; err == nil {
			t.Fatal("the first check entered while the only lane was held")
		}
		select {
		case err := <-b:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("the second check never entered after the first gave up, although two lanes allowed it")
		}
	})
}

// theFirstEntersThenTheSecond holds the only lane, queues a check that
// reads one lane and then one that reads two, frees the lane, and
// expects both to enter.
func theFirstEntersThenTheSecond(t *testing.T) {
	var s scanLanes
	hold, err := s.enter(context.Background(), "p", 1)
	if err != nil {
		t.Fatal(err)
	}
	a := enterAsync(t, &s, context.Background(), 1)
	untilWaiting(t, &s, "p", 1)
	b := enterAsync(t, &s, context.Background(), 2)
	untilWaiting(t, &s, "p", 2)
	hold()
	for name, ch := range map[string]<-chan error{"first": a, "second": b} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		case <-time.After(time.Second):
			t.Fatalf("the %s check never entered although its lane count allowed it", name)
		}
	}
}
