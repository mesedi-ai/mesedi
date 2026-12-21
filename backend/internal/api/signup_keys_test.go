package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mesedi/backend/internal/mail"
	"mesedi/backend/internal/store"
)

// Signup returns a send-only key in api_key, the field every SDK
// quickstart reads, and an admin key in admin_api_key, each with its
// role stored explicitly; the send-only key sends and cannot read, and
// the admin key reads.
func TestSignupReturnsASendOnlyAndAnAdminKey(t *testing.T) {
	t.Setenv("MESEDI_DISABLE_SIGNUP_RATE_LIMIT", "1")
	st, err := store.OpenSQLite(":memory:", quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := &Handlers{Logger: quietLogger(), Store: st, HaltSubs: NewHaltSubscribers(), Mailer: mail.NoopMailer{Logger: quietLogger()}}
	t.Cleanup(h.DrainDispatches)

	req := httptest.NewRequest("POST", "/signup", strings.NewReader(`{"email":"keys@example.test","project_name":"keys"}`))
	rec := httptest.NewRecorder()
	h.HandleSignup(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("signup: %d %s", rec.Code, rec.Body.String())
	}
	var resp SignupResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.APIKey == "" || resp.AdminAPIKey == "" || resp.APIKey == resp.AdminAPIKey {
		t.Fatalf("signup did not return two different keys: %s", rec.Body.String())
	}
	if resp.APIKeyRole != apiKeyRoleIngest || !strings.HasPrefix(resp.APIKey, resp.KeyPrefix) ||
		!strings.HasPrefix(resp.AdminAPIKey, resp.AdminKeyPrefix) {
		t.Errorf("signup response fields: %s", rec.Body.String())
	}
	ctx := context.Background()
	for raw, want := range map[string]string{resp.APIKey: apiKeyRoleIngest, resp.AdminAPIKey: apiKeyRoleAdmin} {
		k, err := st.GetAPIKeyByHash(ctx, HashAPIKey(raw))
		if err != nil {
			t.Fatal(err)
		}
		if k.Role != want || k.Source != store.APIKeySourceSignup || k.UserID != "keys@example.test" {
			t.Errorf("stored key %s: role %q source %q user %q, want role %q", k.KeyPrefix, k.Role, k.Source, k.UserID, want)
		}
	}

	if err := st.MarkEmailVerified(ctx, "keys@example.test", "test"); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	chainH := NewAuthChain(quietLogger(), st, nil)(mux)
	send := func(key, method, path, body string) int {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		chainH.ServeHTTP(w, r)
		return w.Code
	}
	start := `{"execution_id":"exec_signup_1","status":"started","started_at":"` + time.Now().UTC().Format(time.RFC3339Nano) + `"}`
	if code := send(resp.APIKey, "POST", "/executions", start); code != http.StatusOK {
		t.Errorf("the send-only signup key could not start a run: %d", code)
	}
	if code := send(resp.APIKey, "GET", "/executions", ""); code != http.StatusForbidden {
		t.Errorf("the send-only signup key read the run list: %d", code)
	}
	if code := send(resp.AdminAPIKey, "GET", "/executions", ""); code != http.StatusOK {
		t.Errorf("the admin signup key could not read the run list: %d", code)
	}
}
