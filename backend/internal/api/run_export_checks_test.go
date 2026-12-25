package api

// The run's export file says when the run's end-of-run checks are not
// finished (run_export.go), on SQLite and, when MESEDI_TEST_POSTGRES_DSN
// is set, on Postgres.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest"
	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// export is the run's export file as the handler writes it.
func (e *runEndEnv) export(run string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/executions/"+run+"/export", nil)
	req.SetPathValue("id", run)
	rec := httptest.NewRecorder()
	e.h.HandleRunExport(rec, req.WithContext(withProjectID(req.Context(), e.project)))
	return rec
}

// asRunExport decodes a run file as a reader of attest.RunExport does
// and returns it with its encoding: the file as it would be with no
// member beyond attest.RunExport's own.
func asRunExport(t *testing.T, file []byte) (attest.RunExport, []byte) {
	t.Helper()
	var run attest.RunExport
	if err := json.Unmarshal(file, &run); err != nil {
		t.Fatalf("the file does not decode into attest.RunExport: %v\n%s", err, file)
	}
	plain, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	return run, append(plain, '\n')
}

// withChecksMember is a plain run file with the one extra member where
// the handler puts it: last, before the closing brace.
func withChecksMember(plain []byte, waiting, stopped bool) []byte {
	member := fmt.Sprintf(`,"checks":{"finished":false,"waiting":%v,"stopped":%v}`, waiting, stopped)
	out := append([]byte(nil), plain[:len(plain)-2]...)
	return append(append(out, member...), '}', '\n')
}

