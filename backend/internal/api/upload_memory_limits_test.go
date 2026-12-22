package api

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// The operator's ceiling caps a project's limit: a setting above it is
// refused when saved, read as the ceiling if saved before the ceiling
// was lowered, and 0 means as large as the ceiling allows (outside
// review round 8, N34).
func TestTheCeilingCapsAProjectsLimit(t *testing.T) {
	withBodyCeiling(t, 8)
	spec, _ := LookupDetectorThresholdSpec("requests", "body_limit_mb")
	for _, good := range []string{"0", "1", "8"} {
		if _, err := spec.Parse(good, ""); err != nil {
			t.Errorf("%s refused under an 8 MB ceiling: %v", good, err)
		}
	}
	for _, bad := range []string{"9", "64", "1024"} {
		_, err := spec.Parse(bad, "")
		if err == nil || !strings.Contains(err.Error(), "MESEDI_MAX_BODY_MB") {
			t.Errorf("%s under an 8 MB ceiling: err = %v, want a refusal naming the ceiling", bad, err)
		}
	}
	st, projectID := openLimitStore(t)
	ctx := context.Background()
	for value, want := range map[string]int64{"1": 1 << 20, "8": 8 << 20, "64": 8 << 20, "0": 8 << 20} {
		if err := st.SetProjectDetectorThreshold(ctx, projectID, requestBodyLimitGroup, requestBodyLimitKey, value); err != nil {
			t.Fatal(err)
		}
		if got := underCeiling(projectBodyLimitBytes(ctx, st, quietLogger(), projectID)); got != want {
			t.Errorf("setting %s under an 8 MB ceiling: limit %d, want %d", value, got, want)
		}
	}
	if got := underCeiling(64 << 20); got != 8<<20 {
		t.Errorf("64 MB under an 8 MB ceiling: %d, want the ceiling", got)
	}
	withBodyCeiling(t, 64)
	if got := underCeiling(16 << 20); got != 16<<20 {
		t.Errorf("16 MB under a 64 MB ceiling: %d", got)
	}
	if got := underCeiling(0); got != 64<<20 {
		t.Errorf("0 under a 64 MB ceiling: %d, want the ceiling", got)
	}
	withBodyCeiling(t, 0)
	if got := underCeiling(0); got != 0 {
		t.Errorf("0 with no ceiling: %d, want no limit", got)
	}
}

func TestTheOperatorSettingsParse(t *testing.T) {
	for raw, want := range map[string]int{"0": 0, "8": 8, " 64 ": 64} {
		if got, err := ParseOperatorMB(raw); err != nil || got != want {
			t.Errorf("ParseOperatorMB(%q) = %d, %v", raw, got, err)
		}
	}
	for _, bad := range []string{"-1", "x", "8.5", "1048577"} {
		if _, err := ParseOperatorMB(bad); err == nil {
			t.Errorf("ParseOperatorMB(%q) accepted", bad)
		}
	}
	for raw, want := range map[string]int{"0": 0, "4": 4, "off": -1, "OFF": -1} {
		if got, err := ParseUploadQueue(raw); err != nil || got != want {
			t.Errorf("ParseUploadQueue(%q) = %d, %v", raw, got, err)
		}
	}
	for _, bad := range []string{"-1", "x", "10001"} {
		if _, err := ParseUploadQueue(bad); err == nil {
			t.Errorf("ParseUploadQueue(%q) accepted", bad)
		}
	}
}

// withUploadQueue sets the operator's queue for one test.
func withUploadQueue(t *testing.T, n int) {
	t.Helper()
	prev := serverUploadQueue.Load()
	SetUploadQueue(n)
	t.Cleanup(func() { serverUploadQueue.Store(prev) })
}

