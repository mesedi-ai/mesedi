// Admin project operations: detail, export, delete, tier, grants, storage.
// Split out of admin.go on 2026-09-12; every declaration moved verbatim.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// AdminProjectDetail bundles everything the founder dashboard's
// drill-down page needs in a single round trip: the project itself
// plus its recent executions, recent failure_groups, webhooks, and
// API key prefixes (never the hash). Keeps the dashboard's network
// surface small (one fetch on page mount, not four).
type AdminProjectDetail struct {
	Project             *store.AdminProjectRow  `json:"project"`
	RecentExecutions    []*events.Execution     `json:"recent_executions"`
	RecentFailureGroups []*store.FailureGroup   `json:"recent_failure_groups"`
	Webhooks            []*store.ProjectWebhook `json:"webhooks"`
	APIKeys             []*store.APIKey         `json:"api_keys"`
}

// HandleAdminGetProjectDetail returns the bundled drill-down payload
// for a single project. Composes 5 store calls (the AdminProjectRow
// list filtered to the requested id, plus four per-project list
// methods); the dashboard renders whichever sections have data.
//
// 404 when the project doesn't exist; 500 for downstream errors.
// Each sub-list is capped at 20 rows, enough to see "is this customer
// active" without dragging the whole table into memory.
func (h *Handlers) HandleAdminGetProjectDetail(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	if projectID == "" {
		writeError(w, http.StatusBadRequest, "missing project id")
		return
	}
	_, w, r, doneMem := memAccountFor(w, r)
	defer doneMem()
	ctx := r.Context()

	// Resolve the project. We re-use ListAllProjects + filter so the
	// payload's `project` field includes the same activity aggregates
	// (last_activity_at, total_executions) the list page shows.
	all, err := h.Store.ListAllProjects(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list projects: "+err.Error())
		return
	}
	var project *store.AdminProjectRow
	for _, p := range all {
		if p.ProjectID == projectID {
			project = p
			break
		}
	}
	if project == nil {
		writeError(w, http.StatusNotFound, "project not found")
		return
	}

	// The four sub-lists are independent reads; on any single one
	// failing we log + continue with an empty slice rather than 500-ing
	// the whole detail page. Founder needs to see SOMETHING even if
	// one source is unhappy.
	// The recent runs are charged before they are read: a run's text
	// has no length limit (run_list_memory.go).
	if !h.holdListRead(w, r, "recent runs", func(ctx context.Context) (store.ListSize, error) {
		return h.Store.ListExecutionsSize(ctx, projectID, "", 20, 0)
	}, listReadFactor) {
		return
	}
	executions, err := h.Store.ListExecutions(ctx, projectID, "", 20, 0)
	if err != nil {
		h.Logger.Warn("admin: list executions failed", "project_id", projectID, "error", err.Error())
		executions = nil
	}
	groupOpts := store.ListFailureGroupsOpts{Limit: 20, IncludeResolved: true}
	// The groups, webhooks and keys carry client text with no length
	// limit too, charged before they are read (text_list_memory.go).
	if !h.holdListRead(w, r, "project settings", sumSizes(h.failureGroupsSizer(projectID, groupOpts), h.projectSettingsSizer(projectID)), textListFactor) {
		return
	}
	failureGroups, err := h.Store.ListFailureGroups(ctx, projectID, groupOpts)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		h.Logger.Warn("admin: list failure groups failed", "project_id", projectID, "error", err.Error())
		failureGroups = nil
	}
	webhooks, err := h.Store.ListProjectWebhooksForProject(ctx, projectID)
	if err != nil {
		h.Logger.Warn("admin: list webhooks failed", "project_id", projectID, "error", err.Error())
		webhooks = nil
	}
	apiKeys, err := h.Store.ListAPIKeysForProject(ctx, projectID)
	if err != nil {
		h.Logger.Warn("admin: list api keys failed", "project_id", projectID, "error", err.Error())
		apiKeys = nil
	}

	writeJSON(w, http.StatusOK, AdminProjectDetail{
		Project:             project,
		RecentExecutions:    executions,
		RecentFailureGroups: failureGroups,
		Webhooks:            webhooks,
		APIKeys:             apiKeys,
	})
}

