package api

// The tie between a sign-in and the browser that began it: who is given
// one, what the browser keeps, and what counts as a tie.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mesedi/backend/internal/store"
)

// Only a page of the dashboard is given a tie. A page of another site,
// or of a sibling address the CORS list lets call the API, gets 403,
// no cookie and no tie: with a person's tie, a sign-in to someone
// else's account could be tied to that person's browser.
func TestATieIsGivenToTheDashboardsPagesAlone(t *testing.T) {
	g := newSignInRig(t, "sqlite")
	for _, m := range []marks{
		{origin: attackerOrigin, site: "cross-site"},
		{origin: "https://mesedi.ai", site: "same-site"},
		{origin: "https://status.mesedi.ai", site: "same-site"},
		{origin: "http://localhost:3000", site: "cross-site"},
		{origin: attackerOrigin, site: ""},
		{origin: "null", site: "cross-site"},
	} {
		b := g.newBrowser()
		rec := b.beginFrom(m.origin, m.site)
		if rec.Code != http.StatusForbidden || len(rec.Result().Cookies()) != 0 || strings.Contains(rec.Body.String(), signInTiePrefix) {
			t.Fatalf("begin from %+v: %d, cookies %v, body %s; want 403 and nothing", m, rec.Code, rec.Result().Cookies(), rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), rigDashboard) {
			t.Fatalf("the refusal does not say which pages may begin a sign-in: %s", rec.Body.String())
		}
	}

	// The dashboard's page, as a browser marks its request, and as an
	// older browser that sends Origin alone marks it.
	for _, m := range []marks{{origin: rigDashboard, site: "same-site"}, {origin: rigDashboard, site: ""}} {
		rec := g.newBrowser().beginFrom(m.origin, m.site)
		if rec.Code != http.StatusOK {
			t.Fatalf("begin from the dashboard %+v: %d %s", m, rec.Code, rec.Body.String())
		}
		// The page can read the answer, with the cookie set: the
		// answer names the dashboard's origin and allows credentials.
		if rec.Header().Get("Access-Control-Allow-Origin") != rigDashboard || rec.Header().Get("Access-Control-Allow-Credentials") != "true" {
			t.Fatalf("the dashboard's page could not read the answer: %v", rec.Header())
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("the answer may be kept: Cache-Control %q", rec.Header().Get("Cache-Control"))
		}
	}
}

// In local development with nothing configured the local dashboards may
// begin a sign-in at the API on this machine, and only there. With the
// dashboard configured, that origin alone may.
func TestWhichDashboardMayBeginASignInInEachSetUp(t *testing.T) {
	local := newSignInRig(t, "sqlite")
	local.setUp("localhost:8080", "http://localhost:8080", "http://localhost:3000", false)
	if rec := local.newBrowser().beginFrom("http://localhost:3000", "same-site"); rec.Code != http.StatusOK {
		t.Fatalf("the local dashboard at the local API: %d %s", rec.Code, rec.Body.String())
	}
	if rec := local.newBrowser().beginFrom(attackerOrigin, "cross-site"); rec.Code != http.StatusForbidden {
		t.Fatalf("another site at the local API: %d", rec.Code)
	}

	own := newSignInRig(t, "sqlite")
	own.setUp("mesedi-api.example.net", "https://mesedi-api.example.net", "https://dash.example.org", true)
	if rec := own.newBrowser().beginFrom("https://dash.example.org", "cross-site"); rec.Code != http.StatusOK {
		t.Fatalf("the configured dashboard: %d %s", rec.Code, rec.Body.String())
	}
	for _, origin := range []string{rigDashboard, "http://localhost:3000", attackerOrigin} {
		if rec := own.newBrowser().beginFrom(origin, "cross-site"); rec.Code != http.StatusForbidden {
			t.Fatalf("%s at a server with its own dashboard configured: %d", origin, rec.Code)
		}
	}
}

