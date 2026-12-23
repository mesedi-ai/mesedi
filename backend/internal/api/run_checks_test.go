package api

// The checks at the end of a run do not stop with their caller
// (run_checks.go). These tests end runs through the real handler, on
// SQLite and, when MESEDI_TEST_POSTGRES_DSN is set, on Postgres: what
// the caller is answered, what a hang-up, a cut-off, a resend and a
// later run end with other content do, and whose memory the checks
// hold. The background pass that finishes interrupted checks is tested
// in run_checks_pass_test.go and run_checks_turns_test.go.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// The caller hangs up while a run end's checks are running, and its
// request ends. The checks go on without it: the crash is grouped, and
// the run is marked as checked. Before, every check after the hang-up
// failed on the request's ended context and nothing said so.
func TestARunEndFinishesItsChecksAfterItsCallerHangsUp(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newRunEndEnv(t, database)
			// The checks stay at their first read until the test lets
			// them go. That read ends early when its context ends, so
			// checks still tied to the request would fail here.
			open := e.holdChecks()
			defer open()
			// The server says when the request has ended.
			ended := make(chan struct{})
			mux := http.NewServeMux()
			mux.HandleFunc("PATCH /executions/{id}", func(w http.ResponseWriter, r *http.Request) {
				defer close(ended)
				e.h.HandleUpdateExecution(w, r)
			})
			srv := httptest.NewServer(signedInChain(e.project, mux))
			t.Cleanup(srv.Close)

			conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(conn, "PATCH /executions/%s HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
				e.run, len(crashedEnd), crashedEnd)
			e.waitEntered()
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-ended:
			case <-time.After(20 * time.Second):
				t.Fatal("the request of a caller that hung up never ended")
			}
			if got := e.state(); !got.FinishedAt.IsZero() || got.Input == "" {
				t.Fatalf("with the caller gone and the checks still running, the run should be owed its checks: %+v", got)
			}
			open()
			e.waitChecks()

			if n := e.groups(store.FailureClassCrashes); n != 1 {
				t.Errorf("%d crash groups after the caller hung up, want 1", n)
			}
			if got := e.state(); got.FinishedAt.IsZero() || got.Input != "" {
				t.Errorf("the run is not marked as checked: %+v", got)
			}
			if v := e.detail(); !v.Finished || v.FinishedAt == nil || v.Waiting || v.Stopped {
				t.Errorf("the run's detail says %+v, want finished with its time", v)
			}
		})
	}
}

