package store

// What Postgres cannot keep or read back, checked against Postgres itself,
// and long failure signatures, which it cannot index.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// jsonbCannotRead agrees with Postgres on every case: numbers at and past
// each limit, zero with huge exponents, and every kind of surrogate.
func TestJSONPostgresCannotReadMatchesPostgres(t *testing.T) {
	cases := []string{
		`[1e131071]`, `[1e131072]`, `[9e131071]`, `[10e131071]`, `[123.456e131069]`, `[-1e131072]`,
		`[1e-16383]`, `[1e-16384]`, `[0.1e-16383]`, `[1.0e-16382]`, `[1.00e-16382]`, `[0.01e131073]`,
		`[0e999999]`, `[0e-999999]`, `[0.000e999999]`, `[0e2000000000]`, `[0e1000000001]`, `[0e1073741823]`, `[0e1073741824]`,
		`[-0E+001073741822]`, `[0.00000e1073741823]`, `[0e-16383]`, `[0e-16384]`, `[0.0e-16383]`, `[1E5]`, `[1e+5]`, `[-0.0]`,
		`["😀"]`, `["\ud800"]`, `["\udc00"]`, `["\ud800x"]`, `["\ud800A"]`, `["\ud800\ud800"]`, `["\ud800\u0041\udc00"]`,
		`["\\ud800"]`, `{"\ud800":1}`, `{"a":"😀","b":[1,2.5e10,-3]}`, `["x\"\ud800"]`,
		`[` + strings.Repeat("9", 131072) + `]`, `[` + strings.Repeat("9", 131073) + `]`,
		`[0.` + strings.Repeat("1", 16383) + `]`, `[0.` + strings.Repeat("1", 16384) + `]`,
	}
	dsn := os.Getenv("MESEDI_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("MESEDI_TEST_POSTGRES_DSN not set")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, c := range cases {
		if !json.Valid([]byte(c)) {
			t.Fatalf("not JSON: %.60s", c)
		}
		var ok bool
		pgReads := db.QueryRow(`SELECT $1::text::jsonb IS NOT NULL`, c).Scan(&ok) == nil
		if got := jsonbCannotRead([]byte(c)); got == pgReads {
			t.Errorf("%.60s: jsonbCannotRead %v, Postgres reads it: %v", c, got, pgReads)
		}
	}
}

// Postgres refuses, one by one, events whose ids or type it cannot keep;
// content it cannot keep is repaired instead. SQLite keeps them all.
func TestUnstorableEventsAreFoundAllAtOnce(t *testing.T) {
	now := time.Now().UTC()
	ev := func(id, payload string) events.Event {
		return events.Event{EventID: id, ExecutionID: "r", EventType: events.EventTypeToolCall, Timestamp: now, Payload: json.RawMessage(payload)}
	}
	batch := []events.Event{ev("ok", `{"a":"😀"}`), ev("nul", `{"a":"\u0000"}`), ev("utf", "{\"a\":\"\xff\"}"),
		ev("sur", `{"a":"\ud800"}`), ev("num", `{"a":1e999999}`), ev("ok2", `{"a":1}`), ev("id\x00", `{}`),
		ev(strings.Repeat("i", 2001), `{}`)}
	longType := ev("type", `{}`)
	longType.EventType = events.EventType(strings.Repeat("t", 2001))
	batch = append(batch, longType)
	if got, err := (&SQLiteStore{}).UnstorableEvents(context.Background(), batch); err != nil || len(got) != 0 {
		t.Fatalf("sqlite: %v %v", got, err)
	}
	if os.Getenv("MESEDI_TEST_POSTGRES_DSN") == "" {
		t.Skip("MESEDI_TEST_POSTGRES_DSN not set")
	}
	_, pg := pgTarget(t)
	random := make([]byte, 2250)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	tooLong := base64.RawURLEncoding.EncodeToString(random)[:3000]
	fits := tooLong[:2404]
	longRun, longKind := ev("run", `{}`), ev("kind", `{}`)
	longRun.ExecutionID = tooLong
	longKind.EventType = events.EventType(tooLong)
	batch = append(batch, ev(tooLong, `{}`), ev(fits, `{}`), longRun, longKind)
	got, err := pg.UnstorableEvents(context.Background(), batch)
	// Repeated characters compress to fit, as on the released server;
	// 3000 random ones do not; 2404 random ones fit uncompressed.
	if err != nil || len(got) != 4 || !got["id\x00"] || !got[tooLong] || !got["run"] || !got["kind"] {
		t.Fatalf("postgres: %d %v", len(got), err)
	}
}

