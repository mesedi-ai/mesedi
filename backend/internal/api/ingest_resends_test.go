package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/dlp"
	"mesedi/backend/internal/store"
)

// postAs sends body as an upload from project.
func postAs(t *testing.T, c *chainHarness, project string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", "/events", bytes.NewReader(body))
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyProjectID, project))
	rec := httptest.NewRecorder()
	c.h.HandleIngestEvents(rec, req)
	return rec
}

func encodeUpload(t *testing.T, batch ...events.Event) []byte {
	t.Helper()
	b, err := json.Marshal(batch)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type ingestAnswer struct {
	Accepted int             `json:"accepted"`
	Rejected int             `json:"rejected"`
	Refused  []ingestRefusal `json:"refused"`
}

func readAnswer(t *testing.T, rec *httptest.ResponseRecorder) ingestAnswer {
	t.Helper()
	if rec.Code != 200 {
		t.Fatalf("got %d %s, want 200", rec.Code, rec.Body.String())
	}
	var a ingestAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil {
		t.Fatal(err)
	}
	return a
}

// savedByType counts a project's run's saved events by type.
func savedByType(t *testing.T, c *chainHarness, project, exec string) map[string]int {
	t.Helper()
	saved, err := c.st.ListEventsForExecution(context.Background(), exec, project)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, e := range saved {
		out[string(e.EventType)]++
	}
	return out
}

func toolEvent(id, exec string, seq int, payload string) events.Event {
	return events.Event{EventID: id, ExecutionID: exec, EventType: events.EventTypeToolCall,
		Sequence: seq, Timestamp: time.Date(2026, 12, 18, 12, 0, seq, 0, time.UTC), Payload: json.RawMessage(payload)}
}

// An upload writes only into its own project's runs. An event naming
// another project's run, or a run that does not exist, is refused with
// the same reason, and the rest of the upload is saved.
func TestAnUploadCannotWriteIntoAnotherProjectsRun(t *testing.T) {
	c := newChainHarness(t)
	ctx := context.Background()
	other := "exec_other_" + c.exec
	if err := c.st.CreateProject(ctx, &store.Project{ProjectID: "proj_other", Name: "other", Tier: "hobby",
		CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := c.st.CreateExecution(ctx, &events.Execution{ExecutionID: other, ProjectID: "proj_other",
		Status: events.StatusStarted, StartedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	planted := toolEvent("evt-planted1", c.exec, 1, `{"tool_name":"x","return_value":"planted"}`)
	a := readAnswer(t, postAs(t, c, "proj_other", encodeUpload(t, planted)))
	if a.Accepted != 0 || a.Rejected != 1 || len(a.Refused) != 1 || a.Refused[0].Reason != reasonRunNotInProject {
		t.Fatalf("another project's upload into this run: %+v", a)
	}
	if n := savedByType(t, c, c.project, c.exec); len(n) != 0 {
		t.Fatalf("another project wrote into this run: %v", n)
	}

	own := toolEvent("evt-own1", c.exec, 1, `{"tool_name":"x","return_value":"ok"}`)
	intoOther := toolEvent("evt-into-other", other, 1, `{"tool_name":"x","return_value":"no"}`)
	missing := toolEvent("evt-missing-run", "exec_does_not_exist", 1, `{"tool_name":"x","return_value":"no"}`)
	a = readAnswer(t, postAs(t, c, c.project, encodeUpload(t, own, intoOther, missing)))
	if a.Accepted != 1 || a.Rejected != 2 {
		t.Fatalf("mixed upload: %+v, want 1 saved and 2 refused", a)
	}
	for _, r := range a.Refused {
		if r.Reason != reasonRunNotInProject {
			t.Fatalf("refusal %+v does not give the one reason", r)
		}
	}
	if n := savedByType(t, c, c.project, c.exec)["tool_call"]; n != 1 {
		t.Fatalf("own run holds %d tool calls, want 1", n)
	}
	if n := savedByType(t, c, "proj_other", other); len(n) != 0 {
		t.Fatalf("the upload wrote into another project's run: %v", n)
	}
}

// A resend repeats no finding and no pattern count: it is recognised
// before any check runs, whether it comes alone, twice in one upload,
// or after the project's secret rules changed.
func TestAResentUploadRepeatsNoFindingOrCount(t *testing.T) {
	c := newChainHarness(t)
	if err := c.st.CreateProjectPattern(context.Background(), &store.ProjectPattern{
		PatternID: "pat_hit", ProjectID: c.project, Detector: "data_leakage",
		Pattern: `CUSTOMHIT_[0-9]{4}`, Severity: "high", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	ts := &tripStore{Store: c.st}
	c.h.Store = ts
	e := toolEvent(c.exec+"_secret", c.exec, 1,
		`{"tool_name":"a","arguments":{"k":"CHAINSECRET_ABCDEFGH CUSTOMHIT_1234 plainword"},"return_value":"ok"}`)
	body := encodeUpload(t, e)
	if a := readAnswer(t, postAs(t, c, c.project, body)); a.Accepted != 1 {
		t.Fatalf("first send: %+v, want accepted 1 (the finding Mesedi wrote is not counted)", a)
	}
	first := savedByType(t, c, c.project, c.exec)
	if first["dlp_scan_result"] != 1 || first["tool_call"] != 1 {
		t.Fatalf("first send saved %v, want one event and one finding", first)
	}
	if n := ts.increments.Load(); n != 1 {
		t.Fatalf("first send counted %d pattern matches, want 1", n)
	}
	// The project's rules change before the resend: the word that was
	// left alone is now a secret, so the event would be cleaned
	// differently. The resend is still the same upload.
	more, err := dlp.NewScanner([]dlp.Rule{
		{ID: "test_secret", Label: "test", Severity: dlp.SeverityCritical, Pattern: `CHAINSECRET_[A-Z0-9]{8}`},
		{ID: "test_plain", Label: "plain", Severity: dlp.SeverityCritical, Pattern: `plainword`},
	})
	if err != nil {
		t.Fatal(err)
	}
	c.h.DLPScanner = more
	if a := readAnswer(t, postAs(t, c, c.project, body)); a.Accepted != 1 || a.Rejected != 0 {
		t.Fatalf("resend: %+v, want answered as saved", a)
	}
	if a := readAnswer(t, postAs(t, c, c.project, encodeUpload(t, e, e))); a.Accepted != 1 {
		t.Fatalf("resend holding the event twice: %+v", a)
	}
	if again := savedByType(t, c, c.project, c.exec); fmt.Sprint(again) != fmt.Sprint(first) {
		t.Fatalf("resends changed what is saved: %v, was %v", again, first)
	}
	if n := ts.increments.Load(); n != 1 {
		t.Fatalf("resends counted pattern matches again: %d, want 1", n)
	}
}

// An event sent without a time gets the server's time when saved; its
// resend is the same upload, not a changed one.
func TestAResendOfAnEventWithoutATimeIsAnsweredAsSaved(t *testing.T) {
	c := newChainHarness(t)
	body := []byte(`[{"event_id":"` + c.exec + `_notime","execution_id":"` + c.exec +
		`","event_type":"tool_call","sequence":1,"payload":{"tool_name":"a"}}]`)
	for i := range 2 {
		if a := readAnswer(t, postAs(t, c, c.project, body)); a.Accepted != 1 {
			t.Fatalf("send %d: %+v", i+1, a)
		}
		time.Sleep(2 * time.Millisecond)
	}
	if n := savedByType(t, c, c.project, c.exec)["tool_call"]; n != 1 {
		t.Fatalf("saved %d, want 1", n)
	}
}

// One id sent twice in one upload with different content refuses the
// upload before anything is saved; sent twice the same, it is saved once.
func TestAnEventSentTwiceInOneUpload(t *testing.T) {
	c := newChainHarness(t)
	x := toolEvent(c.exec+"_x", c.exec, 1, `{"tool_name":"a","return_value":"one"}`)
	x2 := x
	x2.Payload = json.RawMessage(`{"tool_name":"a","return_value":"two"}`)
	fresh := toolEvent(c.exec+"_fresh", c.exec, 2, `{"tool_name":"b","return_value":"ok"}`)
	rec := postAs(t, c, c.project, encodeUpload(t, fresh, x, x2))
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "sent twice in this upload") {
		t.Fatalf("got %d %s, want 409", rec.Code, rec.Body.String())
	}
	if n := savedByType(t, c, c.project, c.exec); len(n) != 0 {
		t.Fatalf("a refused upload saved %v", n)
	}
	if a := readAnswer(t, postAs(t, c, c.project, encodeUpload(t, x, x, fresh))); a.Accepted != 2 {
		t.Fatalf("identical copies: %+v, want 2", a)
	}
	if n := savedByType(t, c, c.project, c.exec)["tool_call"]; n != 2 {
		t.Fatalf("saved %d, want 2", n)
	}
}

// changedEventsDetail names at most five ids.
func TestChangedEventsDetailNamesAtMostFive(t *testing.T) {
	if got := (&Handlers{}).changedEventsDetail(context.Background(), "p", []string{"a", "b"}); got != "events a, b" {
		t.Fatalf("got %q", got)
	}
	if got := (&Handlers{}).changedEventsDetail(context.Background(), "p", []string{"a", "b", "c", "d", "e", "f", "g"}); got != "events a, b, c, d, e and 2 more" {
		t.Fatalf("got %q", got)
	}
}

// Two copies of one upload arriving at once both pass the check for
// saved events; the store then saves the event and its finding once, and
// the pattern is counted once.
func TestTwoCopiesArrivingAtOnceAreSavedAndCountedOnce(t *testing.T) {
	c := newChainHarness(t)
	if err := c.st.CreateProjectPattern(context.Background(), &store.ProjectPattern{
		PatternID: "pat_twin", ProjectID: c.project, Detector: "data_leakage",
		Pattern: `TWINHIT_[0-9]{4}`, Severity: "high", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	ts := &tripStore{Store: c.st}
	c.h.Store = ts
	for round := range 20 {
		e := toolEvent(fmt.Sprintf("%s_twin%d", c.exec, round), c.exec, round+1,
			`{"tool_name":"a","arguments":{"k":"CHAINSECRET_ABCDEFGH TWINHIT_1234"}}`)
		body := encodeUpload(t, e)
		var wg sync.WaitGroup
		codes := make([]int, 4)
		for i := range codes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				codes[i] = postAs(t, c, c.project, body).Code
			}()
		}
		wg.Wait()
		for i, code := range codes {
			if code != 200 {
				t.Fatalf("round %d copy %d: got %d", round, i, code)
			}
		}
	}
	if got := savedByType(t, c, c.project, c.exec); got["tool_call"] != 20 || got["dlp_scan_result"] != 20 {
		t.Fatalf("saved %v, want 20 events and 20 findings", got)
	}
	if n := ts.increments.Load(); n != 20 {
		t.Fatalf("counted %d pattern matches for 20 events", n)
	}
}

// A resent event saved before fingerprints were kept is checked again,
// but its second finding is not saved and its patterns are not counted.
func TestAResendOfAnEventSavedBeforeFingerprintsRepeatsNoFinding(t *testing.T) {
	c := newChainHarness(t)
	if err := c.st.CreateProjectPattern(context.Background(), &store.ProjectPattern{
		PatternID: "pat_old", ProjectID: c.project, Detector: "data_leakage",
		Pattern: `OLDHIT_[0-9]{4}`, Severity: "high", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	e := toolEvent(c.exec+"_old", c.exec, 1, `{"tool_name":"a","arguments":{"k":"CHAINSECRET_ABCDEFGH OLDHIT_1234"}}`)
	body := encodeUpload(t, e)
	c.h.Store = &legacyStore{Store: c.st}
	if a := readAnswer(t, postAs(t, c, c.project, body)); a.Accepted != 1 {
		t.Fatalf("first send: %+v", a)
	}
	ts := &tripStore{Store: c.st}
	c.h.Store = ts
	if a := readAnswer(t, postAs(t, c, c.project, body)); a.Accepted != 1 {
		t.Fatalf("resend: %+v", a)
	}
	if got := savedByType(t, c, c.project, c.exec); got["tool_call"] != 1 || got["dlp_scan_result"] != 1 {
		t.Fatalf("saved %v, want one event and one finding", got)
	}
	if n := ts.increments.Load(); n != 0 {
		t.Fatalf("the resend counted %d pattern matches", n)
	}
}

// legacyStore saves as a server before migration 068 did: no
// fingerprints as sent.
type legacyStore struct{ store.Store }

func (s *legacyStore) SaveEventsSent(ctx context.Context, projectID string, batch []events.Event, info store.SentInfo) (map[string]bool, error) {
	info.Sent = nil
	return s.Store.SaveEventsSent(ctx, projectID, batch, info)
}

// Findings get ids no client can guess, and a client cannot send an
// event of a finding's type at all, so it cannot imitate one.
func TestFindingsCannotBeGuessedOrImitated(t *testing.T) {
	a, b := newDLPEventID(), newDLPEventID()
	if a == b || !strings.HasPrefix(a, "evt-") || len(a) != 36 {
		t.Fatalf("finding ids %q and %q", a, b)
	}
	c := newChainHarness(t)
	real := toolEvent(c.exec+"_real", c.exec, 1, `{"tool_name":"a","arguments":{"k":"CHAINSECRET_ABCDEFGH"}}`)
	imitation := events.Event{EventID: c.exec + "_imit", ExecutionID: c.exec, EventType: events.EventTypeDLPScanResult,
		Sequence: 1, Timestamp: real.Timestamp, Payload: json.RawMessage(`{"parent_event_id":"` + c.exec + `_gone"}`)}
	if a := readAnswer(t, postAs(t, c, c.project, encodeUpload(t, imitation, real))); a.Accepted != 1 || a.Rejected != 1 {
		t.Fatalf("upload: %+v, want the imitation refused and the real event saved", a)
	}
	if got := savedByType(t, c, c.project, c.exec); got["tool_call"] != 1 || got["dlp_scan_result"] != 1 {
		t.Fatalf("saved %v, want the event and its own finding only", got)
	}
	// A client's own event whose payload names a parent event is still
	// the client's event, saved on its own.
	own := toolEvent(c.exec+"_ownparent", c.exec, 2, `{"tool_name":"a","parent_event_id":"`+c.exec+`_never_sent"}`)
	if a := readAnswer(t, postAs(t, c, c.project, encodeUpload(t, own))); a.Accepted != 1 {
		t.Fatalf("own event naming a parent: %+v", a)
	}
	if got := savedByType(t, c, c.project, c.exec); got["tool_call"] != 2 {
		t.Fatalf("saved %v, want the client's event naming a parent saved", got)
	}
}

// Each event is fingerprinted from its own bytes as sent: spacing does
// not matter, anything else does, and unknown fields are still refused.
func TestEachEventIsFingerprintedFromItsBytesAsSent(t *testing.T) {
	read := func(body string) []string {
		t.Helper()
		_, fps, err := decodeUpload(strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		return fps
	}
	one := read(`[{"event_id":"e1","execution_id":"x","event_type":"tool_call","sequence":1,"payload":{"a":1}}]`)
	spaced := read("[ {\"event_id\": \"e1\",\n \"execution_id\":\"x\", \"event_type\":\"tool_call\",\"sequence\":1,\"payload\":{ \"a\" : 1 }} ]")
	reordered := read(`[{"execution_id":"x","event_id":"e1","event_type":"tool_call","sequence":1,"payload":{"a":1}}]`)
	if one[0] != spaced[0] {
		t.Fatal("spacing changed the fingerprint")
	}
	if one[0] == reordered[0] {
		t.Fatal("different bytes gave the same fingerprint")
	}
	if _, _, err := decodeUpload(strings.NewReader(`[{"event_id":"e1","sneaky":1}]`)); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("unknown field: %v", err)
	}
}

// sealedRunStore reports every run as holding events that arrived after
// its record was sealed, and counts each time that alarm is raised.
type sealedRunStore struct {
	store.Store
	raised atomic.Int64
}

func (s *sealedRunStore) CountEventsAfterDigest(_ context.Context, _ string, ids []string) (map[string]int, error) {
	out := make(map[string]int, len(ids))
	for _, id := range ids {
		out[id] = 1
	}
	return out, nil
}

func (s *sealedRunStore) GroupRecordIntegrity(ctx context.Context, executionID, projectID, sig string) (bool, error) {
	s.raised.Add(1)
	return s.Store.GroupRecordIntegrity(ctx, executionID, projectID, sig)
}

// The "events after sealing" alarm is raised only for events saved now:
// a resend that saves nothing new, even one that reaches the save, does
// not raise it again. An event sent without a time and saved before
// fingerprints were kept is still the same event when resent.
func TestAResendThatSavesNothingRaisesNoAlarm(t *testing.T) {
	c := newChainHarness(t)
	body := []byte(`[{"event_id":"` + c.exec + `_late","execution_id":"` + c.exec +
		`","event_type":"tool_call","sequence":1,"payload":{"tool_name":"a"}}]`)
	c.h.Store = &legacyStore{Store: c.st}
	if a := readAnswer(t, postAs(t, c, c.project, body)); a.Accepted != 1 {
		t.Fatalf("first send: %+v", a)
	}
	sealed := &sealedRunStore{Store: c.st}
	c.h.Store = sealed
	time.Sleep(2 * time.Millisecond)
	if a := readAnswer(t, postAs(t, c, c.project, body)); a.Accepted != 1 {
		t.Fatalf("resend reaching the save: %+v", a)
	}
	if n := sealed.raised.Load(); n != 0 {
		t.Fatalf("a resend that saved nothing raised the alarm %d times", n)
	}
	fresh := []byte(`[{"event_id":"` + c.exec + `_late2","execution_id":"` + c.exec +
		`","event_type":"tool_call","sequence":2,"payload":{"tool_name":"b"}}]`)
	if a := readAnswer(t, postAs(t, c, c.project, fresh)); a.Accepted != 1 {
		t.Fatalf("new event: %+v", a)
	}
	if n := sealed.raised.Load(); n != 1 {
		t.Fatalf("a new event after sealing raised the alarm %d times, want 1", n)
	}
}

// Events sent without an id are refused one by one by validation, as
// before; they are never folded together as one id sent twice.
func TestEventsWithoutAnIDAreRefusedOneByOne(t *testing.T) {
	c := newChainHarness(t)
	body := []byte(`[{"event_id":"` + c.exec + `_ok","execution_id":"` + c.exec + `","event_type":"tool_call","sequence":1,"payload":{}},` +
		`{"execution_id":"` + c.exec + `","event_type":"tool_call","sequence":2,"payload":{"a":1}},` +
		`{"execution_id":"` + c.exec + `","event_type":"tool_call","sequence":3,"payload":{"a":2}}]`)
	if a := readAnswer(t, postAs(t, c, c.project, body)); a.Accepted != 1 || a.Rejected != 2 {
		t.Fatalf("got %+v, want 1 saved and 2 refused", a)
	}
	nulls := []byte(`[null,null,{"event_id":"` + c.exec + `_ok2","execution_id":"` + c.exec + `","event_type":"tool_call","sequence":4,"payload":{}}]`)
	if a := readAnswer(t, postAs(t, c, c.project, nulls)); a.Accepted != 1 || a.Rejected != 2 {
		t.Fatalf("nulls: got %+v, want 1 saved and 2 refused", a)
	}
}

// Event ids are unique within a project (migration 073): an id another
// project already uses is a new event of this project, saved with the
// rest of its upload, with no refusal and no page, and neither project's
// event changes or is seen by the other. Within the second project the
// usual resend rules still hold: the same event again is answered as
// saved, and different content under the id is refused.
func TestTheSameEventIDInTwoProjectsIsSavedInEach(t *testing.T) {
	c := newChainHarness(t)
	ctx := context.Background()
	if err := c.st.CreateProject(ctx, &store.Project{ProjectID: "proj_b", Name: "b", Tier: "hobby", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	runB := "exec_b_" + c.exec
	if err := c.st.CreateExecution(ctx, &events.Execution{ExecutionID: runB, ProjectID: "proj_b",
		Status: events.StatusStarted, StartedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	alerts := make(chan string, 4)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		alerts <- string(b)
	}))
	t.Cleanup(hook.Close)
	SetAlertWebhookURL(hook.URL)
	SetChangedEventPageInterval(time.Hour)
	t.Cleanup(func() { SetAlertWebhookURL(""); SetChangedEventPageInterval(changedEventPageDefault) })

	a := toolEvent(c.exec+"_shared", c.exec, 1, `{"tool_name":"a"}`)
	if got := readAnswer(t, postAs(t, c, c.project, encodeUpload(t, a))); got.Accepted != 1 {
		t.Fatalf("project A: %+v", got)
	}
	same := toolEvent(c.exec+"_shared", runB, 1, `{"tool_name":"b"}`)
	own := toolEvent(c.exec+"_b_own", runB, 2, `{"tool_name":"b"}`)
	if got := readAnswer(t, postAs(t, c, "proj_b", encodeUpload(t, own, same))); got.Accepted != 2 || got.Rejected != 0 || len(got.Refused) != 0 {
		t.Fatalf("project B under A's event id: %+v, want both saved", got)
	}
	if n := savedByType(t, c, "proj_b", runB)["tool_call"]; n != 2 {
		t.Fatalf("project B saved %d events, want 2", n)
	}
	mine, err := c.st.ListEventsForExecution(ctx, c.exec, c.project)
	if err != nil || len(mine) != 1 || string(mine[0].Payload) != `{"tool_name":"a"}` {
		t.Fatalf("project A's events after B's upload: %v %v", mine, err)
	}
	theirs, err := c.st.ListEventsForExecution(ctx, runB, "proj_b")
	if err != nil || len(theirs) != 2 {
		t.Fatalf("project B's events: %v %v", theirs, err)
	}
	for _, e := range theirs {
		if string(e.Payload) == `{"tool_name":"a"}` {
			t.Fatalf("project B sees project A's event: %+v", e)
		}
	}
	// The same event again in project B is answered as saved.
	if got := readAnswer(t, postAs(t, c, "proj_b", encodeUpload(t, same))); got.Accepted != 1 || got.Rejected != 0 {
		t.Fatalf("project B's identical resend: %+v", got)
	}
	select {
	case alert := <-alerts:
		t.Fatalf("an id another project uses paged: %s", alert)
	case <-time.After(300 * time.Millisecond):
	}
	// Different content under the id in project B is refused.
	changed := toolEvent(c.exec+"_shared", runB, 1, `{"tool_name":"z"}`)
	if rec := postAs(t, c, "proj_b", encodeUpload(t, changed)); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "already saved with different content") {
		t.Fatalf("project B's changed resend: got %d %s, want 409", rec.Code, rec.Body.String())
	}
	if mine, err := c.st.ListEventsForExecution(ctx, c.exec, c.project); err != nil || len(mine) != 1 || string(mine[0].Payload) != `{"tool_name":"a"}` {
		t.Fatalf("project A's event after B's changed resend: %v %v", mine, err)
	}
}

// A resend is answered as saved before validation too: an event saved
// while the project allowed key-shaped ids is still the same event after
// the project stops allowing them.
func TestAResendIsAnsweredBeforeValidation(t *testing.T) {
	c := newChainHarness(t)
	ctx := context.Background()
	if err := c.st.SetProjectDetectorThreshold(ctx, c.project, "data_leakage", "allow_key_shaped_ids", "true"); err != nil {
		t.Fatal(err)
	}
	e := toolEvent("CHAINSECRET_ABCDEFGH", c.exec, 1, `{"tool_name":"a"}`)
	body := encodeUpload(t, e)
	if a := readAnswer(t, postAs(t, c, c.project, body)); a.Accepted != 1 {
		t.Fatalf("first send: %+v", a)
	}
	if err := c.st.SetProjectDetectorThreshold(ctx, c.project, "data_leakage", "allow_key_shaped_ids", "false"); err != nil {
		t.Fatal(err)
	}
	if a := readAnswer(t, postAs(t, c, c.project, body)); a.Accepted != 1 || a.Rejected != 0 {
		t.Fatalf("resend after the setting changed: %+v, want answered as saved", a)
	}
}

// Both causes of a changed event, one a client sends and one the store
// finds as it saves, share one allowance per project (owner decision,
// 18 December 2026): a client can raise either, so a second allowance
// would only let it page twice as often.
func TestBothChangedEventCausesShareOneAllowance(t *testing.T) {
	c := newChainHarness(t)
	alerts := make(chan string, 8)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		alerts <- string(b)
	}))
	t.Cleanup(hook.Close)
	SetAlertWebhookURL(hook.URL)
	SetChangedEventPageInterval(time.Hour)
	t.Cleanup(func() { SetAlertWebhookURL(""); SetChangedEventPageInterval(changedEventPageDefault) })
	twice := func(id string) []byte {
		x := toolEvent(id, c.exec, 1, `{"tool_name":"a"}`)
		y := toolEvent(id, c.exec, 1, `{"tool_name":"b"}`)
		return encodeUpload(t, x, y)
	}
	for i := range 2 {
		if rec := postAs(t, c, c.project, twice(fmt.Sprintf("%s_tw%d", c.exec, i))); rec.Code != 409 {
			t.Fatalf("client cause: got %d", rec.Code)
		}
	}
	// An event saved before fingerprints were kept, resent changed: the
	// store finds the mismatch.
	old := toolEvent(c.exec+"_old", c.exec, 5, `{"tool_name":"a"}`)
	c.h.Store = &legacyStore{Store: c.st}
	readAnswer(t, postAs(t, c, c.project, encodeUpload(t, old)))
	c.h.Store = c.st
	changed := old
	changed.Payload = json.RawMessage(`{"tool_name":"z"}`)
	if rec := postAs(t, c, c.project, encodeUpload(t, changed)); rec.Code != 409 {
		t.Fatalf("store cause: got %d %s", rec.Code, rec.Body.String())
	}
	got := 0
	for {
		select {
		case <-alerts:
			got++
			continue
		case <-time.After(500 * time.Millisecond):
		}
		break
	}
	if got != 1 {
		t.Fatalf("%d pages, want 1 for the project's hour, whatever the cause", got)
	}
}
