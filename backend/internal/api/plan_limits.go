package api

// Whether this server applies Mesedi Cloud's plan limits. They apply
// only where payments are set up (all three Stripe settings present):
// a server that takes no payments, such as a self-hosted one, applies
// none of them, since nobody on it can pay to lift them.
//
// The plan limits are the run quota and its billing cap, the
// retention cap and the retention window a new project starts with,
// the gate and monthly count on AI explanations, the Team-only team
// invites, audit log and request record, and the per-plan caps on
// detector settings. Protections that are not plan limits (request
// size limits, the upload memory budget, rate limits, abuse
// detection, key roles) apply on every server alike.

// planLimitsApply says whether this server applies Mesedi Cloud's
// plan limits.
func (h *Handlers) planLimitsApply() bool {
	return h.Stripe.Configured()
}

// planTier is the tier whose caps on detector settings apply to a
// project on tier. Where plan limits apply it is the project's own
// tier. On a server that takes no payments every project gets the
// caps of the hand-sold tiers, the highest there are, which still
// bound what one setting may cost the server.
func (h *Handlers) planTier(tier string) string {
	if !h.planLimitsApply() {
		return TierProduction
	}
	return tier
}

// noPlanRetentionMaxDays is the longest retention a project may set on
// a server that takes no payments: the sanity ceiling every tier
// shares, with indefinite retention also allowed.
const noPlanRetentionMaxDays = 3650

// retentionCap is the tier's retention cap where plan limits apply. A
// server that takes no payments has no plan cap: any length up to the
// sanity ceiling, or indefinite.
func (h *Handlers) retentionCap(tier string) (maxDays int, allowIndefinite bool) {
	if !h.planLimitsApply() {
		return noPlanRetentionMaxDays, true
	}
	return tierRetentionCap(tier)
}
