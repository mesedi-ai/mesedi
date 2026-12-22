package api

// The alone turn under load (owner decisions of 21 December 2026,
// "Pause briefly, check alone" and "Cut stalled work after 5 s"): two
// large charges never hold each other up, every turn is followed by a
// pause, a turn ends when its memory is given back, a charge above its
// project's share gets a turn, work in progress goes on while new work
// waits, one project does not take two turns in a row while another
// asks, signed-out requests hold at most an eighth of the budget, and
// stalled work is cut off so the turn can start.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// resetTurns clears what one test's alone turns leave behind.
func resetTurns(t *testing.T) {
	t.Helper()
	clear := func() {
		uploadMemory.mu.Lock()
		uploadMemory.nextAlone = time.Time{}
		uploadMemory.lastAlone = ""
		uploadMemory.aloneAsked = make(map[string]time.Time)
		uploadMemory.asked = make(map[string]time.Time)
		uploadMemory.mu.Unlock()
	}
	clear()
	t.Cleanup(clear)
}

func turnHolder() *memAccount {
	uploadMemory.mu.Lock()
	defer uploadMemory.mu.Unlock()
	return uploadMemory.turn
}

func waitForTurn(t *testing.T, a *memAccount) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for turnHolder() != a {
		if time.Now().After(deadline) {
			t.Fatal("the large charge never took the alone turn")
		}
		time.Sleep(time.Millisecond)
	}
}

// A background job's large charge, when the job already holds memory,
// does not wait for a turn another holds: it cannot be cut off, and
// waiting it would hold memory that turn waits for. It is refused at
// once, and the turn it would have blocked runs.
func TestTwoLargeChargesDoNotHoldEachOtherUp(t *testing.T) {
	withUploadMemory(t, 1)
	withMemoryWaits(t, 2*time.Second)
	resetTurns(t)
	holder := newMemAccount("proj_a")
	if !holder.take(100 << 10) {
		t.Fatal("could not hold memory")
	}
	second := newMemAccount("proj_c")
	if !second.take(10 << 10) {
		t.Fatal("could not hold memory")
	}
	first := newMemAccount("proj_b")
	defer first.close()
	got := make(chan bool, 1)
	go func() { got <- first.takeWait(context.Background(), 3<<20, aloneWait) }()
	waitForTurn(t, first)

	began := time.Now()
	if second.takeWait(context.Background(), 3<<20, aloneWait) {
		t.Fatal("a second large charge ran while the first held the turn")
	}
	if waited := time.Since(began); waited > 200*time.Millisecond {
		t.Errorf("a large charge already holding memory waited %v for the turn, want an answer at once", waited)
	}
	second.close()
	holder.close()
	if !<-got {
		t.Fatal("the first large charge never ran once the work in progress finished")
	}
}

