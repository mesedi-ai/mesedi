package store

// Where a run's end-of-run checks stand (migrations 075, 077 and 078),
// on SQLite and, when MESEDI_TEST_POSTGRES_DSN is set, on Postgres:
// every statement is written once for each database, so each is driven
// here.
//
// The store stamps and judges leases by its own clock and takes no time
// from its caller, so a test cannot hand it a moment. To put a run's
// last start in the past a test rewrites the stamp in the row
// (stampAgo), counted from the same clock the store reads.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// seedRunForChecks makes a project and one started run in it, removed
// when the test ends, and returns their ids.
func seedRunForChecks(t *testing.T, c cascadeTarget, label string) (project, run string) {
	t.Helper()
	ctx := context.Background()
	suffix := fmt.Sprintf("%s-%d", label, time.Now().UnixNano())
	project, run = "proj-checks-"+suffix, "exec-checks-"+suffix
	if err := c.st.CreateProject(ctx, &Project{ProjectID: project, Name: project}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.st.DeleteProject(context.Background(), project) })
	if err := c.st.CreateExecution(ctx, &events.Execution{ExecutionID: run, ProjectID: project,
		Status: events.StatusStarted, StartedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	return project, run
}

func endRunForChecks(t *testing.T, c cascadeTarget, project, run, input string) {
	t.Helper()
	ended := time.Now().UTC()
	if _, err := c.st.SaveRunEnd(context.Background(), &events.Execution{ExecutionID: run, ProjectID: project,
		Status: events.StatusCompleted, EndedAt: &ended}, input, RunEndLease{}); err != nil {
		t.Fatalf("SaveRunEnd: %v", err)
	}
}

// storeClock reads the clock the store stamps leases with: the
// database's on Postgres, this machine's on SQLite.
func storeClock(t *testing.T, c cascadeTarget) time.Time {
	t.Helper()
	if !c.postgre {
		return time.Now().UTC()
	}
	var now time.Time
	if err := c.db.QueryRowContext(context.Background(), `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	return now.UTC()
}

// stampAgo rewrites when the run's checks were last started to `ago`
// before now, by the clock the store stamps leases with.
func stampAgo(t *testing.T, c cascadeTarget, project, run string, ago time.Duration) {
	t.Helper()
	ctx := context.Background()
	var err error
	if c.postgre {
		_, err = c.db.ExecContext(ctx, `UPDATE executions SET checks_attempted_at = now() - $1::bigint * interval '1 microsecond'
			WHERE execution_id = $2 AND project_id = $3`, ago.Microseconds(), run, project)
	} else {
		_, err = c.db.ExecContext(ctx, `UPDATE executions SET checks_attempted_at = ? WHERE execution_id = ? AND project_id = ?`,
			time.Now().UTC().Add(-ago), run, project)
	}
	if err != nil {
		t.Fatalf("rewrite the stamp: %v", err)
	}
}

// SaveRunEnd saves the final status and, in the same statement, that
// the run's checks are owed; MarkRunChecksFinished settles them only
// for the input they were run with, and records which save that was;
// GetRunChecks and CountRunsAwaitingChecks report each step.
func TestSaveRunEndRecordsTheChecksAndMarkRunChecksFinishedSettlesThem(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			project, run := seedRunForChecks(t, c, "save")
			const maxAttempts = 5

			open, err := c.st.GetRunChecks(ctx, run, project)
			if err != nil || open.Ended || open.Input != "" || !open.FinishedAt.IsZero() || !open.AttemptedAt.IsZero() || open.LeaseAge != 0 {
				t.Fatalf("a started run: %+v %v", open, err)
			}
			if _, err := c.st.GetRunChecks(ctx, "no-such-run", project); !errors.Is(err, ErrNotFound) {
				t.Fatalf("a missing run: %v, want ErrNotFound", err)
			}

			at := time.Now().UTC().Truncate(time.Microsecond)
			endRunForChecks(t, c, project, run, `{"n":1}`)
			saved, err := c.st.GetExecution(ctx, run, project)
			if err != nil || saved.Status != events.StatusCompleted || saved.EndedAt == nil {
				t.Fatalf("the run after its end: %+v %v", saved, err)
			}
			owed, err := c.st.GetRunChecks(ctx, run, project)
			if err != nil || !owed.Ended || owed.Input != `{"n":1}` || !owed.FinishedAt.IsZero() ||
				owed.AttemptedAt.IsZero() || owed.Attempts != 0 || owed.FinishedSave != "" {
				t.Fatalf("after the end is saved: %+v %v", owed, err)
			}
			if n, err := c.st.CountRunsAwaitingChecks(ctx, project, maxAttempts); err != nil || n.Waiting != 1 || n.Stopped != 0 {
				t.Fatalf("count with one run owed: %+v %v", n, err)
			}

			// Another project never reaches this run.
			if _, err := c.st.SaveRunEnd(ctx, &events.Execution{ExecutionID: run, ProjectID: "other-" + project,
				Status: events.StatusCrashed}, "x", RunEndLease{}); !errors.Is(err, ErrNotFound) {
				t.Fatalf("another project's SaveRunEnd: %v, want ErrNotFound", err)
			}
			if ok, err := c.st.MarkRunChecksFinished(ctx, run, "other-"+project, `{"n":1}`, "save-1", at); err != nil || ok {
				t.Fatalf("another project's mark applied: %v %v", ok, err)
			}

			// Checks run with other input do not settle this run end.
			if ok, err := c.st.MarkRunChecksFinished(ctx, run, project, `{"n":0}`, "save-0", at); err != nil || ok {
				t.Fatalf("a mark with other input applied: %v %v", ok, err)
			}
			if got, err := c.st.GetRunChecks(ctx, run, project); err != nil || got.FinishedSave != "" || !got.FinishedAt.IsZero() {
				t.Fatalf("a refused mark left its save's name: %+v %v", got, err)
			}
			done := at.Add(3 * time.Second)
			if ok, err := c.st.MarkRunChecksFinished(ctx, run, project, `{"n":1}`, "save-1", done); err != nil || !ok {
				t.Fatalf("the mark: %v %v", ok, err)
			}
			settled, err := c.st.GetRunChecks(ctx, run, project)
			if err != nil || !settled.FinishedAt.Equal(done) || settled.Input != "" || settled.FinishedSave != "save-1" {
				t.Fatalf("after the mark: %+v %v", settled, err)
			}
			if n, err := c.st.CountRunsAwaitingChecks(ctx, project, maxAttempts); err != nil || n.Waiting != 0 || n.Stopped != 0 {
				t.Fatalf("count after the mark: %+v %v", n, err)
			}
			if ok, err := c.st.MarkRunChecksFinished(ctx, run, project, `{"n":1}`, "save-again", done); err != nil || ok {
				t.Fatalf("a second mark applied: %v %v", ok, err)
			}
			if got, err := c.st.GetRunChecks(ctx, run, project); err != nil || got.FinishedSave != "save-1" {
				t.Fatalf("a second mark changed the save's name: %+v %v", got, err)
			}

			// The run end saved again owes its checks again, from zero,
			// and no save is named as finished any more.
			endRunForChecks(t, c, project, run, `{"n":2}`)
			if _, _, err := c.st.ClaimRunChecks(ctx, RunChecksRef{ProjectID: project, ExecutionID: run}, RunChecksClaim{}, maxAttempts); err != nil {
				t.Fatal(err)
			}
			endRunForChecks(t, c, project, run, `{"n":3}`)
			reowed, err := c.st.GetRunChecks(ctx, run, project)
			if err != nil || !reowed.FinishedAt.IsZero() || reowed.Input != `{"n":3}` || reowed.Attempts != 0 || reowed.FinishedSave != "" {
				t.Fatalf("after the end is saved again: %+v %v", reowed, err)
			}

			// A mark that names no save leaves no name.
			if ok, err := c.st.MarkRunChecksFinished(ctx, run, project, `{"n":3}`, "", done); err != nil || !ok {
				t.Fatalf("a mark naming no save: %v %v", ok, err)
			}
			if got, err := c.st.GetRunChecks(ctx, run, project); err != nil || got.FinishedSave != "" || got.FinishedAt.IsZero() {
				t.Fatalf("after a mark naming no save: %+v %v", got, err)
			}
			endRunForChecks(t, c, project, run, `{"n":3}`)

			// A plain update leaves the checks as they stand.
			if err := c.st.UpdateExecution(ctx, &events.Execution{ExecutionID: run, ProjectID: project, OutputSummary: "later"}); err != nil {
				t.Fatal(err)
			}
			if same, err := c.st.GetRunChecks(ctx, run, project); err != nil || same.Input != `{"n":3}` || !same.FinishedAt.IsZero() {
				t.Fatalf("after a plain update: %+v %v", same, err)
			}
		})
	}
}

// The store stamps a lease with its own clock and measures the lease's
// age with the same clock: the database's on Postgres, this machine's
// on SQLite. The caller hands over no moment, only a length, so the
// clock of the process that asks plays no part. A run whose stamp is
// seven minutes old by that clock is past a six minute lease, and one
// whose stamp is five minutes old is inside it, whatever any other
// clock says.
func TestALeaseIsStampedAndJudgedByTheStoresOwnClock(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			const maxAttempts = 5
			lease := 6 * time.Minute
			project, run := seedRunForChecks(t, c, "clock")
			ref := RunChecksRef{ProjectID: project, ExecutionID: run}
			state := func() RunChecks {
				t.Helper()
				got, err := c.st.GetRunChecks(ctx, run, project)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			// between says whether a stamp lies between two readings of
			// the store's clock taken around the statement that wrote it.
			// Postgres keeps microseconds, so the readings are cut to
			// them.
			between := func(stamp, before, after time.Time) bool {
				return !stamp.Before(before.Truncate(time.Microsecond)) && !stamp.After(after)
			}

			before := storeClock(t, c)
			ended := time.Now().UTC()
			if held, err := c.st.SaveRunEnd(ctx, &events.Execution{ExecutionID: run, ProjectID: project,
				Status: events.StatusCompleted, EndedAt: &ended}, "in", RunEndLease{Holder: "srv_a", Length: lease, MustHold: true}); err != nil || !held {
				t.Fatalf("the save: held %v, %v", held, err)
			}
			after := storeClock(t, c)
			saved := state()
			if !between(saved.AttemptedAt, before, after) {
				t.Fatalf("the save stamped the lease %s, outside the store's clock between %s and %s", saved.AttemptedAt, before, after)
			}
			if saved.LeaseAge < 0 || saved.LeaseAge > storeClock(t, c).Sub(saved.AttemptedAt) {
				t.Fatalf("the lease's age is %s for a stamp of %s", saved.LeaseAge, saved.AttemptedAt)
			}

			// Five minutes old by the store's clock: inside the lease for
			// a save, for both kinds of claim and for the list.
			stampAgo(t, c, project, run, 5*time.Minute)
			if age := state().LeaseAge; age < 5*time.Minute || age > 5*time.Minute+30*time.Second {
				t.Fatalf("a stamp five minutes old reads as %s old", age)
			}
			if _, err := c.st.SaveRunEnd(ctx, &events.Execution{ExecutionID: run, ProjectID: project, Status: events.StatusCompleted},
				"in-b", RunEndLease{Holder: "srv_b", Length: lease, MustHold: true}); !errors.Is(err, ErrRunChecksHeld) {
				t.Fatalf("a save took a lease five minutes old: %v, want ErrRunChecksHeld", err)
			}
			for _, released := range []bool{false, true} {
				if _, ok, err := c.st.ClaimRunChecks(ctx, ref, RunChecksClaim{Holder: "srv_b", Length: lease, Released: released}, maxAttempts); err != nil || ok {
					t.Fatalf("a claim (released %v) took a lease five minutes old: %v %v", released, ok, err)
				}
			}
			if got := listedOf(t, c, project, lease, maxAttempts); len(got) != 0 {
				t.Fatalf("listed inside the lease: %v", got)
			}

			// Seven minutes old: past it. The list has the run and a
			// claim takes it, stamped with the store's clock again.
			stampAgo(t, c, project, run, 7*time.Minute)
			if age := state().LeaseAge; age < 7*time.Minute || age > 7*time.Minute+30*time.Second {
				t.Fatalf("a stamp seven minutes old reads as %s old", age)
			}
			if got := listedOf(t, c, project, lease, maxAttempts); len(got) != 1 || got[0] != run {
				t.Fatalf("listed past the lease: %v", got)
			}
			before = storeClock(t, c)
			won, ok, err := c.st.ClaimRunChecks(ctx, ref, RunChecksClaim{Holder: "srv_b", Length: lease}, maxAttempts)
			after = storeClock(t, c)
			if err != nil || !ok || won.Holder != "srv_b" || won.Attempts != 1 {
				t.Fatalf("the claim past the lease: %+v %v %v", won, ok, err)
			}
			if got := state(); !between(got.AttemptedAt, before, after) || !got.AttemptedAt.Equal(won.AttemptedAt) {
				t.Fatalf("the claim stamped the lease %s and reported %s, with the store's clock between %s and %s", got.AttemptedAt, won.AttemptedAt, before, after)
			}

			// And a save takes over a lease seven minutes old.
			stampAgo(t, c, project, run, 7*time.Minute)
			before = storeClock(t, c)
			if held, err := c.st.SaveRunEnd(ctx, &events.Execution{ExecutionID: run, ProjectID: project, Status: events.StatusCompleted},
				"in-a2", RunEndLease{Holder: "srv_a", Length: lease, MustHold: true}); err != nil || !held {
				t.Fatalf("a save past the lease: held %v, %v", held, err)
			}
			after = storeClock(t, c)
			if got := state(); got.Holder != "srv_a" || !between(got.AttemptedAt, before, after) {
				t.Fatalf("after the save past the lease: %+v", got)
			}
		})
	}
}

// listedOf is the project's runs in every page of the list of runs
// awaiting their checks, in the order listed.
func listedOf(t *testing.T, c cascadeTarget, project string, lease time.Duration, maxAttempts int) []string {
	t.Helper()
	var ids []string
	walkRunsAwaitingChecks(t, c, lease, maxAttempts, RunChecksPage{Projects: 7, PerProject: 50}, func(page []RunChecksRef) {
		for _, r := range page {
			if r.ProjectID == project {
				ids = append(ids, r.ExecutionID)
			}
		}
	})
	return ids
}

// walkRunsAwaitingChecks reads the list page after page, as the
// background pass does, and checks what every page must keep to: no
// more projects than asked for, no more runs of one project than asked
// for, each project's runs together, and no project listed twice.
func walkRunsAwaitingChecks(t *testing.T, c cascadeTarget, lease time.Duration, maxAttempts int, page RunChecksPage, each func(page []RunChecksRef)) {
	t.Helper()
	seen := map[string]bool{}
	for pages := 0; ; pages++ {
		if pages > 10000 {
			t.Fatal("the list never ended")
		}
		refs, err := c.st.ListRunsAwaitingChecks(context.Background(), lease, maxAttempts, page)
		if err != nil {
			t.Fatal(err)
		}
		if len(refs) == 0 {
			return
		}
		projects, last, runs := 0, "", 0
		for _, r := range refs {
			if r.ProjectID != last {
				if seen[r.ProjectID] {
					t.Fatalf("project %s is listed twice", r.ProjectID)
				}
				seen[r.ProjectID] = true
				projects, last, runs = projects+1, r.ProjectID, 0
			}
			if runs++; runs > page.PerProject {
				t.Fatalf("%d runs of project %s on one page, limit %d", runs, r.ProjectID, page.PerProject)
			}
		}
		if projects > page.Projects {
			t.Fatalf("%d projects on one page, limit %d", projects, page.Projects)
		}
		each(refs)
		page.AfterProject = last
	}
}

// ClaimRunChecks gives a run to one claimer only, leaves it alone while
// its last start is inside the lease, and stops at the attempt limit;
// ListRunsAwaitingChecks lists exactly what a claim would give;
// CountRunsAwaitingChecks tells the runs still tried from the ones the
// pass stopped on.
func TestClaimRunChecksHasOneWinnerALeaseAndALimit(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			const maxAttempts = 3
			lease := 10 * time.Minute
			project, run := seedRunForChecks(t, c, "claim")
			ref := RunChecksRef{ProjectID: project, ExecutionID: run}
			endRunForChecks(t, c, project, run, "in")
			mine := func() []string {
				t.Helper()
				return listedOf(t, c, project, lease, maxAttempts)
			}

			// Inside the lease: not listed, not claimed.
			stampAgo(t, c, project, run, lease/2)
			if got := mine(); len(got) != 0 {
				t.Fatalf("listed inside the lease: %v", got)
			}
			if _, ok, err := c.st.ClaimRunChecks(ctx, ref, RunChecksClaim{Length: lease}, maxAttempts); err != nil || ok {
				t.Fatalf("claimed inside the lease: %v %v", ok, err)
			}

			// Past the lease, eight claimers at once: one wins.
			stampAgo(t, c, project, run, lease+time.Second)
			if got := mine(); len(got) != 1 || got[0] != run {
				t.Fatalf("listed past the lease: %v", got)
			}
			var wg sync.WaitGroup
			var mu sync.Mutex
			wins, input := 0, ""
			for i := 0; i < 8; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					state, ok, err := c.st.ClaimRunChecks(ctx, ref, RunChecksClaim{Length: lease}, maxAttempts)
					if err != nil {
						t.Errorf("claim: %v", err)
						return
					}
					if ok {
						mu.Lock()
						wins++
						input = state.Input
						if state.Attempts != 1 || state.AttemptedAt.IsZero() {
							t.Errorf("the winning claim: %+v", state)
						}
						mu.Unlock()
					}
				}()
			}
			wg.Wait()
			if wins != 1 || input != "in" {
				t.Fatalf("%d claimers won (input %q), want exactly one", wins, input)
			}

			// Each later claim needs the lease to pass again, up to the
			// limit; then the run is listed and claimed no more.
			for attempt := 2; attempt <= maxAttempts; attempt++ {
				if _, ok, err := c.st.ClaimRunChecks(ctx, ref, RunChecksClaim{Length: lease}, maxAttempts); err != nil || ok {
					t.Fatalf("attempt %d was claimed inside the lease of the one before: %v %v", attempt, ok, err)
				}
				stampAgo(t, c, project, run, lease+time.Second)
				state, ok, err := c.st.ClaimRunChecks(ctx, ref, RunChecksClaim{Length: lease}, maxAttempts)
				if err != nil || !ok || state.Attempts != attempt {
					t.Fatalf("attempt %d: %+v %v %v", attempt, state, ok, err)
				}
				if n, err := c.st.CountRunsAwaitingChecks(ctx, project, maxAttempts); err != nil ||
					(attempt < maxAttempts && (n.Waiting != 1 || n.Stopped != 0)) ||
					(attempt == maxAttempts && (n.Waiting != 0 || n.Stopped != 1)) {
					t.Fatalf("count after attempt %d: %+v %v", attempt, n, err)
				}
			}
			stampAgo(t, c, project, run, lease+time.Second)
			if got := mine(); len(got) != 0 {
				t.Fatalf("listed after the last attempt: %v", got)
			}
			if _, ok, err := c.st.ClaimRunChecks(ctx, ref, RunChecksClaim{Length: lease}, maxAttempts); err != nil || ok {
				t.Fatalf("claimed after the last attempt: %v %v", ok, err)
			}

			// A finished run is not listed or claimed either.
			endRunForChecks(t, c, project, run, "in-2")
			if ok, err := c.st.MarkRunChecksFinished(ctx, run, project, "in-2", "save-2", time.Now().UTC()); err != nil || !ok {
				t.Fatalf("mark: %v %v", ok, err)
			}
			stampAgo(t, c, project, run, lease+time.Second)
			if got := mine(); len(got) != 0 {
				t.Fatalf("a finished run is listed: %v", got)
			}
			if _, ok, err := c.st.ClaimRunChecks(ctx, ref, RunChecksClaim{}, maxAttempts); err != nil || ok {
				t.Fatalf("a finished run was claimed: %v %v", ok, err)
			}
		})
	}
}

// The list of runs awaiting their checks is read a project at a time,
// so no number of runs in one project keeps another project's runs off
// it: each page holds a bounded number of projects and, of each, a
// bounded number of its runs, longest waiting first, and the page
// after a project starts with the next project.
func TestRunsAwaitingChecksAreListedAProjectAtATime(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			const maxAttempts = 5
			lease := 10 * time.Minute
			// Three projects: the first has 30 runs past their lease,
			// the second one, the third two and one more still inside
			// its lease.
			base := fmt.Sprintf("proj-checks-list-%d", time.Now().UnixNano())
			want := map[string][]string{}
			for _, p := range []struct {
				suffix string
				runs   int
			}{{"-a", 30}, {"-b", 1}, {"-c", 2}} {
				project := base + p.suffix
				if err := c.st.CreateProject(ctx, &Project{ProjectID: project, Name: project}); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = c.st.DeleteProject(context.Background(), project) })
				for i := 0; i < p.runs; i++ {
					run := fmt.Sprintf("run-%02d", i)
					if err := c.st.CreateExecution(ctx, &events.Execution{ExecutionID: run, ProjectID: project,
						Status: events.StatusStarted, StartedAt: time.Now().UTC()}); err != nil {
						t.Fatal(err)
					}
					endRunForChecks(t, c, project, run, "in")
					// The higher its number, the longer the run has waited.
					stampAgo(t, c, project, run, lease+time.Duration(i+1)*time.Minute)
					want[project] = append([]string{run}, want[project]...)
				}
			}
			inside := "run-inside"
			if err := c.st.CreateExecution(ctx, &events.Execution{ExecutionID: inside, ProjectID: base + "-c",
				Status: events.StatusStarted, StartedAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			endRunForChecks(t, c, base+"-c", inside, "in")

			for _, page := range []RunChecksPage{
				{Projects: 1, PerProject: 1},
				{Projects: 2, PerProject: 3},
				{Projects: 20, PerProject: 20},
				{Projects: 3, PerProject: 100},
			} {
				got := map[string][]string{}
				var order []string
				pages := 0
				walkRunsAwaitingChecks(t, c, lease, maxAttempts, page, func(refs []RunChecksRef) {
					pages++
					for _, r := range refs {
						if _, mine := want[r.ProjectID]; !mine {
							continue
						}
						if len(got[r.ProjectID]) == 0 {
							order = append(order, r.ProjectID)
						}
						got[r.ProjectID] = append(got[r.ProjectID], r.ExecutionID)
					}
				})
				for project, runs := range want {
					most := page.PerProject
					if most > len(runs) {
						most = len(runs)
					}
					if fmt.Sprint(got[project]) != fmt.Sprint(runs[:most]) {
						t.Fatalf("page %+v: project %s listed %v, want its %d longest waiting runs %v", page, project, got[project], most, runs[:most])
					}
				}
				// On SQLite the database holds these three projects only,
				// so the pages and their order are known exactly.
				if !c.postgre {
					if fmt.Sprint(order) != fmt.Sprint([]string{base + "-a", base + "-b", base + "-c"}) {
						t.Fatalf("page %+v: projects listed in the order %v", page, order)
					}
					if wantPages := (3 + page.Projects - 1) / page.Projects; pages != wantPages {
						t.Fatalf("page %+v: the three projects took %d pages, want %d", page, pages, wantPages)
					}
				}
			}

			// The page after the last project is empty, and a page that
			// starts after the first project does not go back to it.
			if refs, err := c.st.ListRunsAwaitingChecks(ctx, lease, maxAttempts, RunChecksPage{AfterProject: base + "-a", Projects: 1, PerProject: 5}); err != nil ||
				len(refs) == 0 || refs[0].ProjectID == base+"-a" {
				t.Fatalf("the page after the first project: %v %v", refs, err)
			}
		})
	}
}

// A run's lease is one process's at a time (migration 077). The save of
// a run's end takes it only when no other process holds it, and
// otherwise saves the input and leaves the holder's lease as it is, or
// saves nothing when it had to take it. A claim that takes released
// runs wins as soon as the holder gave the lease up; the background
// pass's claim still waits out the lease from the last start. A holder
// that never gave it up is passed over when its last start is as old as
// the lease is long. The finished mark ends the lease, and applies only
// to the input its checks ran for.
func TestARunsLeaseIsOneProcessAtATime(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			const maxAttempts = 5
			lease := 6 * time.Minute
			project, run := seedRunForChecks(t, c, "lease")
			ref := RunChecksRef{ProjectID: project, ExecutionID: run}
			save := func(input, holder string, must bool) (bool, error) {
				t.Helper()
				ended := time.Now().UTC()
				return c.st.SaveRunEnd(ctx, &events.Execution{ExecutionID: run, ProjectID: project,
					Status: events.StatusCompleted, EndedAt: &ended}, input,
					RunEndLease{Holder: holder, Length: lease, MustHold: must})
			}
			state := func() RunChecks {
				t.Helper()
				got, err := c.st.GetRunChecks(ctx, run, project)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}

			// A run that is not there, asked for with a lease that must be
			// taken, is not found: it is not reported as held.
			if _, err := c.st.SaveRunEnd(ctx, &events.Execution{ExecutionID: "no-such-run", ProjectID: project, Status: events.StatusCompleted},
				"x", RunEndLease{Holder: "srv_a", Length: lease, MustHold: true}); !errors.Is(err, ErrNotFound) {
				t.Fatalf("a missing run: %v, want ErrNotFound", err)
			}

			// Process A ends the run: it takes the lease with the save.
			if held, err := save("in-a", "srv_a", true); err != nil || !held {
				t.Fatalf("the first save: held %v, %v", held, err)
			}
			first := state()
			if first.Holder != "srv_a" || first.AttemptedAt.IsZero() || first.Input != "in-a" {
				t.Fatalf("after A's save: %+v", first)
			}

			// A minute on, process B is sent the run's end. A save that
			// must take the lease saves nothing.
			stampAgo(t, c, project, run, time.Minute)
			stamped := state().AttemptedAt
			if _, err := save("in-b", "srv_b", true); !errors.Is(err, ErrRunChecksHeld) {
				t.Fatalf("B's save that had to take the lease: %v, want ErrRunChecksHeld", err)
			}
			if got := state(); got.Holder != "srv_a" || got.Input != "in-a" || !got.AttemptedAt.Equal(stamped) {
				t.Fatalf("a refused save changed the run: %+v", got)
			}
			// A save that need not take it saves the input and leaves A's
			// lease as it is.
			if held, err := save("in-b", "srv_b", false); err != nil || held {
				t.Fatalf("B's save beside A's lease: held %v, %v", held, err)
			}
			if got := state(); got.Holder != "srv_a" || got.Input != "in-b" || !got.AttemptedAt.Equal(stamped) || got.Attempts != 0 || !got.FinishedAt.IsZero() {
				t.Fatalf("after B's save beside A's lease: %+v", got)
			}
			// No claim wins while A holds it, and A's checks cannot mark
			// the run finished for an input they did not run for.
			for _, released := range []bool{false, true} {
				if _, ok, err := c.st.ClaimRunChecks(ctx, ref, RunChecksClaim{Holder: "srv_b", Length: lease, Released: released}, maxAttempts); err != nil || ok {
					t.Fatalf("a claim (released %v) won against A's live lease: %v %v", released, ok, err)
				}
			}
			if ok, err := c.st.MarkRunChecksFinished(ctx, run, project, "in-a", "save-a", time.Now().UTC()); err != nil || ok {
				t.Fatalf("A's mark applied to B's input: %v %v", ok, err)
			}

			// Only the holder can give the lease up, and giving it up
			// leaves the last start as it was.
			if err := c.st.ReleaseRunChecks(ctx, run, project, "srv_b"); err != nil {
				t.Fatal(err)
			}
			if got := state(); got.Holder != "srv_a" {
				t.Fatalf("B gave up A's lease: %+v", got)
			}
			if err := c.st.ReleaseRunChecks(ctx, run, project, "srv_a"); err != nil {
				t.Fatal(err)
			}
			if got := state(); got.Holder != "" || !got.AttemptedAt.Equal(stamped) || got.Input != "in-b" {
				t.Fatalf("after A gave the lease up: %+v", got)
			}
			// The background pass still waits out the lease from the last
			// start. A claim that takes released runs wins now.
			if _, ok, err := c.st.ClaimRunChecks(ctx, ref, RunChecksClaim{Holder: "srv_c", Length: lease}, maxAttempts); err != nil || ok {
				t.Fatalf("the pass claimed a released run inside the lease: %v %v", ok, err)
			}
			won, ok, err := c.st.ClaimRunChecks(ctx, ref, RunChecksClaim{Holder: "srv_b", Length: lease, Released: true}, maxAttempts)
			if err != nil || !ok || won.Input != "in-b" || won.Attempts != 1 || won.Holder != "srv_b" {
				t.Fatalf("B's claim of the released run: %+v %v %v", won, ok, err)
			}
			if got := state(); got.Holder != "srv_b" || !got.AttemptedAt.After(stamped) || got.Attempts != 1 {
				t.Fatalf("after B's claim: %+v", got)
			}

			// The holder's own later save keeps the lease and stamps it.
			stampAgo(t, c, project, run, time.Minute)
			stamped = state().AttemptedAt
			if held, err := save("in-b2", "srv_b", true); err != nil || !held {
				t.Fatalf("the holder's own save: held %v, %v", held, err)
			}
			if got := state(); got.Holder != "srv_b" || !got.AttemptedAt.After(stamped) || got.Attempts != 0 {
				t.Fatalf("after the holder's own save: %+v", got)
			}

			// B stops without a word. Inside the lease its name still
			// holds; past it, the background pass's claim takes the lease
			// over, and so does a save.
			stampAgo(t, c, project, run, lease-time.Minute)
			if held, err := save("in-a2", "srv_a", false); err != nil || held {
				t.Fatalf("A's save inside a stopped holder's lease: held %v, %v", held, err)
			}
			if _, ok, err := c.st.ClaimRunChecks(ctx, ref, RunChecksClaim{Holder: "srv_c", Length: lease}, maxAttempts); err != nil || ok {
				t.Fatalf("the pass's claim inside a stopped holder's lease: %v %v", ok, err)
			}
			stampAgo(t, c, project, run, lease+time.Second)
			if _, ok, err := c.st.ClaimRunChecks(ctx, ref, RunChecksClaim{Holder: "srv_c", Length: lease}, maxAttempts); err != nil || !ok {
				t.Fatalf("the pass's claim past a stopped holder's lease: %v %v", ok, err)
			}
			stampAgo(t, c, project, run, 3*lease)
			if held, err := save("in-a3", "srv_a", true); err != nil || !held {
				t.Fatalf("A's save past a stopped holder's lease: held %v, %v", held, err)
			}
			if got := state(); got.Holder != "srv_a" || got.LeaseAge > time.Minute || got.Input != "in-a3" {
				t.Fatalf("after A took the lease over: %+v", got)
			}

			// The finished mark ends the lease, and a run with no checks
			// owed has no lease to respect.
			if ok, err := c.st.MarkRunChecksFinished(ctx, run, project, "in-a3", "save-a3", time.Now().UTC()); err != nil || !ok {
				t.Fatalf("the mark: %v %v", ok, err)
			}
			if got := state(); got.Holder != "" || got.Input != "" || got.FinishedAt.IsZero() || got.FinishedSave != "save-a3" {
				t.Fatalf("after the mark: %+v", got)
			}
			if held, err := save("in-b3", "srv_b", true); err != nil || !held {
				t.Fatalf("a save after the mark: held %v, %v", held, err)
			}
			// A save that names no holder takes an open lease for nobody.
			if err := c.st.ReleaseRunChecks(ctx, run, project, "srv_b"); err != nil {
				t.Fatal(err)
			}
			if held, err := save("in-none", "", false); err != nil || !held {
				t.Fatalf("a save naming no holder: held %v, %v", held, err)
			}
			if got := state(); got.Holder != "" || got.Input != "in-none" {
				t.Fatalf("after a save naming no holder: %+v", got)
			}
		})
	}
}

// Migration 075 marks every run that ended before it as checked at the
// run's own end time (its start time when no end time was saved), and
// leaves runs still open alone.
func TestRunsEndedBeforeTheChecksWereRecordedCountAsChecked(t *testing.T) {
	for _, d := range upgradeDialects(t) {
		t.Run(d.name, func(t *testing.T) {
			dsn, db := buildAt(t, d, "run_checks", 74, false)
			started := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
			ended := started.Add(90 * time.Second)
			if _, err := db.Exec(d.q(`INSERT INTO projects (project_id, name, created_at) VALUES (?, ?, ?)`),
				"proj_before", "proj_before", started); err != nil {
				t.Fatal(err)
			}
			for _, r := range []struct {
				id, status string
				ended      any // any: NULL or the end time
			}{
				{"run-completed", "completed", ended},
				{"run-crashed", "crashed", ended},
				{"run-halted", "halted", ended},
				{"run-timeout", "timeout", ended},
				{"run-invalid", "validation_failed", ended},
				{"run-no-end-time", "completed", nil},
				{"run-open", "started", nil},
				{"run-paused", "awaiting_human", nil},
			} {
				if _, err := db.Exec(d.q(`INSERT INTO executions (execution_id, project_id, status, started_at, ended_at) VALUES (?, ?, ?, ?, ?)`),
					r.id, "proj_before", r.status, started, r.ended); err != nil {
					t.Fatal(err)
				}
			}
			upgraded, closeDB, err := d.open(dsn)
			if err != nil {
				t.Fatalf("upgrade: %v", err)
			}
			defer closeDB()
			count := func(where string) int {
				t.Helper()
				var n int
				if err := upgraded.QueryRow(`SELECT COUNT(*) FROM executions WHERE ` + where).Scan(&n); err != nil {
					t.Fatalf("%s: %v", where, err)
				}
				return n
			}
			if n := count(`ended_at IS NOT NULL AND checks_finished_at = ended_at`); n != 5 {
				t.Errorf("%d ended runs are marked as checked at their end time, want 5", n)
			}
			if n := count(`execution_id = 'run-no-end-time' AND checks_finished_at = started_at`); n != 1 {
				t.Errorf("the ended run with no end time is not marked as checked at its start time")
			}
			if n := count(`status IN ('started', 'awaiting_human') AND checks_finished_at IS NULL`); n != 2 {
				t.Errorf("%d open runs were left alone, want 2", n)
			}
			if n := count(`checks_input IS NOT NULL OR checks_attempts <> 0 OR checks_attempted_at IS NOT NULL`); n != 0 {
				t.Errorf("%d runs from before the upgrade await checks, want none", n)
			}
		})
	}
}
