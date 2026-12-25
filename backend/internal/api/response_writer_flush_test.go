package api

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// flushWrappers builds each response writer wrapper the backend has,
// by type name. TestEveryResponseWriterWrapperFlushesToTheConnection
// fails when the backend gains a wrapper that is not listed here, so a
// new one cannot skip the socket test below.
var flushWrappers = map[string]func(http.ResponseWriter) http.ResponseWriter{ // max: one entry per wrapper type in the backend
	"captureResponseWriter": func(w http.ResponseWriter) http.ResponseWriter {
		return &captureResponseWriter{ResponseWriter: w, status: http.StatusOK}
	},
	"statusRecorder": func(w http.ResponseWriter) http.ResponseWriter {
		return &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	},
	"cutAnswer": func(w http.ResponseWriter) http.ResponseWriter {
		return &cutAnswer{ResponseWriter: w, acct: newMemAccount("proj_flush")}
	},
	"decodedBodyAnswer": func(w http.ResponseWriter) http.ResponseWriter {
		return &decodedBodyAnswer{ResponseWriter: w, ended: new(bool)}
	},
}

// wrapperMethods reads every non-test source file of the backend and
// returns, for each struct that embeds http.ResponseWriter, the names
// of its methods and whether any of them asks the writer it wraps for
// http.Flusher with a type check.
func wrapperMethods(t *testing.T) (methods map[string]map[string]bool, asksFlusher map[string]string) {
	t.Helper()
	root := filepath.Join("..", "..")
	wrappers := map[string]bool{}       // max: one entry per wrapper type
	all := map[string]map[string]bool{} // max: one entry per type with methods in the backend
	asksFlusher = map[string]string{}   // max: one entry per wrapper type
	fset := token.NewFileSet()
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if name := info.Name(); name == "node_modules" || name == ".venv" || name == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, 0)
		if perr != nil {
			return perr
		}
		// Types are told apart by their directory, so two packages may
		// each have a type of one name.
		dir := filepath.Dir(path) + "."
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok {
						continue
					}
					st, ok := ts.Type.(*ast.StructType)
					if !ok {
						continue
					}
					for _, field := range st.Fields.List {
						sel, ok := field.Type.(*ast.SelectorExpr)
						if ok && len(field.Names) == 0 && sel.Sel.Name == "ResponseWriter" {
							if x, ok := sel.X.(*ast.Ident); ok && x.Name == "http" {
								wrappers[dir+ts.Name.Name] = true
							}
						}
					}
				}
			case *ast.FuncDecl:
				if d.Recv == nil || len(d.Recv.List) != 1 {
					continue
				}
				recv := d.Recv.List[0].Type
				if star, ok := recv.(*ast.StarExpr); ok {
					recv = star.X
				}
				id, ok := recv.(*ast.Ident)
				if !ok {
					continue
				}
				key := dir + id.Name
				if all[key] == nil {
					all[key] = map[string]bool{} // max: one entry per method of the type
				}
				all[key][d.Name.Name] = true
				if d.Body == nil {
					continue
				}
				ast.Inspect(d.Body, func(n ast.Node) bool {
					ta, ok := n.(*ast.TypeAssertExpr)
					if !ok || ta.Type == nil {
						return true
					}
					if sel, ok := ta.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "Flusher" {
						asksFlusher[key] = fmt.Sprintf("%s (%s)", d.Name.Name, fset.Position(ta.Pos()))
					}
					return true
				})
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	methods = map[string]map[string]bool{} // max: one entry per wrapper type
	asks := map[string]string{}            // max: one entry per wrapper type
	for key := range wrappers {
		name := key[strings.LastIndex(key, ".")+1:]
		if methods[name] != nil {
			t.Fatalf("two response writer wrappers are named %s; flushWrappers tells them apart by name", name)
		}
		methods[name] = all[key]
		if methods[name] == nil {
			methods[name] = map[string]bool{} // max: none; the type has no methods
		}
		if where, ok := asksFlusher[key]; ok {
			asks[name] = where
		}
	}
	return methods, asks
}

