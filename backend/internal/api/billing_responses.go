package api

// JSON response bodies of the billing endpoints, kept apart from
// billing.go so each file stays under the 1000-line size limit.

import (
	"time"

	"mesedi/backend/internal/store"
)

// ── response payloads ──────────────────────────────────────────

type BillingStatusResponse struct {
	OK                   bool   `json:"ok"`
	ProjectID            string `json:"project_id"`
	Tier                 string `json:"tier"`
	ExecutionsThisPeriod int64  `json:"executions_this_period"`
	IncludedExecutions   int64  `json:"included_executions"`
	// GrantedExecutions surfaces the raw admin-granted bonus so the
	// dashboard can render it as marketing social proof on the tier
	// card ("5,000 included · +100,000 admin granted"). Zero means
	// no grant; negative means a prior grant was revoked. This value
	// is zeroed out in the response when the grant has expired.
	GrantedExecutions int64 `json:"granted_executions"`
	// GrantedExecutionsExpiresAt is the moment the bonus stops
	// counting. Nil means no expiration set. When the dashboard
	// renders the grant on the tier card, it should also show this
	// date + a days-remaining countdown.
	GrantedExecutionsExpiresAt *time.Time `json:"granted_executions_expires_at,omitempty"`
	// TierExpiresAt is the moment an admin-flipped tier reverts to
	// Hobby. Nil means the tier is permanent. The dashboard shows
	// this on the current-tier row when set.
	TierExpiresAt            *time.Time `json:"tier_expires_at,omitempty"`
	OveragePricePerExecution float64    `json:"overage_price_per_execution_usd"`
	// BillingCapUSD is the monthly hard cap on overage spend. When
	// OverageCostThisPeriodUSD crosses this number the ingest path
	// silent-drops new executions with 402. Default $200; future
	// slice lets customers configure it.
	BillingCapUSD float64 `json:"billing_cap_usd"`
	// OverageCostThisPeriodUSD is the running paid-overage cost for
	// the active period. Resets to 0 on invoice.paid + on the
	// per-tier rollover for Hobby (which has no Stripe invoice).
	OverageCostThisPeriodUSD float64    `json:"overage_cost_this_period_usd"`
	CurrentPeriodStart       *time.Time `json:"current_period_start,omitempty"`
	CurrentPeriodEnd         *time.Time `json:"current_period_end,omitempty"`
	StripeCustomerID         string     `json:"stripe_customer_id,omitempty"`
	StripeSubscriptionID     string     `json:"stripe_subscription_id,omitempty"`
	// CanUpgrade is true when this project can go from Hobby to Team
	// via POST /billing/checkout. False if already on Team or
	// Enterprise.
	CanUpgrade bool `json:"can_upgrade"`
	// CanManage is true when this project has an existing Stripe
	// customer / subscription it can manage via POST /billing/portal.
	CanManage bool `json:"can_manage"`
	// HasPaymentMethod is true when the project has a Stripe customer
	// id on file (indicating a card has been attached via either the
	// Team Checkout flow or the Hobby Setup Intent flow). For Hobby
	// specifically, false here means the project is hard-capped at the
	// included free quota and ingest returns 402 the moment a
	// customer exceeds it. The dashboard uses this to surface an
	// "Add a card" CTA on /app/billing.
	HasPaymentMethod bool `json:"has_payment_method"`
	// EffectiveCapUSD is the cap that ingest actually enforces right
	// now. For Hobby-no-card projects it's 0 (hard-cap at included
	// quota); for everyone else it's BillingCapUSD. The dashboard
	// renders this in the "Cap" row so the customer sees the same
	// number ingest applies.
	EffectiveCapUSD float64 `json:"effective_cap_usd"`
	// PlanLimits is false on a server that takes no payments: it
	// applies no plan limits, and the quota fields above are zero.
	PlanLimits bool `json:"plan_limits"`
}

type CheckoutResponse struct {
	OK        bool   `json:"ok"`
	URL       string `json:"url"`
	SessionID string `json:"session_id"`
}

type PortalResponse struct {
	OK  bool   `json:"ok"`
	URL string `json:"url"`
}

type UsageResponse struct {
	OK    bool                        `json:"ok"`
	Days  []store.DailyExecutionCount `json:"days"`
	Since time.Time                   `json:"since"`
	Until time.Time                   `json:"until"`
}

// AIAnalysesUsageResponse is the body of GET /billing/ai-analyses-usage.
// Surfaces how many LLM-assisted root-cause analyses
// the calling project has consumed this period, the cap, and on
// Hobby tier the per-analysis price + estimated period-end spend.
// The dashboard renders an "X of N" counter on /app/billing + an
// at-a-glance chip on the main user dashboard so customers can see
// headroom before they hit the rate-limit on POST /failure-groups/{id}/analyze.
//
// Applicable is true on Hobby (pay-per-use, 50/period at $0.75
// each) and Team (200 / period included). Hobby surfaces
// PricePerAnalysisUSD and EstimatedSpendUSD so the chip can show
// the running cost.
//
// Applicable is false for Enterprise: no cap by contract, no
// per-analysis billing. Dashboard hides the counter.
type AIAnalysesUsageResponse struct {
	OK          bool       `json:"ok"`
	Applicable  bool       `json:"applicable"`
	Tier        string     `json:"tier"`
	Count       int        `json:"count"`
	Limit       int        `json:"limit"`
	PeriodStart *time.Time `json:"period_start,omitempty"`
	PeriodEnd   *time.Time `json:"period_end,omitempty"`

	// PricePerAnalysisUSD is the per-analysis charge on Hobby tier
	// (pay-per-use). Nil on Team (included in flat $99/mo) and
	// Enterprise (no per-analysis billing).
	PricePerAnalysisUSD *float64 `json:"price_per_analysis_usd,omitempty"`
	// EstimatedSpendUSD is the running period-end charge for Hobby
	// based on count * PricePerAnalysisUSD. Surfaced so the
	// confirmation modal and chip can show "you've spent $X this
	// period." Nil on Team and Enterprise.
	EstimatedSpendUSD *float64 `json:"estimated_spend_usd,omitempty"`
}
