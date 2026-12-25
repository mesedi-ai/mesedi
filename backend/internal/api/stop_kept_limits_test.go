package api

// The limits around a kept stop (stop_kept.go): how often a stream
// reads its run and how many reads run at once, what the reads of many
// idle streams cost, the reason's cleaning and its length limit, and
// what is and is not saved.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// The numbers the README states: a stream reads its run every 5
// seconds, at most 8 such reads run at once in one process, and a
// reason is kept up to 1,000 characters.
func TestTheKeptStopsLimitsAreTheOnesTheReadmeStates(t *testing.T) {
	if haltStopCheckEvery != 5*time.Second {
		t.Fatalf("a stream reads its run every %v, want 5s", haltStopCheckEvery)
	}
	if haltStopCheckSlots != 8 {
		t.Fatalf("%d reads may run at once, want 8", haltStopCheckSlots)
	}
	if stopReasonMaxChars != 1000 {
		t.Fatalf("a reason is kept up to %d characters, want 1000", stopReasonMaxChars)
	}
	if haltStopReadTimeout != 5*time.Second {
		t.Fatalf("a read is given up after %v, want 5s", haltStopReadTimeout)
	}
}

// One read of a run's kept stop is given up after 5 seconds: the store
// is called with that time limit, and a read the store never answers
// ends with the limit's error and frees its slot.
func TestAReadOfAKeptStopIsGivenUpAfterItsTimeLimit(t *testing.T) {
	e := newStopEnv(t, "sqlite")
	counting := &stopCountStore{Store: e.a.st}
	h := &Handlers{Logger: quietLogger(), Store: counting, HaltSubs: NewHaltSubscribers()}
	if _, err := h.readKeptStop(context.Background(), e.project, e.run); err != nil {
		t.Fatal(err)
	}
	counting.mu.Lock()
	limit := counting.lastLimit
	counting.mu.Unlock()
	if limit <= haltStopReadTimeout-time.Second || limit > haltStopReadTimeout {
		t.Fatalf("the store was given %v for the read, want %v", limit, haltStopReadTimeout)
	}

	// A read the store never answers ends when its context does, and
	// its slot is free again for the next read.
	counting.set(func(s *stopCountStore) { s.hold = make(chan struct{}) })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := h.readKeptStop(ctx, e.project, e.run); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a read the store never answered ended with %v, want the time limit's error", err)
	}
	if held := len(h.HaltSubs.checkSlots); held != 0 {
		t.Fatalf("%d slots are still taken after the read was given up", held)
	}
}

// A stop sent with no reason carries the server's own, and a stop that
// the store could not save is answered 500, saying it was not sent: the
// listener open on that process is handed nothing.
func TestAStopWithNoReasonCarriesOneAndAStopNotSavedIsNotSent(t *testing.T) {
	e := newStopEnv(t, "sqlite")
	code, body := e.send(e.a, e.project, http.MethodPost, "/executions/"+e.run+"/halt", "")
	if code != http.StatusAccepted || body["reason"] != "halt requested via API" {
		t.Fatalf("a stop with no reason: %d %v", code, body)
	}
	if rec, _ := e.stopOnRecord(e.a, e.run); rec["reason"] != "halt requested via API" {
		t.Fatalf("the run's record: %v", rec)
	}

	failing := &stopCountStore{Store: e.a.st, failSaves: true}
	h := &Handlers{Logger: quietLogger(), Store: failing, HaltSubs: NewHaltSubscribers()}
	sub := &haltSubscriber{ch: make(chan string, 1)}
	defer h.HaltSubs.register(e.project, e.run, sub)()
	req := httptest.NewRequest(http.MethodPost, "/executions/"+e.run+"/halt", strings.NewReader(`{"reason":"second"}`))
	req.SetPathValue("id", e.run)
	rec := httptest.NewRecorder()
	h.HandleTriggerHalt(rec, req.WithContext(withProjectID(req.Context(), e.project)))
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "the stop could not be saved, so it was not sent") {
		t.Fatalf("a stop the store could not save was answered %d %s", rec.Code, rec.Body.String())
	}
	select {
	case reason := <-sub.ch:
		t.Fatalf("the open listener was handed %q though the stop was not saved", reason)
	default:
	}
	if rec, _ := e.stopOnRecord(e.a, e.run); rec["reason"] != "halt requested via API" {
		t.Fatalf("the run's record after the failed save: %v", rec)
	}
}