// AdminProjectExport is the full data archive shape returned by the
// export endpoint. Customers requesting their data under the Privacy
// Policy get this exact JSON. Schema-version field lets future
// consumers detect format changes without guessing.
type AdminProjectExport struct {
	SchemaVersion int                      `json:"schema_version"`
	ExportedAt    time.Time                `json:"exported_at"`
	Project       *store.AdminProjectRow   `json:"project"`
	APIKeys       []*store.APIKey          `json:"api_keys"`
	Executions    []*ExportedExecution     `json:"executions"`
	FailureGroups []*store.FailureGroup    `json:"failure_groups"`
	Webhooks      []*store.ProjectWebhook  `json:"webhooks"`
	Deliveries    []*store.WebhookDelivery `json:"webhook_deliveries"`
}

// ExportedExecution is one execution with its events inlined. Saves
// the consumer from cross-referencing two arrays by execution_id.
type ExportedExecution struct {
	Execution *events.Execution `json:"execution"`
	Events    []*events.Event   `json:"events"`
}

// HandleAdminExportProject returns a JSON archive of every row
// associated with a project. Used to honor the Privacy Policy's
// data-export right. Response is served as a file download via the
// Content-Disposition header so a browser GET hits the file picker
// rather than dumping JSON into a tab.
//
// No pagination, exports are infrequent and the founder controls
// when they run. Memory budget is the natural ceiling: a project
// with 100M events shouldn't run this from the dashboard. If that
// becomes a real constraint, switch to streaming JSON Lines and
// chunk it.
func (h *Handlers) HandleAdminExportProject(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	if projectID == "" {
		writeError(w, http.StatusBadRequest, "missing project id")
		return
	}
	// Every run's events are held until the export is written, so each
	// is charged to this request before it is read (run_read_memory.go).
	acct, w, r, doneMem := memAccountFor(w, r)
	defer doneMem()
	ctx := r.Context()

	// Reuse ListAllProjects + filter (same pattern as the detail
	// handler). Gives the export consistent activity stats.
	all, err := h.Store.ListAllProjects(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list projects: "+err.Error())
		return
	}
	var project *store.AdminProjectRow
	for _, p := range all {
		if p.ProjectID == projectID {
			project = p
			break
		}
	}
	if project == nil {
		writeError(w, http.StatusNotFound, "project not found")
		return
	}

	// 1,000,000 is "all" for any project at our current scale. If
	// real customers ever exceed this we'll add streaming. The run list,
	// failure groups, webhooks and keys carry client text with no length
	// limit and are held until the export is written, so they are charged
	// as one before any is read, as each run's events are below
	// (run_list_memory.go, text_list_memory.go).
	groupOpts := store.ListFailureGroupsOpts{Limit: 1_000_000, IncludeResolved: true}
	if _, ok, mErr := takeListRead(ctx, acct, sumSizes(func(ctx context.Context) (store.ListSize, error) {
		return h.Store.ListExecutionsSize(ctx, projectID, "", 1_000_000, 0)
	}, h.failureGroupsSizer(projectID, groupOpts), h.projectSettingsSizer(projectID)), textListFactor, memoryWait); mErr == nil && !ok {
		h.Logger.Warn("admin export answered busy: the project's runs, groups, webhooks and keys would pass the server's memory budget",
			"project_id", projectID)
		writeUploadMemoryBusy(w)
		return
	}
	apiKeys, err := h.Store.ListAPIKeysForProject(ctx, projectID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list api keys: "+err.Error())
		return
	}

	executions, err := h.Store.ListExecutions(ctx, projectID, "", 1_000_000, 0)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list executions: "+err.Error())
		return
	}
	exportedExecutions := make([]*ExportedExecution, 0, len(executions))
	for _, e := range executions {
		if _, ok, mErr := takeRunRead(ctx, h.Store, acct, e.ExecutionID, projectID, false, runDetailReadFactor, memoryWait); mErr == nil && !ok {
			h.Logger.Warn("admin export answered busy: holding every run would pass the server's memory budget",
				"project_id", projectID, "execution_id", e.ExecutionID)
			writeUploadMemoryBusy(w)
			return
		}
		evts, err := h.Store.ListEventsForExecution(ctx, e.ExecutionID, projectID)
		if err != nil {
			// Log but keep going, a missing events list shouldn't
			// fail the whole export.
			h.Logger.Warn("admin export: list events failed",
				"execution_id", e.ExecutionID, "error", err.Error())
			evts = nil
		}
		exportedExecutions = append(exportedExecutions, &ExportedExecution{
			Execution: e,
			Events:    evts,
		})
	}

	failureGroups, err := h.Store.ListFailureGroups(ctx, projectID, groupOpts)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusInternalServerError, "list failure groups: "+err.Error())
		return
	}

	webhooks, err := h.Store.ListProjectWebhooksForProject(ctx, projectID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list webhooks: "+err.Error())
		return
	}

	// Aggregate deliveries across every webhook so the export shows
	// the full delivery history.
	// A delivery's signature is a run's crash signature; every
	// webhook's deliveries are charged before they are read.
	if !h.chargeExportDeliveries(ctx, w, acct, projectID, webhooks) {
		return
	}
	deliveries := []*store.WebhookDelivery{}
	for _, wh := range webhooks {
		ds, err := h.Store.ListDeliveriesForWebhook(ctx, wh.WebhookID, 100_000)
		if err != nil {
			h.Logger.Warn("admin export: list deliveries failed",
				"webhook_id", wh.WebhookID, "error", err.Error())
			continue
		}
		deliveries = append(deliveries, ds...)
	}

	archive := AdminProjectExport{
		SchemaVersion: 1,
		ExportedAt:    time.Now().UTC(),
		Project:       project,
		APIKeys:       apiKeys,
		Executions:    exportedExecutions,
		FailureGroups: failureGroups,
		Webhooks:      webhooks,
		Deliveries:    deliveries,
	}

	h.Logger.Info("admin: project exported",
		"project_id", projectID,
		"executions", len(exportedExecutions),
		"failure_groups", len(failureGroups),
		"webhooks", len(webhooks),
	)

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(
		"Content-Disposition",
		`attachment; filename="mesedi-export-`+sanitizeFilename(projectID)+`.json"`,
	)
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(archive); err != nil {
		h.Logger.Error("admin export: encode failed", "error", err.Error())
	}
}

