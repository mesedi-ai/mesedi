package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// repairJSON makes every payload Postgres can keep and read, changes
// only what Postgres cannot keep, and leaves good content byte for byte.
func TestRepairJSONMakesContentPostgresCanRead(t *testing.T) {
	cases := map[string]struct{ in, want string }{
		"nul":                 {`{"a":"x\u0000y"}`, `{"a":"x\ufffdy"}`},
		"escaped backslash":   {`{"a":"\\u0000"}`, `{"a":"\\u0000"}`},
		"lone high":           {`["\ud800"]`, `["\ufffd"]`},
		"lone high then":      {`["\ud800A"]`, `["\ufffdA"]`},
		"high then high":      {`["\ud800\ud800"]`, `["\ufffd\ufffd"]`},
		"lone low":            {`["\udc00x"]`, `["\ufffdx"]`},
		"pair kept":           {`["\ud83d\ude00"]`, `["\ud83d\ude00"]`},
		"pair kept by repair": {`["\ud83d\ude00\u0000"]`, `["\ud83d\ude00\ufffd"]`},
		"high escape low":     {`["\ud800\u0041\udc00"]`, `["\ufffd\u0041\ufffd"]`},
		"key":                 {`{"\ud800":1}`, `{"\ufffd":1}`},
		"bad byte":            {"[\"a\xffb\"]", `["a\ufffdb"]`},
		"cut character":       {"[\"a\xe2\x82\"]", `["a\ufffd\ufffd"]`},
		"big number":          {`{"n":1e999999}`, `{"n":"1e999999"}`},
		"long fraction":       {`[0.` + strings.Repeat("1", 16384) + `]`, `["0.` + strings.Repeat("1", 16384) + `"]`},
		"good number":         {`[1.5e10,-3,0e1073741823]`, `[1.5e10,-3,0e1073741823]`},
		"zero huge exponent":  {`[0e1073741824]`, `["0e1073741824"]`},
		"good":                {`{"a":"😀","b":"\"q\"","c":[true,null]}`, `{"a":"😀","b":"\"q\"","c":[true,null]}`},
	}
	var pg *sql.DB
	if dsn := os.Getenv("MESEDI_TEST_POSTGRES_DSN"); dsn != "" {
		db, err := sql.Open("pgx", dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		pg = db
	}
	for name, c := range cases {
		got, n := repairJSON([]byte(c.in))
		if string(got) != c.want || (n == 0) != (c.in == c.want) {
			t.Errorf("%s: %.80s (%d repairs), want %.80s", name, got, n, c.want)
		}
		if !json.Valid(got) || !utf8.Valid(got) || HoldsNULEscape(got) || jsonbCannotRead(got) {
			t.Errorf("%s: still unreadable: %.80s", name, got)
		}
		if pg != nil {
			var ok bool
			if err := pg.QueryRow(`SELECT pg_input_is_valid($1, 'jsonb')`, string(got)).Scan(&ok); err != nil || !ok {
				t.Errorf("%s: Postgres cannot read %.80s (%v)", name, got, err)
			}
		}
	}
	// Good content is returned as the same bytes, not a copy.
	good := []byte(`{"a":1}`)
	if got, n := repairJSON(good); n != 0 || &got[0] != &good[0] {
		t.Fatal("good content copied")
	}
}

// Postgres repairs a run's own text and an upload's content; SQLite
// keeps both as sent.
func TestRepairsHappenOnlyOnPostgres(t *testing.T) {
	run := func() *events.Execution {
		return &events.Execution{InputSummary: "a\x00", OutputSummary: "b\x00\x00", CrashSignature: "c\x00", CrashType: "d\x00", SDKVersion: "e\x00", SDKLanguage: "f\x00"}
	}
	e := run()
	if n := (&PostgresStore{}).RepairRunText(e); n != 7 || strings.ContainsRune(e.InputSummary+e.OutputSummary+e.CrashSignature+e.CrashType+e.SDKVersion+e.SDKLanguage, 0) {
		t.Fatalf("postgres run: %d %+v", n, e)
	}
	e = run()
	if n := (&SQLiteStore{}).RepairRunText(e); n != 0 || e.InputSummary != "a\x00" {
		t.Fatalf("sqlite run: %d", n)
	}
	batch := []events.Event{{EventID: "e", Payload: json.RawMessage(`{"a":"\u0000"}`)}}
	if n := (&SQLiteStore{}).RepairEvents(batch); n != 0 || string(batch[0].Payload) != `{"a":"\u0000"}` {
		t.Fatalf("sqlite events: %d", n)
	}
	if n := (&PostgresStore{}).RepairEvents(batch); n != 1 || string(batch[0].Payload) != `{"a":"\ufffd"}` {
		t.Fatalf("postgres events: %d %s", n, batch[0].Payload)
	}
}

// An id as sent that decoding would change is found.
func TestRewrittenByDecoding(t *testing.T) {
	for raw, want := range map[string]bool{
		`"a"`: false, `"a\ufffd"`: false, "\"a�\"": false, `"\ud83d\ude00"`: false, `"\\ud800"`: false,
		`"\ud800"`: true, `"\udc00"`: true, "\"a\xff\"": true, `"\ud800A"`: true,
	} {
		if got := RewrittenByDecoding([]byte(raw)); got != want {
			t.Errorf("%s: %v, want %v", raw, got, want)
		}
	}
}

// The Postgres save repairs content itself too, whoever calls it.
func TestThePostgresSaveRepairsContentItself(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		if !c.postgre {
			continue
		}
		ctx := context.Background()
		proj, run, now := refusalFixture(t, c.st)
		batch := []events.Event{{EventID: run + "-nul", ExecutionID: run, EventType: events.EventTypeToolCall, Timestamp: now,
			Payload: json.RawMessage(`{"a":"x\u0000","b":"\ud800","n":1e999999}`)}}
		if _, err := c.st.SaveEventsSent(ctx, proj, batch, SentInfo{Sent: map[string]string{}}); err != nil {
			t.Fatal(err)
		}
		var ok bool
		if err := c.db.QueryRow(`SELECT pg_input_is_valid(payload, 'jsonb') FROM events WHERE event_id = $1`, run+"-nul").Scan(&ok); err != nil || !ok {
			t.Fatalf("saved content Postgres cannot read: %v %v", ok, err)
		}
	}
}

