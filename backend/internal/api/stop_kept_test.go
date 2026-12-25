package api

// A stop is kept on the run until the run ends (halt_subscribers.go,
// stop_kept.go): a stop sent while no listener is connected reaches the
// listener that connects next, a stop sent to one server process
// reaches a listener open on another, and a spending ceiling's stops
// are kept the same way. On SQLite and, when MESEDI_TEST_POSTGRES_DSN
// is set, on Postgres.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// A stop sent while no listener is connected is accepted and kept, and
// the listener that connects afterwards receives it right after the
// stream's first line. The run's record shows the stop waiting in
// between, and delivered afterwards. Before, the sender was answered
// 404 and the stop was gone.
func TestAStopSentWithNoListenerReachesTheListenerThatConnectsNext(t *testing.T) {
	for _, database := range stopDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newStopEnv(t, database)
			if _, has := e.stopOnRecord(e.a, e.run); has {
				t.Fatal("the record of a run no stop was asked of has a stop member")
			}
			before := time.Now().UTC().Add(-time.Second)
			code, body := e.stop(e.a, "stop: the agent is deleting files")
			if code != http.StatusAccepted || body["ok"] != true || body["kept"] != true || body["delivered"] != false ||
				body["notified"] != float64(0) || body["reason"] != "stop: the agent is deleting files" {
				t.Fatalf("a stop with no listener was answered %d %v, want 202 with kept true, delivered false and notified 0", code, body)
			}
			if asked := recordTime(t, body, "requested_at"); asked.Before(before) || asked.After(time.Now().UTC().Add(time.Second)) {
				t.Fatalf("the answer's requested_at is %v, want now", asked)
			}
			waiting, has := e.stopOnRecord(e.b, e.run)
			if !has || waiting["waiting"] != true || waiting["delivered"] != false || waiting["reason"] != "stop: the agent is deleting files" {
				t.Fatalf("the run's record while the stop waits: %v (has a stop member: %v)", waiting, has)
			}
			if _, has := waiting["delivered_at"]; has {
				t.Fatalf("the record of a stop no listener has taken has a delivered_at: %v", waiting)
			}

			l := e.listen(e.a, e.run)
			if l.first != ": subscribed execution="+e.run {
				t.Fatalf("the stream's first line is %q", l.first)
			}
			line, ok := l.next(5 * time.Second)
			if !ok || line != "event: halt" {
				t.Fatalf("right after its first line the stream sent %q, want the stop", line)
			}
			data, ok := l.next(5 * time.Second)
			if !ok || data != `data: {"reason":"stop: the agent is deleting files"}` {
				t.Fatalf("the stop's data line is %q", data)
			}
			if !l.ended(5 * time.Second) {
				t.Fatal("the stream did not end after the stop")
			}
			delivered, _ := e.stopOnRecord(e.b, e.run)
			if delivered["waiting"] != false || delivered["delivered"] != true ||
				recordTime(t, delivered, "delivered_at").Before(recordTime(t, delivered, "requested_at")) {
				t.Fatalf("the run's record after the stop was delivered: %v", delivered)
			}
		})
	}
}

// A stop sent to one server process reaches a listener that is open on
// another: the two share only the database. The first process has no
// listener, so it answers that the stop is kept; the run's record shows
// it delivered once the other process has sent it. Before, the first
// process answered 404 and the listener heard nothing.
func TestAStopSentToOneProcessReachesAListenerOnAnother(t *testing.T) {
	for _, database := range stopDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newStopEnv(t, database)
			l := e.listen(e.b, e.run)
			code, body := e.stop(e.a, "stop from the other process")
			if code != http.StatusAccepted || body["kept"] != true || body["delivered"] != false {
				t.Fatalf("the stop was answered %d %v, want 202 with kept true and delivered false", code, body)
			}
			reason, ok := l.stopReason(5 * time.Second)
			if !ok || reason != "stop from the other process" {
				t.Fatalf("the listener on the other process received %q (stop %v), want the stop", reason, ok)
			}
			if !l.ended(5 * time.Second) {
				t.Fatal("the stream did not end after the stop")
			}
			if rec, _ := e.stopOnRecord(e.a, e.run); rec["delivered"] != true || rec["waiting"] != false {
				t.Fatalf("the run's record, read on the process that took the stop: %v", rec)
			}
		})
	}
}

