package api

// POST /auth/logout, destroys the caller's session (Batch 2).
//
// The endpoint is intentionally not behind authMiddleware: a customer
// who has already lost their session row (expired, kicked from the
// org, key revoked) should still be able to click Sign Out without
// hitting a 401. The cookie clearing happens regardless of whether
// the lookup found a row.
//
// The contract is server-side delete + Set-Cookie-with-Max-Age=0
// so the browser drops the cookie too. Returns 204 No Content on
// success and on idempotent retry. A request the browser marks as
// coming from a page that is not the dashboard is refused with 403.

import (
	"context"
	"net/http"
)

// HandleAuthLogout is the POST /auth/logout handler.
func (h *Handlers) HandleAuthLogout(w http.ResponseWriter, r *http.Request) {
	// A page that is not the dashboard must not be able to sign the
	// person out: the same rule as every other request that acts with
	// the session cookie (cookie_origin.go). Nothing is ended and no
	// cookie is cleared.
	if refuseFromAnotherPage(w, r) {
		return
	}
	// Read every session cookie; none is a no-op success. A browser
	// can hold two during the move to the API-only cookie: the one the
	// API set for its own address and an older one set for all of
	// mesedi.ai. Both sessions end.
	for _, cookie := range r.CookiesNamed(SessionCookieName) {
		if cookie.Value == "" {
			continue
		}
		tokenHash := HashSessionToken(cookie.Value)
		// Fire-and-forget: a slow DB write should not delay the
		// logout response. The expired Set-Cookie below takes
		// effect regardless of whether the DB delete succeeds.
		go func(hash string) {
			_ = h.Store.DeleteSession(context.Background(), hash)
		}(tokenHash)
	}

	// Clear the cookies on the browser regardless. A browser removes
	// a cookie only when the clearing Set-Cookie has the same name,
	// Domain and Path as the one that set it (the other attributes do
	// not matter), so the API's own cookie is cleared with no Domain
	// and the older one with Domain=mesedi.ai (session_handoff.go).
	clearSessionCookies(w, r)

	w.WriteHeader(http.StatusNoContent)
}
