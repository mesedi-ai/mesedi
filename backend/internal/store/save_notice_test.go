package store

// The save notice (save_notice.go) on SQLite and, when
// MESEDI_TEST_POSTGRES_DSN is set, on Postgres: every statement that
// changes the database gives the notice first, a refused statement
// changes nothing, a read gives none, and no store file reaches the
// database around it.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// noticeProject is a project row for one test, removed afterwards.
func noticeProject(t *testing.T, c cascadeTarget) string {
	t.Helper()
	id := fmt.Sprintf("proj_notice_%d", time.Now().UnixNano())
	if err := c.st.CreateProject(context.Background(), &Project{ProjectID: id, Name: "before", Tier: "hobby", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.st.DeleteProject(context.Background(), id) })
	return id
}

func projectName(t *testing.T, c cascadeTarget, id string) string {
	t.Helper()
	p, err := c.st.GetProject(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return p.Name
}

// counted is a context whose notice counts its calls and, when refuse
// is set, refuses the save.
func counted(refuse error) (context.Context, *int) {
	calls := 0
	return BeforeSaving(context.Background(), func() error {
		calls++
		return refuse
	}), &calls
}

func TestEveryWayToChangeTheDatabaseGivesTheNoticeFirst(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			db := savingDB{c.db}
			id := noticeProject(t, c)
			rename := func(to string) string {
				return fmt.Sprintf(`UPDATE projects SET name = '%s' WHERE project_id = '%s'`, to, id)
			}
			ways := []struct {
				name string
				run  func(ctx context.Context, to string) error
			}{
				{"ExecContext", func(ctx context.Context, to string) error {
					_, err := db.ExecContext(ctx, rename(to))
					return err
				}},
				{"BeginTx", func(ctx context.Context, to string) error {
					tx, err := db.BeginTx(ctx, nil)
					if err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, rename(to)); err != nil {
						_ = tx.Rollback()
						return err
					}
					return tx.Commit()
				}},
				{"QueryContext", func(ctx context.Context, to string) error {
					rows, err := db.QueryContext(ctx, rename(to)+` RETURNING project_id`)
					if err != nil {
						return err
					}
					for rows.Next() {
					}
					if err := rows.Err(); err != nil {
						return err
					}
					return rows.Close()
				}},
				{"QueryRowContext", func(ctx context.Context, to string) error {
					var got string
					return db.QueryRowContext(ctx, rename(to)+` RETURNING project_id`).Scan(&got)
				}},
			}
			refusal := errors.New("this save is refused")
			for i, w := range ways {
				refused, refusedCalls := counted(refusal)
				err := w.run(refused, "refused")
				if err == nil || *refusedCalls != 1 {
					t.Fatalf("%s with a refusing notice: error %v after %d notice call(s), want an error after one call", w.name, err, *refusedCalls)
				}
				if w.name != "QueryRowContext" && !errors.Is(err, refusal) {
					t.Errorf("%s returned %v, want the notice's own error", w.name, err)
				}
				if got := projectName(t, c, id); got == "refused" {
					t.Fatalf("%s changed the row after its notice refused the save", w.name)
				}
				want := fmt.Sprintf("saved %d", i)
				allowed, allowedCalls := counted(nil)
				if err := w.run(allowed, want); err != nil {
					t.Fatalf("%s: %v", w.name, err)
				}
				if *allowedCalls != 1 {
					t.Errorf("%s gave the notice %d time(s), want once", w.name, *allowedCalls)
				}
				if got := projectName(t, c, id); got != want {
					t.Errorf("%s left the name %q, want %q", w.name, got, want)
				}
			}
		})
	}
}

func TestAReadGivesNoNoticeAndIsNeverRefused(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			db := savingDB{c.db}
			id := noticeProject(t, c)
			ctx, calls := counted(errors.New("this save is refused"))
			one := fmt.Sprintf(`SELECT name FROM projects WHERE project_id = '%s'`, id)
			for _, query := range []string{one, `WITH p AS (` + one + `) SELECT name FROM p`} {
				var name string
				if err := db.QueryRowContext(ctx, query).Scan(&name); err != nil || name != "before" {
					t.Errorf("QueryRowContext read %q, error %v", name, err)
				}
				rows, err := db.QueryContext(ctx, query)
				if err != nil {
					t.Fatalf("QueryContext: %v", err)
				}
				_ = rows.Close()
			}
			if p, err := c.st.GetProject(ctx, id); err != nil || p.Name != "before" {
				t.Errorf("GetProject: %+v, error %v", p, err)
			}
			if *calls != 0 {
				t.Errorf("reads gave the notice %d time(s), want none", *calls)
			}
		})
	}
}

func TestAStoreSaveRefusedByItsNoticeSavesNothing(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			id := noticeProject(t, c)
			refusal := errors.New("this save is refused")
			refused, calls := counted(refusal)
			if err := c.st.UpdateProjectName(refused, id, "after"); !errors.Is(err, refusal) {
				t.Errorf("UpdateProjectName returned %v, want the notice's error", err)
			}
			other := id + "_second"
			err := c.st.CreateProject(refused, &Project{ProjectID: other, Name: "never", Tier: "hobby", CreatedAt: time.Now().UTC()})
			t.Cleanup(func() { _ = c.st.DeleteProject(context.Background(), other) })
			if !errors.Is(err, refusal) {
				t.Errorf("CreateProject returned %v, want the notice's error", err)
			}
			if *calls < 2 {
				t.Errorf("two saves gave the notice %d time(s)", *calls)
			}
			if got := projectName(t, c, id); got != "before" {
				t.Errorf("the refused rename left the name %q", got)
			}
			if _, err := c.st.GetProject(context.Background(), other); !errors.Is(err, ErrNotFound) {
				t.Errorf("the refused project exists (GetProject error %v)", err)
			}
			allowed, allowedCalls := counted(nil)
			if err := c.st.UpdateProjectName(allowed, id, "after"); err != nil {
				t.Fatal(err)
			}
			if *allowedCalls == 0 || projectName(t, c, id) != "after" {
				t.Errorf("an allowed rename gave the notice %d time(s) and left the name %q", *allowedCalls, projectName(t, c, id))
			}
		})
	}
}

