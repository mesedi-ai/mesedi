package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"mesedi/backend/internal/store"
)

// echoBody is the handler under every limit test: it answers 200 with
// the number of bytes it read and the read error, if any.
func echoBody() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		writeJSON(w, http.StatusOK, map[string]any{"read": len(b), "error": msg})
	})
}

func postBody(h http.Handler, body io.Reader, contentLength int64) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/events", body)
	req.ContentLength = contentLength
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// withProjectContext serves h as a signed-in request of projectID.
func withProjectContext(projectID string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(withProjectID(r.Context(), projectID)))
	})
}

func TestRequestBodyLimitPassesABodyAtTheLimit(t *testing.T) {
	h := RequestBodyLimit(1024, quietLogger())(echoBody())
	rec := postBody(h, bytes.NewReader(make([]byte, 1024)), 1024)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"read":1024`) {
		t.Fatalf("a body exactly at the limit: got %d %s", rec.Code, rec.Body.String())
	}
}

func TestRequestBodyLimitRefusesABodyOneByteOver(t *testing.T) {
	h := RequestBodyLimit(1024, quietLogger())(echoBody())
	// Declared length unknown (-1), as after decompression: the limit
	// must come from counting, not from the header.
	rec := postBody(h, bytes.NewReader(make([]byte, 1025)), -1)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("one byte over: got %d %s, want 413", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "requests.body_limit_mb") {
		t.Fatalf("the refusal must name the setting that raises the limit: %s", rec.Body.String())
	}
}

func TestRequestBodyLimitRefusesADeclaredOversizeBodyWithoutReadingIt(t *testing.T) {
	h := RequestBodyLimit(1024, quietLogger())(echoBody())
	rec := postBody(h, errReader{errors.New("the body must not be read")}, 4096)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("declared 4096 against 1024: got %d %s", rec.Code, rec.Body.String())
	}
}

func TestRequestBodyLimitOfZeroPassesEverything(t *testing.T) {
	// A limit of 0 is a signed-in project's setting; signed-out requests
	// only reach the sign-up routes, which keep their 1 MB limit.
	h := withProjectContext("proj_limit_off", RequestBodyLimit(0, quietLogger())(echoBody()))
	rec := postBody(h, bytes.NewReader(make([]byte, 3<<20)), -1)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"read":3145728`) {
		t.Fatalf("limit switched off: got %d %s", rec.Code, rec.Body.String())
	}
}

func TestRequestBodyLimitKeepsTheReadErrorForTheHandler(t *testing.T) {
	h := RequestBodyLimit(1024, quietLogger())(echoBody())
	body := io.MultiReader(strings.NewReader("abc"), errReader{errors.New("corrupt stream")})
	rec := postBody(h, body, -1)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "corrupt stream") ||
		!strings.Contains(rec.Body.String(), `"read":3`) {
		t.Fatalf("the handler must see the same bytes and then the same error: %d %s", rec.Code, rec.Body.String())
	}
}

func TestWriteBodyTooLargeNamesTheLimit(t *testing.T) {
	rec := httptest.NewRecorder()
	writeBodyTooLarge(rec, SignedInRequestBodyLimit)
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "8 MB") {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
	if formatBodyLimit(1500) != "1500 byte" || formatBodyLimit(PublicRequestBodyLimit) != "1 MB" {
		t.Fatal("formatBodyLimit")
	}
}

