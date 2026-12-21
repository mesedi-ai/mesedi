package store

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// On a server east of UTC, a run and an event at the end of the year 9999
// UTC still read back as times every reply can carry.
func TestTimesReadBackInUTCWhateverTheServerZone(t *testing.T) {
	dsn := os.Getenv("MESEDI_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("MESEDI_TEST_POSTGRES_DSN not set")
	}
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Skip("no zone data")
	}
	saved := time.Local
	time.Local = tokyo
	t.Cleanup(func() { time.Local = saved })
	pg, err := OpenPostgres(dsn, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.Close() })
	ctx := context.Background()
	proj, run, _ := refusalFixture(t, pg)
	late := time.Date(9999, 12, 31, 23, 0, 0, 0, time.UTC)
	id := run + "-late"
	if err := pg.CreateExecution(ctx, &events.Execution{ExecutionID: id, ProjectID: proj, Status: events.StatusStarted, StartedAt: late}); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.SaveEventsSent(ctx, proj, []events.Event{{EventID: id + "-e", ExecutionID: id, EventType: events.EventTypeToolCall,
		Timestamp: late.Add(30 * time.Minute), Payload: json.RawMessage(`{}`)}}, SentInfo{Sent: map[string]string{}}); err != nil {
		t.Fatal(err)
	}
	got, err := pg.GetExecution(ctx, id, proj)
	if err != nil {
		t.Fatal(err)
	}
	if got.StartedAt.Location() != time.UTC || !got.StartedAt.Equal(late) {
		t.Fatalf("run time %v", got.StartedAt)
	}
	evs, err := pg.ListEventsForExecution(ctx, id, proj)
	if err != nil || len(evs) != 1 || evs[0].Timestamp.Location() != time.UTC {
		t.Fatalf("event times %v %v", evs, err)
	}
	if _, err := json.Marshal([]any{got, evs}); err != nil {
		t.Fatalf("reply: %v", err)
	}
}
