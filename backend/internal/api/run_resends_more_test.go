package api

// Run starts after the ninth outside review of batch 14: a sender who
// hangs up, text Postgres cannot store, a count and alert that finish
// after the save, runs started before migration 069 compared cleaned,
// and resends recognised before the id rules.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/dlp"
	"mesedi/backend/internal/store"
)

// hangUpStore cancels the request as one store call runs.
type hangUpStore struct {
	store.Store
	cancel context.CancelFunc
	at     string
}

func (s *hangUpStore) GetRunStart(ctx context.Context, id, projectID string) (*store.RunStart, error) {
	if s.at == "lookup" {
		s.cancel()
		return nil, ctx.Err()
	}
	return s.Store.GetRunStart(ctx, id, projectID)
}

func (s *hangUpStore) CreateExecutionSent(ctx context.Context, e *events.Execution, sent string) (bool, error) {
	if s.at == "save" {
		s.cancel()
		return false, ctx.Err()
	}
	created, err := s.Store.CreateExecutionSent(context.WithoutCancel(ctx), e, sent)
	if s.at == "after save" {
		s.cancel()
	}
	return created, err
}

func startWithCancel(t *testing.T, h *Handlers, project, body string, st *hangUpStore) *httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKeyProjectID, project))
	t.Cleanup(cancel)
	st.cancel = cancel
	req := httptest.NewRequest(http.MethodPost, "/executions", strings.NewReader(body)).WithContext(ctx)
	rec := httptest.NewRecorder()
	h.HandleCreateExecution(rec, req)
	return rec
}

// A sender who hangs up while its start is read or saved is answered 499,
// which pages no one, as an upload is.
func TestARunStartWhoseSenderLeftIsAnswered499(t *testing.T) {
	c := newChainHarness(t)
	alerts := watchAlerts(t, 0)
	for _, at := range []string{"lookup", "save"} {
		st := &hangUpStore{Store: c.st, at: at}
		c.h.Store = st
		rec := startWithCancel(t, c.h, c.project, `{"execution_id":"`+c.exec+`_gone_`+strings.ReplaceAll(at, " ", "_")+`","status":"started"}`, st)
		if rec.Code != statusClientClosedRequest {
			t.Fatalf("%s: got %d %s, want 499", at, rec.Code, rec.Body.String())
		}
	}
	if n := countAlerts(alerts); n != 0 {
		t.Fatalf("%d pages for senders who left", n)
	}
}

// A sender who hangs up just after the save still has its run counted and
// its secret alert saved; the resend repeats neither.
func TestARunSavedAsTheSenderLeftIsCountedAndAlertedOnce(t *testing.T) {
	c := newChainHarness(t)
	before := runCount(t, c, c.project)
	run := c.exec + "_left"
	body := `{"execution_id":"` + run + `","status":"started","input_summary":"k CHAINSECRET_ABCDEFGH"}`
	st := &hangUpStore{Store: c.st, at: "after save"}
	c.h.Store = st
	startWithCancel(t, c.h, c.project, body, st)
	c.h.Store = c.st
	if rec := createRun(t, c.h, c.project, body); rec.Code != http.StatusOK {
		t.Fatalf("resend: %d %s", rec.Code, rec.Body.String())
	}
	if got := runCount(t, c, c.project) - before; got != 1 {
		t.Fatalf("run counted %d times, want once", got)
	}
	if n := savedByType(t, c, c.project, run)[string(events.EventTypeDLPScanResult)]; n != 1 {
		t.Fatalf("%d secret findings for the run's record, want 1", n)
	}
}

// legacyRunStore reports every run as started before migration 069.
type legacyRunStore struct{ store.Store }

func (s *legacyRunStore) GetRunStart(ctx context.Context, id, projectID string) (*store.RunStart, error) {
	rs, err := s.Store.GetRunStart(ctx, id, projectID)
	if rs != nil {
		cp := *rs
		cp.Sent = ""
		return &cp, err
	}
	return rs, err
}

// A run started before migration 069 is compared cleaned, so a secret in
// any field it compares does not make an identical resend look changed.
func TestARunStartedBeforeFingerprintsIsComparedCleaned(t *testing.T) {
	c := newChainHarness(t)
	run := c.exec + "_legacy_clean"
	body := `{"execution_id":"` + run + `","status":"started","sdk_version":"CHAINSECRET_ABCDEFGH","sdk_language":"CHAINSECRET_ABCDEFGH","tenant_id":"t CHAINSECRET_ABCDEFGH","input_summary":"CHAINSECRET_ABCDEFGH"}`
	if rec := createRun(t, c.h, c.project, body); rec.Code != http.StatusOK {
		t.Fatalf("first: %d %s", rec.Code, rec.Body.String())
	}
	c.h.Store = &legacyRunStore{Store: c.st}
	if rec := createRun(t, c.h, c.project, body); rec.Code != http.StatusOK {
		t.Fatalf("an identical resend: got %d %s, want 200", rec.Code, rec.Body.String())
	}
}