// A reason within the limit is kept whole; a longer one is cut to its
// first 1,000 characters, never inside a character.
func TestCutStopReasonKeepsTheFirstThousandCharacters(t *testing.T) {
	for _, reason := range []string{"", "stop", strings.Repeat("a", 1000), strings.Repeat("é", 1000)} {
		if got := cutStopReason(reason); got != reason {
			t.Errorf("a reason of %d characters was changed to one of %d", utf8.RuneCountInString(reason), utf8.RuneCountInString(got))
		}
	}
	if got := cutStopReason(strings.Repeat("a", 1001)); got != strings.Repeat("a", 1000) {
		t.Errorf("a reason of 1001 characters was cut to %d", len(got))
	}
	long := strings.Repeat("é", 999) + "日本語" + strings.Repeat("z", 5000)
	got := cutStopReason(long)
	if want := strings.Repeat("é", 999) + "日"; got != want || !utf8.ValidString(got) {
		t.Errorf("a long reason of characters of several bytes was cut to %d characters (valid text: %v), want its first 1000", utf8.RuneCountInString(got), utf8.ValidString(got))
	}
}

// What the run's record says of each state a stop can be in.
func TestRunStopViewOfSaysWaitingDeliveredOrNeither(t *testing.T) {
	asked, sent := time.Now().UTC().Add(-time.Minute), time.Now().UTC()
	if v := runStopViewOf(store.RunStop{}); v != nil {
		t.Fatalf("a run no stop was asked of has the view %+v", v)
	}
	if v := runStopViewOf(store.RunStop{Ended: true}); v != nil {
		t.Fatalf("an ended run no stop was asked of has the view %+v", v)
	}
	waiting := runStopViewOf(store.RunStop{RequestedAt: asked, Reason: "r"})
	if waiting == nil || !waiting.Waiting || waiting.Delivered || waiting.DeliveredAt != nil || !waiting.RequestedAt.Equal(asked) || waiting.Reason != "r" {
		t.Fatalf("a kept stop no listener has taken: %+v", waiting)
	}
	delivered := runStopViewOf(store.RunStop{RequestedAt: asked, DeliveredAt: sent})
	if delivered.Waiting || !delivered.Delivered || delivered.DeliveredAt == nil || !delivered.DeliveredAt.Equal(sent) {
		t.Fatalf("a delivered stop on a going run: %+v", delivered)
	}
	never := runStopViewOf(store.RunStop{RequestedAt: asked, Ended: true})
	if never.Waiting || never.Delivered || never.DeliveredAt != nil {
		t.Fatalf("a stop on a run that ended before any listener took it: %+v", never)
	}
}