// The Postgres store repairs a run's own text itself too, at the start
// and at the end, whoever calls it.
func TestThePostgresStoreRepairsRunTextItself(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		if !c.postgre {
			continue
		}
		ctx := context.Background()
		proj, run, now := refusalFixture(t, c.st)
		id := run + "-text"
		if err := c.st.CreateExecution(ctx, &events.Execution{ExecutionID: id, ProjectID: proj, Status: events.StatusStarted,
			StartedAt: now, InputSummary: "a\x00"}); err != nil {
			t.Fatalf("start: %v", err)
		}
		end := now.Add(time.Second)
		if err := c.st.UpdateExecution(ctx, &events.Execution{ExecutionID: id, ProjectID: proj, Status: events.StatusCompleted,
			EndedAt: &end, OutputSummary: "b\x00"}); err != nil {
			t.Fatalf("end: %v", err)
		}
		got, err := c.st.GetExecution(ctx, id, proj)
		if err != nil || got.InputSummary != "a\uFFFD" || got.OutputSummary != "b\uFFFD" {
			t.Fatalf("%+v %v", got, err)
		}
	}
}

// Content cut off anywhere, inside an escape included, never crashes the
// readers: it is reported as unreadable or repaired as far as it goes.
func TestContentCutOffAnywhereNeverCrashes(t *testing.T) {
	for _, whole := range []string{`{"a":"x\u0000y\ud800\udc00\ud83d\ude00","n":1e999999,"b":"\\\""}`, `["\ud800\u0041\udc00"]`, "[\"a\xffb\"]"} {
		for cut := 0; cut <= len(whole); cut++ {
			part := []byte(whole[:cut])
			_ = jsonbCannotRead(part)
			_ = HoldsNULEscape(part)
			_ = RewrittenByDecoding(part)
			_, _ = repairJSON(part)
		}
	}
	for _, cutOff := range []string{`{"a":"x\`, `{"a":"\ud800\u`, `{"a":"\u00`} {
		if !jsonbCannotRead([]byte(cutOff)) {
			t.Errorf("%s is read as content Postgres can read", cutOff)
		}
	}
}
