package api

// Role-based access control helpers for dashboard mutating endpoints
// (RBAC enforcement, expanded scope).
//
// Background: v1 dashboard auth is API-key-based. Migration 014 tagged
// each api_key with a user_id so the auth middleware can stamp the
// caller's identity onto the request context. This file is the policy
// layer that turns "I know who you are" into "you may not do this."
//
// Roles (least to most privileged):
//   ingest -- "Send only": may send runs and events and listen for
//             halts, and nothing else (key_roles.go). A key-only
//             role: members are read, write or admin.
//   read   -- view dashboard data, no mutations, no sending
//   write  -- everything read + send runs and events, create/edit
//             webhooks, set retention, set severity routing
//   admin  -- everything write + invite/remove members, change roles,
//             manage api keys, manage billing, set budget ceilings
//
// The routes an SDK sends on (POST /executions, PATCH /executions/{id},
// POST /events) are gated by role in key_roles.go, before any handler
// runs: a send-only key reaches only those routes and the halt stream,
// and a read key is refused on them. Changes that weaken monitoring
// also need a person signed in to the dashboard unless the project or
// the server allows API keys to make them (weakening_changes.go).
//
// Backward compatibility: API keys minted before migration 014 have
// no user_id (= empty in context), and keys minted before migration
// 056 have no role. The role resolver treats a key with neither as
// admin, exactly as before, so existing customer integrations keep
// working; a new role is never given to an existing key. A stored key
// with no role but a user_id acts with that member's role. A key made
// now on POST /api-keys or POST /admin/api-keys without naming a role
// is send-only; sign-in and accepting an invite still make keys with
// no role of their own, which act with their member's role.

import (
	"context"
	"errors"
	"net/http"

	"mesedi/backend/internal/store"
)

// Role rank used for comparisons. Higher = more privileged.
var roleRank = map[string]int{
	"":       0, // unknown / not a member
	"ingest": 1, // send only: below read, it may see nothing
	"read":   2,
	"write":  3,
	"admin":  4,
}

// resolveCallerRole returns the org-role of the API key making this
// request. Returns "admin" for legacy keys (pre-014, no user_id) and
// for projects with no tenant_id (legacy state) so existing flows
// keep working. Returns "" when the caller is authenticated but has
// no member row in the project's org -- which should never happen in
// practice, but the empty-string result makes the safety check
// explicit at the call site.
func (h *Handlers) resolveCallerRole(r *http.Request) (string, error) {
	return resolveRole(r.Context(), h.Store)
}

// resolveRole is resolveCallerRole for code that has the store but no
// Handlers, such as the key role gate in the signed-in chain.
func resolveRole(ctx context.Context, st store.Store) (string, error) {
	projectID, ok := ProjectIDFromContext(ctx)
	if !ok {
		return "", errors.New("no project context")
	}

	// Explicit per-key role (migration 056) wins over every fallback.
	// Set only when the caller authenticated via an API key that had a
	// role column populated at mint time. Session-cookie callers and
	// pre-056 API keys skip this branch and fall through to the
	// existing tenant + membership lookup.
	if keyRole, ok := APIKeyRoleFromContext(ctx); ok && keyRole != "" {
		return keyRole, nil
	}

	tenantPtr, err := st.GetProjectTenantID(ctx, projectID)
	if err != nil {
		return "", err
	}
	// Legacy project with no tenant_id. Self-heal will fix this on the
	// next /me/organization call; until then, treat as admin so the
	// customer isn't locked out of their own dashboard.
	if tenantPtr == nil || *tenantPtr == "" {
		return "admin", nil
	}

	caller, _ := UserIDFromContext(ctx)
	if caller == "" {
		// Legacy key with no user_id and no role. Falls through to
		// admin so existing SDK / dashboard integrations keep working.
		return "admin", nil
	}

	member, err := st.GetOrganizationMember(ctx, *tenantPtr, caller)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", nil
		}
		return "", err
	}
	return member.Role, nil
}

// requireRole writes a 403 + returns false if the caller's role is
// below minRole, otherwise returns true. Idiomatic usage:
//
//	if !h.requireRole(w, r, "write") {
//	    return
//	}
//
// The 403 body uses a stable English string so the dashboard can
// surface a meaningful message ("admin role required") instead of a
// generic "forbidden."
func (h *Handlers) requireRole(w http.ResponseWriter, r *http.Request, minRole string) bool {
	role, err := h.resolveCallerRole(r)
	if err != nil {
		h.Logger.Error("rbac: resolve caller role failed",
			"error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not resolve role")
		return false
	}
	if roleRank[role] < roleRank[minRole] {
		writeError(w, http.StatusForbidden, minRole+" role required")
		return false
	}
	return true
}
