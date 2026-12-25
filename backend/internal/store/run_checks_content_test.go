package store

// Checks owed for content that reaches a run after it ended (migration
// 079, run_checks_content.go), on SQLite and, when
// MESEDI_TEST_POSTGRES_DSN is set, on Postgres.
//
// The store stamps when content came by its own clock. To put that
// moment in the past a test rewrites the stamp in the row (contentAgo),
// counted from the same clock the store reads.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// contentAgo rewrites when content last reached the run to `ago` before
// now, by the clock the store stamps it with.
func contentAgo(t *testing.T, c cascadeTarget, project, run string, ago time.Duration) {
	t.Helper()
	ctx := context.Background()
	var err error
	if c.postgre {
		_, err = c.db.ExecContext(ctx, `UPDATE executions SET checks_content_at = now() - $1::bigint * interval '1 microsecond'
			WHERE execution_id = $2 AND project_id = $3`, ago.Microseconds(), run, project)
	} else {
		_, err = c.db.ExecContext(ctx, `UPDATE executions SET checks_content_at = ? WHERE execution_id = ? AND project_id = ?`,
			time.Now().UTC().Add(-ago), run, project)
	}
	if err != nil {
		t.Fatalf("rewrite when the content came: %v", err)
	}
}

// addRunForChecks adds one more run to the project, with the status
// given.
func addRunForChecks(t *testing.T, c cascadeTarget, project, run string, status events.ExecutionStatus) {
	t.Helper()
	e := &events.Execution{ExecutionID: run, ProjectID: project, Status: status, StartedAt: time.Now().UTC()}
	if status.IsTerminal() {
		ended := time.Now().UTC()
		e.EndedAt = &ended
	}
	if err := c.st.CreateExecution(context.Background(), e); err != nil {
		t.Fatal(err)
	}
}

func lateEvent(run, id string, seq int) events.Event {
	return events.Event{EventID: id, ExecutionID: run, EventType: events.EventTypeToolCall, Sequence: seq,
		Timestamp: time.Now().UTC().Truncate(time.Microsecond), Payload: json.RawMessage(`{"tool_name":"t"}`)}
}

