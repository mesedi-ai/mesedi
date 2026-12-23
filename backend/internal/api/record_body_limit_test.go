package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// onEachDatabase runs f on SQLite and on the test Postgres database,
// each with a harness of its own and the project its runs belong to.
// The Postgres case is skipped when no test database is set.
func onEachDatabase(t *testing.T, f func(t *testing.T, c *chainHarness, project string)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		c := newChainHarness(t)
		f(t, c, c.project)
	})
	t.Run("postgres", func(t *testing.T) {
		c := newChainHarness(t)
		project, _ := onPostgres(t, c)
		f(t, c, project)
	})
}

// withMaxRecordBody sets the operator's limit for bodies that are not
// event uploads for one test.
func withMaxRecordBody(t *testing.T, mb int) {
	t.Helper()
	prev := serverMaxRecordBody.Load()
	SetMaxRecordBodyMB(mb)
	t.Cleanup(func() { serverMaxRecordBody.Store(prev) })
}

// recordLimitChain is the part of the signed-in chain that applies the
// size limits, in front of the real handlers, for one project.
type recordLimitChain struct {
	t       *testing.T
	c       *chainHarness
	project string
	seq     int
}

func (rc *recordLimitChain) send(handler http.HandlerFunc, method, path, runID string, body []byte) *httptest.ResponseRecorder {
	rc.t.Helper()
	h := projectRequestBodyLimit(rc.c.h.Store, quietLogger())(handler)
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req = req.WithContext(withProjectID(req.Context(), rc.project))
	if runID != "" {
		req.SetPathValue("id", runID)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	rc.c.h.DrainDispatches()
	return rec
}

// start sends a run start whose whole body is exactly size bytes, and
// returns the answer with the run's id.
func (rc *recordLimitChain) start(size int) (*httptest.ResponseRecorder, string) {
	rc.t.Helper()
	rc.seq++
	runID := fmt.Sprintf("run_size_%s_%d_%d", rc.project, rc.seq, time.Now().UnixNano())
	body := runStartOfSize(rc.t, runID, size)
	return rc.send(rc.c.h.HandleCreateExecution, http.MethodPost, "/executions", "", body), runID
}

// saved reports whether the run exists in the store.
func (rc *recordLimitChain) saved(runID string) bool {
	rc.t.Helper()
	_, err := rc.c.h.Store.GetExecution(context.Background(), runID, rc.project)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		rc.t.Fatalf("read run %s: %v", runID, err)
	}
	return err == nil
}

