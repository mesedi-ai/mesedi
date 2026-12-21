package api

// What each API key role may reach, decided before any handler runs.
//
// The key an agent holds is the key most likely to be taken over, by
// the agent itself or by whatever it reads. Before this gate every key
// could send, and the key signup handed out could also change and
// delete what watches the agent (outside review round 8, N35). So:
//
//   - A send-only key (role "ingest") reaches only the routes the two
//     SDKs call while an agent runs: starting and ending a run, sending
//     its events, and listening for a halt. Every other route refuses
//     it with 403, so it cannot read dashboards, settings, other runs,
//     keys or billing, and cannot change anything.
//   - A read key is view only: it is refused on the sending routes and
//     on every other route that is not a GET. Most of those already
//     need the write or admin role in the handler; this also covers the
//     few that check none, such as two-factor enrollment for the key's
//     own user and AI analysis of a failure group. A read member signed
//     in to the dashboard (a session, not a key) still manages their own
//     two-factor settings.
//   - Write and admin keys, sessions, and keys with no role of their
//     own send as before.
//
// The routes were found by reading every request the SDKs make
// (sdk-python/mesedi: client.py, _shipper.py, observe.py,
// halt_stream.py; sdk-typescript/src: client.ts, observe.ts,
// halt_stream.ts). There is no version handshake route: the schema
// version travels as a header on these same requests. The spend check
// (GET /me/spend/daily) is a tool a person runs, not the agent, and
// reads spend data, so it needs a read key. Triggering a halt (POST
// /executions/{id}/halt) is a person's action from the dashboard; no
// SDK calls it.

import (
	"net/http"

	"mesedi/backend/internal/store"
)

// apiKeyRoleIngest is the send-only role. Members never hold it.
const apiKeyRoleIngest = "ingest"

// sendRoutes are the routes that write a run's record.
var sendRoutes = []string{
	"POST /executions",
	"PATCH /executions/{id}",
	"POST /events",
}

// ingestKeyRoutes are every route a send-only key may reach.
var ingestKeyRoutes = append(append([]string{}, sendRoutes...),
	"GET /executions/{id}/halt-stream",
)

const (
	ingestKeyRefused = "this is a send-only API key: it can only send runs and events " +
		"(POST /executions, PATCH /executions/{id}, POST /events) and listen for halts " +
		"(GET /executions/{id}/halt-stream). To view or change anything else, use a read, " +
		"write or admin key, or sign in to the dashboard."
	readKeySendRefused = "read access is view only and cannot send runs or events. " +
		"Give the agent a send-only key (create one on the dashboard's API keys page), " +
		"or use a write or admin key."
	readKeyChangeRefused = "this is a read API key: it is view only and cannot change anything. " +
		"Use a write or admin key, or sign in to the dashboard."
)

// viewMethod reports whether a request only views: GET, HEAD, or a
// CORS preflight.
func viewMethod(r *http.Request) bool {
	return r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions
}

// routeSet matches a request against a fixed list of route patterns
// with the same matcher the API's own mux uses, so a request is in the
// set exactly when the mux would route it to one of those patterns.
type routeSet struct{ mux *http.ServeMux }

func newRouteSet(patterns []string) routeSet {
	m := http.NewServeMux()
	for _, p := range patterns {
		m.Handle(p, http.NotFoundHandler())
	}
	return routeSet{mux: m}
}

// has reports whether the mux would route r to a pattern in the set.
// A path that only redirects there (an unclean path) counts, because
// the API's mux redirects it the same way instead of serving it.
func (s routeSet) has(r *http.Request) bool {
	_, pattern := s.mux.Handler(r)
	return pattern != ""
}

// keyRoleGate enforces what each role may reach. It runs right after
// authentication, so a refused request is refused before its body is
// read.
func keyRoleGate(st store.Store) Middleware {
	ingestAllowed := newRouteSet(ingestKeyRoutes)
	send := newRouteSet(sendRoutes)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if role, _ := APIKeyRoleFromContext(r.Context()); role == apiKeyRoleIngest {
				if !ingestAllowed.has(r) {
					writeError(w, http.StatusForbidden, ingestKeyRefused)
					return
				}
				next.ServeHTTP(w, r)
				return
			}
			keyID, _ := APIKeyIDFromContext(r.Context())
			isSend := send.has(r)
			if isSend || (keyID != "" && !viewMethod(r)) {
				// The role is looked up only on the sending routes and
				// on a key's changes, so a read costs nothing extra. A
				// key with no role of its own takes its owner's member
				// role, so a read member's key is refused here too.
				role, err := resolveRole(r.Context(), st)
				if err != nil {
					writeError(w, http.StatusInternalServerError, "could not resolve role")
					return
				}
				if role == apiKeyRoleRead {
					msg := readKeyChangeRefused
					if isSend {
						msg = readKeySendRefused
					}
					writeError(w, http.StatusForbidden, msg)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}