func mustChecks(t *testing.T, c cascadeTarget, project, run string) RunChecks {
	t.Helper()
	got, err := c.st.GetRunChecks(context.Background(), run, project)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// withSave replaces the save name in a checks input and keeps every
// other member; lateInput takes the input the run awaits its checks
// with, else the input of its last finished checks, else the one for a
// run with none.
func TestTheInputAnEndedRunGetsWhenContentReachesIt(t *testing.T) {
	out, ok := withSave(`{"sent":"abc","save":"old","crash_type":"ValueError","n":1}`, "new")
	var members map[string]any // any: the members of a JSON object
	if err := json.Unmarshal([]byte(out), &members); err != nil || !ok {
		t.Fatalf("withSave gave %q %v: %v", out, ok, err)
	}
	if want := map[string]any{"sent": "abc", "save": "new", "crash_type": "ValueError", "n": float64(1)}; !reflect.DeepEqual(members, want) { // any: as above
		t.Fatalf("withSave gave %v, want %v", members, want)
	}
	if out, ok := withSave(`{"sent":"abc"}`, "new"); !ok || out != `{"save":"new","sent":"abc"}` {
		t.Fatalf("an input with no save name became %q %v", out, ok)
	}
	for _, bad := range []string{"", "x", "null", "[1]", `"text"`} {
		if out, ok := withSave(bad, "new"); ok || out != "" {
			t.Errorf("withSave(%q) gave %q %v, want nothing", bad, out, ok)
		}
	}

	late := &LateContent{Save: "new", NoRecord: `{"save":"new","no_run_end":true}`}
	text := func(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
	for _, c := range []struct {
		name string
		run  lateRun
		want string
	}{
		{"the input it awaits its checks with", lateRun{input: text(`{"save":"a","k":1}`), last: text(`{"save":"b","k":2}`)}, `{"k":1,"save":"new"}`},
		{"the input of its last finished checks", lateRun{last: text(`{"save":"b","k":2}`)}, `{"k":2,"save":"new"}`},
		{"no input at all", lateRun{}, late.NoRecord},
		{"an input that cannot be read, with a last one that can", lateRun{input: text("x"), last: text(`{"k":2}`)}, `{"k":2,"save":"new"}`},
		{"inputs that cannot be read", lateRun{input: text("x"), last: text("y")}, late.NoRecord},
	} {
		if got := lateInput(c.run, late); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

// CreateEndedExecutionSent saves a run already ended and, in the same
// statement, that its checks are owed and when its content came. Sent
// again it saves nothing. A status that is not final, or no input,
// owes nothing.
func TestCreateEndedExecutionSentRecordsTheChecksOwed(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			project, open := seedRunForChecks(t, c, "ended")
			const maxAttempts = 5
			ended := time.Now().UTC()
			record := func(id string, status events.ExecutionStatus) *events.Execution {
				e := &events.Execution{ExecutionID: id, ProjectID: project, Status: status, StartedAt: ended.Add(-time.Minute)}
				if status.IsTerminal() {
					e.EndedAt = &ended
				}
				return e
			}

			before := storeClock(t, c)
			run := open + "-ended"
			if created, err := c.st.CreateEndedExecutionSent(ctx, record(run, events.StatusCrashed), "fp-1", `{"save":"s1"}`); err != nil || !created {
				t.Fatalf("CreateEndedExecutionSent: %v %v", created, err)
			}
			after := storeClock(t, c)
			owed := mustChecks(t, c, project, run)
			if !owed.Ended || owed.Input != `{"save":"s1"}` || owed.Attempts != 0 || owed.Holder != "" ||
				!owed.AttemptedAt.IsZero() || !owed.FinishedAt.IsZero() {
				t.Fatalf("a run saved already ended: %+v", owed)
			}
			if owed.ContentAt.Before(before.Add(-time.Second)) || owed.ContentAt.After(after.Add(time.Second)) {
				t.Fatalf("its content is stamped %v, the store's clock read %v before and %v after", owed.ContentAt, before, after)
			}
			if n, err := c.st.CountRunsAwaitingChecks(ctx, project, maxAttempts); err != nil || n.Waiting != 1 || n.Stopped != 0 {
				t.Fatalf("count with one run saved already ended: %+v %v", n, err)
			}

			// Sent again: nothing is saved and nothing owed changes.
			if created, err := c.st.CreateEndedExecutionSent(ctx, record(run, events.StatusCrashed), "fp-1", `{"save":"s2"}`); err != nil || created {
				t.Fatalf("the same run saved again: %v %v, want not created", created, err)
			}
			if again := mustChecks(t, c, project, run); again.Input != owed.Input || !again.ContentAt.Equal(owed.ContentAt) {
				t.Fatalf("the same run saved again changed what is owed: %+v, was %+v", again, owed)
			}

			// A status that is not final owes nothing, whatever input
			// comes with it; nor does an ended run with no input.
			if created, err := c.st.CreateEndedExecutionSent(ctx, record(run+"-open", events.StatusStarted), "fp-2", `{"save":"s3"}`); err != nil || !created {
				t.Fatalf("a started run: %v %v", created, err)
			}
			if created, err := c.st.CreateEndedExecutionSent(ctx, record(run+"-plain", events.StatusCompleted), "fp-3", ""); err != nil || !created {
				t.Fatalf("an ended run with no input: %v %v", created, err)
			}
			for _, id := range []string{run + "-open", run + "-plain"} {
				if got := mustChecks(t, c, project, id); got.Input != "" || !got.ContentAt.IsZero() {
					t.Errorf("%s: %+v, want nothing owed", id, got)
				}
			}
			if n, err := c.st.CountRunsAwaitingChecks(ctx, project, maxAttempts); err != nil || n.Waiting != 1 {
				t.Fatalf("count at the end: %+v %v", n, err)
			}
		})
	}
}

// A save of events with SentInfo.Late marks exactly the ended runs it
// saved an event to: not a run still open, not a run whose event was
// saved before, and not a run of a save made without Late. A marked run
// keeps what its run end sent under the new save name, awaits its
// checks from no attempt, and a finished mark for its old input no
// longer applies.
func TestSavingAnEventToAnEndedRunOwesItsChecksAgain(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			project, open := seedRunForChecks(t, c, "late")
			checked, running, never, repeat := open+"-checked", open+"-running", open+"-never", open+"-repeat"
			for _, run := range []string{checked, running, repeat} {
				addRunForChecks(t, c, project, run, events.StatusStarted)
			}
			// never: ended with nothing recorded about its checks.
			addRunForChecks(t, c, project, never, events.StatusCompleted)
			// repeat: holds its event already, then ends and is checked.
			saved := lateEvent(repeat, repeat+"-e1", 1)
			if err := c.st.SaveEvents(ctx, project, []events.Event{saved}); err != nil {
				t.Fatal(err)
			}
			at := time.Now().UTC().Truncate(time.Microsecond)
			for _, run := range []string{checked, repeat} {
				in := `{"sent":"` + run + `","save":"first","crash_type":"ValueError"}`
				endRunForChecks(t, c, project, run, in)
				if ok, err := c.st.MarkRunChecksFinished(ctx, run, project, in, "first", at); err != nil || !ok {
					t.Fatalf("mark %s: %v %v", run, ok, err)
				}
			}
			// running: its checks are under way, held by a process.
			runningInput := `{"sent":"running","save":"first"}`
			if _, err := c.st.SaveRunEnd(ctx, &events.Execution{ExecutionID: running, ProjectID: project, Status: events.StatusCompleted, EndedAt: &at},
				runningInput, RunEndLease{Holder: "srv_a", Length: time.Hour}); err != nil {
				t.Fatal(err)
			}
			held := mustChecks(t, c, project, running)

			// A save without Late marks nothing.
			if _, err := c.st.SaveEventsSent(ctx, project, []events.Event{lateEvent(checked, checked+"-own", 5)}, SentInfo{Sent: map[string]string{}}); err != nil {
				t.Fatal(err)
			}
			if got := mustChecks(t, c, project, checked); got.Input != "" || got.FinishedAt.IsZero() {
				t.Fatalf("a save Mesedi makes for itself left %+v, want the run still checked", got)
			}

			late := &LateContent{Save: "late-1", NoRecord: `{"save":"late-1","no_run_end":true}`, Runs: []string{"left over"}}
			batch := []events.Event{
				lateEvent(open, open+"-e1", 1),
				lateEvent(running, running+"-e1", 1),
				lateEvent(checked, checked+"-e1", 1),
				lateEvent(checked, checked+"-e2", 2),
				lateEvent(never, never+"-e1", 1),
				saved,
			}
			before := storeClock(t, c)
			inserted, err := c.st.SaveEventsSent(ctx, project, batch, SentInfo{Sent: map[string]string{}, Late: late})
			if err != nil {
				t.Fatal(err)
			}
			if len(inserted) != 5 || inserted[repeat+"-e1"] {
				t.Fatalf("inserted %v, want every event but the one saved before", inserted)
			}
			if want := []string{checked, never, running}; !reflect.DeepEqual(late.Runs, want) {
				t.Fatalf("the save marked %v, want %v", late.Runs, want)
			}
			for run, want := range map[string]string{
				checked: `{"crash_type":"ValueError","save":"late-1","sent":"` + checked + `"}`,
				running: `{"save":"late-1","sent":"running"}`,
				never:   late.NoRecord,
			} {
				got := mustChecks(t, c, project, run)
				if got.Input != want || !got.FinishedAt.IsZero() || got.FinishedSave != "" || got.Attempts != 0 ||
					got.ContentAt.Before(before.Add(-time.Second)) {
					t.Errorf("%s after the late event: %+v, want input %s", run, got, want)
				}
			}
			// The lease of the checks under way is left as it was, and
			// their finished mark no longer applies.
			if got := mustChecks(t, c, project, running); got.Holder != "srv_a" || !got.AttemptedAt.Equal(held.AttemptedAt) {
				t.Errorf("the late event changed the lease of the checks under way: %+v, was %+v", got, held)
			}
			if ok, err := c.st.MarkRunChecksFinished(ctx, running, project, runningInput, "first", at); err != nil || ok {
				t.Fatalf("the finished mark of the checks the event overtook applied: %v %v", ok, err)
			}
			for _, run := range []string{open, repeat} {
				if got := mustChecks(t, c, project, run); got.Input != "" || !got.ContentAt.IsZero() {
					t.Errorf("%s: %+v, want nothing owed", run, got)
				}
			}
			if got := mustChecks(t, c, project, repeat); got.FinishedAt.IsZero() {
				t.Errorf("the run whose event was saved before is no longer marked as checked: %+v", got)
			}

			// The mark for the new input applies, keeps the input for the
			// next late event and clears when the content came.
			in := mustChecks(t, c, project, checked).Input
			if ok, err := c.st.MarkRunChecksFinished(ctx, checked, project, in, "late-1", at); err != nil || !ok {
				t.Fatalf("the mark for the late input: %v %v", ok, err)
			}
			if got := mustChecks(t, c, project, checked); got.Input != "" || got.FinishedSave != "late-1" || !got.ContentAt.IsZero() {
				t.Fatalf("after the mark: %+v", got)
			}
			next := &LateContent{Save: "late-2", NoRecord: "{}"}
			if _, err := c.st.SaveEventsSent(ctx, project, []events.Event{lateEvent(checked, checked+"-e3", 3)}, SentInfo{Sent: map[string]string{}, Late: next}); err != nil {
				t.Fatal(err)
			}
			if got := mustChecks(t, c, project, checked); got.Input != `{"crash_type":"ValueError","save":"late-2","sent":"`+checked+`"}` {
				t.Fatalf("a second late event left the input %s", got.Input)
			}
			// A run end saved after that owes the run end's own checks,
			// with no content time: its checks start at once.
			endRunForChecks(t, c, project, checked, `{"sent":"again","save":"end-2"}`)
			if got := mustChecks(t, c, project, checked); got.Input != `{"sent":"again","save":"end-2"}` || !got.ContentAt.IsZero() {
				t.Fatalf("a run end saved after late content left %+v", got)
			}
		})
	}
}

