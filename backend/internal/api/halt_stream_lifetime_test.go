package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The stream's two clocks, as the SDKs count on them: a keepalive every
// 15 seconds (the SDKs give a stream up after 45 seconds of silence)
// and a lifetime of one hour.
func TestTheHaltStreamKeepsItsKeepaliveAndItsLifetimeCap(t *testing.T) {
	if haltStreamKeepalive != 15*time.Second {
		t.Fatalf("the keepalive is every %v, want 15s", haltStreamKeepalive)
	}
	if haltStreamMaxLifetime != time.Hour {
		t.Fatalf("the lifetime cap is %v, want 1h", haltStreamMaxLifetime)
	}
}

// runHaltStream serves one stop stream for proj_halt's run_1 into a
// recorder and returns when the stream has ended.
func runHaltStream(t *testing.T, h *Handlers, ctx context.Context) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/executions/run_1/halt-stream", nil).
		WithContext(context.WithValue(ctx, ctxKeyProjectID, "proj_halt"))
	req.SetPathValue("id", "run_1")
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.HandleHaltStream(rec, req)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the stream did not end")
	}
	return rec
}

// keepaliveCounter passes a stream's writes on to a recorder and says
// when the stream has sent its third keepalive.
type keepaliveCounter struct {
	*httptest.ResponseRecorder
	sent  int
	third chan struct{}
}

func (k *keepaliveCounter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), ": keepalive") {
		if k.sent++; k.sent == 3 {
			close(k.third)
		}
	}
	return k.ResponseRecorder.Write(p)
}

// A stream with no cap set on the registry runs on the one-hour
// default: three keepalives in, it is still open and has said nothing
// about ending, and it ends when the caller leaves. The test waits for
// the keepalives themselves, not for a length of time.
func TestAHaltStreamWithNoCapSetDoesNotEndByItself(t *testing.T) {
	h := &Handlers{Logger: quietLogger(), HaltSubs: NewHaltSubscribers(), HaltStreamKeepalive: 20 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKeyProjectID, "proj_halt"))
	defer cancel()
	out := &keepaliveCounter{ResponseRecorder: httptest.NewRecorder(), third: make(chan struct{})}
	req := httptest.NewRequest(http.MethodGet, "/executions/run_1/halt-stream", nil).WithContext(ctx)
	req.SetPathValue("id", "run_1")
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.HandleHaltStream(out, req)
	}()
	select {
	case <-out.third:
	case <-done:
		t.Fatalf("the stream ended by itself, having sent %q", out.Body.String())
	case <-time.After(20 * time.Second):
		t.Fatal("the stream sent no keepalives")
	}
	// The third keepalive is written by the stream's own goroutine, so
	// the stream has not ended: it ends only when the caller leaves.
	select {
	case <-done:
		t.Fatalf("the stream ended by itself after three keepalives, having sent %q", out.Body.String())
	default:
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the stream did not end when its caller left")
	}
	body := out.Body.String()
	if !strings.Contains(body, ": keepalive") || strings.Contains(body, "event:") {
		t.Fatalf("the stream sent %q, want keepalives and no event", body)
	}
}

// The cap set on the registry is the one the stream uses, and a stream
// that reaches it sends the stream-end event last.
func TestAHaltStreamEndsAtTheCapSetOnTheRegistry(t *testing.T) {
	h := &Handlers{Logger: quietLogger(), HaltSubs: NewHaltSubscribers()}
	h.HaltSubs.StreamMaxLifetime = 100 * time.Millisecond
	began := time.Now()
	rec := runHaltStream(t, h, context.Background())
	if lasted := time.Since(began); lasted < 100*time.Millisecond {
		t.Fatalf("the stream ended after %v, before its cap", lasted)
	}
	want := ": subscribed execution=run_1\n\n" + haltStreamEndFrame
	if body := rec.Body.String(); body != want || !rec.Flushed {
		t.Fatalf("the stream sent %q (flushed %v), want %q, flushed", body, rec.Flushed, want)
	}
	if n := h.HaltSubs.TriggerHalt("proj_halt", "run_1", "late"); n != 0 {
		t.Fatalf("the ended stream is still registered: a stop reached %d", n)
	}
}

// A stop given in the same moment as the cap is sent as the stop it
// is. The person who pressed it was told it reached one stream, so the
// stream must not announce a planned end in its place: the client
// would connect again and the stop would be gone.
func TestAStopGivenAtTheLifetimeCapIsSentAsAStop(t *testing.T) {
	subs := NewHaltSubscribers()
	sub := &haltSubscriber{ch: make(chan string, 1)}
	leave := subs.register("proj_halt", "run_1", sub)
	if n := subs.TriggerHalt("proj_halt", "run_1", "stop now"); n != 1 {
		t.Fatalf("the stop reached %d streams, want 1", n)
	}
	if got, want := lifetimeEndFrame(sub, leave), "event: halt\ndata: {\"reason\":\"stop now\"}\n\n"; got != want {
		t.Fatalf("at its cap the stream sent %q, want the stop %q", got, want)
	}

	// With no stop waiting, the planned end; and the stream has left
	// the registry before it says so, so no stop can be counted as
	// delivered to it afterwards.
	sub = &haltSubscriber{ch: make(chan string, 1)}
	leave = subs.register("proj_halt", "run_1", sub)
	if got := lifetimeEndFrame(sub, leave); got != haltStreamEndFrame {
		t.Fatalf("at its cap the stream sent %q, want %q", got, haltStreamEndFrame)
	}
	if n := subs.TriggerHalt("proj_halt", "run_1", "late"); n != 0 {
		t.Fatalf("a stop was counted as delivered to %d ended stream(s)", n)
	}
	if got, want := haltStreamEndFrame, "event: stream-end\ndata: {\"reason\":\"max_lifetime\"}\n\n"; got != want {
		t.Fatalf("the stream-end event is %q, want %q", got, want)
	}
}
