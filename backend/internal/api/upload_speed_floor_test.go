package api

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"mesedi/backend/internal/store"
)

// withFloor sets the operator's floor and a short grace for one test.
func withFloor(t *testing.T, kbPerSec int, grace time.Duration) {
	t.Helper()
	oldGrace := uploadFloorGrace
	uploadFloorGrace = grace
	SetServerUploadFloor(kbPerSec)
	t.Cleanup(func() {
		uploadFloorGrace = oldGrace
		SetServerUploadFloor(0)
	})
}

// rawPost sends a POST over a plain connection: the headers, then each
// chunk after its pause. It returns the status line and the body of the
// answer, and how long the whole exchange took.
func rawPost(t *testing.T, addr string, length int, chunks []string, pauses []time.Duration, extraHeaders string) (string, string, time.Duration) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	start := time.Now()
	type answer struct {
		status, body string
		took         time.Duration
		err          error
	}
	answered := make(chan answer, 1)
	go func() {
		_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			answered <- answer{err: err}
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		answered <- answer{status: resp.Status, body: string(b), took: time.Since(start)}
	}()
	fmt.Fprintf(conn, "POST /events HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n%s\r\n", length, extraHeaders)
	for i, c := range chunks {
		select {
		case a := <-answered:
			answered <- a // the server answered before the body was sent
		case <-time.After(pauses[i]):
		}
		if len(answered) > 0 {
			break
		}
		if _, err := conn.Write([]byte(c)); err != nil {
			break // the server cut the connection
		}
	}
	a := <-answered
	if a.err != nil {
		t.Fatalf("no answer: %v", a.err)
	}
	return a.status, a.body, a.took
}

func floorServer(t *testing.T, h http.Handler) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

// Off by default: a body that pauses longer than any grace is read in
// full, as before the floor existed.
func TestTheUploadFloorIsOffByDefault(t *testing.T) {
	oldGrace := uploadFloorGrace
	uploadFloorGrace = 100 * time.Millisecond
	t.Cleanup(func() { uploadFloorGrace = oldGrace })
	addr := floorServer(t, RequestBodyLimit(1024, quietLogger())(echoBody()))
	status, body, _ := rawPost(t, addr, 10, []string{"hello", "world"}, []time.Duration{0, 600 * time.Millisecond}, "")
	if !strings.HasPrefix(status, "200") || !strings.Contains(body, `"read":10`) {
		t.Fatalf("got %s %s", status, body)
	}
}

// A client that sends its headers and then nothing is cut off by the
// connection's deadline, soon after the grace, with 408 naming the floor.
func TestAStalledBodyIsCutOffAfterTheGrace(t *testing.T) {
	withFloor(t, 1, 300*time.Millisecond)
	addr := floorServer(t, RequestBodyLimit(1024, quietLogger())(echoBody()))
	status, body, took := rawPost(t, addr, 10, []string{"x"}, []time.Duration{3 * time.Second}, "")
	if !strings.HasPrefix(status, "408") || !strings.Contains(body, "1 KB per second") || !strings.Contains(body, "requests.min_upload_kb_per_s") {
		t.Fatalf("got %s %s", status, body)
	}
	if took > 2*time.Second {
		t.Fatalf("cut off after %v; the grace was 300ms", took)
	}
}

// A slow trickle that keeps sending, but below the floor, is cut off too.
func TestATrickleBelowTheFloorIsRefused(t *testing.T) {
	withFloor(t, 1, 200*time.Millisecond)
	addr := floorServer(t, RequestBodyLimit(64<<10, quietLogger())(echoBody()))
	chunks := make([]string, 20)
	pauses := make([]time.Duration, 20)
	for i := range chunks {
		chunks[i] = "ab"
		pauses[i] = 150 * time.Millisecond
	}
	status, body, _ := rawPost(t, addr, 40, chunks, pauses, "")
	if !strings.HasPrefix(status, "408") {
		t.Fatalf("40 bytes over 3 seconds against 1 KB per second: got %s %s", status, body)
	}
}

