// Server-to-server sign-in handler (POST /signin, commit 1).
//
// Architecture. The dashboard server (Cloudflare Workers running the
// Next.js routes under /api/oauth/*/callback and /api/magic-link/verify)
// has two ways it learns a verified email belongs to a real human:
//
//   1. SSO callback: provider exchanged code -> access token -> verified
//      email at Google/GitHub. Email ownership proven by the OAuth
//      handshake (the provider sent back a verified email).
//
//   2. Magic-link verify (commit 2): the customer clicked a one-time
//      link emailed to them; possession of the token in the URL proves
//      the email belongs to the person clicking.
//
// Once email ownership is proven, the dashboard server needs to put a
// valid bearer credential into the customer's browser so subsequent
// /me/* dashboard calls authenticate as that customer's project. The
// dashboard server cannot mint API keys itself (it does not have
// database access; the backend on Fly does). So it calls this
// endpoint, hands us the email + source, gets back a fresh API key,
// and ships that key to the browser via a short-lived cookie.
//
// Trust boundary. /signin is a public HTTP endpoint on the Mesedi
// backend (api.mesedi.ai), and the email parameter is whatever the
// caller hands us -- there is no second factor here. The dashboard
// server's OAuth callback / magic-link verify ARE the trust boundary:
// they call /signin only after the email-ownership proof completes.
// To stop random unauthenticated callers from minting login keys
// for any email by hitting /signin directly, we require a shared
// secret in the X-Mesedi-Signin-Secret header. Constant-time compare.
// Empty SigninSecret (not configured) disables the endpoint with 503.
//
// What gets minted. A fresh mesedi_sk_* key tagged source='sso_login'
// or source='magic_link' (controlled by request body) with
// expires_at = now + 7 days. The store layer filters these
// session-grade rows out of the customer-facing /admin/api-keys
// listing (design note) so the customer never sees them.
//
// What does NOT happen here. We do not revoke existing keys: the
// customer's signup key + any manually-minted SDK keys keep working
// untouched. We do not return the customer's original key: keys are
// stored as SHA-256 hashes, so it is not recoverable. We do not
// create new projects: if the email has no project, return 404 with a
// clear "no account for this email" error, and the dashboard caller
// surfaces that as a /signup redirect instead.
//
// Audit log. Every successful /signin writes one audit_events row
// with action='sso_login' (or 'magic_link'), actor_email=the
// signed-in email, actor_key_id=the freshly-minted key id, and
// metadata_json describing the source. Failures (404, 401) do NOT
// write audit rows; we only audit successful auth events for now.

package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"mesedi/backend/internal/store"
)

// SigninRequest is the wire shape POST /signin accepts. Source must
// be one of the two session-grade APIKeySource* constants; any other
// value (including "manual" / "signup") is rejected to prevent the
// dashboard server from accidentally minting a long-lived key via the
// session endpoint.
type SigninRequest struct {
	Email  string `json:"email"`
	Source string `json:"source"`
	// BrowserTie is the tie of the browser that began this sign-in, as
	// POST /auth/signin-begin gave it to the dashboard page
	// (signin_tie.go). Only that browser is signed in at the last step
	// without being asked. Left out, or not a tie, the sign-in is tied
	// to no browser and every browser is asked.
	BrowserTie string `json:"browser_tie,omitempty"`
	// BrowserTieHash is for a sign-in by emailed link: what GET
	// /magic-link/verify returned, the SHA-256 of the tie of the
	// browser that asked for the link. Read only when BrowserTie is not
	// a tie.
	BrowserTieHash string `json:"browser_tie_hash,omitempty"`
}

