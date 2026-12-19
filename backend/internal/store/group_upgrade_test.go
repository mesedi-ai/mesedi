package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// A group saved before signatures were shortened, under a signature over
// the bound, takes the same failure again after the upgrade: no second
// group, no "new group" again.
func TestAGroupSavedBeforeTheBoundTakesTheSameFailure(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			proj, run, now := refusalFixture(t, c.st)
			sig := strings.Repeat("Traceback line ", 100) // 1500 bytes
			// The id the released code gave it: a hash of the whole signature.
			sum := sha256.Sum256([]byte(proj + "|" + FailureClassCrashes + "|" + sig))
			old := "grp-" + hex.EncodeToString(sum[:8])
			q := `INSERT INTO failure_groups (group_id, project_id, failure_class, signature, first_seen, last_seen, event_count, affected_executions, sample_execution_id)
				VALUES (?, ?, ?, ?, ?, ?, 1, 1, ?)`
			if c.postgre {
				q = `INSERT INTO failure_groups (group_id, project_id, failure_class, signature, first_seen, last_seen, event_count, affected_executions, sample_execution_id)
				VALUES ($1, $2, $3, $4, $5, $6, 1, 1, $7)`
			}
			if _, err := c.db.Exec(q, old, proj, FailureClassCrashes, sig, now, now, run); err != nil {
				t.Fatal(err)
			}
			id := run + "-again"
			if err := c.st.CreateExecution(ctx, &events.Execution{ExecutionID: id, ProjectID: proj, Status: events.StatusStarted, StartedAt: now}); err != nil {
				t.Fatal(err)
			}
			isNew, err := c.st.GroupCrashedExecution(ctx, id, proj, sig)
			if err != nil || isNew {
				t.Fatalf("new %v, %v", isNew, err)
			}
			var n int
			cq := `SELECT COUNT(*) FROM failure_groups WHERE project_id = ?`
			if c.postgre {
				cq = `SELECT COUNT(*) FROM failure_groups WHERE project_id = $1`
			}
			if err := c.db.QueryRow(cq, proj).Scan(&n); err != nil || n != 1 {
				t.Fatalf("%d groups, %v", n, err)
			}
		})
	}
}
