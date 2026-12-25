package api

// What a stop's request body may be: a reason is read however the body
// is sent, and a body that cannot be read is refused and stops nothing.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A body sent in chunks states no length. Its reason is the one saved,
// and an empty one is a stop with no reason.
func TestAStopsReasonIsReadFromABodySentInChunks(t *testing.T) {
	for _, c := range []struct{ body, want string }{
		{`{"reason":"sent in chunks"}`, "sent in chunks"},
		{"", "halt requested via API"},
	} {
		e := newStopEnv(t, "sqlite")
		h := &Handlers{Logger: quietLogger(), Store: e.a.st, HaltSubs: NewHaltSubscribers()}
		// io.MultiReader hides the reader's type, so no length is stated.
		req := httptest.NewRequest(http.MethodPost, "/executions/"+e.run+"/halt", io.MultiReader(strings.NewReader(c.body)))
		if req.ContentLength != -1 {
			t.Fatalf("the request states a length: %d", req.ContentLength)
		}
		req.SetPathValue("id", e.run)
		rec := httptest.NewRecorder()
		h.HandleTriggerHalt(rec, req.WithContext(withProjectID(req.Context(), e.project)))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("%q: answered %d %s", c.body, rec.Code, rec.Body.String())
		}
		if kept, _ := e.stopOnRecord(e.a, e.run); kept["reason"] != c.want {
			t.Fatalf("%q: the run's record %v, want the reason %q", c.body, kept, c.want)
		}
	}
}

// A body that is not JSON, holds another field, or whose reason is not
// text is answered 400, and the run is left with no stop.
func TestAStopWhoseBodyCannotBeReadStopsNothing(t *testing.T) {
	e := newStopEnv(t, "sqlite")
	for _, body := range []string{`{"reason":`, `stop it`, `{"reason":5}`, `{"reason":"x","other":1}`} {
		code, out := e.send(e.a, e.project, http.MethodPost, "/executions/"+e.run+"/halt", body)
		if code != http.StatusBadRequest {
			t.Fatalf("%s: answered %d %v, want 400", body, code, out)
		}
		if kept, _ := e.stopOnRecord(e.a, e.run); len(kept) != 0 {
			t.Fatalf("%s: a stop was kept: %v", body, kept)
		}
	}
}