// A browser keeps one secret: beginning again gives the same tie and
// keeps the cookie for another SignInTieTTL, so two sign-ins begun in
// one browser, in two tabs, do not undo each other. A cookie that is
// not a secret this server wrote is replaced.
func TestBeginningAgainKeepsTheBrowsersTie(t *testing.T) {
	g := newSignInRig(t, "sqlite")
	b := g.newBrowser()
	first := b.begin()
	kept := b.cookie(signInTieCookieName)
	if SignInTieTTL != 30*time.Minute || kept.MaxAge != 1800 {
		t.Fatalf("the tie cookie lasts %d seconds and the tie %s, want 1800 seconds and 30 minutes", kept.MaxAge, SignInTieTTL)
	}
	if !validSignInSecret(kept.Value, signInTieSecretPrefix) || first != signInTieFromSecret(kept.Value) {
		t.Fatalf("the cookie %q does not hold the secret of the tie %q", kept.Value, first)
	}
	if second := b.begin(); second != first || b.cookie(signInTieCookieName).Value != kept.Value {
		t.Fatal("beginning again changed the browser's tie")
	}
	if other := g.newBrowser().begin(); other == first {
		t.Fatal("two browsers were given one tie")
	}

	for _, bad := range []string{"x", "tiesecret_", "tiesecret_" + strings.Repeat("!", 43), first} {
		stale := g.newBrowser()
		stale.keep(signInTieCookieName, bad)
		tie := stale.begin()
		if got := stale.cookie(signInTieCookieName).Value; got == bad || tie != signInTieFromSecret(got) {
			t.Fatalf("a cookie holding %q was kept as the secret", bad)
		}
	}
}

// Beginning a sign-in is a POST and nothing else.
func TestBeginIsAPost(t *testing.T) {
	g := newSignInRig(t, "sqlite")
	rec := g.do(httptest.NewRequest(http.MethodGet, "/auth/signin-begin", nil))
	if rec.Code != http.StatusMethodNotAllowed || len(rec.Result().Cookies()) != 0 {
		t.Fatalf("GET /auth/signin-begin: %d with cookies %v", rec.Code, rec.Result().Cookies())
	}
}