// A body faster than the floor is read in full, even when it pauses
// within the time its bytes so far have earned.
func TestABodyFasterThanTheFloorPasses(t *testing.T) {
	withFloor(t, 16, 300*time.Millisecond)
	addr := floorServer(t, RequestBodyLimit(1<<20, quietLogger())(echoBody()))
	first := strings.Repeat("a", 64<<10) // earns 4 seconds at 16 KB per second
	status, body, _ := rawPost(t, addr, len(first)+5, []string{first, "hello"}, []time.Duration{0, time.Second}, "")
	if !strings.HasPrefix(status, "200") || !strings.Contains(body, fmt.Sprintf(`"read":%d`, len(first)+5)) {
		t.Fatalf("got %s %s", status, body)
	}
}

// A handler that works longer than the body's deadline would have
// allowed is not cut off, and its request context is not cancelled.
// (Go's server clears the read deadline itself when the body is read to
// its end, so this guards the outcome, not floorReader.done alone.)
func TestTheDeadlineIsClearedAfterTheBody(t *testing.T) {
	withFloor(t, 1024, 100*time.Millisecond)
	slowHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		select {
		case <-time.After(800 * time.Millisecond):
		case <-r.Context().Done():
			writeError(w, http.StatusInternalServerError, "context cancelled while working")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"read": len(b)})
	})
	addr := floorServer(t, RequestBodyLimit(1024, quietLogger())(slowHandler))
	status, body, _ := rawPost(t, addr, 5, []string{"hello"}, []time.Duration{0}, "")
	if !strings.HasPrefix(status, "200") {
		t.Fatalf("got %s %s", status, body)
	}
}

// With no size limit, a floor still turns a slow body into 408 rather
// than a read error the handler words in its own way.
func TestTheFloorWorksWithTheSizeLimitOff(t *testing.T) {
	withFloor(t, 1, 300*time.Millisecond)
	addr := floorServer(t, RequestBodyLimit(0, quietLogger())(echoBody()))
	status, body, _ := rawPost(t, addr, 10, []string{"x"}, []time.Duration{3 * time.Second}, "")
	if !strings.HasPrefix(status, "408") {
		t.Fatalf("got %s %s", status, body)
	}
	status, body, _ = rawPost(t, addr, 5, []string{"hello"}, []time.Duration{0}, "")
	if !strings.HasPrefix(status, "200") || !strings.Contains(body, `"read":5`) {
		t.Fatalf("fast body with the limit off: got %s %s", status, body)
	}
}

// A compressed body stalled inside its header (before the decompressor
// can start) is still cut off: the floor sits before decompression.
func TestTheFloorCountsTheBytesBeforeDecompression(t *testing.T) {
	st, projectID := openLimitStore(t)
	withFloor(t, 1, 300*time.Millisecond)
	withProject := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKeyProjectID, projectID)))
		})
	}
	h := withProject(chain(projectUploadFloor(st, quietLogger()), decompressMiddleware(), projectRequestBodyLimit(st, quietLogger()))(echoBody()))
	addr := floorServer(t, h)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte("hello world"))
	_ = zw.Close()
	whole := gz.String()
	status, body, took := rawPost(t, addr, len(whole), []string{whole[:3], whole[3:]}, []time.Duration{0, 3 * time.Second}, "Content-Encoding: gzip\r\n")
	if !strings.HasPrefix(status, "408") || took > 2500*time.Millisecond {
		t.Fatalf("gzip body stalled in its header: got %s %s after %v", status, body, took)
	}
	status, body, _ = rawPost(t, addr, len(whole), []string{whole}, []time.Duration{0}, "Content-Encoding: gzip\r\n")
	if !strings.HasPrefix(status, "200") || !strings.Contains(body, `"read":11`) {
		t.Fatalf("fast gzip body: got %s %s", status, body)
	}
	var zs bytes.Buffer
	zw2, err := zstd.NewWriter(&zs)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = zw2.Write([]byte("hello world"))
	_ = zw2.Close()
	zwhole := zs.String()
	status, body, took = rawPost(t, addr, len(zwhole), []string{zwhole[:3], zwhole[3:]}, []time.Duration{0, 3 * time.Second}, "Content-Encoding: zstd\r\n")
	if !strings.HasPrefix(status, "408") || took > 2500*time.Millisecond {
		t.Fatalf("zstd body stalled in its header: got %s %s after %v", status, body, took)
	}
	status, body, _ = rawPost(t, addr, len(zwhole), []string{zwhole}, []time.Duration{0}, "Content-Encoding: zstd\r\n")
	if !strings.HasPrefix(status, "200") || !strings.Contains(body, `"read":11`) {
		t.Fatalf("fast zstd body: got %s %s", status, body)
	}
}

