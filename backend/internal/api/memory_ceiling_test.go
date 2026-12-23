//go:build !race

package api

// Measured against the race detector's own memory this would say
// nothing, so it runs only without it.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/dlp"
)

// heapPeak runs f and returns how far the memory in use rose above
// where it started, sampled while f runs.
func heapPeak(f func()) int64 {
	return measureHeap(f).peak
}

// heapMeasure is what one measured piece of work used: the most it
// held in use at once, and everything it allocated from start to end.
type heapMeasure struct {
	peak      int64
	allocated int64
}

// measureHeap runs f and measures it. The collector is set to run as
// soon as the heap grows by a hundredth while f runs, so the peak is
// memory f holds and not garbage waiting for a collection. Left to
// its usual pace the collector may or may not run during f, depending
// on how much the program already holds, and the same work then
// measures anywhere between what it holds and everything it
// allocated. The setting is the test's own, so GOGC in the
// environment does not change the figure.
func measureHeap(f func()) heapMeasure {
	defer debug.SetGCPercent(debug.SetGCPercent(1))
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	base, allocatedBefore := ms.HeapAlloc, ms.TotalAlloc
	var stop atomic.Bool
	var peak atomic.Uint64
	done := make(chan struct{})
	go func() {
		defer close(done)
		var m runtime.MemStats
		for !stop.Load() {
			runtime.ReadMemStats(&m)
			if m.HeapAlloc > base && m.HeapAlloc-base > peak.Load() {
				peak.Store(m.HeapAlloc - base)
			}
			time.Sleep(200 * time.Microsecond)
		}
	}()
	f()
	stop.Store(true)
	<-done
	runtime.ReadMemStats(&ms)
	return heapMeasure{peak: int64(peak.Load()), allocated: int64(ms.TotalAlloc - allocatedBefore)}
}

// discardWriter answers a request without keeping what is written, so
// a streamed answer is measured as the server holds it.
type discardWriter struct {
	header http.Header
	code   int
}

func (d *discardWriter) Header() http.Header         { return d.header }
func (d *discardWriter) Write(b []byte) (int, error) { return len(b), nil }
func (d *discardWriter) WriteHeader(code int)        { d.code = code }