// sanitizeFilename strips anything that isn't alphanumeric or
// underscore/dash so the Content-Disposition header can never
// inject a quote that breaks the header or a path traversal.
func sanitizeFilename(s string) string {
	out := make([]byte, 0, len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '_', r == '-':
			out = append(out, byte(r))
		default:
			out = append(out, '_')
		}
	}
	if len(out) == 0 {
		return "project"
	}
	return string(out)
}

// HandleAdminDeleteProject permanently deletes a project and every
// row tied to it. Used to honor the Privacy Policy's data-deletion
// right. Refuses the delete when the project still has an active
// Stripe subscription, the admin must cancel via the Stripe
// Dashboard first, partly to avoid silently dropping a paying
// customer and partly because Stripe records are retained for
// accounting regardless of our local state.
//
// Required confirmation: ?confirm=<project_name> must exactly match
// the project's name. This is the same typed-confirmation idiom
// GitHub and Linear use for destructive ops. Spelling matters.
func (h *Handlers) HandleAdminDeleteProject(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	if projectID == "" {
		writeError(w, http.StatusBadRequest, "missing project id")
		return
	}
	ctx := r.Context()

	p, err := h.Store.GetProject(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "project not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "load project: "+err.Error())
		return
	}

	confirm := r.URL.Query().Get("confirm")
	if confirm == "" || confirm != p.Name {
		writeError(
			w,
			http.StatusBadRequest,
			"confirmation mismatch, pass ?confirm=<exact project name>",
		)
		return
	}

	// Refuse if a Stripe subscription is still tied to this project.
	// The admin should cancel via Stripe Dashboard first so the
	// customer doesn't get charged after we wipe local state.
	if p.StripeSubscriptionID != "" {
		writeError(
			w,
			http.StatusConflict,
			"project has an active Stripe subscription ("+p.StripeSubscriptionID+
				"). Cancel it via the Stripe Dashboard before deleting.",
		)
		return
	}

	if err := h.Store.DeleteProject(ctx, projectID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "project not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "could not delete the project: "+err.Error())
		return
	}
	// audit_events is deliberately NOT in the delete cascade, and the
	// table carries project_name_snapshot / project_deleted_at for
	// exactly this case, so the row outlives the project it describes.
	// The Privacy Policy promises an audit log of administrative
	// actions "including project closure" kept for seven years. Until
	// 2026-08-27 that was true of customer-initiated closure and false
	// of founder-initiated deletion.
	h.recordAuditEventForProject(
		context.Background(),
		projectID,
		AuditActorPlatformAdmin,
		AuditAdminProjectDelete,
		"project",
		projectID,
		map[string]any{"project_name": p.Name, "owner_email": p.OwnerEmail},
	)
	h.Logger.Info("admin: project deleted",
		"project_id", projectID,
		"project_name", p.Name,
		"owner_email", cleanLogText(p.OwnerEmail),
	)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"project_id": projectID,
	})
}

