package api

// A run's start sent again follows the rules of a resent event (owner
// decision, 18 December 2026, "same rules as events").

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

func runCount(t *testing.T, c *chainHarness, project string) int64 {
	t.Helper()
	p, err := c.st.GetProject(context.Background(), project)
	if err != nil {
		t.Fatal(err)
	}
	return p.ExecutionsThisPeriod
}

func watchAlerts(t *testing.T, every time.Duration) chan string {
	t.Helper()
	alerts := make(chan string, 16)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		alerts <- string(b)
	}))
	t.Cleanup(hook.Close)
	SetAlertWebhookURL(hook.URL)
	SetChangedEventPageInterval(every)
	t.Cleanup(func() { SetAlertWebhookURL(""); SetChangedEventPageInterval(changedEventPageDefault) })
	return alerts
}

func countAlerts(alerts chan string) int {
	n := 0
	for {
		select {
		case <-alerts:
			n++
		case <-time.After(400 * time.Millisecond):
			return n
		}
	}
}

func TestAResentRunStartIsAnsweredAsStartedAndCountedOnce(t *testing.T) {
	c := newChainHarness(t)
	alerts := watchAlerts(t, time.Hour)
	before := runCount(t, c, c.project)
	run := c.exec + "_again"
	start := `{"execution_id":"` + run + `","status":"started","sdk_version":"1.0","started_at":"2026-12-18T12:00:00Z"}`
	for i := range 3 {
		if rec := createRun(t, c.h, c.project, start); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), run) {
			t.Fatalf("send %d: got %d %s", i, rec.Code, rec.Body.String())
		}
	}
	if got := runCount(t, c, c.project) - before; got != 1 {
		t.Fatalf("run counted %d times, want once", got)
	}
	// A start sent without a time is filled by the server; its resend is
	// the same bytes, so it is answered as started too.
	noTime := `{"execution_id":"` + run + `_nt","status":"started"}`
	for i := range 2 {
		if rec := createRun(t, c.h, c.project, noTime); rec.Code != http.StatusOK {
			t.Fatalf("no time, send %d: got %d %s", i, rec.Code, rec.Body.String())
		}
	}
	// A changed start is refused, changes nothing, and alerts once an hour.
	changed := strings.Replace(start, `"sdk_version":"1.0"`, `"sdk_version":"2.0"`, 1)
	for i := range 2 {
		rec := createRun(t, c.h, c.project, changed)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), runStartChanged) {
			t.Fatalf("changed, send %d: got %d %s", i, rec.Code, rec.Body.String())
		}
	}
	saved, err := c.st.GetExecution(context.Background(), run, c.project)
	if err != nil || saved.SDKVersion != "1.0" {
		t.Fatalf("the saved run changed: %+v %v", saved, err)
	}
	if n := countAlerts(alerts); n != 1 {
		t.Fatalf("%d alerts, want 1 for the project's hour", n)
	}
}

// Run ids are unique within a project (migration 073): another project
// starting a run under an id this project uses gets its own run, counted
// once for it, and neither project's run changes or is seen by the other.
// Within the second project the usual resend rules still hold.
func TestARunIDAnotherProjectUsesStartsItsOwnRun(t *testing.T) {
	c := newChainHarness(t)
	alerts := watchAlerts(t, time.Hour)
	ctx := context.Background()
	if err := c.st.CreateProject(ctx, &store.Project{ProjectID: "proj_b", Name: "b", Tier: "hobby", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	before := runCount(t, c, "proj_b")
	start := `{"execution_id":"` + c.exec + `","status":"started","sdk_version":"9.9","started_at":"2026-12-20T12:00:00Z"}`
	for i := range 2 {
		if rec := createRun(t, c.h, "proj_b", start); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "already used") {
			t.Fatalf("send %d: got %d %s", i, rec.Code, rec.Body.String())
		}
	}
	if got := runCount(t, c, "proj_b") - before; got != 1 {
		t.Fatalf("project B's run counted %d times, want once", got)
	}
	theirs, err := c.st.GetExecution(ctx, c.exec, "proj_b")
	if err != nil || theirs.ProjectID != "proj_b" || theirs.SDKVersion != "9.9" {
		t.Fatalf("project B's run: %+v %v", theirs, err)
	}
	mine, err := c.st.GetExecution(ctx, c.exec, c.project)
	if err != nil || mine.ProjectID != c.project || mine.SDKVersion == "9.9" {
		t.Fatalf("the first project's run changed: %+v %v", mine, err)
	}
	changed := strings.Replace(start, `"sdk_version":"9.9"`, `"sdk_version":"1.1"`, 1)
	if rec := createRun(t, c.h, "proj_b", changed); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), runStartChanged) {
		t.Fatalf("a changed start in project B: got %d %s", rec.Code, rec.Body.String())
	}
	if n := countAlerts(alerts); n != 1 {
		t.Fatalf("%d alerts, want 1 for project B's changed start", n)
	}
}

