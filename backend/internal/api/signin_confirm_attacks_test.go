package api

// What must not work at the last step of a sign-in: a code used twice,
// a continue pressed by another page, a continue without the page, a
// page past its time, a tie that belongs to another sign-in, and two
// browsers getting one code. Each runs through the chain the server
// serves these routes behind, on both databases.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"mesedi/backend/internal/store"
)

const attackerOrigin = "https://attacker.example"

func onBothDatabases(t *testing.T, run func(t *testing.T, g *signInRig)) {
	t.Helper()
	for _, database := range runEndDatabases() {
		t.Run(database, func(t *testing.T) { run(t, newSignInRig(t, database)) })
	}
}

// A code signs in at most once: after the browser that began the
// sign-in used it, nobody gets anything for it, a page included.
func TestACodeThatSignedSomeoneInIsWorthNothingAfterwards(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		own := g.newBrowser()
		code := g.codeFor(g.email, own.begin())
		own.landedSignedIn(own.arrive(code, rigNext), rigNext, g.email, false)

		for name, b := range map[string]*testBrowser{"the same browser": own, "another browser": g.newBrowser()} {
			rec := b.arrive(code, rigNext)
			b.sentToSignInWith(rec, "session-handoff-failed")
			if b != own && (b.cookie(signInConfirmCookieName) != nil || b.cookie(SessionCookieName) != nil) {
				t.Fatalf("%s got a cookie for a used code", name)
			}
		}
		if n := g.sessionsOf(g.email); n != 1 {
			t.Fatalf("%d sessions, want 1", n)
		}
	})
}

// Once a code has put one browser on the page, the code is out of use
// for everyone, the browser that began the sign-in included; the page
// it opened still works, once.
func TestACodeThatOpenedThePageIsWorthNothingAfterwards(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		own := g.newBrowser()
		code := g.codeFor(g.email, own.begin())
		asked := g.newBrowser()
		page := asked.askedOn(code, rigNext)

		for name, b := range map[string]*testBrowser{"the browser that began it": own, "the asked browser": asked, "a third browser": g.newBrowser()} {
			ticket := b.cookie(signInConfirmCookieName)
			rec := b.arrive(code, rigNext)
			b.sentToSignInWith(rec, "session-handoff-failed")
			if b.cookie(signInConfirmCookieName) != ticket {
				t.Fatalf("%s: presenting the code again changed its ticket", name)
			}
		}
		if n := g.sessionsOf(g.email); n != 0 {
			t.Fatalf("%d sessions before continue, want 0", n)
		}

		token := pageTokenOf(t, page)
		asked.landedSignedIn(asked.press(signInChoiceContinue, token, rigNext), rigNext, g.email, false)
		if n := g.sessionsOf(g.email); n != 1 {
			t.Fatalf("%d sessions after continue, want 1", n)
		}
	})
}

// The page's ticket, kept by a browser after continue was pressed, does
// nothing more: not a second session, not the page again.
func TestAPageWorksOnce(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		b := g.newBrowser()
		page := b.askedOn(g.codeFor(g.email, ""), rigNext)
		token := pageTokenOf(t, page)
		ticket := b.cookie(signInConfirmCookieName).Value
		// Opening the page again changes nothing and shows the same form.
		if again := pageTokenOf(t, b.openPage(rigNext)); again != token {
			t.Fatal("the page changed when it was opened again")
		}
		b.landedSignedIn(b.press(signInChoiceContinue, token, rigNext), rigNext, g.email, false)

		replay := g.newBrowser()
		replay.keep(signInConfirmCookieName, ticket)
		replay.sentToSignInWith(replay.press(signInChoiceContinue, token, rigNext), signInConfirmFailed)
		replay.keep(signInConfirmCookieName, ticket)
		replay.sentToSignInWith(replay.openPage(rigNext), signInConfirmFailed)
		if n := g.sessionsOf(g.email); n != 1 {
			t.Fatalf("%d sessions, want 1", n)
		}
	})
}