// The reason is cleaned of secrets before it is saved, sent or
// answered, and only then cut: a secret that the limit would have cut
// in half is removed whole.
func TestAStopsReasonIsCleanedBeforeItIsSavedAndThenCut(t *testing.T) {
	h, st, projectID := recordsFixture(t)
	ctx := context.Background()
	if err := st.CreateExecution(ctx, &events.Execution{ExecutionID: "exec_stop_clean", ProjectID: projectID,
		Status: events.StatusStarted, StartedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	stop := func(reason string) map[string]any {
		t.Helper()
		r := newJSONRequest(t, http.MethodPost, "/executions/exec_stop_clean/halt", projectID, "", map[string]any{"reason": reason})
		r.SetPathValue("id", "exec_stop_clean")
		w := httptest.NewRecorder()
		h.HandleTriggerHalt(w, r)
		if w.Code != http.StatusAccepted {
			t.Fatalf("the stop: %d %s", w.Code, w.Body.String())
		}
		return stopAnswerBody(t, w)
	}
	kept := func() string {
		t.Helper()
		state, err := st.GetRunStop(ctx, "exec_stop_clean", projectID)
		if err != nil {
			t.Fatal(err)
		}
		return state.Reason
	}

	answer := stop("stop, key " + token7())
	if saved := kept(); strings.Contains(saved, token7()) || !strings.Contains(saved, "[REDACTED:") || answer["reason"] != saved {
		t.Fatalf("the saved reason is %q and the answer's %q, want the key removed from both", saved, answer["reason"])
	}

	// The key begins 10 characters before the limit: cut first, its
	// first 10 characters would be saved and no rule would know them.
	answer = stop(strings.Repeat("a", 989) + " " + token7() + strings.Repeat(" b", 3000))
	saved := kept()
	if strings.Contains(saved, token7()[:10]) || utf8.RuneCountInString(saved) != 1000 || answer["reason"] != saved {
		t.Fatalf("a long reason with a key at the limit was saved as %d characters ending %q", utf8.RuneCountInString(saved), saved[len(saved)-40:])
	}

	// The listener that connects is sent the reason as it was saved.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/executions/exec_stop_clean/halt-stream", nil)
	req.SetPathValue("id", "exec_stop_clean")
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.HandleHaltStream(rec, req.WithContext(withProjectID(req.Context(), projectID)))
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the stream did not end with the kept stop")
	}
	if body := rec.Body.String(); strings.Contains(body, token7()[:10]) || !strings.Contains(body, "event: halt") ||
		!strings.Contains(body, `"`+saved[:989]) {
		t.Fatalf("the stream sent %q", body)
	}
}

// stopAnswerBody decodes a recorded JSON answer.
func stopAnswerBody(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	out := map[string]any{}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("the answer is not JSON: %v: %s", err, w.Body.String())
	}
	return out
}

// stopCountStore counts and can hold or fail the reads and saves the
// stop streams make.
type stopCountStore struct {
	store.Store

	mu sync.Mutex
	// reads counts GetRunStop calls; atOnce is how many are running
	// now, and mostAtOnce the most there ever were.
	reads, atOnce, mostAtOnce int
	// readTime is the time spent in those reads, added up.
	readTime time.Duration
	// marks counts MarkRunStopDelivered calls.
	marks int
	// hold, when set, makes every read wait until it is closed or the
	// read's context ends.
	hold chan struct{}
	// failReads makes every read fail.
	failReads bool
	// lastLimit is the time the latest read was given, zero for none.
	lastLimit time.Duration
	// failSaves makes every KeepRunStop fail.
	failSaves bool
}

func (s *stopCountStore) KeepRunStop(ctx context.Context, executionID, projectID, reason string, at time.Time) (store.RunStop, bool, error) {
	s.mu.Lock()
	fail := s.failSaves
	s.mu.Unlock()
	if fail {
		return store.RunStop{}, false, errStopCountStore
	}
	return s.Store.KeepRunStop(ctx, executionID, projectID, reason, at)
}

var errStopCountStore = errors.New("the test's store failed this call")

func (s *stopCountStore) GetRunStop(ctx context.Context, executionID, projectID string) (store.RunStop, error) {
	s.mu.Lock()
	s.lastLimit = 0
	if deadline, has := ctx.Deadline(); has {
		s.lastLimit = time.Until(deadline)
	}
	s.reads++
	s.atOnce++
	if s.atOnce > s.mostAtOnce {
		s.mostAtOnce = s.atOnce
	}
	hold, fail := s.hold, s.failReads
	s.mu.Unlock()
	began := time.Now()
	defer func() {
		s.mu.Lock()
		s.atOnce--
		s.readTime += time.Since(began)
		s.mu.Unlock()
	}()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return store.RunStop{}, ctx.Err()
		}
	}
	if fail {
		return store.RunStop{}, errStopCountStore
	}
	return s.Store.GetRunStop(ctx, executionID, projectID)
}

func (s *stopCountStore) MarkRunStopDelivered(ctx context.Context, executionID, projectID string, at time.Time) (bool, error) {
	s.mu.Lock()
	s.marks++
	s.mu.Unlock()
	return s.Store.MarkRunStopDelivered(ctx, executionID, projectID, at)
}

