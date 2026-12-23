package api

// A request that would change something, sent with the session cookie,
// is accepted only from the dashboard's own pages. These tests send the
// requests a page on a sibling address can make a signed-in browser
// send, and hold them to 403 with nothing created, while the dashboard,
// a program that is not a browser and a request with an API key keep
// working.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mesedi/backend/internal/mail"
	"mesedi/backend/internal/store"
)

// withDashboardAddress sets the configured dashboard address for one
// test, as the server does at start, and puts the earlier one back.
func withDashboardAddress(t *testing.T, rawURL string) {
	t.Helper()
	prev := dashboardOrigin.Load()
	t.Cleanup(func() {
		dashboardOrigin.Store(prev)
		setCookieOrigins(prev)
	})
	if err := AllowDashboardOrigin(rawURL); err != nil {
		t.Fatalf("dashboard address %q: %v", rawURL, err)
	}
}

// marks are what a browser adds to a request and a page cannot change.
type marks struct {
	origin string // the Origin header, "" for none
	site   string // the Sec-Fetch-Site header, "" for none
}

// cookieFixture is the signed-in chain over the real routes, with one
// person signed in.
type cookieFixture struct {
	t       *testing.T
	st      *store.SQLiteStore
	h       *Handlers
	private http.Handler
	public  http.Handler
	cookie  string // the session cookie's value
	hash    string // its stored hash
	key     string // an admin API key of the same project
}

const (
	cookieTestProject = "proj_roles"
	cookieTestPerson  = "owner@example.test"
)

func newCookieFixture(t *testing.T) *cookieFixture {
	t.Helper()
	st := openRolesStoreOwned(t, cookieTestPerson)
	h := &Handlers{Logger: quietLogger(), Store: st, HaltSubs: NewHaltSubscribers(), Mailer: mail.NoopMailer{}}
	t.Cleanup(h.DrainDispatches)
	privateMux, publicMux := http.NewServeMux(), http.NewServeMux()
	h.RegisterRoutes(privateMux)
	h.RegisterPublicRoutes(publicMux)
	f := &cookieFixture{t: t, st: st, h: h, private: NewAuthChain(quietLogger(), st, nil)(privateMux), public: publicMux}
	f.cookie, f.hash = f.signIn()
	rawKey, keyHash, prefix, err := MintAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateAPIKey(context.Background(), &store.APIKey{KeyID: "key_cookie_admin", ProjectID: cookieTestProject,
		KeyHash: keyHash, KeyPrefix: prefix, Role: apiKeyRoleAdmin, UserID: cookieTestPerson}); err != nil {
		t.Fatal(err)
	}
	f.key = rawKey
	return f
}

// signIn opens a session for the person and returns its cookie value
// and stored hash.
func (f *cookieFixture) signIn() (raw, hash string) {
	f.t.Helper()
	raw, hash, err := MintSessionToken()
	if err != nil {
		f.t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := f.st.CreateSession(context.Background(), &store.Session{TokenHash: hash, UserID: cookieTestPerson,
		ProjectID: cookieTestProject, CreatedAt: now, ExpiresAt: now.Add(SessionTTL), LastUsedAt: now}); err != nil {
		f.t.Fatal(err)
	}
	return raw, hash
}

// request is one request as a browser or a program would send it.
type request struct {
	method, path, body string
	host               string // the API's address as the sender wrote it
	marks              marks
	cookie             bool // send the session cookie
	bearer             bool // send the API key
}

func (f *cookieFixture) send(handler http.Handler, q request) *httptest.ResponseRecorder {
	f.t.Helper()
	r := httptest.NewRequest(q.method, q.path, strings.NewReader(q.body))
	r.Host = q.host
	// What a page can send across origins with no preflight.
	r.Header.Set("Content-Type", "text/plain;charset=UTF-8")
	if q.marks.origin != "" {
		r.Header.Set("Origin", q.marks.origin)
	}
	if q.marks.site != "" {
		r.Header.Set("Sec-Fetch-Site", q.marks.site)
	}
	if q.cookie {
		r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: f.cookie})
	}
	if q.bearer {
		r.Header.Set("Authorization", "Bearer "+f.key)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, r)
	return rec
}

