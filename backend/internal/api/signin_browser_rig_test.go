package api

// A rig for the tests of the last step of a sign-in. It serves the
// routes reached before there is a key through the chain the server
// puts them behind (NewPublicChain, inside SecurityHeaders), on SQLite
// or, when MESEDI_TEST_POSTGRES_DSN is set, on Postgres, with a person
// who owns a project, the mail the server would send, the log it
// writes, and browsers that keep cookies the way a browser does.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"

	"mesedi/backend/internal/dlp"
	"mesedi/backend/internal/mail"
	"mesedi/backend/internal/store"
)

const (
	rigSigninSecret = "signin-secret-for-the-rig"
	rigAPIHost      = "api.mesedi.ai"
	rigAPIOrigin    = "https://api.mesedi.ai"
	rigDashboard    = "https://app.mesedi.ai"
	rigNext         = "/login?status=sso-success&provider=google"
)

// linkMailer keeps the sign-in links the server would email.
type linkMailer struct {
	mail.NoopMailer
	links chan string
}

func (m *linkMailer) SendMagicLink(_ context.Context, in mail.MagicLinkInput) error {
	m.links <- in.SignInURL
	return nil
}

type signInRig struct {
	t       *testing.T
	h       *Handlers
	st      store.Store
	serve   http.Handler
	logs    *lockedLog
	mail    *linkMailer
	project string
	email   string
	// apiHost is the host browsers reach the API on, apiOrigin its
	// origin as a browser writes it, dashboard the dashboard's origin.
	apiHost   string
	apiOrigin string
	dashboard string
}

// newSignInRig builds the rig on the named database, as the hosted
// service is set up: dashboard app.mesedi.ai, API api.mesedi.ai.
func newSignInRig(t *testing.T, database string) *signInRig {
	t.Helper()
	g := &signInRig{t: t, logs: &lockedLog{}, apiHost: rigAPIHost, apiOrigin: rigAPIOrigin, dashboard: rigDashboard}
	if database == "postgres" {
		pg, err := store.OpenPostgres(os.Getenv("MESEDI_TEST_POSTGRES_DSN"), quietLogger())
		if err != nil {
			t.Fatal(err)
		}
		g.st = pg
	} else {
		sq, err := store.OpenSQLite(":memory:", quietLogger())
		if err != nil {
			t.Fatal(err)
		}
		g.st = sq
	}
	scanner, err := dlp.NewScanner(nil)
	if err != nil {
		t.Fatal(err)
	}
	g.mail = &linkMailer{links: make(chan string, 64)}
	g.h = &Handlers{
		Logger:            slog.New(slog.NewTextHandler(g.logs, nil)),
		Store:             g.st,
		HaltSubs:          NewHaltSubscribers(),
		DLPScanner:        scanner,
		Mailer:            g.mail,
		SigninSecret:      rigSigninSecret,
		DashboardURL:      rigDashboard,
		TOTPEncryptionKey: bytes.Repeat([]byte{7}, 32),
	}
	g.project, g.email = g.addAccount("owner")
	mux := http.NewServeMux()
	g.h.RegisterPublicRoutes(mux)
	g.serve = SecurityHeaders(NewPublicChain(quietLogger(), g.st)(mux))
	t.Cleanup(func() {
		g.h.DrainDispatches()
		_ = g.st.Close()
	})
	return g
}

// setUp moves the rig to another set-up: the host and origin browsers
// reach the API on, and the dashboard's address, configured ("set") as
// MESEDI_DASHBOARD_URL or left to the fallbacks.
func (g *signInRig) setUp(apiHost, apiOrigin, dashboard string, set bool) {
	g.t.Helper()
	g.apiHost, g.apiOrigin, g.dashboard = apiHost, apiOrigin, dashboard
	g.h.DashboardURL = dashboard
	if set {
		withDashboardAddress(g.t, dashboard)
	}
}

// addAccount creates a project owned by a new person and returns the
// project and the person's address. Both go when the test ends.
func (g *signInRig) addAccount(name string) (string, string) {
	g.t.Helper()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	project, email := "proj_signin_"+name+"_"+suffix, name+"-"+suffix+"@example.com"
	if err := g.st.CreateProject(context.Background(), &store.Project{
		ProjectID: project, Name: name, Tier: "hobby", OwnerEmail: email, CreatedAt: time.Now().UTC(),
	}); err != nil {
		g.t.Fatal(err)
	}
	g.t.Cleanup(func() {
		_, _ = g.st.DeleteSessionsByUserID(context.Background(), email)
		_ = g.st.DeleteProject(context.Background(), project)
	})
	return project, email
}