// HandleAdminResetFailureGroups wipes every failure_group row for a
// single project so the next detector pass re-creates each one with
// isNew=true, which in turn triggers the webhook dispatcher to fire
// fresh failure_group.created events to any configured receivers
// (Discord, Slack, etc.). Used to reset a demo project between
// recording sessions or after a long-running synthetic-org build has
// already populated all the canonical signatures.
//
// Executions, events, and webhook_deliveries are NOT touched, only
// the grouping summary rows. The action is therefore reversible in
// the sense that the underlying execution history remains intact,
// the next round of detectors will regenerate identical groups.
//
// Required confirmation: ?confirm=<project_name> must exactly match
// the project's name, same idiom as HandleAdminDeleteProject. This
// is destructive enough (a paying customer loses their alert history
// summary view) that a typed confirmation is appropriate.
func (h *Handlers) HandleAdminResetFailureGroups(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	if projectID == "" {
		writeError(w, http.StatusBadRequest, "missing project id")
		return
	}
	ctx := r.Context()

	p, err := h.Store.GetProject(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "project not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "load project: "+err.Error())
		return
	}

	confirm := r.URL.Query().Get("confirm")
	if confirm == "" || confirm != p.Name {
		writeError(
			w,
			http.StatusBadRequest,
			"confirmation mismatch, pass ?confirm=<exact project name>",
		)
		return
	}

	deleted, err := h.Store.DeleteFailureGroupsByProject(ctx, projectID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "reset failure_groups: "+err.Error())
		return
	}
	// Audit BEFORE responding. This endpoint deleted 886 rows from
	// production on 2026-08-27 leaving no trace beyond a log line
	// that later aged out of Fly's retention window. The deletion was
	// only discovered by restoring an R2 backup and comparing counts,
	// and by then there was no way to tell which project had been
	// reset or by whom.
	h.recordAuditEventForProject(
		context.Background(),
		projectID,
		AuditActorPlatformAdmin,
		AuditAdminFailureGroupsReset,
		"project",
		projectID,
		map[string]any{"deleted": deleted, "project_name": p.Name},
	)
	h.Logger.Info("admin: failure_groups reset",
		"project_id", projectID,
		"project_name", p.Name,
		"deleted", deleted,
	)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"project_id":   projectID,
		"project_name": p.Name,
		"deleted":      deleted,
	})
}

// adminSetTierRequest is the JSON body for POST /admin/projects/{id}/tier.
// ExpiresDays > 0 means "this tier reverts to Hobby after N days from
// now"; 0 or negative means "permanent". Always re-applied on every
// call, pass 0 explicitly to clear a previously-set expiration.
type adminSetTierRequest struct {
	Tier        string `json:"tier"`
	ExpiresDays int    `json:"expires_days,omitempty"`
}