// Another page cannot press either button for the person. The browser
// marks where a request comes from, and only the API's own origin is
// accepted: not another site, not a sibling address, not the
// dashboard. A refused press uses nothing up, so the real page still
// works.
func TestTheButtonsArePressedByThePageAlone(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		b := g.newBrowser()
		page := b.askedOn(g.codeFor(g.email, ""), rigNext)
		token := pageTokenOf(t, page)

		others := []marks{
			{origin: attackerOrigin, site: "cross-site"},
			{origin: g.dashboard, site: "same-site"},
			{origin: "https://status.mesedi.ai", site: "same-site"},
			{origin: attackerOrigin, site: ""},
			{origin: g.dashboard, site: ""},
			{origin: "null", site: "cross-site"},
			{origin: "", site: "cross-site"},
		}
		for _, m := range others {
			for _, choice := range []string{signInChoiceContinue, signInChoiceLeave} {
				// The attacker is given even the page's own value here,
				// which it cannot have: the origin alone must stop it.
				rec := b.pressAs(m.origin, m.site, choice, token, rigNext)
				if rec.Code != http.StatusForbidden || rec.Header().Get("Location") != "" || len(rec.Result().Cookies()) != 0 {
					t.Fatalf("%s from %+v: %d to %q with cookies %v, want 403 and nothing else",
						choice, m, rec.Code, rec.Header().Get("Location"), rec.Result().Cookies())
				}
			}
		}
		if n := g.sessionsOf(g.email); n != 0 {
			t.Fatalf("%d sessions after refused presses, want 0", n)
		}
		b.landedSignedIn(b.press(signInChoiceContinue, token, rigNext), rigNext, g.email, false)
	})
}

// Continue without the page signs nobody in: with no ticket, with a
// ticket but not the value the page's form carries, with the value of
// another browser's page, with the one-time code where the ticket
// belongs, or with no choice made. None of these uses the page up.
func TestContinueWithoutThePageSignsNobodyIn(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		code := g.codeFor(g.email, "")
		b := g.newBrowser()
		page := b.askedOn(code, rigNext)
		token := pageTokenOf(t, page)
		ticket := b.cookie(signInConfirmCookieName).Value

		_, otherEmail := g.addAccount("other")
		otherBrowser := g.newBrowser()
		otherToken := pageTokenOf(t, otherBrowser.askedOn(g.codeFor(otherEmail, ""), rigNext))

		noTicket := g.newBrowser()
		noTicket.sentToSignInWith(noTicket.press(signInChoiceContinue, token, rigNext), signInConfirmFailed)

		codeAsTicket := g.newBrowser()
		codeAsTicket.keep(signInConfirmCookieName, code)
		codeAsTicket.sentToSignInWith(codeAsTicket.press(signInChoiceContinue, signInConfirmPageToken(code), rigNext), signInConfirmFailed)

		for name, wrong := range map[string]string{
			"no value":                      "",
			"a made-up value":               strings.Repeat("0", 64),
			"the ticket itself":             ticket,
			"the value of another's page":   otherToken,
			"the ticket's plain SHA-256":    hashSHA256Hex(ticket),
			"the right value and one more":  token + "0",
			"the right value in upper case": strings.ToUpper(token),
		} {
			rec := b.press(signInChoiceContinue, wrong, rigNext)
			b.sentToSignInWith(rec, signInConfirmFailed)
			if b.cookie(signInConfirmCookieName) == nil {
				t.Fatalf("%s: the wrong value took the browser's ticket away", name)
			}
		}
		for _, choice := range []string{"", "yes", "CONTINUE"} {
			if rec := b.press(choice, token, rigNext); rec.Code != http.StatusBadRequest {
				t.Fatalf("choice %q: %d, want 400", choice, rec.Code)
			}
		}
		if n := g.sessionsOf(g.email) + g.sessionsOf(otherEmail); n != 0 {
			t.Fatalf("%d sessions, want 0", n)
		}
		// The page is still good.
		b.landedSignedIn(b.press(signInChoiceContinue, token, rigNext), rigNext, g.email, false)
	})
}