// The background pass's claim, and the list it reads, take a run that
// received content after it ended only once the content has been quiet
// for the claim's quiet time; then whatever the run's last start, when
// no process holds it and no claim has started its checks since. After
// such a start the lease decides, as for any run. A waiting request's
// claim is not held back by the quiet time.
func TestLateContentIsClaimedOnceItHasBeenQuiet(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			project, run := seedRunForChecks(t, c, "quiet")
			const maxAttempts = 5
			const lease, quiet = 6 * time.Minute, 30 * time.Second
			ref := RunChecksRef{ProjectID: project, ExecutionID: run}
			pass := RunChecksClaim{Holder: "srv_pass", Length: lease, Quiet: quiet}
			listed := func() []string {
				t.Helper()
				var ids []string
				walkRunsAwaitingChecks(t, c, lease, maxAttempts, RunChecksPage{Projects: 7, PerProject: 50, Quiet: quiet}, func(page []RunChecksRef) {
					for _, r := range page {
						if r.ProjectID == project {
							ids = append(ids, r.ExecutionID)
						}
					}
				})
				return ids
			}
			claim := func(when string, want bool) {
				t.Helper()
				if got := len(listed()) == 1; got != want {
					t.Fatalf("%s: listed %v, want %v", when, got, want)
				}
				if _, ok, err := c.st.ClaimRunChecks(ctx, ref, pass, maxAttempts); err != nil || ok != want {
					t.Fatalf("%s: claimed %v (%v), want %v", when, ok, err, want)
				}
			}

			// Ended, checked, and long past its lease.
			in := `{"sent":"q","save":"first"}`
			endRunForChecks(t, c, project, run, in)
			if ok, err := c.st.MarkRunChecksFinished(ctx, run, project, in, "first", time.Now().UTC()); err != nil || !ok {
				t.Fatalf("mark: %v %v", ok, err)
			}
			stampAgo(t, c, project, run, time.Hour)
			late := func(id string) {
				t.Helper()
				if _, err := c.st.SaveEventsSent(ctx, project, []events.Event{lateEvent(run, id, 1)},
					SentInfo{Sent: map[string]string{}, Late: &LateContent{Save: id, NoRecord: "{}"}}); err != nil {
					t.Fatal(err)
				}
			}
			late(run + "-l1")
			claim("right after the event, the last start an hour ago", false)
			contentAgo(t, c, project, run, quiet-3*time.Second)
			claim("three seconds before the quiet time is over", false)
			// A waiting request's claim does not wait for the quiet time.
			if _, ok, err := c.st.ClaimRunChecks(ctx, ref, RunChecksClaim{Holder: "srv_waiting", Length: lease, Released: true}, maxAttempts); err != nil || !ok {
				t.Fatalf("a waiting request's claim before the quiet time: %v %v", ok, err)
			}
			if err := c.st.ReleaseRunChecks(ctx, run, project, "srv_waiting"); err != nil {
				t.Fatal(err)
			}

			// New content, quiet, never started since, held by none, and
			// the last start a moment ago: taken all the same.
			late(run + "-l2")
			if got := mustChecks(t, c, project, run); got.Attempts != 0 || got.Holder != "" {
				t.Fatalf("after new content: %+v, want no attempt counted and no holder", got)
			}
			contentAgo(t, c, project, run, quiet+time.Second)
			claim("quiet, never started since the content came", true)
			if got := mustChecks(t, c, project, run); got.Attempts != 1 || got.Holder != "srv_pass" {
				t.Fatalf("after the claim: %+v", got)
			}
			// Started once since the content came: the lease decides,
			// held or given up.
			claim("inside the lease of that start, held", false)
			if err := c.st.ReleaseRunChecks(ctx, run, project, "srv_pass"); err != nil {
				t.Fatal(err)
			}
			claim("inside the lease of that start, given up", false)
			stampAgo(t, c, project, run, lease+time.Second)
			claim("past the lease of that start", true)

			// Content that comes while a process holds the run waits for
			// the lease: quiet alone does not take a held run.
			late(run + "-l3")
			contentAgo(t, c, project, run, quiet+time.Second)
			claim("quiet, but held inside its lease", false)
			stampAgo(t, c, project, run, lease+time.Second)
			claim("quiet, and the holder's lease has passed", true)

			// Content newer than the quiet time holds back a run whose
			// lease has passed, too.
			late(run + "-l4")
			stampAgo(t, c, project, run, lease+time.Second)
			claim("the lease has passed but the content just came", false)
		})
	}
}

