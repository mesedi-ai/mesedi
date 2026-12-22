package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mesedi-ai/mesedi/backend/attest"
	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/dlp"
	"mesedi/backend/internal/store"
)

// withMemoryShare sets a project's share of the budget for one test.
func withMemoryShare(t *testing.T, pct int) {
	t.Helper()
	uploadMemory.mu.Lock()
	prev := uploadMemory.sharePct
	uploadMemory.mu.Unlock()
	SetUploadMemoryShare(pct)
	t.Cleanup(func() { SetUploadMemoryShare(int(prev)) })
}

// forgetAsking clears remembered refusals, so one test's projects do
// not count as asking in the next.
func forgetAsking(t *testing.T) {
	t.Helper()
	clear := func() {
		uploadMemory.mu.Lock()
		uploadMemory.asked = make(map[string]time.Time)
		uploadMemory.mu.Unlock()
	}
	clear()
	t.Cleanup(clear)
}

// A project alone may use the whole budget. While another project holds
// memory or was refused it in the last 10 seconds, it may hold at most
// its share (half by default); once the other stops asking, all of it
// again. At 100 percent there is no share.
func TestAProjectKeepsToItsShareWhileAnotherAsks(t *testing.T) {
	withUploadMemory(t, 10)
	withMemoryShare(t, 50)
	forgetAsking(t)
	const mb = 1 << 20
	a, b := newMemAccount("proj_a"), newMemAccount("proj_b")
	defer a.close()
	defer b.close()

	if !a.take(8 * mb) {
		t.Fatal("a project alone could not take 8 MB of a 10 MB budget")
	}
	if b.take(4 * mb) {
		t.Fatal("another project took memory past the budget")
	}
	if a.take(1 * mb) {
		t.Error("a project over its half took more while another was refused memory")
	}
	a.give(8 * mb)
	if !b.take(4 * mb) {
		t.Fatal("the other project could not take 4 MB once memory was given back")
	}
	if a.take(6 * mb) {
		t.Error("a project took 6 MB, more than its half, while another holds memory")
	}
	if !a.take(5 * mb) {
		t.Error("a project could not take its half while another holds memory")
	}
	a.give(5 * mb)
	b.give(4 * mb)

	// Once the other project's refusal is older than the window, a
	// project alone may use all of the budget again.
	m := uploadMemory
	later := time.Now().Add(askWindow + time.Second)
	m.mu.Lock()
	gotAll := m.takeLocked(a, 9*mb, later)
	m.mu.Unlock()
	if !gotAll {
		t.Error("a project alone, after the other stopped asking, could not use the whole budget")
	}
	a.give(9 * mb)

	withMemoryShare(t, 100)
	if !b.take(1*mb) || !a.take(9*mb) {
		t.Error("with the share at 100 percent, a project could not use what is free while another holds memory")
	}
}