// A ticket is not a code: presented where a code belongs it signs
// nobody in, opens no page, and the page it belongs to still works.
func TestATicketIsNotACode(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		b := g.newBrowser()
		page := b.askedOn(g.codeFor(g.email, ""), rigNext)
		ticket := b.cookie(signInConfirmCookieName).Value

		thief := g.newBrowser()
		thief.sentToSignInWith(thief.arrive(ticket, rigNext), "session-handoff-failed")
		if thief.cookie(signInConfirmCookieName) != nil {
			t.Fatal("a ticket presented as a code opened a page")
		}
		b.landedSignedIn(b.press(signInChoiceContinue, pageTokenOf(t, page), rigNext), rigNext, g.email, false)
	})
}

// A page past its time shows nothing and signs nobody in, with the
// right ticket and the right value.
func TestAnExpiredPageSignsNobodyIn(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		now := time.Now().UTC()
		code := g.untiedCodeIssuedAt(g.email, g.project, now)
		ticket, err := newSignInSecret(signInConfirmPrefix)
		if err != nil {
			t.Fatal(err)
		}
		if err := g.st.HoldSessionHandoffCodeForConfirmation(context.Background(), hashSHA256Hex(code), hashSHA256Hex(ticket), now.Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
		b := g.newBrowser()
		b.keep(signInConfirmCookieName, ticket)

		opened := b.openPage(rigNext)
		b.sentToSignInWith(opened, signInConfirmFailed)
		if strings.Contains(opened.Body.String(), g.email) {
			t.Fatal("an expired page named the account")
		}
		if b.cookie(signInConfirmCookieName) != nil {
			t.Fatal("the expired ticket was left in the browser")
		}

		b.keep(signInConfirmCookieName, ticket)
		b.sentToSignInWith(b.press(signInChoiceContinue, signInConfirmPageToken(ticket), rigNext), signInConfirmFailed)
		if n := g.sessionsOf(g.email); n != 0 {
			t.Fatalf("%d sessions from an expired page, want 0", n)
		}
	})
}

// A page still inside its time works: the time is the page's own, not
// the code's minute.
func TestAPageOutlivesTheCodesMinute(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		now := time.Now().UTC()
		// The code arrived 9 minutes ago and was held then.
		arrived := now.Add(-9 * time.Minute)
		code := g.untiedCodeIssuedAt(g.email, g.project, arrived.Add(-30*time.Second))
		ticket, err := newSignInSecret(signInConfirmPrefix)
		if err != nil {
			t.Fatal(err)
		}
		if err := g.st.HoldSessionHandoffCodeForConfirmation(context.Background(), hashSHA256Hex(code), hashSHA256Hex(ticket), arrived.Add(SignInConfirmTTL)); err != nil {
			t.Fatal(err)
		}
		b := g.newBrowser()
		b.keep(signInConfirmCookieName, ticket)
		token := pageTokenOf(t, b.openPage(rigNext))
		b.landedSignedIn(b.press(signInChoiceContinue, token, rigNext), rigNext, g.email, false)
	})
}

// A code past its minute is refused before any page: nobody is asked
// about a sign-in that is over.
func TestAnExpiredCodeOpensNoPage(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		code := g.untiedCodeIssuedAt(g.email, g.project, time.Now().UTC().Add(-SessionHandoffTTL-time.Second))
		b := g.newBrowser()
		b.sentToSignInWith(b.arrive(code, rigNext), "session-handoff-failed")
		if b.cookie(signInConfirmCookieName) != nil {
			t.Fatal("an expired code opened a page")
		}
		row, err := g.st.GetSessionHandoffCode(context.Background(), hashSHA256Hex(code))
		if err != nil || row.AwaitsConfirmation {
			t.Fatalf("an expired code was held for a page: %+v, %v", row, err)
		}
	})
}