func TestWhatCountsAsATie(t *testing.T) {
	secret, err := newSignInSecret(signInTieSecretPrefix)
	if err != nil {
		t.Fatal(err)
	}
	other, err := newSignInSecret(signInTieSecretPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if secret == other || !validSignInSecret(secret, signInTieSecretPrefix) || validSignInSecret(secret, signInConfirmPrefix) {
		t.Fatalf("secrets: %q %q", secret, other)
	}
	for _, bad := range []string{"", signInTieSecretPrefix, secret + "A", secret[:len(secret)-1], strings.TrimPrefix(secret, signInTieSecretPrefix),
		signInTieSecretPrefix + strings.Repeat("=", 43), signInTieSecretPrefix + strings.Repeat("+", 43)} {
		if validSignInSecret(bad, signInTieSecretPrefix) {
			t.Fatalf("%q was taken as a secret", bad)
		}
	}

	tie := signInTieFromSecret(secret)
	if tie != signInTieFromSecret(secret) || tie == signInTieFromSecret(other) || !strings.HasPrefix(tie, signInTiePrefix) || strings.Contains(tie, secret) {
		t.Fatalf("tie %q", tie)
	}
	hash := hashSignInTie(tie)
	if !isSHA256Hex(hash) || hash != hashSHA256Hex(tie) || hash == strings.TrimPrefix(tie, signInTiePrefix) {
		t.Fatalf("hash %q of tie %q", hash, tie)
	}
	for _, bad := range []string{"", "tie_", strings.TrimPrefix(tie, signInTiePrefix), tie + "0", tie[:len(tie)-1], strings.ToUpper(tie), "tie_" + strings.Repeat("z", 64), secret} {
		if got := hashSignInTie(bad); got != "" {
			t.Fatalf("%q was taken as a tie and hashed to %q", bad, got)
		}
	}
	for _, c := range []struct {
		v    string
		want bool
	}{{strings.Repeat("a", 64), true}, {strings.Repeat("0", 64), true}, {strings.Repeat("A", 64), false},
		{strings.Repeat("a", 63), false}, {strings.Repeat("a", 65), false}, {strings.Repeat("g", 64), false}, {"", false}} {
		if isSHA256Hex(c.v) != c.want {
			t.Fatalf("isSHA256Hex(%q) = %v", c.v, !c.want)
		}
	}

	// The tie itself comes first; the hash an emailed link carried is
	// taken only without one; anything else is no tie.
	linkHash := hashSHA256Hex("the tie of the browser that asked for the link")
	for _, c := range []struct{ tie, hash, want string }{
		{tie, "", hash},
		{tie, linkHash, hash},
		{"", linkHash, linkHash},
		{"not a tie", linkHash, linkHash},
		{"", "", ""},
		{"", "short", ""},
		{"", strings.ToUpper(linkHash), ""},
		{"not a tie", "not a hash", ""},
	} {
		if got := signInTieHashFrom(c.tie, c.hash); got != c.want {
			t.Fatalf("signInTieHashFrom(%q, %q) = %q, want %q", c.tie, c.hash, got, c.want)
		}
	}

	ticket, err := newSignInSecret(signInConfirmPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if token := signInConfirmPageToken(ticket); !isSHA256Hex(token) || token == hashSHA256Hex(ticket) || token == signInConfirmPageToken(secret) {
		t.Fatalf("page token %q", token)
	}
}

// The cookies of the last step carry the host-only prefix wherever they
// are Secure, and neither on a loopback address, where the API is plain
// http and a Secure cookie would not be kept.
func TestTheSignInCookiesAreForTheHostAlone(t *testing.T) {
	for _, c := range []struct {
		host   string
		secure bool
	}{{"api.mesedi.ai", true}, {"mesedi-api.example.net:8443", true}, {"localhost:8080", false}, {"127.0.0.1:8080", false}, {"[::1]:8080", false}} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host = c.host
		set := signInCookie(r, signInTieCookieName, "v", 60)
		wantName := signInTieCookieName
		if c.secure {
			wantName = hostOnlyCookiePrefix + signInTieCookieName
		}
		if set.Name != wantName || signInCookieName(r, signInTieCookieName) != wantName || set.Secure != c.secure ||
			set.Domain != "" || set.Path != "/" || !set.HttpOnly || set.SameSite != http.SameSiteLaxMode || set.MaxAge != 60 {
			t.Fatalf("on %s: %+v", c.host, set)
		}
		r.AddCookie(&http.Cookie{Name: wantName, Value: "kept"})
		if got := signInCookieValue(r, signInTieCookieName); got != "kept" {
			t.Fatalf("on %s the cookie reads %q", c.host, got)
		}
		if cleared := signInCookie(r, signInTieCookieName, "", -1); cleared.MaxAge != -1 || cleared.Name != wantName || cleared.Expires.IsZero() {
			t.Fatalf("on %s clearing: %+v", c.host, cleared)
		}
	}
}

// The answer of begin is the tie and nothing else about the browser.
func TestBeginAnswersWithTheTieAndNotTheSecret(t *testing.T) {
	g := newSignInRig(t, "sqlite")
	b := g.newBrowser()
	rec := b.beginFrom(rigDashboard, "same-site")
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	secret := b.cookie(signInTieCookieName).Value
	if len(out) != 2 || out["ok"] != true || out["browser_tie"] != signInTieFromSecret(secret) || strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("begin answered %s", rec.Body.String())
	}
	if strings.Contains(g.logs.String(), secret) || strings.Contains(g.logs.String(), signInTieFromSecret(secret)) {
		t.Fatal("begin wrote the secret or the tie to the log")
	}
}

