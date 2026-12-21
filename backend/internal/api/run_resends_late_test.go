package api

// A sender who leaves at the wrong moment: the late-event alarm still
// goes out, and a slow body does not turn a lookup it abandoned into a
// server error. Runs started before migration 069 are compared on every
// field a start saves, and a failed read is not taken for a change.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// leaveAfterLateSaveStore reports every run as sealed, cancels the
// request once the events are saved, and counts the alarm only when it
// is raised on a live context.
type leaveAfterLateSaveStore struct {
	store.Store
	cancel context.CancelFunc
	raised int
}

func (s *leaveAfterLateSaveStore) SaveEventsSent(ctx context.Context, projectID string, batch []events.Event, info store.SentInfo) (map[string]bool, error) {
	got, err := s.Store.SaveEventsSent(context.WithoutCancel(ctx), projectID, batch, info)
	s.cancel()
	return got, err
}

func (s *leaveAfterLateSaveStore) CountEventsAfterDigest(ctx context.Context, projectID string, ids []string) (map[string]int, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	out := make(map[string]int, len(ids))
	for _, id := range ids {
		out[id] = 1
	}
	return out, nil
}

func (s *leaveAfterLateSaveStore) GroupRecordIntegrity(ctx context.Context, executionID, projectID, sig string) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	s.raised++
	return s.Store.GroupRecordIntegrity(ctx, executionID, projectID, sig)
}

// A late event saved just as its sender left still raises the "events
// after anchoring" alarm, as its resend is answered without raising it.
func TestALateEventSavedAsTheSenderLeftRaisesTheAlarm(t *testing.T) {
	c := newChainHarness(t)
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKeyProjectID, c.project))
	t.Cleanup(cancel)
	ls := &leaveAfterLateSaveStore{Store: c.st, cancel: cancel}
	c.h.Store = ls
	body := encodeUpload(t, toolEvent(c.exec+"_late", c.exec, 1, `{"tool_name":"a"}`))
	c.h.HandleIngestEvents(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(string(body))).WithContext(ctx))
	if ls.raised != 1 {
		t.Fatalf("alarm raised %d times, want 1", ls.raised)
	}
}

// slowBody gives its bytes only after a wait.
type slowBody struct {
	r    *strings.Reader
	wait time.Duration
}

func (b *slowBody) Read(p []byte) (int, error) {
	if b.wait > 0 {
		time.Sleep(b.wait)
		b.wait = 0
	}
	return b.r.Read(p)
}

// A start whose body arrived slowly, and whose sender left during the
// lookup, gets 499: the hang limit times the lookup, not the body.
func TestASlowStartAbandonedAtTheLookupIsAnswered499(t *testing.T) {
	c := newChainHarness(t)
	old := saveHangLimit
	saveHangLimit = 50 * time.Millisecond
	t.Cleanup(func() { saveHangLimit = old })
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKeyProjectID, c.project))
	t.Cleanup(cancel)
	st := &hangUpStore{Store: c.st, at: "lookup", cancel: cancel}
	c.h.Store = st
	req := httptest.NewRequest(http.MethodPost, "/executions", &slowBody{r: strings.NewReader(`{"execution_id":"` + c.exec + `_slow","status":"started"}`), wait: 100 * time.Millisecond}).WithContext(ctx)
	rec := httptest.NewRecorder()
	c.h.HandleCreateExecution(rec, req)
	if rec.Code != statusClientClosedRequest {
		t.Fatalf("got %d %s, want 499", rec.Code, rec.Body.String())
	}
}