// One project's runs are listed longest waiting first, counting from
// when content last reached a run and, for a run with none, from when
// its checks were last started.
func TestRunsAwaitingChecksAreListedByWhenTheirContentCame(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			project, first := seedRunForChecks(t, c, "order")
			// a: an interrupted run end, last started 20 minutes ago.
			endRunForChecks(t, c, project, first, `{"save":"a"}`)
			stampAgo(t, c, project, first, 20*time.Minute)
			// b and c: saved already ended, 30 and 10 minutes ago.
			ended := time.Now().UTC()
			saved := func(id string, ago time.Duration) {
				t.Helper()
				if created, err := c.st.CreateEndedExecutionSent(ctx, &events.Execution{ExecutionID: id, ProjectID: project,
					Status: events.StatusCompleted, StartedAt: ended.Add(-time.Minute), EndedAt: &ended}, "", `{"save":"`+id+`"}`); err != nil || !created {
					t.Fatalf("save %s: %v %v", id, created, err)
				}
				contentAgo(t, c, project, id, ago)
			}
			saved(first+"-a-recent", 10*time.Minute)
			saved(first+"-z-oldest", 30*time.Minute)
			want := []string{first + "-z-oldest", first, first + "-a-recent"}
			if got := listedOf(t, c, project, 6*time.Minute, 5); !reflect.DeepEqual(got, want) {
				t.Fatalf("listed %v, want %v", got, want)
			}
			// The oldest is tried 7 minutes ago and does not finish: it
			// goes behind the runs that were waiting by then.
			stampAgo(t, c, project, first+"-z-oldest", 7*time.Minute)
			want = []string{first, first + "-a-recent", first + "-z-oldest"}
			if got := listedOf(t, c, project, 6*time.Minute, 5); !reflect.DeepEqual(got, want) {
				t.Fatalf("after a try that did not finish: listed %v, want %v", got, want)
			}
		})
	}
}

