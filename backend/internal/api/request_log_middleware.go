package api

// HTTP middleware that persists one row per authenticated request to
// the request_log table. Backs the Terms commitment to "share
// the information we have about the key's recent use" on a compromise
// report by capturing arbitrary URL traffic, not just the run-creation
// calls covered by executions.api_key_id.
//
// Scope:
//
//   - Logs ONLY when the request is authenticated. ProjectID and
//     APIKeyID must both be present in the request context (set by
//     AuthAPIKey). Unauthenticated paths (signup, login, marketing
//     redirects) are skipped.
//
//   - Logs ONLY for Team-tier projects. Hobby and Enterprise traffic
//     is skipped. The volume from free-tier Hobby users would dominate
//     the table and balloon Neon storage cost; Enterprise gets a
//     bespoke retention/forensic arrangement contractually and does
//     not need this table. The tier lookup hits GetProject once per
//     authenticated request; for production-typical request volumes
//     the marginal cost is in the low single-digit milliseconds. A
//     server that takes no payments applies no plan limits and logs
//     every project (NoPlanLimits).
//
// Write path:
//
//   The middleware wraps the next handler with a captureResponseWriter
//   so we can read the response's status code after the handler runs.
//   Insert is synchronous; for Team-tier customers it adds a few
//   milliseconds per request. A non-blocking write context with a
//   short timeout protects against rare Neon stalls; a transient
//   insert failure is logged but does not affect the response.
//
// Retention:
//
//   The companion request_log_retention_scheduler purges rows older
//   than 90 days on a daily tick. See request_log_retention_scheduler.go.

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"mesedi/backend/internal/dlp"
	"mesedi/backend/internal/store"
)

// RequestLogger writes a row to the request_log table for each
// authenticated Team-tier request that passes through. Hobby and
// Enterprise tiers are silently skipped.
type RequestLogger struct {
	Store  store.Store
	Logger *slog.Logger

	// WriteTimeout caps the insert. Default 250ms when zero. The
	// insert is on the hot path so this guards against rare Neon
	// stalls turning into request-tail latency spikes.
	WriteTimeout time.Duration

	// NoPlanLimits is set on a server that takes no payments, which
	// applies no plan limits (plan_limits.go): every project's
	// requests are recorded, not only Team's.
	NoPlanLimits bool
}

// Middleware returns a handler that wraps next. Apply after AuthAPIKey
// so the request context already has project + key IDs.
func (rl *RequestLogger) Middleware(next http.Handler) http.Handler {
	if rl.WriteTimeout == 0 {
		rl.WriteTimeout = 250 * time.Millisecond
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Wrap the writer so we can read the status code after the
		// handler runs. http.ResponseWriter has no public accessor
		// for the code; this is the standard idiom.
		crw := &captureResponseWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(crw, r)

		// Only log a request the auth step tied to a project and key,
		// which it records on crw: the project and key it adds to the
		// request's context are on a copy this wrapper never sees, so
		// reading them here found nothing and no row was ever written.
		// Unauth paths (signup, login, etc.) drop out here.
		projectID, keyID := crw.projectID, crw.keyID
		if projectID == "" || keyID == "" {
			return
		}

		// Team-tier gate. The GetProject lookup also gives us the
		// most-current tier, which matters because a customer might
		// have downgraded since their last request; we honor the
		// current tier on every request.
		writeCtx, cancel := context.WithTimeout(context.Background(), rl.WriteTimeout)
		defer cancel()

		project, err := rl.Store.GetProject(writeCtx, projectID)
		if err != nil {
			// Project lookup failed (rare; usually a transient Neon
			// stall). Drop the log silently; we'd rather lose a row
			// than fail the request.
			rl.Logger.Debug("request_log: project lookup failed; skipping",
				"project_id", projectID, "error", err.Error())
			return
		}
		if !rl.NoPlanLimits && normalizeTier(project.Tier) != TierTeam {
			return
		}

		row := &store.RequestLog{
			ProjectID:  projectID,
			APIKeyID:   keyID,
			IPAddress:  clientIP(r),
			Method:     logMethod(r.Method),
			Path:       cleanPath(r.URL.Path),
			StatusCode: crw.status,
			ReceivedAt: time.Now().UTC(),
		}
		if err := rl.Store.CreateRequestLog(writeCtx, row); err != nil {
			rl.Logger.Warn("request_log: insert failed",
				"project_id", projectID,
				"api_key_id", keyID,
				"method", logMethod(r.Method),
				"path", cleanPath(r.URL.Path),
				"error", err.Error())
			return
		}
	})
}

