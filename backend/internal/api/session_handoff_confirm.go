package api

// The page that asks before a sign-in continues.
//
// A browser that arrives at the last step of a sign-in without being
// the one that began it (signin_tie.go) is not signed in. It may be the
// same person on another device, opening an emailed link; it may be a
// person another page sent here with a code made for an account that is
// not theirs. The API cannot tell which, so it names the account and
// asks.
//
// How.
//
//  1. GET /auth/session-handoff takes the code out of use and puts a
//     row that awaits confirmation in its place, found only by the
//     SHA-256 of a ticket. The ticket goes to this browser alone, in an
//     HttpOnly cookie for the API's own address. The browser is sent
//     (303) to GET /auth/session-handoff/confirm, whose address holds
//     no code and no ticket, only the dashboard page to land on.
//  2. That page is shown only to a browser whose cookie holds the
//     ticket of a row that is unused and not expired. It names the
//     account and offers two buttons. Showing it changes nothing, so it
//     can be reloaded.
//  3. Either button sends POST /auth/session-handoff/confirm. Continue
//     uses the row, once, creates the session and sets the session
//     cookie. The other button uses the row up and signs nobody in; a
//     session the browser already had is not touched.
//
// Only the page can press its buttons. Three things each stop another
// page from doing it for the person:
//
//   - The request must be marked by the browser as coming from a page
//     of the API's own origin (Sec-Fetch-Site, or Origin on a browser
//     that does not send it). No other origin is accepted, the
//     dashboard's included. The check is Go's
//     net/http.CrossOriginProtection.
//   - The form carries a value derived from the ticket, which only the
//     page's own HTML holds: another page can neither read the page nor
//     the cookie.
//   - The page cannot be put in a frame (frame-ancestors 'none',
//     X-Frame-Options: DENY), so its buttons cannot be laid under
//     someone else's.
//
// The page stays usable for SignInConfirmTTL from the moment the code
// arrived, because a person has to read it.

import (
	"crypto/subtle"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"time"

	"mesedi/backend/internal/store"
)

// SignInConfirmTTL is how long the page that asks before a sign-in
// continues can be used, counted from when the code arrived.
const SignInConfirmTTL = 10 * time.Minute

const (
	// signInConfirmCookieName is the cookie that holds the ticket.
	signInConfirmCookieName = "mesedi_signin_confirm"
	signInConfirmPrefix     = "confirm_"
	// signInConfirmFormLimit bounds the form the page sends: two short
	// values and a landing page of at most 1024 bytes.
	signInConfirmFormLimit = 8 << 10
	signInChoiceContinue   = "continue"
	signInChoiceLeave      = "leave"
	// The reasons the dashboard's sign-in page shows a message for.
	signInConfirmFailed = "sign-in-confirm-failed"
	signInNotContinued  = "sign-in-not-continued"
)

// fromThePageItself lets through a request that changes something only
// when the browser marks it as sent by a page of the API's own origin.
// It trusts no other origin.
var fromThePageItself = http.NewCrossOriginProtection()

// signInConfirmPath is where the page is, as a reference relative to
// GET /auth/session-handoff, so the redirect also works when a proxy
// serves the API under a path of its own.
const signInConfirmPath = "session-handoff/confirm"

// signInConfirmPageToken is the value the page's form carries: derived
// from the ticket, so only a page rendered for this ticket holds it.
func signInConfirmPageToken(ticket string) string {
	return hashSHA256Hex("mesedi sign-in page\n" + ticket)
}

