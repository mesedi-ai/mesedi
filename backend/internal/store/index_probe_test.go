package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// A database user who may not create temporary tables gets the released
// server's behaviour for long ids, never a failed upload: the probe gives
// no answer and the events go on to be saved.
func TestTheIndexProbeStepsAsideWithoutTemporaryTables(t *testing.T) {
	dsn := os.Getenv("MESEDI_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("MESEDI_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := fmt.Sprintf("notemp_%d", time.Now().UnixNano())
	for _, q := range []string{
		`CREATE ROLE ` + name + ` LOGIN`,
		`CREATE DATABASE ` + name + ` OWNER ` + name,
		`REVOKE TEMPORARY ON DATABASE ` + name + ` FROM PUBLIC, ` + name,
	} {
		if _, err := admin.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = admin.ExecContext(ctx, `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`)
		_, _ = admin.ExecContext(ctx, `DROP ROLE IF EXISTS `+name)
	})
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.User(name)
	u.Path = "/" + name
	pg, err := OpenPostgres(u.String(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	long := events.Event{EventID: strings.Repeat("ab", 1500), ExecutionID: "r", EventType: events.EventTypeToolCall,
		Timestamp: time.Now().UTC(), Payload: json.RawMessage(`{}`)}
	got, err := pg.UnstorableEvents(ctx, []events.Event{long})
	if err != nil || len(got) != 0 {
		t.Fatalf("%v %v", got, err)
	}
	if _, err := pg.db.ExecContext(ctx, `CREATE TEMP TABLE t (x int)`); err == nil {
		t.Fatal("the test user may create temporary tables; the test checks nothing")
	}
}
