package api

// The tie between a sign-in and the browser that began it.
//
// Why. The last step of every sign-in is the browser's visit to the API
// with a one-time code (session_handoff.go). A valid code used to sign
// in whichever browser presented it. So another web page could send a
// signed-in person's browser there with a code made for a different
// account, and the person went on working inside that account without
// noticing. An emailed sign-in link had the same weakness.
//
// The check has to be one the API can make by itself at that last step,
// because a planted link goes straight to the API and never passes the
// dashboard server. A cookie only the dashboard's address receives
// cannot do that. So the API keeps the tie in a cookie for its own
// address:
//
//  1. Before a sign-in starts, the dashboard page asks POST
//     /auth/signin-begin, with credentials. The API sets a secret in an
//     HttpOnly cookie for its own address (no Domain) and answers with
//     the tie: a value derived from that secret, never the secret.
//  2. The page hands the tie to the dashboard server, which sends it
//     with the sign-in: to POST /magic-link/start for an emailed link,
//     to POST /signin after Google or GitHub. A paused two-step sign-in
//     and an emailed link keep it in their own row. Every row keeps the
//     tie's SHA-256 only, so a copy of the database ties nothing.
//  3. At the last step the API derives the tie from the browser's
//     cookie again. Only when it matches the one-time code's is the
//     browser signed in at once. Any other browser is shown the page
//     that names the account (session_handoff_confirm.go).
//
// A sign-in that carries no tie (a dashboard from before this, a
// browser that refused the cookie) matches no browser, so every browser
// is asked. That is the safe side.
//
// What the tie is worth to someone else: with a person's tie, a sign-in
// to another account could be tied to that person's browser, which is
// the hole this closes. So the tie is given only to the dashboard's own
// pages (the origins of cookie_origin.go), is never written to a log, a
// URL or an error message, and lasts SignInTieTTL.
//
// The cookie's name carries the __Host- prefix wherever the cookie is
// Secure, which is everywhere but a loopback address. A browser accepts
// a cookie of that name only from the host itself, with no Domain, so a
// page on a sibling address (the status page) cannot plant one.

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"time"

	"mesedi/backend/internal/store"
)

// SignInTieTTL is how long a browser keeps its tie after it last began
// a sign-in. It is longer than the longest sign-in: an emailed link is
// good for 15 minutes, a paused two-step sign-in for 5 more, the
// one-time code for 1.
const SignInTieTTL = 30 * time.Minute

// signInTieCookieName is the cookie that holds the browser's secret.
const signInTieCookieName = "mesedi_signin_tie"

// hostOnlyCookiePrefix makes a browser refuse the cookie unless the
// host itself set it, Secure, with Path / and no Domain.
const hostOnlyCookiePrefix = "__Host-"

const (
	signInTieSecretPrefix = "tiesecret_"
	signInTiePrefix       = "tie_"
	signInTieSecretBytes  = 32
	sha256HexLen          = 64
)

// SignInBeginResponse is what POST /auth/signin-begin answers.
type SignInBeginResponse struct {
	OK bool `json:"ok"`
	// BrowserTie is the tie the dashboard sends on with the sign-in.
	BrowserTie string `json:"browser_tie"`
}

// HandleSignInBegin is the POST /auth/signin-begin handler: it gives the
// browser its secret cookie, or keeps the one it has for another
// SignInTieTTL, and answers with the tie. It reads and saves nothing.
func (h *Handlers) HandleSignInBegin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if fromAnotherPage(r) {
		writeError(w, http.StatusForbidden,
			"a sign-in can be begun only from the dashboard's own pages ("+
				strings.Join(cookieOrigins.Load().dashboards, ", ")+"), so nothing was begun")
		return
	}
	secret := signInTieSecret(r)
	if secret == "" {
		fresh, err := newSignInSecret(signInTieSecretPrefix)
		if err != nil {
			h.Logger.Error("sign-in begin: no random secret", "error", err.Error())
			writeError(w, http.StatusInternalServerError, "the sign-in could not be begun; try again")
			return
		}
		secret = fresh
	}
	http.SetCookie(w, signInCookie(r, signInTieCookieName, secret, int(SignInTieTTL/time.Second)))
	writeJSON(w, http.StatusOK, SignInBeginResponse{OK: true, BrowserTie: signInTieFromSecret(secret)})
}

