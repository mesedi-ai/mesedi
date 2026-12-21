package store

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"strings"
	"testing"
	"time"
)

// The monthly failure count finishes on a database that already holds
// failure groups. On SQLite, with its one connection, it used to write
// while its own read still held that connection, and every database
// request hung behind it.
func TestTheMonthlyFailureCountFinishesWithGroupsSaved(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			proj, run, now := refusalFixture(t, c.st)
			if _, err := c.st.GroupCrashedExecution(context.Background(), run, proj, "Traceback: boom"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
			period := start.Format("2006-01")
			written, err := c.st.AggregateFailureClassesForMonth(ctx, period, start, start.AddDate(0, 1, 0))
			if err != nil {
				t.Fatalf("monthly count: %v", err)
			}
			if written < 1 {
				t.Fatalf("wrote %d classes, want at least the crash", written)
			}
			rows, err := c.st.ListFailureClassAggregates(ctx, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range rows {
				if r.PeriodYearMonth == period && r.FailureClass == FailureClassCrashes && r.FailureGroupsCount >= 1 {
					return
				}
			}
			t.Fatalf("no crash count saved for %s: %+v", period, rows)
		})
	}
}

// No loop over an open read in the store touches the database again:
// on SQLite's single connection that waits forever for itself. Parsed
// from the source, so a new loop cannot bring the hang back.
func TestNoReadLoopInTheStoreUsesTheDatabase(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	usesDB := func(e ast.Expr) bool {
		sel, ok := e.(*ast.SelectorExpr)
		return ok && sel.Sel.Name == "db"
	}
	for _, pkg := range pkgs {
		for _, f := range pkg.Files {
			ast.Inspect(f, func(n ast.Node) bool {
				loop, ok := n.(*ast.ForStmt)
				if !ok {
					return true
				}
				call, ok := loop.Cond.(*ast.CallExpr)
				if !ok {
					return true
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); !ok || sel.Sel.Name != "Next" {
					return true
				}
				ast.Inspect(loop.Body, func(m ast.Node) bool {
					c, ok := m.(*ast.CallExpr)
					if !ok {
						return true
					}
					if sel, ok := c.Fun.(*ast.SelectorExpr); ok && usesDB(sel.X) {
						t.Errorf("%s: database used inside a loop over an open read", fset.Position(c.Pos()))
					}
					for _, a := range c.Args {
						if usesDB(a) {
							t.Errorf("%s: database passed on inside a loop over an open read", fset.Position(c.Pos()))
						}
					}
					return true
				})
				return true
			})
		}
	}
}
