package api

// AI root-cause analysis usage and overage pricing, kept apart from
// billing.go so each file stays under the 1000-line size limit.

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"mesedi/backend/internal/store"
)

// HandleGetAIAnalysesUsage returns how many LLM-assisted root-cause
// analyses the calling project has consumed this period, the cap,
// and on Hobby tier the per-analysis price + estimated period-end
// spend. Counting follows the same logic as
// HandleAnalyzeFailureGroup so the surfaced number matches
// enforcement: per-tenant on Team (since tenant scope is the
// enforcement boundary), per-project on Hobby (single-project tier).
//
// Tier branching:
//   - Hobby: Applicable=true, Limit=HobbyAIAnalysisLimit (50),
//     PricePerAnalysisUSD=$0.75, EstimatedSpendUSD=count*$0.75.
//     Dashboard renders pay-per-use chip + confirmation modal.
//   - Team: Applicable=true, Limit=TeamAIAnalysisLimit (200).
//     Included in the flat $99/mo, no per-analysis price surfaced.
//   - Enterprise: Applicable=false. No contractual cap. Dashboard
//     hides the counter.
//
// Available on all auth'd projects so the dashboard can call it
// regardless of tier and decide UI based on Applicable + Tier.
func (h *Handlers) HandleGetAIAnalysesUsage(w http.ResponseWriter, r *http.Request) {
	projectID, ok := ProjectIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "no project context")
		return
	}
	p, err := h.Store.GetProject(r.Context(), projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "project not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "load project: "+err.Error())
		return
	}

	tier := normalizeTier(p.Tier)
	resp := AIAnalysesUsageResponse{
		OK:   true,
		Tier: tier,
	}

	if tier == TierProduction || tier == TierEnterprise || !h.planLimitsApply() {
		// Hand-sold tiers: counter not applicable, no per-analysis
		// billing (allocation is contract-negotiated). A server that
		// takes no payments counts against no limit either.
		// Dashboard interprets Applicable=false to hide the card.
		writeJSON(w, http.StatusOK, resp)
		return
	}

	// Hobby + Team: surface count + cap. Both tiers use the same
	// "since current_period_start (or 30-day fallback)" window so
	// the displayed number matches the rate-limit math in the
	// enforcement handler.
	resp.Applicable = true

	since := time.Now().UTC().AddDate(0, -1, 0)
	if p.CurrentPeriodStart != nil {
		since = *p.CurrentPeriodStart
		resp.PeriodStart = p.CurrentPeriodStart
		resp.PeriodEnd = p.CurrentPeriodEnd
	}

	// Count selection: Team caps per-organization (tenant scope),
	// Hobby caps per-project (Hobby is single-project tier so
	// tenant scope and project scope are equivalent and the
	// per-project query is sufficient). Hobby skips the tenant-id
	// lookup entirely.
	var count int
	var cErr error
	if tier == TierTeam {
		tenantID, terr := h.Store.GetProjectTenantID(r.Context(), projectID)
		switch {
		case terr == nil && tenantID != nil && *tenantID != "":
			count, cErr = h.Store.CountAIAnalysesByTenantSince(
				r.Context(), *tenantID, since,
			)
		default:
			// tenant_id NULL or lookup failed: fall back to project
			// scope. See HandleAnalyzeFailureGroup for the rationale
			// on accepting this legacy-row edge case.
			count, cErr = h.Store.CountAIAnalysesSincePeriodStart(
				r.Context(), projectID, since,
			)
		}
	} else {
		// Hobby: per-project count is canonical.
		count, cErr = h.Store.CountAIAnalysesSincePeriodStart(
			r.Context(), projectID, since,
		)
	}
	if cErr != nil {
		writeError(w, http.StatusInternalServerError,
			"count ai analyses: "+cErr.Error())
		return
	}
	resp.Count = count

	switch tier {
	case TierTeam:
		// Team: limit is the included threshold (200), not a hard
		// cap. Surface the overage rate so the dashboard chip can
		// render the running pay-as-you-go spend once count
		// crosses included.
		teamLimit := EffectiveTeamAIAnalysisLimit()
		resp.Limit = teamLimit
		overagePrice := TeamAIAnalysisOveragePriceUSD
		var overageSpend float64
		if count > teamLimit {
			overageSpend = float64(count-teamLimit) * TeamAIAnalysisOveragePriceUSD
		}
		resp.PricePerAnalysisUSD = &overagePrice
		resp.EstimatedSpendUSD = &overageSpend
	case TierHobby:
		// Hobby: limit IS the hard cap (50). Every analysis bills
		// at the per-use price from analysis because Hobby
		// doesn't include any.
		resp.Limit = EffectiveHobbyAIAnalysisLimit()
		price := HobbyAIAnalysisPriceUSD
		spend := float64(count) * HobbyAIAnalysisPriceUSD
		resp.PricePerAnalysisUSD = &price
		resp.EstimatedSpendUSD = &spend
	}

	writeJSON(w, http.StatusOK, resp)
}

// computeTeamAIAnalysisOverageCostUSD counts analyses across the
// project's tenant since CurrentPeriodStart and returns
// (overage_cost_USD, overage_count), the analyses ABOVE
// TeamAIAnalysisLimit, multiplied by TeamAIAnalysisOveragePriceUSD.
//
// Counting follows the same logic as HandleAnalyzeFailureGroup so
// the InvoiceItem amount matches what the dashboard chip displayed
// during the period. Tenant-scoped because Team allows unlimited
// projects under one org; a per-project count would let customers
// trivially bypass the included quota by spawning more projects.
//
// Returns (0, 0) on:
//   - DB lookup error (fail-safe: don't bill a number we can't trust;
//     next event will re-count)
//   - count <= TeamAIAnalysisLimit (inside the included quota)
func (h *Handlers) computeTeamAIAnalysisOverageCostUSD(
	ctx context.Context, p *store.Project, logger *slog.Logger,
) (float64, int) {
	since := time.Now().UTC().AddDate(0, -1, 0)
	if p.CurrentPeriodStart != nil {
		since = *p.CurrentPeriodStart
	}
	tenantID, terr := h.Store.GetProjectTenantID(ctx, p.ProjectID)
	var count int
	var cErr error
	switch {
	case terr == nil && tenantID != nil && *tenantID != "":
		count, cErr = h.Store.CountAIAnalysesByTenantSince(ctx, *tenantID, since)
	default:
		count, cErr = h.Store.CountAIAnalysesSincePeriodStart(ctx, p.ProjectID, since)
	}
	if cErr != nil {
		logger.Warn("team AI analysis overage count failed (treating as zero)",
			"project_id", p.ProjectID, "error", cErr.Error())
		return 0, 0
	}
	teamLimit := EffectiveTeamAIAnalysisLimit()
	if count <= teamLimit {
		return 0, 0
	}
	overage := count - teamLimit
	return float64(overage) * TeamAIAnalysisOveragePriceUSD, overage
}
