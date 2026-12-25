package api

// GET /auth/session-handoff: the browser's one hop to the API after a
// sign-in, where the API sets the session cookie for its own address.
//
// Why. The session cookie is what authenticates the dashboard to the
// API, and it can weaken monitoring. It used to be set by the dashboard
// server with Domain=.mesedi.ai, so every mesedi.ai address received
// it, the status page (run by an outside provider) included. It is now
// set by the API for its own address alone: no Domain attribute, so
// the website, the dashboard pages and the status page never receive
// it (owner decision, 21 December 2026: API address only).
//
// How. /signin and /auth/2fa-verify no longer return a session token
// to the dashboard server. They return a one-time code, valid for
// SessionHandoffTTL, stored only as its SHA-256. The dashboard server
// sends the browser here with that code and the dashboard page to land
// on. The landing page must be a path on the configured dashboard
// (MESEDI_DASHBOARD_URL), so this is never an open redirect.
//
// Which browser. The code alone does not sign a browser in. When the
// browser is the one that began the sign-in (signin_tie.go), this
// handler takes the code once, creates the session, sets the cookie,
// removes any older cookie of the same name set for all of mesedi.ai,
// and redirects (303) to the landing page. Any other browser, whether
// it opened an emailed link on another device or was sent here by
// another page, is not signed in: the code is taken out of use, and the
// browser is sent to the page that names the account and asks before
// anything is signed in (session_handoff_confirm.go).
//
// Local development: the dashboard on localhost:3000 and the API on
// localhost:8080 share the cookie, because cookies ignore the port. Set
// MESEDI_DASHBOARD_URL=http://localhost:3000 on the API so the redirect
// lands on the local dashboard. On a loopback address the cookie is
// sent without Secure, since the local API is plain http.

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"mesedi/backend/internal/store"
)

// SessionHandoffTTL is how long a handoff code can be presented. The
// browser follows the redirect at once, so a minute is ample, and a
// code that leaks after that is useless even before it is used. A
// person reading the page that asks before a sign-in continues has
// longer, SignInConfirmTTL, counted from the moment the code arrived.
const SessionHandoffTTL = 60 * time.Second

// sessionHandoffCodeBytes is the code's randomness: 32 bytes, 256 bits.
const sessionHandoffCodeBytes = 32

// legacySessionCookieDomain is the Domain the dashboard server used to
// set the session cookie with. A browser may still hold such a cookie;
// the handoff and sign-out remove it.
const legacySessionCookieDomain = "mesedi.ai"

// defaultSessionHandoffNext is where the browser lands when the
// dashboard server names no page.
const defaultSessionHandoffNext = "/app"

// issueSessionHandoffCode stores a new code for a session the browser
// will start by redeeming it, and returns the raw code (shown once) and
// when it expires. browserTieHash is the SHA-256 of the tie of the
// browser that began the sign-in, "" when the sign-in carried none.
func (h *Handlers) issueSessionHandoffCode(r *http.Request, userID, projectID string, passedTwoFactor bool, browserTieHash string, now time.Time) (string, time.Time, error) {
	buf := make([]byte, sessionHandoffCodeBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", time.Time{}, fmt.Errorf("random handoff code: %w", err)
	}
	raw := "handoff_" + base64.RawURLEncoding.EncodeToString(buf)
	expiresAt := now.Add(SessionHandoffTTL)
	if err := h.Store.CreateSessionHandoffCode(r.Context(), &store.SessionHandoffCode{
		CodeHash:        hashSHA256Hex(raw),
		UserID:          userID,
		ProjectID:       projectID,
		PassedTwoFactor: passedTwoFactor,
		BrowserTieHash:  browserTieHash,
		CreatedAt:       now,
		ExpiresAt:       expiresAt,
	}); err != nil {
		return "", time.Time{}, err
	}
	return raw, expiresAt, nil
}