// SigninResponse is the wire shape returned on a successful /signin.
// Mirrors SignupResponse so the dashboard server's OAuth callback and
// magic-link verify can share a single cookie-write code path.
type SigninResponse struct {
	OK bool `json:"ok"`
	// APIKey is the legacy mesedi_sk_... bearer the dashboard used
	// before . As of step 4 (2026-06-16) we only populate it
	// when no HandoffCode could be issued, so the dashboard's worker
	// route has a fallback credential to write into the legacy
	// localStorage path. On the happy path APIKey is empty and the
	// omitempty tag drops it from the JSON wire payload entirely.
	APIKey      string `json:"api_key,omitempty"`
	ProjectID   string `json:"project_id"`
	ProjectName string `json:"project_name"`
	KeyPrefix   string `json:"key_prefix"`
	Warning     string `json:"warning"`
	// HandoffCode is the one-time code the dashboard Worker sends the
	// browser to GET /auth/session-handoff with. The API redeems it
	// once, creates the session there and sets the session cookie for
	// its own address alone, so the Worker never holds the session
	// token (session_handoff.go). Only the code's SHA-256 is stored;
	// the raw value is shown exactly once, in this response. Empty
	// only if the code could not be stored; the dashboard treats it
	// as the success signal.
	HandoffCode string `json:"handoff_code,omitempty"`
	// HandoffExpiresAt is when HandoffCode stops working, as an
	// RFC 3339 string: SessionHandoffTTL after it was issued.
	HandoffExpiresAt string `json:"handoff_expires_at,omitempty"`
	// NeedsTOTP is true when the user has 2FA enabled and
	// the signin path is pausing for the customer to enter their
	// authenticator-app code. When true, HandoffCode is empty and
	// PendingToken / PendingTokenExpiresAt are populated; the
	// dashboard Worker should redirect to the 6-digit-code prompt
	// page and POST {pending_token, code} to /auth/2fa-verify when
	// the customer submits.
	NeedsTOTP             bool   `json:"needs_2fa,omitempty"`
	PendingToken          string `json:"pending_2fa_token,omitempty"`
	PendingTokenExpiresAt string `json:"pending_2fa_expires_at,omitempty"`
}

// signinHeaderSecret is the name of the request header the dashboard
// server uses to present the shared secret. Distinct from
// "Authorization" so it cannot be mistaken for a customer bearer
// token in logs / WAF rules / load-balancer headers stripping.
const signinHeaderSecret = "X-Mesedi-Signin-Secret"

