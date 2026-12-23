package api

// A request that the memory budget stops is answered 429 only if
// nothing of it was saved. So a request can be stopped only before its
// first save: once it has begun saving it runs to its end and gets its
// own answer, and one that was stopped saves nothing afterwards. These
// tests hold a request at a chosen point, let a request that must be
// checked alone stop what it may, and look at the answer and at what
// was saved, on SQLite and, when MESEDI_TEST_POSTGRES_DSN is set, on
// Postgres.

import (
	"context"
	"errors"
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
	"mesedi/backend/internal/store"
)

type heldAnswer struct {
	code  int
	retry string
	body  string
}

// sendHeld sends one request and gives its answer when it comes.
func sendHeld(method, url, body string) <-chan heldAnswer {
	answer := make(chan heldAnswer, 1)
	go func() {
		req, err := http.NewRequest(method, url, strings.NewReader(body))
		if err != nil {
			answer <- heldAnswer{body: "no request: " + err.Error()}
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			answer <- heldAnswer{body: "no answer: " + err.Error()}
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		answer <- heldAnswer{resp.StatusCode, resp.Header.Get("Retry-After"), strings.TrimSpace(string(b))}
	}()
	return answer
}

// holdPoint keeps the first request that reaches it until the test
// lets it go or the request's context ends.
type holdPoint struct {
	reached chan struct{}
	release chan struct{}
	used    atomic.Bool
}

func newHoldPoint() *holdPoint {
	return &holdPoint{reached: make(chan struct{}), release: make(chan struct{})}
}

func (p *holdPoint) wait(ctx context.Context) {
	if !p.used.CompareAndSwap(false, true) {
		return
	}
	close(p.reached)
	select {
	case <-ctx.Done():
	case <-p.release:
	}
}

// awaitHeld waits until the request is at its hold point.
func (p *holdPoint) awaitHeld(t *testing.T, answer <-chan heldAnswer) {
	t.Helper()
	select {
	case <-p.reached:
	case a := <-answer:
		t.Fatalf("the request was answered before it reached its hold point: %+v", a)
	case <-time.After(10 * time.Second):
		t.Fatal("the request never reached its hold point")
	}
}

// stopWhatMayBeStopped plays a request that must be checked alone:
// another project's charge larger than the whole budget takes the
// turn, and everything the turn may cut off is cut off, as the turn
// does itself memoryWait into its drain. It returns once that is done.
// The channel gives whether the turn then started, which it does when
// the work it waits for has ended.
func stopWhatMayBeStopped(t *testing.T) <-chan bool {
	t.Helper()
	alone := newMemAccount("proj_checked_alone")
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan bool, 1)
	go func() { started <- alone.takeWait(ctx, 100<<20, aloneWait) }()
	waitForTurn(t, alone)
	uploadMemory.cutStalled(alone)
	result := make(chan bool, 1)
	finished := make(chan struct{})
	go func() {
		ok := <-started
		alone.close()
		result <- ok
		close(finished)
	}()
	t.Cleanup(func() {
		cancel()
		<-finished
	})
	return result
}

func budgetForStops(t *testing.T) {
	t.Helper()
	withUploadMemory(t, 64)
	resetTurns(t)
	withMemoryWaits(t, 300*time.Millisecond)
	aloneWait = 20 * time.Second
}

// holdBeforeEvents lets an upload's chain rows be saved and holds the
// upload before the save of its events, as a slow database would.
type holdBeforeEvents struct {
	store.Store
	point *holdPoint
}

func (s *holdBeforeEvents) SaveEventsSent(ctx context.Context, projectID string, evts []events.Event, info store.SentInfo) (map[string]bool, error) {
	s.point.wait(ctx)
	return s.Store.SaveEventsSent(ctx, projectID, evts, info)
}

// chainedUpload is the body of an upload of one event that carries a
// chain link, so the upload saves a chain row and then the event.
func chainedUpload(run string) string {
	return fmt.Sprintf(`[{"event_id":"evt_%s","execution_id":%q,"event_type":"checkpoint","sequence":1,"timestamp":%q,"chain_prev":%q,"payload":{"name":"step","pad":%q}}]`,
		run, run, time.Now().UTC().Format(time.RFC3339Nano), strings.Repeat("ab", 32), strings.Repeat("a", 8<<10))
}

func (e *runEndEnv) savedOfUpload() (chainRows, evts int) {
	e.t.Helper()
	rows, err := e.base.ListReportChainRows(context.Background(), e.run, e.project)
	if err != nil {
		e.t.Fatal(err)
	}
	list, err := e.base.ListEventsForExecution(context.Background(), e.run, e.project)
	if err != nil {
		e.t.Fatal(err)
	}
	return len(rows), len(list)
}