// A browser began a sign-in only when the secret in its own cookie
// gives the tie the code keeps. A code with no tie was begun by no
// browser, whatever the browser holds.
func TestWhichBrowserBeganASignIn(t *testing.T) {
	secret, err := newSignInSecret(signInTieSecretPrefix)
	if err != nil {
		t.Fatal(err)
	}
	other, err := newSignInSecret(signInTieSecretPrefix)
	if err != nil {
		t.Fatal(err)
	}
	tied := &store.SessionHandoffCode{BrowserTieHash: hashSignInTie(signInTieFromSecret(secret))}
	with := func(value string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/auth/session-handoff", nil)
		r.Host = "api.mesedi.ai"
		if value != "" {
			r.AddCookie(&http.Cookie{Name: hostOnlyCookiePrefix + signInTieCookieName, Value: value})
		}
		return r
	}
	if got := signInTieSecret(with(secret)); got != secret {
		t.Fatalf("the browser's secret reads %q", got)
	}
	if got := signInTieSecret(with("not a secret")); got != "" {
		t.Fatalf("%q was read as a secret", got)
	}
	if !beganByThisBrowser(with(secret), tied) {
		t.Fatal("the browser that holds the secret did not count as the one that began the sign-in")
	}
	for name, r := range map[string]*http.Request{
		"no cookie":                    with(""),
		"another browser's secret":     with(other),
		"the tie in place of a secret": with(signInTieFromSecret(secret)),
		"the stored hash":              with(tied.BrowserTieHash),
	} {
		if beganByThisBrowser(r, tied) {
			t.Fatalf("%s counted as the browser that began the sign-in", name)
		}
	}
	for _, r := range []*http.Request{with(secret), with(""), with("not a secret")} {
		if beganByThisBrowser(r, &store.SessionHandoffCode{}) {
			t.Fatal("a code with no tie was matched to a browser")
		}
	}
}

// The ticket is read only when it is one this server wrote, clearing it
// expires the cookie under the name the browser holds it by, and every
// answer of the page forbids keeping, passing on and framing.
func TestTheTicketCookieAndThePagesHeaders(t *testing.T) {
	ticket, err := newSignInSecret(signInConfirmPrefix)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/auth/session-handoff/confirm", nil)
	r.Host = "api.mesedi.ai"
	if got := signInConfirmTicket(r); got != "" {
		t.Fatalf("a ticket %q was read from a request with none", got)
	}
	r.AddCookie(&http.Cookie{Name: hostOnlyCookiePrefix + signInConfirmCookieName, Value: ticket})
	if got := signInConfirmTicket(r); got != ticket {
		t.Fatalf("the ticket reads %q", got)
	}
	bad := httptest.NewRequest(http.MethodGet, "/auth/session-handoff/confirm", nil)
	bad.Host = "api.mesedi.ai"
	bad.AddCookie(&http.Cookie{Name: hostOnlyCookiePrefix + signInConfirmCookieName, Value: "handoff_" + strings.TrimPrefix(ticket, signInConfirmPrefix)})
	if got := signInConfirmTicket(bad); got != "" {
		t.Fatalf("a one-time code was read as a ticket: %q", got)
	}

	rec := httptest.NewRecorder()
	clearSignInConfirmCookie(rec, r)
	cleared := rec.Result().Cookies()
	if len(cleared) != 1 || cleared[0].Name != hostOnlyCookiePrefix+signInConfirmCookieName || cleared[0].MaxAge != -1 || cleared[0].Value != "" || !cleared[0].Secure || cleared[0].Path != "/" {
		t.Fatalf("clearing the ticket set %+v", cleared)
	}

	rec = httptest.NewRecorder()
	signInConfirmHeaders(rec)
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Referrer-Policy") != "same-origin" || rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("the page's headers: %v", rec.Header())
	}
}