// A listener may open its stream before the run's start is saved (the
// SDK sends the start from a queue). A stop saved by another process
// once the run exists still reaches that stream.
func TestAStreamOpenedBeforeItsRunExistsStillReceivesAStopFromAnotherProcess(t *testing.T) {
	for _, database := range stopDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newStopEnv(t, database)
			late := e.run + "_late"
			l := e.listen(e.b, late)
			if line, ok := l.next(200 * time.Millisecond); ok {
				t.Fatalf("a stream on a run that does not exist yet sent %q", line)
			}
			e.addRun(e.a.st, late, events.StatusStarted)
			if code, body := e.send(e.a, e.project, http.MethodPost, "/executions/"+late+"/halt", `{"reason":"stop"}`); code != http.StatusAccepted {
				t.Fatalf("the stop: %d %v", code, body)
			}
			if reason, ok := l.stopReason(5 * time.Second); !ok || reason != "stop" {
				t.Fatalf("the stream opened before its run existed received %q (stop %v)", reason, ok)
			}
		})
	}
}

// A listener open on the process that takes the stop is handed it at
// once, and the sender is told so; the stop is kept as well.
func TestAStopWithAListenerOpenIsDeliveredNowAndKept(t *testing.T) {
	for _, database := range stopDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newStopEnv(t, database)
			l := e.listen(e.a, e.run)
			code, body := e.stop(e.a, "stop now")
			if code != http.StatusOK || body["delivered"] != true || body["notified"] != float64(1) || body["kept"] != true {
				t.Fatalf("a stop with a listener open was answered %d %v, want 200 with delivered true, notified 1 and kept true", code, body)
			}
			if reason, ok := l.stopReason(5 * time.Second); !ok || reason != "stop now" {
				t.Fatalf("the open listener received %q (stop %v)", reason, ok)
			}
			if !l.ended(5 * time.Second) {
				t.Fatal("the stream did not end after the stop")
			}
			if rec, has := e.stopOnRecord(e.a, e.run); !has || rec["delivered"] != true || rec["waiting"] != false {
				t.Fatalf("the run's record: %v", rec)
			}
		})
	}
}

// While the run is going, every new connection for the run is sent the
// kept stop, on either process, so an agent that connects again is
// stopped again. The record keeps the first delivery's time.
func TestEveryNewConnectionOfAGoingRunIsSentTheKeptStop(t *testing.T) {
	for _, database := range stopDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newStopEnv(t, database)
			if code, body := e.stop(e.a, "stop and stay stopped"); code != http.StatusAccepted {
				t.Fatalf("the stop: %d %v", code, body)
			}
			var first time.Time
			for i, p := range []*stopProcess{e.a, e.a, e.b, e.b} {
				l := e.listen(p, e.run)
				if reason, ok := l.stopReason(5 * time.Second); !ok || reason != "stop and stay stopped" {
					t.Fatalf("connection %d received %q (stop %v), want the kept stop", i+1, reason, ok)
				}
				if !l.ended(5 * time.Second) {
					t.Fatalf("connection %d did not end after the stop", i+1)
				}
				rec, _ := e.stopOnRecord(e.a, e.run)
				at := recordTime(t, rec, "delivered_at")
				if i == 0 {
					first = at
				}
				if !at.Equal(first) {
					t.Fatalf("after connection %d the record's delivered_at is %v, want the first delivery's %v", i+1, at, first)
				}
			}
		})
	}
}

// A second stop for a run that already holds one keeps the time the
// first was asked and takes the later reason; a listener that connects
// afterwards is sent the later reason.
func TestASecondStopKeepsTheFirstTimeAndTheLatestReason(t *testing.T) {
	for _, database := range stopDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newStopEnv(t, database)
			_, one := e.stop(e.a, "the first reason")
			time.Sleep(20 * time.Millisecond)
			code, two := e.stop(e.b, "the second reason")
			if code != http.StatusAccepted || two["reason"] != "the second reason" {
				t.Fatalf("the second stop: %d %v", code, two)
			}
			if a, b := recordTime(t, one, "requested_at"), recordTime(t, two, "requested_at"); !a.Equal(b) {
				t.Fatalf("the second stop's answer says the stop was asked at %v, the first's %v; want the first's time in both", b, a)
			}
			rec, _ := e.stopOnRecord(e.a, e.run)
			if rec["reason"] != "the second reason" || !recordTime(t, rec, "requested_at").Equal(recordTime(t, one, "requested_at")) {
				t.Fatalf("the run's record after the second stop: %v", rec)
			}
			l := e.listen(e.a, e.run)
			if reason, ok := l.stopReason(5 * time.Second); !ok || reason != "the second reason" {
				t.Fatalf("the listener received %q (stop %v), want the later reason", reason, ok)
			}
		})
	}
}

