package api

// Requests that act with the session cookie must come from the
// dashboard's own pages.
//
// A browser attaches the session cookie to a request from any page on
// the same site as the API: for api.mesedi.ai that is every mesedi.ai
// address, the status page and the marketing site included. SameSite
// only keeps the cookie off requests from other sites. So a script on a
// sibling address could send a request that changes something, and the
// signed-in person's browser would add the cookie to it.
//
// The rule: a request authenticated by the session cookie, with a
// method other than GET, HEAD or OPTIONS, is refused with 403 when the
// browser marks it as coming from a page of any origin other than the
// dashboard's. POST /auth/logout is held to the same rule, since ending
// the session is all it does. The check is the Go standard library's
// net/http.CrossOriginProtection, which reads the two marks a browser
// puts on a request and a page cannot change: Sec-Fetch-Site, and
// Origin on older browsers.
//
// What is not affected:
//   - A request with an API key (Authorization: Bearer). A page cannot
//     add that header for the browser, so there is nothing to forge.
//   - A program that is not a browser. It sends neither mark, and the
//     standard library lets such a request through.
//   - A page served from the API's own address (Sec-Fetch-Site:
//     same-origin), and a request the person started themselves from
//     the address bar or a bookmark (none).
//   - Reads (GET, HEAD) and preflights (OPTIONS).
//
// Which origin is the dashboard's:
//   - MESEDI_DASHBOARD_URL set: that origin, and no other.
//   - Unset: https://app.mesedi.ai, the same fallback the session
//     hand-off redirects to (session_handoff.go). When the request also
//     reached the API on this machine's own address (localhost, a
//     loopback address), the local development origins the CORS list
//     already allows are taken as the dashboard too, so a dashboard on
//     http://localhost:3000 works against a local API with nothing set.
//
// This list is narrower than the CORS list on purpose (cors.go): the
// marketing site and preview deployments may call the API from a
// browser, but may not act with a person's session.

import (
	"net/http"
	"strings"
	"sync/atomic"
)

// fallbackDashboardOrigin is the dashboard taken when none is set.
const fallbackDashboardOrigin = "https://app.mesedi.ai"

// localDashboardOrigins are the dashboards of local development, taken
// only with no dashboard set and only on a request that reached the API
// on this machine's own address.
var localDashboardOrigins = []string{
	"http://localhost:3000",
	"http://localhost:3001",
	"http://127.0.0.1:3000",
}

// cookieOriginChecks holds the two checks: everywhere for a request to
// any address, onThisMachine for one that reached the API on this
// machine's own address. dashboards names the origins of everywhere,
// for the refusal.
type cookieOriginChecks struct {
	everywhere    *http.CrossOriginProtection
	onThisMachine *http.CrossOriginProtection
	dashboards    []string
}

var cookieOrigins atomic.Pointer[cookieOriginChecks]

func init() { setCookieOrigins(nil) }

// setCookieOrigins rebuilds the checks for the configured dashboard
// origin, nil when none is set. AllowDashboardOrigin calls it whenever
// that origin changes.
func setCookieOrigins(configured *string) {
	everywhere := []string{fallbackDashboardOrigin}
	onThisMachine := append([]string{fallbackDashboardOrigin}, localDashboardOrigins...)
	if configured != nil {
		everywhere = []string{*configured}
		onThisMachine = everywhere
	}
	cookieOrigins.Store(&cookieOriginChecks{
		everywhere:    trustOnly(everywhere),
		onThisMachine: trustOnly(onThisMachine),
		dashboards:    everywhere,
	})
}

// trustOnly returns a check that lets a marked request through only from
// one of origins. An origin the standard library does not take as one is
// left out, which trusts less, never more.
func trustOnly(origins []string) *http.CrossOriginProtection {
	check := http.NewCrossOriginProtection()
	for _, origin := range origins {
		_ = check.AddTrustedOrigin(origin)
	}
	return check
}

// fromAnotherPage reports whether the browser marks r as a request that
// changes something sent by a page that is not the dashboard.
func fromAnotherPage(r *http.Request) bool {
	checks := cookieOrigins.Load()
	check := checks.everywhere
	if isLoopbackHost(requestHostName(r)) {
		check = checks.onThisMachine
	}
	return check.Check(r) != nil
}

// refuseFromAnotherPage answers 403 and reports true when r must not act
// with the session cookie because of the page it came from.
func refuseFromAnotherPage(w http.ResponseWriter, r *http.Request) bool {
	if !fromAnotherPage(r) {
		return false
	}
	writeError(w, http.StatusForbidden,
		"this request came with the sign-in cookie from a page that is not the dashboard, so it was refused: "+
			"with the cookie, a request that changes something is accepted only from the dashboard ("+
			strings.Join(cookieOrigins.Load().dashboards, ", ")+
			"). Make the change in the dashboard, or send the request with an API key.")
	return true
}
