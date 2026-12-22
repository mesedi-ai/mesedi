package store

// One-time upgrade of a database made by the self-hosted edition before
// that edition was rebuilt from this backend (December 2026).
//
// The edition kept its own copy of the backend and gave its own
// migration the number 022 (022_ids_unique_per_project: run and event
// ids unique within a project), where this backend's 022 is
// 022_card_on_file and the same ids change came later, as 073. Applied
// migrations are recorded by number only, so such a database records 22
// as applied: this backend would skip its own 022 and then stop at 023,
// which reads the column 022 adds.
//
// The edition's database is this backend's schema at 021 (the files 001
// to 021 are the same) plus the edition's 022. Before the migrations
// run, upgradeSelfHostEdition022 recognises one (22 is the highest
// migration recorded, projects has no card_on_file column, events has a
// project_id column) and, in one transaction:
//
//   - forgets 22, so this backend's 022 runs;
//   - does the work of 039 itself, linking each run to its problem group
//     with the run's own project: 039 names a run by its id alone, which
//     the edition's database no longer keeps unique across projects
//     (073 then keys the table by project, as on every database);
//   - records 054 as applied without running it: it cuts every Hobby
//     project's retention to 7 days, a Mesedi Cloud plan limit, so each
//     project keeps the retention it has;
//   - records 070 as applied without running it: the rule it removes (a
//     run's parent must exist) the edition's 022 already removed, and on
//     SQLite its rebuild keys runs by id alone, which a database where
//     two projects used the same run id cannot hold;
//   - drops the edition's own index on parent links, which this
//     backend's 071 and 073 replace.
//
// Every other migration then runs as on any database, 073 included,
// which keys every run table by project and keeps every row. On a
// database this backend made, or a new one, nothing changes: the
// highest migration recorded is 22 only while 023 has not run, and this
// backend's 022 adds card_on_file.

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
)

// selfHostEditionMigration is the number the edition gave its own
// migration, the last it had.
const selfHostEditionMigration = 22

var selfHostUpgradeSQLite = []string{
	`DELETE FROM schema_migrations WHERE version = 22`,
	`INSERT OR IGNORE INTO schema_migrations (version) VALUES (39), (54), (70)`,
	`CREATE TABLE execution_failure_groups (
		execution_id  TEXT NOT NULL,
		group_id      TEXT NOT NULL,
		is_primary    INTEGER NOT NULL DEFAULT 0,
		classified_at TEXT NOT NULL,
		project_id    TEXT,
		PRIMARY KEY (execution_id, group_id),
		FOREIGN KEY (group_id) REFERENCES failure_groups(group_id) ON DELETE CASCADE
	)`,
	`CREATE INDEX idx_execution_failure_groups_execution ON execution_failure_groups (execution_id)`,
	`CREATE INDEX idx_execution_failure_groups_group ON execution_failure_groups (group_id)`,
	`INSERT INTO execution_failure_groups (execution_id, group_id, is_primary, classified_at, project_id)
	 SELECT x.execution_id, x.failure_group_id, 1, COALESCE(x.ended_at, x.started_at), x.project_id
	   FROM executions x JOIN failure_groups g ON g.group_id = x.failure_group_id`,
	`DROP INDEX IF EXISTS idx_executions_parent`,
}

var selfHostUpgradePostgres = []string{
	`DELETE FROM schema_migrations WHERE version = 22`,
	`INSERT INTO schema_migrations (version) VALUES (39), (54), (70) ON CONFLICT (version) DO NOTHING`,
	`CREATE TABLE execution_failure_groups (
		execution_id  TEXT NOT NULL,
		group_id      TEXT NOT NULL,
		is_primary    BOOLEAN NOT NULL DEFAULT FALSE,
		classified_at TIMESTAMP WITH TIME ZONE NOT NULL,
		project_id    TEXT,
		PRIMARY KEY (execution_id, group_id),
		FOREIGN KEY (group_id) REFERENCES failure_groups(group_id) ON DELETE CASCADE
	)`,
	`CREATE INDEX idx_execution_failure_groups_execution ON execution_failure_groups (execution_id)`,
	`CREATE INDEX idx_execution_failure_groups_group ON execution_failure_groups (group_id)`,
	`INSERT INTO execution_failure_groups (execution_id, group_id, is_primary, classified_at, project_id)
	 SELECT x.execution_id, x.failure_group_id, TRUE, COALESCE(x.ended_at, x.started_at), x.project_id
	   FROM executions x JOIN failure_groups g ON g.group_id = x.failure_group_id`,
	`DROP INDEX IF EXISTS idx_executions_parent`,
}

// upgradeSelfHostEdition022 prepares a database made by the self-hosted
// edition for this backend's migrations, and leaves any other database
// as it is. It runs before the migrations, on the store's connection.
func upgradeSelfHostEdition022(ctx context.Context, db *sql.DB, pg bool, logger *slog.Logger) error {
	var highest sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&highest); err != nil {
		return fmt.Errorf("read the highest migration applied: %w", err)
	}
	if !highest.Valid || highest.Int64 != selfHostEditionMigration {
		return nil
	}
	hasCard, err := hasColumn(ctx, db, pg, "projects", "card_on_file")
	if err != nil || hasCard {
		return err
	}
	eventsHaveProject, err := hasColumn(ctx, db, pg, "events", "project_id")
	if err != nil || !eventsHaveProject {
		// Neither this backend's 022 nor the edition's: left to the
		// migrations, which report what they cannot apply.
		return err
	}
	statements := selfHostUpgradeSQLite
	if pg {
		statements = selfHostUpgradePostgres
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("upgrade a self-hosted edition database: %w", err)
	}
	for i, stmt := range statements {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("upgrade a self-hosted edition database, step %d: %w", i+1, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("upgrade a self-hosted edition database: %w", err)
	}
	logger.Info("database made by the self-hosted edition prepared for this backend's migrations; " +
		"project retention is kept as it was")
	return nil
}

// hasColumn reports whether table has the column, in the schema the
// connection uses.
func hasColumn(ctx context.Context, db *sql.DB, pg bool, table, column string) (bool, error) {
	q := `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`
	if pg {
		q = `SELECT COUNT(*) FROM information_schema.columns
		      WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2`
	}
	var n int
	if err := db.QueryRowContext(ctx, q, table, column).Scan(&n); err != nil {
		return false, fmt.Errorf("look for %s.%s: %w", table, column, err)
	}
	return n > 0, nil
}