// A stop for a run that has already ended is answered 409, saying the
// run has ended and nothing was kept: nothing is saved, and a listener
// still open on that run, or one that connects, is sent nothing.
func TestAStopForARunThatHasEndedSaysSoAndKeepsNothing(t *testing.T) {
	for _, database := range stopDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newStopEnv(t, database)
			open := e.listen(e.a, e.run)
			e.endRun(e.a, "completed")
			code, body := e.stop(e.a, "too late")
			if code != http.StatusConflict || body["ok"] != false || body["kept"] != false || body["delivered"] != false ||
				body["error"] != "the run has already ended: the stop was not kept and was not sent" {
				t.Fatalf("a stop for an ended run was answered %d %v, want 409 saying the run has ended and nothing was kept", code, body)
			}
			if _, has := e.stopOnRecord(e.a, e.run); has {
				t.Fatal("a stop for an ended run was saved on the run")
			}
			if line, ok := open.next(300 * time.Millisecond); ok {
				t.Fatalf("the ended run's open stream was sent %q", line)
			}
			if line, ok := e.listen(e.b, e.run).next(300 * time.Millisecond); ok {
				t.Fatalf("a new stream on the ended run was sent %q", line)
			}
		})
	}
}

// A stop kept while the run was going is no longer sent once the run
// has ended, and the record keeps what happened: when it was asked,
// and that no listener was ever sent it.
func TestAKeptStopIsNotSentAfterTheRunEndsAndTheRecordKeepsIt(t *testing.T) {
	for _, database := range stopDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newStopEnv(t, database)
			_, asked := e.stop(e.a, "never heard")
			e.endRun(e.b, "crashed")
			for _, p := range []*stopProcess{e.a, e.b} {
				if line, ok := e.listen(p, e.run).next(300 * time.Millisecond); ok {
					t.Fatalf("a stream that connected after the run ended was sent %q", line)
				}
			}
			rec, has := e.stopOnRecord(e.a, e.run)
			if !has || rec["waiting"] != false || rec["delivered"] != false || rec["reason"] != "never heard" ||
				!recordTime(t, rec, "requested_at").Equal(recordTime(t, asked, "requested_at")) {
				t.Fatalf("the ended run's record: %v (has a stop member: %v)", rec, has)
			}
			if _, has := rec["delivered_at"]; has {
				t.Fatalf("the record of a stop that was never delivered has a delivered_at: %v", rec)
			}
		})
	}
}

// A stop for a run the project does not have and a stop for another
// project's run under that id get the same 404 as before, and the other
// project's run is not touched.
func TestAStopForAnotherProjectsRunIsAnsweredAsForNoRun(t *testing.T) {
	for _, database := range stopDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newStopEnv(t, database)
			other := e.project + "_other"
			if err := e.a.st.CreateProject(context.Background(), &store.Project{ProjectID: other, Name: "other", Tier: "hobby", CreatedAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = e.b.st.DeleteProject(context.Background(), other) })
			fCode, foreign := e.send(e.a, other, http.MethodPost, "/executions/"+e.run+"/halt", `{"reason":"stop"}`)
			mCode, missing := e.send(e.a, other, http.MethodPost, "/executions/"+e.run+"_never/halt", `{"reason":"stop"}`)
			if fCode != http.StatusNotFound || mCode != fCode || foreign["error"] != "execution not found" || missing["error"] != foreign["error"] || len(foreign) != len(missing) {
				t.Fatalf("a stop for another project's run: %d %v; for no run: %d %v; want the same 404", fCode, foreign, mCode, missing)
			}
			if _, has := e.stopOnRecord(e.a, e.run); has {
				t.Fatal("another project's stop was saved on this project's run")
			}
			if line, ok := e.listen(e.a, e.run).next(300 * time.Millisecond); ok {
				t.Fatalf("another project's stop reached this project's run: %q", line)
			}
		})
	}
}