// A request checked alone may stop a run end only before anything of
// it is saved: the run end is answered 429 with Retry-After, and the
// run is as it was.
func TestARunEndCutOffBeforeItsSaveAnswers429AndSavesNothing(t *testing.T) {
	unsaved := func(t *testing.T, e *runEndEnv) {
		t.Helper()
		run, err := e.base.GetExecution(context.Background(), e.run, e.project)
		if err != nil || run.Status != events.StatusStarted || run.EndedAt != nil {
			t.Errorf("the run after a cut-off run end: %+v %v, want it still started", run, err)
		}
		if got := e.state(); got.Input != "" || !got.FinishedAt.IsZero() {
			t.Errorf("checks are recorded for a run end that was cut off: %+v", got)
		}
		if checks, saves, _, _ := e.st.counts(); checks != 0 || saves != 0 {
			t.Errorf("%d saves and %d sets of checks for a run end that was cut off, want none", saves, checks)
		}
		if n := e.groups(store.FailureClassCrashes); n != 0 {
			t.Errorf("%d crash groups from a run end that was cut off", n)
		}
	}

	// Through a real server: the run end is stalled before its save
	// (its first read of the run does not come back), a larger charge
	// takes the alone turn, and the stalled run end is cut off. The
	// read comes back only after the cut, and the turn starts only
	// after the run end has gone on from there and ended.
	t.Run("by a turn alone", func(t *testing.T) {
		withUploadMemory(t, 64)
		resetTurns(t)
		withMemoryWaits(t, 300*time.Millisecond)
		aloneWait = 10 * time.Second
		e := newRunEndEnv(t, "sqlite")
		hold, held, cut := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var once sync.Once
		release := func() { once.Do(func() { close(hold) }) }
		defer release()
		e.st.set(func(s *hookStore) { s.holdGet, s.getHeld, s.getCut = hold, held, cut })
		srv := e.serve()

		body := fmt.Sprintf(`{"status":"crashed","crash_signature":"sig-end","output_summary":%q}`, strings.Repeat("a", 16<<10))
		answer := make(chan *http.Response, 1)
		go func() {
			req, _ := http.NewRequest(http.MethodPatch, srv.URL+"/executions/"+e.run, strings.NewReader(body))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("the cut-off run end got no answer: %v", err)
				answer <- nil
				return
			}
			resp.Body.Close()
			answer <- resp
		}()
		select {
		case <-held:
		case <-time.After(5 * time.Second):
			t.Fatal("the run end never reached its read of the run")
		}
		// Once the run end is cut off its read stays away a while
		// longer. The turn must not start in that while: the run end
		// still holds its memory. Then the read comes back, and the run
		// end goes on with its request already cut off.
		turn := make(chan struct{})
		var early atomic.Bool
		go func() {
			select {
			case <-cut:
			case <-turn:
				return
			}
			select {
			case <-turn:
				early.Store(true)
			case <-time.After(300 * time.Millisecond):
			}
			release()
		}()
		big := newMemAccount("proj_big")
		got := big.takeWait(context.Background(), 100<<20, aloneWait)
		close(turn)
		if !got {
			t.Fatal("the stalled run end kept the turn from starting")
		}
		select {
		case <-cut:
		default:
			t.Fatal("the turn started without the stalled run end being cut off")
		}
		if early.Load() {
			t.Fatal("the turn started before the stalled run end had gone on")
		}
		big.close()
		resp := <-answer
		if resp == nil {
			return
		}
		if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
			t.Errorf("the cut-off run end was answered %d (Retry-After %q), want 429 with Retry-After",
				resp.StatusCode, resp.Header.Get("Retry-After"))
		}
		unsaved(t, e)
	})

	// The cut can land after the run end's last read and before its
	// save, when nothing has failed yet to stop it. The run end looks
	// once more, right before it saves anything.
	t.Run("just before the save", func(t *testing.T) {
		e := newRunEndEnv(t, "sqlite")
		acct := newMemAccount(e.project)
		acct.cut = func() {}
		acct.wasCut = true
		req := httptest.NewRequest(http.MethodPatch, "/executions/"+e.run, strings.NewReader(crashedEnd))
		req.SetPathValue("id", e.run)
		req = req.WithContext(context.WithValue(withProjectID(req.Context(), e.project), ctxKeyMemAccount, acct))
		rec := httptest.NewRecorder()
		e.h.HandleUpdateExecution(&cutAnswer{ResponseWriter: rec, acct: acct}, req)
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
			t.Errorf("answered %d (Retry-After %q): %s; want 429 with Retry-After", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
		}
		unsaved(t, e)
	})
}