// A context made from one that carries a notice keeps it, also when
// the new context no longer ends with the first (the work a request
// leaves running after its answer).
func TestTheNoticeFollowsContextsMadeFromItsOwn(t *testing.T) {
	ctx, calls := counted(nil)
	child, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if err := noticeSaving(child); err != nil || *calls != 1 {
		t.Errorf("a context made from the first gave %d call(s), error %v", *calls, err)
	}
	if err := noticeSaving(context.Background()); err != nil || *calls != 1 {
		t.Errorf("a context with no notice gave %d call(s), error %v", *calls, err)
	}
}

func TestNoticesRunNewestFirstAndEndAtTheFirstRefusal(t *testing.T) {
	var order []string
	refusal := errors.New("the newer notice refuses")
	ctx := BeforeSaving(context.Background(), func() error {
		order = append(order, "older")
		return nil
	})
	both := BeforeSaving(ctx, func() error {
		order = append(order, "newer")
		return nil
	})
	if err := noticeSaving(both); err != nil || !reflect.DeepEqual(order, []string{"newer", "older"}) {
		t.Errorf("order %v, error %v", order, err)
	}
	order = nil
	refusing := BeforeSaving(ctx, func() error {
		order = append(order, "newer")
		return refusal
	})
	if err := noticeSaving(refusing); !errors.Is(err, refusal) || !reflect.DeepEqual(order, []string{"newer"}) {
		t.Errorf("order %v, error %v: want the refusal and no call of the older notice", order, err)
	}
}

func TestOnlyAStatementThatReadsPassesWithoutANotice(t *testing.T) {
	for query, reads := range map[string]bool{
		`SELECT 1`:                                                          true,
		"\n\t  select name FROM projects":                                   true,
		`(SELECT 1) UNION (SELECT 2)`:                                       true,
		`SELECT updated_at, deleted FROM things`:                            true,
		`PRAGMA user_version = 5`:                                           false,
		`EXPLAIN ANALYZE DELETE FROM things`:                                false,
		`VALUES (1)`:                                                        true,
		`WITH RECURSIVE t(n) AS (SELECT 1) SELECT n FROM t`:                 true,
		`WITH t AS (SELECT updated_at FROM things) SELECT * FROM t`:         true,
		`WITH gone AS (DELETE FROM things RETURNING id) SELECT * FROM gone`: false,
		`WITH t AS (SELECT 1) UPDATE things SET n = 1`:                      false,
		`WITH t AS (SELECT 1) INSERT INTO things SELECT * FROM t`:           false,
		`with t as (select 1) replace into things select * from t`:          false,
		`UPDATE things SET n = 1 RETURNING n`:                               false,
		`INSERT INTO things (n) VALUES (1) RETURNING n`:                     false,
		`DELETE FROM things`:                                                false,
		`REPLACE INTO things (n) VALUES (1)`:                                false,
		`CREATE TABLE things (n INT)`:                                       false,
		`VACUUM`:                                                            false,
		`CALL something()`:                                                  false,
		``:                                                                  false,
	} {
		if got := readsOnly(query); got != reads {
			t.Errorf("readsOnly(%q) = %v, want %v", query, got, reads)
		}
	}
}

// The notice holds for every store method only while no store file
// reaches the database around savingDB. This reads the package's own
// source: the handle underneath (a *sql.DB, or savingDB's DB field) may
// be named only in the files listed, each for the reason given.
func TestNoStoreFileReachesTheDatabaseAroundTheNotice(t *testing.T) {
	allowed := map[string]string{
		"save_notice.go":       "savingDB itself",
		"sqlite.go":            "opens the database and runs its migrations before any request",
		"postgres.go":          "opens the database and runs its migrations before any request",
		"self_host_upgrade.go": "part of the migrations",
		"index_probe.go":       "a transaction that is always rolled back",
	}
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) < 50 {
		t.Fatalf("found %d store files, error %v", len(files), err)
	}
	fset := token.NewFileSet()
	named := map[string]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, isIdent := sel.X.(*ast.Ident)
			rawType := isIdent && pkg.Name == "sql" && sel.Sel.Name == "DB"
			_, onField := sel.X.(*ast.SelectorExpr)
			rawField := sel.Sel.Name == "DB" && (onField || (isIdent && pkg.Name != "sql"))
			if !rawType && !rawField {
				return true
			}
			named[name] = true
			if _, ok := allowed[name]; !ok {
				t.Errorf("%s names the database handle underneath the save notice; use the store's db field, "+
					"or list the file here with the reason it keeps nothing", fset.Position(sel.Pos()))
			}
			return true
		})
	}
	for name := range allowed {
		if !named[name] {
			t.Errorf("%s is listed but no longer names the handle underneath; take it off the list", name)
		}
	}
	// The fields the stores keep are the wrapped handle.
	for _, st := range []any{SQLiteStore{}, PostgresStore{}, digestRepo{}} { // any: three struct types looked at by reflection
		f, ok := reflect.TypeOf(st).FieldByName("db")
		if !ok || f.Type != reflect.TypeOf(savingDB{}) {
			t.Errorf("%T keeps its database as %v, want savingDB", st, f.Type)
		}
	}
	var _ *sql.DB = savingDB{}.DB
}
