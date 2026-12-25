package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// unreadableContent is content Postgres keeps as text and cannot read
// as JSON: what a server before this release saved as sent.
var unreadableContent = []string{
	`{"tool_name":"bad","return_value":"x \u0000"}`,
	`{"tool_name":"bad","return_value":"\ud800"}`,
	`{"tool_name":"bad","model":"bad","n":1e999999}`,
}

func pgTarget(t *testing.T) (cascadeTarget, *PostgresStore) {
	t.Helper()
	for _, c := range cascadeTargets(t) {
		if c.postgre {
			return c, c.st.(*PostgresStore)
		}
	}
	t.Skip("MESEDI_TEST_POSTGRES_DSN not set")
	return cascadeTarget{}, nil
}

// Saved content Postgres cannot read is never rewritten and never fails
// a report: every report that reads content as JSON skips it and still
// reads the rest of the run.
func TestReportsSkipSavedContentPostgresCannotRead(t *testing.T) {
	c, pg := pgTarget(t)
	ctx := context.Background()
	proj, run, now := refusalFixture(t, pg)
	types := []string{"llm_call", "tool_call", "mcp_call", "checkpoint", "exception", "validator_result", "drift_signal",
		"infrastructure_event", "dlp_scan_result", "injection_scan_result", "eval_score", "memory_operation", "agent_handoff",
		"human_intervention", "egress", "environment_declaration", "effect_declaration"}
	seq := 0
	save := func(typ, content string) {
		t.Helper()
		seq++
		if _, err := c.db.Exec(`INSERT INTO events (event_id, project_id, execution_id, event_type, sequence, timestamp, payload)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, fmt.Sprintf("%s-%d", run, seq), proj, run, typ, seq, now, content); err != nil {
			t.Fatal(err)
		}
	}
	for _, typ := range types {
		for _, content := range unreadableContent {
			save(typ, content)
		}
	}
	save("tool_call", `{"tool_name":"good_tool","status":"ok","return_value":"fine"}`)
	save("llm_call", `{"model":"good-model","provider":"anthropic","input_tokens":3}`)
	before := savedContent(t, c, run)

	since := now.Add(-time.Hour)
	reports := map[string]func() error{
		"ListHandoffsWithChildStatus": func() error { _, err := pg.ListHandoffsWithChildStatus(ctx, run, proj); return err },
		"ListHandoffEdgesInTopology":  func() error { _, err := pg.ListHandoffEdgesInTopology(ctx, run, proj, 5); return err },
		"CountDistinctTenantsWithProviderError": func() error {
			_, err := pg.CountDistinctTenantsWithProviderError(ctx, proj, "anthropic", "rate_limit", since)
			return err
		},
		"CountHITLOutcomesInWindow":          func() error { _, err := pg.CountHITLOutcomesInWindow(ctx, proj, since); return err },
		"ListModelsForExecution":             func() error { _, err := pg.ListModelsForExecution(ctx, run, proj); return err },
		"ListModelsForProjectSince":          func() error { _, err := pg.ListModelsForProjectSince(ctx, proj, since, ""); return err },
		"ListLLMUserMessagesForExecution":    func() error { _, err := pg.ListLLMUserMessagesForExecution(ctx, run, proj); return err },
		"ListLLMUserMessagesForProjectSince": func() error { _, err := pg.ListLLMUserMessagesForProjectSince(ctx, proj, since, "", 10); return err },
		"CountLLMCallsByProviderSince":       func() error { _, err := pg.CountLLMCallsByProviderSince(ctx, proj, since); return err },
		"ListToolCallCountsForProject":       func() error { _, err := pg.ListToolCallCountsForProject(ctx, proj); return err },
		"FindFirstFailedTool":                func() error { _, _, err := pg.FindFirstFailedTool(ctx, run, proj); return err },
		"FindFirstThrottlingSignal":          func() error { _, err := pg.FindFirstThrottlingSignal(ctx, run, proj); return err },
		"FindFirstDLPSignalForSeverities": func() error {
			_, err := pg.FindFirstDLPSignalForSeverities(ctx, run, proj, []string{"high"})
			return err
		},
		"ListSuccessfulToolReturns":          func() error { _, err := pg.ListSuccessfulToolReturns(ctx, proj, "good_tool", "", 10); return err },
		"ListToolDescriptions":               func() error { _, err := pg.ListToolDescriptions(ctx, proj, "good_tool", "", 10); return err },
		"ListToolNamesInExecution":           func() error { _, err := pg.ListToolNamesInExecution(ctx, run, proj); return err },
		"FindFirstFailedValidator":           func() error { _, _, _, err := pg.FindFirstFailedValidator(ctx, run, proj); return err },
		"GetEnvironmentDeclarationMode":      func() error { _, err := pg.GetEnvironmentDeclarationMode(ctx, run, proj); return err },
		"ListEgressDestinations":             func() error { _, err := pg.ListEgressDestinations(ctx, run, proj); return err },
		"ListCoordinatingEgressDestinations": func() error { _, err := pg.ListCoordinatingEgressDestinations(ctx, run, proj, since, 1); return err },
		"ListLLMCallCostsInRange":            func() error { _, err := pg.ListLLMCallCostsInRange(ctx, proj, since, now.Add(time.Hour)); return err },
		"ListToolInputSchemaHashes":          func() error { _, err := pg.ListToolInputSchemaHashes(ctx, proj, "good_tool", "", 10); return err },
		"EarliestToolContract":               func() error { _, err := pg.EarliestToolContract(ctx, proj, "good_tool"); return err },
		"LatestToolContractInExecution":      func() error { _, err := pg.LatestToolContractInExecution(ctx, run, proj, "good_tool"); return err },
		"GetToolReturnValueStats":            func() error { _, err := pg.GetToolReturnValueStats(ctx, proj, 24, 1000); return err },
		"ToolContractPinsOfRun":              func() error { _, err := pg.ToolContractPinsOfRun(ctx, run, proj); return err },
	}
	for name, report := range reports {
		if err := report(); err != nil && !errors.Is(err, ErrNotFound) {
			t.Errorf("%s fails on content Postgres cannot read: %v", name, err)
		}
	}
	// Every method that reads content as JSON is in the list above.
	if readers := contentReaders(t); len(readers) != len(reports) {
		t.Errorf("%d methods read content as JSON and %d are tested: %v", len(readers), len(reports), readers)
	} else {
		for _, name := range readers {
			if reports[name] == nil {
				t.Errorf("%s reads content as JSON and is not tested here", name)
			}
		}
	}
	// The unreadable events are skipped, not counted and not shown as a
	// tool with no name; the readable content of the same run is read.
	if names, err := pg.ListToolNamesInExecution(ctx, run, proj); err != nil || len(names) != 1 || names[0] != "good_tool" {
		t.Errorf("tool names %q %v, want only good_tool", names, err)
	}
	// The tool checks' two other reads of the whole run take their
	// JSON from a named query, which the list above does not see.
	if seen, err := pg.ToolFirstSeenOfRun(ctx, run, proj); err != nil || len(seen) != 0 {
		t.Errorf("first-seen rows of the run's tools %v %v, want none", seen, err)
	}
	var called []string
	if err := pg.EachToolCallOfRunTools(ctx, run, proj, 100, func(call *ToolCheckCall) error {
		called = append(called, call.ToolName)
		return nil
	}); err != nil || len(called) != 1 || called[0] != "good_tool" {
		t.Errorf("calls of the run's tools %q %v, want good_tool once", called, err)
	}
	if models, err := pg.ListModelsForExecution(ctx, run, proj); err != nil || len(models) != 1 || models[0] != "good-model" {
		t.Errorf("models %q %v, want only good-model", models, err)
	}
	if counts, err := pg.ListToolCallCountsForProject(ctx, proj); err != nil || len(counts) != 1 || counts[0].ToolName != "good_tool" || counts[0].CallCount != 1 {
		t.Errorf("tool call counts %+v %v, want good_tool once", counts, err)
	}
	if stats, err := pg.GetToolReturnValueStats(ctx, proj, 24, 1000); err != nil || stats.TotalCalls != 1 {
		t.Errorf("tool return stats %+v %v, want one call", stats, err)
	}
	if calls, err := pg.ListLLMCallCostsInRange(ctx, proj, since, now.Add(time.Hour)); err != nil || len(calls) != 1 {
		t.Errorf("model calls %+v %v, want one", calls, err)
	}
	if byProvider, err := pg.CountLLMCallsByProviderSince(ctx, proj, since); err != nil || len(byProvider) != 1 || byProvider["anthropic"] != 1 {
		t.Errorf("calls by provider %v %v, want anthropic once", byProvider, err)
	}
	// And nothing saved was changed.
	if after := savedContent(t, c, run); after != before {
		t.Error("saved content was changed")
	}
}

func savedContent(t *testing.T, c cascadeTarget, run string) string {
	t.Helper()
	var all string
	if err := c.db.QueryRow(`SELECT string_agg(event_id || payload, '|' ORDER BY event_id) FROM events WHERE execution_id = $1`, run).Scan(&all); err != nil {
		t.Fatal(err)
	}
	return all
}

// contentReaders lists the Postgres store methods whose query reads
// event content as JSON, from the source.
func contentReaders(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("postgres_*.go")
	if err != nil {
		t.Fatal(err)
	}
	method := regexp.MustCompile(`^func \(s \*PostgresStore\) (\w+)\(`)
	out := []string{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		body, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		current, reads, direct := "", false, ""
		done := func() {
			if current != "" && reads {
				out = append(out, current)
				if direct != "" {
					t.Errorf("%s reads content from events, not readable_events: %s", current, direct)
				}
			}
		}
		for _, line := range strings.Split(string(body), "\n") {
			if m := method.FindStringSubmatch(line); m != nil {
				done()
				current, reads, direct = m[1], false, ""
			}
			code := strings.TrimSpace(line)
			if strings.HasPrefix(code, "//") {
				continue
			}
			if strings.Contains(code, "readable_jsonb(") {
				reads = true
			}
			if strings.Contains(code, "FROM events") || strings.Contains(code, "JOIN events") {
				direct = code
			}
		}
		done()
	}
	return out
}

// No query reads saved content as JSON directly: one unreadable event
// would fail it for every project. The live view of tool calls reads
// through the function too.
func TestNoQueryReadsSavedContentAsJSONDirectly(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	direct := regexp.MustCompile(`payload\)?::jsonb?\b`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		body, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(body), "\n") {
			if direct.MatchString(line) {
				t.Errorf("%s:%d reads content directly: %s", f, i+1, strings.TrimSpace(line))
			}
		}
	}
	migration, err := fs.ReadFile(migrationsPostgresFS, "migrations-postgres/072_read_saved_content_safely.sql")
	if err != nil {
		t.Fatal(err)
	}
	if text := string(migration); direct.MatchString(text) || !strings.Contains(text, "CREATE OR REPLACE VIEW tool_events AS\n") {
		t.Error("the migration must rebuild the tool call view to read through readable_jsonb")
	}
	if text := string(migration); !strings.Contains(text, " WHERE payload IS NULL OR readable_jsonb(payload) IS NOT NULL;") ||
		strings.Count(text, "  FROM readable_events\n") != 2 {
		t.Error("the migration must leave unreadable events out of readable_events and build the tool call view on it")
	}
	c, _ := pgTarget(t)
	var view string
	if err := c.db.QueryRow(`SELECT definition FROM pg_views WHERE viewname = 'tool_events' AND schemaname = 'public'`).Scan(&view); err != nil {
		t.Fatal(err)
	}
	if direct.MatchString(view) || !strings.Contains(view, "readable_jsonb(") {
		t.Errorf("the tool call view reads content directly:\n%s", view)
	}
}

// readable_jsonb answers NULL for exactly the content Postgres cannot
// read and the content itself otherwise, in both of its forms: the one
// for Postgres 16 and later, and the one for earlier servers.
func TestReadableJSONBSkipsOnlyWhatPostgresCannotRead(t *testing.T) {
	c, _ := pgTarget(t)
	body, err := fs.ReadFile(migrationsPostgresFS, "migrations-postgres/072_read_saved_content_safely.sql")
	if err != nil {
		t.Fatal(err)
	}
	forms := regexp.MustCompile(`(?s)\$f\$(.*?)\$f\$`).FindAllStringSubmatch(string(body), -1)
	if len(forms) != 2 {
		t.Fatalf("expected the two forms of the function in the migration, found %d", len(forms))
	}
	// Both forms as the migration writes them, under names of their own,
	// beside the one this server installed.
	newer := fmt.Sprintf("readable_jsonb_newer_%d", time.Now().UnixNano())
	older := fmt.Sprintf("readable_jsonb_older_%d", time.Now().UnixNano())
	for i, name := range []string{newer, older} {
		if _, err := c.db.Exec(strings.Replace(forms[i][1], "readable_jsonb", name, 1)); err != nil {
			t.Fatal(err)
		}
		defer func() { _, _ = c.db.Exec(`DROP FUNCTION ` + name + `(text)`) }()
	}

	readable := []string{`{"a":1}`, `{"a":"\\u0000"}`, `["\ud83d\ude00"]`, `[1e400]`, `"text"`, `null`, `{"a":{"b":[1,2,{"c":"é"}]}}`}
	notReadable := append([]string{``, `not json`, `{"a":`, `{"a":"\udc00"}`}, unreadableContent...)
	for _, fn := range []string{"readable_jsonb", newer, older} {
		for _, in := range readable {
			var same bool
			if err := c.db.QueryRow(`SELECT `+fn+`($1) = $1::jsonb`, in).Scan(&same); err != nil || !same {
				t.Errorf("%s(%s): %v %v", fn, in, same, err)
			}
		}
		for _, in := range notReadable {
			var null bool
			if err := c.db.QueryRow(`SELECT `+fn+`($1) IS NULL`, in).Scan(&null); err != nil || !null {
				t.Errorf("%s(%s) should be NULL: %v %v", fn, in, null, err)
			}
		}
		var null bool
		if err := c.db.QueryRow(`SELECT ` + fn + `(NULL) IS NULL`).Scan(&null); err != nil || !null {
			t.Errorf("%s(NULL): %v %v", fn, null, err)
		}
	}
	// A constant in a query is answered too, not failed by the planner.
	var n int
	if err := c.db.QueryRow(`SELECT count(*) FROM (VALUES (1)) v WHERE readable_jsonb('{"a":"\u0000"}') IS NULL`).Scan(&n); err != nil || n != 1 {
		t.Errorf("constant content: %d %v", n, err)
	}
}
