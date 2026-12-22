package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"mesedi/backend/internal/store"
)

// registeredRoutes reads every signed-in route pattern from
// RegisterRoutes in handlers.go, so a route added later is covered by
// the role tests below without anyone remembering to list it.
func registeredRoutes(t *testing.T) []string {
	t.Helper()
	src, err := os.ReadFile("handlers.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	start := strings.Index(body, "func (h *Handlers) RegisterRoutes(")
	if start < 0 {
		t.Fatal("RegisterRoutes not found in handlers.go")
	}
	body = body[start:]
	body = body[:strings.Index(body, "\n}\n")]
	re := regexp.MustCompile(`mux\.HandleFunc\("([A-Z]+ [^"]+)"`)
	var out []string
	for _, m := range re.FindAllStringSubmatch(body, -1) {
		out = append(out, m[1])
	}
	if len(out) < 100 {
		t.Fatalf("found only %d routes in RegisterRoutes; the parser no longer matches handlers.go", len(out))
	}
	return out
}

// requestFor builds a request for a route pattern, with each {name}
// filled in.
func requestFor(pattern string) *http.Request {
	method, path, _ := strings.Cut(pattern, " ")
	path = regexp.MustCompile(`\{[^}]+\}`).ReplaceAllString(path, "x1")
	return httptest.NewRequest(method, path, strings.NewReader("{}"))
}

// gateReaches sends r through the key role gate with the given context
// values and reports the status and whether the next handler ran.
func gateReaches(st store.Store, r *http.Request, keyRole, userID string) (int, bool) {
	ctx := context.WithValue(r.Context(), ctxKeyProjectID, "proj_roles")
	ctx = context.WithValue(ctx, ctxKeyAPIKeyID, "key_roles")
	if keyRole != "" {
		ctx = context.WithValue(ctx, ctxKeyAPIKeyRole, keyRole)
	}
	if userID != "" {
		ctx = context.WithValue(ctx, ctxKeyUserID, userID)
	}
	reached := false
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.WriteHeader(http.StatusNoContent)
	})
	rec := httptest.NewRecorder()
	keyRoleGate(st)(next).ServeHTTP(rec, r.WithContext(ctx))
	return rec.Code, reached
}

// openRolesStore makes a project in an organization with a read member
// and a write member, and a verified owner email.
func openRolesStore(t *testing.T) *store.SQLiteStore {
	t.Helper()
	return openRolesStoreOwned(t, "")
}

