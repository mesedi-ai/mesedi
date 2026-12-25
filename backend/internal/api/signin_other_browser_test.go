package api

// The last step of a sign-in must not sign in a browser that did not
// begin it without a word. Two cases: a browser that holds nothing
// arrives with a valid code, and a browser already signed in to one
// account arrives with a code made for another account, which is how
// another page would move a person into an account that is not theirs.
// Neither may come away with a session; both are sent to the page that
// names the account and asks before anything is signed in.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"mesedi/backend/internal/store"
)

// arriveWith sends a browser to the last step of a sign-in with code,
// carrying the cookies given and nothing that ties it to the sign-in.
func arriveWith(h *Handlers, code, next string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	q := url.Values{}
	q.Set("code", code)
	q.Set("next", next)
	r := httptest.NewRequest(http.MethodGet, "/auth/session-handoff?"+q.Encode(), nil)
	r.Host = "api.mesedi.ai"
	r.Header.Set("User-Agent", "another-browser")
	for _, c := range cookies {
		r.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.HandleSessionHandoff(rec, r)
	return rec
}

func TestABrowserThatDidNotBeginASignInIsNotSignedInSilently(t *testing.T) {
	h, st, _, email := handoffFixture(t)
	code, _ := signinFor(t, h, email)["handoff_code"].(string)
	const next = "/login?status=sso-success&provider=google"

	rec := arriveWith(h, code, next)

	if own, _ := sessionCookies(rec); len(own) != 0 {
		t.Fatalf("a browser that did not begin the sign-in was given a session cookie: %+v", own)
	}
	if rec.Header().Get("Location") == handoffTestDashboard+next {
		t.Fatalf("a browser that did not begin the sign-in was sent on into the dashboard")
	}
	sessions, err := st.ListSessionsForUser(context.Background(), email, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 0 {
		t.Fatalf("a browser that did not begin the sign-in started %d session(s)", len(sessions))
	}

	// It was sent to the page instead, with a ticket of its own. The
	// two handlers of the page, called as the browser would call them:
	// the page names the account, and its continue starts the session.
	tickets := rec.Result().Cookies()
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), signInConfirmPath+"?") || len(tickets) != 1 {
		t.Fatalf("want a redirect to the page with one ticket, got %d to %q with %+v", rec.Code, rec.Header().Get("Location"), tickets)
	}
	ticket := &http.Cookie{Name: tickets[0].Name, Value: tickets[0].Value}
	open := httptest.NewRequest(http.MethodGet, "/auth/session-handoff/confirm?next="+url.QueryEscape(next), nil)
	open.Host = "api.mesedi.ai"
	open.AddCookie(ticket)
	page := httptest.NewRecorder()
	h.HandleSignInConfirmPage(page, open)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), email) {
		t.Fatalf("the page: %d %s", page.Code, page.Body.String())
	}

	form := url.Values{"choice": {signInChoiceContinue}, "page": {pageTokenOf(t, page)}, "next": {next}}
	press := httptest.NewRequest(http.MethodPost, "/auth/session-handoff/confirm", strings.NewReader(form.Encode()))
	press.Host = "api.mesedi.ai"
	press.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	press.Header.Set("Origin", "https://api.mesedi.ai")
	press.Header.Set("Sec-Fetch-Site", "same-origin")
	press.AddCookie(ticket)
	pressed := httptest.NewRecorder()
	h.HandleSignInConfirm(pressed, press)
	own, _ := sessionCookies(pressed)
	if pressed.Code != http.StatusSeeOther || pressed.Header().Get("Location") != handoffTestDashboard+next || len(own) != 1 {
		t.Fatalf("continue: %d to %q with %+v", pressed.Code, pressed.Header().Get("Location"), own)
	}
	sess, err := st.GetSessionByTokenHash(context.Background(), HashSessionToken(own[0].Value))
	if err != nil || sess.UserID != email {
		t.Fatalf("continue signed in %+v: %v", sess, err)
	}
}