// do serves one request, from an address of its own: the limits on
// requests from one address outlive a test.
func (g *signInRig) do(r *http.Request) *httptest.ResponseRecorder {
	sent := preKeyRequestsSent.Add(1)
	r.RemoteAddr = fmt.Sprintf("10.%d.%d.%d:4000", sent>>16&255, sent>>8&255, sent&255)
	if r.Host == "example.com" {
		r.Host = g.apiHost
	}
	rec := httptest.NewRecorder()
	g.serve.ServeHTTP(rec, r)
	return rec
}

// server sends a call of the dashboard's server, which holds the
// sign-in secret, and returns the status and the decoded answer.
func (g *signInRig) server(method, path string, body map[string]string) (int, map[string]any) {
	g.t.Helper()
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			g.t.Fatal(err)
		}
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(payload))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(signinHeaderSecret, rigSigninSecret)
	rec := g.do(r)
	out := map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		g.t.Fatalf("%s %s answered %d with a body that is not JSON: %.200s", method, path, rec.Code, rec.Body.String())
	}
	return rec.Code, out
}

// signIn is the dashboard server's POST /signin, with whatever names
// the browser that began the sign-in. It returns the answer.
func (g *signInRig) signIn(email, source string, tie map[string]string) map[string]any {
	g.t.Helper()
	body := map[string]string{"email": email, "source": source}
	for k, v := range tie {
		body[k] = v
	}
	code, out := g.server(http.MethodPost, "/signin", body)
	if code != http.StatusCreated {
		g.t.Fatalf("signin: %d %v", code, out)
	}
	return out
}

// codeFor signs email in after Google or GitHub and returns the
// one-time code, tied to tie when it is not empty.
func (g *signInRig) codeFor(email, tie string) string {
	g.t.Helper()
	sent := map[string]string{}
	if tie != "" {
		sent["browser_tie"] = tie
	}
	code, _ := g.signIn(email, store.APIKeySourceSSOLogin, sent)["handoff_code"].(string)
	if !strings.HasPrefix(code, "handoff_") {
		g.t.Fatalf("signin returned no code")
	}
	return code
}

// emailedLink asks for a sign-in link the way the dashboard server does
// for a browser holding tie, and returns the token in the link mailed.
func (g *signInRig) emailedLink(email, tie string) string {
	g.t.Helper()
	body := map[string]string{"email": email}
	if tie != "" {
		body["browser_tie"] = tie
	}
	if code, out := g.server(http.MethodPost, "/magic-link/start", body); code != http.StatusAccepted {
		g.t.Fatalf("magic-link start: %d %v", code, out)
	}
	select {
	case link := <-g.mail.links:
		u, err := url.Parse(link)
		if err != nil || u.Query().Get("token") == "" {
			g.t.Fatalf("the mailed link %q holds no token: %v", link, err)
		}
		return u.Query().Get("token")
	case <-time.After(10 * time.Second):
		g.t.Fatal("no sign-in link was mailed")
		return ""
	}
}

// openedLink is what the dashboard server does when someone opens the
// emailed link: it checks the link and signs its person in, passing on
// what the check said about the browser that asked for the link. It
// returns the answer of POST /signin.
func (g *signInRig) openedLink(token string) map[string]any {
	g.t.Helper()
	code, verified := g.server(http.MethodGet, "/magic-link/verify?token="+url.QueryEscape(token), nil)
	if code != http.StatusOK {
		g.t.Fatalf("magic-link verify: %d %v", code, verified)
	}
	email, _ := verified["email"].(string)
	sent := map[string]string{}
	if h, _ := verified["browser_tie_hash"].(string); h != "" {
		sent["browser_tie_hash"] = h
	}
	return g.signIn(email, store.APIKeySourceMagicLink, sent)
}

// turnOnTwoStep gives email an authenticator secret and returns it.
func (g *signInRig) turnOnTwoStep(email string) string {
	g.t.Helper()
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "Mesedi", AccountName: email})
	if err != nil {
		g.t.Fatal(err)
	}
	sealed, err := encryptTOTPSecret(g.h.TOTPEncryptionKey, []byte(key.Secret()))
	if err != nil {
		g.t.Fatal(err)
	}
	if err := g.st.UpsertUserTOTP(context.Background(), &store.UserTOTP{UserID: email, SecretEncrypted: sealed}); err != nil {
		g.t.Fatal(err)
	}
	g.t.Cleanup(func() { _ = g.st.DeleteUserTOTP(context.Background(), email) })
	return key.Secret()
}

