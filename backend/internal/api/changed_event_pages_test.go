package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

func TestChangedEventPageSettingReadsWholeMinutesOnly(t *testing.T) {
	if ChangedEventPageEnv() != "MESEDI_CHANGED_EVENT_PAGE_MINUTES" {
		t.Fatalf("env name %q", ChangedEventPageEnv())
	}
	for raw, want := range map[string]time.Duration{"0": 0, " 60 ": time.Hour, "10080": 7 * 24 * time.Hour} {
		if got, err := ParseChangedEventPageMinutes(raw); err != nil || got != want {
			t.Fatalf("%q: got %v %v, want %v", raw, got, err, want)
		}
	}
	for _, raw := range []string{"", "-1", "10081", "1.5", "60m", "0x10"} {
		if _, err := ParseChangedEventPageMinutes(raw); err == nil {
			t.Fatalf("%q was accepted", raw)
		}
	}
}

func TestChangedEventPagesAreLimitedPerProject(t *testing.T) {
	p := &pageLimiter{every: time.Hour, last: make(map[string]time.Time)}
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	if !p.allow("a", now) || p.allow("a", now.Add(59*time.Minute)) || !p.allow("b", now.Add(time.Minute)) {
		t.Fatal("within the hour a project pages once, and another project still pages")
	}
	if !p.allow("a", now.Add(time.Hour)) {
		t.Fatal("a project pages again once the hour has passed")
	}
	every := &pageLimiter{every: 0, last: make(map[string]time.Time)}
	for i := range 3 {
		if !every.allow("a", now) {
			t.Fatalf("with 0 minutes, page %d was held back", i+1)
		}
	}
	full := &pageLimiter{every: time.Hour, last: make(map[string]time.Time)}
	for i := range changedEventPageMaxProjects {
		full.allow(fmt.Sprintf("p%d", i), now)
	}
	if !full.allow("newcomer", now.Add(time.Second)) || len(full.last) > changedEventPageMaxProjects {
		t.Fatalf("a full list still lets a new project page and stays capped: %d", len(full.last))
	}
}

// The hosted service does not set the interval, so it pages at most once
// an hour per project; if fly.toml ever sets it, it must be valid.
func TestTheHostedServicePagesAtMostHourlyUnlessSetValidly(t *testing.T) {
	raw, err := os.ReadFile("../../fly.toml")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == ChangedEventPageEnv() {
			if _, err := ParseChangedEventPageMinutes(strings.Trim(strings.TrimSpace(v), `"`)); err != nil {
				t.Fatalf("fly.toml: %v", err)
			}
		}
	}
	if changedEventPageDefault != time.Hour {
		t.Fatalf("default %v", changedEventPageDefault)
	}
}

// Through the upload: each changed upload is refused, but the page for
// it goes out once per project per interval, or every time with 0.
func TestChangedUploadsPageOncePerIntervalOrEveryTimeWithZero(t *testing.T) {
	c := newChainHarness(t)
	alerts := make(chan string, 16)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		alerts <- string(b)
	}))
	t.Cleanup(hook.Close)
	SetAlertWebhookURL(hook.URL)
	t.Cleanup(func() { SetAlertWebhookURL(""); SetChangedEventPageInterval(changedEventPageDefault) })
	changedTwice := func(n int) []byte {
		x := events.Event{EventID: fmt.Sprintf("%s_c%d", c.exec, n), ExecutionID: c.exec, EventType: events.EventTypeToolCall,
			Sequence: 1, Timestamp: time.Now().UTC(), Payload: json.RawMessage(`{"tool_name":"a"}`)}
		y := x
		y.Payload = json.RawMessage(`{"tool_name":"b"}`)
		b, _ := json.Marshal([]events.Event{x, y})
		return b
	}
	count := func(uploads, from int) int {
		for i := range uploads {
			req := httptest.NewRequest("POST", "/events", bytes.NewReader(changedTwice(from+i)))
			req = req.WithContext(context.WithValue(req.Context(), ctxKeyProjectID, c.project))
			rec := httptest.NewRecorder()
			c.h.HandleIngestEvents(rec, req)
			if rec.Code != 409 {
				t.Fatalf("got %d %s, want 409", rec.Code, rec.Body.String())
			}
		}
		got := 0
		for {
			select {
			case <-alerts:
				got++
			case <-time.After(500 * time.Millisecond):
				return got
			}
		}
	}
	SetChangedEventPageInterval(time.Hour)
	if n := count(3, 0); n != 1 {
		t.Fatalf("hourly: %d pages for 3 changed uploads, want 1", n)
	}
	SetChangedEventPageInterval(0)
	if n := count(3, 10); n != 3 {
		t.Fatalf("every time: %d pages for 3 changed uploads, want 3", n)
	}
}