// A run started before migration 069 has no fingerprint; a resend is
// compared on the fields only a start sets.
func TestAResendOfARunStartedBeforeFingerprintsIsComparedByContent(t *testing.T) {
	c := newChainHarness(t)
	watchAlerts(t, time.Hour)
	ctx := context.Background()
	run := c.exec + "_legacy"
	tenant := "tenant-1"
	at := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	if err := c.st.CreateExecution(ctx, &events.Execution{ExecutionID: run, ProjectID: c.project, Status: events.StatusStarted,
		StartedAt: at, SDKVersion: "1.0", SDKLanguage: "python", TenantID: &tenant, InputSummary: "hello"}); err != nil {
		t.Fatal(err)
	}
	same := fmt.Sprintf(`{"execution_id":%q,"status":"started","started_at":"2026-12-18T12:00:00Z","sdk_version":"1.0","sdk_language":"python","tenant_id":"tenant-1","input_summary":"hello"}`, run)
	if rec := createRun(t, c.h, c.project, same); rec.Code != http.StatusOK {
		t.Fatalf("same: got %d %s", rec.Code, rec.Body.String())
	}
	for name, body := range map[string]string{
		"tenant":  strings.Replace(same, "tenant-1", "tenant-2", 1),
		"summary": strings.Replace(same, `"hello"`, `"bye"`, 1),
		"time":    strings.Replace(same, "12:00:00Z", "12:00:01Z", 1),
		"sdk":     strings.Replace(same, `"1.0"`, `"1.1"`, 1),
	} {
		if rec := createRun(t, c.h, c.project, body); rec.Code != http.StatusConflict {
			t.Fatalf("%s: got %d %s, want 409", name, rec.Code, rec.Body.String())
		}
	}
}

// Two identical starts arriving at once save one run and count it once.
func TestTwoRunStartsArrivingAtOnceAreSavedAndCountedOnce(t *testing.T) {
	c := newChainHarness(t)
	before := runCount(t, c, c.project)
	for round := range 10 {
		body := fmt.Sprintf(`{"execution_id":"%s_at_once_%d","status":"started","started_at":"2026-12-18T12:00:00Z"}`, c.exec, round)
		var wg sync.WaitGroup
		codes := make([]int, 4)
		for i := range codes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				codes[i] = createRun(t, c.h, c.project, body).Code
			}()
		}
		wg.Wait()
		for _, code := range codes {
			if code != http.StatusOK {
				t.Fatalf("round %d: codes %v", round, codes)
			}
		}
	}
	if got := runCount(t, c, c.project) - before; got != 10 {
		t.Fatalf("10 runs counted %d times", got)
	}
}

// pastCapStore reports the project far past its free quota with no card,
// so a new run start is refused with 402.
type pastCapStore struct{ store.Store }

func (s *pastCapStore) GetProject(ctx context.Context, id string) (*store.Project, error) {
	p, err := s.Store.GetProject(ctx, id)
	if err != nil || p == nil {
		return p, err
	}
	cp := *p
	cp.Tier, cp.CardOnFile, cp.ExecutionsThisPeriod = "hobby", false, 1<<40
	return &cp, nil
}

// A start sent again is answered before the billing cap: the run exists,
// so its resend is not refused for a cap reached since.
func TestAResentRunStartIsAnsweredBeforeTheBillingCap(t *testing.T) {
	c := newChainHarness(t)
	run := c.exec + "_cap"
	start := `{"execution_id":"` + run + `","status":"started"}`
	if rec := createRun(t, c.h, c.project, start); rec.Code != http.StatusOK {
		t.Fatalf("first: %d %s", rec.Code, rec.Body.String())
	}
	c.h.Store = &pastCapStore{Store: c.st}
	c.h.Stripe = takesPayments // the billing cap is a plan limit
	if rec := createRun(t, c.h, c.project, `{"execution_id":"`+run+`_new","status":"started"}`); rec.Code != http.StatusPaymentRequired {
		t.Fatalf("a new run past the cap: got %d, want 402", rec.Code)
	}
	if rec := createRun(t, c.h, c.project, start); rec.Code != http.StatusOK {
		t.Fatalf("the resend past the cap: got %d %s, want 200", rec.Code, rec.Body.String())
	}
}

// A run started before migration 069 and sent again without a time is
// compared on everything but the time the server filled in.
func TestAResendWithoutATimeOfARunStartedBeforeFingerprints(t *testing.T) {
	c := newChainHarness(t)
	run := c.exec + "_legacy_nt"
	if err := c.st.CreateExecution(context.Background(), &events.Execution{ExecutionID: run, ProjectID: c.project,
		Status: events.StatusStarted, StartedAt: time.Now().UTC().Add(-time.Hour), SDKVersion: "1.0"}); err != nil {
		t.Fatal(err)
	}
	if rec := createRun(t, c.h, c.project, `{"execution_id":"`+run+`","status":"started","sdk_version":"1.0"}`); rec.Code != http.StatusOK {
		t.Fatalf("got %d %s, want 200", rec.Code, rec.Body.String())
	}
}