// made counts what the three requests would have created.
func (f *cookieFixture) made() (invites, keys, webhooks int) {
	f.t.Helper()
	ctx := context.Background()
	inv, err := f.st.ListOrganizationInvites(ctx, "org_roles", false)
	if err != nil {
		f.t.Fatal(err)
	}
	ks, err := f.st.ListAPIKeysForProject(ctx, cookieTestProject)
	if err != nil {
		f.t.Fatal(err)
	}
	wh, err := f.st.ListProjectWebhooksForProject(ctx, cookieTestProject)
	if err != nil {
		f.t.Fatal(err)
	}
	return len(inv), len(ks), len(wh)
}

// The three requests that gave a page on a sibling address an admin
// invite, an admin key and a webhook.
var forgedRequests = []request{
	{method: http.MethodPost, path: "/me/organization/invites", body: `{"email":"attacker@evil.example","role":"admin"}`},
	{method: http.MethodPost, path: "/api-keys", body: `{"name":"x","role":"admin"}`},
	{method: http.MethodPost, path: "/webhooks", body: `{"url":"https://evil.example/hook","name":"x"}`},
}

const (
	cloudAPI       = "api.mesedi.ai"
	cloudDashboard = "https://app.mesedi.ai"
)

// Sent with the session cookie from the status page, the marketing
// site, another site, or a page with no origin at all, each of the three
// requests is refused with 403 and creates nothing: whichever of the
// two marks the browser sent.
func TestAPageThatIsNotTheDashboardCannotActWithTheCookie(t *testing.T) {
	withDashboardAddress(t, cloudDashboard)
	f := newCookieFixture(t)
	invites, keys, webhooks := f.made()
	from := map[string]marks{ // max: the senders below
		"the status page, by its origin (an older browser)": {origin: "https://status.mesedi.ai"},
		"the status page, marked same-site":                 {origin: "https://status.mesedi.ai", site: "same-site"},
		"the status page, marked same-site with no origin":  {site: "same-site"},
		"the marketing site":                                {origin: "https://mesedi.ai", site: "same-site"},
		"another site":                                      {origin: "https://evil.example", site: "cross-site"},
		"another site, marked cross-site with no origin":    {site: "cross-site"},
		"a page with no origin (a sandboxed frame, a file)": {origin: "null"},
		"a page with no origin, marked cross-site":          {origin: "null", site: "cross-site"},
		"the API's own name on another scheme and port":     {origin: "http://api.mesedi.ai:8080", site: "same-site"},
		"a preview deployment the CORS list allows":         {origin: "https://mesedi-web.example.workers.dev", site: "cross-site"},
	}
	for who, m := range from {
		for _, q := range forgedRequests {
			q.host, q.marks, q.cookie = cloudAPI, m, true
			rec := f.send(f.private, q)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "a page that is not the dashboard") ||
				!strings.Contains(rec.Body.String(), cloudDashboard) {
				t.Errorf("%s %s from %s: %d %s; want 403 saying it did not come from the dashboard", q.method, q.path, who, rec.Code, rec.Body.String())
			}
		}
	}
	if i, k, w := f.made(); i != invites || k != keys || w != webhooks {
		t.Errorf("refused requests still created something: invites %d to %d, keys %d to %d, webhooks %d to %d",
			invites, i, keys, k, webhooks, w)
	}
	// The other methods that change something are held to the same rule.
	for _, q := range []request{
		{method: http.MethodPut, path: "/me/api-key-policy", body: `{"may_weaken_monitoring":true}`},
		{method: http.MethodPatch, path: "/project/name", body: `{"name":"taken over"}`},
		{method: http.MethodDelete, path: "/api-keys/key_cookie_admin"},
	} {
		q.host, q.marks, q.cookie = cloudAPI, marks{origin: "https://status.mesedi.ai", site: "same-site"}, true
		if rec := f.send(f.private, q); rec.Code != http.StatusForbidden {
			t.Errorf("%s %s from the status page: %d %s; want 403", q.method, q.path, rec.Code, rec.Body.String())
		}
	}
	if _, k, _ := f.made(); k != keys {
		t.Errorf("a refused DELETE removed a key: %d to %d", keys, k)
	}
}