func TestAnEventUploadIsNotStoppedBetweenItsTwoSaves(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			budgetForStops(t)
			e := newRunEndEnv(t, database)
			point := newHoldPoint()
			e.h.Store = &holdBeforeEvents{Store: e.h.Store, point: point}
			mux := http.NewServeMux()
			mux.HandleFunc("POST /events", e.h.HandleIngestEvents)
			srv := httptest.NewServer(signedInChain(e.project, mux))
			defer srv.Close()

			answer := sendHeld(http.MethodPost, srv.URL+"/events", chainedUpload(e.run))
			point.awaitHeld(t, answer)
			if rows, evts := e.savedOfUpload(); rows != 1 || evts != 0 {
				t.Fatalf("held between the two saves with %d chain row(s) and %d event(s) saved, want 1 and 0", rows, evts)
			}
			turn := stopWhatMayBeStopped(t)
			close(point.release)
			a := <-answer
			rows, evts := e.savedOfUpload()
			if a.code == http.StatusTooManyRequests {
				t.Errorf("the upload was stopped between its two saves and answered 429 (Retry-After %q) with %d chain row(s) and %d event(s) saved: %s",
					a.retry, rows, evts, a.body)
			} else if a.code != http.StatusOK {
				t.Errorf("the upload was answered %d: %s", a.code, a.body)
			}
			if rows != 1 || evts != 1 {
				t.Errorf("after the answer %d chain row(s) and %d event(s) are saved, want 1 and 1", rows, evts)
			}
			select {
			case ok := <-turn:
				if !ok {
					t.Error("the request checked alone never got its turn after the upload ended")
				}
			case <-time.After(10 * time.Second):
				t.Error("the request checked alone was still waiting 10 s after the upload ended")
			}
		})
	}
}

// stoppedAtItsLastCheck marks an upload's request as cut off during the
// last read before its saves, without ending its context yet: the
// moment between the two steps of a cut (cutStalled). It counts the
// saves the upload then asks for.
type stoppedAtItsLastCheck struct {
	store.Store
	mu    sync.Mutex
	saves []string
}

func (s *stoppedAtItsLastCheck) SentFingerprints(ctx context.Context, projectID string, ids []string) (map[string]string, error) {
	got, err := s.Store.SentFingerprints(ctx, projectID, ids)
	if acct := requestMemAccount(ctx); acct != nil {
		uploadMemory.mu.Lock()
		acct.wasCut = true
		uploadMemory.mu.Unlock()
	}
	return got, err
}

func (s *stoppedAtItsLastCheck) asked(save string) {
	s.mu.Lock()
	s.saves = append(s.saves, save)
	s.mu.Unlock()
}

func (s *stoppedAtItsLastCheck) SaveReportChainRows(ctx context.Context, rows []store.ReportChainRow) error {
	s.asked("chain rows")
	return s.Store.SaveReportChainRows(ctx, rows)
}

func (s *stoppedAtItsLastCheck) SaveEventsSent(ctx context.Context, projectID string, evts []events.Event, info store.SentInfo) (map[string]bool, error) {
	s.asked("events")
	return s.Store.SaveEventsSent(ctx, projectID, evts, info)
}

func TestAnEventUploadStoppedBeforeItsFirstSaveIsAnswered429AndAsksForNoSave(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			budgetForStops(t)
			e := newRunEndEnv(t, database)
			st := &stoppedAtItsLastCheck{Store: e.h.Store}
			e.h.Store = st
			mux := http.NewServeMux()
			mux.HandleFunc("POST /events", e.h.HandleIngestEvents)
			srv := httptest.NewServer(signedInChain(e.project, mux))
			defer srv.Close()

			a := <-sendHeld(http.MethodPost, srv.URL+"/events", chainedUpload(e.run))
			if a.code != http.StatusTooManyRequests || a.retry == "" {
				t.Errorf("the stopped upload was answered %d (Retry-After %q), want 429 with Retry-After: %s", a.code, a.retry, a.body)
			}
			st.mu.Lock()
			asked := append([]string(nil), st.saves...)
			st.mu.Unlock()
			if len(asked) != 0 {
				t.Errorf("the stopped upload asked the store to save %v, want no save asked for", asked)
			}
			if rows, evts := e.savedOfUpload(); rows != 0 || evts != 0 {
				t.Errorf("the stopped upload left %d chain row(s) and %d event(s) saved, want nothing", rows, evts)
			}
		})
	}
}

