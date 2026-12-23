package store

// The reads that size a run and page through it (store_run_reads.go),
// on SQLite and on Postgres: sizes in bytes, not characters; only the
// run's own events, in its own project; the digest-covered set leaving
// out events saved after anchoring; and pages that visit every event
// once, in sequence order, events sharing a sequence included.

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

func TestARunIsSizedAndPagedTheSameOnBothDatabases(t *testing.T) {
	sq, err := OpenSQLite(":memory:", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = sq.Close() })
	pg := newTestPostgresStore(t)
	targets := []struct {
		name string
		st   Store
		db   *sql.DB
		late string
	}{
		{"sqlite", sq, sq.db.DB, "UPDATE events SET after_digest = 1 WHERE project_id = ? AND event_id = ?"},
		{"postgres", pg, pg.db.DB, "UPDATE events SET after_digest = TRUE WHERE project_id = $1 AND event_id = $2"},
	}
	for _, tg := range targets {
		t.Run(tg.name, func(t *testing.T) {
			ctx := context.Background()
			sfx := fmt.Sprintf("%d", time.Now().UnixNano())
			proj, other, exec := "proj-rr-"+sfx, "proj-rr-other-"+sfx, "exec-rr-"+sfx
			now := time.Now().UTC().Truncate(time.Microsecond)
			for _, p := range []string{proj, other} {
				if err := tg.st.CreateProject(ctx, &Project{ProjectID: p, Name: p, Tier: "hobby", CreatedAt: now}); err != nil {
					t.Fatal(err)
				}
				if err := tg.st.CreateExecution(ctx, &events.Execution{ExecutionID: exec, ProjectID: p,
					Status: events.StatusStarted, StartedAt: now}); err != nil {
					t.Fatal(err)
				}
			}
			// 70 events; sequences 1..35 each used twice, payloads of
			// growing size holding two-byte characters.
			var batch []events.Event
			var wantBytes int64
			for i := 0; i < 70; i++ {
				payload := fmt.Sprintf(`{"t":"%s"}`, strings.Repeat("é", i))
				wantBytes += int64(len(payload))
				batch = append(batch, events.Event{EventID: fmt.Sprintf("ev-%s-%02d", sfx, i), ExecutionID: exec,
					EventType: events.EventTypeToolCall, Sequence: i/2 + 1, Timestamp: now.Add(time.Duration(i) * time.Second),
					Payload: []byte(payload)})
			}
			if err := tg.st.SaveEvents(ctx, proj, batch); err != nil {
				t.Fatal(err)
			}
			// The same run id in another project holds one event, which
			// no read of this project's run may count.
			if err := tg.st.SaveEvents(ctx, other, []events.Event{{EventID: "ev-other-" + sfx, ExecutionID: exec,
				EventType: events.EventTypeToolCall, Sequence: 1, Timestamp: now, Payload: []byte(`{"big":"` + strings.Repeat("x", 5000) + `"}`)}}); err != nil {
				t.Fatal(err)
			}
			late := batch[69].EventID
			if _, err := tg.db.ExecContext(ctx, tg.late, proj, late); err != nil {
				t.Fatal(err)
			}

			size, err := tg.st.RunEventSize(ctx, exec, proj, false)
			if err != nil || size.Events != 70 || size.PayloadBytes != wantBytes {
				t.Errorf("run size: %+v, %v; want 70 events, %d bytes", size, err, wantBytes)
			}
			covered, err := tg.st.RunEventSize(ctx, exec, proj, true)
			if err != nil || covered.Events != 69 || covered.PayloadBytes != wantBytes-int64(len(batch[69].Payload)) {
				t.Errorf("digest-covered size: %+v, %v; want 69 events", covered, err)
			}
			largest, err := tg.st.LargestEventPayloadBytes(ctx, exec, proj, 2)
			if want := int64(len(batch[69].Payload) + len(batch[68].Payload)); err != nil || largest != want {
				t.Errorf("two largest payloads: %d, %v; want %d", largest, err, want)
			}
			ids, err := tg.st.ListEventIDsForExecution(ctx, exec, proj, false)
			if err != nil || len(ids) != 70 {
				t.Fatalf("ids: %d, %v", len(ids), err)
			}
			coveredIDs, err := tg.st.ListEventIDsForExecution(ctx, exec, proj, true)
			if err != nil || len(coveredIDs) != 69 || coveredIDs[len(coveredIDs)-1] == late {
				t.Errorf("digest-covered ids: %d, %v; want 69 without the late event", len(coveredIDs), err)
			}

			var paged []string
			var after EventPageCursor
			for pages := 0; ; pages++ {
				if pages > 20 {
					t.Fatal("paging never ended")
				}
				page, err := tg.st.ListEventsForExecutionPage(ctx, exec, proj, after, 8)
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range page {
					if e.ExecutionID != exec || len(e.Payload) == 0 {
						t.Fatalf("page holds %+v", e)
					}
					paged = append(paged, e.EventID)
					after = CursorAfter(e)
				}
				if len(page) < 8 {
					break
				}
			}
			if strings.Join(paged, ",") != strings.Join(ids, ",") {
				t.Errorf("pages visited\n%v\nwant the ids in order\n%v", paged, ids)
			}
			if _, err := tg.st.ListEventsForExecutionPage(ctx, exec, proj, EventPageCursor{}, 0); err == nil {
				t.Error("a page of 0 events was accepted")
			}
		})
	}
}