func (s *stopCountStore) set(f func(s *stopCountStore)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

func (s *stopCountStore) counts() (reads, atOnce, mostAtOnce, marks int, readTime time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads, s.atOnce, s.mostAtOnce, s.marks, s.readTime
}

// stopTestWait waits for what to become true.
func stopTestWait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("waited 20 s for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// idleStream is one stop stream served straight from the handler, with
// no socket, until its context ends.
type idleStream struct {
	rec    *httptest.ResponseRecorder
	done   chan struct{}
	cancel context.CancelFunc
}

func serveIdleStream(h *Handlers, project, run string) *idleStream {
	ctx, cancel := context.WithCancel(withProjectID(context.Background(), project))
	s := &idleStream{rec: httptest.NewRecorder(), done: make(chan struct{}), cancel: cancel}
	req := httptest.NewRequest(http.MethodGet, "/executions/"+run+"/halt-stream", nil).WithContext(ctx)
	req.SetPathValue("id", run)
	go func() {
		defer close(s.done)
		h.HandleHaltStream(s.rec, req)
	}()
	return s
}

// leave ends the stream as a client that leaves does, and returns what
// the stream had sent.
func (s *idleStream) leave(t *testing.T) string {
	t.Helper()
	s.cancel()
	select {
	case <-s.done:
	case <-time.After(20 * time.Second):
		t.Fatal("the stream did not end when its caller left")
	}
	return s.rec.Body.String()
}

// One process makes at most 8 reads of kept stops at once, however many
// streams are open: with every read held, 60 streams have 8 reads
// running and 52 waiting their turn, and all 60 read once the reads are
// let go.
func TestAProcessReadsKeptStopsEightAtATimeAtMost(t *testing.T) {
	e := newStopEnv(t, "sqlite")
	counting := &stopCountStore{Store: e.a.st, hold: make(chan struct{})}
	h := &Handlers{Logger: quietLogger(), Store: counting, HaltSubs: NewHaltSubscribers(), HaltStopCheckEvery: time.Hour}
	streams := make([]*idleStream, 60)
	for i := range streams {
		streams[i] = serveIdleStream(h, e.project, e.run)
	}
	stopTestWait(t, "8 reads to be running", func() bool { _, atOnce, _, _, _ := counting.counts(); return atOnce == haltStopCheckSlots })
	// Every stream has started; a ninth read would have begun by now.
	time.Sleep(100 * time.Millisecond)
	if reads, atOnce, most, _, _ := counting.counts(); atOnce != haltStopCheckSlots || most != haltStopCheckSlots || reads != haltStopCheckSlots {
		t.Fatalf("with every read held: %d began, %d running, %d at most; want 8 of each", reads, atOnce, most)
	}
	close(counting.hold)
	stopTestWait(t, "all 60 streams to have read", func() bool { reads, _, _, _, _ := counting.counts(); return reads == len(streams) })
	for _, s := range streams {
		if sent := s.leave(t); sent != ": subscribed execution="+e.run+"\n\n" {
			t.Fatalf("an idle stream sent %q, want its first line alone", sent)
		}
	}
	if _, _, most, _, _ := counting.counts(); most != haltStopCheckSlots {
		t.Fatalf("%d reads ran at once, want 8 at most", most)
	}
}

// An open stream reads its run when it opens and again at each
// interval, no sooner: its fifth read comes no earlier than four
// intervals after it opened.
func TestAStreamReadsItsRunAgainAtEachInterval(t *testing.T) {
	const every = 50 * time.Millisecond
	e := newStopEnv(t, "sqlite")
	counting := &stopCountStore{Store: e.a.st}
	h := &Handlers{Logger: quietLogger(), Store: counting, HaltSubs: NewHaltSubscribers(), HaltStopCheckEvery: every}
	began := time.Now()
	s := serveIdleStream(h, e.project, e.run)
	stopTestWait(t, "a first read", func() bool { reads, _, _, _, _ := counting.counts(); return reads >= 1 })
	first := time.Since(began)
	stopTestWait(t, "a fifth read", func() bool { reads, _, _, _, _ := counting.counts(); return reads >= 5 })
	// The clock was read before the stream opened, so four intervals
	// have passed by the fifth read whatever the machine's speed.
	if fifth := time.Since(began); fifth < 4*every {
		t.Fatalf("the fifth read came %v after the stream opened, sooner than four intervals of %v", fifth, every)
	}
	if first >= 4*every {
		t.Logf("the first read came %v after the stream opened (a slow machine)", first)
	}
	s.leave(t)
	reads, _, _, _, _ := counting.counts()
	time.Sleep(3 * every)
	if after, _, _, _, _ := counting.counts(); after != reads {
		t.Fatalf("a stream that had ended read its run %d more times", after-reads)
	}
}

// 1,000 idle streams open on one process: each reads its own run as it
// opens and at its interval, no faster, never more than 8 reads at
// once, and sends nothing but its first line and its keepalives. The
// test logs what the reads cost. It runs until every stream has read
// twice, with a read every 500 ms; with
// MESEDI_STOP_STREAM_MEASURE_SECONDS set it runs that long at the
// server's own 5 second interval, and also requires every read that
// interval allows, which is how the figures in stop_kept.go and the
// README were measured.
func TestAThousandIdleStreamsReadTheirRunsWithinTheSlots(t *testing.T) {
	const streams = 1000
	every, runFor := 500*time.Millisecond, time.Duration(0)
	if raw := os.Getenv("MESEDI_STOP_STREAM_MEASURE_SECONDS"); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds < 10 {
			t.Fatalf("MESEDI_STOP_STREAM_MEASURE_SECONDS is %q, want a number of seconds, 10 or more", raw)
		}
		every, runFor = 0, time.Duration(seconds)*time.Second
	}
	for _, database := range stopDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newStopEnv(t, database)
			for i := 0; i < streams; i++ {
				e.addRun(e.a.st, fmt.Sprintf("%s_%d", e.run, i), events.StatusStarted)
			}
			counting := &stopCountStore{Store: e.a.st}
			h := &Handlers{Logger: quietLogger(), Store: counting, HaltSubs: NewHaltSubscribers(), HaltStopCheckEvery: every}
			interval := every
			if interval == 0 {
				interval = haltStopCheckEvery
			}

			cpuBefore := processCPUSeconds()
			began := time.Now()
			open := make([]*idleStream, streams)
			for i := range open {
				open[i] = serveIdleStream(h, e.project, fmt.Sprintf("%s_%d", e.run, i))
			}
			if runFor > 0 {
				time.Sleep(runFor)
			} else {
				stopTestWait(t, "every stream to have read twice", func() bool {
					reads, _, _, _, _ := counting.counts()
					return reads >= 2*streams
				})
			}
			reads, _, most, marks, readTime := counting.counts()
			lasted := time.Since(began)
			cpu := processCPUSeconds() - cpuBefore
			for i, s := range open {
				sent := s.leave(t)
				if !strings.HasPrefix(sent, ": subscribed execution=") || strings.Contains(sent, "event:") {
					t.Fatalf("idle stream %d sent %q, want its first line and keepalives alone", i, sent)
				}
			}

			// Each stream reads as it opens and once more each interval:
			// never more than that, and, when the test ran for a set
			// time, every one of them.
			fewest := streams * int(runFor/interval)
			most1 := streams * (int(lasted/interval) + 2)
			if reads < fewest || reads > most1 {
				t.Errorf("%d streams open for %v made %d reads, want between %d and %d at one read each %v", streams, lasted, reads, fewest, most1, interval)
			}
			if most > haltStopCheckSlots {
				t.Errorf("%d reads ran at once, want %d at most", most, haltStopCheckSlots)
			}
			if marks != 0 {
				t.Errorf("idle streams recorded %d deliveries", marks)
			}
			t.Logf("%s: %d idle streams, a read each %v, for %v: %d reads (%.0f a second), %v a read on average, %d at once at most, %.3f s of processor time in this process (%.1f%% of one processor)",
				database, streams, interval, lasted.Round(time.Millisecond), reads, float64(reads)/lasted.Seconds(),
				(readTime / time.Duration(max(reads, 1))).Round(time.Microsecond), most, cpu, 100*cpu/lasted.Seconds())
		})
	}
}