func openLimitStore(t *testing.T) (*store.SQLiteStore, string) {
	t.Helper()
	st, err := store.OpenSQLite(":memory:", quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	projectID := "proj_body_limit"
	if err := st.CreateProject(context.Background(), &store.Project{
		ProjectID: projectID, Name: "limit", Tier: "production", OwnerUserID: "owner-1",
		OwnerEmail: "limit@example.test", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkEmailVerified(context.Background(), "limit@example.test", "test"); err != nil {
		t.Fatal(err)
	}
	return st, projectID
}

// withBodyCeiling sets the operator's size ceiling for one test.
func withBodyCeiling(t *testing.T, mb int) {
	t.Helper()
	prev := serverBodyCeiling.Load()
	SetBodyCeilingMB(mb)
	t.Cleanup(func() { serverBodyCeiling.Store(prev) })
}

// With no ceiling (the operator set 0), a project's setting stands as
// before the ceiling existed, 0 switching the limit off.
func TestProjectBodyLimitBytesReadsTheSetting(t *testing.T) {
	withBodyCeiling(t, 0)
	st, projectID := openLimitStore(t)
	ctx := context.Background()
	if got := projectBodyLimitBytes(ctx, st, quietLogger(), projectID); got != SignedInRequestBodyLimit {
		t.Fatalf("no setting: got %d, want the 8 MB default", got)
	}
	for value, want := range map[string]int64{"1": 1 << 20, "64": 64 << 20, "0": 0} {
		if err := st.SetProjectDetectorThreshold(ctx, projectID, requestBodyLimitGroup, requestBodyLimitKey, value); err != nil {
			t.Fatal(err)
		}
		if got := projectBodyLimitBytes(ctx, st, quietLogger(), projectID); got != want {
			t.Fatalf("setting %s: got %d, want %d", value, got, want)
		}
	}
	// A stored value outside the range (written before a bound changed,
	// say) falls back to the default, never to no limit.
	if err := st.SetProjectDetectorThreshold(ctx, projectID, requestBodyLimitGroup, requestBodyLimitKey, "99999"); err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	if got := projectBodyLimitBytes(ctx, st, slog.New(slog.NewTextHandler(&logged, nil)), projectID); got != SignedInRequestBodyLimit {
		t.Fatalf("out-of-range stored value: got %d, want the default", got)
	}
	if !strings.Contains(logged.String(), "stored request body limit is not valid") {
		t.Fatalf("out-of-range stored value fell back without a warning; log: %q", logged.String())
	}
	if got := projectBodyLimitBytes(ctx, st, quietLogger(), ""); got != SignedInRequestBodyLimit {
		t.Fatalf("no project: got %d, want the default", got)
	}
}

func TestTheBodyLimitSettingIsRegisteredWithItsRange(t *testing.T) {
	spec, ok := LookupDetectorThresholdSpec("requests", "body_limit_mb")
	if !ok {
		t.Fatal("requests.body_limit_mb is not registered")
	}
	if spec.Default != 8 {
		t.Fatalf("default = %v, want 8", spec.Default)
	}
	withBodyCeiling(t, 0)
	for _, good := range []string{"0", "1", "1024"} {
		if _, err := spec.Parse(good, ""); err != nil {
			t.Errorf("%s refused: %v", good, err)
		}
	}
	for _, bad := range []string{"-1", "1025", `"8"`, "8.5"} {
		if _, err := spec.Parse(bad, ""); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

// The limit applies after decompression: a small zstd upload that
// unpacks past the project's limit is refused, and the same upload
// passes once the project raises its limit.
func TestProjectRequestBodyLimitCountsTheDecompressedSize(t *testing.T) {
	st, projectID := openLimitStore(t)
	ctx := context.Background()
	if err := st.SetProjectDetectorThreshold(ctx, projectID, requestBodyLimitGroup, requestBodyLimitKey, "1"); err != nil {
		t.Fatal(err)
	}
	var compressed bytes.Buffer
	zw, err := zstd.NewWriter(&compressed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write(make([]byte, 2<<20)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if compressed.Len() >= 1<<20 {
		t.Fatalf("test setup: the compressed body (%d bytes) must be under the limit", compressed.Len())
	}
	h := chain(decompressMiddleware(), projectRequestBodyLimit(st, quietLogger()))(echoBody())
	send := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/events", bytes.NewReader(compressed.Bytes()))
		req.Header.Set("Content-Encoding", EncodingZstd)
		req = req.WithContext(context.WithValue(req.Context(), ctxKeyProjectID, projectID))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := send(); rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "1 MB") {
		t.Fatalf("2 MB unpacked against a 1 MB limit: got %d %s", rec.Code, rec.Body.String())
	}
	if err := st.SetProjectDetectorThreshold(ctx, projectID, requestBodyLimitGroup, requestBodyLimitKey, "4"); err != nil {
		t.Fatal(err)
	}
	if rec := send(); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"read":2097152`) {
		t.Fatalf("after raising the limit to 4 MB: got %d %s", rec.Code, rec.Body.String())
	}
}

// The signed-in chain carries the limit: a regression that drops it
// from NewAuthChain fails here, not only in the live suite. A real key
// gets past the auth step, a body one byte over the default is
// refused, and one at the default reaches the handler.
func TestNewAuthChainIncludesTheBodyLimit(t *testing.T) {
	st, projectID := openLimitStore(t)
	raw, hash, prefix, err := MintAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateAPIKey(context.Background(), &store.APIKey{
		KeyID: "key_body_limit", ProjectID: projectID, KeyHash: hash, KeyPrefix: prefix,
	}); err != nil {
		t.Fatal(err)
	}
	h := NewAuthChain(quietLogger(), st, nil)(echoBody())
	send := func(n int64) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/events", bytes.NewReader(make([]byte, n)))
		req.ContentLength = -1
		req.Header.Set("Authorization", "Bearer "+raw)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := send(SignedInRequestBodyLimit + 1); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("one byte over the default: got %d %s, want 413", rec.Code, rec.Body.String())
	}
	if rec := send(SignedInRequestBodyLimit); rec.Code != http.StatusOK {
		t.Fatalf("at the default: got %d %s, want 200", rec.Code, rec.Body.String())
	}
}
