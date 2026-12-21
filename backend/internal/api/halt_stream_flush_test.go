package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A halt stream reaches the client through every response wrapper the
// private routes put around it: the request log's, which has no Flush,
// and the status recorder's. Before, the stream checked only whether
// the outermost writer could flush, and every halt stream answered
// "streaming unsupported", so no agent could be stopped.
func TestTheHaltStreamFlushesThroughEveryWrapper(t *testing.T) {
	orders := map[string]func(http.ResponseWriter) http.ResponseWriter{ // max: two orders
		"request log outermost, as on the private routes": func(w http.ResponseWriter) http.ResponseWriter {
			return &captureResponseWriter{ResponseWriter: &statusRecorder{ResponseWriter: w}}
		},
		"status recorder outermost": func(w http.ResponseWriter) http.ResponseWriter {
			return &statusRecorder{ResponseWriter: &captureResponseWriter{ResponseWriter: w}}
		},
	}
	for name, wrap := range orders {
		t.Run(name, func(t *testing.T) { haltStreamThrough(t, wrap) })
	}
}

func haltStreamThrough(t *testing.T, wrap func(http.ResponseWriter) http.ResponseWriter) {
	h := &Handlers{Logger: quietLogger(), HaltSubs: NewHaltSubscribers()}
	rec := httptest.NewRecorder()
	wrapped := wrap(rec)

	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKeyProjectID, "proj_halt"))
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, "/executions/run_1/halt-stream", nil).WithContext(ctx)
	req.SetPathValue("id", "run_1")
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.HandleHaltStream(wrapped, req)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for h.HaltSubs.TriggerHalt("proj_halt", "run_1", "stop now") == 0 {
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("the stream never subscribed: %d %q", rec.Code, rec.Body.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		cancel()
		<-done
		t.Fatal("the stream did not end after the halt")
	}
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !rec.Flushed || !strings.Contains(body, "event: halt") || !strings.Contains(body, "stop now") {
		t.Fatalf("got %d, flushed %v, body %q; want 200, flushed, with the halt frame", rec.Code, rec.Flushed, body)
	}
}

// The status recorder's Flush reaches a flushing writer beneath a
// wrapper that has no Flush of its own.
func TestTheStatusRecorderFlushesThroughAWrapperWithoutFlush(t *testing.T) {
	rec := httptest.NewRecorder()
	(&statusRecorder{ResponseWriter: &captureResponseWriter{ResponseWriter: rec}}).Flush()
	if !rec.Flushed {
		t.Fatal("the flush did not reach the writer beneath")
	}
}