// processCPUSeconds is the processor time this process has used, as the
// Go runtime counts it.
func processCPUSeconds() float64 {
	sample := []metrics.Sample{{Name: "/cpu/classes/user:cpu-seconds"}}
	metrics.Read(sample)
	if sample[0].Value.Kind() != metrics.KindFloat64 {
		return 0
	}
	return sample[0].Value.Float64()
}

// A stream reads its run again at each interval, and a read that fails
// is logged once for the stream, not at every check. The stream stays
// open, and sends the stop once its reads work again.
func TestAStreamWhoseReadsFailSaysSoOnceAndKeepsReading(t *testing.T) {
	e := newStopEnv(t, "sqlite")
	counting := &stopCountStore{Store: e.a.st, failReads: true}
	logs := &lockedLog{}
	h := &Handlers{Logger: slog.New(slog.NewTextHandler(logs, nil)), Store: counting, HaltSubs: NewHaltSubscribers(), HaltStopCheckEvery: 10 * time.Millisecond}
	if _, kept, err := e.a.st.KeepRunStop(context.Background(), e.run, e.project, "stop", time.Now().UTC()); err != nil || !kept {
		t.Fatalf("the stop: kept %v %v", kept, err)
	}
	s := serveIdleStream(h, e.project, e.run)
	stopTestWait(t, "five failed reads", func() bool { reads, _, _, _, _ := counting.counts(); return reads >= 5 })
	select {
	case <-s.done:
		t.Fatalf("the stream ended while its reads failed, having sent %q", s.rec.Body.String())
	default:
	}
	if said := strings.Count(logs.String(), "could not read its run's kept stop"); said != 1 {
		t.Fatalf("five failed reads were logged %d times, want once:\n%s", said, logs.String())
	}
	counting.set(func(s *stopCountStore) { s.failReads = false })
	select {
	case <-s.done:
	case <-time.After(20 * time.Second):
		t.Fatal("the stream did not send the kept stop once its reads worked")
	}
	if sent := s.rec.Body.String(); !strings.Contains(sent, "event: halt\ndata: {\"reason\":\"stop\"}\n\n") {
		t.Fatalf("the stream sent %q, want the kept stop", sent)
	}
}