// Once a run end has saved its status, a request checked alone waits
// for it: the run end is not cut off, its checks finish, and its
// caller is told so. The turn alone starts when the checks have ended.
func TestARunEndPastItsSaveIsNotCutOffAndFinishesItsChecks(t *testing.T) {
	withUploadMemory(t, 64)
	resetTurns(t)
	withMemoryWaits(t, 300*time.Millisecond)
	aloneWait = 60 * time.Second
	e := newRunEndEnv(t, "sqlite")
	open := e.holdChecks()
	defer open()
	srv := e.serve()

	body := fmt.Sprintf(`{"status":"crashed","crash_signature":"sig-end","output_summary":%q}`, strings.Repeat("a", 16<<10))
	type result struct {
		code int
		body []byte
	}
	answer := make(chan result, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPatch, srv.URL+"/executions/"+e.run, strings.NewReader(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Errorf("the run end got no answer: %v", err)
			answer <- result{}
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		answer <- result{resp.StatusCode, b}
	}()
	e.waitEntered()
	turn := make(chan bool, 1)
	big := newMemAccount("proj_big")
	go func() { turn <- big.takeWait(context.Background(), 100<<20, aloneWait) }()
	// The checks are held, so the turn has nothing to wait for but
	// them. Twice the time after which a turn cuts off what stands in
	// its way, it has still not started and the caller is still
	// waiting.
	select {
	case <-turn:
		t.Fatal("the turn alone started while the run end's checks were still running")
	case got := <-answer:
		t.Fatalf("the run end was answered %d %s while its checks were still running", got.code, got.body)
	case <-time.After(600 * time.Millisecond):
	}
	open()
	select {
	case started := <-turn:
		if !started {
			t.Fatal("the turn alone never started")
		}
	case <-time.After(aloneWait + 10*time.Second):
		t.Fatal("the turn alone neither started nor gave up")
	}
	big.close()
	got := <-answer
	if got.code == 0 {
		return
	}
	if a := readEndAnswer(t, got.code, got.body); !*a.ChecksFinished {
		t.Errorf("the run end was answered %s: it was cut off after its save", got.body)
	}
	if n := e.groups(store.FailureClassCrashes); n != 1 {
		t.Errorf("%d crash groups, want 1", n)
	}
	if st := e.state(); st.FinishedAt.IsZero() {
		t.Errorf("the run is not marked as checked: %+v", st)
	}
}

// A database error inside the checks leaves the run not checked, says
// so in the answer, on the run's detail and on the detector status
// route, and the background pass then finishes the checks.
func TestAStoreErrorLeavesTheChecksUnfinishedAndThePassFinishesThem(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newRunEndEnv(t, database)
			e.st.set(func(s *hookStore) { s.failGroup = 1 })

			if e.mustEnd(crashedEnd) {
				t.Fatal("the answer says the checks finished, though the crash could not be grouped")
			}
			if n := e.groups(store.FailureClassCrashes); n != 0 {
				t.Fatalf("%d crash groups after the grouping failed", n)
			}
			if got := e.state(); !got.FinishedAt.IsZero() || got.Input == "" {
				t.Fatalf("after a failed check the run should await its checks: %+v", got)
			}
			if v := e.detail(); v.Finished || v.FinishedAt != nil || !v.Waiting || v.Stopped {
				t.Errorf("the run's detail says %+v, want not finished and waiting", v)
			}
			if s := e.status(); s.Waiting != 1 || s.Stopped != 0 {
				t.Errorf("detector status says %+v, want one run waiting", s)
			}
			if !strings.Contains(e.logs.String(), "a database call failed") {
				t.Error("nothing was logged about the failed check")
			}

			if out := e.pass(); out != runChecksDone {
				t.Fatalf("the pass ended with %d, want the run checked", out)
			}
			if n := e.groups(store.FailureClassCrashes); n != 1 {
				t.Errorf("%d crash groups after the pass, want 1", n)
			}
			if got := e.state(); got.FinishedAt.IsZero() || got.Input != "" {
				t.Errorf("after the pass the run is not marked as checked: %+v", got)
			}
			if v := e.detail(); !v.Finished || v.FinishedAt == nil || v.Waiting {
				t.Errorf("the run's detail says %+v after the pass, want finished", v)
			}
			if s := e.status(); s.Waiting != 0 || s.Stopped != 0 {
				t.Errorf("detector status says %+v after the pass, want none waiting", s)
			}
			// Nothing is left for another pass.
			if out := e.pass(); out != runChecksSkipped {
				t.Errorf("a second pass ended with %d, want nothing to do", out)
			}
		})
	}
}

