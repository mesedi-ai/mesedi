package api

// Content Postgres cannot keep is repaired and ids it cannot keep are
// refused in one pass; a refusal at the
// save stops when the sender leaves; text that is not UTF-8 and times no
// reply can carry are refused; older runs that moved on accept a plain
// resent start; work after a save has a time limit.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// countingSaveStore counts saves.
type countingSaveStore struct {
	store.Store
	saves atomic.Int64
}

func (s *countingSaveStore) SaveEventsSent(ctx context.Context, projectID string, batch []events.Event, info store.SentInfo) (map[string]bool, error) {
	s.saves.Add(1)
	return s.Store.SaveEventsSent(ctx, projectID, batch, info)
}

// Many events whose content Postgres cannot keep are repaired and saved,
// and many whose ids it cannot keep are refused, in one save.
func TestEventsPostgresCannotKeepAreRepairedOrRefusedInOnePass(t *testing.T) {
	c := newChainHarness(t)
	project, run := onPostgres(t, c)
	cs := &countingSaveStore{Store: c.h.Store}
	c.h.Store = cs
	var batch []events.Event
	for i := 0; i < 200; i++ {
		batch = append(batch, toolEvent(fmt.Sprintf("%s_g%d", run, i), run, i, `{"tool_name":"a"}`))
		batch = append(batch, toolEvent(fmt.Sprintf("%s_b%d", run, i), run, 1000+i, `{"x":"\u0000"}`))
		batch = append(batch, toolEvent(fmt.Sprintf("%s_l%d_%s", run, i, incompressible(t, 3000)), run, 2000+i, `{}`))
	}
	a := readAnswer(t, postAs(t, c, project, encodeUpload(t, batch...)))
	if a.Accepted != 400 || len(a.Refused) != 200 {
		t.Fatalf("accepted %d refused %d", a.Accepted, len(a.Refused))
	}
	for _, r := range a.Refused {
		if r.Reason != reasonIDUnstorable {
			t.Fatalf("%.80s", r.Reason)
		}
	}
	if n := cs.saves.Load(); n != 1 {
		t.Fatalf("%d saves, want 1", n)
	}
}

// refusingStore refuses every save and the sender leaves at the first.
type refusingStore struct {
	store.Store
	cancel context.CancelFunc
	saves  int
}

func (s *refusingStore) SaveEventsSent(ctx context.Context, projectID string, batch []events.Event, info store.SentInfo) (map[string]bool, error) {
	s.saves++
	s.cancel()
	return nil, &store.EventRefusedError{EventID: batch[0].EventID, Kind: store.RefusedRunGone}
}

// Refusals at the save stop once the sender has left.
func TestRefusalsAtTheSaveStopWhenTheSenderLeaves(t *testing.T) {
	c := newChainHarness(t)
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKeyProjectID, c.project))
	t.Cleanup(cancel)
	rs := &refusingStore{Store: c.st, cancel: cancel}
	c.h.Store = rs
	var batch []events.Event
	for i := 0; i < 50; i++ {
		batch = append(batch, toolEvent(fmt.Sprintf("%s_r%d", c.exec, i), c.exec, i, `{}`))
	}
	rec := httptest.NewRecorder()
	c.h.HandleIngestEvents(rec, httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(string(encodeUpload(t, batch...)))).WithContext(ctx))
	if rs.saves != 1 || rec.Code != statusClientClosedRequest {
		t.Fatalf("%d saves, answer %d; want 1 save and 499", rs.saves, rec.Code)
	}
}

// chunkedBody gives its bytes a few at a time.
type chunkedBody struct {
	b []byte
	n int
}

func (c *chunkedBody) Read(p []byte) (int, error) {
	if len(c.b) == 0 {
		return 0, io.EOF
	}
	k := min(c.n, len(c.b), len(p))
	copy(p, c.b[:k])
	c.b = c.b[k:]
	return k, nil
}

func (c *chunkedBody) Close() error { return nil }

// The guard refuses bytes that are not UTF-8 in the path, the query or
// the body, read in any pieces, and leaves Stripe's signed notices alone.
func TestTheGuardRefusesTextThatIsNotUTF8(t *testing.T) {
	read := func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		w.WriteHeader(http.StatusOK)
	}
	g := guardNULText(http.HandlerFunc(read))
	for _, tc := range []struct {
		method, target, body string
		want                 int
	}{
		{"GET", "/invites/%FF", ``, http.StatusBadRequest},
		{"GET", "/admin/audit-events?q=%FF", ``, http.StatusBadRequest},
		{"GET", "/admin/audit-events?%FF=a", ``, http.StatusBadRequest},
		{"GET", "/executions/%C3%A9", ``, http.StatusOK},
		{"PUT", "/me/x", "{\"k\":\"\xff\"}", http.StatusBadRequest},
		{"PUT", "/me/x", "{\"k\":\"\xed\xa0\x80\"}", http.StatusBadRequest},
		{"PUT", "/me/x", "{\"k\":\"\xc3\"}", http.StatusBadRequest},
		{"PUT", "/me/x", `{"k":"é😀"}`, http.StatusOK},
		{"POST", "/billing/webhook", `{"name":"A\u0000B"}`, http.StatusOK},
		{"POST", "/billing/webhook", "{\"k\":\"\xff\"}", http.StatusOK},
	} {
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body)))
		if rec.Code != tc.want {
			t.Errorf("%s %s %q: %d %s, want %d", tc.method, tc.target, tc.body, rec.Code, rec.Body.String(), tc.want)
		}
	}
	// A character split across reads is whole; one left unfinished is not.
	for size := 1; size <= 4; size++ {
		for body, want := range map[string]int{`{"k":"é😀x"}`: http.StatusOK, "{\"k\":\"x\"}\xf0\x9f": http.StatusBadRequest} {
			req := httptest.NewRequest("PUT", "/me/x", nil)
			req.Body = &chunkedBody{b: []byte(body), n: size}
			rec := httptest.NewRecorder()
			g.ServeHTTP(rec, req)
			if rec.Code != want {
				t.Errorf("pieces of %d, %q: %d, want %d", size, body, rec.Code, want)
			}
		}
	}
}

