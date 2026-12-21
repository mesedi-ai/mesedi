package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

func TestSenderWaitReadsOnlyAPositiveNumberOfSeconds(t *testing.T) {
	cases := map[string]time.Duration{
		"74":   74 * time.Second,
		" 2.5": 2500 * time.Millisecond,
		"1e9":  senderWaitMax,
		"Inf":  senderWaitMax,
	}
	for raw, want := range cases {
		r := httptest.NewRequest("POST", "/events", nil)
		r.Header.Set(senderWaitHeader, raw)
		got, ok := senderWait(r)
		if !ok || got != want {
			t.Errorf("%q: got %v %v, want %v", raw, got, ok, want)
		}
	}
	for _, raw := range []string{"", "abc", "0", "-3", "NaN", "10s"} {
		r := httptest.NewRequest("POST", "/events", nil)
		if raw != "" {
			r.Header.Set(senderWaitHeader, raw)
		}
		if got, ok := senderWait(r); ok {
			t.Errorf("%q: read as %v, want no stated wait", raw, got)
		}
	}
}

// With the SDKs' default wait (10 seconds plus 8 per MB) an upload may
// wait 7 seconds in line, whatever its size: 8 seconds per MB stay for
// the check and 3 for the save and the answer.
func TestTheDefaultWaitLeavesSevenSecondsInLine(t *testing.T) {
	sent := time.Unix(1000, 0)
	for _, mb := range []int64{0, 1, 8} {
		wait := 10*time.Second + time.Duration(mb)*8*time.Second
		if got := lineDeadline(sent, wait, mb<<20).Sub(sent); got != 7*time.Second {
			t.Errorf("%d MB: %v in line, want 7s", mb, got)
		}
	}
}

// postWaiting sends one small upload stating wait (empty: none) with a
// request that ends after life.
func postWaiting(t *testing.T, c *chainHarness, id, wait string, life time.Duration) *httptest.ResponseRecorder {
	t.Helper()
	e := events.Event{EventID: id, ExecutionID: c.exec, EventType: events.EventTypeToolCall,
		Sequence: 1, Timestamp: time.Now().UTC(), Payload: json.RawMessage(`{"tool_name":"a","return_value":"ok"}`)}
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode([]events.Event{e}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), ctxKeyProjectID, c.project), life)
	t.Cleanup(cancel)
	req := httptest.NewRequest("POST", "/events", &body).WithContext(ctx)
	if wait != "" {
		req.Header.Set(senderWaitHeader, wait)
	}
	rec := httptest.NewRecorder()
	c.h.HandleIngestEvents(rec, req)
	return rec
}

func savedCount(t *testing.T, c *chainHarness) int {
	t.Helper()
	saved, err := c.st.ListEventsForExecution(context.Background(), c.exec, c.project)
	if err != nil {
		t.Fatal(err)
	}
	return len(saved)
}

