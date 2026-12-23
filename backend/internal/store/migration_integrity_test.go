// Migration integrity tests.
//
// Background: 003_project_webhooks.sql was missing from the SQLite
// migrations folder. Older databases had applied it long before it
// went missing, so nobody noticed until a fresh install (SQLite is the
// default backend) failed at migration 011 with "no such table:
// project_webhooks". These tests make that class of mistake fail CI:
//
//   - TestMigrationNumbersAreContiguous: both migration folders are
//     numbered 001..N with no gaps, no duplicates, no unparseable
//     names (the runners silently skip those), and the same set of
//     versions in each dialect. Any file that records its own version
//     in schema_migrations records the number in its file name.
//   - TestSQLiteFreshDatabaseAppliesEveryMigration: a brand new SQLite
//     database opens through the public OpenSQLite path, every
//     migration is recorded, no statement needed the "already exists"
//     tolerance (on an empty database that would hide a broken
//     migration), and the webhook store round-trips against the
//     schema 003 + 011 create.
//   - TestPostgresFreshDatabaseAppliesEveryMigration: the same check
//     against a real, empty Postgres database, in a container (or on
//     MESEDI_TEST_POSTGRES_DSN when set); skipped when neither is there.

package store

import (
	"context"
	"database/sql"
	"io/fs"
	"log/slog"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var migrationNameRe = regexp.MustCompile(`^(\d{3})_[a-z0-9_]+\.sql$`)

// selfRecordRe matches a migration recording its own version, e.g.
// "INSERT OR IGNORE INTO schema_migrations (version) VALUES (3)".
var selfRecordRe = regexp.MustCompile(`(?is)INSERT\s+(?:OR\s+IGNORE\s+)?INTO\s+schema_migrations\s*\(\s*version\s*\)\s*VALUES\s*\(\s*(\d+)\s*\)`)

// migrationVersions returns the sorted versions found in dir of fsys,
// failing the test on any name the runner would skip or misorder.
func migrationVersions(t *testing.T, fsys fs.FS, dir string) []int {
	t.Helper()
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	seen := map[int]string{} // max: one entry per migration file
	versions := make([]int, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			t.Errorf("%s: unexpected subdirectory %q", dir, e.Name())
			continue
		}
		name := e.Name()
		m := migrationNameRe.FindStringSubmatch(name)
		if m == nil {
			t.Errorf("%s: %q does not match NNN_name.sql; the runner would skip or misorder it", dir, name)
			continue
		}
		v, _ := strconv.Atoi(m[1])
		if prev, dup := seen[v]; dup {
			t.Errorf("%s: version %d used twice (%s and %s)", dir, v, prev, name)
			continue
		}
		seen[v] = name

		body, err := fs.ReadFile(fsys, dir+"/"+name)
		if err != nil {
			t.Fatalf("read %s/%s: %v", dir, name, err)
		}
		for _, rec := range selfRecordRe.FindAllStringSubmatch(string(body), -1) {
			if got, _ := strconv.Atoi(rec[1]); got != v {
				t.Errorf("%s/%s records schema_migrations version %d; the file name says %d", dir, name, got, v)
			}
		}
		versions = append(versions, v)
	}
	sort.Ints(versions)
	return versions
}

func TestMigrationNumbersAreContiguous(t *testing.T) {
	sqliteVersions := migrationVersions(t, migrationsFS, "migrations")
	postgresVersions := migrationVersions(t, migrationsPostgresFS, "migrations-postgres")

	for dir, versions := range map[string][]int{
		"migrations":          sqliteVersions,
		"migrations-postgres": postgresVersions,
	} {
		if len(versions) == 0 {
			t.Errorf("%s: no migrations found", dir)
			continue
		}
		for i, v := range versions {
			if want := i + 1; v != want {
				t.Errorf("%s: expected version %03d at position %d, found %03d (gap or missing file)", dir, want, i+1, v)
				break
			}
		}
	}

	if strings.Join(intsToStrings(sqliteVersions), ",") != strings.Join(intsToStrings(postgresVersions), ",") {
		t.Errorf("SQLite and Postgres migration sets differ:\n  migrations:          %v\n  migrations-postgres: %v",
			sqliteVersions, postgresVersions)
	}
}