// Every turn is followed by a pause, one given up included, so repeated
// large charges cannot keep every project refused.
func TestEveryAloneTurnIsFollowedByAPause(t *testing.T) {
	withUploadMemory(t, 1)
	withMemoryWaits(t, 150*time.Millisecond)
	resetTurns(t)
	stuck := newMemAccount("proj_a") // a background job: never cut off
	if !stuck.take(100 << 10) {
		t.Fatal("could not hold memory")
	}
	defer stuck.close()
	big := newMemAccount("proj_b")
	if big.takeWait(context.Background(), 3<<20, aloneWait) {
		t.Fatal("a large charge ran while a job held memory")
	}
	big.close()
	uploadMemory.mu.Lock()
	pauseUntil := uploadMemory.nextAlone
	uploadMemory.mu.Unlock()
	if left := time.Until(pauseUntil); left < minAloneGap-200*time.Millisecond {
		t.Fatalf("after a turn given up, the next may start in %v, want a pause of at least %v", left, minAloneGap)
	}
	again := newMemAccount("proj_b")
	done := make(chan struct{})
	go func() {
		again.takeWait(context.Background(), 3<<20, 300*time.Millisecond)
		again.close()
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	victim := newMemAccount("proj_c")
	if !victim.take(1) {
		t.Error("another project was refused during the pause after a turn")
	}
	victim.close()
	<-done
}

// A turn ends when its account gives everything back, so a job that
// goes on (the hourly fold) neither keeps other projects out nor charges
// past the budget afterwards.
func TestAnAloneTurnEndsWhenItsMemoryIsGivenBack(t *testing.T) {
	withUploadMemory(t, 1)
	withMemoryWaits(t, time.Second)
	resetTurns(t)
	job := newMemAccount("proj_a")
	defer job.close()
	if !job.takeWait(context.Background(), 3<<20, aloneWait) {
		t.Fatal("the large charge never ran alone")
	}
	job.give(3 << 20)
	if turnHolder() != nil {
		t.Error("the turn outlived the memory it was for")
	}
	other := newMemAccount("proj_b")
	defer other.close()
	if !other.take(1) {
		t.Error("another project was refused after the large charge was given back")
	}
	if job.take(500 << 20) {
		t.Error("after its turn, the job took 500 MB of a 1 MB budget")
	}
}

// A charge above its project's share, while another project asks, is
// checked alone rather than refused for ever.
func TestAChargeAboveItsShareIsCheckedAlone(t *testing.T) {
	withUploadMemory(t, 10)
	withMemoryShare(t, 50)
	withMemoryWaits(t, 2*time.Second)
	resetTurns(t)
	other := newMemAccount("proj_b")
	if !other.take(1) {
		t.Fatal("could not hold memory")
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		other.close()
	}()
	big := newMemAccount("proj_a")
	defer big.close()
	if !big.takeWait(context.Background(), 6<<20, memoryWait) {
		t.Fatal("a charge above the project's share, within the budget, was never checked")
	}
}

// While a turn drains, new work waits and work in progress goes on.
func TestNewWorkWaitsWhileATurnDrains(t *testing.T) {
	withUploadMemory(t, 1)
	withMemoryWaits(t, 2*time.Second)
	resetTurns(t)
	inProgress := newMemAccount("proj_a")
	if !inProgress.take(10 << 10) {
		t.Fatal("could not hold memory")
	}
	big := newMemAccount("proj_b")
	got := make(chan bool, 1)
	go func() { got <- big.takeWait(context.Background(), 3<<20, aloneWait) }()
	waitForTurn(t, big)
	if !inProgress.take(10 << 10) {
		t.Error("work in progress was refused while the turn drained")
	}
	newcomer := newMemAccount("proj_c")
	defer newcomer.close()
	if newcomer.take(1) {
		t.Error("new work was taken while the turn drained")
	}
	waited := make(chan bool, 1)
	go func() { waited <- newcomer.takeWait(context.Background(), 1, memoryWait) }()
	inProgress.close()
	if !<-got {
		t.Fatal("the large charge never ran")
	}
	time.Sleep(50 * time.Millisecond)
	big.close()
	if !<-waited {
		t.Error("new work that waited was refused after the turn ended")
	}
}

// A project that had the last turn waits while another project asks for
// one.
func TestAProjectDoesNotTakeTwoTurnsInARowWhileAnotherAsks(t *testing.T) {
	withUploadMemory(t, 1)
	withMemoryWaits(t, 300*time.Millisecond)
	resetTurns(t)
	first := newMemAccount("proj_a")
	if !first.takeWait(context.Background(), 3<<20, aloneWait) {
		t.Fatal("the first turn never ran")
	}
	first.close()
	uploadMemory.mu.Lock()
	uploadMemory.nextAlone = time.Time{}
	uploadMemory.aloneAsked["proj_b"] = time.Now()
	uploadMemory.mu.Unlock()
	again := newMemAccount("proj_a")
	defer again.close()
	if again.takeWait(context.Background(), 3<<20, aloneWait) {
		t.Error("a project took a second turn in a row while another asked for one")
	}
	uploadMemory.mu.Lock()
	uploadMemory.nextAlone = time.Time{}
	uploadMemory.mu.Unlock()
	other := newMemAccount("proj_b")
	defer other.close()
	if !other.takeWait(context.Background(), 3<<20, aloneWait) {
		t.Error("the project that asked never got its turn")
	}
}

// Signed-out requests together hold at most an eighth of the budget,
// whoever else asks, so they cannot fill it.
func TestSignedOutRequestsHoldAtMostAnEighth(t *testing.T) {
	withUploadMemory(t, 8)
	resetTurns(t)
	a := &memAccount{project: partySignedOut, signedOut: true}
	b := &memAccount{project: partySignedOut, signedOut: true}
	defer a.close()
	defer b.close()
	if !a.take(1 << 20) {
		t.Fatal("a signed-out request could not take an eighth of the budget")
	}
	if b.take(1) {
		t.Error("signed-out requests together took more than an eighth of the budget")
	}
	if b.takeWait(context.Background(), 2<<20, 50*time.Millisecond) {
		t.Error("a signed-out charge above an eighth of the budget was taken")
	}
	project := newMemAccount("proj_a")
	defer project.close()
	if !project.take(4 << 20) {
		t.Error("a project was refused memory signed-out requests could not take")
	}
}

// stalledUpload opens a connection, sends part of a body that declares
// more, and stops sending.
func stalledUpload(t *testing.T, addr string, sent int) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(conn, "POST /executions HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", sent*4)
	if _, err := io.WriteString(conn, strings.Repeat("x", sent)); err != nil {
		t.Fatal(err)
	}
	return conn
}

