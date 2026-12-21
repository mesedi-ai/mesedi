package api

// The downgrade to Hobby handler and its email, kept apart from
// billing.go so each file stays under the 1000-line size limit.

import (
	"errors"
	"net/http"
	"time"

	"github.com/stripe/stripe-go/v82"
	"github.com/stripe/stripe-go/v82/subscription"

	"mesedi/backend/internal/mail"
	"mesedi/backend/internal/store"
)

// HandleDowngradeToHobby cancels the project's Cloud Team Stripe
// subscription at the current period end (no proration), flips tier
// back to Hobby in the database, and clears the Stripe subscription
// id pointer. Customer keeps all their data, just loses Team
// features and 100K execs/period when the period rolls over. Wired
// for the customer-facing "Downgrade to Hobby" branch of the close-
// account flow on /app/settings. Admin only.
func (h *Handlers) HandleDowngradeToHobby(w http.ResponseWriter, r *http.Request) {
	if !h.requireRole(w, r, "admin") {
		return
	}
	if !h.requireMayWeaken(w, r, "Downgrading the plan, which shortens retention,") {
		return
	}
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
	if normalizeTier(p.Tier) != TierTeam {
		writeError(w, http.StatusConflict,
			"project is not on Cloud Team; downgrade only makes sense from Team")
		return
	}
	// PL6, Hobby is 1 project, 1 person. If the calling org has
	// more than one member, the downgrade would leave them in an
	// inconsistent state (members continuing to authenticate against
	// what is now a single-user tier). Refuse with a clear message
	// so the admin removes the others first. Fail-open if the tenant
	// lookup fails: we already know the project exists from the
	// GetProject above and the admin has already passed the role
	// check via requireRole.
	tenantPtr, terr := h.Store.GetProjectTenantID(r.Context(), p.ProjectID)
	if terr == nil && tenantPtr != nil && *tenantPtr != "" {
		members, mlerr := h.Store.ListOrganizationMembers(r.Context(), *tenantPtr)
		if mlerr == nil && len(members) > 1 {
			writeError(w, http.StatusConflict,
				"cannot downgrade to Hobby with multiple team members; Hobby is 1 project, 1 person. Remove other members from /app/team before downgrading.")
			return
		}
	}

	// Two paths depending on whether there's a real Stripe subscription
	// on file:
	//
	// (A) Live subscription: cancel at current_period_end so the
	//     customer keeps Team for paid-for time. The
	//     subscription.updated/deleted webhook flips DB tier to Hobby
	//     when the period rolls.
	//
	// (B) Tier=Team in DB but no Stripe subscription id (the corrupted
	//     state that resulted from the prior handleCheckoutCompleted
	//     bug auto-upgrading every checkout.session.completed): there's
	//     nothing to cancel on Stripe's side, so the subscription
	//     webhook never fires. Flip the DB directly to Hobby so the
	//     customer can actually escape the wrong tier (Robert
	//     flagged this).
	if p.StripeSubscriptionID != "" && h.Stripe.Configured() {
		h.Stripe.applyKey()
		cancelAtPeriodEnd := true
		sub, sErr := subscription.Update(p.StripeSubscriptionID, &stripe.SubscriptionParams{
			CancelAtPeriodEnd: &cancelAtPeriodEnd,
		})
		if sErr != nil {
			h.Logger.Error("downgrade: subscription.update cancel_at_period_end failed",
				"project_id", projectID, "sub_id", p.StripeSubscriptionID, "error", sErr.Error())
			writeError(w, http.StatusBadGateway,
				"could not schedule Stripe cancellation: "+sErr.Error())
			return
		}
		// Fire the downgrade-scheduled confirmation email. Best-effort:
		// log on error but never block the response. PeriodEnd comes
		// from Stripe's response so the customer's email reflects what
		// Stripe actually agreed to, not what we predicted (email
		// notifications).
		h.sendDowngradeEmailBestEffort(r, p, periodEndFromSub(sub), false)

		// audit log: downgrade is admin-tier and reversible up
		// until the period rolls. Captured here so a customer can
		// see who scheduled the cancel and at what time.
		h.recordAuditEvent(r, AuditBillingDowngrade, "subscription", p.StripeSubscriptionID, map[string]any{
			"from_tier":            p.Tier,
			"to_tier":              TierHobby,
			"cancel_at_period_end": true,
		})

		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"message": "Cloud Team will cancel at the end of the current period and the project will revert to Cloud Hobby.",
		})
		return
	}

	// Path (B): no live subscription. Flip DB tier immediately.
	priorTier := p.Tier
	if err := h.Store.UpdateProjectBilling(
		r.Context(),
		p.ProjectID,
		TierHobby,
		p.StripeCustomerID,
		"",
		nil,
		nil,
	); err != nil {
		writeError(w, http.StatusInternalServerError,
			"could not update tier: "+err.Error())
		return
	}
	// Tier-clamp wave: clamp settings that now exceed Hobby's caps.
	// Path B is the corrupted-state variant of subscription-deleted:
	// the DB tier flipped to Hobby instantly because no Stripe
	// subscription existed to cancel. Same downgrade semantics as
	// handleSubscriptionDeleted, same cascade behavior. Actor is the
	// project owner: this endpoint is customer-initiated.
	if cerr := h.applyTierChangeCascade(
		r.Context(), p.ProjectID, p.OwnerEmail, priorTier, TierHobby,
	); cerr != nil {
		h.Logger.Warn("downgrade path-B: tier-change cascade failed",
			"project_id", projectID,
			"error", cerr.Error())
	}
	h.Logger.Info("downgrade: direct tier flip (no active Stripe subscription)",
		"project_id", projectID,
		"prior_tier", priorTier,
		"stripe_customer_id", p.StripeCustomerID)
	// Path-B email: ImmediateFlip=true so the template phrases it as
	// "reverted to Cloud Hobby" rather than "scheduled cancel".
	h.sendDowngradeEmailBestEffort(r, p, time.Now().UTC(), true)

	// audit log: Path-B (immediate flip) variant. Same action
	// slug; metadata records that this was the synchronous path.
	h.recordAuditEvent(r, AuditBillingDowngrade, "project", projectID, map[string]any{
		"from_tier": p.Tier,
		"to_tier":   TierHobby,
		"immediate": true,
		"path":      "no_active_subscription",
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": "Reverted to Cloud Hobby. No Stripe subscription was active to cancel.",
	})
}