// Only the secret in the browser's own cookie ties it to a sign-in.
// The tie itself, which the dashboard handles, is not the secret; a
// cookie of the plain name, which a sibling address could set for all
// of mesedi.ai, is not read where the host-only name is used; and a
// secret from another browser's sign-in ties nothing.
func TestOnlyTheBrowsersOwnSecretTiesItToASignIn(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		own := g.newBrowser()
		tie := own.begin()
		secret := own.cookie(signInTieCookieName).Value
		if own.cookie(signInTieCookieName).Name != hostOnlyCookiePrefix+signInTieCookieName {
			t.Fatalf("the tie cookie is named %q on the hosted service", own.cookie(signInTieCookieName).Name)
		}
		if strings.Contains(tie, secret) || tie == secret {
			t.Fatal("the tie gives the secret away")
		}

		holdsTheTie := g.newBrowser()
		holdsTheTie.keep(signInTieCookieName, tie)
		plainName := g.newBrowser()
		plainName.keepNamed(signInTieCookieName, secret)
		anotherSignIn := g.newBrowser()
		anotherSignIn.begin()
		emptySecret := g.newBrowser()
		emptySecret.keep(signInTieCookieName, "")

		for name, b := range map[string]*testBrowser{
			"a browser holding the tie, not the secret":         holdsTheTie,
			"a browser holding the secret under the plain name": plainName,
			"a browser that began another sign-in":              anotherSignIn,
			"a browser with an empty secret":                    emptySecret,
		} {
			page := b.askedOn(g.codeFor(g.email, tie), rigNext)
			if !strings.Contains(page.Body.String(), g.email) {
				t.Fatalf("%s was not shown the page", name)
			}
		}
		if n := g.sessionsOf(g.email); n != 0 {
			t.Fatalf("%d sessions, want 0", n)
		}
		// The browser whose secret it is goes straight through.
		own.landedSignedIn(own.arrive(g.codeFor(g.email, tie), rigNext), rigNext, g.email, false)
	})
}

// What the dashboard server sends as the tie is checked: anything that
// is not a tie ties the sign-in to no browser, it does not match a
// browser whose cookie holds the same bad value.
func TestAValueThatIsNotATieTiesNothing(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		for _, bad := range []string{"tie_", "tie_" + strings.Repeat("g", 64), strings.Repeat("a", 64), "tiesecret_x", " "} {
			code, _ := g.signIn(g.email, store.APIKeySourceSSOLogin, map[string]string{"browser_tie": bad, "browser_tie_hash": "not-a-hash"})["handoff_code"].(string)
			row, err := g.st.GetSessionHandoffCode(context.Background(), hashSHA256Hex(code))
			if err != nil || row.BrowserTieHash != "" {
				t.Fatalf("browser_tie %q was kept as the tie %q: %v", bad, row.BrowserTieHash, err)
			}
			b := g.newBrowser()
			b.keep(signInTieCookieName, bad)
			b.askedOn(code, rigNext)
		}
	})
}

// Of several browsers arriving at once with one code that is tied to
// none of them, one is shown the page and the rest are refused; nobody
// is signed in.
func TestBrowsersRacingForOneCodeGetOnePage(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		code := g.codeFor(g.email, g.newBrowser().begin())
		const browsers = 8
		recs := make([]*httptest.ResponseRecorder, browsers)
		var wg sync.WaitGroup
		for i := range browsers {
			b := g.newBrowser()
			wg.Add(1)
			go func() {
				defer wg.Done()
				recs[i] = b.arrive(code, rigNext)
			}()
		}
		wg.Wait()
		pages := 0
		for i, rec := range recs {
			switch loc := rec.Header().Get("Location"); {
			case rec.Code == http.StatusSeeOther && strings.HasPrefix(loc, signInConfirmPath):
				pages++
			case rec.Code == http.StatusSeeOther && loc == g.dashboard+"/login?status=sso-error&reason=session-handoff-failed":
			default:
				t.Fatalf("browser %d: %d to %q", i, rec.Code, loc)
			}
			if own, _ := sessionCookies(rec); len(own) != 0 {
				t.Fatalf("browser %d was signed in", i)
			}
		}
		if pages != 1 || g.sessionsOf(g.email) != 0 {
			t.Fatalf("%d pages and %d sessions, want 1 and 0", pages, g.sessionsOf(g.email))
		}
	})
}

