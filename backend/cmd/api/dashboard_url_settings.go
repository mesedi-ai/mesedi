package main

import (
	"log/slog"

	"mesedi/backend/internal/api"
)

// MESEDI_DASHBOARD_URL is the public origin of the dashboard (e.g.
// https://app.mesedi.ai; http://localhost:3000 in local development).
// Set it on every server: when it is empty, each use falls back
// differently.
//   - Links in emails (confirm, sign-in) and the page the session
//     hand-off (GET /auth/session-handoff) redirects to fall back to
//     https://app.mesedi.ai, Mesedi Cloud's dashboard.
//   - Webhook payload deep-links fall back to the scheme and host of
//     the inbound request, which is wrong when the backend and the
//     dashboard live on different hosts.
//   - Team invite links and the playbook docs links lose their origin
//     (a bare path, or no link at all).
//   - CORS allows only the fixed origins in internal/api/cors.go; when
//     set, its origin is allowed too.

// applyDashboardURL lets the browser dashboard of this server, wherever
// it is hosted, call the API (the fixed Cloud and localhost origins
// stay allowed), and warns when emails written to the log would link
// to Mesedi Cloud instead of this server's dashboard.
func applyDashboardURL(logger *slog.Logger, dashboardURL string, emailsLogged bool) {
	if emailsLogged && dashboardURL == "" {
		logger.Warn("MESEDI_DASHBOARD_URL is not set, so the links in logged emails point at Mesedi Cloud (https://app.mesedi.ai), not at this server's dashboard; set it to this dashboard's address")
	}
	if err := api.AllowDashboardOrigin(dashboardURL); err != nil {
		logger.Warn("MESEDI_DASHBOARD_URL is not a usable address, so browsers on it are not allowed to call this API", "error", err.Error())
	}
}