// The stricter of the operator's floor and the project's own applies; a
// project can raise its floor but not drop below the operator's. An
// unreadable stored value keeps the operator's floor and logs.
func TestTheStricterFloorApplies(t *testing.T) {
	st, projectID := openLimitStore(t)
	ctx := context.Background()
	if got := projectUploadFloorBytes(ctx, st, quietLogger(), projectID); got != 0 {
		t.Fatalf("no floor anywhere: got %d", got)
	}
	if err := st.SetProjectDetectorThreshold(ctx, projectID, requestBodyLimitGroup, uploadFloorKey, "32"); err != nil {
		t.Fatal(err)
	}
	if got := projectUploadFloorBytes(ctx, st, quietLogger(), projectID); got != 32*1024 {
		t.Fatalf("project floor 32: got %d", got)
	}
	withFloor(t, 64, uploadFloorGrace)
	if got := projectUploadFloorBytes(ctx, st, quietLogger(), projectID); got != 64*1024 {
		t.Fatalf("server 64, project 32: got %d, want the server's", got)
	}
	if err := st.SetProjectDetectorThreshold(ctx, projectID, requestBodyLimitGroup, uploadFloorKey, "0"); err != nil {
		t.Fatal(err)
	}
	if got := projectUploadFloorBytes(ctx, st, quietLogger(), projectID); got != 64*1024 {
		t.Fatalf("server 64, project 0: got %d, want the server's", got)
	}
	if err := st.SetProjectDetectorThreshold(ctx, projectID, requestBodyLimitGroup, uploadFloorKey, "-5"); err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	if got := projectUploadFloorBytes(ctx, st, slog.New(slog.NewTextHandler(&logged, nil)), projectID); got != 64*1024 {
		t.Fatalf("invalid stored value: got %d, want the server's floor", got)
	}
	if !strings.Contains(logged.String(), "stored upload speed floor is not valid") {
		t.Fatalf("invalid stored value without a warning; log: %q", logged.String())
	}
}

