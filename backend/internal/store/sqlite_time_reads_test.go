package store

// SQLite hands back a computed time (MAX over a TIMESTAMP column, a
// column carried through a recursive query) as text, and scanning text
// into a time value fails. A NULL scans cleanly, so the failure shows
// only once the time is actually set: a project with no checkpoints
// read fine, and the first checkpoint turned the detector status
// endpoint into "partial: checkpoint count unavailable". These tests set
// every such time and read it back.

import (
	"context"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

func TestCheckpointCountReadsTheLatestCheckpointTime(t *testing.T) {
	st, projectID, _ := seedRichExecution(t)
	count, lastAt, err := st.CountCheckpointEventsForProject(context.Background(), projectID)
	if err != nil {
		t.Fatalf("CountCheckpointEventsForProject: %v", err)
	}
	if count != 1 {
		t.Fatalf("count = %d, want the one seeded checkpoint", count)
	}
	if lastAt == nil || lastAt.IsZero() {
		t.Fatalf("lastAt = %v, want the seeded checkpoint's time", lastAt)
	}
	if age := time.Since(*lastAt); age < -time.Hour || age > time.Hour {
		t.Fatalf("lastAt = %v, not the seeded checkpoint's time", lastAt)
	}
}

func TestCheckpointCountWithNoCheckpointsHasNoTime(t *testing.T) {
	st, _, _ := seedRichExecution(t)
	count, lastAt, err := st.CountCheckpointEventsForProject(context.Background(), "proj_with_nothing")
	if err != nil || count != 0 || lastAt != nil {
		t.Fatalf("= (%d, %v, %v), want (0, nil, nil)", count, lastAt, err)
	}
}

func TestTopologyReadsFinishedRunTimes(t *testing.T) {
	st, projectID, parentID := seedRichExecution(t)
	ctx := context.Background()
	ended := time.Now().UTC()
	parentExec := parentID
	child := &events.Execution{
		ExecutionID: "exec_dr_child", ProjectID: projectID,
		ParentExecutionID: &parentExec,
		Status:            events.StatusStarted, StartedAt: ended.Add(-time.Minute),
	}
	if err := st.CreateExecution(ctx, child); err != nil {
		t.Fatalf("create child: %v", err)
	}
	for _, id := range []string{parentID, child.ExecutionID} {
		e, err := st.GetExecution(ctx, id, projectID)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		e.Status = events.StatusCompleted
		e.EndedAt = &ended
		if err := st.UpdateExecution(ctx, e); err != nil {
			t.Fatalf("finish %s: %v", id, err)
		}
	}
	nodes, err := st.GetExecutionTopology(ctx, projectID, parentID, 0)
	if err != nil {
		t.Fatalf("GetExecutionTopology with finished runs: %v", err)
	}
	if len(nodes) != 2 {
		t.Fatalf("got %d nodes, want the parent and the child", len(nodes))
	}
	for _, n := range nodes {
		if n.EndedAt == nil || n.EndedAt.IsZero() {
			t.Fatalf("node %s has no finish time, want the one set", n.ExecutionID)
		}
	}
}

// The driver writes a time.Time bound into a TEXT column as
// "2006-01-02 15:04:05.999999-07:00". parseFlexTime did not read that
// form and returned the zero time, so every value written that way read
// back as empty: API key created and last used times, a checkpoint's
// anchored time, and the admin list's last activity.
func TestParseFlexTimeReadsWhatTheDriverWrites(t *testing.T) {
	st, _, _ := seedRichExecution(t)
	ctx := context.Background()
	if _, err := st.db.ExecContext(ctx, `CREATE TABLE time_probe (v TEXT)`); err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 17, 22, 12, 2, 722116000, time.UTC)
	if _, err := st.db.ExecContext(ctx, `INSERT INTO time_probe (v) VALUES (?)`, want); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := st.db.QueryRowContext(ctx, `SELECT v FROM time_probe`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if got := parseFlexTime(stored); !got.Equal(want) {
		t.Fatalf("parseFlexTime(%q) = %v, want %v", stored, got, want)
	}
	for _, s := range []string{
		want.Format(time.RFC3339Nano),
		want.Format(time.RFC3339),
		"2026-12-17 22:12:02",
		"2026-12-17 22:12:02.722116+00:00",
		"2026-12-17 22:12:02.722116-05:00",
		"2026-12-17 22:12:02+00:00",
	} {
		if parseFlexTime(s).IsZero() {
			t.Errorf("parseFlexTime(%q) is zero, want a time", s)
		}
	}
	if !parseFlexTime("").IsZero() || !parseFlexTime("not a time").IsZero() {
		t.Fatal("parseFlexTime of empty or junk text must stay the zero time")
	}
}

func TestAPIKeyListReadsCreatedAndLastUsedTimes(t *testing.T) {
	st, projectID, _ := seedRichExecution(t)
	ctx := context.Background()
	k := &APIKey{KeyID: "key_time", ProjectID: projectID, KeyHash: "hash_time", KeyPrefix: "mesedi_sk_t"}
	if err := st.CreateAPIKey(ctx, k); err != nil {
		t.Fatalf("create key: %v", err)
	}
	if err := st.TouchAPIKey(ctx, k.KeyID); err != nil {
		t.Fatalf("touch key: %v", err)
	}
	keys, err := st.ListAPIKeysForProject(ctx, projectID)
	if err != nil {
		t.Fatalf("list keys: %v", err)
	}
	var got *APIKey
	for _, x := range keys {
		if x.KeyID == k.KeyID {
			got = x
		}
	}
	if got == nil {
		t.Fatal("created key not listed")
	}
	if got.CreatedAt.IsZero() {
		t.Fatal("created time read back empty")
	}
	if got.LastUsedAt == nil || got.LastUsedAt.IsZero() {
		t.Fatalf("last used time = %v, want the time it was used", got.LastUsedAt)
	}
}

func TestAdminProjectListReadsLastActivity(t *testing.T) {
	st, projectID, _ := seedRichExecution(t)
	rows, err := st.ListAllProjects(context.Background())
	if err != nil {
		t.Fatalf("ListAllProjects: %v", err)
	}
	for _, r := range rows {
		if r.ProjectID == projectID {
			if r.LastActivityAt == nil || r.LastActivityAt.IsZero() {
				t.Fatal("last activity read back empty for a project with a run")
			}
			return
		}
	}
	t.Fatal("seeded project not listed")
}
