// Self-serve signup handler (POST /signup, public, IP-rate-limited).
//
// The v0.1 signup model creates a project per signing-up email and
// returns two fresh API keys for that project: a send-only key for the
// agent (api_key, the field every SDK quickstart reads) and an admin
// key for the person (admin_api_key). There is no users
// table at this layer: the email lives on projects.owner_email and is
// the only identifier needed for the Cloud Hobby tier. Real user
// accounts with passwords + email verification land when multi-user
// teams are required.
//
// The endpoint is intentionally public (no auth) so a browser visiting
// /signup can create an account without first having a key. Abuse is
// blocked by an in-process IP rate limit (5 signups per IP per hour),
// which is sufficient for the pre-launch threat model. Production-grade
// abuse defense (Cloudflare Turnstile / hCaptcha + email verification +
// disposable-domain blocking) layers on later before any Show HN moment.
//
// Both keys are shown ONCE in the response body. The frontend stashes
// the admin key in localStorage and renders a one-time "save these
// keys" screen before redirecting to /app.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"mesedi/backend/internal/mail"
	"mesedi/backend/internal/store"
)

// SignupRequest is the wire shape for POST /signup.
type SignupRequest struct {
	Email       string `json:"email"`
	ProjectName string `json:"project_name,omitempty"`
}

// SignupResponse is the wire shape returned on a successful signup.
// This is the ONLY moment the raw keys are ever surfaced; the caller
// must store them immediately. ProjectName is echoed back so the
// welcome screen can confirm what was created without a follow-up
// GET /project round-trip.
//
// api_key keeps its name and its place, because every SDK quickstart
// and script reads it for the key the agent uses; since 20 December
// 2026 it is a send-only key (role "ingest", key_roles.go), which can
// send runs and events and nothing else. admin_api_key is the admin
// key for the person: the dashboard, settings and other keys. A
// reader written before then that only reads api_key keeps working
// for sending; one that also read dashboards or changed settings with
// it needs admin_api_key for those.
type SignupResponse struct {
	OK             bool   `json:"ok"`
	ProjectID      string `json:"project_id"`
	ProjectName    string `json:"project_name"`
	APIKey         string `json:"api_key"`
	KeyPrefix      string `json:"key_prefix"`
	APIKeyRole     string `json:"api_key_role"`
	AdminAPIKey    string `json:"admin_api_key"`
	AdminKeyPrefix string `json:"admin_key_prefix"`
	Warning        string `json:"warning"`
}

// signupKeysWarning is the one-time notice returned with both keys.
const signupKeysWarning = "Store both keys now. They will never be shown again. " +
	"Give your agent api_key: it is send only, so it can send runs and events and nothing else. " +
	"Keep admin_api_key for yourself, for the dashboard, settings and other keys; never give it to an agent."

// emailRegex is the conservative RFC-5322-subset used for v0.1 validation.
// It does not catch every invalid edge case (no email regex does) but it
// rejects the obvious junk: missing @, missing TLD, whitespace, control
// characters, multiple @ signs.
var emailRegex = regexp.MustCompile(`^[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}$`)

// signupIPLimiter is a tiny in-process IP-keyed rate limiter for the
// signup endpoint. Keyed on the client IP, tracks the timestamps of
// recent successful signups; rejects when an IP has 5 or more signups
// in the last hour. The map grows unboundedly in theory but in practice
// the working set is small (one entry per IP that has signed up
// recently) and entries naturally fall out of the 1-hour window.
var (
	signupIPMu     sync.Mutex
	signupIPCounts = map[string][]time.Time{}
)

const (
	signupRateLimitWindow = time.Hour
	signupRateLimitMax    = 5
)