func TestASignedInBrowserIsNotMovedToAnotherAccountSilently(t *testing.T) {
	h, st, ownProject, ownEmail := handoffFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	const otherProject, otherEmail = "proj_handoff_other", "someone-else@example.com"
	if err := st.CreateProject(ctx, &store.Project{
		ProjectID: otherProject, Name: "other", Tier: "hobby", OwnerEmail: otherEmail, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	// The person's own session, in their browser.
	ownRaw, ownHash, err := MintSessionToken()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSession(ctx, &store.Session{TokenHash: ownHash, UserID: ownEmail, ProjectID: ownProject,
		CreatedAt: now, ExpiresAt: now.Add(SessionTTL), LastUsedAt: now}); err != nil {
		t.Fatal(err)
	}
	// A code made for the other account, by whoever holds that account.
	otherCode, _ := signinFor(t, h, otherEmail)["handoff_code"].(string)

	rec := arriveWith(h, otherCode, "/app", &http.Cookie{Name: SessionCookieName, Value: ownRaw})

	if own, _ := sessionCookies(rec); len(own) != 0 {
		t.Fatalf("the browser's session cookie was replaced without asking: %+v", own)
	}
	if rec.Header().Get("Location") == handoffTestDashboard+"/app" {
		t.Fatalf("the browser was sent on into the dashboard as the other account")
	}
	others, err := st.ListSessionsForUser(ctx, otherEmail, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if len(others) != 0 {
		t.Fatalf("a session was started for the other account in this browser: %d", len(others))
	}
	if _, err := st.GetSessionByTokenHash(ctx, ownHash); err != nil {
		t.Fatalf("the person's own session is gone: %v", err)
	}
}

// signInWay is one way of signing in, from the dashboard server's side:
// given the tie of the browser that began the sign-in ("" for a
// dashboard that sends none), it returns the one-time code the server
// would send that browser to the API with, and whether the session it
// stands for has passed the second step.
type signInWay struct {
	name    string
	twoStep bool
	code    func(g *signInRig, email, tie string) string
}

func signInWays() []signInWay {
	afterProvider := func(g *signInRig, email, tie string) map[string]any {
		sent := map[string]string{}
		if tie != "" {
			sent["browser_tie"] = tie
		}
		return g.signIn(email, store.APIKeySourceSSOLogin, sent)
	}
	return []signInWay{
		{name: "Google or GitHub", code: func(g *signInRig, email, tie string) string {
			return g.codeFor(email, tie)
		}},
		{name: "an emailed link", code: func(g *signInRig, email, tie string) string {
			code, _ := g.openedLink(g.emailedLink(email, tie))["handoff_code"].(string)
			return code
		}},
		{name: "Google or GitHub, then the second step", twoStep: true, code: func(g *signInRig, email, tie string) string {
			secret := g.turnOnTwoStep(email)
			return g.secondStep(afterProvider(g, email, tie), secret)
		}},
		{name: "an emailed link, then the second step", twoStep: true, code: func(g *signInRig, email, tie string) string {
			secret := g.turnOnTwoStep(email)
			return g.secondStep(g.openedLink(g.emailedLink(email, tie)), secret)
		}},
	}
}

// The browser that began a sign-in is signed in at once, with no page
// in between, whichever way the person signs in.
func TestTheBrowserThatBeganASignInGoesStraightThrough(t *testing.T) {
	for _, database := range runEndDatabases() {
		for _, way := range signInWays() {
			t.Run(database+"/"+way.name, func(t *testing.T) {
				g := newSignInRig(t, database)
				browser := g.newBrowser()
				code := way.code(g, g.email, browser.begin())

				rec := browser.arrive(code, rigNext)

				browser.landedSignedIn(rec, rigNext, g.email, way.twoStep)
				if browser.cookie(signInConfirmCookieName) != nil {
					t.Fatal("the browser that began the sign-in was given a ticket for the page")
				}
				if n := g.sessionsOf(g.email); n != 1 {
					t.Fatalf("%d sessions, want 1", n)
				}
			})
		}
	}
}

// Any other browser that arrives with the sign-in is asked first,
// whichever way the person signs in: a browser that never began a
// sign-in (an emailed link opened on another device), and a browser
// that began a sign-in of its own (a person sent here by another page
// with a code made for someone else's account). The page names the
// account; continue signs in, with the second step counted as passed
// only when it was.
func TestAnyOtherBrowserIsAskedBeforeItIsSignedIn(t *testing.T) {
	for _, database := range runEndDatabases() {
		for _, way := range signInWays() {
			for _, other := range []string{"a browser that began nothing", "a browser that began its own sign-in"} {
				t.Run(database+"/"+way.name+"/"+other, func(t *testing.T) {
					g := newSignInRig(t, database)
					code := way.code(g, g.email, g.newBrowser().begin())
					browser := g.newBrowser()
					if other == "a browser that began its own sign-in" {
						browser.begin()
					}

					page := browser.askedOn(code, rigNext)

					token := pageTokenOf(t, page)
					if !strings.Contains(page.Body.String(), g.email) {
						t.Fatalf("the page does not name the account %s: %s", g.email, page.Body.String())
					}
					if n := g.sessionsOf(g.email); n != 0 {
						t.Fatalf("%d sessions before continue was pressed, want 0", n)
					}
					browser.landedSignedIn(browser.press(signInChoiceContinue, token, rigNext), rigNext, g.email, way.twoStep)
					if browser.cookie(signInConfirmCookieName) != nil {
						t.Fatal("the ticket stayed in the browser after it was used")
					}
				})
			}
		}
	}
}

// A sign-in that carries no tie, as a dashboard that never asks for one
// sends it, is begun by no browser the API can name: every browser is
// asked, the one the person is sitting at included.
func TestASignInWithNoTieAsksEveryBrowser(t *testing.T) {
	for _, database := range runEndDatabases() {
		for _, way := range signInWays() {
			t.Run(database+"/"+way.name, func(t *testing.T) {
				g := newSignInRig(t, database)
				browser := g.newBrowser()
				browser.begin()
				code := way.code(g, g.email, "")

				page := browser.askedOn(code, rigNext)

				browser.landedSignedIn(browser.press(signInChoiceContinue, pageTokenOf(t, page), rigNext), rigNext, g.email, way.twoStep)
			})
		}
	}
}

// A person signed in to their own account, sent here by another page
// with a code made for a different account, is shown that account's
// name and can leave: nobody is signed in to the other account, and
// their own session and its cookie are as they were.
func TestTheWayOutLeavesThePersonsOwnSessionAsItWas(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			g := newSignInRig(t, database)
			_, otherEmail := g.addAccount("other")
			browser := g.newBrowser()
			browser.landedSignedIn(browser.arrive(g.codeFor(g.email, browser.begin()), rigNext), rigNext, g.email, false)
			own := browser.cookie(SessionCookieName).Value
			planted := g.codeFor(otherEmail, g.newBrowser().begin())

			page := browser.askedOn(planted, "/app")

			if !strings.Contains(page.Body.String(), otherEmail) || strings.Contains(page.Body.String(), g.email) {
				t.Fatalf("the page must name %s and not %s: %s", otherEmail, g.email, page.Body.String())
			}
			left := browser.press(signInChoiceLeave, pageTokenOf(t, page), "/app")
			browser.sentToSignInWith(left, signInNotContinued)
			if _, cleared := sessionCookies(left); len(cleared) != 0 {
				t.Fatalf("the way out touched a session cookie: %+v", cleared)
			}
			if got := browser.cookie(SessionCookieName); got == nil || got.Value != own {
				t.Fatal("the way out changed the browser's own session cookie")
			}
			if owner, _ := browser.sessionOwner(); owner != g.email {
				t.Fatalf("the browser is signed in as %q after the way out, want %q", owner, g.email)
			}
			if n := g.sessionsOf(otherEmail); n != 0 {
				t.Fatalf("%d sessions for the other account, want 0", n)
			}
			// The page is used up: nothing can continue it afterwards.
			browser.sentToSignInWith(browser.openPage("/app"), signInConfirmFailed)
		})
	}
}