// A rule added after a run started before migration 069 cannot make an
// identical resend of its start look changed: the saved copy is cleaned
// with today's rules too.
func TestARuleAddedSinceALegacyStartLeavesItsResendAnswered(t *testing.T) {
	c := newChainHarness(t)
	run := c.exec + "_legacy_rule"
	body := `{"execution_id":"` + run + `","status":"started","input_summary":"see plainword here"}`
	if rec := createRun(t, c.h, c.project, body); rec.Code != http.StatusOK {
		t.Fatalf("first: %d %s", rec.Code, rec.Body.String())
	}
	more, err := dlp.NewScanner([]dlp.Rule{
		{ID: "test_secret", Label: "test", Severity: dlp.SeverityCritical, Pattern: `CHAINSECRET_[A-Z0-9]{8}`},
		{ID: "test_plain", Label: "plain", Severity: dlp.SeverityCritical, Pattern: `plainword`},
	})
	if err != nil {
		t.Fatal(err)
	}
	c.h.DLPScanner = more
	c.h.Store = &legacyRunStore{Store: c.st}
	if rec := createRun(t, c.h, c.project, body); rec.Code != http.StatusOK {
		t.Fatalf("an identical resend after a new rule: got %d %s, want 200", rec.Code, rec.Body.String())
	}
}

// The finding for a secret removed from a run's own record is saved
// written-by-Mesedi, like every finding.
func TestARunRecordFindingIsWrittenByMesedi(t *testing.T) {
	c := newChainHarness(t)
	run := c.exec + "_finding"
	if rec := createRun(t, c.h, c.project, `{"execution_id":"`+run+`","status":"started","input_summary":"CHAINSECRET_ABCDEFGH"}`); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	saved, err := c.st.ListEventsForExecution(context.Background(), run, c.project)
	if err != nil || len(saved) != 1 {
		t.Fatalf("events %v %v", saved, err)
	}
	got, err := c.st.SentFingerprints(context.Background(), c.project, []string{saved[0].EventID})
	if err != nil || got[saved[0].EventID] != store.WrittenByMesedi {
		t.Fatalf("fingerprint %v %v", got, err)
	}
}

// A start sent again is answered before the id rules: a project that
// stopped allowing key-shaped ids still gets its resend answered.
func TestARunStartResendIsAnsweredBeforeTheIDRules(t *testing.T) {
	c := newChainHarness(t)
	ctx := context.Background()
	if err := c.st.SetProjectDetectorThreshold(ctx, c.project, "data_leakage", "allow_key_shaped_ids", "true"); err != nil {
		t.Fatal(err)
	}
	body := `{"execution_id":"CHAINSECRET_RUNRUNRU","status":"started"}`
	if rec := createRun(t, c.h, c.project, body); rec.Code != http.StatusOK {
		t.Fatalf("first: %d %s", rec.Code, rec.Body.String())
	}
	if err := c.st.SetProjectDetectorThreshold(ctx, c.project, "data_leakage", "allow_key_shaped_ids", "false"); err != nil {
		t.Fatal(err)
	}
	if rec := createRun(t, c.h, c.project, body); rec.Code != http.StatusOK {
		t.Fatalf("resend: got %d %s, want 200", rec.Code, rec.Body.String())
	}
}

// On Postgres, a run start whose ids Postgres cannot store is refused
// with 400, never a 500; so is an event id too long to index. (Its other
// text is repaired: repair_keep_test.go.)
func TestPostgresRefusesRunsAndIDsItCannotStore(t *testing.T) {
	c := newChainHarness(t)
	project, run := onPostgres(t, c)
	long := incompressible(t, 3000)
	for name, body := range map[string]string{
		"nul in id":     `{"execution_id":"` + run + `_n2\u0000","status":"started"}`,
		"nul in tenant": `{"execution_id":"` + run + `_n3","status":"started","tenant_id":"t\u0000"}`,
		"nul in parent": `{"execution_id":"` + run + `_n4","status":"started","parent_execution_id":"p\u0000"}`,
		"long id":       `{"execution_id":"` + run + long + `","status":"started"}`,
		"long tenant":   `{"execution_id":"` + run + `_n5","status":"started","tenant_id":"` + long + `"}`,
	} {
		rec := createRun(t, c.h, project, body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "cannot store") || strings.Contains(rec.Body.String(), long) {
			t.Fatalf("%s: got %d %.200s", name, rec.Code, rec.Body.String())
		}
	}
	a := readAnswer(t, postAs(t, c, project, encodeUpload(t, toolEvent(run+"_ok", run, 1, `{}`), toolEvent(run+long, run, 2, `{}`))))
	if a.Accepted != 1 || len(a.Refused) != 1 || a.Refused[0].Reason != reasonIDUnstorable {
		t.Fatalf("long event id: %+v", a)
	}
}