// The same run end sent again while its checks run joins them: it is
// answered when they end, saves nothing again, and the checks run once.
func TestARunEndSentAgainJoinsTheChecksAlreadyRunning(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newRunEndEnv(t, database)
			open := e.holdChecks()
			defer open()

			answers := make(chan bool, 3)
			go func() { answers <- e.mustEnd(crashedEnd) }()
			e.waitEntered()
			go func() { answers <- e.mustEnd(crashedEnd) }()
			go func() { answers <- e.mustEnd(crashedEnd) }()
			// All three callers wait on the one set of checks.
			e.waitCallers(3)
			notAnswered(t, "a caller of the run end", answers)
			if checks, saves, _, _ := e.st.counts(); checks != 1 || saves != 1 {
				t.Fatalf("%d sets of checks and %d saves with three callers waiting, want 1 and 1", checks, saves)
			}
			open()
			for i := 0; i < 3; i++ {
				if !answered(t, "a caller of the run end", answers) {
					t.Error("a caller was told the checks did not finish")
				}
			}
			e.waitChecks()
			if checks, saves, most, _ := e.st.counts(); checks != 1 || saves != 1 || most != 1 {
				t.Errorf("%d sets of checks (%d at once) and %d saves for one run end sent three times, want 1, 1 and 1", checks, most, saves)
			}
			if n := e.groups(store.FailureClassCrashes); n != 1 {
				t.Errorf("%d crash groups, want 1", n)
			}

			// Sent once more after the checks ended, it is a new run
			// end, saved and checked as before.
			if !e.mustEnd(crashedEnd) {
				t.Error("the run end sent after the checks ended did not finish its own")
			}
			if checks, saves, _, _ := e.st.counts(); checks != 2 || saves != 2 {
				t.Errorf("%d sets of checks and %d saves after a later resend, want 2 and 2", checks, saves)
			}
		})
	}
}

// A run end with other content, sent while the run's checks run, is
// saved and then checked after them, never beside them, and its
// caller is answered by its own checks. The caller of the run end it
// replaced is told the truth: the run as now saved was not checked by
// the checks it waited for.
func TestARunEndWithOtherContentWaitsForTheChecksRunning(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newRunEndEnv(t, database)
			open := e.holdChecks()
			defer open()

			first, later := make(chan bool, 1), make(chan bool, 2)
			go func() { first <- e.mustEnd(crashedEnd) }()
			e.waitEntered()
			go func() { later <- e.mustEnd(otherEnd) }()
			e.waitSaves(2)
			// A third, the same as the second, joins the second's checks
			// while they wait.
			go func() { later <- e.mustEnd(otherEnd) }()
			e.waitCallers(3)
			notAnswered(t, "the caller of the first run end", first)
			notAnswered(t, "a caller of the later run end", later)
			if checks, saves, _, _ := e.st.counts(); checks != 1 || saves != 2 {
				t.Fatalf("%d sets of checks and %d saves while the first checks run, want 1 and 2", checks, saves)
			}
			open()
			if answered(t, "the caller of the replaced run end", first) {
				t.Error("the caller of the replaced run end was told the run's checks finished, though the run as now saved was not checked by them")
			}
			for i := 0; i < 2; i++ {
				if !answered(t, "a caller of the later run end", later) {
					t.Error("a caller of the later run end was told its checks did not finish")
				}
			}
			e.waitChecks()
			checks, saves, most, _ := e.st.counts()
			if checks != 2 || saves != 2 {
				t.Errorf("%d sets of checks and %d saves for two different run ends, one sent twice, want 2 and 2", checks, saves)
			}
			if most != 1 {
				t.Errorf("%d sets of checks ran on one run at once", most)
			}
			run, err := e.base.GetExecution(context.Background(), e.run, e.project)
			if err != nil || run.DurationMs != 9999 {
				t.Errorf("the run holds duration %d (%v), want the later run end's 9999", run.DurationMs, err)
			}
			if got := e.state(); got.FinishedAt.IsZero() || got.Input != "" {
				t.Errorf("the run is not marked as checked: %+v", got)
			}
		})
	}
}