// runStartOfSize builds a run start of exactly size bytes by padding its
// input summary with plain words.
func runStartOfSize(t *testing.T, runID string, size int) []byte {
	t.Helper()
	build := func(summary string) []byte {
		b, err := json.Marshal(map[string]any{"execution_id": runID, "status": "started", // any: a JSON run start
			"started_at": time.Now().UTC().Add(-time.Minute).Format(time.RFC3339), "input_summary": summary})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	pad := size - len(build(""))
	if pad < 0 {
		t.Fatalf("a run start cannot be as small as %d bytes", size)
	}
	body := build(strings.Repeat("costs rose again ", pad/17) + strings.Repeat("x", pad%17))
	if len(body) != size {
		t.Fatalf("built a run start of %d bytes, want %d", len(body), size)
	}
	return body
}

const mbBytes = 1 << 20

// With neither setting set the general limit applies exactly as before:
// a run start of 8 MB, the default general limit to the byte, is
// accepted and saved, and one byte more is refused naming the general
// limit, not this one.
func TestRunStartsUpToTheGeneralLimitAreAcceptedByDefault(t *testing.T) {
	withUploadMemory(t, 0) // the size limits alone; the memory budget has its own tests
	onEachDatabase(t, func(t *testing.T, c *chainHarness, project string) {
		rc := &recordLimitChain{t: t, c: c, project: project}
		if got := projectRecordBodyLimit(context.Background(), c.h.Store, quietLogger(), project); got != 0 {
			t.Fatalf("with nothing set a limit of %d bytes applies, want none", got)
		}
		rec, runID := rc.start(8 * mbBytes)
		if rec.Code != http.StatusOK || !rc.saved(runID) {
			t.Fatalf("an 8 MB run start with no limit set: %d %.200s, saved %v; want 200 and saved",
				rec.Code, rec.Body.String(), rc.saved(runID))
		}
		rec, runID = rc.start(8*mbBytes + 1)
		if rec.Code != http.StatusRequestEntityTooLarge || rc.saved(runID) ||
			!strings.Contains(rec.Body.String(), "requests.body_limit_mb") ||
			strings.Contains(rec.Body.String(), recordBodyLimitKey) {
			t.Errorf("one byte over the general limit: %d %s, saved %v; want 413 naming requests.body_limit_mb only",
				rec.Code, rec.Body.String(), rc.saved(runID))
		}
	})
}

// With the operator's limit set, a larger run start or run end is
// refused whole with 413 naming the limit and both settings, and nothing
// of it is saved; one at the limit is accepted; an event upload keeps
// the general limit.
func TestTheOperatorsLimitRefusesALargerRunStartOrEnd(t *testing.T) {
	withUploadMemory(t, 0)
	withMaxRecordBody(t, 1)
	onEachDatabase(t, func(t *testing.T, c *chainHarness, project string) {
		rc := &recordLimitChain{t: t, c: c, project: project}
		rec, runID := rc.start(mbBytes + 1)
		msg := rec.Body.String()
		if rec.Code != http.StatusRequestEntityTooLarge || rc.saved(runID) {
			t.Fatalf("a run start one byte over a 1 MB limit: %d %s, saved %v; want 413 and nothing saved", rec.Code, msg, rc.saved(runID))
		}
		for _, want := range []string{"1 MB limit", "requests.record_body_limit_mb", "MESEDI_MAX_RECORD_BODY_MB", "not event uploads", "nothing of it was saved"} {
			if !strings.Contains(msg, want) {
				t.Errorf("the 413 does not say %q: %s", want, msg)
			}
		}
		if strings.Contains(msg, "requests.body_limit_mb") {
			t.Errorf("the 413 names the general limit's setting, which would not help: %s", msg)
		}
		rec, runID = rc.start(mbBytes)
		if rec.Code != http.StatusOK || !rc.saved(runID) {
			t.Fatalf("a run start of exactly 1 MB under a 1 MB limit: %d %.200s; want 200 and saved", rec.Code, rec.Body.String())
		}

		// A run end over the limit is refused and the run stays as it was.
		end, err := json.Marshal(map[string]any{"status": "completed", // any: a JSON run end
			"output_summary": strings.Repeat("costs rose again ", (mbBytes+4096)/17)})
		if err != nil {
			t.Fatal(err)
		}
		rec = rc.send(c.h.HandleUpdateExecution, http.MethodPatch, "/executions/"+runID, runID, end)
		if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "requests.record_body_limit_mb") {
			t.Fatalf("a run end over a 1 MB limit: %d %s; want 413 naming the setting", rec.Code, rec.Body.String())
		}
		run, err := c.h.Store.GetExecution(context.Background(), runID, project)
		if err != nil || run.Status != events.StatusStarted || run.OutputSummary != "" {
			t.Errorf("the refused run end changed the run: status %v, %d bytes of output summary, %v", run.Status, len(run.OutputSummary), err)
		}
		small, _ := json.Marshal(map[string]any{"status": "completed", "output_summary": "done"}) // any: a JSON run end
		if rec = rc.send(c.h.HandleUpdateExecution, http.MethodPatch, "/executions/"+runID, runID, small); rec.Code != http.StatusOK {
			t.Errorf("a small run end under the limit: %d %s", rec.Code, rec.Body.String())
		}

		// An event upload of 2 MB is not a run record: it passes this
		// limit and reaches the handler.
		reached := 0
		upload := rc.send(func(w http.ResponseWriter, r *http.Request) {
			reached = int(r.ContentLength)
			w.WriteHeader(http.StatusOK)
		}, http.MethodPost, "/events", "", make([]byte, 2*mbBytes))
		if upload.Code != http.StatusOK || reached != 2*mbBytes {
			t.Errorf("a 2 MB event upload under a 1 MB limit for other bodies: %d, %d bytes reached the handler; want all of it", upload.Code, reached)
		}
	})
}