// secondStep finishes a paused sign-in with the authenticator's code
// and returns the one-time code.
func (g *signInRig) secondStep(paused map[string]any, secret string) string {
	g.t.Helper()
	pending, _ := paused["pending_2fa_token"].(string)
	if needs, _ := paused["needs_2fa"].(bool); !needs || pending == "" {
		g.t.Fatalf("the sign-in did not pause for the second step: %v\n%s", paused, g.logs.String())
	}
	digits, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		g.t.Fatal(err)
	}
	code, out := g.server(http.MethodPost, "/auth/2fa-verify", map[string]string{"pending_token": pending, "code": digits})
	if code != http.StatusOK {
		g.t.Fatalf("2fa-verify: %d %v", code, out)
	}
	handoff, _ := out["handoff_code"].(string)
	return handoff
}

// sessionsOf counts the live sessions of email.
func (g *signInRig) sessionsOf(email string) int {
	g.t.Helper()
	sessions, err := g.st.ListSessionsForUser(context.Background(), email, time.Now().UTC())
	if err != nil {
		g.t.Fatal(err)
	}
	return len(sessions)
}

// testBrowser is one browser: the cookies it holds for the API.
type testBrowser struct {
	g   *signInRig
	jar map[string]*http.Cookie
}

func (g *signInRig) newBrowser() *testBrowser {
	return &testBrowser{g: g, jar: map[string]*http.Cookie{}}
}

// send serves r with the browser's cookies and keeps the cookies the
// answer sets. A cookie is kept by name and Domain, as a browser keeps
// it, so clearing the older mesedi.ai-wide session cookie does not
// clear the API's own.
func (b *testBrowser) send(r *http.Request) *httptest.ResponseRecorder {
	for _, c := range b.jar {
		r.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	r.Header.Set("User-Agent", "rig-browser")
	rec := b.g.do(r)
	for _, c := range rec.Result().Cookies() {
		key := c.Name + "|" + c.Domain
		if c.MaxAge < 0 {
			delete(b.jar, key)
			continue
		}
		b.jar[key] = c
	}
	return rec
}

// cookie is the browser's cookie for the API's own address by the name
// the server gives it there, nil when it holds none.
func (b *testBrowser) cookie(name string) *http.Cookie {
	if c, ok := b.jar[name+"|"]; ok {
		return c
	}
	return b.jar[hostOnlyCookiePrefix+name+"|"]
}

// begin begins a sign-in from a dashboard page and returns the tie.
func (b *testBrowser) begin() string {
	b.g.t.Helper()
	rec := b.beginFrom(b.g.dashboard, "same-site")
	if rec.Code != http.StatusOK {
		b.g.t.Fatalf("begin: %d %s", rec.Code, rec.Body.String())
	}
	var out SignInBeginResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.BrowserTie == "" {
		b.g.t.Fatalf("begin answered %s: %v", rec.Body.String(), err)
	}
	return out.BrowserTie
}

// beginFrom sends the begin request as a page of origin would, with
// the mark the browser puts on it.
func (b *testBrowser) beginFrom(origin, fetchSite string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/auth/signin-begin", nil)
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if fetchSite != "" {
		r.Header.Set("Sec-Fetch-Site", fetchSite)
	}
	return b.send(r)
}

// arrive is the browser's visit to the last step of a sign-in.
func (b *testBrowser) arrive(code, next string) *httptest.ResponseRecorder {
	q := url.Values{}
	q.Set("code", code)
	if next != "" {
		q.Set("next", next)
	}
	r := httptest.NewRequest(http.MethodGet, "/auth/session-handoff?"+q.Encode(), nil)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	r.Header.Set("Sec-Fetch-Mode", "navigate")
	return b.send(r)
}

// follow goes where rec redirects, when that is on the API.
func (b *testBrowser) follow(from string, rec *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	b.g.t.Helper()
	base, _ := url.Parse(b.g.apiOrigin + from)
	to, err := base.Parse(rec.Header().Get("Location"))
	if err != nil || rec.Code != http.StatusSeeOther {
		b.g.t.Fatalf("no redirect to follow: %d %q %v", rec.Code, rec.Header().Get("Location"), err)
	}
	if to.Scheme+"://"+to.Host != b.g.apiOrigin {
		b.g.t.Fatalf("the redirect leaves the API: %s", to)
	}
	r := httptest.NewRequest(http.MethodGet, to.RequestURI(), nil)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	r.Header.Set("Sec-Fetch-Mode", "navigate")
	return b.send(r)
}

// openPage opens the page that asks before a sign-in continues.
func (b *testBrowser) openPage(next string) *httptest.ResponseRecorder {
	q := url.Values{}
	if next != "" {
		q.Set("next", next)
	}
	r := httptest.NewRequest(http.MethodGet, "/auth/session-handoff/confirm?"+q.Encode(), nil)
	return b.send(r)
}

// pressAs sends one of the page's buttons as a page of origin would,
// with the mark the browser puts on it.
func (b *testBrowser) pressAs(origin, fetchSite, choice, pageToken, next string) *httptest.ResponseRecorder {
	form := url.Values{}
	form.Set("choice", choice)
	form.Set("page", pageToken)
	form.Set("next", next)
	r := httptest.NewRequest(http.MethodPost, "/auth/session-handoff/confirm", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if fetchSite != "" {
		r.Header.Set("Sec-Fetch-Site", fetchSite)
	}
	return b.send(r)
}

// press presses a button on the page itself.
func (b *testBrowser) press(choice, pageToken, next string) *httptest.ResponseRecorder {
	return b.pressAs(b.g.apiOrigin, "same-origin", choice, pageToken, next)
}

// sessionOwner is the person the browser's session cookie signs in,
// and whether that session passed the second step. Empty with no
// session.
func (b *testBrowser) sessionOwner() (string, bool) {
	b.g.t.Helper()
	c := b.cookie(SessionCookieName)
	if c == nil {
		return "", false
	}
	sess, err := b.g.st.GetSessionByTokenHash(context.Background(), HashSessionToken(c.Value))
	if err != nil {
		return "", false
	}
	return sess.UserID, sess.PassedTwoFactor
}

var pageTokenInput = regexp.MustCompile(`name="page" value="([0-9a-f]{64})"`)

// pageTokenOf reads the value the page's form carries.
func pageTokenOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	m := pageTokenInput.FindStringSubmatch(rec.Body.String())
	if rec.Code != http.StatusOK || m == nil {
		t.Fatalf("not the page that asks before a sign-in continues: %d %.300s", rec.Code, rec.Body.String())
	}
	return m[1]
}

// askedOn sends the browser to the last step with code, checks that it
// was not signed in and was sent to the page, opens the page and
// returns it.
func (b *testBrowser) askedOn(code, next string) *httptest.ResponseRecorder {
	b.g.t.Helper()
	before := b.cookie(SessionCookieName)
	rec := b.arrive(code, next)
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), signInConfirmPath) {
		b.g.t.Fatalf("want a redirect to the page that asks, got %d to %q", rec.Code, rec.Header().Get("Location"))
	}
	if strings.Contains(rec.Header().Get("Location"), code) {
		b.g.t.Fatalf("the address of the page holds the code: %q", rec.Header().Get("Location"))
	}
	if b.cookie(SessionCookieName) != before {
		b.g.t.Fatalf("arriving changed the browser's session cookie")
	}
	return b.follow("/auth/session-handoff", rec)
}

