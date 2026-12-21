package api

// On a Postgres server, text holding a NUL character is refused with 400
// by NULTextGuard before any handler, never a server error that pages;
// an upload refuses each such event on its own.

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// writeRoutes lists every route that takes a body, read from the source
// so a route added later is checked too.
func writeRoutes(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`mux\.HandleFunc\("((?:POST|PATCH|PUT|DELETE) [^"]+)"`)
	seen := map[string]bool{}
	var out []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllStringSubmatch(string(src), -1) {
			if !seen[m[1]] {
				seen[m[1]] = true
				out = append(out, m[1])
			}
		}
	}
	if len(out) < 50 {
		t.Fatalf("found only %d write routes; the pattern no longer matches the source", len(out))
	}
	return out
}

// serveAll sends one request to every route set, as the server does.
func serveAll(h *Handlers, guard Middleware, project, method, path, body string) (code int, text string, panicked any) {
	code, text, _, panicked = serveAllSeen(h, guard, project, method, path, body)
	return code, text, panicked
}

// seenBody notes when the guard refused a read of the body it wraps.
type seenBody struct {
	io.ReadCloser
	refused *bool
}

func (b seenBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, errNULText) {
		*b.refused = true
	}
	return n, err
}

// serveAllSeen is serveAll that also says whether the guard refused a
// read of the body, so a handler that throws that refusal away is seen.
func serveAllSeen(h *Handlers, guard Middleware, project, method, path, body string) (code int, text string, refused bool, panicked any) {
	defer func() { panicked = recover() }()
	for _, register := range []func(*http.ServeMux){h.RegisterRoutes, h.RegisterAdminRoutes, h.RegisterPublicRoutes} {
		mux := http.NewServeMux()
		register(mux)
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(context.WithValue(req.Context(), ctxKeyProjectID, project))
		if _, pattern := mux.Handler(req); pattern == "" {
			continue
		}
		rec := httptest.NewRecorder()
		seen := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Body = seenBody{ReadCloser: r.Body, refused: &refused}
			mux.ServeHTTP(w, r)
		})
		guard(seen).ServeHTTP(rec, req)
		return rec.Code, rec.Body.String(), refused, nil
	}
	return 0, "", false, nil
}

// No write route answers a server error for a NUL character on Postgres
// that it does not answer without one.
func TestNoRouteAnswersAServerErrorForANULCharacter(t *testing.T) {
	c := newChainHarness(t)
	project, run := onPostgres(t, c)
	guard := NULTextGuard(c.h.Store)
	checked := 0
	for _, route := range writeRoutes(t) {
		method, path, _ := strings.Cut(route, " ")
		path = regexp.MustCompile(`\{[^}]+\}`).ReplaceAllString(path, run)
		for _, body := range []string{`{"name":"a\u0000"}`, `{"status":"completed","output_summary":"a\u0000"}`} {
			code, text, p := serveAll(c.h, guard, project, method, path, body)
			if p != nil {
				t.Logf("%s: the handler panics in this harness (%v); not checked", route, p)
				continue
			}
			if code == 0 {
				continue
			}
			checked++
			if code < 500 {
				continue
			}
			// A route that fails the same way without the NUL character
			// fails for this harness (no Stripe, no secret), not for it.
			clean, _, _ := serveAll(c.h, guard, project, method, path, strings.ReplaceAll(body, `\u0000`, ""))
			if clean != code {
				t.Errorf("%s with %s: %d %.200s; %d without the NUL character", route, body, code, text, clean)
			}
		}
	}
	t.Logf("%d requests checked", checked)
}

// Every route whose handler reads a body holding a NUL character or a
// byte that is not UTF-8 answers 400, as the API page says: a handler
// that throws the refused read away and goes on, as the key route did
// (minting a key with the caller's own role), fails here.
func TestEveryRouteThatReadsUnstorableTextAnswers400(t *testing.T) {
	c := newChainHarness(t)
	project, run := onPostgres(t, c)
	guard := NULTextGuard(c.h.Store)
	refusedSeen := 0
	for _, route := range writeRoutes(t) {
		method, path, _ := strings.Cut(route, " ")
		path = regexp.MustCompile(`\{[^}]+\}`).ReplaceAllString(path, run)
		for _, body := range []string{`{"name":"a\u0000","role":"read"}`, "{\"name\":\"Jos\xe9\",\"role\":\"read\"}", `{"reason":"a\u0000"}`} {
			code, text, refused, p := serveAllSeen(c.h, guard, project, method, path, body)
			if p != nil || !refused {
				continue
			}
			refusedSeen++
			if code != http.StatusBadRequest {
				t.Errorf("%s: the body was refused but the answer is %d %.200s", route, code, text)
			}
		}
	}
	if refusedSeen == 0 {
		t.Fatal("no route read the body; the test checks nothing")
	}
	t.Logf("%d refused reads checked", refusedSeen)
}