// The browser that began the sign-in racing another browser for the
// code: one of them gets it, never both. Either the first is signed in
// and the other refused, or the other is on the page and the first
// refused.
func TestTheBeginningBrowserAndAnotherRacingGetOneOutcome(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		own := g.newBrowser()
		code := g.codeFor(g.email, own.begin())
		other := g.newBrowser()
		var ownRec, otherRec *httptest.ResponseRecorder
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); ownRec = own.arrive(code, rigNext) }()
		go func() { defer wg.Done(); otherRec = other.arrive(code, rigNext) }()
		wg.Wait()

		failed := g.dashboard + "/login?status=sso-error&reason=session-handoff-failed"
		signedIn := ownRec.Header().Get("Location") == g.dashboard+rigNext
		asked := strings.HasPrefix(otherRec.Header().Get("Location"), signInConfirmPath)
		switch {
		case signedIn && !asked:
			if otherRec.Header().Get("Location") != failed || g.sessionsOf(g.email) != 1 {
				t.Fatalf("the beginning browser won, yet the other got %q with %d sessions", otherRec.Header().Get("Location"), g.sessionsOf(g.email))
			}
		case asked && !signedIn:
			if ownRec.Header().Get("Location") != failed || g.sessionsOf(g.email) != 0 {
				t.Fatalf("the other browser won, yet the beginning one got %q with %d sessions", ownRec.Header().Get("Location"), g.sessionsOf(g.email))
			}
		default:
			t.Fatalf("both or neither got the code: %q and %q", ownRec.Header().Get("Location"), otherRec.Header().Get("Location"))
		}
	})
}

// Continue pressed many times at once starts one session.
func TestContinuePressedManyTimesAtOnceSignsInOnce(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		b := g.newBrowser()
		token := pageTokenOf(t, b.askedOn(g.codeFor(g.email, ""), rigNext))
		ticket := b.cookie(signInConfirmCookieName).Value
		const presses = 8
		recs := make([]*httptest.ResponseRecorder, presses)
		var wg sync.WaitGroup
		for i := range presses {
			tab := g.newBrowser()
			tab.keep(signInConfirmCookieName, ticket)
			wg.Add(1)
			go func() {
				defer wg.Done()
				recs[i] = tab.press(signInChoiceContinue, token, rigNext)
			}()
		}
		wg.Wait()
		signedIn := 0
		for _, rec := range recs {
			if own, _ := sessionCookies(rec); len(own) == 1 {
				signedIn++
			}
		}
		if signedIn != 1 || g.sessionsOf(g.email) != 1 {
			t.Fatalf("%d presses signed in and %d sessions exist, want 1 and 1", signedIn, g.sessionsOf(g.email))
		}
	})
}

// The page names the account only to the browser that holds its
// ticket. Any other request for it is sent to the sign-in page with
// nothing about the account.
func TestThePageNamesTheAccountToItsOwnBrowserOnly(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		b := g.newBrowser()
		page := b.askedOn(g.codeFor(g.email, ""), rigNext)
		if !strings.Contains(page.Body.String(), g.email) {
			t.Fatal("the page does not name the account")
		}
		madeUp, err := newSignInSecret(signInConfirmPrefix)
		if err != nil {
			t.Fatal(err)
		}
		withMadeUp := g.newBrowser()
		withMadeUp.keep(signInConfirmCookieName, madeUp)
		withGarbage := g.newBrowser()
		withGarbage.keep(signInConfirmCookieName, "confirm_x")
		withPlainName := g.newBrowser()
		withPlainName.keepNamed(signInConfirmCookieName, b.cookie(signInConfirmCookieName).Value)
		for name, other := range map[string]*testBrowser{
			"no ticket":                       g.newBrowser(),
			"a made-up ticket":                withMadeUp,
			"something that is not a ticket":  withGarbage,
			"the ticket under the plain name": withPlainName,
		} {
			rec := other.openPage(rigNext)
			other.sentToSignInWith(rec, signInConfirmFailed)
			if strings.Contains(rec.Body.String(), g.email) || strings.Contains(rec.Header().Get("Location"), g.email) {
				t.Fatalf("%s: the answer names the account", name)
			}
		}
	})
}