// One save of events for more ended runs than one read names marks
// every one of them, in the order of their ids.
func TestOneSaveMarksEveryEndedRunItSavedAnEventTo(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			project, open := seedRunForChecks(t, c, "many")
			const n = lateContentChunk + 7
			var batch []events.Event
			var want []string
			for i := n - 1; i >= 0; i-- {
				run := fmt.Sprintf("%s-%04d", open, i)
				addRunForChecks(t, c, project, run, events.StatusCompleted)
				batch = append(batch, lateEvent(run, run+"-e1", 1))
				want = append([]string{run}, want...)
			}
			late := &LateContent{Save: "many", NoRecord: `{"save":"many","no_run_end":true}`}
			if _, err := c.st.SaveEventsSent(ctx, project, batch, SentInfo{Sent: map[string]string{}, Late: late}); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(late.Runs, want) {
				t.Fatalf("the save marked %d runs (first %v), want %d in the order of their ids", len(late.Runs), late.Runs[:min(3, len(late.Runs))], n)
			}
			if got, err := c.st.CountRunsAwaitingChecks(ctx, project, 5); err != nil || got.Waiting != n {
				t.Fatalf("count: %+v %v, want %d waiting", got, err, n)
			}
		})
	}
}

// On Postgres, a run cannot end, be checked and be marked as checked
// between the moment a save of events looks at the run and the moment
// that save commits: the save holds the run's row from its look on, so
// the run's end waits, and its checks then read the event. The save is
// held here part way, after its look at the run, by a lock this test
// holds on another run of the same batch.
func TestARunCannotEndUncheckedWhileAnEventForItIsBeingSaved(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		if !c.postgre {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			project, open := seedRunForChecks(t, c, "lock")
			// The run that ends sorts before the run this test locks, so
			// the save looks at it first.
			ending, gate := open+"-a", open+"-b"
			addRunForChecks(t, c, project, ending, events.StatusStarted)
			addRunForChecks(t, c, project, gate, events.StatusCompleted)

			hold, err := c.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer hold.Rollback()
			if _, err := hold.ExecContext(ctx, `SELECT 1 FROM executions WHERE execution_id = $1 AND project_id = $2 FOR SHARE`, gate, project); err != nil {
				t.Fatal(err)
			}

			saved := make(chan error, 1)
			go func() {
				_, err := c.st.SaveEventsSent(ctx, project, []events.Event{lateEvent(ending, ending+"-e1", 1), lateEvent(gate, gate+"-e1", 1)},
					SentInfo{Sent: map[string]string{}, Late: &LateContent{Save: "late", NoRecord: `{"save":"late","no_run_end":true}`}})
				saved <- err
			}()
			deadline := time.Now().Add(10 * time.Second)
			for {
				var waiting int
				if err := c.db.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity
					WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%executions%'`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting > 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the save of events never reached the run this test holds")
				}
				time.Sleep(5 * time.Millisecond)
			}

			// The run ends, its checks count its events, and they are
			// marked finished.
			const input = `{"sent":"end","save":"end-1"}`
			read := make(chan int, 1)
			failed := make(chan error, 1)
			go func() {
				ended := time.Now().UTC()
				if _, err := c.st.SaveRunEnd(ctx, &events.Execution{ExecutionID: ending, ProjectID: project,
					Status: events.StatusCompleted, EndedAt: &ended}, input, RunEndLease{}); err != nil {
					failed <- err
					return
				}
				n, err := c.st.CountEventsForExecution(ctx, ending, project)
				if err != nil {
					failed <- err
					return
				}
				if _, err := c.st.MarkRunChecksFinished(ctx, ending, project, input, "end-1", ended); err != nil {
					failed <- err
					return
				}
				read <- n
			}()
			seen, checked := -1, false
			select {
			case seen = <-read:
				checked = true
			case err := <-failed:
				t.Fatal(err)
			case <-time.After(500 * time.Millisecond):
				// The run's end is waiting for the save of events.
			}
			if err := hold.Rollback(); err != nil {
				t.Fatal(err)
			}
			if err := <-saved; err != nil {
				t.Fatalf("the save of events: %v", err)
			}
			if !checked {
				select {
				case seen = <-read:
				case err := <-failed:
					t.Fatal(err)
				case <-time.After(30 * time.Second):
					t.Fatal("the run's end never went through")
				}
			}
			final := mustChecks(t, c, project, ending)
			if seen == 0 && final.Input == "" {
				t.Fatalf("the run was marked as checked by checks that read none of its events, its event is saved, and nothing is owed: %+v", final)
			}
			if final.Input != "" || final.FinishedAt.IsZero() || seen != 1 {
				t.Fatalf("the run's end did not wait for the save: its checks read %d events and the run holds %+v", seen, final)
			}
		})
	}
}