// From the dashboard's own origin, and from a program that sends neither
// mark, the same three requests go through and create what they ask for.
func TestTheDashboardAndProgramsKeepActingWithTheCookie(t *testing.T) {
	withDashboardAddress(t, cloudDashboard)
	senders := map[string]marks{ // max: the senders below
		"the dashboard, marked same-site":              {origin: cloudDashboard, site: "same-site"},
		"the dashboard, by its origin (older browser)": {origin: cloudDashboard},
		"a program that is not a browser":              {},
		"a page on the API's own address":              {origin: "https://" + cloudAPI, site: "same-origin"},
		"the person, from the address bar":             {site: "none"},
	}
	for who, m := range senders {
		t.Run(who, func(t *testing.T) {
			f := newCookieFixture(t)
			invites, keys, webhooks := f.made()
			for _, q := range forgedRequests {
				q.host, q.marks, q.cookie = cloudAPI, m, true
				if rec := f.send(f.private, q); rec.Code < 200 || rec.Code > 299 {
					t.Errorf("%s %s: %d %s; want it to go through", q.method, q.path, rec.Code, rec.Body.String())
				}
			}
			if i, k, w := f.made(); i != invites+1 || k != keys+1 || w != webhooks+1 {
				t.Errorf("want one more invite, key and webhook; got invites %d to %d, keys %d to %d, webhooks %d to %d",
					invites, i, keys, k, webhooks, w)
			}
		})
	}
}

// A request with an API key is not touched, whatever page it says it is
// from, with or without the cookie beside it; and a read with the cookie
// is not either.
func TestAnAPIKeyAndAReadAreNotHeldToTheDashboard(t *testing.T) {
	withDashboardAddress(t, cloudDashboard)
	f := newCookieFixture(t)
	_, _, webhooks := f.made()
	foreign := marks{origin: "https://status.mesedi.ai", site: "same-site"}
	for i, withCookie := range []bool{false, true} {
		q := forgedRequests[2]
		q.host, q.marks, q.bearer, q.cookie = cloudAPI, foreign, true, withCookie
		if rec := f.send(f.private, q); rec.Code < 200 || rec.Code > 299 {
			t.Errorf("POST /webhooks with an API key (cookie beside it: %v) and another page's origin: %d %s; want it to go through",
				withCookie, rec.Code, rec.Body.String())
		}
		if _, _, w := f.made(); w != webhooks+i+1 {
			t.Errorf("the request with an API key made no webhook (%d, want %d)", w, webhooks+i+1)
		}
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		q := request{method: method, path: "/api-keys", host: cloudAPI, marks: foreign, cookie: true}
		if rec := f.send(f.private, q); rec.Code != http.StatusOK {
			t.Errorf("%s /api-keys with the cookie from another page: %d; reads are not refused", method, rec.Code)
		}
	}
}

