package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func operatorMint(t *testing.T, h *Handlers, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", "/admin/api-keys", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.HandleAdminCreateAPIKey(rec, req)
	return rec
}

// A customer key the operator makes carries the role chosen for it;
// left out, it keeps the old behaviour (no role). A role on an
// operator-scope key, or an unknown one, is refused.
func TestTheOperatorGivesACustomerKeyItsRole(t *testing.T) {
	h := newWeakenHandlers(t)
	for _, c := range []struct {
		body, want string
	}{
		{`{"name":"agent","scope":"customer","project_id":"proj_roles","role":"ingest"}`, apiKeyRoleIngest},
		{`{"name":"viewer","scope":"customer","project_id":"proj_roles","role":"READ"}`, apiKeyRoleRead},
		{`{"name":"old","scope":"customer","project_id":"proj_roles"}`, ""},
	} {
		rec := operatorMint(t, h, c.body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("%s: %d %s", c.body, rec.Code, rec.Body.String())
		}
		var got struct {
			KeyID string `json:"key_id"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		keys, err := h.Store.ListAPIKeysForProject(context.Background(), "proj_roles")
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, k := range keys {
			if k.KeyID == got.KeyID {
				found = true
				if k.Role != c.want {
					t.Errorf("%s: role %q, want %q", c.body, k.Role, c.want)
				}
			}
		}
		if !found {
			t.Errorf("%s: key %s not saved", c.body, got.KeyID)
		}
	}
	for _, body := range []string{
		`{"name":"x","scope":"admin","confirm_admin_scope":true,"role":"ingest"}`,
		`{"name":"x","scope":"customer","project_id":"proj_roles","role":"owner"}`,
	} {
		if rec := operatorMint(t, h, body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", body, rec.Code, rec.Body.String())
		}
	}
}