// A charge larger than the whole budget is checked alone: it waits for
// the work in progress, new charges are refused while it waits and while
// it runs, and after it ends the next one waits at least as long again.
func TestAChargeLargerThanTheBudgetIsCheckedAlone(t *testing.T) {
	withUploadMemory(t, 1)
	withMemoryWaits(t, 2*time.Second)
	forgetAsking(t)
	start := uploadMemoryHeld(context.Background())
	holder := newMemAccount("proj_a")
	if !holder.take(100 << 10) {
		t.Fatal("could not hold memory")
	}
	big := newMemAccount("proj_b")
	got := make(chan bool)
	go func() { got <- big.takeWait(context.Background(), 3<<20, aloneWait) }()

	// While it waits for the holder, a new charge from anyone is refused.
	deadline := time.Now().Add(time.Second)
	for {
		uploadMemory.mu.Lock()
		waiting := uploadMemory.turn == big
		uploadMemory.mu.Unlock()
		if waiting || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	other := newMemAccount("proj_c")
	if other.take(1) {
		t.Error("a new charge was taken while a charge larger than the budget waited to run alone")
	}
	holder.close()
	if !<-got {
		t.Fatal("the charge larger than the budget never ran alone")
	}
	if other.take(1) {
		t.Error("a new charge was taken while another ran alone")
	}
	ranFor := 300 * time.Millisecond
	time.Sleep(ranFor)
	big.close()
	if !other.take(1) {
		t.Error("a small charge was refused after the alone run ended")
	}
	other.close()
	if got := uploadMemoryHeld(context.Background()); got != start {
		t.Errorf("memory not given back: %d held, want %d", got, start)
	}

	// The next alone run waits at least as long as the last one ran.
	next := newMemAccount("proj_b")
	began := time.Now()
	if !next.takeWait(context.Background(), 3<<20, aloneWait) {
		t.Fatal("the next charge larger than the budget never ran")
	}
	if waited := time.Since(began); waited < minAloneGap {
		t.Errorf("the next alone run started after %v, want at least %v", waited, minAloneGap)
	}
	next.close()

	// One that cannot get its turn in time is refused and leaves
	// nothing held.
	withMemoryWaits(t, 50*time.Millisecond)
	holder = newMemAccount("proj_a")
	holder.take(1)
	late := newMemAccount("proj_b")
	if late.takeWait(context.Background(), 3<<20, aloneWait) {
		t.Error("a charge larger than the budget ran while another held memory")
	}
	late.close()
	holder.close()
	if got := uploadMemoryHeld(context.Background()); got != start {
		t.Errorf("memory not given back after the refusal: %d held, want %d", got, start)
	}
	uploadMemory.mu.Lock()
	stuck := uploadMemory.turn != nil
	uploadMemory.mu.Unlock()
	if stuck {
		t.Error("a refused alone charge left new charges refused")
	}
}

// A request whose project's line is full waits for a place instead of
// being refused at once, and goes through when one frees.
func TestARequestWaitsForAPlaceInItsLine(t *testing.T) {
	st, projectID := openLimitStore(t)
	withUploadQueue(t, 0) // one lane, so one at a time
	withMemoryWaits(t, 2*time.Second)
	release := make(chan struct{})
	entered := make(chan struct{}, 2)
	h := projectUploadQueue(st, quietLogger())(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	send := func() int {
		req := httptest.NewRequest(http.MethodPost, "/executions", strings.NewReader(`{}`))
		req = req.WithContext(withProjectID(req.Context(), projectID))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	first := make(chan int)
	go func() { first <- send() }()
	<-entered
	second := make(chan int)
	go func() { second <- send() }()
	time.Sleep(50 * time.Millisecond)
	select {
	case code := <-second:
		t.Fatalf("the second request was answered %d while the line was full, want it to wait", code)
	default:
	}
	release <- struct{}{}
	if code := <-first; code != http.StatusOK {
		t.Errorf("first: %d", code)
	}
	<-entered
	release <- struct{}{}
	if code := <-second; code != http.StatusOK {
		t.Errorf("second, after waiting for a place: %d, want 200", code)
	}
}

// memoryRun is a run with saved reports, read through requests that
// carry a memory account as the server's do.
type memoryRun struct {
	*chainHarness
	ctx context.Context
}

func newMemoryRun(t *testing.T, reports, payloadBytes int) *memoryRun {
	t.Helper()
	c := newChainHarness(t)
	c.registerKey()
	payload := `{"input":"` + strings.Repeat("x", payloadBytes) + `"}`
	for i := 0; i < reports; i += 25 {
		var batch []events.Event
		for j := i; j < i+25 && j < reports; j++ {
			batch = append(batch, c.next(payload, true))
		}
		c.ingest(batch...)
	}
	return &memoryRun{chainHarness: c, ctx: withProjectID(context.Background(), c.project)}
}

func (m *memoryRun) serve(handler func(http.ResponseWriter, *http.Request), method string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/executions/"+m.exec, bytes.NewReader(body)).WithContext(m.ctx)
	req.SetPathValue("id", m.exec)
	rec := httptest.NewRecorder()
	_, w, req, done := memAccountFor(rec, req)
	defer done()
	handler(w, req)
	return rec
}

// Every read of a whole run is charged before the run is read. While the
// budget is in use, the run's detail, digest, export and end are each
// answered 429 with Retry-After; the end changes nothing, so it can be
// sent again. Once memory is free each succeeds, and all of it is given
// back.
func TestWholeRunReadsAreChargedBeforeTheRunIsRead(t *testing.T) {
	run := newMemoryRun(t, 50, 1000)
	withUploadMemory(t, 1)
	withMemoryWaits(t, 50*time.Millisecond)
	forgetAsking(t)
	start := uploadMemoryHeld(run.ctx)
	end, _ := json.Marshal(map[string]any{"status": "completed"})
	reads := []struct {
		name    string
		handler func(http.ResponseWriter, *http.Request)
		method  string
		body    []byte
	}{
		{"detail", run.h.HandleGetExecution, http.MethodGet, nil},
		{"digest", run.h.HandleGetExecutionDigest, http.MethodGet, nil},
		{"export", run.h.HandleRunExport, http.MethodGet, nil},
		{"end", run.h.HandleUpdateExecution, http.MethodPatch, end},
	}
	holder := newMemAccount(run.project)
	if !holder.take(900 << 10) {
		t.Fatal("could not hold memory")
	}
	for _, rd := range reads {
		rec := run.serve(rd.handler, rd.method, rd.body)
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "10" {
			t.Errorf("%s while the budget is in use: %d, Retry-After %q; want 429 with Retry-After 10", rd.name, rec.Code, rec.Header().Get("Retry-After"))
		}
	}
	exec, err := run.st.GetExecution(run.ctx, run.exec, run.project)
	if err != nil || exec.Status != events.StatusStarted {
		t.Errorf("a run end answered busy changed the run: status %v, %v", exec.Status, err)
	}
	holder.close()
	for _, rd := range reads {
		if rec := run.serve(rd.handler, rd.method, rd.body); rec.Code != http.StatusOK {
			t.Errorf("%s with memory free: %d, want 200 (%s)", rd.name, rec.Code, rec.Body.String())
		}
	}
	run.h.DrainDispatches()
	if got := uploadMemoryHeld(run.ctx); got != start {
		t.Errorf("memory not given back: %d held, want %d", got, start)
	}
}

// The export written piece by piece is the same file, byte for byte, as
// encoding the whole run at once, across several pages, with signed and
// chained reports, a report saved after anchoring is marked, and a
// declared end and signing keys present.
func TestTheStreamedRunExportMatchesTheWholeFile(t *testing.T) {
	run := newMemoryRun(t, runExportPage*2+7, 200)
	run.ingest(run.next(`{"a":"<b>&</b>"}`, true))
	if status, detail, _ := run.complete(); status == "" {
		t.Fatalf("run did not complete: %q", detail)
	}
	rec := run.serve(run.h.HandleRunExport, http.MethodGet, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("export: %d %s", rec.Code, rec.Body.String())
	}
	var got attest.RunExport
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("the streamed export is not one JSON document: %v", err)
	}
	want := wholeRunExport(t, run.st, run.project, run.exec, got.GeneratedAt)
	if !bytes.Equal(rec.Body.Bytes(), want) {
		t.Errorf("the streamed export differs from the whole file:\n got %.300s\nwant %.300s", rec.Body.Bytes(), want)
	}
	if len(got.Events) != runExportPage*2+8 || len(got.ReportChain) != len(got.Events) || got.ReportChainEnd == nil || len(got.SigningKeys) == 0 {
		t.Errorf("export holds %d reports, %d chain links, end %v, %d keys", len(got.Events), len(got.ReportChain), got.ReportChainEnd != nil, len(got.SigningKeys))
	}

	// A run with no reports is still one document.
	empty := newChainHarness(t)
	er := (&memoryRun{chainHarness: empty, ctx: withProjectID(context.Background(), empty.project)}).serve(empty.h.HandleRunExport, http.MethodGet, nil)
	var gotEmpty attest.RunExport
	if er.Code != http.StatusOK || json.Unmarshal(er.Body.Bytes(), &gotEmpty) != nil || len(gotEmpty.Events) != 0 {
		t.Errorf("export of a run with no reports: %d %s", er.Code, er.Body.String())
	}
	if want := wholeRunExport(t, empty.st, empty.project, empty.exec, gotEmpty.GeneratedAt); !bytes.Equal(er.Body.Bytes(), want) {
		t.Errorf("empty run's export differs from the whole file:\n got %s\nwant %s", er.Body.Bytes(), want)
	}

	// A run anchored by the hourly checkpoint, then sent one more report:
	// the late report is marked, the anchored one is not.
	f := newChainFixture(t, false)
	f.runOne("exec-1")
	if err := f.st.SaveEvents(f.ctx, "proj", []events.Event{f.ev("exec-1", "late", 2)}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/executions/exec-1/export", nil).WithContext(withProjectID(f.ctx, "proj"))
	req.SetPathValue("id", "exec-1")
	lr := httptest.NewRecorder()
	f.h.HandleRunExport(lr, req)
	var gotLate attest.RunExport
	if lr.Code != http.StatusOK || json.Unmarshal(lr.Body.Bytes(), &gotLate) != nil || len(gotLate.Events) != 2 ||
		gotLate.Events[0].AfterAnchoring || !gotLate.Events[1].AfterAnchoring {
		t.Errorf("export of an anchored run with a late report: %d %s", lr.Code, lr.Body.String())
	}
	if want := wholeRunExport(t, f.st, "proj", "exec-1", gotLate.GeneratedAt); !bytes.Equal(lr.Body.Bytes(), want) {
		t.Errorf("anchored run's export differs from the whole file:\n got %s\nwant %s", lr.Body.Bytes(), want)
	}
}

// wholeRunExport builds the run's file the way it was built before it
// was streamed: every report read at once and encoded in one go.
func wholeRunExport(t *testing.T, st *store.SQLiteStore, project, exec string, generated time.Time) []byte {
	t.Helper()
	ctx := context.Background()
	all, err := st.ListEventsForExecution(ctx, exec, project)
	if err != nil {
		t.Fatal(err)
	}
	covered, err := st.ListDigestEventsForExecution(ctx, exec, project)
	if err != nil {
		t.Fatal(err)
	}
	anchored := map[string]bool{}
	for _, e := range covered {
		anchored[e.EventID] = true
	}
	rows, err := st.ListReportChainRows(ctx, exec, project)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := st.ListReportSigningKeys(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	out := attest.RunExport{Format: attest.RunExportFormatV1, ProjectID: project, ExecutionID: exec,
		GeneratedAt: generated, Events: make([]attest.RunExportEvent, 0, len(all)), ReportChain: make([]attest.RunExportLink, 0, len(rows))}
	stored := map[string]bool{}
	for _, e := range all {
		stored[e.EventID] = true
		out.Events = append(out.Events, attest.RunExportEvent{EventID: e.EventID, EventType: string(e.EventType),
			Sequence: e.Sequence, Timestamp: e.Timestamp, DurationMs: e.DurationMs,
			PayloadB64: base64.StdEncoding.EncodeToString(e.Payload), AfterAnchoring: !anchored[e.EventID]})
	}
	for _, row := range rows {
		if stored[row.EventID] {
			out.ReportChain = append(out.ReportChain, attest.RunExportLink{EventID: row.EventID, Prev: row.PrevHash,
				Hash: row.Hash, PayloadSHA256: row.PayloadSHA256, KeyID: row.KeyID, Signature: row.Signature})
		}
	}
	if row, err := st.GetReportChainStatus(ctx, exec, project); err == nil {
		out.ReportChainStatus, out.ReportChainDetail = row.Status, row.Detail
		if row.EndHash != "" {
			out.ReportChainEnd = &attest.RunExportEnd{Hash: row.EndHash, KeyID: row.EndKeyID, Signature: row.EndSignature}
		}
	}
	for _, k := range keys {
		out.SigningKeys = append(out.SigningKeys, attest.RunExportKey{KeyID: k.KeyID, PublicKey: k.PublicKey, RevokedAt: k.RevokedAt})
	}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(out); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// The summary limit is off by default. With it on, a longer text field
// of a run's start or end is cut to the limit at a character boundary,
// ending with the note, and the run is still recorded; cutting a cut
// text again changes nothing.
func TestTheSummaryLimitCutsLongTextAndKeepsTheRun(t *testing.T) {
	long := strings.Repeat("é", 3000) // 6000 bytes, two per character
	if got, cut := cutToSummaryLimit(long, 0); cut || got != long {
		t.Error("a limit of 0 cut the text")
	}
	got, cut := cutToSummaryLimit(long, 1024)
	if !cut || len(got) > 1024 || !strings.HasSuffix(got, summaryCutNote) || !utf8.ValidString(got) {
		t.Errorf("cut to 1 KB: %d bytes, note %v, valid %v", len(got), strings.HasSuffix(got, summaryCutNote), utf8.ValidString(got))
	}
	if again, cutAgain := cutToSummaryLimit(got, 1024); cutAgain || again != got {
		t.Error("cutting a cut text again changed it")
	}

	c := newChainHarness(t)
	ctx := withProjectID(context.Background(), c.project)
	startedAt := time.Now().UTC().Add(-time.Minute)
	start := func(id string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"execution_id": id, "status": "started",
			"started_at": startedAt, "input_summary": long})
		rec := httptest.NewRecorder()
		c.h.HandleCreateExecution(rec, httptest.NewRequest(http.MethodPost, "/executions", bytes.NewReader(body)).WithContext(ctx))
		return rec
	}
	if rec := start("run_whole"); rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("start with no limit: %d %s", rec.Code, rec.Body.String())
	}
	if e, _ := c.st.GetExecution(ctx, "run_whole", c.project); e == nil || e.InputSummary != long {
		t.Error("with no limit the summary was not kept as sent")
	}
	if err := c.st.SetProjectDetectorThreshold(ctx, c.project, requestBodyLimitGroup, summaryLimitKey, "1"); err != nil {
		t.Fatal(err)
	}
	if rec := start("run_cut"); rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("start with a 1 KB limit: %d %s, want the run recorded", rec.Code, rec.Body.String())
	}
	e, err := c.st.GetExecution(ctx, "run_cut", c.project)
	if err != nil || len(e.InputSummary) > 1024 || !strings.HasSuffix(e.InputSummary, summaryCutNote) {
		t.Errorf("with a 1 KB limit the saved summary is %d bytes (%v)", len(e.InputSummary), err)
	}
	if rec := start("run_cut"); rec.Code >= 400 {
		t.Errorf("the same start sent again: %d %s, want it answered as already saved", rec.Code, rec.Body.String())
	}

	// A secret the cut would split is still found: the text is checked
	// whole before it is cut.
	scanner, err := dlp.NewScanner(nil)
	if err != nil {
		t.Fatal(err)
	}
	c.h.DLPScanner = scanner
	token := "ghp_" + strings.Repeat("A1b2C3d4E5", 4)[:36]
	straddling := strings.Repeat("a ", (1024-len(summaryCutNote)-20)/2) + token + strings.Repeat(" b", 200)
	body, _ := json.Marshal(map[string]any{"execution_id": "run_split_secret", "status": "started",
		"started_at": startedAt, "input_summary": straddling})
	rec := httptest.NewRecorder()
	c.h.HandleCreateExecution(rec, httptest.NewRequest(http.MethodPost, "/executions", bytes.NewReader(body)).WithContext(ctx))
	if rec.Code >= 300 {
		t.Fatalf("start with a secret at the cut: %d %s", rec.Code, rec.Body.String())
	}
	saved, err := c.st.GetExecution(ctx, "run_split_secret", c.project)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(saved.InputSummary, token[:12]) {
		t.Errorf("part of a secret the cut split was kept: %q", saved.InputSummary[len(saved.InputSummary)-80:])
	}
}

// The run size limit is off by default. With one set, an event that
// would take its run past it is refused with the reason and the rest of
// the upload is saved; a project's own limit applies when below the
// server's, and may not be set above it.
func TestTheRunSizeLimitRefusesEventsPastIt(t *testing.T) {
	c := newChainHarness(t)
	ctx := withProjectID(context.Background(), c.project)
	payload := `{"input":"` + strings.Repeat("y", 20000) + `"}`
	upload := func(n int) ingestAnswer {
		var batch []events.Event
		for i := 0; i < n; i++ {
			c.seq++
			batch = append(batch, toolEvent(fmt.Sprintf("%s_size_%d", c.exec, c.seq), c.exec, c.seq, payload))
		}
		rec := httptest.NewRecorder()
		c.h.HandleIngestEvents(rec, httptest.NewRequest(http.MethodPost, "/events", bytes.NewReader(encodeUpload(t, batch...))).WithContext(ctx))
		var a ingestAnswer
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &a) != nil {
			t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
		}
		return a
	}
	if a := upload(60); a.Accepted != 60 {
		t.Fatalf("with no limit: %d accepted, want 60", a.Accepted)
	}
	prev := serverMaxRun.Load()
	t.Cleanup(func() { serverMaxRun.Store(prev) })
	SetMaxRunMB(2) // the run holds about 1.2 MB
	a := upload(60)
	if a.Accepted == 0 || a.Accepted == 60 || len(a.Refused) != 60-a.Accepted ||
		!strings.Contains(a.Refused[0].Reason, "2 MB size limit") {
		t.Errorf("past a 2 MB server limit: %d accepted, refused %+v", a.Accepted, a.Refused)
	}
	size, _ := c.st.RunEventSize(ctx, c.exec, c.project, false)
	if got := size.PayloadBytes + size.Events*runSizeEventBytes; got > 2<<20 {
		t.Errorf("the run counts %d bytes, past its 2 MB limit", got)
	}

	// Each event counts 1 KB for its record, so a run of many tiny events
	// stays inside the limit too.
	startRun := func(id string) {
		if err := c.st.CreateExecution(ctx, &events.Execution{ExecutionID: id, ProjectID: c.project,
			Status: events.StatusStarted, StartedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	tinyRun := c.exec + "_tiny"
	startRun(tinyRun)
	var tiny []events.Event
	for i := 0; i < 3000; i++ {
		tiny = append(tiny, toolEvent(fmt.Sprintf("%s_%d", tinyRun, i), tinyRun, i, `{}`))
	}
	rec := httptest.NewRecorder()
	c.h.HandleIngestEvents(rec, httptest.NewRequest(http.MethodPost, "/events", bytes.NewReader(encodeUpload(t, tiny...))).WithContext(ctx))
	if rec.Code != http.StatusOK {
		t.Fatalf("tiny upload: %d %s", rec.Code, rec.Body.String())
	}
	tinySize, _ := c.st.RunEventSize(ctx, tinyRun, c.project, false)
	if tinySize.Events == 0 || tinySize.Events > (2<<20)/runSizeEventBytes {
		t.Errorf("a 2 MB limit kept %d tiny events, want some and at most one per KB", tinySize.Events)
	}

	// Uploads to the same run sent at once take turns, so together they
	// cannot pass the limit.
	busyRun := c.exec + "_busy"
	startRun(busyRun)
	const senders = 8
	bodies := make([][]byte, senders)
	for u := range bodies {
		var batch []events.Event
		for i := 0; i < 30; i++ {
			batch = append(batch, toolEvent(fmt.Sprintf("%s_%d_%d", busyRun, u, i), busyRun, u*100+i, payload))
		}
		bodies[u] = encodeUpload(t, batch...)
	}
	results := make(chan int, senders)
	start := make(chan struct{})
	for u := 0; u < senders; u++ {
		go func(body []byte) {
			req := httptest.NewRequest(http.MethodPost, "/events", bytes.NewReader(body)).WithContext(ctx)
			rec := httptest.NewRecorder()
			<-start
			c.h.HandleIngestEvents(rec, req)
			results <- rec.Code
		}(bodies[u])
	}
	close(start)
	for u := 0; u < senders; u++ {
		if code := <-results; code != http.StatusOK {
			t.Errorf("an upload sent at once with others: %d", code)
		}
	}
	busy, _ := c.st.RunEventSize(ctx, busyRun, c.project, false)
	if got := busy.PayloadBytes + busy.Events*runSizeEventBytes; busy.Events == 0 || got > 2<<20 {
		t.Errorf("uploads sent at once took the run to %d bytes, past its 2 MB limit", got)
	}
	spec, _ := LookupDetectorThresholdSpec(requestBodyLimitGroup, runSizeLimitKey)
	if _, err := spec.Parse("3", ""); err == nil {
		t.Error("a project limit above the server's was accepted")
	}
	if _, err := spec.Parse("1", ""); err != nil {
		t.Errorf("a project limit below the server's was refused: %v", err)
	}
	if err := c.st.SetProjectDetectorThreshold(ctx, c.project, requestBodyLimitGroup, runSizeLimitKey, "1"); err != nil {
		t.Fatal(err)
	}
	if got := projectRunSizeLimit(ctx, c.st, quietLogger(), c.project); got != 1<<20 {
		t.Errorf("project limit of 1 MB under a 2 MB server limit: %d applies", got)
	}
}

// Turning on or lowering the summary limit or the run size limit
// discards what would have been kept, so it counts as weakening; raising
// either or turning it off does not.
func TestTighteningTheNewLimitsCountsAsWeakening(t *testing.T) {
	c := newChainHarness(t)
	ctx := context.Background()
	for _, key := range []string{summaryLimitKey, runSizeLimitKey} {
		spec, ok := LookupDetectorThresholdSpec(requestBodyLimitGroup, key)
		if !ok {
			t.Fatalf("%s is not registered", key)
		}
		if !c.h.thresholdChangeWeakens(ctx, c.project, spec, 4) {
			t.Errorf("%s: turning it on did not count as weakening", key)
		}
		if err := c.st.SetProjectDetectorThreshold(ctx, c.project, requestBodyLimitGroup, key, "4"); err != nil {
			t.Fatal(err)
		}
		for next, weakens := range map[int]bool{2: true, 4: false, 8: false, 0: false} {
			if got := c.h.thresholdChangeWeakens(ctx, c.project, spec, next); got != weakens {
				t.Errorf("%s from 4 to %d: weakens %v, want %v", key, next, got, weakens)
			}
		}
	}
}

// The access log and the request record carry one of the nine standard
// methods, or OTHER, never a method as the client sent it.
func TestTheLoggedMethodIsAStandardOneOrOther(t *testing.T) {
	for in, want := range map[string]string{
		"GET": "GET", "PATCH": "PATCH", "OPTIONS": "OPTIONS", "TRACE": "TRACE",
		"get": "OTHER", "PROPFIND": "OTHER", "X-INJECT-THIS-TEXT": "OTHER", "": "OTHER",
	} {
		if got := logMethod(in); got != want {
			t.Errorf("logMethod(%q) = %q, want %q", in, got, want)
		}
	}
}

// The share setting parses as the docs give it.
func TestTheMemoryShareSettingParses(t *testing.T) {
	for raw, want := range map[string]int{"1": 1, "50": 50, " 100 ": 100} {
		if got, err := ParseUploadMemoryShare(raw); err != nil || got != want {
			t.Errorf("ParseUploadMemoryShare(%q) = %d, %v", raw, got, err)
		}
	}
	for _, bad := range []string{"0", "101", "-5", "half"} {
		if _, err := ParseUploadMemoryShare(bad); err == nil {
			t.Errorf("ParseUploadMemoryShare(%q) accepted", bad)
		}
	}
	if UploadMemoryShareEnv() != "MESEDI_UPLOAD_MEMORY_SHARE" || MaxRunEnv() != "MESEDI_MAX_RUN_MB" ||
		UploadMemoryWaitForAllEnv() != "MESEDI_UPLOAD_MEMORY_WAIT_FOR_ALL" {
		t.Error("the operator setting names changed")
	}
}
