package api

// Per-tier quotas and prices and the overage and cap arithmetic built
// on them, kept apart from billing.go so each file stays under the
// 1000-line size limit. The tier constants themselves stay in
// billing.go, where tools/check-tier-constants.sh reads them.

import (
	"time"

	"mesedi/backend/internal/store"
)

// ── helpers ────────────────────────────────────────────────────

// tierExecutionLimit returns the included monthly execution quota
// for a tier. Enterprise returns 0 meaning "no fixed limit"; the
// dashboard renders that as the unicode infinity sign.
//
// Reads through the Effective* helpers so staging test overrides
// (MESEDI_HOBBY_EXECUTION_LIMIT_OVERRIDE et al.) transparently
// propagate to every quota-check callsite. Production never sets
// the overrides, so the behavior is identical to the raw constants.
func tierExecutionLimit(tier string) int64 {
	switch normalizeTier(tier) {
	case TierHobby:
		return EffectiveHobbyExecutionLimit()
	case TierTeam:
		return EffectiveTeamExecutionIncluded()
	case TierProduction, TierEnterprise:
		// Volume is contract-negotiated on both hand-sold tiers, so
		// there is no included quota to enforce here.
		return 0
	default:
		return EffectiveHobbyExecutionLimit()
	}
}

// tierOveragePriceUSD returns the per-execution overage price for a
// tier. Enterprise returns 0 (no per-execution overage; contract-
// driven). Hobby is the most expensive per unit, Team is half that
// rate.
func tierOveragePriceUSD(tier string) float64 {
	switch normalizeTier(tier) {
	case TierHobby:
		return HobbyOveragePriceUSD
	case TierTeam:
		return TeamOveragePriceUSD
	default:
		return 0
	}
}

// computeOverageCostUSD returns the paid-overage cost for the
// project's current period. Computed live from the execution count
// rather than persisted so there's exactly one source of truth.
//
// Formula: max(0, executions_this_period - included_quota) *
//
//	per-execution rate for the project's tier.
//
// Included quota = tier base + non-expired admin-granted bonus.
// Enterprise returns 0 (no per-execution overage; contract-driven).
func computeOverageCostUSD(p *store.Project) float64 {
	if p == nil {
		return 0
	}
	tier := normalizeTier(p.Tier)
	rate := tierOveragePriceUSD(tier)
	if rate == 0 {
		return 0
	}
	now := time.Now().UTC()
	grant := p.GrantedExecutions
	if p.GrantedExecutionsExpiresAt != nil && now.After(*p.GrantedExecutionsExpiresAt) {
		grant = 0
	}
	included := tierExecutionLimit(tier) + grant
	if included < 0 {
		included = 0
	}
	overUnits := p.ExecutionsThisPeriod - included
	if overUnits <= 0 {
		return 0
	}
	return float64(overUnits) * rate
}

// capExceeded reports whether the project's current per-period
// overage cost has crossed its billing_cap_usd. Returns the
// computed cost and the cap so callers can include both in the
// error message. A zero or negative cap is treated as "no cap"
// (the customer explicitly opted into uncapped billing); ingest
// proceeds normally. Enterprise projects also bypass since their
// per-execution rate is 0.
//
// No-card hard-cap: any project with no Stripe customer on file
// (Hobby that never attached, or Team that removed the card mid-cycle
// per ) is hard-capped at the included quota. The first execution
// past the included quota returns true here, blocking ingest until
// the customer attaches a card via POST /billing/payment-method/setup.
// This is the right behavior because we have no way to charge them
// for accrued overage; without this guard a cardless project would
// silently accumulate uncollectable overage each month.
//
// Enterprise is exempt because computeOverageCostUSD returns 0 for
// them (zero per-execution rate), so cost > 0 is false and the
// hard-cap branch is never entered.
func capExceeded(p *store.Project) (bool, float64, float64) {
	if p == nil {
		return false, 0, 0
	}
	cost := computeOverageCostUSD(p)

	// No-card hard cap: cost > 0 means they're past the included
	// quota; block immediately. The reported "cap" is 0 so the 402
	// message can say "free quota exceeded; add a card to continue."
	// Applies to Hobby that never added a card AND Team that removed
	// theirs mid-cycle. Reads card_on_file (migration 022) so
	// the signal works for Team where stripe_customer_id stays
	// populated after removal (subscription linkage preserved).
	if !p.CardOnFile {
		return cost > 0, 0, cost
	}

	capUSD := p.BillingCapUSD
	if capUSD <= 0 {
		return false, capUSD, cost
	}
	return cost >= capUSD, capUSD, cost
}

// effectiveCapUSD returns the dollar overage ceiling the cap-check
// actually enforces for this project right now. Mirrors capExceeded's
// branching so the dashboard can render the same number the ingest
// path applies.
//
//   - Anyone with no Stripe customer → 0 (hard cap at included quota,
//     covers Hobby that never attached AND Team that removed mid-cycle)
//   - Anyone else with BillingCapUSD > 0 → BillingCapUSD
//   - Anyone else with BillingCapUSD <= 0 → math.Inf(+1) is too noisy
//     for the JSON wire; we return 0 here too and the dashboard treats
//     0 + has_payment_method=true as "uncapped" (renders an infinity
//     sign instead of "$0.00").
func effectiveCapUSD(p *store.Project) float64 {
	if p == nil {
		return 0
	}
	if !p.CardOnFile {
		return 0
	}
	if p.BillingCapUSD > 0 {
		return p.BillingCapUSD
	}
	return 0
}