// A spending ceiling's stop for a run whose listener is between
// connections is kept, and reaches the listener when it connects.
// Before, it was lost without a word.
func TestACeilingsStopInAGapReachesTheListenerThatConnectsNext(t *testing.T) {
	for _, database := range stopDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newStopEnv(t, database)
			s := &BudgetCeilingScheduler{Store: e.a.st, Logger: e.a.h.Logger, HaltSubs: e.a.h.HaltSubs}
			s.haltAllTenantExecutions(context.Background(), &store.TenantBudgetCeiling{OwnerUserID: "owner"},
				[]*store.Project{{ProjectID: e.project}})
			rec, has := e.stopOnRecord(e.b, e.run)
			if !has || rec["waiting"] != true || rec["reason"] != "tenant_budget_ceiling_breached" {
				t.Fatalf("the run's record after the ceiling's stop: %v (has a stop member: %v)", rec, has)
			}
			l := e.listen(e.b, e.run)
			reason, ok := l.stopReason(5 * time.Second)
			if !ok || reason != "tenant_budget_ceiling_breached" {
				t.Fatalf("the listener that connected after the ceiling's stop received %q (stop %v), want the stop", reason, ok)
			}
		})
	}
}

// What a spending ceiling's job logs is what happened: one run had a
// listener open on the job's process and was sent the stop now, one had
// none and has it kept, and a run that had ended is not counted as
// stopped. Before, the job logged every active run as halted.
func TestACeilingsJobLogsWhichStopsWereSentNowAndWhichAreKept(t *testing.T) {
	for _, database := range stopDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newStopEnv(t, database)
			quiet, done := e.run+"_quiet", e.run+"_done"
			e.addRun(e.a.st, quiet, events.StatusStarted)
			e.addRun(e.a.st, done, events.StatusCompleted)
			heard := e.listen(e.a, e.run)
			elsewhere := e.listen(e.b, quiet)

			s := &BudgetCeilingScheduler{Store: e.a.st, Logger: e.a.h.Logger, HaltSubs: e.a.h.HaltSubs}
			s.haltAllTenantExecutions(context.Background(), &store.TenantBudgetCeiling{OwnerUserID: "owner"},
				[]*store.Project{{ProjectID: e.project}})

			logged := e.a.logs.String()
			for _, want := range []string{"halt fan-out complete", "runs_stop_sent_now=1", "runs_stop_kept_for_a_listener=1",
				"runs_ended_before_the_stop=0", "runs_stop_not_saved=0"} {
				if !strings.Contains(logged, want) {
					t.Errorf("the job's log does not say %q:\n%s", want, logged)
				}
			}
			if strings.Contains(logged, "halted_executions") {
				t.Errorf("the job still logs a count of halted runs:\n%s", logged)
			}
			if reason, ok := heard.stopReason(5 * time.Second); !ok || reason != "tenant_budget_ceiling_breached" {
				t.Fatalf("the listener open on the job's process received %q (stop %v)", reason, ok)
			}
			if reason, ok := elsewhere.stopReason(5 * time.Second); !ok || reason != "tenant_budget_ceiling_breached" {
				t.Fatalf("the listener open on the other process received %q (stop %v)", reason, ok)
			}
			if _, has := e.stopOnRecord(e.a, done); has {
				t.Fatal("the ceiling's stop was saved on a run that had ended")
			}
		})
	}
}

// The run's export file carries nothing about a stop: apart from the
// time it was made, it is the same file with a stop kept on the run as
// without, and it has no member the other does not.
func TestTheRunsExportFileCarriesNothingAboutAStop(t *testing.T) {
	for _, database := range stopDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newStopEnv(t, database)
			mux := http.NewServeMux()
			mux.HandleFunc("GET /executions/{id}/export", e.a.h.HandleRunExport)
			export := func() map[string]string {
				req, _ := http.NewRequest(http.MethodGet, "/executions/"+e.run+"/export", nil)
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, req.WithContext(withProjectID(req.Context(), e.project)))
				if rec.Code != http.StatusOK {
					t.Fatalf("the export: %d %s", rec.Code, rec.Body.String())
				}
				var members map[string]json.RawMessage
				if err := json.Unmarshal(rec.Body.Bytes(), &members); err != nil {
					t.Fatalf("the export is not JSON: %v\n%s", err, rec.Body.String())
				}
				out := map[string]string{}
				for name, value := range members {
					if name != "generated_at" {
						out[name] = string(value)
					}
				}
				return out
			}
			before := export()
			if code, body := e.stop(e.a, "stop"); code != http.StatusAccepted {
				t.Fatalf("the stop: %d %v", code, body)
			}
			after := export()
			if _, has := after["stop"]; has || !reflect.DeepEqual(before, after) {
				t.Fatalf("the export changed with a stop kept on the run:\nbefore %v\nafter  %v", before, after)
			}
		})
	}
}