// A run started before migration 069 is compared on every field a start
// saves. One whose start fields match but whose end differs (another
// status, an end or a cost) is answered with the saved status, as the
// run may have been updated since; with the operator's setting it is
// refused as changed, as before. A changed start field is always
// refused; an identical one is answered with the saved status.
func TestARunStartedBeforeFingerprintsIsComparedOnEveryField(t *testing.T) {
	c := newChainHarness(t)
	run := c.exec + "_legacy_all"
	start := `{"execution_id":"` + run + `","status":"started","started_at":"2026-12-18T10:00:00Z","sdk_version":"1"}`
	if rec := createRun(t, c.h, c.project, start); rec.Code != http.StatusOK {
		t.Fatalf("first: %d %s", rec.Code, rec.Body.String())
	}
	c.h.Store = &legacyRunStore{Store: c.st}
	endOnly := map[string]string{
		"status":    `{"execution_id":"` + run + `","status":"completed","started_at":"2026-12-18T10:00:00Z","sdk_version":"1"}`,
		"no status": `{"execution_id":"` + run + `","status":"not-a-status","started_at":"2026-12-18T10:00:00Z","sdk_version":"1"}`,
		"cost":      `{"execution_id":"` + run + `","status":"started","started_at":"2026-12-18T10:00:00Z","sdk_version":"1","estimated_cost_usd":9}`,
		"output":    `{"execution_id":"` + run + `","status":"started","started_at":"2026-12-18T10:00:00Z","sdk_version":"1","output_summary":"forged"}`,
		"end":       `{"execution_id":"` + run + `","status":"started","started_at":"2026-12-18T10:00:00Z","sdk_version":"1","ended_at":"2026-12-18T10:01:00Z"}`,
	}
	for name, body := range endOnly {
		rec := createRun(t, c.h, c.project, body)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"started"`) {
			t.Fatalf("%s: got %d %s, want 200 with the saved status", name, rec.Code, rec.Body.String())
		}
	}
	SetRefuseUncomparedEnds(true)
	t.Cleanup(func() { SetRefuseUncomparedEnds(false) })
	for name, body := range endOnly {
		if rec := createRun(t, c.h, c.project, body); rec.Code != http.StatusConflict {
			t.Fatalf("%s with the setting: got %d %s, want 409", name, rec.Code, rec.Body.String())
		}
	}
	SetRefuseUncomparedEnds(false)
	changedStart := `{"execution_id":"` + run + `","status":"completed","started_at":"2026-12-18T10:00:00Z","sdk_version":"2"}`
	if rec := createRun(t, c.h, c.project, changedStart); rec.Code != http.StatusConflict {
		t.Fatalf("changed start field: got %d %s, want 409", rec.Code, rec.Body.String())
	}
	rec := createRun(t, c.h, c.project, start)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"started"`) {
		t.Fatalf("identical: %d %s", rec.Code, rec.Body.String())
	}
}

// failingReadStore reports every run as started before migration 069
// and fails to read it; with cancel set, the sender leaves as it reads.
type failingReadStore struct {
	legacyRunStore
	err    error
	cancel context.CancelFunc
}

func (s *failingReadStore) GetExecution(ctx context.Context, id, _ string) (*events.Execution, error) {
	if s.cancel != nil {
		s.cancel()
		return nil, ctx.Err()
	}
	return nil, s.err
}

// A run that cannot be read is not taken for a changed one: the answer
// is 500 for a database fault and 499 for a sender who left, never a 409
// that pages as the client's doing.
func TestARunThatCannotBeReadIsNotTakenForAChange(t *testing.T) {
	c := newChainHarness(t)
	run := c.exec + "_unreadable"
	body := `{"execution_id":"` + run + `","status":"started"}`
	if rec := createRun(t, c.h, c.project, body); rec.Code != http.StatusOK {
		t.Fatalf("first: %d", rec.Code)
	}
	alerts := watchAlerts(t, 0)
	c.h.Store = &failingReadStore{legacyRunStore: legacyRunStore{Store: c.st}, err: errors.New("disk gone")}
	if rec := createRun(t, c.h, c.project, body); rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "disk gone") {
		t.Fatalf("fault: %d %s", rec.Code, rec.Body.String())
	}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKeyProjectID, c.project))
	t.Cleanup(cancel)
	c.h.Store = &failingReadStore{legacyRunStore: legacyRunStore{Store: c.st}, cancel: cancel}
	rec := httptest.NewRecorder()
	c.h.HandleCreateExecution(rec, httptest.NewRequest(http.MethodPost, "/executions", strings.NewReader(body)).WithContext(ctx))
	if rec.Code != statusClientClosedRequest {
		t.Fatalf("left: got %d %s, want 499", rec.Code, rec.Body.String())
	}
	if n := countAlerts(alerts); n != 0 {
		t.Fatalf("%d pages for runs that could not be read", n)
	}
}

// The operator setting keeps its name, and a value that is neither on
// nor off is refused, leaving resends answered.
func TestTheResentEndSettingReadsOnlyOnOrOff(t *testing.T) {
	if RefuseUncomparedEndsEnv() != "MESEDI_REFUSE_UNCOMPARED_RESENT_ENDS" {
		t.Fatalf("setting renamed to %s; the pages and README name the old one", RefuseUncomparedEndsEnv())
	}
	for raw, want := range map[string]bool{"": false, "0": false, "false": false, "1": true, " TRUE ": true} {
		if got, err := ParseRefuseUncomparedEnds(raw); err != nil || got != want {
			t.Errorf("%q: %v, %v; want %v", raw, got, err, want)
		}
	}
	if _, err := ParseRefuseUncomparedEnds("yes"); err == nil {
		t.Error("an unreadable value was accepted")
	}
}