// HandleSignin is the POST /signin handler. See the file-level doc
// comment for the trust model and the wire contract.
func (h *Handlers) HandleSignin(w http.ResponseWriter, r *http.Request) {
	// 1. Gate the endpoint on the shared secret being configured.
	//    Local dev without MESEDI_SIGNIN_SECRET set must NOT silently
	//    accept all callers; we 503 so the dashboard server's OAuth
	//    callback surfaces a "backend not configured" error and we
	//    notice quickly during smoke tests.
	if h.SigninSecret == "" {
		writeError(w, http.StatusServiceUnavailable,
			"signin endpoint not configured (MESEDI_SIGNIN_SECRET unset)")
		return
	}

	// 2. Constant-time compare the request's header secret against
	//    the configured value. Equal-length compare avoids the
	//    length-channel leak from naive string equality. If the
	//    header is missing or wrong, return 401 with a deliberately
	//    vague message; we do NOT want to confirm "the header was
	//    present but the value was wrong" because that helps brute
	//    force the secret one character at a time.
	presented := r.Header.Get(signinHeaderSecret)
	if subtle.ConstantTimeCompare([]byte(presented), []byte(h.SigninSecret)) != 1 {
		writeError(w, http.StatusUnauthorized, "signin requires server-to-server credential")
		return
	}

	// 3. Decode + validate body. Conservative caps on field lengths
	//    so a malformed dashboard call cannot blow up the JSON
	//    parser or thunder through the email regex.
	var req SigninRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	email := strings.ToLower(strings.TrimSpace(req.Email))
	if email == "" {
		writeError(w, http.StatusBadRequest, "email is required")
		return
	}
	if len(email) > 254 {
		writeError(w, http.StatusBadRequest, "email is too long")
		return
	}
	if !emailRegex.MatchString(email) {
		writeError(w, http.StatusBadRequest, "email format is invalid")
		return
	}
	source := strings.TrimSpace(req.Source)
	if source != store.APIKeySourceSSOLogin && source != store.APIKeySourceMagicLink {
		// Reject any source other than the two session-grade values.
		// In particular, refuse "signup" / "manual" so the dashboard
		// server cannot accidentally mint a long-lived key here.
		writeError(w, http.StatusBadRequest,
			"source must be 'sso_login' or 'magic_link'")
		return
	}
	// Which browser began this sign-in, as the SHA-256 the rows keep.
	// Empty when the dashboard server sent no tie.
	browserTieHash := signInTieHashFrom(req.BrowserTie, req.BrowserTieHash)

	// 4. Look up the most recent project for this email. 404 is the
	//    expected "no account" response; the dashboard server's
	//    OAuth callback maps this to a friendly redirect such as
	//    /signup?reason=no-account-for-email.
	project, err := h.Store.GetMostRecentProjectByOwnerEmail(r.Context(), email)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no account exists for that email")
		return
	}
	if err != nil {
		h.Logger.Error("signin: lookup project failed",
			"error", err.Error(), "email", cleanLogText(email))
		writeError(w, http.StatusInternalServerError,
			"failed to look up account: "+err.Error())
		return
	}

	// 4b. Find out whether this person switched the second step on,
	//     before anything is saved. When that cannot be read, nobody
	//     is signed in on the first step alone: the request is
	//     refused, no key and no audit row is left behind, and the
	//     person signs in again.
	_, totpErr := h.Store.GetUserTOTP(r.Context(), email)
	if totpErr != nil && !errors.Is(totpErr, store.ErrNotFound) {
		h.Logger.Error("signin: refused, the second step could not be looked up",
			"error", totpErr.Error(), "email", cleanLogText(email))
		writeError(w, http.StatusInternalServerError,
			"the second step of this sign-in could not be checked, so nobody was signed in: sign in again")
		return
	}
	secondStepOn := totpErr == nil

	// 5. Mint a fresh API key bound to that project. Tagged with
	//    source = request.source and expires_at = now + 7 days so
	//    the store layer hides it from the customer-facing listing
	//    AND the existing time-boxed-credentials check rejects the
	//    bearer once the window closes. We persist the source-tagged
	//    name onto the key record so a future debug session sees
	//    "Google SSO sign-in" rather than the generic "Signup key"
	//    when this key was the bearer for some misbehaving request.
	rawKey, hash, prefix, err := MintAPIKey()
	if err != nil {
		h.Logger.Error("signin: mint key failed",
			"error", err.Error(), "email", cleanLogText(email))
		writeError(w, http.StatusInternalServerError,
			"failed to mint API key: "+err.Error())
		return
	}
	now := time.Now().UTC()
	expiresAt := now.Add(time.Duration(store.APIKeyLoginExpiryDays) * 24 * time.Hour)
	keyName := signinKeyName(source)
	keyID := fmt.Sprintf("key-%s-%d", prefix[len("mesedi_sk_"):], now.UnixNano())
	keyRecord := &store.APIKey{
		KeyID:     keyID,
		ProjectID: project.ProjectID,
		KeyHash:   hash,
		KeyPrefix: prefix,
		Name:      keyName,
		UserID:    email,
		Source:    source,
		ExpiresAt: expiresAt.UTC().Format(time.RFC3339Nano),
	}
	if err := h.Store.CreateAPIKey(r.Context(), keyRecord); err != nil {
		h.Logger.Error("signin: persist key failed",
			"error", err.Error(), "email", cleanLogText(email), "project_id", project.ProjectID)
		writeError(w, http.StatusInternalServerError,
			"failed to persist API key: "+err.Error())
		return
	}

	// 5b. Mark the email verified. SSO callers reach signin
	//     only after the IdP has attested the email; magic-link
	//     callers reach signin only after the customer clicked the
	//     link in their inbox. Either way, ownership is proved.
	//     Best-effort: a transient DB error must not block sign-in
	//     (the customer still gets their session key); the next
	//     successful sign-in will re-mark.
	if err := h.Store.MarkEmailVerified(r.Context(), email, source); err != nil {
		h.Logger.Warn("signin: mark email verified failed (sign-in still succeeded)",
			"error", err.Error(), "email", cleanLogText(email), "source", source)
	}

	// 6. Best-effort audit log. Failure here MUST NOT block the
	//    signin -- the customer would be left in a half-completed
	//    state with a key minted but a 500 response, which is worse
	//    than silently missing an audit row. The retention job will
	//    surface any missing rows during routine consistency checks.
	auditAction := source // "sso_login" or "magic_link"
	auditEvent := &store.AuditEvent{
		EventID:      fmt.Sprintf("evt_%d", now.UnixNano()),
		ProjectID:    project.ProjectID,
		ActorKeyID:   keyID,
		ActorKeyName: keyName,
		ActorEmail:   h.cleanActorText(r.Context(), project.ProjectID, email),
		Action:       auditAction,
		TargetType:   "api_key",
		TargetID:     keyID,
		MetadataJSON: fmt.Sprintf(`{"source":%q,"expires_at":%q}`,
			source, keyRecord.ExpiresAt),
		CreatedAt: now,
	}
	if err := h.Store.CreateAuditEvent(r.Context(), auditEvent); err != nil {
		h.Logger.Warn("signin: audit log write failed (signin still succeeded)",
			"error", err.Error(), "email", cleanLogText(email), "project_id", project.ProjectID)
	}

	// 6c. two-factor fork. If this user has TOTP enabled, do NOT
	//     mint a session yet. Instead generate a short-lived pending
	//     token, persist it, and return needs_2fa=true with the raw
	//     token. The dashboard Worker redirects the customer to the
	//     6-digit-code prompt; the customer's code then completes the
	//     signin via POST /auth/2fa-verify. We still mint the API
	//     key + create the audit event above because at this point
	//     the identity is verified (SSO or magic link); we just
	//     gate the SESSION (the long-lived browser cookie) behind
	//     the second factor.
	if secondStepOn {
		rawPending, pendingRow, mintErr := mintPending2FAToken(email, now)
		if mintErr != nil {
			h.Logger.Error("signin: mint pending 2fa token failed",
				"error", mintErr.Error(), "email", cleanLogText(email))
			writeError(w, http.StatusInternalServerError,
				"failed to mint pending 2fa token: "+mintErr.Error())
			return
		}
		// The code issued after the second step is tied to the same
		// browser this sign-in was begun in.
		pendingRow.BrowserTieHash = browserTieHash
		if perr := h.Store.CreatePending2FAToken(r.Context(), pendingRow); perr != nil {
			h.Logger.Error("signin: persist pending 2fa token failed",
				"error", perr.Error(), "email", cleanLogText(email))
			writeError(w, http.StatusInternalServerError,
				"failed to persist pending 2fa token: "+perr.Error())
			return
		}
		h.Logger.Info("signin paused for 2fa",
			"project_id", project.ProjectID,
			"email", cleanLogText(email),
			"source", source,
		)
		writeJSON(w, http.StatusCreated, SigninResponse{
			OK:                    true,
			ProjectID:             project.ProjectID,
			ProjectName:           project.Name,
			KeyPrefix:             prefix,
			NeedsTOTP:             true,
			PendingToken:          rawPending,
			PendingTokenExpiresAt: pendingRow.ExpiresAt.UTC().Format(time.RFC3339Nano),
			Warning:               "Two-factor authentication is enabled. Enter your 6-digit code to finish signing in.",
		})
		return
	}

	// 6b. Issue the one-time handoff code the browser carries to
	//     GET /auth/session-handoff, where the API creates the
	//     session and sets the cookie for its own address alone
	//     (session_handoff.go). Best-effort: a failure here does NOT
	//     roll back the signin because the API-key path still works
	//     for legacy / SDK consumers.
	handoffCode, handoffExpiresAt, handoffErr := h.issueSessionHandoffCode(r, email, project.ProjectID, false, browserTieHash, now)
	if handoffErr != nil {
		h.Logger.Warn("signin: issue session handoff code failed (API-key path still works)",
			"error", handoffErr.Error(), "email", cleanLogText(email), "project_id", project.ProjectID)
	}

	h.Logger.Info("signin ok",
		"project_id", project.ProjectID,
		"key_prefix", prefix,
		"email", cleanLogText(email),
		"source", source,
		"handoff_issued", handoffCode != "",
	)

	// 7. Return the handoff code + project metadata to the dashboard
	//    Worker. The Worker sends the browser to the API with the
	//    code, and the API sets the HttpOnly mesedi_session cookie
	//    that authenticates every subsequent dashboard request. The
	//    session token itself never leaves the API except in that
	//    cookie, and is never in a URL, a Referer header or a log.
	//
	//    step 4 (2026-06-16): we no longer return APIKey on the
	//    happy path. The dashboard's session cookie is now the only
	//    credential it needs. APIKey is only attached when session
	//    minting failed so the Worker has a fallback credential to
	//    write into legacy localStorage, this keeps any future
	//    dashboard version that still expects the api_key field
	//    working until it gets upgraded. omitempty in the JSON tag
	//    drops the field from the wire payload when empty.
	resp := SigninResponse{
		OK:          true,
		ProjectID:   project.ProjectID,
		ProjectName: project.Name,
		KeyPrefix:   prefix,
		Warning: "Session-grade key. Expires in " +
			fmt.Sprint(store.APIKeyLoginExpiryDays) +
			" days. Hidden from the API keys list.",
	}
	if handoffCode != "" {
		resp.HandoffCode = handoffCode
		resp.HandoffExpiresAt = handoffExpiresAt.UTC().Format(time.RFC3339Nano)
	} else {
		// No handoff code; fall back to api_key-only auth so the
		// dashboard's legacy localStorage path can keep the user in.
		resp.APIKey = rawKey
	}
	writeJSON(w, http.StatusCreated, resp)
}

// signinKeyName produces a human-readable name for the api_keys.name
// column so future operators reading /admin/api-keys (or the audit
// log) immediately see how the key was minted. Customer-facing
// listings hide these rows entirely (see ListAPIKeysForProject's
// filter), so the name is operator-only.
func signinKeyName(source string) string {
	switch source {
	case store.APIKeySourceSSOLogin:
		return "SSO sign-in"
	case store.APIKeySourceMagicLink:
		return "Magic-link sign-in"
	default:
		// Defensive: HandleSignin already validated the source above,
		// so this branch is unreachable. If a future refactor opens
		// the constraint, fall back to a non-empty name rather than
		// inserting an empty string.
		return "Session-grade sign-in"
	}
}
