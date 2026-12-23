package api

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strings"
	"testing"
)

// The guard that keeps the end-of-run checks honest about database
// errors (run_checks.go): TestEveryRunEndCheckNotesItsStoreErrors.

// runEndChecksRoot is where a run's end-of-run checks start.
const runEndChecksRoot = "runEndChecks"

// checkFuncs returns every function of this package that a run's
// end-of-run checks can reach from runEndChecks by a plain call, by
// name. Work started with a go statement is left out: it runs after
// the checks, on its own context (the webhook deliveries).
func checkFuncs(t *testing.T) (map[string]*ast.FuncDecl, *token.FileSet) {
	t.Helper()
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	decls := map[string]*ast.FuncDecl{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			key := fd.Name.Name
			if fd.Recv != nil {
				if recvTypeName(fd.Recv.List[0].Type) != "Handlers" {
					continue
				}
				key = "h." + key
			}
			decls[key] = fd
		}
	}
	reached := map[string]*ast.FuncDecl{}
	var visit func(key string)
	visit = func(key string) {
		fd, ok := decls[key]
		if !ok || reached[key] != nil {
			return
		}
		reached[key] = fd
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.GoStmt:
				return false
			case *ast.CallExpr:
				switch fun := x.Fun.(type) {
				case *ast.Ident:
					visit(fun.Name)
				case *ast.SelectorExpr:
					if id, ok := fun.X.(*ast.Ident); ok && id.Name == "h" {
						visit("h." + fun.Sel.Name)
					}
				}
			}
			return true
		})
	}
	visit("h." + runEndChecksRoot)
	if len(reached) < 10 {
		t.Fatalf("only %d functions reached from %s: the walk is broken", len(reached), runEndChecksRoot)
	}
	return reached, fset
}