// While the project's lane is busy, an upload whose stated wait runs out
// is answered 429 with Retry-After before its sender gives up, and
// nothing of it is saved.
func TestAnUploadWhoseWaitRunsOutInLineIsAnsweredBusy(t *testing.T) {
	c := newChainHarness(t)
	hold, err := c.h.enterScanLane(context.Background(), c.project)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	rec := postWaiting(t, c, c.exec+"_busy", "3.3", 10*time.Second)
	took := time.Since(start)
	hold()
	if rec.Code != 429 || rec.Header().Get("Retry-After") != "10" || !strings.Contains(rec.Body.String(), "try again in 10 seconds") {
		t.Fatalf("got %d Retry-After %q %s, want 429 with Retry-After 10", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
	if took > 3*time.Second {
		t.Fatalf("answered busy after %v; the sender's 3.3 seconds left 0.3 in line", took)
	}
	if n := savedCount(t, c); n != 0 {
		t.Fatalf("%d events saved from an upload answered busy", n)
	}
	if c.h.scanLanes.active() != 0 {
		t.Fatal("a busy answer left an entry in the line")
	}
}

// An upload whose stated wait still leaves room waits in line and is
// checked and saved once the lane frees.
func TestAnUploadWithRoomLeftWaitsInLine(t *testing.T) {
	c := newChainHarness(t)
	hold, err := c.h.enterScanLane(context.Background(), c.project)
	if err != nil {
		t.Fatal(err)
	}
	go func() { time.Sleep(300 * time.Millisecond); hold() }()
	rec := postWaiting(t, c, c.exec+"_room", "30", 10*time.Second)
	if rec.Code >= 300 {
		t.Fatalf("got %d %s, want the upload saved", rec.Code, rec.Body.String())
	}
	if n := savedCount(t, c); n != 1 {
		t.Fatalf("%d events saved, want 1", n)
	}
}

// A free lane is taken however little of the stated wait is left, and an
// upload that states no wait waits as long as its sender does.
func TestAFreeLaneIsTakenAndNoStatedWaitMeansNoLimit(t *testing.T) {
	c := newChainHarness(t)
	if rec := postWaiting(t, c, c.exec+"_free", "0.000001", 10*time.Second); rec.Code >= 300 {
		t.Fatalf("free lane, tiny wait: got %d %s, want saved", rec.Code, rec.Body.String())
	}
	hold, err := c.h.enterScanLane(context.Background(), c.project)
	if err != nil {
		t.Fatal(err)
	}
	go func() { time.Sleep(time.Second); hold() }()
	if rec := postWaiting(t, c, c.exec+"_none", "", 10*time.Second); rec.Code >= 300 {
		t.Fatalf("no stated wait: got %d %s, want it to wait for the lane and be saved", rec.Code, rec.Body.String())
	}
	if n := savedCount(t, c); n != 2 {
		t.Fatalf("%d events saved, want 2", n)
	}
}

// Counting the body for the line wait keeps the upload's JSON read as
// strictly as before: an unknown field is still refused.
func TestAnUploadWithAnUnknownFieldIsStillRefused(t *testing.T) {
	c := newChainHarness(t)
	body := strings.NewReader(`[{"event_id":"x","not_a_field":1}]`)
	ctx := context.WithValue(context.Background(), ctxKeyProjectID, c.project)
	rec := httptest.NewRecorder()
	c.h.HandleIngestEvents(rec, httptest.NewRequest("POST", "/events", body).WithContext(ctx))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "unknown field") {
		t.Fatalf("got %d %s, want 400 naming the unknown field", rec.Code, rec.Body.String())
	}
}

// An upload sent again after it was saved, as an SDK that missed the
// answer sends it, is answered as saved; the same event id with changed
// content is refused with 409 and nothing of that upload is saved.
func TestAResentUploadIsSavedOnceAndAChangedOneRefused(t *testing.T) {
	c := newChainHarness(t)
	alerts := make(chan string, 4)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		alerts <- string(b)
	}))
	t.Cleanup(hook.Close)
	SetAlertWebhookURL(hook.URL)
	SetChangedEventPageInterval(changedEventPageDefault)
	t.Cleanup(func() { SetAlertWebhookURL("") })
	sentAt := time.Now().UTC()
	first := events.Event{EventID: c.exec + "_again", ExecutionID: c.exec, EventType: events.EventTypeToolCall,
		Sequence: 1, Timestamp: sentAt, Payload: json.RawMessage(`{"tool_name":"a","return_value":"ok"}`)}
	var once bytes.Buffer
	if err := json.NewEncoder(&once).Encode([]events.Event{first}); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), ctxKeyProjectID, c.project)
	for i := range 2 {
		rec := httptest.NewRecorder()
		c.h.HandleIngestEvents(rec, httptest.NewRequest("POST", "/events", bytes.NewReader(once.Bytes())).WithContext(ctx))
		if rec.Code != 200 {
			t.Fatalf("send %d: got %d %s, want 200", i+1, rec.Code, rec.Body.String())
		}
	}
	e := first
	e.Payload = json.RawMessage(`{"tool_name":"a","return_value":"changed"}`)
	fresh := events.Event{EventID: c.exec + "_fresh", ExecutionID: c.exec, EventType: events.EventTypeToolCall,
		Sequence: 2, Timestamp: time.Now().UTC(), Payload: json.RawMessage(`{"tool_name":"b","return_value":"ok"}`)}
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode([]events.Event{fresh, e}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	c.h.HandleIngestEvents(rec, httptest.NewRequest("POST", "/events", &body).WithContext(ctx))
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "events "+first.EventID+" already saved with different content") {
		t.Fatalf("changed resend: got %d %s, want 409", rec.Code, rec.Body.String())
	}
	select {
	case alert := <-alerts:
		if !strings.Contains(alert, "409") {
			t.Fatalf("the operator alert does not name the refusal: %s", alert)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a changed resend did not page the operator")
	}
	if n := savedCount(t, c); n != 1 {
		t.Fatalf("%d events saved, want 1: the first, once, and nothing of the refused upload", n)
	}
}
