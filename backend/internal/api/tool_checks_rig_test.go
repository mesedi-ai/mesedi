package api

// What the tests of the tool checks at a run's end share: one project
// on SQLite or Postgres, runs sent through the real run-end handler,
// pins and settings made through the real handlers, and a full account
// of what the checks did: every failure group, which runs each is
// linked to, which group each run is classified by, every webhook
// delivered, every ranked shape change, and whether each run end was
// told its checks finished.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/detectors"
	"mesedi/backend/internal/store"
	"mesedi/backend/internal/webhooks"
)

// toolChecksOutcome is everything one scenario left behind, in a form
// that holds no id, time or address, so two runs of the same scenario
// give the same text.
type toolChecksOutcome struct {
	// Groups is every failure group of the project:
	// "class | signature | runs N | events N".
	Groups []string `json:"groups"`
	// Runs is, for each run, the group that classifies it and every
	// group it is linked to: "run: classified by X; linked to A, B".
	Runs []string `json:"runs"`
	// Ends is, for each run end in order, whether the caller was told
	// the checks finished and the webhooks delivered because of it:
	// "run: checks finished true; created class signature, ...".
	Ends []string `json:"ends"`
	// Ranked is every ranked shape change recorded: "tool: kind".
	Ranked []string `json:"ranked,omitempty"`
}

// systemEventLog is a store that remembers the ranked shape changes
// written through it.
type systemEventLog struct {
	store.Store
	mu     sync.Mutex
	ranked []string
}

func (s *systemEventLog) InsertSystemEvent(ctx context.Context, e *store.SystemEvent) error {
	if e != nil && e.Action == "shape_change_ranked" {
		var p struct {
			Kind string `json:"kind"`
		}
		_ = json.Unmarshal([]byte(e.PayloadJSON), &p)
		s.mu.Lock()
		s.ranked = append(s.ranked, e.TargetID+": "+p.Kind)
		s.mu.Unlock()
	}
	return s.Store.InsertSystemEvent(ctx, e)
}

// toolChecksRig is one project and what a scenario does to it.
type toolChecksRig struct {
	t       *testing.T
	h       *Handlers
	base    store.Store
	log     *systemEventLog
	reads   *failingToolReads
	project string
	clock   time.Time
	seq     map[string]int // max: one entry per run of the scenario
	order   []string
	ends    []string

	mu        sync.Mutex
	delivered []string
}

// toolChecksDatabases names the databases these tests run on.
func toolChecksDatabases() []string {
	if os.Getenv("MESEDI_TEST_POSTGRES_DSN") != "" {
		return []string{"sqlite", "postgres"}
	}
	return []string{"sqlite"}
}