// incompressible returns n characters Postgres cannot compress, so an id
// made of them is too long for an index entry past about 2700 bytes.
func incompressible(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)[:n]
}

// On Postgres every id the released server kept is kept: one longer than
// 2000 bytes that still fits an index entry, and a much longer one that
// Postgres compresses to fit. Runs saved with such ids take events, end,
// and are found.
func TestPostgresKeepsLongIDsThatFitItsIndexes(t *testing.T) {
	c := newChainHarness(t)
	project, run := onPostgres(t, c)
	ctx := context.Background()
	for name, id := range map[string]string{
		"2404 random bytes":   run + "_r" + incompressible(t, 2404),
		"6012 repeated bytes": run + "_x" + strings.Repeat("ab", 3006),
	} {
		if rec := createRun(t, c.h, project, `{"execution_id":"`+id+`","status":"started","tenant_id":"`+incompressible(t, 2500)+`"}`); rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("%s: run start %d %.200s", name, rec.Code, rec.Body.String())
		}
		a := readAnswer(t, postAs(t, c, project, encodeUpload(t,
			toolEvent(id+"_e", id, 1, `{}`), toolEvent(run+"_e"+incompressible(t, 2404), id, 2, `{}`))))
		if a.Accepted != 2 || len(a.Refused) != 0 {
			t.Fatalf("%s: events %+v", name, a)
		}
		if exists, err := c.h.Store.ExistingExecutionIDs(ctx, project, []string{id}); err != nil || !exists[id] {
			t.Fatalf("%s: run not found: %v %v", name, exists, err)
		}
		req := httptest.NewRequest(http.MethodPatch, "/executions/x", strings.NewReader(`{"status":"completed"}`))
		req.SetPathValue("id", id)
		req = req.WithContext(context.WithValue(req.Context(), ctxKeyProjectID, project))
		rec := httptest.NewRecorder()
		c.h.HandleUpdateExecution(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: run end %d %.200s", name, rec.Code, rec.Body.String())
		}
	}
}

// leaveAfterSaveStore cancels the upload's request just after its events
// are saved, and counts pattern matches only on a live context.
type leaveAfterSaveStore struct {
	store.Store
	cancel  context.CancelFunc
	counted int
}

func (s *leaveAfterSaveStore) SaveEventsSent(ctx context.Context, projectID string, batch []events.Event, info store.SentInfo) (map[string]bool, error) {
	got, err := s.Store.SaveEventsSent(context.WithoutCancel(ctx), projectID, batch, info)
	s.cancel()
	return got, err
}

func (s *leaveAfterSaveStore) IncrementPatternMatchCount(ctx context.Context, projectID, patternID string, delta int) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.counted++
	return s.Store.IncrementPatternMatchCount(ctx, projectID, patternID, delta)
}

// An upload saved as its sender left still counts its pattern matches,
// as its resend is answered without counting them.
func TestAnUploadSavedAsTheSenderLeftKeepsItsPatternCount(t *testing.T) {
	c := newChainHarness(t)
	if err := c.st.CreateProjectPattern(context.Background(), &store.ProjectPattern{
		PatternID: "pat_left", ProjectID: c.project, Detector: "data_leakage",
		Pattern: `CUSTOMHIT_[0-9]{4}`, Severity: "high", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKeyProjectID, c.project))
	t.Cleanup(cancel)
	ls := &leaveAfterSaveStore{Store: c.st, cancel: cancel}
	c.h.Store = ls
	body := encodeUpload(t, toolEvent(c.exec+"_left", c.exec, 1, `{"tool_name":"a","arguments":{"k":"CUSTOMHIT_1234"}}`))
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(string(body))).WithContext(ctx)
	c.h.HandleIngestEvents(httptest.NewRecorder(), req)
	if ls.counted != 1 {
		t.Fatalf("%d pattern matches counted, want 1", ls.counted)
	}
}