// openRolesStoreOwned is openRolesStore with the project's owner user
// id set, which the org defaults routes need to find the organization.
func openRolesStoreOwned(t *testing.T, ownerUserID string) *store.SQLiteStore {
	t.Helper()
	st, err := store.OpenSQLite(":memory:", quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	now := time.Now().UTC()
	if err := st.CreateProject(ctx, &store.Project{ProjectID: "proj_roles", Name: "roles", Tier: "hobby",
		OwnerEmail: "owner@example.test", OwnerUserID: ownerUserID, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkEmailVerified(ctx, "owner@example.test", "test"); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateOrganization(ctx, &store.Organization{OrgID: "org_roles", Name: "roles",
		CreatedByUserID: "owner@example.test", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	for user, role := range map[string]string{
		"owner@example.test": "admin", "writer@example.test": "write", "reader@example.test": "read",
	} {
		if err := st.AddOrganizationMember(ctx, &store.OrganizationMember{OrgID: "org_roles", UserID: user,
			Role: role, AddedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SetProjectTenantID(ctx, "proj_roles", "org_roles"); err != nil {
		t.Fatal(err)
	}
	return st
}

func isIngestRoute(pattern string) bool {
	for _, p := range ingestKeyRoutes {
		if p == pattern {
			return true
		}
	}
	return false
}

func isSendRoute(pattern string) bool {
	for _, p := range sendRoutes {
		if p == pattern {
			return true
		}
	}
	return false
}

// A send-only key reaches the three sending routes and the halt stream,
// and every other signed-in route refuses it with 403 and a message
// that says what the key is and what to use instead.
func TestSendOnlyKeyReachesOnlyTheSendingRoutes(t *testing.T) {
	st := openRolesStore(t)
	routes := registeredRoutes(t)
	allowed := 0
	for _, pattern := range routes {
		code, reached := gateReaches(st, requestFor(pattern), apiKeyRoleIngest, "owner@example.test")
		if isIngestRoute(pattern) {
			allowed++
			if !reached {
				t.Errorf("%s: a send-only key was refused (%d)", pattern, code)
			}
			continue
		}
		if reached || code != http.StatusForbidden {
			t.Errorf("%s: a send-only key was let through (%d, reached=%v)", pattern, code, reached)
		}
	}
	if allowed != len(ingestKeyRoutes) {
		t.Errorf("found %d of the %d send-only routes in RegisterRoutes", allowed, len(ingestKeyRoutes))
	}
	_, reached := gateReaches(st, requestFor("GET /executions"), apiKeyRoleIngest, "")
	if reached {
		t.Error("a send-only key read the run list")
	}
	r := requestFor("GET /stats")
	rec := httptest.NewRecorder()
	ctx := context.WithValue(r.Context(), ctxKeyProjectID, "proj_roles")
	ctx = context.WithValue(ctx, ctxKeyAPIKeyRole, apiKeyRoleIngest)
	keyRoleGate(st)(http.NotFoundHandler()).ServeHTTP(rec, r.WithContext(ctx))
	if !strings.Contains(rec.Body.String(), "send-only API key") {
		t.Errorf("the refusal does not say what the key is: %s", rec.Body.String())
	}
}

// A read key reaches every read and is refused on every other route,
// the sending routes included, even when the person who made it is an
// admin. A read member's key with no role of its own is refused the
// same way; a read member signed in (no key) still reaches the routes
// that are not sending, where the handler decides.
func TestReadKeyIsViewOnly(t *testing.T) {
	st := openRolesStore(t)
	for _, pattern := range registeredRoutes(t) {
		code, reached := gateReaches(st, requestFor(pattern), apiKeyRoleRead, "owner@example.test")
		if strings.HasPrefix(pattern, "GET ") {
			if !reached {
				t.Errorf("%s: a read key could not read (%d)", pattern, code)
			}
			continue
		}
		if reached || code != http.StatusForbidden {
			t.Errorf("%s: a read key was let through (%d)", pattern, code)
		}
		if code, reached := gateReaches(st, requestFor(pattern), "", "reader@example.test"); reached || code != http.StatusForbidden {
			t.Errorf("%s: a read member's key with no role of its own was let through (%d)", pattern, code)
		}
	}
	for _, pattern := range []string{"POST /me/2fa/setup-init", "PUT /me/retention"} {
		r := requestFor(pattern)
		rec := httptest.NewRecorder()
		ctx := context.WithValue(r.Context(), ctxKeyProjectID, "proj_roles")
		ctx = context.WithValue(ctx, ctxKeyUserID, "reader@example.test")
		reached := false
		keyRoleGate(st)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true })).ServeHTTP(rec, r.WithContext(ctx))
		if !reached {
			t.Errorf("%s: a read member signed in was refused by the gate (%d)", pattern, rec.Code)
		}
	}
}

// An admin's read key cannot manage the team: the team routes check
// the member's role, and now the key's own role as well.
func TestAnAdminsReadKeyCannotManageTheTeam(t *testing.T) {
	st := openRolesStoreOwned(t, "owner@example.test")
	h := &Handlers{Logger: quietLogger(), Store: st, HaltSubs: NewHaltSubscribers()}
	t.Cleanup(h.DrainDispatches)
	for _, role := range []string{apiKeyRoleRead, apiKeyRoleWrite} {
		r := httptest.NewRequest("PATCH", "/me/organization/members/reader@example.test", strings.NewReader(`{"role":"admin"}`))
		r.SetPathValue("user", "reader@example.test")
		ctx := context.WithValue(r.Context(), ctxKeyProjectID, "proj_roles")
		ctx = context.WithValue(ctx, ctxKeyUserID, "owner@example.test")
		ctx = context.WithValue(ctx, ctxKeyAPIKeyID, "key_"+role)
		ctx = context.WithValue(ctx, ctxKeyAPIKeyRole, role)
		rec := httptest.NewRecorder()
		h.HandleUpdateMemberRole(rec, r.WithContext(ctx))
		if rec.Code != http.StatusForbidden {
			t.Errorf("an admin's %s key changed a member's role: %d %s", role, rec.Code, rec.Body.String())
		}
	}
	// A key alone changes a role only where the project lets API keys
	// make changes that weaken monitoring.
	if err := st.SetProjectDetectorThreshold(context.Background(), "proj_roles",
		apiKeysSettingGroup, apiKeysMayWeakenKey, "true"); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("PATCH", "/me/organization/members/reader@example.test", strings.NewReader(`{"role":"write"}`))
	r.SetPathValue("user", "reader@example.test")
	ctx := context.WithValue(r.Context(), ctxKeyProjectID, "proj_roles")
	ctx = context.WithValue(ctx, ctxKeyUserID, "owner@example.test")
	ctx = context.WithValue(ctx, ctxKeyAPIKeyID, "key_admin")
	ctx = context.WithValue(ctx, ctxKeyAPIKeyRole, apiKeyRoleAdmin)
	rec := httptest.NewRecorder()
	h.HandleUpdateMemberRole(rec, r.WithContext(ctx))
	if rec.Code != http.StatusOK {
		t.Errorf("an admin's admin key could not change a member's role: %d %s", rec.Code, rec.Body.String())
	}
}

// Write and admin keys, the write member's key, and a legacy key with
// no role and no user still send: nothing that sent before is refused.
func TestWriteAdminAndLegacyKeysStillSend(t *testing.T) {
	st := openRolesStore(t)
	cases := []struct{ name, role, user string }{
		{"write key", apiKeyRoleWrite, "owner@example.test"},
		{"admin key", apiKeyRoleAdmin, "owner@example.test"},
		{"write member key, no role of its own", "", "writer@example.test"},
		{"legacy key, no role and no user", "", ""},
	}
	for _, c := range cases {
		for _, pattern := range ingestKeyRoutes {
			if code, reached := gateReaches(st, requestFor(pattern), c.role, c.user); !reached {
				t.Errorf("%s on %s: refused (%d)", c.name, pattern, code)
			}
		}
	}
}

// A key with no role and no user resolves as admin, as before roles
// existed, so an integration from before then keeps every right.
func TestLegacyKeyResolvesAsAdmin(t *testing.T) {
	st := openRolesStore(t)
	ctx := context.WithValue(context.Background(), ctxKeyProjectID, "proj_roles")
	ctx = context.WithValue(ctx, ctxKeyAPIKeyID, "key_legacy")
	role, err := resolveRole(ctx, st)
	if err != nil || role != apiKeyRoleAdmin {
		t.Fatalf("legacy key resolved to %q (%v), want admin", role, err)
	}
}

// mintRoleKey stores a key with the given role and returns its raw value.
func mintRoleKey(t *testing.T, st store.Store, role string) string {
	t.Helper()
	raw, hash, prefix, err := MintAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateAPIKey(context.Background(), &store.APIKey{
		KeyID: "key_" + role + "_" + prefix[len("mesedi_sk_"):], ProjectID: "proj_roles", KeyHash: hash,
		KeyPrefix: prefix, UserID: "owner@example.test", Role: role,
	}); err != nil {
		t.Fatal(err)
	}
	return raw
}

// End to end through the real signed-in chain and the real routes: a
// send-only key starts a run and cannot read it back, a read key reads
// and cannot send, a write key sends.
func TestKeyRolesThroughTheSignedInChain(t *testing.T) {
	st := openRolesStore(t)
	h := &Handlers{Logger: quietLogger(), Store: st, HaltSubs: NewHaltSubscribers()}
	t.Cleanup(h.DrainDispatches)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	chainH := NewAuthChain(quietLogger(), st, nil)(mux)
	send := func(key, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		chainH.ServeHTTP(rec, req)
		return rec
	}
	start := func(id string) string {
		b, _ := json.Marshal(map[string]any{"execution_id": id, "status": "started",
			"started_at": time.Now().UTC().Format(time.RFC3339Nano)})
		return string(b)
	}
	ingest := mintRoleKey(t, st, apiKeyRoleIngest)
	read := mintRoleKey(t, st, apiKeyRoleRead)
	write := mintRoleKey(t, st, apiKeyRoleWrite)

	if rec := send(ingest, "POST", "/executions", start("exec_roles_1")); rec.Code != http.StatusOK {
		t.Fatalf("send-only key could not start a run: %d %s", rec.Code, rec.Body.String())
	}
	if rec := send(ingest, "GET", "/executions/exec_roles_1", ""); rec.Code != http.StatusForbidden {
		t.Errorf("send-only key read a run: %d", rec.Code)
	}
	if rec := send(ingest, "GET", "/me", ""); rec.Code != http.StatusForbidden {
		t.Errorf("send-only key read /me: %d", rec.Code)
	}
	if rec := send(read, "GET", "/executions/exec_roles_1", ""); rec.Code != http.StatusOK {
		t.Errorf("read key could not read a run: %d %s", rec.Code, rec.Body.String())
	}
	if rec := send(read, "POST", "/executions", start("exec_roles_2")); rec.Code != http.StatusForbidden ||
		!strings.Contains(rec.Body.String(), "view only") {
		t.Errorf("read key started a run: %d %s", rec.Code, rec.Body.String())
	}
	if rec := send(write, "POST", "/executions", start("exec_roles_3")); rec.Code != http.StatusOK {
		t.Errorf("write key could not start a run: %d %s", rec.Code, rec.Body.String())
	}
}

// The dashboard's Create key can mint a send-only key, and the role
// list names it; members cannot be given it.
func TestCreateKeyAcceptsSendOnly(t *testing.T) {
	st := openRolesStore(t)
	h := &Handlers{Logger: quietLogger(), Store: st}
	req := httptest.NewRequest("POST", "/api-keys", bytes.NewBufferString(`{"name":"agent","role":"ingest"}`))
	ctx := context.WithValue(req.Context(), ctxKeyProjectID, "proj_roles")
	ctx = context.WithValue(ctx, ctxKeyUserID, "owner@example.test")
	rec := httptest.NewRecorder()
	h.HandleCreateAPIKey(rec, req.WithContext(ctx))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"role":"ingest"`) {
		t.Fatalf("could not mint a send-only key: %d %s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest("POST", "/api-keys", bytes.NewBufferString(`{"role":"owner"}`))
	rec = httptest.NewRecorder()
	h.HandleCreateAPIKey(rec, req.WithContext(ctx))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "ingest (send only)") {
		t.Errorf("an unknown role: %d %s", rec.Code, rec.Body.String())
	}
	if validRoles[apiKeyRoleIngest] {
		t.Error("a member can be given the send-only role")
	}
}
