package api

// The session cookie is set by the API for its own address alone, after
// a one-time code the dashboard server hands the browser (owner
// decision, 21 December 2026: API address only). These tests hold the
// code to one use within its minute, the redirect to the dashboard, the
// cookie to no Domain, and sign-out to clearing both the API's cookie
// and the older one set for all of mesedi.ai. The browser in them is
// the one that began the sign-in, which is signed in at once; any other
// browser is in signin_other_browser_test.go.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"mesedi/backend/internal/store"
)

const handoffTestDashboard = "https://app.mesedi.ai"

// handoffFixture is a handler with a project owned by a person, and the
// dashboard address the hosted service is configured with.
func handoffFixture(t *testing.T) (*Handlers, *store.SQLiteStore, string, string) {
	t.Helper()
	h, st, _ := recordsFixture(t)
	h.DashboardURL = handoffTestDashboard
	h.SigninSecret = "test-secret"
	const projectID, email = "proj_handoff", "person@example.com"
	if err := st.CreateProject(context.Background(), &store.Project{
		ProjectID: projectID, Name: "handoff", Tier: "hobby", OwnerEmail: email, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	return h, st, projectID, email
}

// redeem sends the browser's hop to the API, on the given host, with
// the cookies the browser holds for it.
func redeem(h *Handlers, host, code, next string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	q := url.Values{}
	q.Set("code", code)
	if next != "" {
		q.Set("next", next)
	}
	r := httptest.NewRequest(http.MethodGet, "/auth/session-handoff?"+q.Encode(), nil)
	r.Host = host
	r.Header.Set("User-Agent", "test-browser")
	for _, c := range cookies {
		r.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.HandleSessionHandoff(rec, r)
	return rec
}

// beginIn begins a sign-in in a browser talking to the API on host, the
// way a dashboard page does, and returns the tie the page is given and
// the cookie the browser keeps.
func beginIn(t *testing.T, h *Handlers, host string) (string, *http.Cookie) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/auth/signin-begin", nil)
	r.Host = host
	rec := httptest.NewRecorder()
	h.HandleSignInBegin(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("begin: %d %s", rec.Code, rec.Body.String())
	}
	var body SignInBeginResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || !body.OK || body.BrowserTie == "" {
		t.Fatalf("begin: %+v with cookies %+v", body, cookies)
	}
	// What the browser sends back is the name and the value alone.
	return body.BrowserTie, &http.Cookie{Name: cookies[0].Name, Value: cookies[0].Value}
}

// sessionCookies splits a response's session cookies into the one set
// for the request's own address (no Domain) and those with a Domain.
func sessionCookies(rec *httptest.ResponseRecorder) (own []*http.Cookie, withDomain []*http.Cookie) {
	for _, c := range rec.Result().Cookies() {
		if c.Name != SessionCookieName {
			continue
		}
		if c.Domain == "" {
			own = append(own, c)
		} else {
			withDomain = append(withDomain, c)
		}
	}
	return own, withDomain
}

// signinFor is the dashboard server's call after Google or GitHub, with
// the tie of the browser that began the sign-in when one is given.
func signinFor(t *testing.T, h *Handlers, email string, tie ...string) map[string]any {
	t.Helper()
	sent := map[string]string{"email": email, "source": "sso_login"}
	if len(tie) == 1 {
		sent["browser_tie"] = tie[0]
	}
	payload, err := json.Marshal(sent)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/signin", strings.NewReader(string(payload)))
	r.Header.Set(signinHeaderSecret, "test-secret")
	rec := httptest.NewRecorder()
	h.HandleSignin(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("signin: %d %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

// Sign-in gives the dashboard server a code, never a session token; the
// code redeemed once sets a cookie for the API's address alone, clears
// the older mesedi.ai-wide one, and lands on the dashboard page named.
// The same code a second time is refused.
func TestASignInHandoffCodeWorksOnce(t *testing.T) {
	h, st, projectID, email := handoffFixture(t)
	tie, browser := beginIn(t, h, "api.mesedi.ai")
	body := signinFor(t, h, email, tie)
	if _, ok := body["session_token"]; ok {
		t.Fatalf("signin still hands the dashboard server a session token: %v", body)
	}
	code, _ := body["handoff_code"].(string)
	if !strings.HasPrefix(code, "handoff_") {
		t.Fatalf("signin returned no handoff code: %v", body)
	}

	next := "/login?status=sso-success&provider=google"
	rec := redeem(h, "api.mesedi.ai", code, next, browser)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != handoffTestDashboard+next {
		t.Fatalf("redeem: %d to %q, want 303 to %q", rec.Code, rec.Header().Get("Location"), handoffTestDashboard+next)
	}
	own, withDomain := sessionCookies(rec)
	if len(own) != 1 || own[0].Value == "" {
		t.Fatalf("want one session cookie for the API's own address, got %+v", own)
	}
	c := own[0]
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.MaxAge != int(SessionTTL/time.Second) {
		t.Fatalf("session cookie attributes: %+v", c)
	}
	if len(withDomain) != 1 || withDomain[0].Domain != legacySessionCookieDomain ||
		withDomain[0].MaxAge >= 0 || withDomain[0].Value != "" || withDomain[0].Path != "/" {
		t.Fatalf("want the older mesedi.ai-wide cookie cleared, got %+v", withDomain)
	}
	sess, err := st.GetSessionByTokenHash(context.Background(), HashSessionToken(c.Value))
	if err != nil || sess.ProjectID != projectID || sess.UserID != email || sess.PassedTwoFactor || sess.UserAgent == "" {
		t.Fatalf("the cookie's session: %+v %v", sess, err)
	}

	again := redeem(h, "api.mesedi.ai", code, next, browser)
	if again.Code != http.StatusSeeOther ||
		again.Header().Get("Location") != handoffTestDashboard+"/login?status=sso-error&reason=session-handoff-failed" {
		t.Fatalf("second redeem: %d to %q", again.Code, again.Header().Get("Location"))
	}
	if own, _ := sessionCookies(again); len(own) != 0 {
		t.Fatalf("a used code set a cookie: %+v", own)
	}
}

// A code past its minute is refused and starts no session, in the
// browser that began the sign-in too.
func TestAnExpiredHandoffCodeIsRefused(t *testing.T) {
	h, st, projectID, email := handoffFixture(t)
	tie, browser := beginIn(t, h, "api.mesedi.ai")
	r := httptest.NewRequest(http.MethodPost, "/signin", nil)
	code, _, err := h.issueSessionHandoffCode(r, email, projectID, false, hashSignInTie(tie), time.Now().UTC().Add(-SessionHandoffTTL-time.Second))
	if err != nil {
		t.Fatal(err)
	}
	rec := redeem(h, "api.mesedi.ai", code, "", browser)
	if rec.Code != http.StatusSeeOther ||
		rec.Header().Get("Location") != handoffTestDashboard+"/login?status=sso-error&reason=session-handoff-failed" {
		t.Fatalf("expired code: %d to %q", rec.Code, rec.Header().Get("Location"))
	}
	if own, _ := sessionCookies(rec); len(own) != 0 {
		t.Fatalf("an expired code set a cookie: %+v", own)
	}
	if sessions, _ := st.ListSessionsForUser(context.Background(), email, time.Now().UTC()); len(sessions) != 0 {
		t.Fatalf("an expired code started a session: %+v", sessions)
	}
}

// A code the API never issued, or none, is refused.
func TestAWrongHandoffCodeIsRefused(t *testing.T) {
	h, st, _, email := handoffFixture(t)
	tie, browser := beginIn(t, h, "api.mesedi.ai")
	issued, _ := signinFor(t, h, email, tie)["handoff_code"].(string)
	for _, code := range []string{"", "handoff_wrong", issued + "x", strings.TrimSuffix(issued, issued[len(issued)-1:])} {
		rec := redeem(h, "api.mesedi.ai", code, "", browser)
		if rec.Code != http.StatusSeeOther ||
			rec.Header().Get("Location") != handoffTestDashboard+"/login?status=sso-error&reason=session-handoff-failed" {
			t.Fatalf("code %q: %d to %q", code, rec.Code, rec.Header().Get("Location"))
		}
		if own, _ := sessionCookies(rec); len(own) != 0 {
			t.Fatalf("code %q set a cookie: %+v", code, own)
		}
	}
	if sessions, _ := st.ListSessionsForUser(context.Background(), email, time.Now().UTC()); len(sessions) != 0 {
		t.Fatalf("a wrong code started a session: %+v", sessions)
	}
}

// The redirect goes only to a path on the configured dashboard. A
// landing page that could name another site is refused before the code
// is touched, so the code still works for the real redirect.
func TestTheHandoffRedirectsOnlyToTheDashboard(t *testing.T) {
	h, _, _, email := handoffFixture(t)
	tie, browser := beginIn(t, h, "api.mesedi.ai")
	code, _ := signinFor(t, h, email, tie)["handoff_code"].(string)
	for _, next := range []string{
		"https://evil.example/app",
		"//evil.example/app",
		"/\\evil.example/app",
		"\\\\evil.example/app",
		"evil.example/app",
		"javascript:alert(1)",
		"https:/evil.example",
		"/app\r\nSet-Cookie: x=1",
		"/app\x00",
		"/" + strings.Repeat("a", 1100),
	} {
		rec := redeem(h, "api.mesedi.ai", code, next, browser)
		if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
			t.Fatalf("next %q: %d to %q, want 400 and no redirect", next, rec.Code, rec.Header().Get("Location"))
		}
		if own, _ := sessionCookies(rec); len(own) != 0 {
			t.Fatalf("next %q set a cookie: %+v", next, own)
		}
	}
	rec := redeem(h, "api.mesedi.ai", code, "", browser)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != handoffTestDashboard+"/app" {
		t.Fatalf("the code after the refusals: %d to %q, want 303 to the dashboard", rec.Code, rec.Header().Get("Location"))
	}
}

// In local development the dashboard and the API share localhost; the
// cookie there has no Domain, is not Secure (the local API is plain
// http), and no mesedi.ai-wide cookie is cleared. The cookie that ties
// the browser to its sign-in works there too, under its plain name.
func TestTheHandoffWorksForLocalDevelopment(t *testing.T) {
	h, _, projectID, email := handoffFixture(t)
	h.DashboardURL = "http://localhost:3000"
	tie, browser := beginIn(t, h, "localhost:8080")
	if browser.Name != signInTieCookieName {
		t.Fatalf("the local tie cookie is named %q, want %q", browser.Name, signInTieCookieName)
	}
	r := httptest.NewRequest(http.MethodPost, "/signin", nil)
	code, _, err := h.issueSessionHandoffCode(r, email, projectID, true, hashSignInTie(tie), time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	rec := redeem(h, "localhost:8080", code, "/login?status=sso-success&provider=2fa", browser)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "http://localhost:3000/login?status=sso-success&provider=2fa" {
		t.Fatalf("local redeem: %d to %q", rec.Code, rec.Header().Get("Location"))
	}
	own, withDomain := sessionCookies(rec)
	if len(own) != 1 || own[0].Secure || !own[0].HttpOnly || len(withDomain) != 0 {
		t.Fatalf("local cookies: own %+v, with a Domain %+v", own, withDomain)
	}
}

// A code issued after the second sign-in step starts a session that has
// passed it.
func TestATwoStepHandoffStartsAPassedSession(t *testing.T) {
	h, st, projectID, email := handoffFixture(t)
	tie, browser := beginIn(t, h, "api.mesedi.ai")
	r := httptest.NewRequest(http.MethodPost, "/auth/2fa-verify", nil)
	code, _, err := h.issueSessionHandoffCode(r, email, projectID, true, hashSignInTie(tie), time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	own, _ := sessionCookies(redeem(h, "api.mesedi.ai", code, "", browser))
	if len(own) != 1 {
		t.Fatalf("no session cookie: %+v", own)
	}
	sess, err := st.GetSessionByTokenHash(context.Background(), HashSessionToken(own[0].Value))
	if err != nil || !sess.PassedTwoFactor {
		t.Fatalf("the session after the second step: %+v %v", sess, err)
	}
}

// Sign-out ends every session the browser sends and clears both the
// API's own cookie (no Domain) and the older mesedi.ai-wide one, each
// with the Domain and Path it was set with, so the browser drops both.
func TestSignOutClearsTheAPICookieAndTheOldOne(t *testing.T) {
	h, st, projectID, email := handoffFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	var raws []string
	for range 2 {
		raw, hash, err := MintSessionToken()
		if err != nil {
			t.Fatal(err)
		}
		if err := st.CreateSession(ctx, &store.Session{TokenHash: hash, UserID: email, ProjectID: projectID,
			CreatedAt: now, ExpiresAt: now.Add(SessionTTL), LastUsedAt: now}); err != nil {
			t.Fatal(err)
		}
		raws = append(raws, raw)
	}
	r := httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
	r.Host = "api.mesedi.ai"
	for _, raw := range raws {
		r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: raw})
	}
	rec := httptest.NewRecorder()
	h.HandleAuthLogout(rec, r)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("logout: %d", rec.Code)
	}
	own, withDomain := sessionCookies(rec)
	if len(own) != 1 || own[0].MaxAge >= 0 || own[0].Path != "/" || own[0].Value != "" || !own[0].HttpOnly || !own[0].Secure {
		t.Fatalf("the API's own cookie is not cleared: %+v", own)
	}
	if len(withDomain) != 1 || withDomain[0].Domain != legacySessionCookieDomain || withDomain[0].MaxAge >= 0 || withDomain[0].Path != "/" {
		t.Fatalf("the older mesedi.ai-wide cookie is not cleared: %+v", withDomain)
	}
	// The sessions are deleted in the background; wait for both.
	deadline := time.Now().Add(5 * time.Second)
	for {
		left, err := st.ListSessionsForUser(ctx, email, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		if len(left) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sign-out left %d of the browser's sessions", len(left))
		}
		time.Sleep(10 * time.Millisecond)
	}
}