// openToolChecksStore opens the named database for a test and closes it
// when the test ends.
func openToolChecksStore(t *testing.T, database string) store.Store {
	t.Helper()
	var st store.Store
	var err error
	if database == "postgres" {
		st, err = store.OpenPostgres(os.Getenv("MESEDI_TEST_POSTGRES_DSN"), quietLogger())
	} else {
		st, err = store.OpenSQLite(":memory:", quietLogger())
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// newToolChecksRig makes a project of its own on base. The project is
// deleted when the test ends.
func newToolChecksRig(t *testing.T, base store.Store) *toolChecksRig {
	t.Helper()
	ctx := context.Background()
	g := &toolChecksRig{t: t, base: base, seq: map[string]int{}, clock: time.Now().UTC().Add(-6 * time.Hour).Truncate(time.Second)}
	g.project = fmt.Sprintf("proj_tc_%d", time.Now().UnixNano())
	if err := g.base.CreateProject(ctx, &store.Project{ProjectID: g.project, Name: "tool checks", Tier: "hobby", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	// Every webhook the checks ask for is delivered here, new groups
	// and recurrences alike.
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p webhooks.Payload
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &p)
		g.mu.Lock()
		g.delivered = append(g.delivered, strings.TrimPrefix(p.Event, "failure_group.")+" "+p.FailureClass+" "+p.Signature)
		g.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	if err := g.base.CreateProjectWebhook(ctx, &store.ProjectWebhook{WebhookID: "wh_" + g.project, ProjectID: g.project,
		URL: receiver.URL, Secret: "tool-checks-rig", Enabled: true, RecurrenceMode: store.RecurrenceModeEveryEvent}); err != nil {
		t.Fatal(err)
	}
	g.log = &systemEventLog{Store: g.base}
	g.reads = &failingToolReads{Store: g.log, failing: map[string]bool{}}
	g.h = &Handlers{Logger: quietLogger(), Store: g.reads, HaltSubs: NewHaltSubscribers(), WebhookClient: receiver.Client()}
	t.Cleanup(func() {
		g.h.WaitRunChecks()
		g.h.DrainDispatches()
		receiver.Close()
		_ = g.base.DeleteProject(context.Background(), g.project)
	})
	return g
}

// open starts a run.
func (g *toolChecksRig) open(run string) {
	g.t.Helper()
	g.clock = g.clock.Add(time.Minute)
	if err := g.base.CreateExecution(context.Background(), &events.Execution{ExecutionID: g.id(run), ProjectID: g.project,
		Status: events.StatusStarted, StartedAt: g.clock}); err != nil {
		g.t.Fatal(err)
	}
	g.order = append(g.order, run)
}

func (g *toolChecksRig) id(run string) string {
	return g.project + "_" + strings.ReplaceAll(run, " ", "_")
}

// calls saves tool calls for an open run, each one second after the
// last call the scenario saved. A call with "server_name" is an MCP
// call.
func (g *toolChecksRig) calls(run string, calls ...map[string]any) {
	g.t.Helper()
	batch := make([]events.Event, 0, len(calls))
	for _, c := range calls {
		g.clock = g.clock.Add(time.Second)
		batch = append(batch, g.event(run, g.clock, c))
	}
	g.save(batch)
}

// callAt saves one tool call stamped at.
func (g *toolChecksRig) callAt(run string, at time.Time, c map[string]any) {
	g.t.Helper()
	g.save([]events.Event{g.event(run, at, c)})
}

// event is the run's next event, holding one tool call.
func (g *toolChecksRig) event(run string, at time.Time, c map[string]any) events.Event {
	g.t.Helper()
	typ := events.EventTypeToolCall
	if _, mcp := c["server_name"]; mcp {
		typ = events.EventTypeMCPCall
	}
	raw, err := json.Marshal(c)
	if err != nil {
		g.t.Fatal(err)
	}
	g.seq[run]++
	return events.Event{EventID: fmt.Sprintf("%s_e%d", g.id(run), g.seq[run]), ExecutionID: g.id(run),
		EventType: typ, Sequence: g.seq[run], Timestamp: at, Payload: raw}
}

func (g *toolChecksRig) save(batch []events.Event) {
	g.t.Helper()
	if len(batch) == 0 {
		return
	}
	if err := g.base.SaveEvents(context.Background(), g.project, batch); err != nil {
		g.t.Fatal(err)
	}
}

// end ends a run through the real handler, waits for its checks and
// the webhooks they asked for, and notes what the caller was told.
func (g *toolChecksRig) end(run string) {
	g.t.Helper()
	rec := g.send(caller{}, g.h.HandleUpdateExecution, http.MethodPatch, "/executions/"+g.id(run),
		`{"status":"completed"}`, map[string]string{"id": g.id(run)})
	if rec.Code != http.StatusOK {
		g.t.Fatalf("ending %s: %d %s", run, rec.Code, rec.Body.String())
	}
	var answer struct {
		ChecksFinished bool `json:"checks_finished"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		g.t.Fatal(err)
	}
	g.h.WaitRunChecks()
	g.h.DrainDispatches()
	g.mu.Lock()
	sent := append([]string(nil), g.delivered...)
	g.delivered = nil
	g.mu.Unlock()
	sort.Strings(sent)
	line := fmt.Sprintf("%s: checks finished %v", run, answer.ChecksFinished)
	if len(sent) > 0 {
		line += "; " + strings.Join(sent, ", ")
	}
	g.ends = append(g.ends, line)
}

// run starts a run, saves its calls and ends it.
func (g *toolChecksRig) run(run string, calls ...map[string]any) {
	g.t.Helper()
	g.open(run)
	g.calls(run, calls...)
	g.end(run)
}

// send calls one handler as who, for the rig's project.
func (g *toolChecksRig) send(who caller, handler http.HandlerFunc, method, path, body string, values map[string]string) *httptest.ResponseRecorder {
	g.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	ctx := context.WithValue(req.Context(), ctxKeyProjectID, g.project)
	if who.keyRole != "" {
		ctx = context.WithValue(ctx, ctxKeyAPIKeyID, "key_"+who.keyRole)
		ctx = context.WithValue(ctx, ctxKeyAPIKeyRole, who.keyRole)
	}
	if who.user != "" {
		ctx = context.WithValue(ctx, ctxKeyUserID, who.user)
	}
	req = req.WithContext(ctx)
	for k, v := range values {
		req.SetPathValue(k, v)
	}
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

// pin pins hash as the tool's approved description or declared schema,
// as who.
func (g *toolChecksRig) pin(who caller, tool, kind, hash string) {
	g.t.Helper()
	rec := g.send(who, g.h.HandleSetToolContractPin, http.MethodPut, "/me/tool-pins/"+tool+"/"+kind,
		`{"pinned_hash":"`+hash+`"}`, map[string]string{"tool_name": tool, "kind": kind})
	if rec.Code != http.StatusOK {
		g.t.Fatalf("pin %s %s: %d %s", tool, kind, rec.Code, rec.Body.String())
	}
}

// confirm confirms the tool's pin as a signed-in person.
func (g *toolChecksRig) confirm(tool, kind, hash string) {
	g.t.Helper()
	rec := g.send(person, g.h.HandleConfirmToolContractPin, http.MethodPost, "/me/tool-pins/"+tool+"/"+kind+"/confirm",
		`{"pinned_hash":"`+hash+`"}`, map[string]string{"tool_name": tool, "kind": kind})
	if rec.Code != http.StatusOK {
		g.t.Fatalf("confirm %s %s: %d %s", tool, kind, rec.Code, rec.Body.String())
	}
}

// keyPinsNeedConfirmation switches the project's requirement on.
func (g *toolChecksRig) keyPinsNeedConfirmation() {
	g.t.Helper()
	rec := g.send(adminAgent, g.h.HandleSetAPIKeyPolicy, http.MethodPut, "/me/api-key-policy",
		`{"key_pins_need_confirmation":true}`, nil)
	if rec.Code != http.StatusOK {
		g.t.Fatalf("switching the requirement on: %d %s", rec.Code, rec.Body.String())
	}
}

// minHistoryCalls sets how many earlier calls the history checks need.
func (g *toolChecksRig) minHistoryCalls(n int) {
	g.t.Helper()
	if err := g.base.SetProjectDetectorThreshold(context.Background(), g.project, "tool_schema_drift", "min_history_calls", fmt.Sprint(n)); err != nil {
		g.t.Fatal(err)
	}
}

// returnSizeCap sets the largest return value the shape check reads.
func (g *toolChecksRig) returnSizeCap(maxBytes int) {
	g.t.Helper()
	if err := g.base.SetProjectToolReturnValueMaxBytes(context.Background(), g.project, maxBytes); err != nil {
		g.t.Fatal(err)
	}
}

// outcome reads back everything the scenario left behind.
func (g *toolChecksRig) outcome() toolChecksOutcome {
	g.t.Helper()
	ctx := context.Background()
	groups, err := g.base.ListFailureGroups(ctx, g.project, store.ListFailureGroupsOpts{Limit: 200, IncludeResolved: true})
	if err != nil {
		g.t.Fatal(err)
	}
	out := toolChecksOutcome{Groups: []string{}, Runs: []string{}, Ends: g.ends}
	label := map[string]string{} // max: one entry per run of the scenario
	for _, run := range g.order {
		label[g.id(run)] = run
	}
	name := map[string]string{}     // max: one entry per failure group of the scenario
	linked := map[string][]string{} // max: one entry per run of the scenario
	for _, fg := range groups {
		name[fg.GroupID] = fg.FailureClass + " " + fg.Signature
		out.Groups = append(out.Groups, fmt.Sprintf("%s | %s | runs %d | events %d",
			fg.FailureClass, fg.Signature, fg.AffectedExecutions, fg.EventCount))
		members, err := g.base.ListExecutionsByFailureGroup(ctx, fg.GroupID, 1000, 0)
		if err != nil {
			g.t.Fatal(err)
		}
		for _, m := range members {
			linked[label[m.ExecutionID]] = append(linked[label[m.ExecutionID]], name[fg.GroupID])
		}
	}
	sort.Strings(out.Groups)
	for _, run := range g.order {
		row, err := g.base.GetExecution(ctx, g.id(run), g.project)
		if err != nil {
			g.t.Fatal(err)
		}
		classifiedBy := ""
		if row.FailureGroupID != nil {
			classifiedBy = name[*row.FailureGroupID]
		}
		if len(linked[run]) == 0 && classifiedBy == "" {
			continue
		}
		sort.Strings(linked[run])
		out.Runs = append(out.Runs, fmt.Sprintf("%s: classified by %s; linked to %s",
			run, classifiedBy, strings.Join(linked[run], ", ")))
	}
	g.log.mu.Lock()
	out.Ranked = append([]string(nil), g.log.ranked...)
	g.log.mu.Unlock()
	return out
}

// toolCall is a tool call's content. An empty description or schema
// hash is left out, as an SDK that has none sends none.
func toolCall(tool, description, schemaHash string, returns any) map[string]any { // any: a JSON return value
	c := map[string]any{"tool_name": tool}
	if returns != nil {
		c["return_value"] = returns
	}
	if description != "" {
		c["tool_description"] = description
	}
	if schemaHash != "" {
		c["input_schema_hash"] = schemaHash
	}
	return c
}

// failedCall is the call c, failed.
func failedCall(c map[string]any) map[string]any {
	out := map[string]any{"status": "failed", "exception_type": "ToolError"}
	for k, v := range c {
		out[k] = v
	}
	return out
}

// repeated is n copies of one call.
func repeated(n int, c map[string]any) []map[string]any {
	out := make([]map[string]any, n)
	for i := range out {
		out[i] = c
	}
	return out
}

// schemaHash is a well-formed declared-schema hash made of one digit.
func schemaHash(digit string) string { return strings.Repeat(digit, 64) }

func descHash(text string) string { return detectors.DescriptionHash(text) }