// A project sets a limit of its own through its settings; it applies to
// that project alone.
func TestAProjectsOwnLimitRefusesALargerRunStart(t *testing.T) {
	withUploadMemory(t, 0)
	onEachDatabase(t, func(t *testing.T, c *chainHarness, project string) {
		ctx := context.Background()
		rc := &recordLimitChain{t: t, c: c, project: project}
		other := "proj_other_" + project
		if err := c.h.Store.CreateProject(ctx, &store.Project{ProjectID: other, Name: "other", Tier: "hobby", CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		if err := c.h.Store.SetProjectDetectorThreshold(ctx, project, requestBodyLimitGroup, recordBodyLimitKey, "2"); err != nil {
			t.Fatal(err)
		}
		if got := projectRecordBodyLimit(ctx, c.h.Store, quietLogger(), project); got != 2*mbBytes {
			t.Fatalf("a project limit of 2 MB: %d bytes apply", got)
		}
		rec, runID := rc.start(2*mbBytes + 1)
		if rec.Code != http.StatusRequestEntityTooLarge || rc.saved(runID) || !strings.Contains(rec.Body.String(), "2 MB limit") {
			t.Fatalf("a run start over the project's 2 MB limit: %d %s, saved %v", rec.Code, rec.Body.String(), rc.saved(runID))
		}
		if rec, runID = rc.start(2 * mbBytes); rec.Code != http.StatusOK || !rc.saved(runID) {
			t.Fatalf("a run start at the project's 2 MB limit: %d %.200s", rec.Code, rec.Body.String())
		}
		theirs := &recordLimitChain{t: t, c: c, project: other}
		if rec, runID = theirs.start(3 * mbBytes); rec.Code != http.StatusOK || !theirs.saved(runID) {
			t.Errorf("another project, with no limit of its own, sending 3 MB: %d %.200s", rec.Code, rec.Body.String())
		}

		// The general limit still applies when it is the smaller one, and
		// its own message is the one sent.
		if err := c.h.Store.SetProjectDetectorThreshold(ctx, project, requestBodyLimitGroup, requestBodyLimitKey, "1"); err != nil {
			t.Fatal(err)
		}
		rec, _ = rc.start(mbBytes + 1)
		if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "requests.body_limit_mb") ||
			strings.Contains(rec.Body.String(), recordBodyLimitKey) {
			t.Errorf("over a 1 MB general limit with a 2 MB limit for other bodies: %d %s; want the general limit's 413", rec.Code, rec.Body.String())
		}
	})
}

// A project cannot set a limit above the operator's: the setting route
// refuses it with the reason, a lower one is taken, and a value stored
// before the operator lowered the server's limit gives way to it.
func TestAProjectsLimitCannotExceedTheOperators(t *testing.T) {
	withUploadMemory(t, 0)
	withMaxRecordBody(t, 2)
	onEachDatabase(t, func(t *testing.T, c *chainHarness, project string) {
		ctx := context.Background()
		set := func(value string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPut, "/me/detector-thresholds/requests/"+recordBodyLimitKey,
				strings.NewReader(`{"value":`+value+`}`))
			req.SetPathValue("detector", requestBodyLimitGroup)
			req.SetPathValue("threshold_key", recordBodyLimitKey)
			reqCtx := context.WithValue(withProjectID(req.Context(), project), ctxKeyUserID, "owner@example.test")
			rec := httptest.NewRecorder()
			c.h.HandleSetDetectorThreshold(rec, req.WithContext(reqCtx))
			return rec
		}
		rec := set("3")
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "above this server's limit of 2 MB") ||
			!strings.Contains(rec.Body.String(), "MESEDI_MAX_RECORD_BODY_MB") {
			t.Fatalf("a project limit of 3 MB under a server limit of 2 MB: %d %s; want 400 naming the server's limit", rec.Code, rec.Body.String())
		}
		if got := projectRecordBodyLimit(ctx, c.h.Store, quietLogger(), project); got != 2*mbBytes {
			t.Errorf("after the refused setting %d bytes apply, want the server's 2 MB", got)
		}
		if rec := set("1"); rec.Code != http.StatusOK {
			t.Fatalf("a project limit of 1 MB under a server limit of 2 MB: %d %s", rec.Code, rec.Body.String())
		}
		if got := projectRecordBodyLimit(ctx, c.h.Store, quietLogger(), project); got != mbBytes {
			t.Errorf("a project limit of 1 MB under a server limit of 2 MB: %d bytes apply", got)
		}
		rc := &recordLimitChain{t: t, c: c, project: project}
		if rec, _ := rc.start(mbBytes + 1); rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "1 MB limit") {
			t.Errorf("over the project's 1 MB: %d %s", rec.Code, rec.Body.String())
		}
		// Stored while the server allowed more: the server's limit applies.
		if err := c.h.Store.SetProjectDetectorThreshold(ctx, project, requestBodyLimitGroup, recordBodyLimitKey, "4"); err != nil {
			t.Fatal(err)
		}
		if got := projectRecordBodyLimit(ctx, c.h.Store, quietLogger(), project); got != 2*mbBytes {
			t.Errorf("a stored 4 MB under a server limit of 2 MB: %d bytes apply, want the server's", got)
		}
		if rec, runID := rc.start(2*mbBytes + 1); rec.Code != http.StatusRequestEntityTooLarge || rc.saved(runID) {
			t.Errorf("over the server's 2 MB with a stale 4 MB project value: %d", rec.Code)
		}
	})
}