func recvTypeName(e ast.Expr) string {
	if s, ok := e.(*ast.StarExpr); ok {
		e = s.X
	}
	if id, ok := e.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

// storeErrorSites walks the reached functions and returns, for every
// call that can fail on the database, a line saying what is wrong with
// how its error is handled; none when every one is noted.
//
// A call can fail on the database when it is a method of the store
// (h.Store.X, or x.X for a parameter x of a store type), or a reached
// function that hands such an error back to its caller. Its error must
// be given a name and then, in the same function and after the call,
// be passed to noteCheckError, or to h.maybeFireWebhook as the grouping
// error (which notes it), or be handed back to the caller.
func storeErrorSites(t *testing.T, reached map[string]*ast.FuncDecl, fset *token.FileSet) []string {
	t.Helper()
	type site struct {
		fn   string
		call *ast.CallExpr
		what string
	}
	// passesOn: reached functions that hand a database error back.
	passesOn := map[string]bool{}
	var problems []string
	total := 0
	for round := 0; round < 10; round++ {
		problems = problems[:0]
		total = 0
		grew := false
		for key, fd := range reached {
			storeParams := map[string]bool{}
			for _, p := range fd.Type.Params.List {
				if sel, ok := p.Type.(*ast.SelectorExpr); ok {
					if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "store" {
						for _, n := range p.Names {
							storeParams[n.Name] = true
						}
					}
				}
			}
			isStoreExpr := func(e ast.Expr) bool {
				switch x := e.(type) {
				case *ast.SelectorExpr:
					id, ok := x.X.(*ast.Ident)
					return ok && id.Name == "h" && x.Sel.Name == "Store"
				case *ast.Ident:
					return storeParams[x.Name]
				}
				return false
			}
			canFail := func(c *ast.CallExpr) (string, bool) {
				switch fun := c.Fun.(type) {
				case *ast.SelectorExpr:
					if isStoreExpr(fun.X) {
						if storeCallsWithoutError[fun.Sel.Name] {
							return "", false
						}
						return "Store." + fun.Sel.Name, true
					}
					if id, ok := fun.X.(*ast.Ident); ok && id.Name == "h" && passesOn["h."+fun.Sel.Name] {
						return "h." + fun.Sel.Name, true
					}
				case *ast.Ident:
					if passesOn[fun.Name] {
						return fun.Name, true
					}
				}
				return "", false
			}
			// Every node's parent, to see how a call's result is used.
			parents := map[ast.Node]ast.Node{}
			var stack []ast.Node
			ast.Inspect(fd, func(n ast.Node) bool {
				if n == nil {
					stack = stack[:len(stack)-1]
					return true
				}
				if len(stack) > 0 {
					parents[n] = stack[len(stack)-1]
				}
				stack = append(stack, n)
				return true
			})
			inLiteral := func(n ast.Node) bool {
				for p := parents[n]; p != nil; p = parents[p] {
					if _, ok := p.(*ast.FuncLit); ok {
						return true
					}
				}
				return false
			}
			var sites []site
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if _, ok := n.(*ast.GoStmt); ok {
					return false
				}
				if c, ok := n.(*ast.CallExpr); ok {
					if what, ok := canFail(c); ok {
						sites = append(sites, site{key, c, what})
					}
					// The store handed to a function this walk does not
					// read: its database errors would go unseen here.
					for _, a := range c.Args {
						if !isStoreExpr(a) {
							continue
						}
						if id, ok := c.Fun.(*ast.Ident); ok && reached[id.Name] != nil {
							continue
						}
						at := fset.Position(c.Pos())
						src, _ := os.ReadFile(at.Filename)
						callee := string(src[at.Offset:fset.Position(c.Lparen).Offset])
						if !storeHandedTo[callee] {
							problems = append(problems, fmt.Sprintf("%s:%d in %s: the store is handed to %s, which this test does not read",
								at.Filename, at.Line, key, callee))
						}
					}
				}
				return true
			})
			total += len(sites)
			for _, s := range sites {
				at := fset.Position(s.call.Pos())
				where := fmt.Sprintf("%s:%d %s in %s", at.Filename, at.Line, s.what, s.fn)
				assign, ok := parents[s.call].(*ast.AssignStmt)
				if !ok || len(assign.Rhs) != 1 {
					problems = append(problems, where+": its error is not given a name")
					continue
				}
				errID, ok := assign.Lhs[len(assign.Lhs)-1].(*ast.Ident)
				if !ok || errID.Name == "_" {
					problems = append(problems, where+": its error is thrown away")
					continue
				}
				// The note must come before the next database call whose
				// error takes the same name, or it is that call's note.
				until := fd.Body.End()
				for _, other := range sites {
					if other.call.Pos() <= s.call.Pos() || other.call.Pos() >= until {
						continue
					}
					if oa, ok := parents[other.call].(*ast.AssignStmt); ok {
						if oid, ok := oa.Lhs[len(oa.Lhs)-1].(*ast.Ident); ok && oid.Name == errID.Name {
							until = other.call.Pos()
						}
					}
				}
				noted, returned := false, false
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					switch x := n.(type) {
					case *ast.CallExpr:
						if x.Pos() < s.call.End() || x.Pos() >= until || len(x.Args) == 0 {
							return true
						}
						last, ok := x.Args[len(x.Args)-1].(*ast.Ident)
						if !ok || last.Name != errID.Name {
							return true
						}
						switch fun := x.Fun.(type) {
						case *ast.Ident:
							if fun.Name == "noteCheckError" {
								noted = true
							}
						case *ast.SelectorExpr:
							if fun.Sel.Name == "maybeFireWebhook" {
								noted = true
							}
						}
					case *ast.ReturnStmt:
						// Handed back means returned by the function
						// itself, as it is or wrapped by fmt.Errorf: not
						// by a function literal inside it, and not passed
						// on as an argument of another call.
						if x.Pos() < s.call.End() || x.Pos() >= until || inLiteral(x) || inLiteral(s.call) {
							return true
						}
						for _, res := range x.Results {
							if id, ok := res.(*ast.Ident); ok && id.Name == errID.Name {
								returned = true
							}
							if c, ok := res.(*ast.CallExpr); ok {
								if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Errorf" {
									for _, a := range c.Args {
										if id, ok := a.(*ast.Ident); ok && id.Name == errID.Name {
											returned = true
										}
									}
								}
							}
						}
					}
					return true
				})
				if returned && !passesOn[key] {
					passesOn[key] = true
					grew = true
				}
				if !noted && !returned {
					problems = append(problems, where+": its error "+errID.Name+" is neither noted nor handed back")
				}
			}
		}
		if !grew {
			break
		}
	}
	if total < 60 {
		t.Fatalf("only %d database calls found in the checks: the walk is broken", total)
	}
	sort.Strings(problems)
	return problems
}

// storeHandedTo are the functions outside the walk that the checks hand
// the store to, each read by hand: what it does with a database error
// is written beside it. None today.
var storeHandedTo = map[string]bool{}

// storeCallsWithoutError are the store methods the checks call that
// return no error, so there is nothing to note.
var storeCallsWithoutError = map[string]bool{
	"RepairRunText": true,
}

// Every database call a run's end-of-run checks make has its error
// noted, so a run whose checks were interrupted by the database is
// never marked as checked. This reads the source: it walks every
// function the checks reach, and fails naming the call when one is
// added, or changed, without its note.
func TestEveryRunEndCheckNotesItsStoreErrors(t *testing.T) {
	reached, fset := checkFuncs(t)
	for _, p := range storeErrorSites(t, reached, fset) {
		t.Error(p)
	}
}