// HandleSessionHandoff is the GET /auth/session-handoff handler.
func (h *Handlers) HandleSessionHandoff(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")

	// The landing page is checked before the code is touched, so a
	// refused request leaves the code usable by the real redirect.
	target, err := h.dashboardTarget(r.URL.Query().Get("next"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "next must be a path on the dashboard: "+err.Error())
		return
	}

	// The code is read first and used only once it is known which way
	// this browser goes, so a browser that is shown the page has not
	// used the sign-in up.
	now := time.Now().UTC()
	codeHash := hashSHA256Hex(r.URL.Query().Get("code"))
	code, err := h.Store.GetSessionHandoffCode(r.Context(), codeHash)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			h.Logger.Error("session handoff: read code failed", "error", err.Error())
			h.redirectToSignInError(w, r, "backend-error")
			return
		}
		h.redirectToSignInError(w, r, "session-handoff-failed")
		return
	}
	// A row that awaits confirmation is no longer a code: only the
	// page's continue can use it.
	if code.AwaitsConfirmation || !code.UsedAt.IsZero() || !now.Before(code.ExpiresAt) {
		h.redirectToSignInError(w, r, "session-handoff-failed")
		return
	}

	if !beganByThisBrowser(r, code) {
		h.askBeforeSigningIn(w, r, code, codeHash, now)
		return
	}

	used, err := h.Store.UseSessionHandoffCode(r.Context(), codeHash, now)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			h.Logger.Error("session handoff: use code failed", "error", err.Error())
			h.redirectToSignInError(w, r, "backend-error")
			return
		}
		h.redirectToSignInError(w, r, "session-handoff-failed")
		return
	}
	h.startHandedOffSession(w, r, used, target, false, now)
}

// startHandedOffSession creates the session a used code or a confirmed
// page stands for, sets the session cookie for the API's own address
// and redirects to target, a page on the dashboard. confirmed says the
// person pressed continue on the page that names the account.
func (h *Handlers) startHandedOffSession(w http.ResponseWriter, r *http.Request, code *store.SessionHandoffCode, target string, confirmed bool, now time.Time) {
	// A person may switch the second step on while a code, or the page
	// that asks, is still waiting. A sign-in that passed the first step
	// alone is then no longer enough, and they sign in again.
	if !code.PassedTwoFactor {
		_, err := h.Store.GetUserTOTP(r.Context(), code.UserID)
		if err == nil {
			h.Logger.Info("session handoff refused: the second step was switched on after this sign-in began",
				"project_id", code.ProjectID)
			reason := "session-handoff-failed"
			if confirmed {
				reason = signInConfirmFailed
			}
			h.redirectToSignInError(w, r, reason)
			return
		}
		if !errors.Is(err, store.ErrNotFound) {
			h.Logger.Error("session handoff: refused, the second step could not be looked up",
				"error", err.Error(), "project_id", code.ProjectID)
			h.redirectToSignInError(w, r, "backend-error")
			return
		}
	}

	rawSess, sessHash, err := MintSessionToken()
	if err != nil {
		h.Logger.Error("session handoff: mint session token failed", "error", err.Error())
		h.redirectToSignInError(w, r, "backend-error")
		return
	}
	if err := h.Store.CreateSession(r.Context(), &store.Session{
		TokenHash:       sessHash,
		UserID:          code.UserID,
		ProjectID:       code.ProjectID,
		CreatedAt:       now,
		ExpiresAt:       now.Add(SessionTTL),
		LastUsedAt:      now,
		UserAgent:       h.sessionUserAgent(r.Context(), r.Header.Get("User-Agent")),
		IPAddress:       extractClientIP(r),
		PassedTwoFactor: code.PassedTwoFactor,
	}); err != nil {
		h.Logger.Error("session handoff: persist session failed",
			"error", err.Error(), "project_id", code.ProjectID)
		h.redirectToSignInError(w, r, "backend-error")
		return
	}

	setSessionCookie(w, r, rawSess, int(SessionTTL/time.Second))
	h.Logger.Info("session handoff redeemed",
		"project_id", code.ProjectID,
		"email", cleanLogText(code.UserID),
		"passed_2fa", code.PassedTwoFactor,
		"confirmed_on_page", confirmed,
	)
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// redirectToSignInError sends the browser to the dashboard's sign-in
// page with a reason it shows as a message.
func (h *Handlers) redirectToSignInError(w http.ResponseWriter, r *http.Request, reason string) {
	target, err := h.dashboardTarget("/login?status=sso-error&reason=" + url.QueryEscape(reason))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "dashboard address not usable: "+err.Error())
		return
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// dashboardOrigin is the configured dashboard's scheme and host, with
// the same fallback the sign-in emails use.
func (h *Handlers) dashboardOrigin() (*url.URL, error) {
	base := h.DashboardURL
	if base == "" {
		base = "https://app.mesedi.ai"
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, fmt.Errorf("dashboard address: %w", err)
	}
	if (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, errors.New("dashboard address must be an http or https origin")
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}, nil
}

// dashboardTarget turns next, a path with an optional query, into an
// address on the dashboard's own origin. Anything that could name
// another origin is refused: a scheme, a host, a path that does not
// start with exactly one slash, a backslash or a control character.
func (h *Handlers) dashboardTarget(next string) (string, error) {
	if next == "" {
		next = defaultSessionHandoffNext
	}
	if len(next) > 1024 {
		return "", errors.New("too long")
	}
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") {
		return "", errors.New("not a path starting with a single slash")
	}
	for _, c := range next {
		if c == '\\' || c < 0x20 || c == 0x7f {
			return "", errors.New("holds a backslash or a control character")
		}
	}
	rel, err := url.Parse(next)
	if err != nil {
		return "", errors.New("not a valid path")
	}
	if rel.Scheme != "" || rel.Host != "" || rel.User != nil || rel.Opaque != "" {
		return "", errors.New("names an origin")
	}
	origin, err := h.dashboardOrigin()
	if err != nil {
		return "", err
	}
	out := origin.ResolveReference(rel)
	if out.Scheme != origin.Scheme || out.Host != origin.Host {
		return "", errors.New("leaves the dashboard")
	}
	return out.String(), nil
}