// sendDowngradeEmailBestEffort renders + sends the
// downgrade-scheduled confirmation. Failure is logged but never
// surfaced to the caller; the downgrade itself already succeeded
// and the email is a side notification. Skipped when the project
// has no owner email on file.
func (h *Handlers) sendDowngradeEmailBestEffort(
	r *http.Request,
	p *store.Project,
	periodEnd time.Time,
	immediateFlip bool,
) {
	if h.Mailer == nil || !h.Mailer.Enabled() || p.OwnerEmail == "" {
		return
	}
	dashboardBase := h.resolveDashboardBase(r)
	if mailErr := h.Mailer.SendDowngradeScheduled(
		r.Context(),
		mail.DowngradeScheduledInput{
			ToEmail:       p.OwnerEmail,
			ProjectName:   p.Name,
			PeriodEnd:     periodEnd,
			DashboardURL:  dashboardBase,
			ImmediateFlip: immediateFlip,
		},
	); mailErr != nil {
		h.Logger.Warn("downgrade scheduled email send failed",
			"project_id", p.ProjectID,
			"to_email", cleanLogText(p.OwnerEmail),
			"error", mailErr.Error())
	}
}

// periodEndFromSub pulls current_period_end off a Stripe Subscription
// response. Falls back to one month from now if Stripe's response is
// missing the bound (shouldn't happen for an active sub but be
// defensive so the email always has a sensible date).
func periodEndFromSub(sub *stripe.Subscription) time.Time {
	if sub != nil && len(sub.Items.Data) > 0 &&
		sub.Items.Data[0].CurrentPeriodEnd > 0 {
		return time.Unix(sub.Items.Data[0].CurrentPeriodEnd, 0).UTC()
	}
	return time.Now().UTC().AddDate(0, 1, 0)
}