// A failure signature longer than an index holds is grouped, under a
// bounded signature that keeps a hash of the whole: two long signatures
// sharing a beginning still group apart, and the group id callers derive
// matches the one saved.
func TestALongFailureSignatureIsGrouped(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			proj, run, now := refusalFixture(t, c.st)
			// Text Postgres cannot compress under its index limit.
			var b strings.Builder
			for i := 0; b.Len() < 40000; i++ {
				sum := sha256.Sum256([]byte(fmt.Sprint(i)))
				b.WriteString(hex.EncodeToString(sum[:]) + "é")
			}
			long := b.String()
			for i, sig := range []string{long + "a", long + "b"} {
				id := run + "-crash" + string(rune('a'+i))
				if err := c.st.CreateExecution(ctx, &events.Execution{ExecutionID: id, ProjectID: proj, Status: events.StatusStarted, StartedAt: now}); err != nil {
					t.Fatal(err)
				}
				isNew, err := c.st.GroupCrashedExecution(ctx, id, proj, sig)
				if err != nil || !isNew {
					t.Fatalf("signature %d: new %v, %v", i, isNew, err)
				}
				var n int
				q := `SELECT COUNT(*) FROM failure_groups WHERE group_id = ?`
				if c.postgre {
					q = `SELECT COUNT(*) FROM failure_groups WHERE group_id = $1`
				}
				if err := c.db.QueryRow(q, DeriveFailureGroupID(proj, FailureClassCrashes, sig)).Scan(&n); err != nil || n != 1 {
					t.Fatalf("derived group id finds %d groups, %v", n, err)
				}
			}
		})
	}
	short := strings.Repeat("x", maxGroupSignatureBytes)
	if boundedSignature(short) != short {
		t.Fatal("a signature at the bound changed")
	}
	// The cut falls inside a two-byte character and moves back before it.
	b := boundedSignature("a" + strings.Repeat("é", 2000))
	if len(b) > maxGroupSignatureBytes || !strings.Contains(b, "[sha256 ") || !utf8.ValidString(b) {
		t.Fatalf("bounded: %d bytes %q", len(b), b[len(b)-60:])
	}
}

// The walk down never returns to the run asked about, so a run naming
// itself, with children, gives each child one row.
func TestTheWalkDownVisitsEachRunOnce(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			proj, run, now := refusalFixture(t, c.st)
			root := run + "-root"
			if err := c.st.CreateExecution(ctx, &events.Execution{ExecutionID: root, ProjectID: proj, ParentExecutionID: &root, Status: events.StatusStarted, StartedAt: now}); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 5; i++ {
				id := root + "-child" + string(rune('a'+i))
				if err := c.st.CreateExecution(ctx, &events.Execution{ExecutionID: id, ProjectID: proj, ParentExecutionID: &root, Status: events.StatusStarted, StartedAt: now}); err != nil {
					t.Fatal(err)
				}
				if err := c.st.SaveEvents(ctx, proj, []events.Event{{EventID: "evt-h-" + id, ExecutionID: id, EventType: events.EventTypeAgentHandoff, Sequence: 1, Timestamp: now, Payload: json.RawMessage(`{"from_agent":"x","to_agent":"y"}`)}}); err != nil {
					t.Fatal(err)
				}
			}
			var rows []TopologyNode
			var err error
			switch st := c.st.(type) {
			case *SQLiteStore:
				rows, err = st.executionTopologyRows(ctx, proj, root, 32)
			case *PostgresStore:
				rows, err = st.executionTopologyRows(ctx, proj, root, 32)
			}
			if err != nil {
				t.Fatal(err)
			}
			below := 0
			for _, r := range rows {
				if r.Depth > 0 {
					below++
				}
			}
			if below != 5 {
				t.Fatalf("%d rows below the run, want 5", below)
			}
			if edges, err := c.st.ListHandoffEdgesInTopology(ctx, root, proj, 32); err != nil || len(edges) != 5 {
				t.Fatalf("%d handoffs, want 5: %v", len(edges), err)
			}
		})
	}
}

// Trying many long ids never piles up open savepoints: past 64, Postgres
// marks the connection overflowed and every snapshot in the database
// slows down until the transaction ends.
func TestTheIndexProbeNeverNestsSavepoints(t *testing.T) {
	if os.Getenv("MESEDI_TEST_POSTGRES_DSN") == "" {
		t.Skip("MESEDI_TEST_POSTGRES_DSN not set")
	}
	_, pg := pgTarget(t)
	ctx := context.Background()
	var probe sql.NullInt64
	if err := pg.db.QueryRowContext(ctx, `SELECT 1 FROM pg_proc WHERE proname = 'pg_stat_get_backend_subxact'`).Scan(&probe); err != nil {
		t.Skip("this Postgres cannot report savepoints (before 16)")
	}
	random := make([]byte, 2250*400)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	text := base64.RawURLEncoding.EncodeToString(random)
	batch := make([]events.Event, 400)
	for i := range batch {
		batch[i] = events.Event{EventID: text[i*3000 : (i+1)*3000], ExecutionID: "r", EventType: events.EventTypeToolCall, Timestamp: time.Now().UTC(), Payload: json.RawMessage(`{}`)}
	}
	done := make(chan error, 1)
	go func() {
		got, err := pg.UnstorableEvents(ctx, batch)
		if err == nil && len(got) != len(batch) {
			err = fmt.Errorf("%d refused, want %d", len(got), len(batch))
		}
		done <- err
	}()
	most := 0
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			if most > 1 {
				t.Fatalf("%d savepoints open at once", most)
			}
			return
		default:
		}
		var n int
		if err := pg.db.QueryRowContext(ctx, `SELECT COALESCE(max(s.subxact_count), 0) FROM pg_stat_get_backend_idset() b, pg_stat_get_backend_subxact(b) s`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		most = max(most, n)
	}
}