// A project value stored while the operator allowed more gives way when
// the operator's limit is lowered below it, and only then: the
// operator's limit applies to the byte, the stored value is kept, and it
// applies again once the operator allows it. Nothing but the stored
// value and the operator's limit is in play here, so this fails when the
// check that makes a stored value give way is taken out.
func TestAStoredProjectLimitGivesWayToALoweredOperatorLimit(t *testing.T) {
	withUploadMemory(t, 0)
	withMaxRecordBody(t, 8)
	onEachDatabase(t, func(t *testing.T, c *chainHarness, project string) {
		ctx := context.Background()
		applies := func() int64 { return projectRecordBodyLimit(ctx, c.h.Store, quietLogger(), project) }
		if err := c.h.Store.SetProjectDetectorThreshold(ctx, project, requestBodyLimitGroup, recordBodyLimitKey, "4"); err != nil {
			t.Fatal(err)
		}
		if got := applies(); got != 4*mbBytes {
			t.Fatalf("a stored 4 MB under a server limit of 8 MB: %d bytes apply, want the project's 4 MB", got)
		}
		rc := &recordLimitChain{t: t, c: c, project: project}

		SetMaxRecordBodyMB(2)
		if got := applies(); got != 2*mbBytes {
			t.Errorf("a stored 4 MB after the server's limit was lowered to 2 MB: %d bytes apply, want the server's 2 MB", got)
		}
		if rec, runID := rc.start(2 * mbBytes); rec.Code != http.StatusOK || !rc.saved(runID) {
			t.Errorf("a run start of exactly the server's 2 MB: %d %s", rec.Code, rec.Body.String())
		}
		rec, runID := rc.start(2*mbBytes + 1)
		if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "2 MB limit") || rc.saved(runID) {
			t.Errorf("a run start one byte over the server's 2 MB with a stored 4 MB: %d %s", rec.Code, rec.Body.String())
		}

		SetMaxRecordBodyMB(4)
		if got := applies(); got != 4*mbBytes {
			t.Errorf("a stored 4 MB under a server limit of exactly 4 MB: %d bytes apply, want 4 MB", got)
		}
		SetMaxRecordBodyMB(0)
		if got := applies(); got != 4*mbBytes {
			t.Errorf("a stored 4 MB with no server limit: %d bytes apply, want the project's 4 MB", got)
		}
		SetMaxRecordBodyMB(8)
	})
}

