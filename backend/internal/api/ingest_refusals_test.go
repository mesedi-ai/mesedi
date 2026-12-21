package api

// Events refused one by one after the eighth outside review of batch 14:
// ids Postgres cannot store, ids that look like keys, a finding's id sent
// by a client, and refusals the store makes as it saves.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// lockedLog collects log lines from any goroutine.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func captureLogs(c *chainHarness) *lockedLog {
	l := &lockedLog{}
	c.h.Logger = slog.New(slog.NewTextHandler(l, nil))
	return l
}

// onPostgres points a harness's handler at the test Postgres database,
// with its own project and run, or skips when none is set.
func onPostgres(t *testing.T, c *chainHarness) (string, string) {
	t.Helper()
	dsn := os.Getenv("MESEDI_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("MESEDI_TEST_POSTGRES_DSN not set")
	}
	pg, err := store.OpenPostgres(dsn, quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	// Drain, then close: a run that ends can leave a notification being
	// sent, and closing the database under it panics.
	t.Cleanup(func() { c.h.DrainDispatches(); _ = pg.Close() })
	ctx := context.Background()
	project := fmt.Sprintf("proj_pg_%d", time.Now().UnixNano())
	run := "exec_" + project
	if err := pg.CreateProject(ctx, &store.Project{ProjectID: project, Name: "pg", Tier: "hobby", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := pg.CreateExecution(ctx, &events.Execution{ExecutionID: run, ProjectID: project,
		Status: events.StatusStarted, StartedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	c.h.Store = pg
	return project, run
}

// An id holding a NUL character is refused for that event alone on
// Postgres, which cannot store it; it never fails the upload with 500.
func TestIDsPostgresCannotStoreAreRefusedOneByOne(t *testing.T) {
	c := newChainHarness(t)
	project, run := onPostgres(t, c)
	nul := run + "\x00x"
	raw := []map[string]any{
		{"event_id": run + "_ok", "execution_id": run, "event_type": "tool_call", "sequence": 1, "payload": map[string]any{}},
		{"event_id": nul + "1", "execution_id": run, "event_type": "dlp_scan_result", "sequence": 2, "payload": map[string]any{}},
		{"event_id": nul + "2", "event_type": "tool_call", "sequence": 3, "payload": map[string]any{}},
		{"event_id": nul + "3", "execution_id": run, "event_type": "tool_call", "sequence": 4, "payload": map[string]any{}},
		{"event_id": run + "_badrun", "execution_id": nul, "event_type": "tool_call", "sequence": 5, "payload": map[string]any{}},
	}
	body, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	a := readAnswer(t, postAs(t, c, project, body))
	if a.Accepted != 1 || a.Rejected != 4 {
		t.Fatalf("got %+v, want 1 saved and 4 refused", a)
	}
	reasons := map[string]string{}
	for _, r := range a.Refused {
		reasons[r.EventID] = r.Reason
	}
	// A run id Postgres cannot store is refused as such, before its run
	// is looked up.
	if reasons[nul+"3"] != reasonIDUnstorable || reasons[run+"_badrun"] != reasonIDUnstorable {
		t.Fatalf("reasons %v", reasons)
	}
}

// An id the project's rules call key-shaped is never repeated, in the 409
// or in the log, even though resends are recognised before validation.
func TestAKeyShapedIDIsNeverRepeatedWhenRefused(t *testing.T) {
	c := newChainHarness(t)
	ctx := context.Background()
	if err := c.st.SetProjectDetectorThreshold(ctx, c.project, "data_leakage", "allow_key_shaped_ids", "true"); err != nil {
		t.Fatal(err)
	}
	keyID := "CHAINSECRET_ABCDEFGH"
	readAnswer(t, postAs(t, c, c.project, encodeUpload(t, toolEvent(keyID, c.exec, 1, `{"tool_name":"a"}`))))
	if err := c.st.SetProjectDetectorThreshold(ctx, c.project, "data_leakage", "allow_key_shaped_ids", "false"); err != nil {
		t.Fatal(err)
	}
	// From here the project refuses key-shaped ids, so none may be logged.
	logs := captureLogs(c)
	twice := encodeUpload(t, toolEvent("CHAINSECRET_ZZZZZZZZ", c.exec, 2, `{"tool_name":"a"}`),
		toolEvent("CHAINSECRET_ZZZZZZZZ", c.exec, 2, `{"tool_name":"b"}`))
	changed := encodeUpload(t, toolEvent(keyID, c.exec, 1, `{"tool_name":"changed"}`))
	for name, body := range map[string][]byte{"twice in one upload": twice, "changed resend": changed} {
		rec := postAs(t, c, c.project, body)
		if rec.Code != 409 {
			t.Fatalf("%s: got %d %s", name, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "CHAINSECRET_") || !strings.Contains(rec.Body.String(), "(an id that looks like a key)") {
			t.Fatalf("%s: the reply repeats or loses the id: %s", name, rec.Body.String())
		}
	}
	if strings.Contains(logs.String(), "CHAINSECRET_") {
		t.Fatalf("the log repeats a key-shaped id:\n%s", logs.String())
	}
}

// A client's event under the id of a finding Mesedi wrote is a changed
// event, refused before any check, not a resend and not a store mismatch.
func TestAClientCannotSendAnEventUnderAFindingsID(t *testing.T) {
	c := newChainHarness(t)
	logs := captureLogs(c)
	readAnswer(t, postAs(t, c, c.project, encodeUpload(t, toolEvent(c.exec+"_s", c.exec, 1, `{"tool_name":"a","return_value":"CHAINSECRET_ABCDEFGH"}`))))
	saved, err := c.st.ListEventsForExecution(context.Background(), c.exec, c.project)
	if err != nil {
		t.Fatal(err)
	}
	finding := ""
	for _, e := range saved {
		if e.EventType == events.EventTypeDLPScanResult {
			finding = e.EventID
		}
	}
	if finding == "" {
		t.Fatal("no finding saved")
	}
	rec := postAs(t, c, c.project, encodeUpload(t, toolEvent(finding, c.exec, 9, `{"tool_name":"mine"}`)))
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "already saved with different content") {
		t.Fatalf("got %d %s, want 409", rec.Code, rec.Body.String())
	}
	if !strings.Contains(logs.String(), "cause=client") || strings.Contains(logs.String(), "cause=store") {
		t.Fatalf("want the client cause only:\n%s", logs.String())
	}
}

// An event the store refuses as it saves (here its run left the project
// between the check and the save) is logged like every other refusal.
func TestARefusalAtTheSaveIsLogged(t *testing.T) {
	c := newChainHarness(t)
	logs := captureLogs(c)
	c.h.Store = &runGoneAtSaveStore{Store: c.st}
	a := readAnswer(t, postAs(t, c, c.project, encodeUpload(t, toolEvent(c.exec+"_gone", c.exec, 1, `{}`))))
	if a.Rejected != 1 || len(a.Refused) != 1 || a.Refused[0].Reason != reasonRunNotInProject ||
		!strings.Contains(logs.String(), "event refused as it was saved") || !strings.Contains(logs.String(), reasonRunNotInProject) {
		t.Fatalf("answer %+v, log:\n%s", a, logs.String())
	}
}

// runGoneAtSaveStore refuses the first save's first event as a run that
// is no longer the project's, as when the run goes between the owner
// check and the save, and saves normally afterwards.
type runGoneAtSaveStore struct {
	store.Store
	refused bool
}

func (s *runGoneAtSaveStore) SaveEventsSent(ctx context.Context, projectID string, batch []events.Event, info store.SentInfo) (map[string]bool, error) {
	if !s.refused {
		s.refused = true
		return nil, &store.EventRefusedError{EventID: batch[0].EventID, Kind: store.RefusedRunGone}
	}
	return s.Store.SaveEventsSent(ctx, projectID, batch, info)
}