// The first delivery of a stop is saved on the run once. A later
// connection is sent the stop again and saves nothing: its own read
// already showed the delivery recorded.
func TestOnlyAStopsFirstDeliveryIsSaved(t *testing.T) {
	e := newStopEnv(t, "sqlite")
	counting := &stopCountStore{Store: e.a.st}
	h := &Handlers{Logger: quietLogger(), Store: counting, HaltSubs: NewHaltSubscribers()}
	if _, kept, err := e.a.st.KeepRunStop(context.Background(), e.run, e.project, "stop", time.Now().UTC()); err != nil || !kept {
		t.Fatalf("the stop: kept %v %v", kept, err)
	}
	for connection := 1; connection <= 3; connection++ {
		s := serveIdleStream(h, e.project, e.run)
		select {
		case <-s.done:
		case <-time.After(20 * time.Second):
			t.Fatalf("connection %d was not sent the kept stop", connection)
		}
		if sent := s.rec.Body.String(); !strings.Contains(sent, "event: halt") {
			t.Fatalf("connection %d was sent %q", connection, sent)
		}
		if _, _, _, marks, _ := counting.counts(); marks != 1 {
			t.Fatalf("after connection %d the delivery had been saved %d times, want once", connection, marks)
		}
	}
	if state, err := e.a.st.GetRunStop(context.Background(), e.run, e.project); err != nil || state.DeliveredAt.IsZero() {
		t.Fatalf("the run's row after three deliveries: %+v %v", state, err)
	}
}

