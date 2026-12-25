package store

// A stop kept on its run (migration 080, run_stop.go), on SQLite and,
// when MESEDI_TEST_POSTGRES_DSN is set, on Postgres: every statement is
// written once for each database, so each is driven here.

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// seedRunForStop makes a project and one run in it with the status
// given, removed when the test ends, and returns their ids.
func seedRunForStop(t *testing.T, c cascadeTarget, label string, status events.ExecutionStatus) (project, run string) {
	t.Helper()
	ctx := context.Background()
	suffix := fmt.Sprintf("%s-%d", label, time.Now().UnixNano())
	project, run = "proj-stop-"+suffix, "exec-stop-"+suffix
	if err := c.st.CreateProject(ctx, &Project{ProjectID: project, Name: project}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.st.DeleteProject(context.Background(), project) })
	if err := c.st.CreateExecution(ctx, &events.Execution{ExecutionID: run, ProjectID: project,
		Status: status, StartedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	return project, run
}

// A stop is saved on a run that is going and read back as kept; the
// first delivery is recorded once; and a second stop for the same run
// keeps when the first was asked and takes the later reason.
func TestKeepRunStopSavesTheStopAndMarkRunStopDeliveredRecordsItsFirstDelivery(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			project, run := seedRunForStop(t, c, "keep", events.StatusStarted)

			none, err := c.st.GetRunStop(ctx, run, project)
			if err != nil || none.Kept() || none.Ended || !none.RequestedAt.IsZero() || none.Reason != "" || !none.DeliveredAt.IsZero() {
				t.Fatalf("a run no stop was asked of: %+v %v", none, err)
			}
			if applied, err := c.st.MarkRunStopDelivered(ctx, run, project, time.Now().UTC()); err != nil || applied {
				t.Fatalf("a delivery recorded on a run with no stop: applied %v, %v", applied, err)
			}

			first := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
			got, kept, err := c.st.KeepRunStop(ctx, run, project, "the first reason", first)
			if err != nil || !kept || !got.Kept() || !got.RequestedAt.Equal(first) || got.Reason != "the first reason" || !got.DeliveredAt.IsZero() {
				t.Fatalf("the first stop: %+v kept %v %v", got, kept, err)
			}
			read, err := c.st.GetRunStop(ctx, run, project)
			if err != nil || !read.Kept() || !read.RequestedAt.Equal(first) || read.Reason != "the first reason" || !read.DeliveredAt.IsZero() {
				t.Fatalf("the stop read back: %+v %v", read, err)
			}

			delivered := first.Add(time.Minute)
			if applied, err := c.st.MarkRunStopDelivered(ctx, run, project, delivered); err != nil || !applied {
				t.Fatalf("the first delivery: applied %v, %v", applied, err)
			}
			if applied, err := c.st.MarkRunStopDelivered(ctx, run, project, delivered.Add(time.Minute)); err != nil || applied {
				t.Fatalf("a second delivery was recorded over the first: applied %v, %v", applied, err)
			}

			// A second stop: the first time stays, the reason is the
			// latest, and the first delivery stays recorded.
			again, kept, err := c.st.KeepRunStop(ctx, run, project, "the second reason", first.Add(30*time.Minute))
			if err != nil || !kept || !again.RequestedAt.Equal(first) || again.Reason != "the second reason" || !again.DeliveredAt.Equal(delivered) {
				t.Fatalf("the second stop: %+v kept %v %v", again, kept, err)
			}
			read, err = c.st.GetRunStop(ctx, run, project)
			if err != nil || !read.Kept() || !read.RequestedAt.Equal(first) || read.Reason != "the second reason" || !read.DeliveredAt.Equal(delivered) {
				t.Fatalf("after the second stop the row says %+v %v", read, err)
			}
		})
	}
}

// A stop is kept on a run with any status that is not final, and on no
// run that has ended: the statuses in the statement that saves the stop
// are those ExecutionStatus.IsTerminal names.
func TestAStopIsKeptOnlyOnARunThatIsStillGoing(t *testing.T) {
	statuses := []events.ExecutionStatus{events.StatusStarted, events.StatusAwaitingHuman, events.StatusCompleted,
		events.StatusCrashed, events.StatusHalted, events.StatusTimeout, events.StatusValidationFailed}
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			for _, status := range statuses {
				project, run := seedRunForStop(t, c, string(status), status)
				got, kept, err := c.st.KeepRunStop(ctx, run, project, "stop", time.Now().UTC())
				if err != nil {
					t.Fatalf("%s: %v", status, err)
				}
				if kept == status.IsTerminal() || got.Ended != status.IsTerminal() {
					t.Errorf("a stop for a %s run: kept %v, said ended %v; the run has ended: %v", status, kept, got.Ended, status.IsTerminal())
				}
				read, err := c.st.GetRunStop(ctx, run, project)
				if err != nil || read.Kept() == status.IsTerminal() || read.RequestedAt.IsZero() == kept {
					t.Errorf("a %s run's row after the stop: %+v %v", status, read, err)
				}
			}
		})
	}
}