// askBeforeSigningIn takes the code out of use, gives this browser the
// ticket of the row that now awaits confirmation, and sends it to the
// page. Of two browsers arriving with one code, only one gets here with
// the code still unused; the other is told the sign-in failed.
func (h *Handlers) askBeforeSigningIn(w http.ResponseWriter, r *http.Request, code *store.SessionHandoffCode, codeHash string, now time.Time) {
	ticket, err := newSignInSecret(signInConfirmPrefix)
	if err != nil {
		h.Logger.Error("session handoff: no random ticket", "error", err.Error())
		h.redirectToSignInError(w, r, "backend-error")
		return
	}
	if err := h.Store.HoldSessionHandoffCodeForConfirmation(r.Context(), codeHash, hashSHA256Hex(ticket), now.Add(SignInConfirmTTL)); err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			h.Logger.Error("session handoff: hold code for confirmation failed", "error", err.Error())
			h.redirectToSignInError(w, r, "backend-error")
			return
		}
		h.redirectToSignInError(w, r, "session-handoff-failed")
		return
	}
	http.SetCookie(w, signInCookie(r, signInConfirmCookieName, ticket, int(SignInConfirmTTL/time.Second)))
	h.Logger.Info("session handoff waits for the person to continue",
		"project_id", code.ProjectID,
		"passed_2fa", code.PassedTwoFactor,
	)
	q := url.Values{}
	if next := r.URL.Query().Get("next"); next != "" {
		q.Set("next", next)
	}
	location := signInConfirmPath
	if len(q) > 0 {
		location += "?" + q.Encode()
	}
	// Written by hand: http.Redirect would turn the relative reference
	// into a path from the root.
	w.Header().Set("Location", location)
	w.WriteHeader(http.StatusSeeOther)
}

// signInConfirmTicket is the ticket in the browser's cookie, "" when
// there is none or it is not one this server wrote.
func signInConfirmTicket(r *http.Request) string {
	ticket := signInCookieValue(r, signInConfirmCookieName)
	if !validSignInSecret(ticket, signInConfirmPrefix) {
		return ""
	}
	return ticket
}

// clearSignInConfirmCookie removes the ticket from the browser.
func clearSignInConfirmCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, signInCookie(r, signInConfirmCookieName, "", -1))
}

// signInConfirmHeaders are on every answer of the page and its buttons:
// nothing is kept, no address is passed on to another site, and no site
// can frame it. The referrer policy is same-origin and not no-referrer:
// under no-referrer a browser sends "Origin: null" with the page's own
// form, and one that does not send Sec-Fetch-Site would then be refused
// by the check of where the buttons were pressed.
func signInConfirmHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("X-Frame-Options", "DENY")
}

// HandleSignInConfirmPage is the GET /auth/session-handoff/confirm
// handler: it shows the page to a browser that holds the ticket of an
// unused, unexpired row, and to no other. It changes nothing.
func (h *Handlers) HandleSignInConfirmPage(w http.ResponseWriter, r *http.Request) {
	signInConfirmHeaders(w)
	next := r.URL.Query().Get("next")
	if _, err := h.dashboardTarget(next); err != nil {
		writeError(w, http.StatusBadRequest, "next must be a path on the dashboard: "+err.Error())
		return
	}
	origin, err := h.dashboardOrigin()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "dashboard address not usable: "+err.Error())
		return
	}
	ticket := signInConfirmTicket(r)
	if ticket == "" {
		h.redirectToSignInError(w, r, signInConfirmFailed)
		return
	}
	row, err := h.Store.GetSessionHandoffCode(r.Context(), hashSHA256Hex(ticket))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		h.Logger.Error("sign-in page: read failed", "error", err.Error())
		h.redirectToSignInError(w, r, "backend-error")
		return
	}
	if err != nil || !row.AwaitsConfirmation || !row.UsedAt.IsZero() || !time.Now().UTC().Before(row.ExpiresAt) {
		clearSignInConfirmCookie(w, r)
		h.redirectToSignInError(w, r, signInConfirmFailed)
		return
	}

	// The buttons post to this origin, and continue then redirects to
	// the dashboard; a browser that applies form-action to that
	// redirect needs the dashboard named too.
	w.Header().Set("Content-Security-Policy",
		"default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'; "+
			"form-action 'self' "+origin.String())
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := signInConfirmPage.Execute(w, signInConfirmView{
		Account:   row.UserID,
		PageToken: signInConfirmPageToken(ticket),
		Next:      next,
		Minutes:   int(SignInConfirmTTL / time.Minute),
		Continue:  signInChoiceContinue,
		Leave:     signInChoiceLeave,
	}); err != nil {
		h.Logger.Warn("sign-in page: not written whole", "error", err.Error())
	}
}