// landedSignedIn checks that rec sent the browser into the dashboard at
// next, signed in as email, with a session that did or did not pass the
// second step.
func (b *testBrowser) landedSignedIn(rec *httptest.ResponseRecorder, next, email string, twoStep bool) {
	b.g.t.Helper()
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != b.g.dashboard+next {
		b.g.t.Fatalf("want 303 to %s, got %d to %q: %.200s", b.g.dashboard+next, rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	owner, passed := b.sessionOwner()
	if owner != email || passed != twoStep {
		b.g.t.Fatalf("signed in as %q (second step passed: %v), want %q (%v)", owner, passed, email, twoStep)
	}
}

// sentToSignInWith checks that rec sent the browser to the dashboard's
// sign-in page with the reason given, and set no session cookie.
func (b *testBrowser) sentToSignInWith(rec *httptest.ResponseRecorder, reason string) {
	b.g.t.Helper()
	want := b.g.dashboard + "/login?status=sso-error&reason=" + reason
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != want {
		b.g.t.Fatalf("want 303 to %s, got %d to %q: %.200s", want, rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if own, _ := sessionCookies(rec); len(own) != 0 {
		b.g.t.Fatalf("a refused request set a session cookie: %+v", own)
	}
}

// keep puts a cookie in the browser as if the API had set it for its
// own address under the name it uses there.
func (b *testBrowser) keep(name, value string) {
	full := signInCookieName(b.requestShape(), name)
	b.jar[full+"|"] = &http.Cookie{Name: full, Value: value}
}

// keepNamed puts a cookie in the browser under exactly this name.
func (b *testBrowser) keepNamed(name, value string) {
	b.jar[name+"|"] = &http.Cookie{Name: name, Value: value}
}

// requestShape is a request to the API's host, for the helpers that
// depend on the host alone.
func (b *testBrowser) requestShape() *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Host = b.g.apiHost
	return r
}

// untiedCodeIssuedAt saves a code for email, tied to no browser, as if
// it had been issued at the given time, and returns it.
func (g *signInRig) untiedCodeIssuedAt(email, project string, at time.Time) string {
	g.t.Helper()
	code, _, err := g.h.issueSessionHandoffCode(httptest.NewRequest(http.MethodPost, "/signin", nil), email, project, false, "", at)
	if err != nil {
		g.t.Fatal(err)
	}
	return code
}