func signedInChain(projectID string, next http.Handler) http.Handler {
	limited := RequestBodyLimit(4<<20, quietLogger())(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limited.ServeHTTP(w, r.WithContext(withProjectID(r.Context(), projectID)))
	})
}

// A request that stopped sending its body is cut off 5 seconds (here
// shortened) into a turn's drain and answered 429, and the turn starts.
// With MESEDI_UPLOAD_MEMORY_WAIT_FOR_ALL=1 the turn waits for it
// instead.
func TestStalledWorkIsCutOffSoATurnCanStart(t *testing.T) {
	withUploadMemory(t, 4)
	resetTurns(t)
	srv := httptest.NewServer(signedInChain("proj_slow", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	start := uploadMemoryHeld(context.Background())
	waitHeld := func() {
		deadline := time.Now().Add(2 * time.Second)
		for uploadMemoryHeld(context.Background())-start < 200<<10 {
			if time.Now().After(deadline) {
				t.Fatal("the stalled body was never charged")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	t.Run("cut off", func(t *testing.T) {
		withMemoryWaits(t, 300*time.Millisecond)
		aloneWait = 3 * time.Second
		conn := stalledUpload(t, addr, 256<<10)
		defer conn.Close()
		waitHeld()
		big := newMemAccount("proj_big")
		began := time.Now()
		if !big.takeWait(context.Background(), 8<<20, aloneWait) {
			t.Fatal("a stalled body kept the turn from starting")
		}
		took := time.Since(began)
		big.close()
		if took > 2*time.Second {
			t.Errorf("the turn started after %v, want soon after the 300 ms cut-off", took)
		}
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("the cut-off request got no answer: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
			t.Errorf("the cut-off request was answered %d (Retry-After %q), want 429 with Retry-After",
				resp.StatusCode, resp.Header.Get("Retry-After"))
		}
	})

	t.Run("wait for all", func(t *testing.T) {
		resetTurns(t)
		withMemoryWaits(t, 200*time.Millisecond)
		aloneWait = 800 * time.Millisecond
		SetUploadMemoryWaitForAll(true)
		defer SetUploadMemoryWaitForAll(false)
		conn := stalledUpload(t, addr, 256<<10)
		defer conn.Close()
		waitHeld()
		big := newMemAccount("proj_big")
		if big.takeWait(context.Background(), 8<<20, aloneWait) {
			t.Error("with the wait-for-all setting, the turn started while a body was still being sent")
		}
		big.close()
	})
}

// Work already running when the cut comes is ended too: its context is
// cancelled, and the 499 or 5xx its handler then gives becomes 429 with
// Retry-After, so the sender tries again. A request that had succeeded,
// or that refused its own input, keeps its answer.
func TestRunningWorkIsCutOffAndToldToTryAgain(t *testing.T) {
	withUploadMemory(t, 64)
	resetTurns(t)
	withMemoryWaits(t, 300*time.Millisecond)
	aloneWait = 5 * time.Second
	ended := make(chan error, 1)
	srv := httptest.NewServer(signedInChain("proj_busy", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			ended <- context.Cause(r.Context())
			writeError(w, statusClientClosedRequest, "the request ended while it was being checked; nothing was saved")
		case <-time.After(4 * time.Second):
			ended <- nil
			w.WriteHeader(http.StatusOK)
		}
	})))
	defer srv.Close()
	answer := make(chan *http.Response, 1)
	go func() {
		resp, err := http.Post(srv.URL, "application/json", bytes.NewReader(make([]byte, 16<<10)))
		if err != nil {
			t.Errorf("the running request got no answer: %v", err)
			answer <- nil
			return
		}
		resp.Body.Close()
		answer <- resp
	}()
	deadline := time.Now().Add(2 * time.Second)
	for uploadMemoryHeld(context.Background()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the running request was never charged")
		}
		time.Sleep(5 * time.Millisecond)
	}
	big := newMemAccount("proj_big")
	began := time.Now()
	if !big.takeWait(context.Background(), 100<<20, aloneWait) {
		t.Fatal("running work kept the turn from starting")
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("the turn started after %v, want soon after the 300 ms cut-off", took)
	}
	big.close()
	if cause := <-ended; !errors.Is(cause, errMemoryCutOff) {
		t.Errorf("the running work ended with %v, want it cut off", cause)
	}
	if resp := <-answer; resp != nil && (resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "") {
		t.Errorf("the cut-off request was answered %d (Retry-After %q), want 429 with Retry-After",
			resp.StatusCode, resp.Header.Get("Retry-After"))
	}

	// Answers that stand: a success, and a refusal of the request itself.
	for _, code := range []int{http.StatusOK, http.StatusBadRequest} {
		a := newMemAccount("proj_kept")
		a.wasCut = true
		rec := httptest.NewRecorder()
		cw := &cutAnswer{ResponseWriter: rec, acct: a}
		cw.WriteHeader(code)
		if rec.Code != code {
			t.Errorf("a cut request answering %d was changed to %d", code, rec.Code)
		}
	}
}

// requestAccount is a request's account whose cut ends its context, as
// memAccountFor's does.
func requestAccount(project string) (*memAccount, context.Context) {
	ctx, cancel := context.WithCancelCause(context.Background())
	a := newMemAccount(project)
	a.cut = func() { cancel(errMemoryCutOff) }
	return a, ctx
}

// A request that holds memory may need a turn alone more than once, as
// an export of several large runs does: it waits out the pause after its
// own turn and gets the next, rather than being refused every time.
func TestARequestHoldingMemoryGetsItsNextTurnAfterThePause(t *testing.T) {
	withUploadMemory(t, 1)
	withMemoryWaits(t, 300*time.Millisecond)
	aloneWait = 5 * time.Second
	resetTurns(t)
	export, ctx := requestAccount("proj_export")
	defer export.close()
	if !export.take(10 << 10) {
		t.Fatal("could not hold memory")
	}
	if !export.takeWait(ctx, 3<<20, aloneWait) {
		t.Fatal("the first large run was not checked alone")
	}
	export.give(3 << 20)
	began := time.Now()
	if !export.takeWait(ctx, 3<<20, aloneWait) {
		t.Fatalf("the second large run was refused after %v, want it checked alone after the pause", time.Since(began))
	}
	if waited := time.Since(began); waited < 1500*time.Millisecond {
		t.Errorf("the second turn began %v after the first, want the 2 s pause between them", waited)
	}
}

// Two requests that each hold memory and both need a turn alone do not
// hold each other up: the one that waits is cut off by the other's
// drain and told to try again, and the other runs.
func TestTwoRequestsHoldingMemoryDoNotHoldEachOtherUp(t *testing.T) {
	withUploadMemory(t, 1)
	withMemoryWaits(t, 300*time.Millisecond)
	aloneWait = 5 * time.Second
	resetTurns(t)
	first, ctx1 := requestAccount("proj_a")
	defer first.close()
	second, ctx2 := requestAccount("proj_b")
	if !first.take(10<<10) || !second.take(10<<10) {
		t.Fatal("could not hold memory")
	}
	secondGot := make(chan bool, 1)
	firstGot := make(chan bool, 1)
	// Each request, once answered, gives back everything it holds.
	go func() {
		ok := second.takeWait(ctx2, 3<<20, aloneWait)
		if !ok {
			second.close()
		}
		secondGot <- ok
	}()
	time.Sleep(50 * time.Millisecond)
	began := time.Now()
	go func() {
		ok := first.takeWait(ctx1, 3<<20, aloneWait)
		if !ok {
			first.close()
		}
		firstGot <- ok
	}()
	var gotFirst, gotSecond bool
	select {
	case gotFirst = <-firstGot:
		gotSecond = <-secondGot
	case <-time.After(4 * time.Second):
		t.Fatal("the two requests held each other up")
	}
	if gotFirst == gotSecond {
		t.Errorf("first %v, second %v: want exactly one checked alone and the other told to try again", gotFirst, gotSecond)
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("settled after %v, want soon after the 300 ms cut-off", took)
	}
	second.close()
}