// What each path is charged covers the memory it really uses: the heap's
// peak rise while a request is handled stays under its charge, for a run
// start and end carrying a 4 MB summary, an upload of many small
// events, and each read of a whole run of large and of many small
// reports. A path that starts using more than it is charged fails here.
func TestEachPathsChargeCoversTheMemoryItUses(t *testing.T) {
	withUploadMemory(t, 0) // measure the work alone; the charge is computed below
	c := newChainHarness(t)
	scanner, err := dlp.NewScanner(nil)
	if err != nil {
		t.Fatal(err)
	}
	c.h.DLPScanner = scanner
	ctx := withProjectID(context.Background(), c.project)
	check := func(name string, peak, charge int64) {
		t.Helper()
		t.Logf("%s: peak %.1f MB, charged %.1f MB", name, float64(peak)/1e6, float64(charge)/1e6)
		if peak > charge {
			t.Errorf("%s used %d bytes at its peak, more than the %d it is charged", name, peak, charge)
		}
	}
	through := func(handler http.HandlerFunc, method, path string, body []byte) (int64, *httptest.ResponseRecorder) {
		rec := httptest.NewRecorder()
		mw := bodyLimitMiddleware(func(*http.Request) int64 { return 0 }, quietLogger())(handler)
		peak := heapPeak(func() {
			req := httptest.NewRequest(method, path, bytes.NewReader(body)).WithContext(ctx)
			req.SetPathValue("id", c.exec)
			mw.ServeHTTP(rec, req)
			c.h.DrainDispatches()
		})
		return peak, rec
	}

	summary := strings.Repeat("the quarterly shipping report says costs rose again this month ", 4<<20/64)
	start, _ := json.Marshal(map[string]any{"execution_id": "run_ceiling", "status": "started",
		"started_at": time.Now().UTC().Add(-time.Minute), "input_summary": summary})
	peak, rec := through(c.h.HandleCreateExecution, http.MethodPost, "/executions", start)
	if rec.Code >= 300 {
		t.Fatalf("run start: %d", rec.Code)
	}
	check("run start, 4 MB summary", peak, int64(len(start))+int64(len(start))*bodyCheckFactor)

	// The costliest text shapes found for the secret checks: card-like
	// digit groups, private key headers and percent-encoding.
	for name, text := range map[string]string{
		"digit groups":      strings.Repeat("4111 1111 1111 1111 ", 2<<20/20),
		"private key heads": strings.Repeat("-----BEGIN PRIVATE KEY-----\n", 2<<20/28),
		"percent-encoding":  strings.Repeat("%41", 2<<20/3),
	} {
		body, _ := json.Marshal(map[string]any{"execution_id": "run_shape_" + strings.ReplaceAll(name, " ", "_"),
			"status": "started", "started_at": time.Now().UTC().Add(-time.Minute), "input_summary": text})
		peak, rec := through(c.h.HandleCreateExecution, http.MethodPost, "/executions", body)
		if rec.Code >= 300 {
			t.Fatalf("run start with %s: %d", name, rec.Code)
		}
		check("run start, 2 MB of "+name, peak, int64(len(body))+int64(len(body))*bodyCheckFactor)
	}

	var tiny []events.Event
	for i := 0; len(tiny) < 40000; i++ {
		tiny = append(tiny, toolEvent(fmt.Sprintf("%s_tiny_%d", c.exec, i), c.exec, i, `{}`))
	}
	upload := encodeUpload(t, tiny...)
	peak, rec = through(c.h.HandleIngestEvents, http.MethodPost, "/events", upload)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	check("upload of 40,000 small events", peak, int64(len(upload))*(1+uploadCheckFactor))

	big := `{"input":"` + strings.Repeat("costs rose again ", 1800) + `"}`
	for b := 0; b < 20; b++ {
		var batch []events.Event
		for i := 0; i < 30; i++ {
			seq := 100000 + b*30 + i
			batch = append(batch, toolEvent(fmt.Sprintf("%s_big_%d", c.exec, seq), c.exec, seq, big))
		}
		if _, rec := through(c.h.HandleIngestEvents, http.MethodPost, "/events", encodeUpload(t, batch...)); rec.Code != http.StatusOK {
			t.Fatalf("upload: %d", rec.Code)
		}
	}
	size, err := c.st.RunEventSize(ctx, c.exec, c.project, false)
	if err != nil {
		t.Fatal(err)
	}
	cost := func(factor int64) int64 { return size.PayloadBytes*factor + size.Events*runReadPerEvent }

	read := func(name string, handler func(http.ResponseWriter, *http.Request), charge int64) {
		w := &discardWriter{header: http.Header{}}
		peak := heapPeak(func() {
			req := httptest.NewRequest(http.MethodGet, "/executions/"+c.exec, nil).WithContext(ctx)
			req.SetPathValue("id", c.exec)
			handler(w, req)
		})
		if w.code != 0 && w.code != http.StatusOK {
			t.Fatalf("%s: %d", name, w.code)
		}
		check(name, peak, charge)
	}
	read("run detail", c.h.HandleGetExecution, cost(runDetailReadFactor))
	read("run digest", c.h.HandleGetExecutionDigest, cost(runDigestReadFactor))
	page, err := c.st.LargestEventPayloadBytes(ctx, c.exec, c.project, runExportPage)
	if err != nil {
		t.Fatal(err)
	}
	read("run export", c.h.HandleRunExport, page*runExportPageFactor+size.Events*runExportPerEvent)

	end, _ := json.Marshal(map[string]any{"status": "completed", "output_summary": summary})
	peak, rec = through(c.h.HandleUpdateExecution, http.MethodPatch, "/executions/"+c.exec, end)
	if rec.Code != http.StatusOK {
		t.Fatalf("run end: %d %s", rec.Code, rec.Body.String())
	}
	check("run end, 4 MB summary, whole run read", peak,
		int64(len(end))*(1+bodyCheckFactor)+cost(runEndReadFactor))
}
