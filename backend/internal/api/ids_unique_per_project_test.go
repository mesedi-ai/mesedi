package api

// Run and event ids are unique within a project (migration 073, owner
// decision of 20 December 2026). Every endpoint that names a run by id
// reads and writes the caller's own project's run only, even when
// another project uses the same id, and none tells whether the id is
// used elsewhere.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// asProject runs one handler for a project with the run id as its path
// value.
func asProject(t *testing.T, project, method, target, id string, body []byte, handle http.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	req.SetPathValue("id", id)
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyProjectID, project))
	rec := httptest.NewRecorder()
	handle(rec, req)
	return rec
}

// sharedRunID starts project B's run under the id of project A's run in
// the chain harness, each with its own content and one event.
func sharedRunID(t *testing.T, c *chainHarness) {
	t.Helper()
	if err := c.st.CreateProject(context.Background(), &store.Project{ProjectID: "proj_b", Name: "b", Tier: "hobby", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if rec := createRun(t, c.h, "proj_b", `{"execution_id":"`+c.exec+`","status":"started","input_summary":"started by B"}`); rec.Code != http.StatusOK {
		t.Fatalf("project B's start under A's run id: %d %s", rec.Code, rec.Body.String())
	}
	if a := readAnswer(t, postAs(t, c, c.project, encodeUpload(t, toolEvent(c.exec+"_e1", c.exec, 1, `{"tool_name":"tool_of_a"}`)))); a.Accepted != 1 {
		t.Fatalf("project A's event: %+v", a)
	}
	if a := readAnswer(t, postAs(t, c, "proj_b", encodeUpload(t, toolEvent(c.exec+"_e1", c.exec, 1, `{"tool_name":"tool_of_b"}`)))); a.Accepted != 1 {
		t.Fatalf("project B's event under A's event id: %+v", a)
	}
}

// Reads, PATCH and the run export for project B return project B's run
// and events only, never project A's under the same ids, and project B's
// PATCH leaves project A's run as it was.
func TestEndpointsForOneProjectNeverReturnAnotherProjectsRunUnderTheSameID(t *testing.T) {
	c := newChainHarness(t)
	sharedRunID(t, c)
	for _, read := range []struct {
		name   string
		target string
		handle http.HandlerFunc
	}{
		{"GET run", "/executions/" + c.exec, c.h.HandleGetExecution},
		{"GET digest", "/executions/" + c.exec + "/digest", c.h.HandleGetExecutionDigest},
		{"GET topology", "/executions/" + c.exec + "/topology", c.h.HandleGetExecutionTopology},
		{"GET export", "/executions/" + c.exec + "/export", c.h.HandleRunExport},
	} {
		for _, w := range []struct{ project, mine, theirs string }{
			{"proj_b", "tool_of_b", "tool_of_a"},
			{c.project, "tool_of_a", "tool_of_b"},
		} {
			rec := asProject(t, w.project, http.MethodGet, read.target, c.exec, nil, read.handle)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s for %s: %d %s", read.name, w.project, rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			// The export carries each event's content as base64.
			body += " " + decodedExportPayloads(t, rec.Body.Bytes())
			if strings.Contains(body, w.theirs) || strings.Contains(body, otherProject(c, w.project)) {
				t.Fatalf("%s for %s returns the other project's run: %s", read.name, w.project, body)
			}
			if read.name == "GET run" || read.name == "GET export" {
				if !strings.Contains(body, w.mine) {
					t.Fatalf("%s for %s lacks its own event: %s", read.name, w.project, body)
				}
			}
		}
	}

	patch, _ := json.Marshal(map[string]any{"status": "completed", "output_summary": "finished by B"})
	if rec := asProject(t, "proj_b", http.MethodPatch, "/executions/"+c.exec, c.exec, patch, c.h.HandleUpdateExecution); rec.Code != http.StatusOK {
		t.Fatalf("project B's PATCH: %d %s", rec.Code, rec.Body.String())
	}
	theirs, err := c.st.GetExecution(context.Background(), c.exec, "proj_b")
	if err != nil || theirs.Status != events.StatusCompleted || theirs.OutputSummary != "finished by B" {
		t.Fatalf("project B's run after its PATCH: %+v %v", theirs, err)
	}
	mine, err := c.st.GetExecution(context.Background(), c.exec, c.project)
	if err != nil || mine.Status != events.StatusStarted || mine.OutputSummary != "" || mine.InputSummary == "started by B" {
		t.Fatalf("project A's run after B's PATCH: %+v %v", mine, err)
	}
	if rec := asProject(t, c.project, http.MethodGet, "/executions/"+c.exec, c.exec, nil, c.h.HandleGetExecution); strings.Contains(rec.Body.String(), "finished by B") {
		t.Fatalf("project A reads B's PATCH: %s", rec.Body.String())
	}
}

// decodedExportPayloads joins the decoded event contents of a run
// export; it is empty for any other answer.
func decodedExportPayloads(t *testing.T, raw []byte) string {
	t.Helper()
	var export struct {
		Events []struct {
			PayloadB64 string `json:"payload_b64"`
		} `json:"events"`
	}
	if json.Unmarshal(raw, &export) != nil {
		return ""
	}
	var out []string
	for _, e := range export.Events {
		b, err := base64.StdEncoding.DecodeString(e.PayloadB64)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(b))
	}
	return strings.Join(out, " ")
}

func otherProject(c *chainHarness, project string) string {
	if project == "proj_b" {
		return c.project
	}
	return "proj_b"
}

// haltServer serves the halt endpoints, taking the caller's project from
// a test header.
func haltServer(t *testing.T, h *Handlers) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /executions/{id}/halt-stream", h.HandleHaltStream)
	mux.HandleFunc("POST /executions/{id}/halt", h.HandleTriggerHalt)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(context.WithValue(r.Context(), ctxKeyProjectID, r.Header.Get("X-Test-Project")))
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

type haltStream struct {
	status      int
	contentType string
	first       string
	lines       chan string
	body        io.Closer
}

// openHaltStream opens a halt stream and reads its first frame.
func openHaltStream(t *testing.T, srv *httptest.Server, project, id string) *haltStream {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/executions/"+id+"/halt-stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Test-Project", project)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	s := &haltStream{status: resp.StatusCode, contentType: resp.Header.Get("Content-Type"), lines: make(chan string, 16), body: resp.Body}
	sc := bufio.NewScanner(resp.Body)
	if sc.Scan() {
		s.first = sc.Text()
	}
	go func() {
		defer close(s.lines)
		for sc.Scan() {
			s.lines <- sc.Text()
		}
	}()
	return s
}

// gotHalt reports whether the stream receives a halt within the wait.
func (s *haltStream) gotHalt(wait time.Duration) bool {
	deadline := time.After(wait)
	for {
		select {
		case line, open := <-s.lines:
			if !open {
				return false
			}
			if line == "event: halt" {
				return true
			}
		case <-deadline:
			return false
		}
	}
}

func triggerHalt(t *testing.T, srv *httptest.Server, project, id string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/executions/"+id+"/halt", strings.NewReader(`{"reason":"stop"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Test-Project", project)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// A halt stream on another project's run is answered exactly as a stream
// on a run that does not exist, and a halt for either gets the same
// answer, so neither endpoint tells whether the id is used elsewhere.
func TestAHaltOnAnotherProjectsRunIsAnsweredAsOnNoRun(t *testing.T) {
	c := newChainHarness(t)
	if err := c.st.CreateProject(context.Background(), &store.Project{ProjectID: "proj_b", Name: "b", Tier: "hobby", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	srv := haltServer(t, c.h)
	missing := c.exec + "_never"
	foreign := openHaltStream(t, srv, "proj_b", c.exec)
	none := openHaltStream(t, srv, "proj_b", missing)
	if foreign.status != none.status || foreign.contentType != none.contentType ||
		strings.ReplaceAll(foreign.first, c.exec, "ID") != strings.ReplaceAll(none.first, missing, "ID") {
		t.Fatalf("a stream on another project's run: %d %q %q; on no run: %d %q %q",
			foreign.status, foreign.contentType, foreign.first, none.status, none.contentType, none.first)
	}
	fCode, fBody := triggerHalt(t, srv, "proj_b", c.exec)
	nCode, nBody := triggerHalt(t, srv, "proj_b", missing)
	if fCode != http.StatusNotFound || fCode != nCode || fBody != nBody {
		t.Fatalf("a halt for another project's run: %d %s; for no run: %d %s", fCode, fBody, nCode, nBody)
	}
}

// Two projects each watch a run under the same id; a halt one project
// sends reaches its own run's stream only.
func TestAHaltReachesOnlyItsOwnProjectsRunUnderASharedID(t *testing.T) {
	c := newChainHarness(t)
	if err := c.st.CreateProject(context.Background(), &store.Project{ProjectID: "proj_b", Name: "b", Tier: "hobby", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if rec := createRun(t, c.h, "proj_b", `{"execution_id":"`+c.exec+`","status":"started"}`); rec.Code != http.StatusOK {
		t.Fatalf("project B's run: %d %s", rec.Code, rec.Body.String())
	}
	srv := haltServer(t, c.h)
	streamA := openHaltStream(t, srv, c.project, c.exec)
	streamB := openHaltStream(t, srv, "proj_b", c.exec)
	if code, body := triggerHalt(t, srv, c.project, c.exec); code != http.StatusOK || !strings.Contains(body, `"notified":1`) {
		t.Fatalf("project A's halt: %d %s, want one stream notified", code, body)
	}
	if !streamA.gotHalt(2 * time.Second) {
		t.Fatal("project A's stream got no halt")
	}
	if streamB.gotHalt(300 * time.Millisecond) {
		t.Fatal("project A's halt reached project B's run under the same id")
	}
	if code, body := triggerHalt(t, srv, "proj_b", c.exec); code != http.StatusOK || !strings.Contains(body, `"notified":1`) {
		t.Fatalf("project B's halt: %d %s", code, body)
	}
	if !streamB.gotHalt(2 * time.Second) {
		t.Fatal("project B's stream got no halt")
	}
	// The budget scheduler's fan-out is keyed the same way.
	other := openHaltStream(t, srv, "proj_b", c.exec+"_x")
	if n := c.h.HaltSubs.TriggerHalt(c.project, c.exec+"_x", "budget"); n != 0 {
		t.Fatalf("project A's budget halt notified %d of project B's streams", n)
	}
	if other.gotHalt(300 * time.Millisecond) {
		t.Fatal("project A's budget halt reached project B's stream")
	}
}

// A parent link naming another project's run is answered exactly as one
// naming a run that does not exist: both runs start (the link is kept as
// sent, owner decision of 18 December 2026), and the child's tree shows
// only the child, never the other project's run.
func TestAParentInAnotherProjectIsAnsweredAsAMissingParent(t *testing.T) {
	c := newChainHarness(t)
	if err := c.st.CreateProject(context.Background(), &store.Project{ProjectID: "proj_b", Name: "b", Tier: "hobby", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	foreign := createRun(t, c.h, "proj_b", `{"execution_id":"child_f","status":"started","parent_execution_id":"`+c.exec+`"}`)
	missing := createRun(t, c.h, "proj_b", `{"execution_id":"child_m","status":"started","parent_execution_id":"`+c.exec+`_never"}`)
	if foreign.Code != missing.Code || strings.ReplaceAll(foreign.Body.String(), "child_f", "ID") != strings.ReplaceAll(missing.Body.String(), "child_m", "ID") {
		t.Fatalf("a parent in another project: %d %s; a missing parent: %d %s", foreign.Code, foreign.Body.String(), missing.Code, missing.Body.String())
	}
	if foreign.Code != http.StatusOK {
		t.Fatalf("a child whose parent is not here yet: %d %s", foreign.Code, foreign.Body.String())
	}
	for _, child := range []string{"child_f", "child_m"} {
		rec := asProject(t, "proj_b", http.MethodGet, "/executions/"+child+"/topology", child, nil, c.h.HandleGetExecutionTopology)
		var got struct {
			Nodes []store.TopologyNode `json:"nodes"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil || len(got.Nodes) != 1 || got.Nodes[0].ExecutionID != child {
			t.Fatalf("%s's tree: %d %s, want the child alone", child, rec.Code, rec.Body.String())
		}
	}
	// Project A's tree never shows project B's child.
	rec := asProject(t, c.project, http.MethodGet, "/executions/"+c.exec+"/topology", c.exec, nil, c.h.HandleGetExecutionTopology)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "child_f") {
		t.Fatalf("project A's tree: %d %s", rec.Code, rec.Body.String())
	}
}