func TestTheUploadFloorSettingIsRegisteredWithItsRange(t *testing.T) {
	spec, ok := LookupDetectorThresholdSpec("requests", "min_upload_kb_per_s")
	if !ok {
		t.Fatal("requests.min_upload_kb_per_s is not registered")
	}
	if spec.Default != 0 {
		t.Fatalf("default = %v, want 0 (off)", spec.Default)
	}
	for _, good := range []string{"0", "16", "1048576"} {
		if _, err := spec.Parse(good, ""); err != nil {
			t.Errorf("%s refused: %v", good, err)
		}
	}
	for _, bad := range []string{"-1", "1048577", `"16"`, "1.5"} {
		if _, err := spec.Parse(bad, ""); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	SetServerUploadFloor(5 << 20)
	if serverUploadFloor.Load() != int64(uploadFloorMaxKB)*1024 {
		t.Fatalf("an operator floor over the range was not capped: %d", serverUploadFloor.Load())
	}
	SetServerUploadFloor(-3)
	if serverUploadFloor.Load() != 0 {
		t.Fatal("a negative operator floor did not switch it off")
	}
}

// Where the connection's deadline cannot be set (a test recorder, say),
// a slow trickle is still caught by the clock, and the warning says the
// floor ran without its deadline.
func TestATrickleIsCaughtWithoutADeadline(t *testing.T) {
	withFloor(t, 1, 50*time.Millisecond)
	var logged bytes.Buffer
	h := RequestBodyLimit(1024, slog.New(slog.NewTextHandler(&logged, nil)))(echoBody())
	req := httptest.NewRequest(http.MethodPost, "/events", &slowSource{chunks: 6, pause: 40 * time.Millisecond})
	req.ContentLength = 6
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestTimeout {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(logged.String(), "request body slower than the upload speed floor") {
		t.Fatalf("no warning: %q", logged.String())
	}
}

// slowSource returns one byte per read after a pause.
type slowSource struct {
	chunks int
	pause  time.Duration
}

func (s *slowSource) Read(p []byte) (int, error) {
	if s.chunks == 0 {
		return 0, io.EOF
	}
	time.Sleep(s.pause)
	s.chunks--
	p[0] = 'x'
	return 1, nil
}

// The signed-in chain carries the project's floor: a regression that
// drops it from NewAuthChain fails here. A real key gets past the auth
// step; with the project's floor set, a stalled body gets 408.
func TestNewAuthChainIncludesTheUploadFloor(t *testing.T) {
	st, projectID := openLimitStore(t)
	raw, hash, prefix, err := MintAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateAPIKey(context.Background(), &store.APIKey{
		KeyID: "key_upload_floor", ProjectID: projectID, KeyHash: hash, KeyPrefix: prefix,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetProjectDetectorThreshold(context.Background(), projectID, requestBodyLimitGroup, uploadFloorKey, "1"); err != nil {
		t.Fatal(err)
	}
	withFloor(t, 0, 300*time.Millisecond)
	addr := floorServer(t, NewAuthChain(quietLogger(), st, nil)(echoBody()))
	auth := "Authorization: Bearer " + raw + "\r\n"
	status, body, _ := rawPost(t, addr, 10, []string{"x"}, []time.Duration{3 * time.Second}, auth)
	if !strings.HasPrefix(status, "408") {
		t.Fatalf("stalled body with the project's floor: got %s %s", status, body)
	}
	status, body, _ = rawPost(t, addr, 5, []string{"hello"}, []time.Duration{0}, auth)
	if !strings.HasPrefix(status, "200") {
		t.Fatalf("fast body: got %s %s", status, body)
	}
}

// deadlineWriter records every read deadline http.ResponseController
// sets through it.
type deadlineWriter struct {
	http.ResponseWriter
	set []time.Time
}

func (d *deadlineWriter) SetReadDeadline(t time.Time) error {
	d.set = append(d.set, t)
	return nil
}

// The deadline is cleared in the read that brings in the last declared
// byte, before any read that returns the end: Go's server starts its own
// read of the connection once the body ends, and a deadline left set
// then could cut that read and cancel the handler's context.
func TestTheDeadlineIsClearedWithTheLastDeclaredByte(t *testing.T) {
	dw := &deadlineWriter{ResponseWriter: httptest.NewRecorder()}
	f := newFloorReader(dw, strings.NewReader("0123456789"), 1024, 10)
	buf := make([]byte, 10)
	if _, err := io.ReadFull(f, buf); err != nil {
		t.Fatal(err)
	}
	if len(dw.set) == 0 || !dw.set[len(dw.set)-1].IsZero() {
		t.Fatalf("after the last declared byte the deadline is %v, want cleared", dw.set)
	}
	// With no declared length, the end of the body clears it.
	dw = &deadlineWriter{ResponseWriter: httptest.NewRecorder()}
	f = newFloorReader(dw, strings.NewReader("0123456789"), 1024, -1)
	if _, err := io.ReadAll(f); err != nil {
		t.Fatal(err)
	}
	if !dw.set[len(dw.set)-1].IsZero() {
		t.Fatalf("after the end of the body the deadline is %v, want cleared", dw.set)
	}
}

func TestTheOperatorFloorIsReadStrictly(t *testing.T) {
	for raw, want := range map[string]int{"16": 16, " 16 ": 16, "0": 0, "1048576": 1048576} {
		if got, err := ParseUploadFloor(raw); err != nil || got != want {
			t.Errorf("%q: got %d, %v; want %d", raw, got, err, want)
		}
	}
	for _, raw := range []string{"16abc", "1.5", "0x10", "-1", "1048577", "", "sixteen"} {
		if got, err := ParseUploadFloor(raw); err == nil {
			t.Errorf("%q accepted as %d", raw, got)
		}
	}
}

// A compressed body refused for its size is still closed: an unclosed
// zstd decoder keeps its goroutines, and each oversized upload left
// some behind until the middleware closed the body on every path.
func TestARefusedCompressedBodyLeavesNoDecoderRunning(t *testing.T) {
	h := chain(decompressMiddleware(), bodyLimitMiddleware(func(*http.Request) int64 { return 1024 }, quietLogger()))(echoBody())
	addr := floorServer(t, h)
	raw := make([]byte, 4<<20)
	for i := range raw {
		raw[i] = byte(i*7919 + i/13)
	}
	var zs bytes.Buffer
	zw, err := zstd.NewWriter(&zs)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = zw.Write(raw)
	_ = zw.Close()
	zstdFrames := func() int {
		buf := make([]byte, 4<<20)
		n := runtime.Stack(buf, true)
		return bytes.Count(buf[:n], []byte("klauspost/compress/zstd"))
	}
	before := zstdFrames()
	for range 20 {
		req, _ := http.NewRequest("POST", "http://"+addr+"/events", bytes.NewReader(zs.Bytes()))
		req.Header.Set("Content-Encoding", "zstd")
		req.Close = true
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("got %d, want 413", resp.StatusCode)
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for zstdFrames() > before && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if after := zstdFrames(); after > before {
		t.Fatalf("zstd decoder frames in goroutine stacks: %d before, %d after 20 refused uploads", before, after)
	}
}

// A compressed body refused for its size, from a client that then
// stops sending, is answered at once: closing the body must not wait
// for the rest of it. No floor is set here, so nothing else would cut
// the wait short.
func TestARefusedCompressedBodyIsAnsweredWithoutWaitingForTheRest(t *testing.T) {
	h := chain(decompressMiddleware(), bodyLimitMiddleware(func(*http.Request) int64 { return 1024 }, quietLogger()))(echoBody())
	addr := floorServer(t, h)
	// 1 MB that compresses poorly, so zstd writes it as several blocks:
	// zstd hands back nothing of a block until all of it has arrived,
	// and the first blocks are complete well before the stall.
	plain := make([]byte, 1<<20)
	for i := range plain {
		plain[i] = byte(i*7919 + i/13 + i*i)
	}
	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	_, _ = gw.Write(plain)
	_ = gw.Close()
	var zs bytes.Buffer
	zw, err := zstd.NewWriter(&zs)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = zw.Write(plain)
	_ = zw.Close()
	for enc, whole := range map[string][]byte{"gzip": gz.Bytes(), "zstd": zs.Bytes()} {
		// Everything but the last byte, then a 3 second stall: the
		// decoded part is already over the limit.
		cut := len(whole) - 1
		status, body, took := rawPost(t, addr, len(whole), []string{string(whole[:cut]), string(whole[cut:])},
			[]time.Duration{0, 3 * time.Second}, "Content-Encoding: "+enc+"\r\n")
		if !strings.HasPrefix(status, "413") || took > 1500*time.Millisecond {
			t.Errorf("%s: got %s %s after %v, want 413 at once", enc, status, body, took)
		}
	}
}

// A compressed body read to its end is closed without touching the
// read deadline. Setting it would cut the server's own read of the
// connection after the body and cancel the request's context while the
// outer middleware (the request log, say) is still using it.
func TestACompressedBodyReadInFullLeavesTheContextAlone(t *testing.T) {
	ctxErr := make(chan error, 1)
	outer := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r)
			time.Sleep(100 * time.Millisecond)
			ctxErr <- r.Context().Err()
		})
	}
	h := outer(chain(decompressMiddleware(), bodyLimitMiddleware(func(*http.Request) int64 { return 1 << 20 }, quietLogger()))(echoBody()))
	addr := floorServer(t, h)
	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	_, _ = gw.Write([]byte("hello world"))
	_ = gw.Close()
	status, body, _ := rawPost(t, addr, gz.Len(), []string{gz.String()}, []time.Duration{0}, "Content-Encoding: gzip\r\n")
	if !strings.HasPrefix(status, "200") || !strings.Contains(body, `"read":11`) {
		t.Fatalf("got %s %s", status, body)
	}
	select {
	case err := <-ctxErr:
		if err != nil {
			t.Fatalf("the request context was cancelled after a full read: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the outer middleware never finished")
	}
}

// The hosted service's floor is set in fly.toml under the name the
// server reads, as a value the server accepts: the website states it
// (16 KB per second), and a renamed variable or a typo would switch the
// floor off with only a warning in the log.
func TestTheHostedServiceSetsAValidFloor(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "fly.toml"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(UploadFloorEnv()) + `\s*=\s*"([^"]*)"`).FindSubmatch(raw)
	if m == nil {
		t.Fatalf("fly.toml does not set %s", UploadFloorEnv())
	}
	kb, err := ParseUploadFloor(string(m[1]))
	if err != nil || kb != 16 {
		t.Fatalf("fly.toml sets %s = %q: got %d, %v; the website states 16", UploadFloorEnv(), m[1], kb, err)
	}
}
