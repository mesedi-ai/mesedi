package api

import (
	"bytes"
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"mesedi/backend/internal/store"
)

// The request log, through the stack the server runs: the outer chain,
// the request log, the auth chain and the real routes. It was never
// written, because it read the project and key from a request the auth
// step had copied; and the server's own log line never named the
// project, for the same reason.
func TestTheRequestLogIsWrittenThroughTheServerStack(t *testing.T) {
	ctx := context.Background()
	st := openRolesStore(t)
	if err := st.UpdateProjectTier(ctx, "proj_roles", "team", nil); err != nil {
		t.Fatal(err)
	}
	h := &Handlers{Logger: quietLogger(), Store: st, HaltSubs: NewHaltSubscribers()}
	t.Cleanup(h.DrainDispatches)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	var serverLog bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&serverLog, nil))
	private := (&RequestLogger{Store: st, Logger: quietLogger()}).Middleware(NewAuthChain(quietLogger(), st, nil)(mux))
	root := NewTopChain(logger)(private)

	raw := mintRoleKey(t, st, apiKeyRoleAdmin)
	keys, err := st.ListAPIKeysForProject(ctx, "proj_roles")
	if err != nil || len(keys) != 1 {
		t.Fatalf("%d keys, %v", len(keys), err)
	}
	keyID := keys[0].KeyID
	send := func(path string) int {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer "+raw)
		rec := httptest.NewRecorder()
		root.ServeHTTP(rec, req)
		return rec.Code
	}
	secret := "sk-ant-api03-" + strings.Repeat("A", 93)
	for _, p := range []string{"/executions?limit=1", "/executions/" + secret, "/executions/a%00b%ff"} {
		send(p)
	}

	rows, err := st.ListRequestLog(ctx, store.RequestLogFilter{APIKeyID: keyID})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("%d request log rows, want 3: %+v", len(rows), rows)
	}
	for _, r := range rows {
		if r.ProjectID != "proj_roles" || r.APIKeyID != keyID {
			t.Errorf("row for %s/%s, want proj_roles/%s", r.ProjectID, r.APIKeyID, keyID)
		}
		if strings.Contains(r.Path, secret) {
			t.Errorf("a secret in the path was saved: %q", r.Path)
		}
		if strings.ContainsRune(r.Path, 0) || !utf8.ValidString(r.Path) {
			t.Errorf("text Postgres cannot keep was saved: %q", r.Path)
		}
	}
	if !strings.Contains(serverLog.String(), "project_id=proj_roles") {
		t.Errorf("the server log never names the project:\n%s", serverLog.String())
	}
	if strings.Contains(serverLog.String(), secret) {
		t.Errorf("the server log holds the secret from the path")
	}

	// A Hobby project's requests are not kept.
	if err := st.UpdateProjectTier(ctx, "proj_roles", "hobby", nil); err != nil {
		t.Fatal(err)
	}
	send("/executions?limit=1")
	if again, _ := st.ListRequestLog(ctx, store.RequestLogFilter{APIKeyID: keyID}); len(again) != 3 {
		t.Errorf("%d rows after a Hobby request, want still 3", len(again))
	}
}

// No log line or saved record takes a request's raw path: each goes
// through cleanPath, because they are written before the guard that
// refuses text Postgres cannot keep, and a path can carry a secret.
// Parsed from the source, so a new log line cannot skip it.
func TestNoLogOrRecordTakesARawPath(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	rawPath := func(e ast.Expr) bool {
		sel, ok := e.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Path" {
			return false
		}
		inner, ok := sel.X.(*ast.SelectorExpr)
		return ok && inner.Sel.Name == "URL"
	}
	writers := map[string]bool{"Info": true, "Warn": true, "Error": true, "Debug": true,
		"RecordRateLimit": true, "RecordOversizedPayload": true, "fireAlertWebhook": true}
	for _, pkg := range pkgs {
		for _, f := range pkg.Files {
			ast.Inspect(f, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CallExpr:
					name := ""
					switch fn := x.Fun.(type) {
					case *ast.SelectorExpr:
						name = fn.Sel.Name
					case *ast.Ident:
						name = fn.Name
					}
					if writers[name] {
						for _, a := range x.Args {
							if rawPath(a) {
								t.Errorf("%s: %s takes a raw path", fset.Position(a.Pos()), name)
							}
						}
					}
				case *ast.AssignStmt:
					for i, rhs := range x.Rhs {
						if id, ok := x.Lhs[i].(*ast.Ident); ok && id.Name == "path" && rawPath(rhs) {
							t.Errorf("%s: path holds a raw path", fset.Position(rhs.Pos()))
						}
					}
				}
				return true
			})
		}
	}
}