// requestHostName is the request's host without its port, in lower case.
func requestHostName(r *http.Request) string {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(strings.Trim(host, "[]"))
}

// isLoopbackHost reports whether host is this machine, where the API
// runs over plain http in local development.
func isLoopbackHost(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// underLegacyCookieDomain reports whether a browser talking to host
// could hold a session cookie set for all of mesedi.ai.
func underLegacyCookieDomain(host string) bool {
	return host == legacySessionCookieDomain || strings.HasSuffix(host, "."+legacySessionCookieDomain)
}

// sessionCookie is the session cookie with the attributes it is always
// set and cleared with: no Domain, so only the API's own address gets
// it; Path /; HttpOnly; SameSite Lax; Secure except on a loopback
// address. A cookie is cleared only by one with the same name, Domain
// and Path, so set and clear must both come from here.
func sessionCookie(r *http.Request, value string, maxAge int) *http.Cookie {
	c := &http.Cookie{
		Name:     SessionCookieName,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   !isLoopbackHost(requestHostName(r)),
		SameSite: http.SameSiteLaxMode,
	}
	if maxAge < 0 {
		c.Expires = time.Unix(0, 0)
	}
	return c
}

// setSessionCookie sets the session cookie for the API's own address
// and removes any older one set for all of mesedi.ai, which would
// otherwise keep reaching every mesedi.ai address.
func setSessionCookie(w http.ResponseWriter, r *http.Request, raw string, maxAge int) {
	http.SetCookie(w, sessionCookie(r, raw, maxAge))
	clearLegacySessionCookie(w, r)
}

// clearSessionCookies removes the session cookie for the API's own
// address and any older one set for all of mesedi.ai.
func clearSessionCookies(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, sessionCookie(r, "", -1))
	clearLegacySessionCookie(w, r)
}

// clearLegacySessionCookie removes a session cookie set with
// Domain=.mesedi.ai. Sent only to a mesedi.ai address: a browser
// refuses a cookie for a domain the request is not under.
func clearLegacySessionCookie(w http.ResponseWriter, r *http.Request) {
	if !underLegacyCookieDomain(requestHostName(r)) {
		return
	}
	c := sessionCookie(r, "", -1)
	c.Domain = legacySessionCookieDomain
	http.SetCookie(w, c)
}