// Any route, not only the upload: the store tells the request's account
// before the first save, so a handler that saves, is slow, and saves
// again is not stopped in between. The handler here is the shape of
// every such route: it answers 500 when its second step fails.
func TestNoRequestIsStoppedOnceItHasBegunSaving(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			budgetForStops(t)
			e := newRunEndEnv(t, database)
			point := newHoldPoint()
			srv := httptest.NewServer(signedInChain(e.project, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if err := e.base.UpdateProjectName(r.Context(), e.project, "first save"); err != nil {
					writeError(w, http.StatusInternalServerError, "first save: "+err.Error())
					return
				}
				point.wait(r.Context())
				if err := e.base.UpdateProjectName(r.Context(), e.project, "second save"); err != nil {
					writeError(w, http.StatusInternalServerError, "second save: "+err.Error())
					return
				}
				w.WriteHeader(http.StatusOK)
			})))
			defer srv.Close()

			answer := sendHeld(http.MethodPost, srv.URL, strings.Repeat("x", 16<<10))
			point.awaitHeld(t, answer)
			turn := stopWhatMayBeStopped(t)
			close(point.release)
			a := <-answer
			p, err := e.base.GetProject(context.Background(), e.project)
			if err != nil {
				t.Fatal(err)
			}
			if a.code != http.StatusOK || p.Name != "second save" {
				t.Errorf("a request held between two saves was answered %d (Retry-After %q) with %q saved, want 200 with the second save made: %s",
					a.code, a.retry, p.Name, a.body)
			}
			if ok := <-turn; !ok {
				t.Error("the request checked alone never got its turn after the request ended")
			}
		})
	}
}

// A cut has two steps: the request is marked as cut off, then its
// context is ended. A save that begins between the two is refused by
// the account itself, which also ends the request's work.
func TestASaveBegunBetweenTheTwoStepsOfACutIsRefused(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			budgetForStops(t)
			e := newRunEndEnv(t, database)
			req := httptest.NewRequest(http.MethodPost, "/", nil)
			req = req.WithContext(withProjectID(req.Context(), e.project))
			acct, _, held, done := memAccountFor(httptest.NewRecorder(), req)
			defer done()
			uploadMemory.mu.Lock()
			acct.wasCut = true
			uploadMemory.mu.Unlock()
			if err := held.Context().Err(); err != nil {
				t.Fatalf("the request's context ended early: %v", err)
			}
			err := e.base.UpdateProjectName(held.Context(), e.project, "saved after the mark")
			if !errors.Is(err, errCutBeforeSaving) || !errors.Is(err, context.Canceled) {
				t.Errorf("the save returned %v, want it refused as cut off before saving", err)
			}
			if cause := context.Cause(held.Context()); !errors.Is(cause, errMemoryCutOff) {
				t.Errorf("the request's work ended with %v, want it ended as cut off", cause)
			}
			if p, err := e.base.GetProject(context.Background(), e.project); err != nil || p.Name != "end" {
				t.Errorf("the project is named %q (error %v), want its name unchanged", p.Name, err)
			}
		})
	}
}

// The account's side of the rule, without a server: of two requests
// holding memory, the one that has saved is passed over by a cut and
// the one that has not is cut off.
func TestACutPassesOverARequestThatHasSaved(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			budgetForStops(t)
			e := newRunEndEnv(t, database)
			open := func() (*memAccount, context.Context) {
				req := httptest.NewRequest(http.MethodPost, "/", nil)
				req = req.WithContext(withProjectID(req.Context(), e.project))
				acct, _, held, done := memAccountFor(httptest.NewRecorder(), req)
				t.Cleanup(done)
				if !acct.take(1 << 10) {
					t.Fatal("could not hold memory")
				}
				return acct, held.Context()
			}
			saved, savedCtx := open()
			reading, readingCtx := open()
			if err := e.base.UpdateProjectName(savedCtx, e.project, "saved"); err != nil {
				t.Fatal(err)
			}
			if _, err := e.base.GetProject(readingCtx, e.project); err != nil {
				t.Fatal(err)
			}
			uploadMemory.cutStalled(newMemAccount("proj_checked_alone"))
			if saved.cutOff() || savedCtx.Err() != nil {
				t.Errorf("a request that had saved was cut off (context: %v)", context.Cause(savedCtx))
			}
			if !reading.cutOff() || !errors.Is(context.Cause(readingCtx), errMemoryCutOff) {
				t.Errorf("a request that had only read was not cut off (context: %v)", context.Cause(readingCtx))
			}
			if err := e.base.UpdateProjectName(savedCtx, e.project, "saved again"); err != nil {
				t.Errorf("a later save of the request that had saved: %v", err)
			}
		})
	}
}