// A time no reply could carry is refused: per event, and with 400 for a
// run's start or end, on any database.
func TestTimesOutsideTheYearsOneTo9999AreRefused(t *testing.T) {
	c := newChainHarness(t)
	ok := toolEvent(c.exec+"_t_ok", c.exec, 1, `{}`)
	early := toolEvent(c.exec+"_t_early", c.exec, 2, `{}`)
	early.Timestamp = time.Date(0, 12, 31, 23, 0, 0, 0, time.UTC)
	a := readAnswer(t, postAs(t, c, c.project, encodeUpload(t, ok, early)))
	if a.Accepted != 1 || len(a.Refused) != 1 || a.Refused[0].Reason != reasonTimeOutOfRange {
		t.Fatalf("events: %+v", a)
	}
	for _, start := range []string{`"started_at":"0000-01-01T00:00:00+01:00"`, `"started_at":"2026-12-18T00:00:00Z","ended_at":"0000-06-01T00:00:00Z"`} {
		rec := createRun(t, c.h, c.project, `{"execution_id":"`+c.exec+`_t_run","status":"started",`+start+`}`)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "1 to 9999") {
			t.Fatalf("start %s: %d %s", start, rec.Code, rec.Body.String())
		}
	}
	req := httptest.NewRequest(http.MethodPatch, "/executions/"+c.exec, strings.NewReader(`{"status":"completed","ended_at":"0000-01-01T00:00:00+01:00"}`))
	req.SetPathValue("id", c.exec)
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyProjectID, c.project))
	rec := httptest.NewRecorder()
	c.h.HandleUpdateExecution(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	if !timeOutOfRange(time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)) || timeOutOfRange(time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)) || timeOutOfRange(time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("bounds")
	}
}

// A plain start sent again for a run started before migration 069 that
// has since ended is answered as started, with no page.
func TestAPlainResentStartOfARunThatEndedIsAnswered(t *testing.T) {
	c := newChainHarness(t)
	run := c.exec + "_moved_on"
	start := `{"execution_id":"` + run + `","status":"started","started_at":"2026-12-18T10:00:00Z","sdk_version":"1"}`
	if rec := createRun(t, c.h, c.project, start); rec.Code != http.StatusOK {
		t.Fatalf("first: %d", rec.Code)
	}
	req := httptest.NewRequest(http.MethodPatch, "/executions/"+run, strings.NewReader(`{"status":"completed","ended_at":"2026-12-18T10:01:00Z","output_summary":"done"}`))
	req.SetPathValue("id", run)
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyProjectID, c.project))
	rec := httptest.NewRecorder()
	c.h.HandleUpdateExecution(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("end: %d %s", rec.Code, rec.Body.String())
	}
	alerts := watchAlerts(t, 0)
	c.h.Store = &legacyRunStore{Store: c.st}
	if rec := createRun(t, c.h, c.project, start); rec.Code != http.StatusOK {
		t.Fatalf("resend: %d %s", rec.Code, rec.Body.String())
	}
	if n := countAlerts(alerts); n != 0 {
		t.Fatalf("%d pages", n)
	}
}

// deadlineStore records whether the work after a save had a time limit.
type deadlineStore struct {
	store.Store
	runCountLimited, patternLimited, alarmLimited bool
	cancel                                        context.CancelFunc
}

func (s *deadlineStore) IncrementExecutionsThisPeriod(ctx context.Context, projectID string) error {
	_, s.runCountLimited = ctx.Deadline()
	return s.Store.IncrementExecutionsThisPeriod(ctx, projectID)
}

func (s *deadlineStore) IncrementPatternMatchCount(ctx context.Context, projectID, patternID string, delta int) error {
	_, s.patternLimited = ctx.Deadline()
	return s.Store.IncrementPatternMatchCount(ctx, projectID, patternID, delta)
}

func (s *deadlineStore) CountEventsAfterDigest(ctx context.Context, projectID string, ids []string) (map[string]int, error) {
	_, s.alarmLimited = ctx.Deadline()
	return s.Store.CountEventsAfterDigest(ctx, projectID, ids)
}

// The counts and alarms that go ahead after a save, whoever has left,
// stop at a time limit instead of waiting as long as the database does.
func TestWorkAfterASaveHasATimeLimit(t *testing.T) {
	c := newChainHarness(t)
	if err := c.st.CreateProjectPattern(context.Background(), &store.ProjectPattern{
		PatternID: "pat_limit", ProjectID: c.project, Detector: "data_leakage",
		Pattern: `CUSTOMHIT_[0-9]{4}`, Severity: "high", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	ds := &deadlineStore{Store: c.st}
	c.h.Store = ds
	if rec := createRun(t, c.h, c.project, `{"execution_id":"`+c.exec+`_limit","status":"started"}`); rec.Code != http.StatusOK {
		t.Fatalf("start: %d", rec.Code)
	}
	postAs(t, c, c.project, encodeUpload(t, toolEvent(c.exec+"_limit_e", c.exec, 1, `{"tool_name":"a","arguments":{"k":"CUSTOMHIT_1234"}}`)))
	if !ds.runCountLimited || !ds.patternLimited || !ds.alarmLimited {
		t.Fatalf("time limits: run count %v, pattern count %v, alarm %v", ds.runCountLimited, ds.patternLimited, ds.alarmLimited)
	}
}
