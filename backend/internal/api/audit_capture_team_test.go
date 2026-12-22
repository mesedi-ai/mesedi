package api

// Audit capture tests for the team handlers, kept apart from
// audit_capture_test.go so each file stays under the 1000-line size
// limit. They share its stub store and request helpers.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"mesedi/backend/internal/store"
)

// teamCaptureSetup wires the shared org / tenant / admin-member state
// the four team-handler tests below all need. Centralized so a tweak
// to resolveAdminContext only forces one update here.
func teamCaptureSetup(t *testing.T, projectID, actor, orgID string) *auditCaptureStubStore {
	t.Helper()
	tenant := orgID
	return &auditCaptureStubStore{
		project: &store.Project{
			ProjectID:   projectID,
			OwnerEmail:  actor,
			OwnerUserID: actor,
		},
		tenantID: &tenant,
		orgMember: &store.OrganizationMember{
			OrgID:  orgID,
			UserID: actor,
			Role:   "admin",
		},
	}
}

// --- Test_HandleCreateInvite_FiresAuditEvent ----------------------

func Test_HandleCreateInvite_FiresAuditEvent(t *testing.T) {
	const (
		projectID   = "proj-capture-invite-create"
		actor       = "admin@example.com"
		orgID       = "org-team-cap-1"
		inviteEmail = "alice@example.com"
		inviteRole  = "write"
	)
	s := teamCaptureSetup(t, projectID, actor, orgID)
	h := newCaptureHandlers(s)

	r := newJSONRequest(t, http.MethodPost, "/me/team/invites", projectID, actor, map[string]any{
		"email": inviteEmail,
		"role":  inviteRole,
	})
	w := httptest.NewRecorder()
	h.HandleCreateInvite(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200; body=%q", w.Code, w.Body.String())
	}
	if s.captured == nil {
		t.Fatal("expected audit event to be captured")
	}
	if s.captured.Action != AuditTeamInviteCreate {
		t.Errorf("action: got %q, want %q", s.captured.Action, AuditTeamInviteCreate)
	}
	if s.captured.TargetType != "invite" || s.captured.TargetID == "" {
		t.Errorf("target: got %q/%q, want invite/<inv_...>",
			s.captured.TargetType, s.captured.TargetID)
	}
	if s.captured.ProjectID != projectID {
		t.Errorf("project_id: got %q, want %q", s.captured.ProjectID, projectID)
	}
	if s.captured.ActorEmail != actor {
		t.Errorf("actor_email: got %q, want %q", s.captured.ActorEmail, actor)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(s.captured.MetadataJSON), &meta); err != nil {
		t.Fatalf("metadata_json not valid JSON: %v", err)
	}
	if meta["email"] != inviteEmail {
		t.Errorf("metadata.email: got %v, want %q", meta["email"], inviteEmail)
	}
	if meta["role"] != inviteRole {
		t.Errorf("metadata.role: got %v, want %q", meta["role"], inviteRole)
	}
	if meta["org_id"] != orgID {
		t.Errorf("metadata.org_id: got %v, want %q", meta["org_id"], orgID)
	}
}

// --- Test_HandleRevokeInvite_FiresAuditEvent ----------------------

func Test_HandleRevokeInvite_FiresAuditEvent(t *testing.T) {
	const (
		projectID = "proj-capture-invite-revoke"
		actor     = "admin@example.com"
		orgID     = "org-team-cap-2"
		inviteID  = "inv_deadbeef"
	)
	s := teamCaptureSetup(t, projectID, actor, orgID)
	h := newCaptureHandlers(s)

	r := newJSONRequest(t, http.MethodDelete, "/me/team/invites/"+inviteID, projectID, actor, nil)
	r.SetPathValue("invite", inviteID)
	w := httptest.NewRecorder()
	h.HandleRevokeInvite(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200; body=%q", w.Code, w.Body.String())
	}
	if s.captured == nil {
		t.Fatal("expected audit event to be captured")
	}
	if s.captured.Action != AuditTeamInviteRevoke {
		t.Errorf("action: got %q, want %q", s.captured.Action, AuditTeamInviteRevoke)
	}
	if s.captured.TargetType != "invite" || s.captured.TargetID != inviteID {
		t.Errorf("target: got %q/%q, want invite/%q",
			s.captured.TargetType, s.captured.TargetID, inviteID)
	}
	if s.captured.ProjectID != projectID {
		t.Errorf("project_id: got %q, want %q", s.captured.ProjectID, projectID)
	}
	if s.captured.ActorEmail != actor {
		t.Errorf("actor_email: got %q, want %q", s.captured.ActorEmail, actor)
	}
}

// --- Test_HandleUpdateMemberRole_FiresAuditEvent ------------------