// Every response writer wrapper lets a flush reach the connection,
// whichever wrappers sit above and beneath it and whichever way the
// handler asks for the flush. The stop stream once sent nothing until
// a stop arrived: the wrapper closest to the handler asked only the
// wrapper beneath it for http.Flusher, that one had no Flush, and the
// stream's status line, headers and keepalives stayed in the server's
// buffer. A test that stacked the wrappers in one order on a recorder
// did not see it; this one stacks them in every order on a real
// socket, and reads the source so a wrapper added later is held to it.
func TestEveryResponseWriterWrapperFlushesToTheConnection(t *testing.T) {
	methods, asksFlusher := wrapperMethods(t)
	var names []string
	for name, has := range methods {
		names = append(names, name)
		for _, want := range []string{"Unwrap", "Flush", "FlushError"} {
			if !has[want] {
				t.Errorf("%s wraps http.ResponseWriter without %s: a flush through it may never reach the connection", name, want)
			}
		}
		if _, listed := flushWrappers[name]; !listed {
			t.Errorf("%s wraps http.ResponseWriter and is not in flushWrappers: add it, so the socket test covers it", name)
		}
	}
	for name, where := range asksFlusher {
		t.Errorf("%s asks the writer it wraps for http.Flusher in %s: that writer may be a wrapper without Flush; flush through http.NewResponseController, which follows Unwrap", name, where)
	}
	if len(methods) != len(flushWrappers) {
		t.Fatalf("the backend has %d response writer wrappers and flushWrappers lists %d", len(methods), len(flushWrappers))
	}
	sort.Strings(names)

	// Every stacking order of every non-empty choice of the wrappers:
	// each alone, each pair both ways, all of them in each order.
	var orders [][]string
	var build func(stack []string, left []string)
	build = func(stack []string, left []string) {
		if len(stack) > 0 {
			orders = append(orders, append([]string(nil), stack...))
		}
		for i, name := range left {
			rest := append(append([]string(nil), left[:i]...), left[i+1:]...)
			build(append(stack, name), rest)
		}
	}
	build(nil, names)
	if len(names) == 3 && len(orders) != 15 {
		t.Fatalf("built %d stacking orders of three wrappers, want 15", len(orders))
	}

	asks := map[string]func(http.ResponseWriter) error{ // max: the two ways a handler flushes
		"through a ResponseController": func(w http.ResponseWriter) error {
			return http.NewResponseController(w).Flush()
		},
		"through http.Flusher": func(w http.ResponseWriter) error {
			f, ok := w.(http.Flusher)
			if !ok {
				return fmt.Errorf("%T is not an http.Flusher", w)
			}
			f.Flush()
			return nil
		},
	}
	for _, order := range orders {
		for how, flush := range asks {
			// order[0] is outermost; the handler sees the last.
			t.Run(strings.Join(order, " over ")+", "+how, func(t *testing.T) {
				flushReachesTheSocket(t, order, flush)
			})
		}
	}
}

// flushReachesTheSocket serves one request through the wrappers on a
// real connection. The handler writes a few bytes, flushes, and then
// waits; the bytes must be on the wire within a second, while it waits.
func flushReachesTheSocket(t *testing.T, order []string, flush func(http.ResponseWriter) error) {
	release := make(chan struct{})
	flushErr := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, name := range order {
			w = flushWrappers[name](w)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(": first\n\n"))
		flushErr <- flush(w)
		<-release
	}))
	defer srv.Close()
	defer close(release)

	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := fmt.Fprint(conn, "GET / HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-flushErr:
		if err != nil {
			t.Fatalf("the flush was refused: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the handler never flushed")
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(status, "HTTP/1.1 200") {
		t.Fatalf("no status line within a second of the flush: %q %v", status, err)
	}
	var seen strings.Builder
	for !strings.Contains(seen.String(), ": first") {
		line, err := br.ReadString('\n')
		seen.WriteString(line)
		if err != nil {
			t.Fatalf("the flushed bytes did not arrive within a second; got %q (%v)", seen.String(), err)
		}
	}
}

// An answer that was replaced by the "try again" reply was written
// whole already: flushing it sends nothing of the handler's, and is
// not an error even over a writer that cannot flush.
func TestAReplacedAnswerFlushesNothing(t *testing.T) {
	under := &countingWriter{header: http.Header{}}
	c := &cutAnswer{ResponseWriter: under, acct: newMemAccount("proj_flush"), wrote: true, replaced: true}
	if err := c.FlushError(); err != nil {
		t.Errorf("flushing a replaced answer reported %v", err)
	}
	c.Flush()
	if under.flushes != 0 {
		t.Errorf("a replaced answer was flushed %d times", under.flushes)
	}
	// Not replaced, the same writer is flushed once for each call.
	c = &cutAnswer{ResponseWriter: under, acct: newMemAccount("proj_flush")}
	if err := c.FlushError(); err != nil {
		t.Errorf("flushing reported %v", err)
	}
	c.Flush()
	if under.flushes != 2 {
		t.Errorf("the writer beneath was flushed %d times, want 2", under.flushes)
	}
	// Each wrapper reports a writer beneath that cannot flush.
	for name, wrap := range flushWrappers {
		w := wrap(noFlushWriter{httptest.NewRecorder()})
		fe, ok := w.(interface{ FlushError() error })
		if !ok {
			t.Errorf("%s has no FlushError", name)
			continue
		}
		if fe.FlushError() == nil {
			t.Errorf("%s reported a flush that could not reach the connection as done", name)
		}
	}
}

// countingWriter counts the flushes that reach it.
type countingWriter struct {
	header  http.Header
	flushes int
}

func (c *countingWriter) Header() http.Header         { return c.header }
func (c *countingWriter) Write(b []byte) (int, error) { return len(b), nil }
func (c *countingWriter) WriteHeader(int)             {}
func (c *countingWriter) Flush()                      { c.flushes++ }

// noFlushWriter hides the Flush of the writer it holds.
type noFlushWriter struct{ w http.ResponseWriter }

func (n noFlushWriter) Header() http.Header         { return n.w.Header() }
func (n noFlushWriter) Write(b []byte) (int, error) { return n.w.Write(b) }
func (n noFlushWriter) WriteHeader(code int)        { n.w.WriteHeader(code) }