// A caller is told its checks finished only when the checks of the
// content it sent ran to the end. Three run ends with three different
// contents reach one server: the first's checks are running, the
// second waits behind them, and the third takes the second's place
// while it waits. The second's content is never checked, so its caller
// is told false, and told at once, without waiting for checks that are
// not its own. The first's caller is told false too: its checks ran,
// but the run was saved again since. Only the third's caller, whose
// content is what was saved and checked last, is told true.
func TestARunEndReplacedWhileItWaitedIsToldItsChecksDidNotFinish(t *testing.T) {
	bodies := []string{
		`{"status":"crashed","crash_signature":"sig-first","crash_type":"ValueError"}`,
		`{"status":"crashed","crash_signature":"sig-second","crash_type":"ValueError"}`,
		`{"status":"crashed","crash_signature":"sig-third","crash_type":"ValueError"}`,
	}
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newRunEndEnv(t, database)
			open := e.holdChecks()
			defer open()
			answers := []chan bool{make(chan bool, 1), make(chan bool, 1), make(chan bool, 1)}
			send := func(i int) {
				go func() { answers[i] <- e.mustEnd(bodies[i]) }()
				e.waitSaves(i + 1)
			}
			send(0)
			e.waitEntered()
			send(1)
			e.waitCallers(2)
			send(2)

			// The first set of checks is still held, and the second run
			// end's caller already has its answer.
			var second bool
			select {
			case second = <-answers[1]:
				notAnswered(t, "the caller of the first run end", answers[0])
				notAnswered(t, "the caller of the third run end", answers[2])
				if checks, _, _, _ := e.st.counts(); checks != 1 {
					t.Fatalf("%d sets of checks started while the first is held, want 1", checks)
				}
			case <-time.After(20 * time.Second):
				t.Error("the caller of a run end that was replaced while it waited was not answered while the first run end's checks were held: it waits for checks that are not its own")
				open()
				second = answered(t, "the caller of the run end replaced while it waited", answers[1])
			}
			if second {
				t.Error("the caller of a run end that was replaced before its checks started was told its checks finished")
			}

			open()
			if answered(t, "the caller of the first run end", answers[0]) {
				t.Error("the caller of the first run end was told the run's checks finished, though the run was saved again since")
			}
			if !answered(t, "the caller of the third run end", answers[2]) {
				t.Error("the caller of the run end saved last was told its checks did not finish")
			}
			e.waitChecks()
			if checks, saves, most, _ := e.st.counts(); checks != 2 || saves != 3 || most != 1 {
				t.Errorf("%d sets of checks (%d at once) and %d saves for three run ends, want 2, 1 and 3", checks, most, saves)
			}
			// What was checked is what the answers say: the first and the
			// third content, never the second.
			run, err := e.base.GetExecution(context.Background(), e.run, e.project)
			if err != nil || run.CrashSignature != "sig-third" {
				t.Fatalf("the run holds crash signature %q (%v), want the third run end's", run.CrashSignature, err)
			}
			groups, err := e.base.ListFailureGroups(context.Background(), e.project, store.ListFailureGroupsOpts{Limit: 50, IncludeResolved: true})
			if err != nil {
				t.Fatal(err)
			}
			var grouped []string
			for _, g := range groups {
				grouped = append(grouped, g.Signature)
			}
			sort.Strings(grouped)
			if fmt.Sprint(grouped) != "[sig-first sig-third]" {
				t.Errorf("the crashes grouped were %v, want the first and the third run end's", grouped)
			}
			if got := e.state(); got.FinishedAt.IsZero() || got.Input != "" || got.FinishedSave == "" {
				t.Errorf("the run is not marked as checked for the save checked last: %+v", got)
			}
		})
	}
}