// The setting is registered with its range, is off by default, and
// turning it on or lowering it counts as weakening monitoring while
// raising it or switching it off does not, as for the run size limit.
func TestTheRecordBodyLimitSettingIsRegisteredAndClassified(t *testing.T) {
	if MaxRecordBodyEnv() != "MESEDI_MAX_RECORD_BODY_MB" || recordBodyLimitNote != "requests.record_body_limit_mb" {
		t.Fatalf("settings renamed to %s and %s; the README names the old ones", MaxRecordBodyEnv(), recordBodyLimitNote)
	}
	spec, ok := LookupDetectorThresholdSpec(requestBodyLimitGroup, recordBodyLimitKey)
	if !ok {
		t.Fatal("requests.record_body_limit_mb is not registered")
	}
	if spec.Default != 0 {
		t.Fatalf("default = %v, want 0 (off)", spec.Default)
	}
	for _, good := range []string{"0", "1", "8", "1048576"} {
		if _, err := spec.Parse(good, ""); err != nil {
			t.Errorf("%s refused: %v", good, err)
		}
	}
	for _, bad := range []string{"-1", "1048577", `"1"`, "1.5", "true"} {
		if _, err := spec.Parse(bad, ""); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	onEachDatabase(t, func(t *testing.T, c *chainHarness, project string) {
		ctx := context.Background()
		if !c.h.thresholdChangeWeakens(ctx, project, spec, 4) {
			t.Error("turning the limit on did not count as weakening")
		}
		if err := c.h.Store.SetProjectDetectorThreshold(ctx, project, requestBodyLimitGroup, recordBodyLimitKey, "4"); err != nil {
			t.Fatal(err)
		}
		for next, weakens := range map[int]bool{2: true, 4: false, 8: false, 0: false} {
			if got := c.h.thresholdChangeWeakens(ctx, project, spec, next); got != weakens {
				t.Errorf("from 4 to %d: weakens %v, want %v", next, got, weakens)
			}
		}
	})
}

// With the limit at 1 MB a run start never needs to be checked alone:
// at the default budget and share, and with another project holding
// memory, a run start at the limit is charged and accepted with no turn
// alone taken. Without the limit, a 2 MB run start in the same state is
// charged more than its project's half and asks for a turn alone.
func TestARunStartAtOneMBIsNeverCheckedAlone(t *testing.T) {
	if got, half := int64(mbBytes)*bodyCheckFactor, int64(uploadMemoryDefault)*mbBytes*uploadMemoryShareDefault/100; got > half {
		t.Fatalf("checking a 1 MB body is charged %d bytes, more than a project's half of the default budget (%d)", got, half)
	}
	withUploadMemory(t, uploadMemoryDefault)
	withMemoryShare(t, uploadMemoryShareDefault)
	withMemoryWaits(t, 300*time.Millisecond)
	onEachDatabase(t, func(t *testing.T, c *chainHarness, project string) {
		resetTurns(t)
		rc := &recordLimitChain{t: t, c: c, project: project}
		other := newMemAccount("proj_holding_memory")
		defer other.close()
		if !other.take(1000) {
			t.Fatal("could not hold memory for another project")
		}
		lastAlone := func() string {
			uploadMemory.mu.Lock()
			defer uploadMemory.mu.Unlock()
			return uploadMemory.lastAlone
		}

		// No limit: 2 MB is charged 192 MB, over the half, so it asks for
		// a turn alone, which the other project's memory keeps from
		// starting here.
		rec, runID := rc.start(2 * mbBytes)
		if rec.Code != http.StatusTooManyRequests || lastAlone() != project || rc.saved(runID) {
			t.Fatalf("a 2 MB run start with no limit, while another project holds memory: %d, last turn alone %q; want 429 after asking for a turn alone",
				rec.Code, lastAlone())
		}

		resetTurns(t)
		withMaxRecordBody(t, 1)
		rec, runID = rc.start(2 * mbBytes)
		if rec.Code != http.StatusRequestEntityTooLarge || lastAlone() != "" || turnHolder() != nil {
			t.Fatalf("a 2 MB run start under a 1 MB limit: %d, last turn alone %q; want 413 with no turn alone", rec.Code, lastAlone())
		}
		rec, runID = rc.start(mbBytes)
		if rec.Code != http.StatusOK || !rc.saved(runID) {
			t.Fatalf("a 1 MB run start under a 1 MB limit, while another project holds memory: %d %.200s; want 200", rec.Code, rec.Body.String())
		}
		if lastAlone() != "" || turnHolder() != nil {
			t.Errorf("a 1 MB run start was checked alone (last turn alone %q)", lastAlone())
		}
		uploadMemory.mu.Lock()
		paused := !uploadMemory.nextAlone.IsZero()
		uploadMemory.mu.Unlock()
		if paused {
			t.Error("a pause after a turn alone was set, so a turn alone was taken")
		}
	})
}