func Test_HandleUpdateMemberRole_FiresAuditEvent(t *testing.T) {
	const (
		projectID  = "proj-capture-role"
		actor      = "admin@example.com"
		orgID      = "org-team-cap-3"
		targetUser = "bob@example.com"
		newRole    = "admin"
	)
	s := teamCaptureSetup(t, projectID, actor, orgID)
	h := newCaptureHandlers(s)

	r := newJSONRequest(t, http.MethodPut, "/me/team/members/"+targetUser+"/role", projectID, actor, map[string]any{
		"role": newRole,
	})
	r.SetPathValue("user", targetUser)
	w := httptest.NewRecorder()
	h.HandleUpdateMemberRole(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200; body=%q", w.Code, w.Body.String())
	}
	if s.captured == nil {
		t.Fatal("expected audit event to be captured")
	}
	if s.captured.Action != AuditTeamRoleUpdate {
		t.Errorf("action: got %q, want %q", s.captured.Action, AuditTeamRoleUpdate)
	}
	if s.captured.TargetType != "member" || s.captured.TargetID != targetUser {
		t.Errorf("target: got %q/%q, want member/%q",
			s.captured.TargetType, s.captured.TargetID, targetUser)
	}
	if s.captured.ProjectID != projectID {
		t.Errorf("project_id: got %q, want %q", s.captured.ProjectID, projectID)
	}
	if s.captured.ActorEmail != actor {
		t.Errorf("actor_email: got %q, want %q", s.captured.ActorEmail, actor)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(s.captured.MetadataJSON), &meta); err != nil {
		t.Fatalf("metadata_json not valid JSON: %v", err)
	}
	if meta["new_role"] != newRole {
		t.Errorf("metadata.new_role: got %v, want %q", meta["new_role"], newRole)
	}
}

// --- Test_HandleRemoveMember_FiresAuditEvent ----------------------

func Test_HandleRemoveMember_FiresAuditEvent(t *testing.T) {
	const (
		projectID  = "proj-capture-remove"
		actor      = "admin@example.com"
		orgID      = "org-team-cap-4"
		targetUser = "carol@example.com"
	)
	s := teamCaptureSetup(t, projectID, actor, orgID)
	// orgMembers must include another admin so the last-admin
	// protection guard does NOT block the removal.
	s.orgMembers = []*store.OrganizationMember{
		{OrgID: orgID, UserID: actor, Role: "admin"},
		{OrgID: orgID, UserID: targetUser, Role: "write"},
	}
	h := newCaptureHandlers(s)

	r := newJSONRequest(t, http.MethodDelete, "/me/team/members/"+targetUser, projectID, actor, nil)
	r.SetPathValue("user", targetUser)
	w := httptest.NewRecorder()
	h.HandleRemoveMember(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200; body=%q", w.Code, w.Body.String())
	}
	if s.captured == nil {
		t.Fatal("expected audit event to be captured")
	}
	if s.captured.Action != AuditTeamMemberRemove {
		t.Errorf("action: got %q, want %q", s.captured.Action, AuditTeamMemberRemove)
	}
	if s.captured.TargetType != "member" || s.captured.TargetID != targetUser {
		t.Errorf("target: got %q/%q, want member/%q",
			s.captured.TargetType, s.captured.TargetID, targetUser)
	}
	if s.captured.ProjectID != projectID {
		t.Errorf("project_id: got %q, want %q", s.captured.ProjectID, projectID)
	}
	if s.captured.ActorEmail != actor {
		t.Errorf("actor_email: got %q, want %q", s.captured.ActorEmail, actor)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(s.captured.MetadataJSON), &meta); err != nil {
		t.Fatalf("metadata_json not valid JSON: %v", err)
	}
	if meta["org_id"] != orgID {
		t.Errorf("metadata.org_id: got %v, want %q", meta["org_id"], orgID)
	}
}

// --- Test_HandleCreateInvite_HobbyTier_Returns402 -----------------

// PL6: Hobby is 1 project, 1 person. Team invites are not allowed.
// The new gate at the top of HandleCreateInvite returns 402 with an
// upgrade pointer.
func Test_HandleCreateInvite_HobbyTier_Returns402(t *testing.T) {
	const (
		projectID = "proj-pl6-hobby-invite"
		actor     = "hobby-admin@example.com"
		orgID     = "org-pl6-hobby"
	)
	s := teamCaptureSetup(t, projectID, actor, orgID)
	// Override the project tier to Hobby; teamCaptureSetup defaults
	// the tier to empty which would fail-open through the gate.
	s.project.Tier = TierHobby
	h := newCaptureHandlers(s)
	h.Stripe = takesPayments

	r := newJSONRequest(t, http.MethodPost, "/me/team/invites", projectID, actor, map[string]any{
		"email": "newbie@example.com",
		"role":  "write",
	})
	w := httptest.NewRecorder()
	h.HandleCreateInvite(w, r)

	if w.Code != http.StatusPaymentRequired {
		t.Fatalf("status: got %d, want 402; body=%q", w.Code, w.Body.String())
	}
	if s.captured != nil {
		t.Errorf("Hobby invite should not write an audit row, got %+v", s.captured)
	}
}