// "Prefer: respond-async" on a run end is answered as soon as the
// status is saved, with checks_finished false and Preference-Applied,
// and the checks run on. Without it the caller waits for the checks.
func TestPreferRespondAsyncAnswersAtOnceAndTheChecksGoOn(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newRunEndEnv(t, database)
			// The checks are held, so an answer that comes at all comes
			// before they end.
			open := e.holdChecks()
			defer open()

			rec := e.end(crashedEnd, "Prefer", "wait=10, Respond-Async")
			a := readEndAnswer(t, rec.Code, rec.Body.Bytes())
			if *a.ChecksFinished || a.Status != "crashed" {
				t.Errorf("answered %s, want checks_finished false", rec.Body.String())
			}
			if got := rec.Header().Get("Preference-Applied"); got != "respond-async" {
				t.Errorf("Preference-Applied is %q, want respond-async", got)
			}
			if got := e.state(); !got.Ended || got.Input == "" || !got.FinishedAt.IsZero() {
				t.Errorf("at the answer the status should be saved and the checks owed: %+v", got)
			}
			open()
			e.waitChecks()
			if got := e.state(); got.FinishedAt.IsZero() {
				t.Errorf("the checks did not go on after the answer: %+v", got)
			}
			if n := e.groups(store.FailureClassCrashes); n != 1 {
				t.Errorf("%d crash groups, want 1", n)
			}

			// Without the header the caller waits, as before.
			open = e.holdChecks()
			defer open()
			waited := make(chan *httptest.ResponseRecorder, 1)
			go func() { waited <- e.end(crashedEnd) }()
			e.waitCallers(1)
			select {
			case rec := <-waited:
				t.Fatalf("a caller that did not ask was answered %s while its checks were still running", rec.Body.String())
			default:
			}
			open()
			select {
			case rec = <-waited:
			case <-time.After(20 * time.Second):
				t.Fatal("a caller that waited was never answered")
			}
			if a := readEndAnswer(t, rec.Code, rec.Body.Bytes()); !*a.ChecksFinished {
				t.Errorf("a caller that waited was answered %s", rec.Body.String())
			}
			if rec.Header().Get("Preference-Applied") != "" {
				t.Error("Preference-Applied was sent to a caller that did not ask")
			}
		})
	}
}

func TestPrefersRespondAsyncReadsThePreferHeader(t *testing.T) {
	for header, want := range map[string]bool{ // max: the cases listed
		"respond-async":           true,
		"Respond-Async":           true,
		"wait=5, respond-async":   true,
		"respond-async; foo=bar":  true,
		"":                        false,
		"wait=5":                  false,
		"respond-asynchronously":  false,
		"handling=lenient, wait=": false,
	} {
		r := httptest.NewRequest(http.MethodPatch, "/executions/x", nil)
		if header != "" {
			r.Header.Set("Prefer", header)
		}
		if got := prefersRespondAsync(r); got != want {
			t.Errorf("Prefer: %q read as %v, want %v", header, got, want)
		}
	}
	two := httptest.NewRequest(http.MethodPatch, "/executions/x", nil)
	two.Header.Add("Prefer", "wait=5")
	two.Header.Add("Prefer", "respond-async")
	if !prefersRespondAsync(two) {
		t.Error("respond-async on a second Prefer line was not read")
	}
}

