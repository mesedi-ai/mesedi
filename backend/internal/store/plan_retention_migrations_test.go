package store

import (
	"database/sql"
	"io"
	"log/slog"
	"testing"
)

// openWith opens the database at dsn as the server would, with the
// given options, and returns the store's own handle.
func openWith(t *testing.T, d upgradeDialect, dsn string, opts OpenOptions) *sql.DB {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if d.pg {
		st, err := OpenPostgresWith(dsn, logger, opts)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st.db.DB
	}
	st, err := OpenSQLiteWith(dsn, logger, opts)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st.db.DB
}

// A database made before the free-plan retention cuts, upgraded by a
// server that takes no payments, keeps every project's retention; the
// same database upgraded by a server that takes payments gets the cuts.
// Both servers record the two migrations, so neither runs them later.
func TestFreePlanRetentionIsCutOnlyWhereThereArePayments(t *testing.T) {
	cases := []struct {
		name, label string
		opts        OpenOptions
		want        map[string]string
	}{
		{"no payments", "nopay", OpenOptions{NoPayments: true},
			map[string]string{"forever": "NULL", "thirty": "30", "week": "5", "team": "NULL"}},
		{"payments", "pay", OpenOptions{},
			map[string]string{"forever": "7", "thirty": "7", "week": "5", "team": "NULL"}},
	}
	for _, d := range upgradeDialects(t) {
		for _, c := range cases {
			t.Run(d.name+"/"+c.name, func(t *testing.T) {
				dsn, raw := buildAt(t, d, "retention_"+c.label, 15, false)
				for _, p := range []struct {
					id, tier  string
					retention any // any: nil for indefinite, or a number of days
				}{
					{"forever", "hobby", nil},
					{"thirty", "hobby", 30},
					{"week", "hobby", 5},
					{"team", "pro", nil},
				} {
					if _, err := raw.Exec(d.q(`INSERT INTO projects (project_id, name, tier, retention_days) VALUES (?, ?, ?, ?)`),
						p.id, "name "+p.id, p.tier, p.retention); err != nil {
						t.Fatal(err)
					}
				}
				_ = raw.Close()

				db := openWith(t, d, dsn, c.opts)
				got := map[string]string{}
				for _, row := range rowsOf(t, db, "projects") {
					got[row["project_id"]] = row["retention_days"]
				}
				for id, want := range c.want {
					if got[id] != want {
						t.Errorf("project %s retention: got %q, want %q", id, got[id], want)
					}
				}
				recorded := queryStrings(t, db, `SELECT version FROM schema_migrations WHERE version IN (20, 54) ORDER BY version`)
				if len(recorded) != 2 || recorded[0] != "20" || recorded[1] != "54" {
					t.Errorf("migrations 20 and 54 recorded: got %v", recorded)
				}
			})
		}
	}
}

// Only the two retention cuts are skipped: a server without payments
// still runs every other migration, so its schema matches one built
// with payments.
func TestOnlyTheRetentionCutsAreSkipped(t *testing.T) {
	for _, d := range upgradeDialects(t) {
		t.Run(d.name, func(t *testing.T) {
			without := openWith(t, d, d.empty(t, "nopay"), OpenOptions{NoPayments: true})
			with := openWith(t, d, d.empty(t, "pay"), OpenOptions{})
			a, b := schemaOf(t, d, without), schemaOf(t, d, with)
			if len(a) != len(b) {
				t.Fatalf("schema sizes differ: %d without payments, %d with", len(a), len(b))
			}
			for i := range a {
				if a[i] != b[i] {
					t.Errorf("schema differs at %d:\n without: %s\n with:    %s", i, a[i], b[i])
				}
			}
			va := queryStrings(t, without, `SELECT version FROM schema_migrations ORDER BY version`)
			vb := queryStrings(t, with, `SELECT version FROM schema_migrations ORDER BY version`)
			if len(va) != len(vb) {
				t.Errorf("recorded migrations differ: %d without payments, %d with", len(va), len(vb))
			}
		})
	}
}