// HandleSignInConfirm is the POST /auth/session-handoff/confirm
// handler, the page's two buttons. Continue starts the session; the
// other button ends the sign-in and leaves the browser as it was.
func (h *Handlers) HandleSignInConfirm(w http.ResponseWriter, r *http.Request) {
	signInConfirmHeaders(w)
	if err := fromThePageItself.Check(r); err != nil {
		writeError(w, http.StatusForbidden,
			"this request did not come from the page that asks before a sign-in continues, so nobody was signed in")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, signInConfirmFormLimit)
	if err := r.ParseForm(); err != nil {
		h.Logger.Warn("sign-in page: form not readable", "error", err.Error())
		writeError(w, http.StatusBadRequest, "the form could not be read")
		return
	}
	target, err := h.dashboardTarget(r.PostForm.Get("next"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "next must be a path on the dashboard: "+err.Error())
		return
	}
	choice := r.PostForm.Get("choice")
	if choice != signInChoiceContinue && choice != signInChoiceLeave {
		writeError(w, http.StatusBadRequest, "choice must be "+signInChoiceContinue+" or "+signInChoiceLeave)
		return
	}
	// Without the ticket and the value only its page holds, nothing is
	// used: a request that has neither leaves the real page working.
	ticket := signInConfirmTicket(r)
	if ticket == "" ||
		subtle.ConstantTimeCompare([]byte(r.PostForm.Get("page")), []byte(signInConfirmPageToken(ticket))) != 1 {
		h.redirectToSignInError(w, r, signInConfirmFailed)
		return
	}

	now := time.Now().UTC()
	row, err := h.Store.UseSessionHandoffConfirmation(r.Context(), hashSHA256Hex(ticket), now)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		h.Logger.Error("sign-in page: use failed", "error", err.Error())
		h.redirectToSignInError(w, r, "backend-error")
		return
	}
	clearSignInConfirmCookie(w, r)
	if err != nil || !now.Before(row.ExpiresAt) {
		h.redirectToSignInError(w, r, signInConfirmFailed)
		return
	}
	if choice == signInChoiceLeave {
		h.Logger.Info("session handoff ended by the person, nobody signed in", "project_id", row.ProjectID)
		h.redirectToSignInError(w, r, signInNotContinued)
		return
	}
	h.startHandedOffSession(w, r, row, target, true, now)
}

// signInConfirmView is what the page shows.
type signInConfirmView struct {
	Account   string
	PageToken string
	Next      string
	Minutes   int
	Continue  string
	Leave     string
}

// signInConfirmPage is the page. html/template escapes every value for
// the place it is written to. It loads nothing and runs no script.
var signInConfirmPage = template.Must(template.New("sign-in-confirm").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex">
<title>Continue signing in to Mesedi?</title>
<style>
:root { color-scheme: light dark; }
body { margin: 0; font-family: system-ui, -apple-system, "Segoe UI", Roboto, sans-serif; line-height: 1.5; }
main { max-width: 30rem; margin: 12vh auto 0; padding: 0 1.25rem; }
.brand { font-size: 1.5rem; font-weight: 500; margin: 0 0 1.5rem; }
h1 { font-size: 1.25rem; margin: 0 0 1rem; }
.account { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 1.05rem; font-weight: 600; overflow-wrap: anywhere; padding: 0.75rem 1rem; border: 1px solid; border-radius: 0.5rem; }
button { display: block; width: 100%; font: inherit; padding: 0.7rem 1rem; margin: 0.75rem 0 0; border: 1px solid; border-radius: 0.5rem; cursor: pointer; overflow-wrap: anywhere; }
.go { font-weight: 600; }
.small { font-size: 0.85rem; opacity: 0.75; margin-top: 1.5rem; }
</style>
</head>
<body>
<main>
<p class="brand">mesedi</p>
<h1>Continue signing in?</h1>
<p>If you continue, this browser is signed in to Mesedi as:</p>
<p class="account">{{.Account}}</p>
<p>You see this page because this sign-in was started in another browser or by a link, or because Mesedi could not match it to this browser. Opening a sign-in link on another device is one such case.</p>
<p>If you did not ask to sign in as this account, choose "Do not sign in". Nobody is signed in then, and if this browser was already signed in it stays as it was.</p>
<form method="post" action="confirm">
<input type="hidden" name="page" value="{{.PageToken}}">
<input type="hidden" name="next" value="{{.Next}}">
<button class="go" type="submit" name="choice" value="{{.Continue}}">Continue as {{.Account}}</button>
<button type="submit" name="choice" value="{{.Leave}}">Do not sign in</button>
</form>
<p class="small">This page works once, for {{.Minutes}} minutes from when it first opened.</p>
</main>
</body>
</html>
`))