// The page cannot be framed, kept, or pass its address on; it loads
// nothing and runs no script; and the account's name is written as
// text, whatever it contains.
func TestThePageIsSafeToShow(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		const odd = `a"><script>alert(1)</script>&'@example.com`
		code, _, err := g.h.issueSessionHandoffCode(httptest.NewRequest(http.MethodPost, "/signin", nil), odd, g.project, false, "", time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		b := g.newBrowser()
		arrival := b.arrive(code, rigNext)
		page := b.follow("/auth/session-handoff", arrival)
		pressed := b.press(signInChoiceLeave, pageTokenOf(t, page), rigNext)

		for name, rec := range map[string]*httptest.ResponseRecorder{"the arrival": arrival, "the page": page, "the button": pressed} {
			// Under no-referrer a browser marks the page's own buttons
			// "Origin: null", and one without Sec-Fetch-Site is refused.
			policy := "same-origin"
			if name == "the arrival" {
				policy = "no-referrer"
			}
			if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Referrer-Policy") != policy {
				t.Fatalf("%s: Cache-Control %q, Referrer-Policy %q", name, rec.Header().Get("Cache-Control"), rec.Header().Get("Referrer-Policy"))
			}
			if rec.Header().Get("X-Frame-Options") != "DENY" {
				t.Fatalf("%s: X-Frame-Options %q", name, rec.Header().Get("X-Frame-Options"))
			}
		}
		csp := page.Header().Get("Content-Security-Policy")
		for _, want := range []string{"default-src 'none'", "frame-ancestors 'none'", "base-uri 'none'", "form-action 'self' " + g.dashboard} {
			if !strings.Contains(csp, want) {
				t.Fatalf("the page's policy lacks %q: %q", want, csp)
			}
		}
		if strings.Contains(csp, "script-src") || strings.Contains(csp, "*") {
			t.Fatalf("the page's policy lets something in: %q", csp)
		}
		if ct := page.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
			t.Fatalf("Content-Type %q", ct)
		}
		body := page.Body.String()
		if strings.Contains(body, "<script") || strings.Contains(body, `">`+"<script") {
			t.Fatalf("the account's name was written as markup: %s", body)
		}
		if !strings.Contains(body, "a&#34;&gt;&lt;script&gt;alert(1)&lt;/script&gt;&amp;&#39;@example.com") {
			t.Fatalf("the account's name is not on the page as text: %s", body)
		}
		for _, loaded := range []string{"http://", "https://", "src=", "@import", "url("} {
			if strings.Contains(body, loaded) {
				t.Fatalf("the page loads something (%q): %s", loaded, body)
			}
		}
		if strings.Contains(body, code) || strings.Contains(body, b.g.apiHost) {
			t.Fatal("the page holds the code")
		}
	})
}

// The landing page stays on the dashboard at every step, and a refused
// landing page uses nothing up.
func TestTheLandingPageStaysOnTheDashboardAtEveryStep(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		code := g.codeFor(g.email, "")
		b := g.newBrowser()
		elsewhere := []string{"https://attacker.example/app", "//attacker.example/app", "/\\attacker.example", "app", "/app\r\nSet-Cookie: x=1"}
		for _, next := range elsewhere {
			if rec := b.arrive(code, next); rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
				t.Fatalf("arrival with next %q: %d to %q, want 400", next, rec.Code, rec.Header().Get("Location"))
			}
		}
		if b.cookie(signInConfirmCookieName) != nil {
			t.Fatal("a refused arrival opened a page")
		}
		page := b.askedOn(code, rigNext)
		token := pageTokenOf(t, page)
		for _, next := range elsewhere {
			if rec := b.openPage(next); rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), g.email) {
				t.Fatalf("page with next %q: %d, want 400 and no account", next, rec.Code)
			}
			if rec := b.press(signInChoiceContinue, token, next); rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
				t.Fatalf("continue with next %q: %d to %q, want 400", next, rec.Code, rec.Header().Get("Location"))
			}
		}
		if n := g.sessionsOf(g.email); n != 0 {
			t.Fatalf("%d sessions, want 0", n)
		}
		// The page's form carries the landing page it was opened with.
		if !strings.Contains(page.Body.String(), `name="next" value="`+strings.ReplaceAll(rigNext, "&", "&amp;")+`"`) {
			t.Fatalf("the form does not carry the landing page: %s", page.Body.String())
		}
		b.landedSignedIn(b.press(signInChoiceContinue, token, rigNext), rigNext, g.email, false)
	})
}