// A stop kept while the run was going is no longer one to deliver once
// the run has ended, and the row keeps when it was asked and that it
// was never delivered.
func TestAKeptStopIsNoLongerKeptOnceTheRunEnds(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			project, run := seedRunForStop(t, c, "ends", events.StatusStarted)
			asked := time.Now().UTC().Truncate(time.Microsecond)
			if _, kept, err := c.st.KeepRunStop(ctx, run, project, "stop", asked); err != nil || !kept {
				t.Fatalf("the stop: kept %v %v", kept, err)
			}
			ended := time.Now().UTC()
			if err := c.st.UpdateExecution(ctx, &events.Execution{ExecutionID: run, ProjectID: project,
				Status: events.StatusCompleted, EndedAt: &ended}); err != nil {
				t.Fatal(err)
			}
			read, err := c.st.GetRunStop(ctx, run, project)
			if err != nil || read.Kept() || !read.Ended || !read.RequestedAt.Equal(asked) || read.Reason != "stop" || !read.DeliveredAt.IsZero() {
				t.Fatalf("the row after the run ended: %+v %v", read, err)
			}
			late, kept, err := c.st.KeepRunStop(ctx, run, project, "a later stop", time.Now().UTC())
			if err != nil || kept || !late.Ended {
				t.Fatalf("a stop for the ended run: %+v kept %v %v", late, kept, err)
			}
			if read, _ = c.st.GetRunStop(ctx, run, project); read.Reason != "stop" || !read.RequestedAt.Equal(asked) {
				t.Fatalf("a stop for the ended run changed its row: %+v", read)
			}
		})
	}
}

// A stop reaches the run of the project named and no other: a run the
// project does not have is ErrNotFound, and another project's run under
// the same id is left as it was.
func TestAStopIsKeptOnTheNamedProjectsRunOnly(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			project, run := seedRunForStop(t, c, "own", events.StatusStarted)
			other := project + "-other"
			if err := c.st.CreateProject(ctx, &Project{ProjectID: other, Name: other}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.st.DeleteProject(context.Background(), other) })

			if _, kept, err := c.st.KeepRunStop(ctx, run, other, "stop", time.Now().UTC()); !errors.Is(err, ErrNotFound) || kept {
				t.Fatalf("a stop for a run the project does not have: kept %v, %v; want ErrNotFound", kept, err)
			}
			if _, err := c.st.GetRunStop(ctx, run, other); !errors.Is(err, ErrNotFound) {
				t.Fatalf("reading a run the project does not have: %v, want ErrNotFound", err)
			}
			if applied, err := c.st.MarkRunStopDelivered(ctx, run, other, time.Now().UTC()); err != nil || applied {
				t.Fatalf("a delivery recorded for a run the project does not have: applied %v, %v", applied, err)
			}
			if read, err := c.st.GetRunStop(ctx, run, project); err != nil || !read.RequestedAt.IsZero() {
				t.Fatalf("the other project's stop reached this project's run: %+v %v", read, err)
			}

			// The same id in both projects: each run has its own stop.
			if err := c.st.CreateExecution(ctx, &events.Execution{ExecutionID: run, ProjectID: other,
				Status: events.StatusStarted, StartedAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			if _, kept, err := c.st.KeepRunStop(ctx, run, other, "the other project's stop", time.Now().UTC()); err != nil || !kept {
				t.Fatalf("the other project's stop: kept %v %v", kept, err)
			}
			if _, err := c.st.MarkRunStopDelivered(ctx, run, other, time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
			if read, err := c.st.GetRunStop(ctx, run, project); err != nil || !read.RequestedAt.IsZero() || !read.DeliveredAt.IsZero() {
				t.Fatalf("a stop for the other project's run under the same id reached this one: %+v %v", read, err)
			}
		})
	}
}

// Saving a stop and recording its delivery are saves: each tells the
// caller's notice first and is not made when the notice refuses.
// Reading a stop is not a save. The stop is saved by a statement that
// returns a row, and a refused one of those is answered as its request
// having ended (save_notice.go).
func TestSavingAStopTellsTheCallerBeforeItSaves(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			project, run := seedRunForStop(t, c, "notice", events.StatusStarted)
			refused := errors.New("the caller refused this save")
			asked := 0
			ctx := BeforeSaving(context.Background(), func() error { asked++; return refused })

			if _, kept, err := c.st.KeepRunStop(ctx, run, project, "stop", time.Now().UTC()); !errors.Is(err, context.Canceled) || kept || asked != 1 {
				t.Fatalf("a refused save of a stop: kept %v, %v, notice asked %d times", kept, err, asked)
			}
			if read, err := c.st.GetRunStop(ctx, run, project); err != nil || !read.RequestedAt.IsZero() || asked != 1 {
				t.Fatalf("after the refused save the row says %+v %v (notice asked %d times; a read asks nothing)", read, err, asked)
			}
			if _, kept, err := c.st.KeepRunStop(context.Background(), run, project, "stop", time.Now().UTC()); err != nil || !kept {
				t.Fatalf("the stop: kept %v %v", kept, err)
			}
			if applied, err := c.st.MarkRunStopDelivered(ctx, run, project, time.Now().UTC()); !errors.Is(err, refused) || applied || asked != 2 {
				t.Fatalf("a refused save of a delivery: applied %v, %v, notice asked %d times", applied, err, asked)
			}
			if read, err := c.st.GetRunStop(ctx, run, project); err != nil || !read.DeliveredAt.IsZero() {
				t.Fatalf("after the refused save the row says %+v %v", read, err)
			}
		})
	}
}