// The same person may also choose to continue: then, and only then,
// the browser is signed in to the account the page named.
func TestContinueSignsASignedInBrowserInToTheNamedAccount(t *testing.T) {
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) {
			g := newSignInRig(t, database)
			_, otherEmail := g.addAccount("other")
			browser := g.newBrowser()
			browser.landedSignedIn(browser.arrive(g.codeFor(g.email, browser.begin()), rigNext), rigNext, g.email, false)

			page := browser.askedOn(g.codeFor(otherEmail, ""), "/app")
			if owner, _ := browser.sessionOwner(); owner != g.email {
				t.Fatalf("opening the page changed who the browser is signed in as: %q", owner)
			}

			browser.landedSignedIn(browser.press(signInChoiceContinue, pageTokenOf(t, page), "/app"), "/app", otherEmail, false)
		})
	}
}

// The three set-ups a dashboard and an API run in: the hosted service
// (the rig's own), local development with nothing configured, where
// both are on localhost and the API is plain http, and a server of
// one's own with the dashboard and the API on different hosts.
func TestTheLastStepWorksInEverySetUp(t *testing.T) {
	setUps := []struct {
		name, apiHost, apiOrigin, dashboard string
		configured, secure                  bool
	}{
		{"the hosted service", rigAPIHost, rigAPIOrigin, rigDashboard, false, true},
		{"local development", "localhost:8080", "http://localhost:8080", "http://localhost:3000", false, false},
		{"a server of one's own", "mesedi-api.example.net", "https://mesedi-api.example.net", "https://dash.example.org", true, true},
	}
	for _, database := range runEndDatabases() {
		for _, su := range setUps {
			t.Run(database+"/"+su.name, func(t *testing.T) {
				g := newSignInRig(t, database)
				g.setUp(su.apiHost, su.apiOrigin, su.dashboard, su.configured)

				// The browser that began the sign-in.
				own := g.newBrowser()
				tie := own.begin()
				tieCookie := own.cookie(signInTieCookieName)
				if tieCookie.Secure != su.secure || strings.HasPrefix(tieCookie.Name, hostOnlyCookiePrefix) != su.secure ||
					tieCookie.Domain != "" || tieCookie.Path != "/" || !tieCookie.HttpOnly || tieCookie.SameSite != http.SameSiteLaxMode {
					t.Fatalf("the tie cookie: %+v", tieCookie)
				}
				own.landedSignedIn(own.arrive(g.codeFor(g.email, tie), rigNext), rigNext, g.email, false)

				// Any other browser.
				other := g.newBrowser()
				page := other.askedOn(g.codeFor(g.email, tie), rigNext)
				ticket := other.cookie(signInConfirmCookieName)
				if ticket.Secure != su.secure || strings.HasPrefix(ticket.Name, hostOnlyCookiePrefix) != su.secure ||
					ticket.Domain != "" || ticket.Path != "/" || !ticket.HttpOnly || ticket.SameSite != http.SameSiteLaxMode ||
					ticket.MaxAge != int(SignInConfirmTTL/time.Second) {
					t.Fatalf("the ticket cookie: %+v", ticket)
				}
				if csp := page.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self' "+su.dashboard) {
					t.Fatalf("the page may not send its form on to the dashboard %s: %q", su.dashboard, csp)
				}
				other.landedSignedIn(other.press(signInChoiceContinue, pageTokenOf(t, page), rigNext), rigNext, g.email, false)
			})
		}
	}
}
