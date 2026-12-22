package store

// Sessions made before the session cookie moved to the API's own
// address end once, at the upgrade (migration 074): their cookies were
// set for all of mesedi.ai, so their tokens may have reached the status
// page. Projects and everything else stay. On SQLite and Postgres.

import (
	"testing"
	"time"
)

func TestEverySessionFromBeforeTheCookieMoveEndsAtTheUpgrade(t *testing.T) {
	for _, d := range upgradeDialects(t) {
		t.Run(d.name, func(t *testing.T) {
			dsn, db := buildAt(t, d, "sessions_end", 73, false)
			now := time.Now().UTC()
			if _, err := db.Exec(d.q(`INSERT INTO projects (project_id, name, created_at) VALUES (?, ?, ?)`),
				"proj_sessions", "proj_sessions", now); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(d.q(`INSERT INTO sessions (token_hash, user_id, project_id, created_at, expires_at, last_used_at)
				VALUES (?, ?, ?, ?, ?, ?)`), "hash-old", "person@example.com", "proj_sessions", now, now.Add(24*time.Hour), now); err != nil {
				t.Fatal(err)
			}
			upgraded, closeDB, err := d.open(dsn)
			if err != nil {
				t.Fatalf("upgrade: %v", err)
			}
			defer closeDB()
			var sessions, projects int
			if err := upgraded.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sessions); err != nil {
				t.Fatal(err)
			}
			if err := upgraded.QueryRow(d.q(`SELECT COUNT(*) FROM projects WHERE project_id = ?`), "proj_sessions").Scan(&projects); err != nil {
				t.Fatal(err)
			}
			if sessions != 0 {
				t.Errorf("%d sessions from before the cookie move survived the upgrade", sessions)
			}
			if projects != 1 {
				t.Errorf("the upgrade removed the project too (%d left)", projects)
			}
		})
	}
}
