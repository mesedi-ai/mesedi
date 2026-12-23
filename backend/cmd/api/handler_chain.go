package main

// The two middleware chains every request to this server passes
// through, in one place, so a test can serve a route through the very
// chain production uses (halt_stream_socket_test.go). Each of them
// wraps the response writer, and a stream must reach the client
// through all of the wrappers at once; a test that built its own
// chain did not see a wrapper whose flush went nowhere.

import (
	"log/slog"
	"net/http"

	"mesedi/backend/internal/api"
	"mesedi/backend/internal/store"
)

// privateHandlerFor wraps the private routes: the request log, then
// the auth chain. The request-log middleware wraps the auth chain so
// it can read the project and key ids the chain records and capture
// the response status on the way out. Hobby and Enterprise tiers are
// skipped inside the middleware; only Team requests land a row in the
// request_log table, except on a server that takes no payments
// (noPlanLimits), where every project's do.
func privateHandlerFor(st store.Store, logger *slog.Logger, handlers *api.Handlers, noPlanLimits bool, privateMux http.Handler) http.Handler {
	requestLogger := &api.RequestLogger{
		Store:        st,
		Logger:       logger,
		NoPlanLimits: noPlanLimits,
	}
	return requestLogger.Middleware(
		api.NewAuthChain(logger, st, handlers.Abuse)(privateMux),
	)
}

// rootHandlerFor is the top-level chain around every route.
// SecurityHeaders is outermost so its four hardening headers (HSTS,
// X-Content-Type-Options, X-Frame-Options, Referrer-Policy) stamp
// every response, including unauthenticated 401s and 404s that never
// reach the auth chain. NewTopChain handles panic recovery and request
// logging.
func rootHandlerFor(logger *slog.Logger, mux http.Handler) http.Handler {
	return api.SecurityHeaders(api.NewTopChain(logger)(mux))
}