// A project's requests with a body in progress are capped at its lanes
// plus the queue, counted before the body is read: one more, an event
// upload or a run start alike, waits for a place and then gets 429 with
// Retry-After, its body never read. Another project, and requests
// without a body, are not affected; "off" removes the cap.
func TestUploadsBeyondTheQueueAreAnsweredBusyBeforeTheBodyIsRead(t *testing.T) {
	st, projectID := openLimitStore(t)
	withUploadQueue(t, 2) // one lane by default, so 3 at once
	withMemoryWaits(t, 50*time.Millisecond)
	release := make(chan struct{})
	var entered sync.WaitGroup
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered.Done()
		<-release
		w.WriteHeader(http.StatusOK)
	})
	h := projectUploadQueue(st, quietLogger())(inner)
	send := func(project, method, path string, body *trackedBody) *httptest.ResponseRecorder {
		var b io.Reader = http.NoBody
		if body != nil {
			b = body
		}
		req := httptest.NewRequest(method, path, b)
		req = req.WithContext(withProjectID(req.Context(), project))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	entered.Add(3)
	var done sync.WaitGroup
	for i := 0; i < 3; i++ {
		done.Add(1)
		go func() {
			defer done.Done()
			send(projectID, http.MethodPost, "/events", &trackedBody{})
		}()
	}
	entered.Wait()

	fourth := &trackedBody{}
	rec := send(projectID, http.MethodPost, "/events", fourth)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "10" {
		t.Errorf("fourth upload: %d, Retry-After %q; want 429 with Retry-After 10", rec.Code, rec.Header().Get("Retry-After"))
	}
	if fourth.read {
		t.Error("the refused upload's body was read")
	}
	start := &trackedBody{}
	if rec := send(projectID, http.MethodPost, "/executions", start); rec.Code != http.StatusTooManyRequests || start.read {
		t.Errorf("run start while the line is full: %d, body read %v; want 429 with the body unread", rec.Code, start.read)
	}

	// Other projects, and requests without a body, go through while the
	// project is full.
	entered.Add(2)
	var others sync.WaitGroup
	for _, c := range []struct {
		project, method, path string
		body                  *trackedBody
	}{
		{"proj_other", http.MethodPost, "/events", &trackedBody{}},
		{projectID, http.MethodGet, "/executions/x/export", nil},
	} {
		others.Add(1)
		go func() {
			defer others.Done()
			if rec := send(c.project, c.method, c.path, c.body); rec.Code != http.StatusOK {
				t.Errorf("%s %s for %s: %d, want 200", c.method, c.path, c.project, rec.Code)
			}
		}()
	}
	entered.Wait()
	close(release)
	done.Wait()
	others.Wait()

	// Once answered, the places are free again.
	release = make(chan struct{})
	close(release)
	entered.Add(1)
	if rec := send(projectID, http.MethodPost, "/events", &trackedBody{}); rec.Code != http.StatusOK {
		t.Errorf("after the others were answered: %d, want 200", rec.Code)
	}

	withUploadQueue(t, -1)
	entered.Add(1)
	if rec := send(projectID, http.MethodPost, "/events", &trackedBody{}); rec.Code != http.StatusOK {
		t.Errorf("queue off: %d, want 200", rec.Code)
	}
}

// trackedBody records whether anything read it.
type trackedBody struct{ read bool }

func (b *trackedBody) Read(p []byte) (int, error) {
	b.read = true
	return 0, io.EOF
}

// withUploadMemory sets the server-wide budget for one test.
func withUploadMemory(t *testing.T, mb int) {
	t.Helper()
	uploadMemory.mu.Lock()
	prev := uploadMemory.budget
	uploadMemory.mu.Unlock()
	SetUploadMemoryMB(mb)
	t.Cleanup(func() {
		uploadMemory.mu.Lock()
		uploadMemory.budget = prev
		uploadMemory.mu.Unlock()
	})
}

// withMemoryWaits shortens how long a request waits for memory, for its
// turn alone, and for a place in its project's line.
func withMemoryWaits(t *testing.T, d time.Duration) {
	t.Helper()
	pm, pa, pl := memoryWait, aloneWait, lineWait
	memoryWait, aloneWait, lineWait = d, d, d
	t.Cleanup(func() {
		memoryWait, aloneWait, lineWait = pm, pa, pl
		uploadMemory.mu.Lock()
		uploadMemory.nextAlone = time.Time{}
		uploadMemory.mu.Unlock()
	})
}

// The server-wide budget counts bodies, and the checking of them at
// their measured cost, across all requests: while one holds part of it,
// another that would pass it waits and then gets 429 with Retry-After, a
// small one still goes through, and the budget is given back when each
// request is answered. 0 removes the budget.
func TestTheMemoryBudgetRefusesABodyThatWouldPassIt(t *testing.T) {
	withUploadMemory(t, 64)
	withMemoryWaits(t, 50*time.Millisecond)
	start := uploadMemoryHeld(context.Background())
	hold := make(chan struct{})
	holding := make(chan struct{})
	mw := bodyLimitMiddleware(func(*http.Request) int64 { return 0 }, quietLogger())
	holder := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(holding)
		<-hold
		w.WriteHeader(http.StatusOK)
	}))
	plain := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	post := func(h http.Handler, n int) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/events", bytes.NewReader(bytes.Repeat([]byte("a"), n)))
		req = req.WithContext(withProjectID(req.Context(), "proj_budget"))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); post(holder, 2<<20) }() // 2 MB plus 24 MB to check it
	<-holding
	if got := uploadMemoryHeld(context.Background()) - start; got != 2<<20*(1+uploadCheckFactor) {
		t.Errorf("held while the first is checked: %d, want its body and its checking, %d", got, 2<<20*(1+uploadCheckFactor))
	}
	if rec := post(plain, 3<<20); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "10" {
		t.Errorf("body past the budget: %d, Retry-After %q; want 429 with Retry-After 10", rec.Code, rec.Header().Get("Retry-After"))
	}
	if rec := post(plain, 100<<10); rec.Code != http.StatusOK {
		t.Errorf("small body within the budget: %d, want 200", rec.Code)
	}
	close(hold)
	wg.Wait()
	deadline := time.Now().Add(2 * time.Second)
	for uploadMemoryHeld(context.Background()) != start && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := uploadMemoryHeld(context.Background()); got != start {
		t.Errorf("budget not given back: %d held, want %d", got, start)
	}
	if rec := post(plain, 4<<20); rec.Code != http.StatusOK {
		t.Errorf("body within the budget once the other was answered: %d, want 200", rec.Code)
	}
	withUploadMemory(t, 0)
	if rec := post(plain, 2<<20); rec.Code != http.StatusOK {
		t.Errorf("budget off: %d, want 200", rec.Code)
	}
}