// An ended run whose checks did not finish carries one extra member in
// its export file, last, saying so, with the values its detail gives:
// waiting while the checks are still to be run, stopped at the attempt
// limit. The rest of the file is byte for byte the encoding of
// attest.RunExport, and once the checks finish the member is gone and
// the whole file is.
func TestTheRunExportSaysWhenTheChecksAreNotFinished(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			e := newRunEndEnv(t, database)
			ctx := context.Background()
			var batch []events.Event
			for i := 1; i <= 3; i++ {
				batch = append(batch, events.Event{EventID: fmt.Sprintf("%s_e%d", e.run, i), ExecutionID: e.run,
					EventType: events.EventTypeToolCall, Sequence: i, Timestamp: time.Now().UTC().Truncate(time.Microsecond),
					Payload: json.RawMessage(`{"tool_name":"t","note":"<a> & b"}`)})
			}
			if err := e.base.SaveEvents(ctx, e.project, batch); err != nil {
				t.Fatal(err)
			}

			// Still open: the file is the plain one.
			open := e.export(e.run)
			if _, plain := asRunExport(t, open.Body.Bytes()); open.Code != http.StatusOK || !bytes.Equal(open.Body.Bytes(), plain) {
				t.Fatalf("an open run's file (%d) is not the plain encoding:\n got %s\nwant %s", open.Code, open.Body.Bytes(), plain)
			}

			// Ended, with the checks left unfinished by a database error.
			e.st.set(func(s *hookStore) { s.failGroup = 1 })
			if e.mustEnd(crashedEnd) {
				t.Fatal("the checks finished though the crash could not be grouped")
			}
			e.waitChecks()
			waiting := e.export(e.run)
			run, plain := asRunExport(t, waiting.Body.Bytes())
			if waiting.Code != http.StatusOK || len(run.Events) != 3 {
				t.Fatalf("export of a run awaiting its checks: %d, %d reports", waiting.Code, len(run.Events))
			}
			if want := withChecksMember(plain, true, false); !bytes.Equal(waiting.Body.Bytes(), want) {
				t.Fatalf("the file of a run awaiting its checks:\n got %s\nwant %s", waiting.Body.Bytes(), want)
			}
			sameAsDetail := func(file []byte) {
				t.Helper()
				var got struct {
					Checks *RunChecksView `json:"checks"`
				}
				if err := json.Unmarshal(file, &got); err != nil || got.Checks == nil {
					t.Fatalf("the file has no checks member: %v", err)
				}
				if detail := e.detail(); !reflect.DeepEqual(*got.Checks, detail) {
					t.Errorf("the file says %+v of the run's checks and the run's detail says %+v", *got.Checks, detail)
				}
			}
			sameAsDetail(waiting.Body.Bytes())

			// Started as often as they may be: stopped.
			ref := store.RunChecksRef{ProjectID: e.project, ExecutionID: e.run}
			for i := 0; i < runChecksMaxAttempts; i++ {
				if _, ok, err := e.base.ClaimRunChecks(ctx, ref, store.RunChecksClaim{}, runChecksMaxAttempts); err != nil || !ok {
					t.Fatalf("claim %d: %v %v", i+1, ok, err)
				}
			}
			stopped := e.export(e.run)
			_, plain = asRunExport(t, stopped.Body.Bytes())
			if want := withChecksMember(plain, false, true); stopped.Code != http.StatusOK || !bytes.Equal(stopped.Body.Bytes(), want) {
				t.Fatalf("the file of a run whose checks stopped (%d):\n got %s\nwant %s", stopped.Code, stopped.Body.Bytes(), want)
			}
			sameAsDetail(stopped.Body.Bytes())

			// When the state cannot be read there is no file: one without
			// the member would say the checks finished.
			e.h.Store = &noChecksRead{Store: e.st}
			if failed := e.export(e.run); failed.Code != http.StatusInternalServerError || bytes.Contains(failed.Body.Bytes(), []byte(`"events"`)) {
				t.Errorf("the export with the checks' state unreadable was answered %d %s, want 500 and no file", failed.Code, failed.Body.String())
			}
			e.h.Store = e.st

			// The run end is sent again and its checks finish: the file is
			// the plain one again, with the same reports and chain.
			if !e.mustEnd(crashedEnd) {
				t.Fatal("the run end sent again did not finish its checks")
			}
			finished := e.export(e.run)
			after, plain := asRunExport(t, finished.Body.Bytes())
			if finished.Code != http.StatusOK || !bytes.Equal(finished.Body.Bytes(), plain) || bytes.Contains(finished.Body.Bytes(), []byte(`"checks"`)) {
				t.Fatalf("the file of a run whose checks finished (%d) is not the plain encoding:\n got %s\nwant %s", finished.Code, finished.Body.Bytes(), plain)
			}
			run.GeneratedAt, after.GeneratedAt = time.Time{}, time.Time{}
			if !reflect.DeepEqual(run.Events, after.Events) || !reflect.DeepEqual(run.ReportChain, after.ReportChain) {
				t.Error("the run's reports or chain differ between the file with the member and the file without")
			}

			// A run saved already ended with nothing owed, as a server
			// saved it before it recorded that such a run is owed its
			// checks, has no record of them, like one that ended before
			// the server recorded this: no member.
			ended := time.Now().UTC()
			if err := e.base.CreateExecution(ctx, &events.Execution{ExecutionID: e.run + "_old", ProjectID: e.project,
				Status: events.StatusCompleted, StartedAt: ended.Add(-time.Minute), EndedAt: &ended}); err != nil {
				t.Fatal(err)
			}
			old := e.export(e.run + "_old")
			if _, plain := asRunExport(t, old.Body.Bytes()); old.Code != http.StatusOK || !bytes.Equal(old.Body.Bytes(), plain) {
				t.Errorf("the file of a run with no record of its checks (%d) is not the plain encoding: %s", old.Code, old.Body.Bytes())
			}
		})
	}
}

// noChecksRead fails every read of a run's checks state.
type noChecksRead struct{ store.Store }

func (noChecksRead) GetRunChecks(context.Context, string, string) (store.RunChecks, error) {
	return store.RunChecks{}, errors.New("the test's store failed this read")
}