// HandleAdminSetTier manually flips a project's tier. Bypasses Stripe
// entirely, does NOT cancel an existing subscription if dropping
// Pro to Hobby. The founder is expected to handle Stripe cleanup
// separately (manually in the Stripe Dashboard, or via the customer's
// own Manage subscription link). This is a deliberate "founder knows
// what they're doing" design choice; an automated subscription cancel
// here would be too easy to misfire.
func (h *Handlers) HandleAdminSetTier(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	if projectID == "" {
		writeError(w, http.StatusBadRequest, "missing project id")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
	if err != nil {
		writeError(w, http.StatusBadRequest, "read body: "+err.Error())
		return
	}
	var req adminSetTierRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	tier := strings.ToLower(strings.TrimSpace(req.Tier))
	// Accept the legacy "pro" alias from older admin scripts but
	// normalize to "team" before writing. The dashboard's tier-flip
	// dropdown sends the new name; the legacy fallback is defensive.
	tier = normalizeTier(tier)
	switch tier {
	case TierHobby, TierTeam, TierProduction, TierEnterprise:
		// ok
	default:
		writeError(w, http.StatusBadRequest,
			"tier must be hobby, team, production, or enterprise")
		return
	}
	var expiresAt *time.Time
	if req.ExpiresDays > 0 {
		t := time.Now().UTC().Add(time.Duration(req.ExpiresDays) * 24 * time.Hour)
		expiresAt = &t
	}
	// Load the project BEFORE the update so the audit row can record
	// the from_tier value. Best-effort: a load failure is logged but
	// does not block the tier change; the audit row will then carry
	// from_tier="" and the customer still sees the change happened.
	var fromTier string
	if p, gerr := h.Store.GetProject(context.Background(), projectID); gerr == nil && p != nil {
		fromTier = p.Tier
	}
	if err := h.Store.UpdateProjectTier(context.Background(), projectID, tier, expiresAt); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "project not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "could not change the tier: "+err.Error())
		return
	}
	h.Logger.Info("admin: tier set",
		"project_id", projectID,
		"new_tier", tier,
		"expires_days", req.ExpiresDays,
	)
	// step C / PL4, surface platform-admin tier changes in the
	// customer's own audit log so they can attribute a sudden tier
	// flip back to a Mesedi-side action rather than silently to
	// "someone in your org." Actor is the synthetic
	// AuditActorPlatformAdmin sentinel; the specific staff identity
	// is intentionally not exposed to the customer.
	tierMeta := map[string]any{
		"from_tier":    fromTier,
		"to_tier":      tier,
		"expires_days": req.ExpiresDays,
	}
	if expiresAt != nil {
		tierMeta["expires_at"] = expiresAt.UTC().Format(time.RFC3339)
	}
	h.recordAuditEventForProject(
		context.Background(),
		projectID,
		AuditActorPlatformAdmin,
		AuditTierChangeByPlatformAdmin,
		"project",
		projectID,
		tierMeta,
	)
	// Tier-clamp wave: any per-project settings that now exceed the new
	// tier's caps (retention_days today; more settings as the tier-cap
	// surface grows). Actor is AuditActorPlatformAdmin so the audit
	// row attributes the clamp to Mesedi staff, matching the tier
	// change itself. See tier_change_cascade.go for the full policy.
	if cerr := h.applyTierChangeCascade(
		context.Background(), projectID, AuditActorPlatformAdmin, fromTier, tier,
	); cerr != nil {
		// Cascade errors are logged but do NOT roll back the tier
		// change, the tier flip has already been persisted and
		// audited above, and a partial-clamp state is preferable to
		// an incomplete tier change.
		h.Logger.Warn("admin: tier-change cascade failed",
			"project_id", projectID,
			"error", cerr.Error())
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"project_id": projectID,
		"tier":       tier,
		"expires_at": expiresAt,
	})
}

// adminGrantRequest is the JSON body for POST /admin/projects/{id}/grant.
// Executions is signed so the admin can revoke a grant by passing a
// negative value through the same endpoint. ExpiresDays > 0 sets a
// grant expiration N days from now; 0 means "never expires". Each
// call overwrites the previous expiration (single-grant model).
type adminGrantRequest struct {
	Executions  int64 `json:"executions"`
	ExpiresDays int   `json:"expires_days,omitempty"`
}

// HandleAdminGrantExecutions adjusts a project's granted_executions
// column. Positive Executions grants quota (e.g., 100,000 to promote
// an early signup); negative Executions revokes a prior grant.
//
// Guardrails: cap the absolute delta at 10,000,000 to make finger-
// flubs cheaper. A single grant > 10M is almost certainly a typo;
// the admin can issue multiple grants if they really need more.
func (h *Handlers) HandleAdminGrantExecutions(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	if projectID == "" {
		writeError(w, http.StatusBadRequest, "missing project id")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
	if err != nil {
		writeError(w, http.StatusBadRequest, "read body: "+err.Error())
		return
	}
	var req adminGrantRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	// Executions == 0 is allowed ONLY if the caller is updating the
	// expiration of an existing grant. Without that exception we'd
	// reject a no-op-delta request the admin uses to extend (or
	// clear) the expiration of a previously-granted bonus.
	if req.Executions == 0 && req.ExpiresDays == 0 {
		writeError(w, http.StatusBadRequest, "executions must be non-zero, or expires_days must be set")
		return
	}
	const maxAbs = int64(10_000_000)
	if req.Executions > maxAbs || req.Executions < -maxAbs {
		writeError(w, http.StatusBadRequest, "executions delta exceeds 10M guardrail")
		return
	}
	var expiresAt *time.Time
	if req.ExpiresDays > 0 {
		t := time.Now().UTC().Add(time.Duration(req.ExpiresDays) * 24 * time.Hour)
		expiresAt = &t
	}
	if err := h.Store.AddGrantedExecutions(context.Background(), projectID, req.Executions, expiresAt); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "project not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "grant executions: "+err.Error())
		return
	}
	h.Logger.Info("admin: executions granted",
		"project_id", projectID,
		"delta", req.Executions,
		"expires_days", req.ExpiresDays,
	)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"project_id": projectID,
		"delta":      req.Executions,
		"expires_at": expiresAt,
	})
}