// An event whose payload is over the per-event limit is refused while
// the upload is unpacked: it is marked, keeps no copy of its payload,
// and is refused with the same reason as before; the other events of
// the upload are kept.
func TestAnOversizedEventIsRefusedWhileUnpacking(t *testing.T) {
	big := `"` + strings.Repeat("x", MaxEventPayloadBytes+10) + `"`
	body := `[{"event_id":"e_small","execution_id":"x1","event_type":"log","payload":{"a":1}},` +
		`{"event_id":"e_big","execution_id":"x1","event_type":"log","payload":` + big + `}]`
	batch, fps, err := decodeUpload(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(batch) != 2 || batch[1].Payload != nil {
		t.Fatalf("the oversized event kept its payload (%d events, payload %d bytes)", len(batch), len(batch[1].Payload))
	}
	kept, keptFps, refused := withoutRewrittenIDs(batch, fps)
	if len(kept) != 1 || kept[0].EventID != "e_small" || len(keptFps) != 1 {
		t.Fatalf("kept %d events, want only e_small", len(kept))
	}
	want := "payload of " + strconv.Itoa(len(big)) + " bytes exceeds the 32768 byte limit"
	if len(refused) != 1 || refused[0].EventID != "e_big" || refused[0].Reason != want {
		t.Fatalf("refused = %+v, want e_big with %q", refused, want)
	}
	if _, _, err := decodeUpload(strings.NewReader(`{"event_id":"e1"}`)); err == nil {
		t.Error("an upload that is not an array was accepted")
	}
}

// Checking an upload's events is charged to the server-wide budget as
// one amount, uploadCheckFactor times its size, before the handler runs.
// An upload whose checking needs more than the whole budget is checked
// alone: while another request holds memory it waits and then gets 429
// with Retry-After; with nothing else held it is accepted. The charge is
// given back when each is answered.
func TestCheckingAnUploadIsChargedToTheBudget(t *testing.T) {
	c := newChainHarness(t)
	ctx := context.WithValue(context.Background(), ctxKeyProjectID, c.project)
	withUploadMemory(t, 1)
	withMemoryWaits(t, 100*time.Millisecond)
	start := uploadMemoryHeld(ctx)
	body := func(n int) []byte {
		var batch []events.Event
		for i := 0; i < n; i++ {
			batch = append(batch, toolEvent(fmt.Sprintf("%s_m%d_%d", c.exec, n, i), c.exec, i, `{}`))
		}
		return encodeUpload(t, batch...)
	}
	h := bodyLimitMiddleware(func(*http.Request) int64 { return 0 }, quietLogger())(http.HandlerFunc(c.h.HandleIngestEvents))
	upload := func(b []byte) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/events", bytes.NewReader(b)).WithContext(ctx))
		return rec
	}
	big := body(600)
	if int64(len(big))*uploadCheckFactor <= 1<<20 {
		t.Fatalf("test upload of %d bytes is too small to pass a 1 MB budget", len(big))
	}
	other := newMemAccount("proj_other")
	if !other.take(1000) {
		t.Fatal("could not hold memory for another request")
	}
	if rec := upload(big); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "10" {
		t.Errorf("upload needing more than the budget while another holds memory: %d, Retry-After %q; want 429 with Retry-After 10", rec.Code, rec.Header().Get("Retry-After"))
	}
	if got := uploadMemoryHeld(ctx); got != start+1000 {
		t.Errorf("budget not given back after the refusal: %d held, want %d", got, start+1000)
	}
	other.close()
	// Every turn alone, one that timed out included, is followed by a
	// pause of at least 2 s before the next.
	if rec := upload(big); rec.Code != http.StatusTooManyRequests {
		t.Errorf("upload needing more than the budget during the pause after a turn: %d, want 429", rec.Code)
	}
	uploadMemory.mu.Lock()
	pauseEnds := uploadMemory.nextAlone
	uploadMemory.mu.Unlock()
	if d := time.Until(pauseEnds); d < time.Second {
		t.Errorf("the pause after a turn ends in %v, want about 2 s", d)
	}
	time.Sleep(time.Until(pauseEnds) + 10*time.Millisecond)
	if rec := upload(big); rec.Code != http.StatusOK {
		t.Errorf("upload needing more than the budget, checked alone: %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if got := uploadMemoryHeld(ctx); got != start {
		t.Errorf("budget not given back after the upload checked alone: %d held, want %d", got, start)
	}
	if rec := upload(body(10)); rec.Code != http.StatusOK {
		t.Errorf("small upload: %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if got := uploadMemoryHeld(ctx); got != start {
		t.Errorf("budget not given back after the upload: %d held, want %d", got, start)
	}
	withUploadMemory(t, 0)
	if rec := upload(big); rec.Code != http.StatusOK {
		t.Errorf("budget off: %d, want 200", rec.Code)
	}
}

// Each zstd stream holds zstdDecoderReserve from the budget while it is
// unpacked and gives it back when answered, and a stream that declares
// a window larger than the server accepts is refused instead of having
// that window's memory set aside.
func TestAZstdStreamHoldsItsDecoderFromTheBudget(t *testing.T) {
	withBodyCeiling(t, 8)
	plain := []byte(`[{"a":1}]`)
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	packed := enc.EncodeAll(plain, nil)
	_ = enc.Close()
	var heldInside int64
	mw := decompressMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		heldInside = uploadMemoryHeld(r.Context())
		if _, err := io.ReadAll(r.Body); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	post := func(body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/events", bytes.NewReader(body))
		req.Header.Set("Content-Encoding", "zstd")
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, req)
		return rec
	}

	withUploadMemory(t, 64)
	start := uploadMemoryHeld(context.Background())
	if rec := post(packed); rec.Code != http.StatusOK || heldInside-start != zstdDecoderReserve {
		t.Errorf("zstd body: %d with %d held inside; want 200 with %d", rec.Code, heldInside-start, zstdDecoderReserve)
	}
	if got := uploadMemoryHeld(context.Background()); got != start {
		t.Errorf("reserve not given back: %d held, want %d", got, start)
	}

	// A frame header declaring a 512 MB window, then one raw block that
	// is not the last: the shape that set aside tens of megabytes a
	// stream before the cap.
	huge := []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x98}
	block := 100 << 10
	hdr := uint32(block << 3)
	huge = append(huge, byte(hdr), byte(hdr>>8), byte(hdr>>16))
	huge = append(huge, bytes.Repeat([]byte("a"), block)...)
	// Through the size limit middleware, as in the server, the stream is
	// answered 413 naming the window, not as invalid JSON.
	withLimit := decompressMiddleware()(bodyLimitMiddleware(func(*http.Request) int64 { return 8 << 20 }, quietLogger())(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.ReadAll(r.Body); err != nil {
				writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
				return
			}
			w.WriteHeader(http.StatusOK)
		})))
	req := httptest.NewRequest(http.MethodPost, "/events", bytes.NewReader(huge))
	req.Header.Set("Content-Encoding", "zstd")
	rec := httptest.NewRecorder()
	withLimit.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "zstd window this body declares is larger") ||
		strings.Contains(rec.Body.String(), "invalid JSON") {
		t.Errorf("stream declaring a 512 MB window: %d %q, want 413 naming the zstd window", rec.Code, rec.Body.String())
	}

	withUploadMemory(t, 2)
	if rec := post(packed); rec.Code != http.StatusTooManyRequests {
		t.Errorf("zstd body with a budget smaller than one decoder: %d, want 429", rec.Code)
	}
}

// The operator settings keep the names the pages and READMEs give.
func TestTheOperatorSettingNamesAreStable(t *testing.T) {
	for got, want := range map[string]string{ // max: four settings
		BodyCeilingEnv():      "MESEDI_MAX_BODY_MB",
		UploadQueueEnv():      "MESEDI_UPLOAD_QUEUE",
		UploadMemoryEnv():     "MESEDI_UPLOAD_MEMORY_MB",
		APIKeysMayWeakenEnv(): "MESEDI_API_KEYS_MAY_WEAKEN",
	} {
		if got != want {
			t.Errorf("setting named %q, want %q", got, want)
		}
	}
}