// signupCheckIPLimit returns true if the given IP has too many recent
// signups. It also prunes timestamps outside the window as a side
// effect (no separate cleanup goroutine needed for v0.1 scale).
//
// Integration-test bypass: when MESEDI_DISABLE_SIGNUP_RATE_LIMIT=1,
// the check always returns false. Mirrors MESEDI_DISABLE_EMAIL_VERIFY_GATE
// so the SDK integration suites (backend/test/integration/ + the
// TypeScript sdk-typescript/src/integrations/*.integration.test.ts
// harness) can mint many fresh test projects in the same process
// without tripping the 5/hour anti-abuse limit. Never set in
// production.
func signupCheckIPLimit(ip string) bool {
	if os.Getenv("MESEDI_DISABLE_SIGNUP_RATE_LIMIT") == "1" {
		return false
	}
	signupIPMu.Lock()
	defer signupIPMu.Unlock()
	cutoff := time.Now().Add(-signupRateLimitWindow)
	recent := signupIPCounts[ip]
	kept := recent[:0]
	for _, t := range recent {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	signupIPCounts[ip] = kept
	return len(kept) >= signupRateLimitMax
}

// signupRecordIPHit appends the current time to the IP's signup log.
// Called only after a signup completes successfully so failed attempts
// (validation errors, etc.) don't burn rate-limit quota.
func signupRecordIPHit(ip string) {
	signupIPMu.Lock()
	defer signupIPMu.Unlock()
	signupIPCounts[ip] = append(signupIPCounts[ip], time.Now())
}

// extractClientIP returns the client IP from the request, preferring
// the leftmost X-Forwarded-For entry if Mesedi is running behind a
// proxy (Fly.io, Cloudflare). Falls back to RemoteAddr for direct
// connections.
func extractClientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if comma := strings.IndexByte(xff, ','); comma >= 0 {
			return strings.TrimSpace(xff[:comma])
		}
		return strings.TrimSpace(xff)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// HandleSignup is the public POST /signup handler. Body is a JSON
// SignupRequest. On success returns 201 + SignupResponse. On
// validation failure returns 400 with a human-readable message. On
// rate-limit hit returns 429.
func (h *Handlers) HandleSignup(w http.ResponseWriter, r *http.Request) {
	// 1. Rate limit by client IP.
	ip := extractClientIP(r)
	if signupCheckIPLimit(ip) {
		writeError(w, http.StatusTooManyRequests, "too many signups from this IP. Try again in an hour.")
		return
	}

	// 2. Decode + validate body.
	var req SignupRequest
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
	projectName := strings.TrimSpace(req.ProjectName)
	// The name is cleaned of secrets over its whole length before its
	// length is checked, so the request first holds what cleaning a
	// text of that size costs; a name too large to clean within the
	// memory signed-out requests may hold is refused with 413, before
	// anything is saved (prekey_body_memory.go).
	if !h.holdPreKeyText(w, r, len(projectName), projectNameTooLarge) {
		return
	}
	if projectName == "" {
		projectName = "Default project"
	}
	// A secret typed into the project name is removed before the
	// project exists; the audit entry is written once it does (outside
	// review round 6, N24).
	projectName, nameSecretHits := h.cleanRecordText(r.Context(), "", projectName)
	if len(projectName) > 80 {
		writeError(w, http.StatusBadRequest, "project name must be 80 characters or fewer")
		return
	}

	// 2a. Duplicate-account guard: one VERIFIED, still-existing account
	//     per email. Block only when BOTH hold:
	//       (a) a project with this owner_email still exists, AND
	//       (b) that email is verified.
	//     Why both:
	//       - The verified check keeps the block off unverified prior
	//         signups (a typo, a throwaway, or someone pre-registering a
	//         stranger's address), so the real owner is never locked out
	//         and there is no enumeration oracle on unverified addresses.
	//       - The existence check makes account DELETION free the email
	//         again. verified_emails is a permanent "has ever proved
	//         ownership" ledger and is never pruned on delete, so it alone
	//         cannot gate reuse; a hard-deleted project leaves no row, so
	//         GetMostRecentProjectByOwnerEmail returns ErrNotFound and the
	//         signup proceeds.
	//     A customer with a live verified account should sign in via magic
	//     link / SSO rather than mint a second parallel account. Runs after
	//     input validation (400s win over 409s) and before any project row
	//     is created (a duplicate never leaves an orphan project).
	existing, err := h.Store.GetMostRecentProjectByOwnerEmail(r.Context(), email)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		h.Logger.Error("signup: existing-project check failed", "error", err.Error(), "email", cleanLogText(email))
		writeError(w, http.StatusInternalServerError, "could not check account status, please retry")
		return
	}
	if existing != nil {
		verified, verr := h.Store.IsEmailVerified(r.Context(), email)
		if verr != nil {
			h.Logger.Error("signup: verified-email check failed", "error", verr.Error(), "email", cleanLogText(email))
			writeError(w, http.StatusInternalServerError, "could not check account status, please retry")
			return
		}
		if verified {
			writeError(w, http.StatusConflict,
				"an account with this email already exists. Sign in with a magic link at https://app.mesedi.ai/login instead.")
			return
		}
	}

	// 3. Create the project.
	now := time.Now().UTC()
	projectID := fmt.Sprintf("proj_%d", now.UnixNano())
	project := &store.Project{
		ProjectID:  projectID,
		Name:       projectName,
		OwnerEmail: email,
		CreatedAt:  now,
	}
	if err := h.Store.CreateProject(r.Context(), project); err != nil {
		h.Logger.Error("signup: create project failed", "error", err.Error(), "email", cleanLogText(email))
		writeError(w, http.StatusInternalServerError, "failed to create project: "+err.Error())
		return
	}

	// 3a. Bootstrap the project's organization. Every project
	//     belongs to exactly one org; the project's owner is the org's
	//     admin. Until session auth ships, we use the email as user_id
	//     so the admin row is stable across signup -> first sign-in.
	//     If bootstrap fails the project still exists, and the
	//     /me/organization endpoint's self-heal will retry on first
	//     dashboard load -- so this is best-effort.
	if _, err := h.bootstrapOrgForProject(r.Context(), project); err != nil {
		h.Logger.Warn("signup: bootstrap org failed (will self-heal on first /me/organization call)",
			"project_id", projectID, "error", err.Error())
	}

	// 3b. Apply the Hobby-tier retention default (15 days) on the new
	//     project. New signups always start on Hobby and the pricing
	//     card promises "15-day data retention"; the retention scheduler
	//     prunes accordingly. Customers can dial this DOWN via the
	//     dashboard settings page for tighter privacy, but cannot
	//     raise it past the tier cap. Best-effort: if SetProjectRetentionDays
	//     fails the project still works (NULL retention means indefinite
	//     until customer-set), and the operator can backfill from a
	//     console; we just log and continue.
	//     A server that takes no payments applies no plan limits, so
	//     it sets no window and keeps data until the project sets one.
	hobbyDefaultRetention := HobbyDefaultRetentionDays
	if !h.planLimitsApply() {
		h.Logger.Info("signup: no plan retention window; this server takes no payments", "project_id", projectID)
	} else if err := h.Store.SetProjectRetentionDays(
		r.Context(), projectID, &hobbyDefaultRetention,
	); err != nil {
		h.Logger.Warn("signup: set default retention failed (project will use indefinite until customer sets)",
			"project_id", projectID, "error", err.Error())
	}

	// 4. Mint the project's first two API keys: a send-only key for the
	//    agent and an admin key for the person. Both are tagged with
	//    the signup email as user_id so the auth chain knows which org
	//    member they authenticate as (RBAC), the convention
	//    bootstrapOrgForProject's admin row and the invite-accept flow
	//    share, and with Source "signup": long-lived (no expires_at)
	//    and customer-visible in /admin/api-keys, distinct from the
	//    session-grade keys minted later by SSO login or magic-link
	//    verify. Each has its role set explicitly, so neither depends on
	//    the member row (rbac.go).
	sendKey, err := h.mintSignupKey(r, projectID, email, "Signup key (send only)", apiKeyRoleIngest)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	adminKey, err := h.mintSignupKey(r, projectID, email, "Signup admin key", apiKeyRoleAdmin)
	if err != nil {
		// Project and the send-only key were created but the admin key
		// was not. Leave both in place, as a failed single key was left
		// before; the user can retry signup with a different email or
		// contact support. Rolling back needs a Store-level transaction
		// surface that does not exist yet.
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// 5. Burn one rate-limit slot only on success. Failed attempts
	//    above (bad email, etc.) do not count against the IP quota.
	signupRecordIPHit(ip)

	h.Logger.Info("signup ok",
		"project_id", projectID,
		"key_prefix", sendKey.prefix,
		"admin_key_prefix", adminKey.prefix,
		"email", cleanLogText(email),
		"ip", ip,
	)

	// Tell the operator a human just signed up. Fire-and-forget on a
	// goroutine and fails open, a webhook outage must never affect a
	// signup that has already succeeded.
	//
	// The email is masked. The operator channel is a Discord server
	// reached by a bearer URL, and the domain is the part that actually
	// tells you whether this is a company or a throwaway; the full
	// address is one click away in the admin dashboard when it matters.
	fireOperatorNotice(
		"New signup",
		fmt.Sprintf("`%s` created a project.", maskEmailForNotice(email)),
		map[string]string{
			"Project":    projectName,
			"Project ID": projectID,
		},
		h.Logger,
	)

	// 6. Fire the welcome+verify email out-of-band. Non-blocking: if
	//    Resend is slow or down, the user still gets their key.
	//    NoopMailer in local dev makes this a no-op. For raw-email
	//    signups we issue a one-shot verification token and
	//    embed the click-through URL in the welcome email so the
	//    dashboard can gate behind email_verified=true. If token
	//    issuance fails we still send the plain welcome, the user
	//    can request a fresh verify link from the dashboard
	//    interstitial later.
	verifyURL := ""
	rawToken, tokenErr := MintEmailVerifyToken()
	if tokenErr == nil {
		now := time.Now().UTC()
		if err := h.Store.CreateEmailVerificationToken(
			r.Context(), &store.EmailVerificationToken{
				Token:     rawToken,
				Email:     email,
				ProjectID: projectID,
				CreatedAt: now,
				ExpiresAt: now.Add(EmailVerifyTokenTTL),
			},
		); err != nil {
			h.Logger.Warn("signup: persist verify token failed (welcome will skip verify block)",
				"error", err.Error(), "project_id", projectID)
		} else {
			dashboardURL := h.DashboardURL
			if dashboardURL == "" {
				dashboardURL = "https://app.mesedi.ai"
			}
			verifyURL = strings.TrimRight(dashboardURL, "/") +
				"/verify-email/confirm/" + rawToken
		}
	} else {
		h.Logger.Warn("signup: mint verify token failed",
			"error", tokenErr.Error(), "project_id", projectID)
	}
	h.sendWelcomeEmailWithVerify(email, projectName, sendKey.prefix, verifyURL)
	if len(nameSecretHits) > 0 {
		h.recordAuditEventForProject(r.Context(), projectID, email, "secret_removed", "field", "project_name",
			map[string]any{"field": "project_name", "rules": hitRuleIDs(nameSecretHits)})
	}

	// 7. Feed the suspicious-signup detector. Many signups from a
	//    single IP in a short window fire an abuse signal.
	if h.Abuse != nil {
		h.Abuse.RecordSignupFromIP(r.Context(), ip, projectID, email)
	}

	writeJSON(w, http.StatusCreated, SignupResponse{
		OK:             true,
		ProjectID:      projectID,
		ProjectName:    projectName,
		APIKey:         sendKey.raw,
		KeyPrefix:      sendKey.prefix,
		APIKeyRole:     apiKeyRoleIngest,
		AdminAPIKey:    adminKey.raw,
		AdminKeyPrefix: adminKey.prefix,
		Warning:        signupKeysWarning,
	})
}

// signupKey is one key minted at signup: the raw value, shown once,
// and its public prefix.
type signupKey struct{ raw, prefix string }

// mintSignupKey mints and stores one of the signup keys. The returned
// error is the message for the caller; the cause is logged.
func (h *Handlers) mintSignupKey(
	r *http.Request, projectID, email, name, role string,
) (signupKey, error) {
	rawKey, hash, prefix, err := MintAPIKey()
	if err != nil {
		h.Logger.Error("signup: mint key failed", "error", err.Error(), "project_id", projectID, "role", role)
		return signupKey{}, fmt.Errorf("failed to mint API key: %w", err)
	}
	keyRecord := &store.APIKey{
		// Each key reads its own clock, so the two signup keys cannot
		// share an id even if their random prefixes matched.
		KeyID:     fmt.Sprintf("key-%s-%d", prefix[len("mesedi_sk_"):], time.Now().UTC().UnixNano()),
		ProjectID: projectID,
		KeyHash:   hash,
		KeyPrefix: prefix,
		Name:      name,
		UserID:    email,
		Source:    store.APIKeySourceSignup,
		Role:      role,
	}
	if err := h.Store.CreateAPIKey(r.Context(), keyRecord); err != nil {
		h.Logger.Error("signup: persist key failed", "error", err.Error(), "project_id", projectID, "role", role)
		return signupKey{}, fmt.Errorf("failed to persist API key: %w", err)
	}
	return signupKey{raw: rawKey, prefix: prefix}, nil
}

// sendWelcomeEmail dispatches the welcome template on a background
// goroutine with a bounded context. Errors are logged, never surfaced
// to the signing-up user; a Resend outage must not block a successful
// signup.
//
// URL split: the dashboard lives on app.mesedi.ai (h.DashboardURL),
// but the docs are on the marketing apex (mesedi.ai/docs/quickstart)
// per the middleware host-split rules. Naively concatenating
// h.DashboardURL + "/docs/quickstart" yields app.mesedi.ai/docs/...,
// which the middleware then 308's back to mesedi.ai. So:
// derive the marketing origin from the dashboard origin by stripping
// the "app." subdomain prefix.
func (h *Handlers) sendWelcomeEmail(toEmail, projectName, keyPrefix string) {
	h.sendWelcomeEmailWithVerify(toEmail, projectName, keyPrefix, "")
}

// sendWelcomeEmailWithVerify is the post-superset: the verifyURL
// argument is non-empty for raw-email signups (a one-click verify
// link is embedded in the welcome email). Pass "" to skip the verify
// block (existing callers from SSO/magic-link paths and dev helpers).
func (h *Handlers) sendWelcomeEmailWithVerify(
	toEmail, projectName, keyPrefix, verifyURL string,
) {
	dashboardURL := h.DashboardURL
	if dashboardURL == "" {
		dashboardURL = "https://app.mesedi.ai"
	}
	docsURL := h.DocsURL
	if docsURL == "" {
		docsURL = marketingOrigin(dashboardURL) + "/docs/quickstart"
	}

	in := mail.WelcomeInput{
		ToEmail:      toEmail,
		ProjectName:  projectName,
		APIKeyPrefix: keyPrefix,
		DashboardURL: dashboardURL + "/app",
		DocsURL:      docsURL,
		VerifyURL:    verifyURL,
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := h.Mailer.SendWelcome(ctx, in); err != nil {
			h.Logger.Warn("signup: welcome email failed",
				"error", err.Error(),
				"to", cleanLogText(toEmail),
			)
		}
	}()
}

// marketingOrigin maps the dashboard origin to its marketing-apex
// counterpart. Examples:
//
//	https://app.mesedi.ai  -> https://mesedi.ai
//	https://app.mesedi.ai/ -> https://mesedi.ai (trailing slash trimmed)
//	https://mesedi.ai      -> https://mesedi.ai (no-op)
//	http://localhost:3000  -> http://localhost:3000 (no-op for dev)
//
// The "app." prefix strip is intentionally textual rather than parsed
// because the alternative (net/url + host munging) is much more code
// for the same one-line transformation, and the only callers feed in
// a controlled value from MESEDI_DASHBOARD_URL.
func marketingOrigin(dashboardURL string) string {
	u := strings.TrimRight(dashboardURL, "/")
	u = strings.Replace(u, "://app.", "://", 1)
	return u
}