// captureResponseWriter wraps http.ResponseWriter to record the
// status code that downstream handlers wrote. WriteHeader is the
// only mutation point; Write implicitly writes 200 if WriteHeader
// was never called, and the default status field handles that case.
type captureResponseWriter struct {
	http.ResponseWriter
	status int
	// projectID and keyID are recorded by the auth step (recordSender).
	projectID, keyID string
}

func (w *captureResponseWriter) recordSender(projectID, keyID string) {
	w.projectID, w.keyID = projectID, keyID
}

func (w *captureResponseWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the connection beneath, so
// the upload speed floor can set a read deadline through this wrapper
// (TestEveryResponseWriterWrapperUnwraps).
func (w *captureResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Flush and FlushError send what was written so far to the client,
// through http.ResponseController, which follows Unwrap through every
// further wrapper to the connection. Every wrapper has both, so a
// stream reaches the client whichever wrapper is asked, by an
// http.Flusher type check or by a ResponseController, and in whatever
// order the wrappers are stacked
// (TestEveryResponseWriterWrapperFlushesToTheConnection).
func (w *captureResponseWriter) Flush() { _ = w.FlushError() }

func (w *captureResponseWriter) FlushError() error {
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// clientIP returns the client IP as best as we can determine it
// behind Fly's proxy. Fly-Client-IP is set by the proxy on every
// inbound request; fall back to X-Forwarded-For's first entry, then
// to RemoteAddr's host portion.
//
// Each header value is kept only when it is an IP address: off Fly a
// client sets both headers, and any text in them was stored in the
// request log as sent (batch 12 attack review).
func clientIP(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("Fly-Client-IP")); net.ParseIP(v) != nil {
		return v
	}
	if v := r.Header.Get("X-Forwarded-For"); v != "" {
		// First entry is the original client; subsequent entries are
		// intermediate proxies.
		if i := strings.IndexByte(v, ','); i >= 0 {
			v = v[:i]
		}
		if v = strings.TrimSpace(v); net.ParseIP(v) != nil {
			return v
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// pathScanner removes secrets from request paths before they are stored
// or logged: a path can carry a tool name or an id a client chose (owner
// decision G2, 3 December 2026). Built-in rules only; a path belongs to
// no single project's custom patterns.
var pathScanner = sync.OnceValue(func() *dlp.Scanner {
	s, err := dlp.NewScanner(nil)
	if err != nil {
		return nil
	}
	return s
})

// cleanLogText returns client-supplied text bound for a log line (an
// email address, a client header) with any secret replaced by its mark.
// An address such as "ghp_...@example.com" passes the email check and
// was logged as sent (batch 12 attack review).
func cleanLogText(t string) string { return cleanPath(t) }

// logMethod is the request's method as logged or recorded: one of the
// nine standard methods, or OTHER. A client may send any token as its
// method, so logging it as sent would let a request write text of its
// choosing into the logs and the request record.
func logMethod(m string) string {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace:
		return m
	}
	return "OTHER"
}

// cleanPath returns the path with any secret replaced by its mark and
// any NUL or byte that is not UTF-8 replaced by U+FFFD, so a log line,
// an alert or a saved record never carries a client's secret or text
// Postgres cannot keep. Every log or record of a path goes through it:
// the paths are logged before the guard that refuses such text runs.
func cleanPath(p string) string {
	if s := pathScanner(); s != nil {
		p, _ = s.ScanAndRedactDecoded(p)
	}
	p = strings.ToValidUTF8(p, string(utf8.RuneError))
	return strings.ReplaceAll(p, "\x00", string(utf8.RuneError))
}
