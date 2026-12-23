// CORS middleware for the Mesedi backend.
//
// Allows the browser-based Next.js dashboard to call the Fly-hosted API
// directly. Production origins are mesedi.ai (marketing) and
// app.mesedi.ai (dashboard). Preview deployments are served from
// Cloudflare Workers under *.workers.dev; local dev uses
// localhost:3000 (default Next.js dev server). A self-hosted server
// also allows the origin of its own dashboard, MESEDI_DASHBOARD_URL
// (AllowDashboardOrigin), so a dashboard on its own hostname works.
//
// Handles the CORS preflight OPTIONS request inline (returns 204 with
// the appropriate Access-Control-* headers) and forwards everything
// else to the next handler with Access-Control-Allow-Origin and
// Access-Control-Allow-Credentials set on the response.
//
// This middleware runs at the top of the chain so it sees and answers
// the preflight before authMiddleware would reject the OPTIONS request
// for missing Authorization.
package api

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
)

// allowedOrigins is the set of explicit, exact-match origins permitted
// to call this API from a browser. Add new origins by extending this list.
var allowedOrigins = map[string]struct{}{
	"https://mesedi.ai":     {},
	"https://app.mesedi.ai": {},
	"http://localhost:3000": {},
	"http://localhost:3001": {},
	"http://127.0.0.1:3000": {},
}

// dashboardOrigin is the origin of this server's own dashboard, set
// once at start from MESEDI_DASHBOARD_URL. Nil when none is set.
var dashboardOrigin atomic.Pointer[string]

// AllowDashboardOrigin allows the origin of the dashboard at rawURL, in
// addition to the fixed origins above, which stay allowed whatever it
// is. An empty rawURL allows nothing more. The origin is the scheme and
// host of rawURL as a browser sends it: lower case, with no path and
// no default port. The same origin is the one whose pages may act with
// the session cookie (cookie_origin.go), which the fixed origins above
// may not.
func AllowDashboardOrigin(rawURL string) error {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		dashboardOrigin.Store(nil)
		setCookieOrigins(nil)
		return nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("dashboard URL %q: %w", rawURL, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("dashboard URL %q: must start with http:// or https://", rawURL)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || u.User != nil {
		return fmt.Errorf("dashboard URL %q: must name a host and nothing else before it", rawURL)
	}
	origin := scheme + "://" + host
	if strings.Contains(host, ":") {
		origin = scheme + "://[" + host + "]"
	}
	if port := u.Port(); port != "" && !(scheme == "http" && port == "80") && !(scheme == "https" && port == "443") {
		origin += ":" + port
	}
	dashboardOrigin.Store(&origin)
	setCookieOrigins(&origin)
	return nil
}

// isAllowedOrigin reports whether origin should be allowed by CORS.
// Matches exact entries in allowedOrigins, the origin of this server's
// own dashboard (AllowDashboardOrigin), plus any Cloudflare Workers
// preview deployment URL for the mesedi-web project. CF preview URLs
// look like https://mesedi-web.<account-subdomain>.workers.dev or
// https://<hash>-mesedi-web.<account-subdomain>.workers.dev.
func isAllowedOrigin(origin string) bool {
	if _, ok := allowedOrigins[origin]; ok {
		return true
	}
	if own := dashboardOrigin.Load(); own != nil && origin == *own {
		return true
	}
	// Cloudflare Workers preview origins.
	if strings.HasPrefix(origin, "https://") &&
		strings.HasSuffix(origin, ".workers.dev") &&
		strings.Contains(origin, "mesedi-web") {
		return true
	}
	return false
}

// CORSMiddleware returns the middleware that sets CORS headers and
// short-circuits OPTIONS preflight requests with 204.
func CORSMiddleware() Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")

			if origin != "" && isAllowedOrigin(origin) {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Vary", "Origin")
				w.Header().Set("Access-Control-Allow-Credentials", "true")
				// Include PUT because three dashboard endpoints use it:
				// PUT /me/retention, PUT /me/class-severities/{class}
				// and PUT /me/budget-ceiling. Without PUT in
				// this list, the browser preflight rejects those calls with
				// a generic "Failed to fetch" -- the bug user spotted 2026-
				// 05-31 that masked the underlying 403 role-required.
				w.Header().Set("Access-Control-Allow-Methods",
					"GET, POST, PUT, PATCH, DELETE, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers",
					"Authorization, Content-Type, X-Mesedi-Schema-Version")
				w.Header().Set("Access-Control-Max-Age", "86400")
			}

			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}