// The frame a stream ends with: a stop that reached the connection is
// recorded on the run as delivered, whichever way the stream came to
// send it, and the notice of the lifetime cap records nothing.
func TestSendLastFrameRecordsAStopsDeliveryAndNothingForAPlannedEnd(t *testing.T) {
	e := newStopEnv(t, "sqlite")
	ctx := context.Background()
	if _, kept, err := e.a.st.KeepRunStop(ctx, e.run, e.project, "stop", time.Now().UTC()); err != nil || !kept {
		t.Fatalf("the stop: kept %v %v", kept, err)
	}
	send := func(frame string) string {
		req := httptest.NewRequest(http.MethodGet, "/executions/"+e.run+"/halt-stream", nil)
		req.SetPathValue("id", e.run)
		rec := httptest.NewRecorder()
		e.a.h.sendLastFrame(rec, req.WithContext(withProjectID(req.Context(), e.project)), frame, &haltSubscriber{ch: make(chan string, 1)})
		return rec.Body.String()
	}
	if sent := send(haltStreamEndFrame); sent != haltStreamEndFrame {
		t.Fatalf("the planned end was sent as %q", sent)
	}
	if state, err := e.a.st.GetRunStop(ctx, e.run, e.project); err != nil || !state.DeliveredAt.IsZero() {
		t.Fatalf("a planned end was recorded as a delivery: %+v %v", state, err)
	}
	if sent := send(haltFrame("stop")); sent != "event: halt\ndata: {\"reason\":\"stop\"}\n\n" {
		t.Fatalf("the stop was sent as %q", sent)
	}
	if state, err := e.a.st.GetRunStop(ctx, e.run, e.project); err != nil || state.DeliveredAt.IsZero() {
		t.Fatalf("the stop that was sent is not recorded as delivered: %+v %v", state, err)
	}
}

// A stop is saved before it is sent: when the save is refused, as it is
// for a request stopped by the memory limit, the listener open on this
// process is handed nothing and the run holds no stop.
func TestAStopThatCouldNotBeSavedIsNotSent(t *testing.T) {
	e := newStopEnv(t, "sqlite")
	sub := &haltSubscriber{ch: make(chan string, 1)}
	defer e.a.h.HaltSubs.register(e.project, e.run, sub)()
	refused := store.BeforeSaving(context.Background(), func() error { return errors.New("stopped before saving") })
	out, err := keepAndSendStop(refused, e.a.st, e.a.h.HaltSubs, e.project, e.run, "stop")
	if err == nil || out.Kept || out.Notified != 0 {
		t.Fatalf("a stop whose save was refused: %+v %v, want an error and nothing sent", out, err)
	}
	select {
	case reason := <-sub.ch:
		t.Fatalf("the open listener was handed %q though the stop was not saved", reason)
	default:
	}
	if state, err := e.a.st.GetRunStop(context.Background(), e.run, e.project); err != nil || !state.RequestedAt.IsZero() {
		t.Fatalf("the run's row after the refused save: %+v %v", state, err)
	}

	// Saved, it is handed to the listener and reported so.
	out, err = keepAndSendStop(context.Background(), e.a.st, e.a.h.HaltSubs, e.project, e.run, "stop")
	if err != nil || !out.Kept || out.Notified != 1 || out.Stop.RequestedAt.IsZero() {
		t.Fatalf("a stop with an open listener: %+v %v", out, err)
	}
	if reason := <-sub.ch; reason != "stop" {
		t.Fatalf("the open listener was handed %q", reason)
	}
	// A run that has ended: nothing saved, nothing sent, no error.
	e.endRun(e.a, "completed")
	out, err = keepAndSendStop(context.Background(), e.a.st, e.a.h.HaltSubs, e.project, e.run, "late")
	if err != nil || out.Kept || out.Notified != 0 || !out.Stop.Ended {
		t.Fatalf("a stop for an ended run with a listener still registered: %+v %v", out, err)
	}
	if _, err := keepAndSendStop(context.Background(), e.a.st, e.a.h.HaltSubs, e.project, e.run+"_never", "stop"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a stop for a run the project does not have: %v, want ErrNotFound", err)
	}
}