// The memory a run end takes for its checks goes with the checks: it
// leaves the request's account when the checks start, stays held while
// they run, though the caller was answered, and is given back when
// they end.
func TestTheChecksHoldTheirOwnMemoryUntilTheyEnd(t *testing.T) {
	withUploadMemory(t, 64)
	resetTurns(t)
	e := newRunEndEnv(t, "sqlite")
	ctx := context.Background()
	var batch []events.Event
	for i := 1; i <= 3; i++ {
		payload, _ := json.Marshal(map[string]string{"tool_name": "t", "return_value": strings.Repeat("r", 10<<10)})
		batch = append(batch, events.Event{EventID: fmt.Sprintf("%s_e%d", e.run, i), ExecutionID: e.run,
			EventType: events.EventTypeToolCall, Sequence: i, Timestamp: time.Now().UTC(), Payload: payload})
	}
	if err := e.base.SaveEvents(ctx, e.project, batch); err != nil {
		t.Fatal(err)
	}
	want, err := runReadCost(ctx, e.base, e.run, e.project, false, runEndReadFactor)
	if err != nil || want < 90<<10 {
		t.Fatalf("the run-end read costs %d (%v)", want, err)
	}
	open := e.holdChecks()
	defer open()
	start := uploadMemoryHeld(ctx)

	acct := newMemAccount(e.project)
	acct.cut = func() {}
	defer acct.close()
	req := httptest.NewRequest(http.MethodPatch, "/executions/"+e.run, strings.NewReader(crashedEnd))
	req.SetPathValue("id", e.run)
	req.Header.Set("Prefer", "respond-async")
	req = req.WithContext(context.WithValue(withProjectID(req.Context(), e.project), ctxKeyMemAccount, acct))
	rec := httptest.NewRecorder()
	e.h.HandleUpdateExecution(rec, req)
	readEndAnswer(t, rec.Code, rec.Body.Bytes())

	uploadMemory.mu.Lock()
	ofRequest := acct.held
	uploadMemory.mu.Unlock()
	if ofRequest != 0 {
		t.Errorf("the request still holds %d bytes of the run-end read after its checks started", ofRequest)
	}
	if held := uploadMemoryHeld(ctx) - start; held != want {
		t.Errorf("%d bytes held while the checks run, want the run-end read's %d", held, want)
	}
	open()
	e.waitChecks()
	if held := uploadMemoryHeld(ctx) - start; held != 0 {
		t.Errorf("%d bytes still held after the checks ended", held)
	}
}

// moveTo moves a charge between two accounts without giving it back in
// between, and an alone turn moves with the charge it was taken for.
func TestMoveToMovesAChargeAndItsAloneTurn(t *testing.T) {
	withUploadMemory(t, 4)
	resetTurns(t)
	ctx := context.Background()
	start := uploadMemoryHeld(ctx)
	from, _ := requestAccount("proj_move")
	to := newMemAccount("proj_move")
	if !from.take(1 << 10) {
		t.Fatal("the request's own memory was refused")
	}
	// Larger than the budget, so it is checked alone.
	if !from.takeWait(ctx, 8<<20, time.Second) {
		t.Fatal("the charge checked alone was refused")
	}
	if turnHolder() != from {
		t.Fatal("the charge did not take the alone turn")
	}
	from.moveTo(to, 8<<20)
	uploadMemory.mu.Lock()
	fromHeld, toHeld, fromAlone, toAlone := from.held, to.held, from.isAlone, to.isAlone
	uploadMemory.mu.Unlock()
	if fromHeld != 1<<10 || toHeld != 8<<20 {
		t.Errorf("after the move the accounts hold %d and %d, want %d and %d", fromHeld, toHeld, 1<<10, 8<<20)
	}
	if held := uploadMemoryHeld(ctx) - start; held != 1<<10+8<<20 {
		t.Errorf("%d bytes held in all after the move, want the same %d", held, 1<<10+8<<20)
	}
	if fromAlone || !toAlone || turnHolder() != to {
		t.Error("the alone turn did not move with its charge")
	}
	from.close()
	if turnHolder() != to {
		t.Error("the alone turn ended when the request ended, though its charge is still held")
	}
	to.close()
	if turnHolder() != nil {
		t.Error("the alone turn did not end when its charge was given back")
	}
	if held := uploadMemoryHeld(ctx) - start; held != 0 {
		t.Errorf("%d bytes still held", held)
	}
	// A nil account on either side moves nothing and does not panic.
	var none *memAccount
	none.moveTo(to, 1)
	to.moveTo(none, 1)
	if !none.passCut() {
		t.Error("a request with no account was treated as cut off")
	}
}