// A form larger than the page ever sends is refused and uses nothing.
func TestAnOversizedFormIsRefused(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		b := g.newBrowser()
		token := pageTokenOf(t, b.askedOn(g.codeFor(g.email, ""), rigNext))
		form := url.Values{}
		form.Set("choice", signInChoiceContinue)
		form.Set("page", token)
		form.Set("next", rigNext)
		// 8 KiB as a number of its own, so that a larger limit fails here.
		form.Set("padding", strings.Repeat("x", 8<<10))
		r := httptest.NewRequest(http.MethodPost, "/auth/session-handoff/confirm", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", g.apiOrigin)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		if rec := b.send(r); rec.Code != http.StatusBadRequest {
			t.Fatalf("an oversized form: %d, want 400", rec.Code)
		}
		if n := g.sessionsOf(g.email); n != 0 {
			t.Fatalf("%d sessions, want 0", n)
		}
		b.landedSignedIn(b.press(signInChoiceContinue, token, rigNext), rigNext, g.email, false)
	})
}

// Nothing that could finish or redirect a sign-in is written to the
// log: not the code, the tie, the browser's secret, the ticket or the
// page's value, raw or hashed. The records this step adds carry no
// address either; the one record that names who signed in is the one
// there was before.
func TestTheLastStepWritesNoSecretToTheLog(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		own := g.newBrowser()
		tie := own.begin()
		secret := own.cookie(signInTieCookieName).Value
		direct := g.codeFor(g.email, tie)
		own.landedSignedIn(own.arrive(direct, rigNext), rigNext, g.email, false)

		continued := g.newBrowser()
		viaPage := g.codeFor(g.email, tie)
		token := pageTokenOf(t, continued.askedOn(viaPage, rigNext))
		ticket := continued.cookie(signInConfirmCookieName).Value
		continued.pressAs(attackerOrigin, "cross-site", signInChoiceContinue, token, rigNext)
		continued.press(signInChoiceContinue, "wrong", rigNext)
		continued.landedSignedIn(continued.press(signInChoiceContinue, token, rigNext), rigNext, g.email, false)

		left := g.newBrowser()
		declined := g.codeFor(g.email, tie)
		leftToken := pageTokenOf(t, left.askedOn(declined, rigNext))
		leftTicket := left.cookie(signInConfirmCookieName).Value
		left.sentToSignInWith(left.press(signInChoiceLeave, leftToken, rigNext), signInNotContinued)
		left.arrive(declined, rigNext)
		g.h.DrainDispatches()

		logged := g.logs.String()
		for name, secretValue := range map[string]string{
			"a code": direct, "a code that opened a page": viaPage, "a declined code": declined,
			"the tie": tie, "the tie's hash": hashSignInTie(tie), "the browser's secret": secret,
			"a ticket": ticket, "a ticket's hash": hashSHA256Hex(ticket), "a page's value": token,
			"a declined ticket": leftTicket, "a declined page's value": leftToken,
			"a code's hash": hashSHA256Hex(viaPage),
		} {
			if strings.Contains(logged, secretValue) {
				t.Fatalf("the log holds %s", name)
			}
		}
		redeemed := 0
		for _, line := range strings.Split(logged, "\n") {
			switch {
			case strings.Contains(line, `msg="session handoff redeemed"`):
				redeemed++
			case strings.Contains(line, "session handoff") || strings.Contains(line, "sign-in page") || strings.Contains(line, "sign-in begin"):
				if strings.Contains(line, g.email) {
					t.Fatalf("a record of the last step other than the one that names who signed in carries the address: %s", line)
				}
			}
		}
		if redeemed != 2 {
			t.Fatalf("%d records name who signed in, want 2 (one per session): %s", redeemed, logged)
		}
		for _, want := range []string{"confirmed_on_page=false", "confirmed_on_page=true",
			`msg="session handoff waits for the person to continue"`, `msg="session handoff ended by the person, nobody signed in"`} {
			if !strings.Contains(logged, want) {
				t.Fatalf("the log lacks %s: %s", want, logged)
			}
		}
	})
}