func TestSQLiteFreshDatabaseAppliesEveryMigration(t *testing.T) {
	ctx := context.Background()
	rec := &warnRecorder{}
	dsn := "file:" + filepath.Join(t.TempDir(), "fresh.db") +
		"?_pragma=journal_mode(WAL)&_pragma=foreign_keys(on)"

	s, err := OpenSQLite(dsn, slog.New(rec))
	if err != nil {
		t.Fatalf("OpenSQLite on a fresh database must succeed: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if w := rec.messages(); len(w) > 0 {
		t.Errorf("a fresh database must migrate without warnings; got:\n  %s", strings.Join(w, "\n  "))
	}

	want := migrationVersions(t, migrationsFS, "migrations")
	got := appliedVersions(t, s.db.DB)
	if strings.Join(intsToStrings(got), ",") != strings.Join(intsToStrings(want), ",") {
		t.Fatalf("schema_migrations after a fresh open:\n  got  %v\n  want %v", got, want)
	}

	// Opening the same database again must be a no-op.
	if err := s.applyMigrations(ctx); err != nil {
		t.Fatalf("re-running migrations on an up-to-date database: %v", err)
	}

	// The webhook tables (003, 004, 011) must match what the store code
	// reads and writes.
	if err := s.CreateProject(ctx, &Project{ProjectID: "proj-mig", Name: "migration test"}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	wh := &ProjectWebhook{
		WebhookID:      "wh-mig",
		ProjectID:      "proj-mig",
		Name:           "hook",
		URL:            "https://example.invalid/hook",
		Secret:         "test-secret",
		EnabledClasses: []string{"crash"},
		Enabled:        true,
		CreatedAt:      time.Now().UTC().Truncate(time.Second),
		SeverityFilter: "critical",
	}
	if err := s.CreateProjectWebhook(ctx, wh); err != nil {
		t.Fatalf("CreateProjectWebhook: %v", err)
	}
	got1, err := s.GetProjectWebhook(ctx, "wh-mig", "proj-mig")
	if err != nil {
		t.Fatalf("GetProjectWebhook: %v", err)
	}
	if got1.URL != wh.URL || got1.Secret != wh.Secret || !got1.Enabled ||
		got1.SeverityFilter != "critical" || len(got1.EnabledClasses) != 1 ||
		!got1.CreatedAt.Equal(wh.CreatedAt) {
		t.Fatalf("webhook did not round-trip: got %+v", got1)
	}
	enabled, err := s.ListEnabledProjectWebhooks(ctx, "proj-mig")
	if err != nil || len(enabled) != 1 {
		t.Fatalf("ListEnabledProjectWebhooks: n=%d err=%v", len(enabled), err)
	}
	if err := s.DeleteProjectWebhook(ctx, "wh-mig", "proj-mig"); err != nil {
		t.Fatalf("DeleteProjectWebhook: %v", err)
	}
}

func TestPostgresFreshDatabaseAppliesEveryMigration(t *testing.T) {
	var dsn string
	for _, d := range upgradeDialects(t) {
		if d.pg {
			dsn = d.empty(t, "integrity")
		}
	}
	if dsn == "" {
		t.Skip("no Postgres: Docker is not running and MESEDI_TEST_POSTGRES_DSN is not set")
	}
	rec := &warnRecorder{}
	s, err := OpenPostgres(dsn, slog.New(rec))
	if err != nil {
		t.Fatalf("OpenPostgres on a fresh database must succeed: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if w := rec.messages(); len(w) > 0 {
		t.Errorf("a fresh database must migrate without warnings; got:\n  %s", strings.Join(w, "\n  "))
	}
	want := migrationVersions(t, migrationsPostgresFS, "migrations-postgres")
	got := appliedVersions(t, s.db.DB)
	if strings.Join(intsToStrings(got), ",") != strings.Join(intsToStrings(want), ",") {
		t.Fatalf("schema_migrations after a fresh open:\n  got  %v\n  want %v", got, want)
	}
}

func appliedVersions(t *testing.T, db *sql.DB) []int {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), "SELECT version FROM schema_migrations ORDER BY version")
	if err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("scan schema_migrations: %v", err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate schema_migrations: %v", err)
	}
	return out
}

func intsToStrings(in []int) []string {
	out := make([]string, len(in))
	for i, v := range in {
		out[i] = strconv.Itoa(v)
	}
	return out
}

// warnRecorder is a slog.Handler that keeps every Warn-or-higher record.
type warnRecorder struct {
	mu   sync.Mutex
	msgs []string
}

func (r *warnRecorder) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelWarn }

func (r *warnRecorder) Handle(_ context.Context, rec slog.Record) error {
	var b strings.Builder
	b.WriteString(rec.Message)
	rec.Attrs(func(a slog.Attr) bool {
		b.WriteString(" " + a.Key + "=" + a.Value.String())
		return true
	})
	r.mu.Lock()
	r.msgs = append(r.msgs, b.String())
	r.mu.Unlock()
	return nil
}

func (r *warnRecorder) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r *warnRecorder) WithGroup(string) slog.Handler      { return r }

func (r *warnRecorder) messages() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.msgs...)
}
