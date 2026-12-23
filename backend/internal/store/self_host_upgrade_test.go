package store

// A database made by the self-hosted edition before it was rebuilt from
// this backend opens with this backend's store: every row is kept, each
// project keeps its retention, and the schema ends as a new database's.
// Any other database is left as it is.
//
// The edition's database is built here as the edition built it: this
// backend's migrations 001 to 021 (the edition's are the same), then
// the edition's own 022, kept in testdata/self_host_edition.

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

// upgradeDialect makes empty databases of one kind and opens them with
// the store.
type upgradeDialect struct {
	name  string
	pg    bool
	empty func(t *testing.T, label string) string
	raw   func(t *testing.T, dsn string) *sql.DB
	open  func(dsn string) (*sql.DB, func() error, error)
}

func (d upgradeDialect) q(s string) string {
	if !d.pg {
		return s
	}
	n := 0
	var b strings.Builder
	for _, r := range s {
		if r == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func upgradeDialects(t *testing.T) []upgradeDialect {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dir := t.TempDir()
	dialects := []upgradeDialect{{
		name: "sqlite",
		empty: func(t *testing.T, label string) string {
			return "file:" + filepath.Join(dir, label+".db")
		},
		raw: func(t *testing.T, dsn string) *sql.DB {
			db, err := sql.Open("sqlite", withSQLiteTimeFormat(dsn))
			if err != nil {
				t.Fatal(err)
			}
			// One connection, as the store keeps: the edition's 022
			// turns link checks off for its connection.
			db.SetMaxOpenConns(1)
			t.Cleanup(func() { _ = db.Close() })
			return db
		},
		open: func(dsn string) (*sql.DB, func() error, error) {
			st, err := OpenSQLite(dsn, logger)
			if err != nil {
				return nil, nil, err
			}
			return st.db.DB, st.Close, nil
		},
	}}

	admin := emptyPostgres(t)
	if admin == "" {
		return dialects
	}
	adminDB, err := sql.Open("pgx", admin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminDB.Close() })
	return append(dialects, upgradeDialect{
		name: "postgres",
		pg:   true,
		empty: func(t *testing.T, label string) string {
			name := fmt.Sprintf("%s_%d", label, time.Now().UnixNano())
			if _, err := adminDB.Exec(`CREATE DATABASE ` + name); err != nil {
				t.Fatalf("create database: %v", err)
			}
			u, err := url.Parse(admin)
			if err != nil {
				t.Fatal(err)
			}
			u.Path = "/" + name
			return u.String()
		},
		raw: func(t *testing.T, dsn string) *sql.DB {
			db, err := sql.Open("pgx", dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			return db
		},
		open: func(dsn string) (*sql.DB, func() error, error) {
			st, err := OpenPostgres(dsn, logger)
			if err != nil {
				return nil, nil, err
			}
			return st.db.DB, st.Close, nil
		},
	})
}

// emptyPostgres starts a Postgres container and returns its address,
// or "" when MESEDI_TEST_POSTGRES_DSN is unset and Docker is not running.
func emptyPostgres(t *testing.T) string {
	t.Helper()
	if dsn := os.Getenv("MESEDI_TEST_POSTGRES_DSN"); dsn != "" {
		return dsn
	}
	ctx := context.Background()
	pgC, err := postgres.Run(ctx,
		"postgres:16-alpine",
		postgres.WithDatabase("mesedi_test"),
		postgres.WithUsername("test"),
		postgres.WithPassword("test"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(30*time.Second),
		),
	)
	if err != nil {
		t.Logf("postgres container unavailable (Docker not running?), Postgres not checked: %v", err)
		return ""
	}
	t.Cleanup(func() { _ = pgC.Terminate(context.Background()) })
	dsn, err := pgC.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatalf("get connection string: %v", err)
	}
	return dsn
}

// runMigrationFiles applies migration files the way the runner does,
// statement by statement, and records each version.
func runMigrationFiles(t *testing.T, d upgradeDialect, db *sql.DB, fsys fs.FS, dir string, upTo int) {
	t.Helper()
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, e := range entries {
		if v, ok := parseMigrationVersion(e.Name()); ok && v <= upTo && strings.HasSuffix(e.Name(), ".sql") {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)
	for _, name := range files {
		body, err := fs.ReadFile(fsys, path.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		for i, stmt := range splitSQLStatements(string(body)) {
			if _, err := db.Exec(stmt); err != nil {
				t.Fatalf("%s statement %d: %v", name, i+1, err)
			}
		}
		v, _ := parseMigrationVersion(name)
		if _, err := db.Exec(d.q(`INSERT INTO schema_migrations (version) VALUES (?) ON CONFLICT (version) DO NOTHING`), v); err != nil {
			t.Fatal(err)
		}
	}
}

// buildAt makes a database with this backend's migrations up to upTo and,
// when edition is set, the edition's 022 after them.
func buildAt(t *testing.T, d upgradeDialect, label string, upTo int, edition bool) (string, *sql.DB) {
	t.Helper()
	dsn := d.empty(t, label)
	db := d.raw(t, dsn)
	ts := "TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP"
	if d.pg {
		ts = "TIMESTAMPTZ NOT NULL DEFAULT NOW()"
	}
	if _, err := db.Exec(`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at ` + ts + `)`); err != nil {
		t.Fatal(err)
	}
	if d.pg {
		runMigrationFiles(t, d, db, migrationsPostgresFS, "migrations-postgres", upTo)
	} else {
		runMigrationFiles(t, d, db, migrationsFS, "migrations", upTo)
	}
	if edition {
		dir := "migrations"
		if d.pg {
			dir = "migrations-postgres"
		}
		body, err := os.ReadFile(filepath.Join("testdata", "self_host_edition", dir, "022_ids_unique_per_project.sql"))
		if err != nil {
			t.Fatal(err)
		}
		for i, stmt := range splitSQLStatements(string(body)) {
			if _, err := db.Exec(stmt); err != nil {
				t.Fatalf("edition 022 statement %d: %v", i+1, err)
			}
		}
	}
	return dsn, db
}

// tableNames lists the database's tables.
func tableNames(t *testing.T, d upgradeDialect, db *sql.DB) []string {
	t.Helper()
	q := `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`
	if d.pg {
		q = `SELECT table_name FROM information_schema.tables
		      WHERE table_schema = current_schema() AND table_type = 'BASE TABLE' ORDER BY table_name`
	}
	return queryStrings(t, db, q)
}

func queryStrings(t *testing.T, db *sql.DB, q string) []string {
	t.Helper()
	rows, err := db.Query(q)
	if err != nil {
		t.Fatalf("%v\n%s", err, q)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		vals := make([]sql.NullString, len(cols)) // max: one per column of the query
		ptrs := make([]any, len(cols))            // any: Scan takes pointers of any type
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		parts := make([]string, len(cols)) // max: one per column of the query
		for i, v := range vals {
			parts[i] = v.String
		}
		out = append(out, strings.Join(parts, " | "))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

var sqlSpace = regexp.MustCompile(`\s+`)

// schemaOf describes every table, column, index, key, view, trigger and
// function, leaving out the position of each column.
func schemaOf(t *testing.T, d upgradeDialect, db *sql.DB) []string {
	t.Helper()
	if !d.pg {
		// Statements are compared without their layout.
		var out []string
		for _, s := range queryStrings(t, db, `SELECT type, name, tbl_name, sql FROM sqlite_master WHERE name NOT LIKE 'sqlite_%'`) {
			s = sqlSpace.ReplaceAllString(s, " ")
			s = strings.ReplaceAll(strings.ReplaceAll(s, "( ", "("), " )", ")")
			out = append(out, s)
		}
		sort.Strings(out)
		return out
	}
	var out []string
	for _, q := range []string{
		`SELECT 'column', table_name, column_name, data_type, is_nullable, COALESCE(column_default, '')
		   FROM information_schema.columns WHERE table_schema = current_schema()`,
		`SELECT 'index', tablename, indexname, indexdef FROM pg_indexes WHERE schemaname = current_schema()`,
		`SELECT 'constraint', conrelid::regclass::text, conname, pg_get_constraintdef(oid)
		   FROM pg_constraint WHERE connamespace = current_schema()::regnamespace`,
		`SELECT 'view', viewname, definition FROM pg_views WHERE schemaname = current_schema()`,
		`SELECT 'trigger', tgrelid::regclass::text, tgname, pg_get_triggerdef(oid) FROM pg_trigger WHERE NOT tgisinternal`,
		`SELECT 'function', p.proname, pg_get_functiondef(p.oid) FROM pg_proc p WHERE p.pronamespace = current_schema()::regnamespace`,
	} {
		out = append(out, queryStrings(t, db, q)...)
	}
	sort.Strings(out)
	return out
}

// rowsOf reads every row of a table as column name to text.
func rowsOf(t *testing.T, db *sql.DB, table string) []map[string]string {
	t.Helper()
	rows, err := db.Query(`SELECT * FROM ` + table)
	if err != nil {
		t.Fatalf("read %s: %v", table, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]string
	for rows.Next() {
		vals := make([]any, len(cols)) // any: every column of the row, whatever its type
		ptrs := make([]any, len(cols)) // any: Scan takes pointers of any type
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		row := make(map[string]string, len(cols)) // max: one entry per column of the table
		for i, col := range cols {
			switch v := vals[i].(type) {
			case nil:
				row[col] = "NULL"
			case []byte:
				row[col] = string(v)
			case time.Time:
				row[col] = v.UTC().Format(time.RFC3339Nano)
			default:
				row[col] = fmt.Sprint(v)
			}
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// missingRows returns the rows of before that after does not hold with the
// same value in every column before had.
func missingRows(before, after []map[string]string) []map[string]string {
	used := make([]bool, len(after)) // max: one per row after
	var missing []map[string]string
	for _, b := range before {
		found := false
		for i, a := range after {
			if used[i] {
				continue
			}
			same := true
			for col, v := range b {
				if a[col] != v {
					same = false
					break
				}
			}
			if same {
				used[i], found = true, true
				break
			}
		}
		if !found {
			missing = append(missing, b)
		}
	}
	return missing
}

// seedEditionRows writes what the edition allowed and this backend's 022
// to 072 did not expect: the same run id and event id in two projects,
// each run in its own problem group, a child run, and Hobby projects
// keeping data for longer than 7 days or for ever.
func seedEditionRows(t *testing.T, d upgradeDialect, db *sql.DB) {
	t.Helper()
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	exec := func(q string, args ...any) { // any: query arguments of mixed types
		t.Helper()
		if _, err := db.Exec(d.q(q), args...); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	for _, p := range []struct {
		id, tier  string
		retention any // any: NULL or a number of days
	}{{"proj-a", "hobby", nil}, {"proj-b", "hobby", 15}, {"proj-c", "team", 90}} {
		exec(`INSERT INTO projects (project_id, name, tier, retention_days) VALUES (?, ?, ?, ?)`, p.id, "name "+p.id, p.tier, p.retention)
	}
	for i, p := range []string{"proj-a", "proj-b"} {
		group := "grp-" + p
		exec(`INSERT INTO failure_groups (group_id, project_id, failure_class, signature, first_seen, last_seen, event_count, affected_executions)
			VALUES (?, ?, 'tool_failure', ?, 'fs', 'ls', 2, 1)`, group, p, "sig "+p)
		exec(`INSERT INTO executions (execution_id, project_id, status, started_at, ended_at, failure_group_id, crash_signature, total_tokens_in)
			VALUES ('shared-run', ?, 'crashed', ?, ?, ?, ?, ?)`, p, at.Add(time.Duration(i)*time.Minute), at.Add(time.Duration(i)*time.Minute+time.Second), group, "crash "+p, 10+i)
		exec(`INSERT INTO events (event_id, project_id, execution_id, event_type, sequence, timestamp, payload)
			VALUES ('shared-evt', ?, 'shared-run', 'tool_call', 1, ?, ?)`, p, at.Add(time.Duration(i)*time.Minute), `{"tool_name":"search `+p+`"}`)
	}
	exec(`INSERT INTO executions (execution_id, project_id, parent_execution_id, status, started_at) VALUES ('child-run', 'proj-a', 'shared-run', 'completed', ?)`, at.Add(time.Hour))
	exec(`INSERT INTO events (event_id, project_id, execution_id, event_type, sequence, timestamp, payload) VALUES ('child-evt', 'proj-a', 'child-run', 'llm_call', 1, ?, '{}')`, at.Add(time.Hour))
	exec(`INSERT INTO executions (execution_id, project_id, status, started_at) VALUES ('team-run', 'proj-c', 'completed', ?)`, at.Add(2*time.Hour))
}

func migrationsRecorded(t *testing.T, db *sql.DB) []string {
	t.Helper()
	return queryStrings(t, db, `SELECT CAST(version AS TEXT) FROM schema_migrations`)
}

func TestAnEditionDatabaseUpgradesKeepingEveryRow(t *testing.T) {
	for _, d := range upgradeDialects(t) {
		t.Run(d.name, func(t *testing.T) {
			dsn, raw := buildAt(t, d, "edition", 21, true)
			seedEditionRows(t, d, raw)
			before := map[string][]map[string]string{} // max: one entry per table
			for _, tb := range tableNames(t, d, raw) {
				if tb != "schema_migrations" {
					before[tb] = rowsOf(t, raw, tb)
				}
			}
			if got := len(before["executions"]) + len(before["events"]); got != 7 {
				t.Fatalf("seeded %d runs and events, want 7", got)
			}
			_ = raw.Close()

			db, closeDB, err := d.open(dsn)
			if err != nil {
				t.Fatalf("open the edition's database: %v", err)
			}
			t.Cleanup(func() { _ = closeDB() })
			freshDB, closeFresh, err := d.open(d.empty(t, "fresh"))
			if err != nil {
				t.Fatalf("open a new database: %v", err)
			}
			t.Cleanup(func() { _ = closeFresh() })

			if got, want := schemaOf(t, d, db), schemaOf(t, d, freshDB); !reflect.DeepEqual(got, want) {
				for _, s := range want {
					if !contains(got, s) {
						t.Errorf("only in a new database: %s", s)
					}
				}
				for _, s := range got {
					if !contains(want, s) {
						t.Errorf("only in the upgraded database: %s", s)
					}
				}
				t.Fatal("the upgraded schema is not a new database's")
			}
			if got, want := migrationsRecorded(t, db), migrationsRecorded(t, freshDB); !reflect.DeepEqual(got, want) {
				t.Fatalf("migrations recorded %v, a new database %v", got, want)
			}
			for tb, rows := range before {
				after := rowsOf(t, db, tb)
				if len(after) != len(rows) {
					t.Fatalf("%s: %d rows before, %d after", tb, len(rows), len(after))
				}
				if missing := missingRows(rows, after); len(missing) > 0 {
					t.Fatalf("%s: rows changed or lost: %v", tb, missing)
				}
			}
			retention := queryStrings(t, db, `SELECT project_id, COALESCE(CAST(retention_days AS TEXT), 'kept') FROM projects`)
			if want := []string{"proj-a | kept", "proj-b | 15", "proj-c | 90"}; !reflect.DeepEqual(retention, want) {
				t.Fatalf("retention %v, want %v", retention, want)
			}
			links := queryStrings(t, db, `SELECT project_id, execution_id, group_id FROM execution_failure_groups`)
			if want := []string{"proj-a | shared-run | grp-proj-a", "proj-b | shared-run | grp-proj-b"}; !reflect.DeepEqual(links, want) {
				t.Fatalf("problem-group links %v, want %v", links, want)
			}
		})
	}
}

// Any database that never ran the edition's 022 is left as it is: a new
// one, one this backend migrated to its own 022 and stopped, one fully
// migrated, and one that records 22 with neither 022's columns. So is an
// edition database already prepared, if the server stopped before its
// migrations ran.
func TestTheEditionUpgradeLeavesOtherDatabasesAlone(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()
	for _, d := range upgradeDialects(t) {
		t.Run(d.name, func(t *testing.T) {
			type target struct {
				name string
				db   *sql.DB
			}
			var targets []target
			_, empty := buildAt(t, d, "empty", 0, false)
			targets = append(targets, target{"new", empty})
			_, at22 := buildAt(t, d, "main22", 22, false)
			targets = append(targets, target{"this backend at its 022", at22})
			full, closeFull, err := d.open(d.empty(t, "full"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = closeFull() })
			targets = append(targets, target{"fully migrated", full})
			_, neither := buildAt(t, d, "neither", 21, false)
			if _, err := neither.Exec(`INSERT INTO schema_migrations (version) VALUES (22)`); err != nil {
				t.Fatal(err)
			}
			targets = append(targets, target{"22 recorded without either 022", neither})
			_, prepared := buildAt(t, d, "prepared", 21, true)
			if err := upgradeSelfHostEdition022(ctx, prepared, d.pg, logger); err != nil {
				t.Fatal(err)
			}
			targets = append(targets, target{"an edition database prepared before a restart", prepared})
			for _, tg := range targets {
				schema, recorded := schemaOf(t, d, tg.db), migrationsRecorded(t, tg.db)
				if err := upgradeSelfHostEdition022(ctx, tg.db, d.pg, logger); err != nil {
					t.Fatalf("%s: %v", tg.name, err)
				}
				if !reflect.DeepEqual(schemaOf(t, d, tg.db), schema) {
					t.Fatalf("%s: the schema changed", tg.name)
				}
				if !reflect.DeepEqual(migrationsRecorded(t, tg.db), recorded) {
					t.Fatalf("%s: the migrations recorded changed", tg.name)
				}
			}
		})
	}
}