// AdminStorageResponse is the JSON payload for GET /admin/storage.
// Bundles disk-level numbers (DB file size, volume capacity) with
// per-project breakdown so the founder can spot heavy users before
// the SQLite volume fills.
type AdminStorageResponse struct {
	// DatabaseFileBytes is the size of /data/mesedi.db on disk.
	DatabaseFileBytes int64 `json:"database_file_bytes"`
	// VolumeTotalBytes is the size of the mounted volume.
	VolumeTotalBytes int64 `json:"volume_total_bytes"`
	// VolumeFreeBytes is the available space on the mounted volume.
	VolumeFreeBytes int64 `json:"volume_free_bytes"`
	// VolumeMountPath is the path we measured. Empty when not
	// running on a real volume mount (local dev).
	VolumeMountPath string `json:"volume_mount_path,omitempty"`
	// Projects is the per-project breakdown sorted by estimated
	// bytes descending, biggest consumers first.
	Projects []*store.ProjectStorage `json:"projects"`
}

// HandleAdminStorage returns DB file size, volume capacity, and a
// per-project storage breakdown. The founder uses this to decide
// when to extend the Fly volume, when to dunning the heaviest
// users, or whether a single customer is hot-spotting disk.
//
// Volume measurement uses syscall.Statfs against the parent
// directory of the DB file. On local dev (when /data doesn't
// exist) this returns the host filesystem stats, useful enough
// for debugging without special-casing.
func (h *Handlers) HandleAdminStorage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Per-project breakdown via SQL.
	projects, err := h.Store.GetProjectStorageStats(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "storage stats: "+err.Error())
		return
	}

	// DB file size: stat the main file. Fly volume is mounted at
	// /data; in dev the DB lives under the working directory. Try
	// both and use whichever resolves.
	resp := AdminStorageResponse{Projects: projects}
	for _, candidate := range []string{
		"/data/mesedi.db",
		"./mesedi-dev.db",
	} {
		info, err := os.Stat(candidate)
		if err == nil {
			resp.DatabaseFileBytes = info.Size()
			resp.VolumeMountPath = candidate
			break
		}
	}

	// Volume capacity: statfs on the directory holding the DB. If
	// we couldn't locate the DB above, fall back to /data so we
	// still report the volume even if the file is missing.
	statfsTarget := "/data"
	if resp.VolumeMountPath != "" {
		// strip the filename, Statfs wants a directory
		if idx := strings.LastIndex(resp.VolumeMountPath, "/"); idx > 0 {
			statfsTarget = resp.VolumeMountPath[:idx]
		}
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs(statfsTarget, &stat); err == nil {
		// nolint:gosec, Bsize and Blocks are platform-dependent
		// signed/unsigned; the cast is safe at our volume sizes.
		resp.VolumeTotalBytes = int64(stat.Bsize) * int64(stat.Blocks)
		resp.VolumeFreeBytes = int64(stat.Bsize) * int64(stat.Bavail)
	} else {
		h.Logger.Warn("admin storage: statfs failed",
			"path", statfsTarget, "error", err.Error())
	}

	writeJSON(w, http.StatusOK, resp)
}

// HandleAdminListProjects returns every project in the database with
// activity aggregates. Used by the founder dashboard's /admin landing
// page. The shape mirrors store.AdminProjectRow exactly; the dashboard
// renders the fields it cares about (table) and ignores the rest.
//
// No pagination yet. At founder-traffic scale (low thousands of
// signups) the full list fits in a single response comfortably.
// Pagination + filtering becomes a slice 3+ concern.
func (h *Handlers) HandleAdminListProjects(w http.ResponseWriter, r *http.Request) {
	rows, err := h.Store.ListAllProjects(r.Context())
	if err != nil {
		h.Logger.Error("admin: list all projects failed", "error", err.Error())
		writeError(w, http.StatusInternalServerError, "list projects: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"projects": rows,
		"count":    len(rows),
	})
}