// Sign-out from another page is refused: the session goes on and no
// cookie is cleared. From the dashboard, and from a program, it works as
// before.
func TestAnotherPageCannotSignThePersonOut(t *testing.T) {
	withDashboardAddress(t, cloudDashboard)
	f := newCookieFixture(t)
	ctx := context.Background()
	logout := request{method: http.MethodPost, path: "/auth/logout", host: cloudAPI, cookie: true}
	for who, m := range map[string]marks{ // max: the senders below
		"the status page":                {origin: "https://status.mesedi.ai", site: "same-site"},
		"the status page, by its origin": {origin: "https://status.mesedi.ai"},
		"another site":                   {origin: "https://evil.example", site: "cross-site"},
		"a page with no origin":          {origin: "null"},
	} {
		for _, withCookie := range []bool{true, false} {
			q := logout
			q.marks, q.cookie = m, withCookie
			rec := f.send(f.public, q)
			if rec.Code != http.StatusForbidden || len(rec.Result().Cookies()) != 0 {
				t.Errorf("sign-out from %s (cookie sent: %v): %d with %d cookies set; want 403 and no cookie cleared",
					who, withCookie, rec.Code, len(rec.Result().Cookies()))
			}
		}
	}
	// A session is ended in the background; give a wrongly started one
	// time to land before looking.
	time.Sleep(150 * time.Millisecond)
	if _, err := f.st.GetSessionByTokenHash(ctx, f.hash); err != nil {
		t.Fatalf("a refused sign-out ended the session: %v", err)
	}

	for who, m := range map[string]marks{ // max: the senders below
		"the dashboard": {origin: cloudDashboard, site: "same-site"},
		"a program":     {},
	} {
		f.cookie, f.hash = f.signIn()
		q := logout
		q.marks = m
		rec := f.send(f.public, q)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("sign-out from %s: %d %s; want 204", who, rec.Code, rec.Body.String())
		}
		if own, _ := sessionCookies(rec); len(own) != 1 || own[0].MaxAge >= 0 {
			t.Errorf("sign-out from %s did not clear the cookie: %+v", who, own)
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := f.st.GetSessionByTokenHash(ctx, f.hash); err != nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("sign-out from %s left the session", who)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// Which pages count as the dashboard, in each way a server is run:
// Mesedi Cloud, a self-hosted server with its dashboard address set, and
// local development with nothing set.
func TestWhichPagesMayActWithTheCookieInEachSetup(t *testing.T) {
	const (
		allowed = http.StatusOK
		refused = http.StatusForbidden
	)
	cases := []struct {
		setup     string
		dashboard string // MESEDI_DASHBOARD_URL
		api       string // the address the browser reached the API on
		origin    string
		site      string
		want      int
	}{
		{"Mesedi Cloud", cloudDashboard, cloudAPI, cloudDashboard, "same-site", allowed},
		{"Mesedi Cloud", cloudDashboard, cloudAPI, "https://status.mesedi.ai", "same-site", refused},
		{"Mesedi Cloud", cloudDashboard, cloudAPI, "https://mesedi.ai", "same-site", refused},
		{"Mesedi Cloud", cloudDashboard, cloudAPI, "https://www.mesedi.ai", "same-site", refused},
		{"Mesedi Cloud", cloudDashboard, cloudAPI, "https://evil.example", "cross-site", refused},
		{"Mesedi Cloud", cloudDashboard, cloudAPI, "http://app.mesedi.ai", "same-site", refused},
		{"Mesedi Cloud", cloudDashboard, cloudAPI, "http://localhost:3000", "cross-site", refused},

		{"Mesedi Cloud with no address set", "", cloudAPI, cloudDashboard, "same-site", allowed},
		{"Mesedi Cloud with no address set", "", cloudAPI, "https://status.mesedi.ai", "same-site", refused},
		{"Mesedi Cloud with no address set", "", cloudAPI, "https://mesedi.ai", "same-site", refused},
		{"Mesedi Cloud with no address set", "", cloudAPI, "http://localhost:3000", "cross-site", refused},
		{"Mesedi Cloud with no address set", "", cloudAPI, "http://127.0.0.1:3000", "cross-site", refused},

		{"self-hosted with Compose", "http://localhost:3000", "localhost:8080", "http://localhost:3000", "same-site", allowed},
		{"self-hosted with Compose", "http://localhost:3000", "localhost:8080", "http://localhost:3000", "", allowed},
		{"self-hosted with Compose", "http://localhost:3000", "localhost:8080", "http://localhost:3001", "same-site", refused},
		{"self-hosted with Compose", "http://localhost:3000", "localhost:8080", "http://localhost:9000", "same-site", refused},
		{"self-hosted with Compose", "http://localhost:3000", "localhost:8080", cloudDashboard, "cross-site", refused},
		{"self-hosted with Compose", "http://localhost:3000", "localhost:8080", "https://evil.example", "cross-site", refused},

		{"self-hosted on its own names", "https://mesedi.example.com:8443/", "mesedi-api.example.com", "https://mesedi.example.com:8443", "same-site", allowed},
		{"self-hosted on its own names", "https://mesedi.example.com:8443/", "mesedi-api.example.com", "https://mesedi.example.com", "same-site", refused},
		{"self-hosted on its own names", "https://mesedi.example.com:8443/", "mesedi-api.example.com", "https://wiki.example.com", "same-site", refused},
		{"self-hosted on its own names", "https://mesedi.example.com:8443/", "mesedi-api.example.com", cloudDashboard, "cross-site", refused},

		{"local development, nothing set", "", "localhost:8080", "http://localhost:3000", "same-site", allowed},
		{"local development, nothing set", "", "localhost:8080", "http://localhost:3000", "", allowed},
		{"local development, nothing set", "", "localhost:8080", "http://localhost:3001", "same-site", allowed},
		{"local development, nothing set", "", "127.0.0.1:8080", "http://127.0.0.1:3000", "same-site", allowed},
		{"local development, nothing set", "", "[::1]:8080", "http://localhost:3000", "cross-site", allowed},
		{"local development, nothing set", "", "localhost:8080", cloudDashboard, "cross-site", allowed},
		{"local development, nothing set", "", "localhost:8080", "http://localhost:9000", "same-site", refused},
		{"local development, nothing set", "", "localhost:8080", "https://localhost:3000", "same-site", refused},
		{"local development, nothing set", "", "localhost:8080", "https://status.mesedi.ai", "cross-site", refused},
		{"local development, nothing set", "", "localhost:8080", "https://evil.example", "cross-site", refused},
		{"local development, nothing set", "", "localhost:8080", "null", "", refused},
	}
	f := newCookieFixture(t)
	reached := NewAuthChain(quietLogger(), f.st, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for _, c := range cases {
		t.Run(c.setup+" from "+c.origin+" "+c.site, func(t *testing.T) {
			withDashboardAddress(t, c.dashboard)
			q := request{method: http.MethodPost, path: "/webhooks", body: "{}", host: c.api,
				marks: marks{origin: c.origin, site: c.site}, cookie: true}
			if rec := f.send(reached, q); rec.Code != c.want {
				t.Errorf("dashboard %q, API at %s, a page on %s (%s): %d %s; want %d",
					c.dashboard, c.api, c.origin, c.site, rec.Code, rec.Body.String(), c.want)
			}
		})
	}
}

// A dashboard address the server cannot use changes nothing: the pages
// trusted before stay the only ones. Clearing the address goes back to
// the fallback, and the address set before is trusted no longer.
func TestAnUnusableOrClearedDashboardAddressTrustsNoMore(t *testing.T) {
	withDashboardAddress(t, "https://mesedi.example.com")
	if err := AllowDashboardOrigin("ftp://files.example.com"); err == nil {
		t.Fatal("an ftp address was taken as a dashboard")
	}
	post := func(origin string) bool {
		r := httptest.NewRequest(http.MethodPost, "/webhooks", nil)
		r.Host = "mesedi-api.example.com"
		r.Header.Set("Origin", origin)
		r.Header.Set("Sec-Fetch-Site", "same-site")
		return !fromAnotherPage(r)
	}
	if post("ftp://files.example.com") || post("https://files.example.com") {
		t.Error("the unusable address became a page that may act with the cookie")
	}
	if !post("https://mesedi.example.com") || post(cloudDashboard) {
		t.Error("an unusable address changed which dashboard is trusted")
	}
	if err := AllowDashboardOrigin(""); err != nil {
		t.Fatal(err)
	}
	if post("https://mesedi.example.com") || !post(cloudDashboard) {
		t.Error("with the address cleared, the one set before is still the dashboard")
	}
}