// newSignInSecret returns prefix followed by 256 random bits.
func newSignInSecret(prefix string) (string, error) {
	buf := make([]byte, signInTieSecretBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("random sign-in secret: %w", err)
	}
	return prefix + base64.RawURLEncoding.EncodeToString(buf), nil
}

// validSignInSecret reports whether v is prefix followed by exactly the
// characters newSignInSecret writes.
func validSignInSecret(v, prefix string) bool {
	rest, ok := strings.CutPrefix(v, prefix)
	if !ok || len(rest) != base64.RawURLEncoding.EncodedLen(signInTieSecretBytes) {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(rest)
	return err == nil
}

// signInTieFromSecret derives the tie from the cookie's secret. One way:
// the tie does not give the secret back.
func signInTieFromSecret(secret string) string {
	return signInTiePrefix + hashSHA256Hex("mesedi sign-in tie\n"+secret)
}

// isSHA256Hex reports whether v is 64 lower case hex digits.
func isSHA256Hex(v string) bool {
	if len(v) != sha256HexLen {
		return false
	}
	for _, c := range v {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// hashSignInTie returns what a row keeps of a tie: its SHA-256. Anything
// that is not a tie as signInTieFromSecret writes it gives "", which
// ties the sign-in to no browser.
func hashSignInTie(tie string) string {
	rest, ok := strings.CutPrefix(tie, signInTiePrefix)
	if !ok || !isSHA256Hex(rest) {
		return ""
	}
	return hashSHA256Hex(tie)
}

// signInTieHashFrom picks what a sign-in's row keeps from what the
// dashboard server sent: the tie itself when it sent one, else the hash
// GET /magic-link/verify gave it for an emailed link, else nothing.
func signInTieHashFrom(tie, tieHash string) string {
	if h := hashSignInTie(tie); h != "" {
		return h
	}
	if isSHA256Hex(tieHash) {
		return tieHash
	}
	return ""
}

// signInCookieName is name as this request's browser must hold it.
func signInCookieName(r *http.Request, name string) string {
	if isLoopbackHost(requestHostName(r)) {
		return name
	}
	return hostOnlyCookiePrefix + name
}

// signInCookie is a cookie of the sign-in's last step, with the
// attributes they all share: for the API's own address alone (no
// Domain, Path /), HttpOnly, SameSite Lax so it comes with the browser
// when another site sends it here, Secure except on a loopback address.
func signInCookie(r *http.Request, name, value string, maxAge int) *http.Cookie {
	c := &http.Cookie{
		Name:     signInCookieName(r, name),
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

// signInCookieValue reads one of those cookies, "" when it is not there.
func signInCookieValue(r *http.Request, name string) string {
	c, err := r.Cookie(signInCookieName(r, name))
	if err != nil {
		return ""
	}
	return c.Value
}

// signInTieSecret is the secret in the browser's cookie, "" when there
// is none or it is not one this server wrote.
func signInTieSecret(r *http.Request) string {
	secret := signInCookieValue(r, signInTieCookieName)
	if !validSignInSecret(secret, signInTieSecretPrefix) {
		return ""
	}
	return secret
}

// beganByThisBrowser reports whether the browser sending r is the one
// that began the sign-in code stands for. A sign-in with no tie was
// begun by no browser the API can name.
func beganByThisBrowser(r *http.Request, code *store.SessionHandoffCode) bool {
	if code.BrowserTieHash == "" {
		return false
	}
	secret := signInTieSecret(r)
	if secret == "" {
		return false
	}
	own := hashSignInTie(signInTieFromSecret(secret))
	return subtle.ConstantTimeCompare([]byte(own), []byte(code.BrowserTieHash)) == 1
}