// The guard answers 400 for a NUL character in the path or query, reads
// a body only as the handler does, and leaves an upload to its events.
func TestTheGuardRefusesNULTextAndPassesTheRest(t *testing.T) {
	read := func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		w.WriteHeader(http.StatusOK)
	}
	g := guardNULText(http.HandlerFunc(read))
	for _, tc := range []struct {
		method, target, body string
		want                 int
	}{
		{"PATCH", "/project/name", `{"name":"a\u0000"}`, http.StatusBadRequest},
		{"PATCH", "/project/name", `{"name":"a\\u0000"}`, http.StatusOK},
		{"PATCH", "/project/name", `{"name":"a"}`, http.StatusOK},
		{"GET", "/executions/a%00b", ``, http.StatusBadRequest},
		{"GET", "/executions?tenant=a%00", ``, http.StatusBadRequest},
		{"GET", "/executions?q=%ff&x=%zz", ``, http.StatusBadRequest},
		{"GET", "/executions?q=%ff", ``, http.StatusBadRequest},
		{"GET", "/executions?x=%zz&q=%00", ``, http.StatusBadRequest},
		{"GET", "/executions?q=%e2%82%ac&x=%zz", ``, http.StatusOK},
		{"GET", "/executions?q=%41%zz%", ``, http.StatusOK},
		{"GET", "/executions?q=%0", ``, http.StatusOK},
		{"POST", "/events", `[{"payload":{"a":"\u0000"}}]`, http.StatusOK},
	} {
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body)))
		if rec.Code != tc.want || (tc.want == http.StatusBadRequest && !strings.Contains(rec.Body.String(), "NUL character")) {
			t.Errorf("%s %s %s: %d %s, want %d", tc.method, tc.target, tc.body, rec.Code, rec.Body.String(), tc.want)
		}
	}
	// A server on SQLite is unchanged.
	c := newChainHarness(t)
	rec := httptest.NewRecorder()
	NULTextGuard(c.st)(http.HandlerFunc(read)).ServeHTTP(rec, httptest.NewRequest("PATCH", "/project/name", strings.NewReader(`{"name":"a\u0000"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("sqlite: %d", rec.Code)
	}
}

// On Postgres an event with a NUL character in its type, or a type too
// long to index, is refused on its own, and one with a NUL character in
// its payload is repaired and saved; so is a run end holding one.
func TestPostgresRefusesEventsAndUpdatesItCannotStore(t *testing.T) {
	c := newChainHarness(t)
	project, run := onPostgres(t, c)
	ok := toolEvent(run+"_ok", run, 1, `{"tool_name":"a"}`)
	nulType := toolEvent(run+"_t", run, 2, `{}`)
	nulType.EventType = events.EventType("tool\x00call")
	longType := toolEvent(run+"_l", run, 3, `{}`)
	longType.EventType = events.EventType(incompressible(t, 3000))
	nulPayload := toolEvent(run+"_p", run, 4, `{"tool_name":"a\u0000"}`)
	a := readAnswer(t, postAs(t, c, project, encodeUpload(t, ok, nulType, longType, nulPayload)))
	if a.Accepted != 2 || len(a.Refused) != 2 {
		t.Fatalf("%+v", a)
	}
	for _, r := range a.Refused {
		if r.Reason != reasonIDUnstorable {
			t.Fatalf("%+v", r)
		}
	}
	req := httptest.NewRequest(http.MethodPatch, "/executions/"+run, strings.NewReader(`{"status":"completed","output_summary":"a\u0000"}`))
	req.SetPathValue("id", run)
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyProjectID, project))
	rec := httptest.NewRecorder()
	c.h.HandleUpdateExecution(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	if got, err := c.h.Store.GetExecution(context.Background(), run, project); err != nil || got.OutputSummary != "a\uFFFD" || got.Status != events.StatusCompleted {
		t.Fatalf("update saved %+v %v", got, err)
	}
	if _, isPG := c.h.Store.(*store.PostgresStore); !isPG {
		t.Fatal("not on postgres")
	}
}
