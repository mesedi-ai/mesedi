package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// awsKey7 is a 20-character key whose mark, [REDACTED:aws_access_key],
// is 25 characters: longer than the key it replaces.
func awsKey7() string { return "AKIA" + "ABCDEFGHIJKLMNOP" }

// Typed text is cleaned before its length is checked, so the text
// stored is the text checked: a name or description at the limit whose
// key is replaced by a longer mark is refused, never stored over the
// limit (batch 12 attack review).
func TestTypedTextIsCleanedBeforeItsLengthIsChecked(t *testing.T) {
	h, st, projectID := recordsFixture(t)
	rename := func(name string) *httptest.ResponseRecorder {
		r := newJSONRequest(t, http.MethodPut, "/me/project/name", projectID, "admin@example.com", map[string]any{"name": name})
		w := httptest.NewRecorder()
		h.HandleSetProjectName(w, r)
		return w
	}
	if w := rename(strings.Repeat("x", 60) + awsKey7()); w.Code != http.StatusBadRequest {
		t.Errorf("an 80-character name that cleans to 85: got %d %s; want 400", w.Code, w.Body.String())
	}
	if w := rename("Acme " + awsKey7()); w.Code != http.StatusOK {
		t.Fatalf("a short name with a key: got %d %s; want 200", w.Code, w.Body.String())
	}
	p, err := st.GetProject(context.Background(), projectID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(p.Name, awsKey7()) || !strings.Contains(p.Name, "[REDACTED:") {
		t.Errorf("stored name %q; want the key replaced", p.Name)
	}

	post := func(desc string) *httptest.ResponseRecorder {
		r := newJSONRequest(t, http.MethodPost, "/me/pattern-config/data_leakage", projectID, "admin@example.com", map[string]any{
			"pattern": `acme_[A-Za-z0-9]{32}`, "severity": "high", "description": desc,
		})
		r.SetPathValue("detector", "data_leakage")
		w := httptest.NewRecorder()
		h.HandleCreatePatternConfig(w, r)
		return w
	}
	if w := post(strings.Repeat("d", 480) + awsKey7()); w.Code != http.StatusBadRequest {
		t.Errorf("a 500-character description that cleans to 505: got %d %s; want 400", w.Code, w.Body.String())
	}
	if w := post("found in logs: " + awsKey7()); w.Code >= 300 {
		t.Fatalf("a short description with a key: got %d %s; want it accepted", w.Code, w.Body.String())
	}
	pats, err := st.ListProjectPatterns(context.Background(), projectID, "data_leakage", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(pats) != 1 || strings.Contains(pats[0].Description, awsKey7()) || !strings.Contains(pats[0].Description, "[REDACTED:") {
		t.Errorf("stored patterns %+v; want one with the description cleaned", pats)
	}
}
