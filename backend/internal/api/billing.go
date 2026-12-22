// Stripe billing endpoints. This file implements the four backend
// surfaces needs:
//
//	POST /billing/checkout: auth-required. Creates a Stripe
//	                           Checkout session for the calling
//	                           project to upgrade Hobby → Pro;
//	                           returns the hosted-Checkout URL.
//
//	POST /billing/portal: auth-required. Creates a Stripe
//	                           Customer Portal session so an
//	                           already-paying project can update
//	                           card, see invoices, or cancel.
//
//	GET  /billing: auth-required. Returns the calling
//	                           project's tier, current-period
//	                           executions used, period bounds, and
//	                           tier-defined limits. Drives the
//	                           dashboard /app/billing page.
//
//	GET  /billing/usage: auth-required. Returns daily
//	                           execution counts for the last 30
//	                           days. Drives the usage chart on the
//	                           billing page.
//
//	POST /billing/webhook: PUBLIC (no bearer). Receives Stripe
//	                           events. Authenticity is verified via
//	                           the Stripe-Signature header and the
//	                           shared webhook secret. Dispatches
//	                           checkout.session.completed,
//	                           customer.subscription.updated,
//	                           customer.subscription.deleted, and
//	                           invoice.paid.
//
// Enforcement (Hobby silent-drop, Pro overage usage records) is
// deliberately not wired in this slice, the counter increments on
// every POST /executions but nothing gates on it yet. The follow-up
// enforcement slice adds those gates without changing the schema.
package api

import (
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/stripe/stripe-go/v82"
	portalsession "github.com/stripe/stripe-go/v82/billingportal/session"
	checkoutsession "github.com/stripe/stripe-go/v82/checkout/session"
	"github.com/stripe/stripe-go/v82/customer"
	"github.com/stripe/stripe-go/v82/subscription"

	"mesedi/backend/internal/mail"
	"mesedi/backend/internal/store"
)

// ── tier constants (mirror /pricing page) ───────────────────────
//
// The 4-tier pricing model (post-Tier-1-4 rewrite):
//
//   Self-Hosted (Community Edition) : Free forever, MIT (no DB row)
//   Cloud Hobby                     : 10K execs free / mo, $0.002 overage, $200 cap
//   Cloud Team                      : $99/mo, 100K execs included, $0.001 overage
//   Cloud Enterprise                : custom contract, unlimited
//
// Migration 019 flipped any pre-existing tier='pro' rows to 'team'
// so the database speaks the new vocabulary too. The legacy "pro"
// string is no longer written, but it's accepted at read time via
// normalizeTier() so any in-flight Stripe webhook that still carries
// the old label doesn't crash the dispatcher.

const (
	TierHobby = "hobby"
	TierTeam  = "team"

	// TierProduction is the hand-sold tier between Team and
	// Enterprise (Cloud Production, from $1,500/mo). It behaves
	// EXACTLY like Enterprise everywhere in the backend, same caps,
	// same overage exemption, same audit-log access, same premium
	// analysis model. The only real difference is the name the
	// customer sees, which is why it is a distinct tier rather than
	// an alias: a Production customer whose dashboard said "Cloud
	// Enterprise" would reasonably think they had been billed wrong.
	//
	// Consequence for maintainers: anywhere you write
	// `case TierEnterprise:` you almost certainly want
	// `case TierProduction, TierEnterprise:`. The exceptions, if any
	// ever arise, should carry a comment saying why.
	//
	// No migration was needed to add this, projects.tier is a plain
	// TEXT column with no CHECK constraint in either the SQLite or
	// Postgres schema.
	TierProduction = "production"

	TierEnterprise = "enterprise"

	// TierProLegacy is the pre-rewrite name for what is now "team".
	// Accepted at read time only; never written. Lets old data
	// (and pre-deploy Stripe webhook retries) flow without surprise.
	TierProLegacy = "pro"

	// HobbyExecutionLimit is the included monthly quota on Hobby.
	// Executions in [0, HobbyExecutionLimit] are free; executions
	// above this number bill at HobbyOveragePriceUSD each.
	//
	// .F (closes / ): cut from 10000 to 5000 to
	// match the Sentry-free-tier benchmark (5K errors) and create
	// a real volume differentiation vs Team's 100K. Compute cost
	// per execution is cents so this is symbolic more than
	// economic; the tightening is about Hobby↔Team conversion
	// pressure, not COGS.
	HobbyExecutionLimit = 5000
	// HobbyDefaultRetentionDays is the retention window applied at
	// signup AND enforced as the tier cap in tierRetentionCap. Drift
	// guard tools/check-tier-constants.sh asserts this matches the
	// TS lib/tier-constants.ts retentionDays for the hobby tier.
	//
	// .F (closes / ): cut from 15 to 7 days to
	// match PostHog free tier. Real storage cost vector, ~50%
	// savings per Hobby project, and creates real conversion
	// pressure for customers wanting longer history.
	HobbyDefaultRetentionDays = 7
	// TeamDefaultRetentionDays is the retention window applied at
	// upgrade AND enforced as the tier cap in tierRetentionCap.
	TeamDefaultRetentionDays = 90
	// HobbyOveragePriceUSD is the per-execution cost above the
	// Hobby free quota. The cap-enforcement path computes
	// (executions_above_quota * HobbyOveragePriceUSD) against the
	// project's billing_cap_usd; when the cost crosses the cap, the
	// ingest path returns 402 and stops accepting new executions.
	HobbyOveragePriceUSD = 0.002

	// TeamExecutionIncluded is the included monthly quota on Team.
	// Executions past this number bill at TeamOveragePriceUSD each.
	TeamExecutionIncluded = 100000
	// TeamOveragePriceUSD is the per-execution overage cost on Team.
	// Half the Hobby rate (volume customers pay less per unit).
	TeamOveragePriceUSD = 0.001

	// TeamAIAnalysisLimit caps the number of LLM-assisted root-cause
	// analyses a Team-tier ORGANIZATION can request per billing
	// period. The cap is per-organization (tenant_id),
	// NOT per-project, because Team allows unlimited projects under
	// one org and a per-project cap would be trivially bypassed by
	// creating more projects under the same subscription.
	//
	// Each analysis triggers an Anthropic API call billed to
	// the operator's account; without a cap, an org generating
	// thousands of distinct failure groups could push the monthly
	// Anthropic bill into hundreds of dollars.
	//
	// 200 / period is calibrated to cover realistic diagnostic use:
	// a typical Team org with a healthy 1-5% failure rate across
	// 100K monthly executions (summed across all their projects)
	// produces 1K-5K flagged executions, which deduplicate into
	// 50-300 distinct failure groups (most failures recur). 200
	// analyses covers the long-tail comfortably.
	//
	// Cap math at $0.03 per analysis (Haiku 4.5 input + output):
	// 200 * $0.03 = $6 worst case per Team org per month. At
	// $99/mo revenue, that is ~6% of revenue to Anthropic, a
	// healthy COGS ratio for an AI-powered feature.
	//
	// Past the cap, HandleAnalyzeFailureGroup returns the raw
	// failure-group row (failure class, severity, sample executions)
	// without invoking the LLM; the dashboard surfaces an "AI
	// explanation rate limit reached for this organization this
	// period" note instead of the Markdown analysis card.
	TeamAIAnalysisLimit = 200

	// HobbyAIAnalysisLimit caps the number of LLM-assisted root-cause
	// analyses a Hobby project can request per billing period under
	// the pay-per-use model (product decision). Past this
	// number, HandleAnalyzeFailureGroup returns 429 with an upgrade
	// nudge to Cloud Team (200 / period included). Hobby falls under
	// the per-project scope (not per-org) because Hobby tier is
	// single-project, single-admin by design.
	//
	// 25 / period is calibrated as the upper bound of "try the
	// feature occasionally" use without crossing into "running the
	// feature in production." At $0.75 per analysis, 25 caps the
	// monthly add-on at $18.75. A Hobby customer running more than
	// 25 analyses a month is operating Mesedi at production scale
	// and should upgrade to Cloud Team ($99/mo includes 200 plus
	// 20x executions, 13x retention, unlimited projects, audit
	// logs).
	//
	// .F (closes / ): cut from 50 to 25 to halve
	// the Hobby Anthropic-cost ceiling and tighten the free-tier
	// AI budget in line with the other volume cuts.
	HobbyAIAnalysisLimit = 25

	// HobbyAIAnalysisPriceUSD is the per-analysis charge on Hobby
	// tier (product decision). Billed via the existing
	// HobbyBillingScheduler period-end PaymentIntent path: the
	// analysis count since CurrentPeriodStart multiplied by this
	// rate lands in the same off-session PaymentIntent as execution
	// overages, capped by the project's BillingCapUSD just like
	// execution overages are.
	//
	// Margin math (Haiku 4.5 at ~$0.03 LLM cost per analysis):
	//   $0.75 - $0.03 LLM - ~$0.05 amortized Stripe fee
	//   ≈ $0.67 net per analysis (~89% gross margin).
	// Worst-case (200K input token failure group, ~$0.30 LLM cost):
	//   $0.75 - $0.30 - $0.08 ≈ $0.37 net (~50% margin). Healthy.
	//
	// Drift guard tools/check-tier-constants.sh asserts this matches
	// the TS lib/tier-constants.ts hobby.aiAnalysisPriceUSD value.
	HobbyAIAnalysisPriceUSD = 0.75

	// TeamAIAnalysisOveragePriceUSD is the per-analysis charge on
	// Team tier for analyses above the TeamAIAnalysisLimit (200)
	// included in the flat $99/mo (product decision).
	//
	// $0.50 follows the same "Team customers pay less per unit than
	// Hobby" pattern that already governs execution-overage pricing
	// (Hobby $0.002/exec vs Team $0.001/exec, exactly half). At
	// $0.50 Team analyses are 2/3 of Hobby's $0.75 rate.
	//
	// No hard cap by default: BillingCapUSD on Team is customer-
	// configurable just like for execution overage. Customers who
	// want a safety net set their own; everyone else accepts that
	// heavy AI use bills proportionally to value derived. This
	// removes the worst-of-times "your AI analysis stopped working
	// when you needed it most" UX.
	//
	// Margin math:
	//   $0.50 - $0.03 LLM - ~$0.04 amortized Stripe fee
	//   ≈ $0.43 net per overage analysis (~86% gross margin).
	//
	// Drift guard tools/check-tier-constants.sh asserts this matches
	// the TS lib/tier-constants.ts team.aiAnalysisPriceUSD value.
	TeamAIAnalysisOveragePriceUSD = 0.50

	// HobbyBillingFailureCeiling is the number of consecutive
	// failed charge attempts the HobbyBillingScheduler tolerates
	// before auto-detaching the saved payment method. Once a
	// customer's card has declined this many times in a row, the
	// scheduler clears stripe_customer_id (reverting the project to
	// hard-capped "no card on file" state) and emails the customer
	// asking them to attach a new card via the dashboard.
	HobbyBillingFailureCeiling = 5

	// HobbyBillingRetryCadence is the minimum interval between
	// charge attempts on the same project. With this set to 48h,
	// the scheduler tries on day 1, then day 3, day 5, etc., until
	// either the charge succeeds or HobbyBillingFailureCeiling is
	// hit. The daily scheduler tick still fires every 24h, but
	// projects that were attempted within the last 48h are
	// skipped to enforce the every-other-day cadence.
	HobbyBillingRetryCadence = 48 * time.Hour

	// stripeMinChargePaymentIntentCents is Stripe's documented
	// minimum PaymentIntent amount for USD-denominated card charges
	// (https://stripe.com/docs/currencies#minimum-and-maximum-charge-amounts).
	// PaymentIntents below this threshold are rejected by Stripe with
	// error code `amount_too_small`. Card-removal settlement waives
	// pending charges below this floor rather than trapping the
	// customer with an unremovable card. Max per-cycle waiver
	// exposure: $0.49.
	stripeMinChargePaymentIntentCents = int64(50)
)

// normalizeTier maps any legacy tier string to its canonical form.
// Called on every project read so the rest of the codebase only
// ever sees "hobby" | "team" | "enterprise". Defensive: even after
// migration 019 we keep this around so an out-of-band SQL fix that
// re-inserts "pro" doesn't break the dashboard.
func normalizeTier(tier string) string {
	if tier == TierProLegacy {
		return TierTeam
	}
	return tier
}

// billingNotConfigured writes the standard 503 used when an
// endpoint is called before STRIPE_* env vars are set.
func billingNotConfigured(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable,
		"Stripe is not configured on this backend; billing endpoints are disabled")
}

// ── handlers ───────────────────────────────────────────────────

// HandleGetBilling returns the calling project's billing snapshot.
// Auth-required. Always returns 200 with the current tier even if
// Stripe is not configured (Hobby projects don't need Stripe).
func (h *Handlers) HandleGetBilling(w http.ResponseWriter, r *http.Request) {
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

	// Lazy expiration enforcement.
	// 1) If tier_expires_at has passed, the project effectively
	//    reverts to Hobby for response purposes. The DB column still
	//    holds the original tier value for auditing.
	// 2) If granted_executions_expires_at has passed, the bonus
	//    counts as zero for the included-executions math, and the
	//    granted_executions field in the response is zeroed too so
	//    the customer dashboard doesn't show a stale "+N admin
	//    granted" badge.
	now := time.Now().UTC()
	effectiveTier := normalizeTier(p.Tier)
	if p.TierExpiresAt != nil && now.After(*p.TierExpiresAt) {
		effectiveTier = TierHobby
	}
	effectiveGrant := p.GrantedExecutions
	if p.GrantedExecutionsExpiresAt != nil && now.After(*p.GrantedExecutionsExpiresAt) {
		effectiveGrant = 0
	}

	// Effective included executions = base tier allowance + any admin-
	// granted credits (see promo lever). Enterprise has 0 base
	// (treated as unlimited via the bool below) and the grant adds
	// on top of that conceptually; in practice enterprise customers
	// don't go through the grant flow.
	included := tierExecutionLimit(effectiveTier) + effectiveGrant
	if included < 0 {
		// Negative grants larger than the tier base would produce a
		// nonsense effective limit; floor at zero so the dashboard
		// renders "0 of 0" instead of a confusing negative.
		included = 0
	}
	resp := BillingStatusResponse{
		OK:                         true,
		ProjectID:                  p.ProjectID,
		Tier:                       effectiveTier,
		ExecutionsThisPeriod:       p.ExecutionsThisPeriod,
		IncludedExecutions:         included,
		GrantedExecutions:          effectiveGrant,
		GrantedExecutionsExpiresAt: p.GrantedExecutionsExpiresAt,
		TierExpiresAt:              p.TierExpiresAt,
		OveragePricePerExecution:   tierOveragePriceUSD(effectiveTier),
		BillingCapUSD:              p.BillingCapUSD,
		// OverageCostThisPeriodUSD is computed live from the
		// execution count + tier rate; not persisted. computeOverageCostUSD
		// returns 0 when the project is still inside the free quota
		// or when the tier has no overage (Enterprise).
		OverageCostThisPeriodUSD: computeOverageCostUSD(p),
		CurrentPeriodStart:       p.CurrentPeriodStart,
		CurrentPeriodEnd:         p.CurrentPeriodEnd,
		StripeCustomerID:         p.StripeCustomerID,
		StripeSubscriptionID:     p.StripeSubscriptionID,
		CanUpgrade:               effectiveTier == TierHobby && h.Stripe.Configured(),
		CanManage:                p.StripeCustomerID != "" && h.Stripe.Configured(),
		// HasPaymentMethod was previously derived from p.StripeCustomerID
		// != "", which is wrong: the Hobby Setup Intent flow creates the
		// Stripe customer record BEFORE the customer attaches a card. If
		// they bounce out of the hosted Checkout page without confirming,
		// the customer record exists with no payment method, and the
		// dashboard wrongly displayed "Card on file" (Robert
		// flagged this concretely). Source of truth: Stripe's
		// invoice_settings.default_payment_method on the customer; the
		// setup_intent.succeeded webhook sets that, so checking it here
		// agrees with whatever Stripe says.
		HasPaymentMethod: stripeCustomerHasPaymentMethod(h, p.StripeCustomerID),
		EffectiveCapUSD:  effectiveCapUSD(p),
		PlanLimits:       h.planLimitsApply(),
	}
	if !resp.PlanLimits {
		resp.IncludedExecutions = 0
		resp.OveragePricePerExecution = 0
		resp.OverageCostThisPeriodUSD = 0
		resp.EffectiveCapUSD = 0
	}
	writeJSON(w, http.StatusOK, resp)
}

// HandleGetBillingUsage returns daily execution counts for the last
// 30 days, used by the usage chart on /app/billing. Days with zero
// executions are omitted server-side; the dashboard fills gaps
// client-side.
func (h *Handlers) HandleGetBillingUsage(w http.ResponseWriter, r *http.Request) {
	projectID, ok := ProjectIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "no project context")
		return
	}
	until := time.Now().UTC()
	since := until.Add(-30 * 24 * time.Hour)
	days, err := h.Store.GetDailyExecutionCounts(r.Context(), projectID, since, until)
	if err != nil {
		writeError(w, http.StatusInternalServerError,
			"load daily execution counts: "+err.Error())
		return
	}
	if days == nil {
		days = []store.DailyExecutionCount{}
	}
	writeJSON(w, http.StatusOK, UsageResponse{
		OK:    true,
		Days:  days,
		Since: since,
		Until: until,
	})
}

// HandleCreateCheckout creates a Stripe Checkout session for the
// calling project to upgrade Hobby → Pro. Returns the hosted-page
// URL the dashboard will window.location.assign to.
//
// Idempotency: clicking the upgrade button twice creates two
// sessions; that's fine, Stripe expires unused sessions after 24h.
// On the success URL Stripe redirects with ?session_id={CHECKOUT_SESSION_ID}
// so the dashboard can read the current /billing state immediately.
func (h *Handlers) HandleCreateCheckout(w http.ResponseWriter, r *http.Request) {
	if !h.requireRole(w, r, "admin") {
		return
	}
	if !h.Stripe.Configured() {
		billingNotConfigured(w)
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
	if normalizeTier(p.Tier) != TierHobby {
		writeError(w, http.StatusBadRequest,
			"project is already on a paid tier; use /billing/portal to manage")
		return
	}

	h.Stripe.applyKey()
	dashboardBase := h.resolveDashboardBase(r)
	successURL := dashboardBase + "/app/billing?status=success&session_id={CHECKOUT_SESSION_ID}"
	cancelURL := dashboardBase + "/app/billing?status=canceled"

	params := &stripe.CheckoutSessionParams{
		Mode: stripe.String(string(stripe.CheckoutSessionModeSubscription)),
		LineItems: []*stripe.CheckoutSessionLineItemParams{
			{
				Price:    stripe.String(h.Stripe.TeamPriceID),
				Quantity: stripe.Int64(1),
			},
		},
		SuccessURL: stripe.String(successURL),
		CancelURL:  stripe.String(cancelURL),
		// ClientReferenceID lets the webhook handler find our
		// project from the Checkout completion event without needing
		// a Stripe Customer lookup first.
		ClientReferenceID: stripe.String(projectID),
		Metadata: map[string]string{
			"mesedi_project_id": projectID,
		},
	}
	// Prefill email when available so the customer doesn't retype.
	if p.OwnerEmail != "" {
		params.CustomerEmail = stripe.String(p.OwnerEmail)
	}

	session, err := checkoutsession.New(params)
	if err != nil {
		h.Logger.Error("stripe checkout create failed",
			"project_id", projectID, "error", err.Error())
		writeError(w, http.StatusBadGateway,
			"create Stripe Checkout session: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, CheckoutResponse{
		OK:        true,
		URL:       session.URL,
		SessionID: session.ID,
	})
}

// HandleCreatePortal creates a Stripe Customer Portal session for
// the calling project, redirecting them to update payment method,
// view invoices, or cancel. Requires that the project has a Stripe
// customer id already (set after the first successful Checkout).
func (h *Handlers) HandleCreatePortal(w http.ResponseWriter, r *http.Request) {
	if !h.requireRole(w, r, "admin") {
		return
	}
	// The portal can cancel the plan, so it follows the downgrade rule.
	if !h.requireMayWeaken(w, r, "Opening the billing portal, where the plan can be cancelled,") {
		return
	}
	if !h.Stripe.Configured() {
		billingNotConfigured(w)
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
	if p.StripeCustomerID == "" {
		writeError(w, http.StatusBadRequest,
			"project has no Stripe customer yet; upgrade first via /billing/checkout")
		return
	}

	h.Stripe.applyKey()
	returnURL := h.resolveDashboardBase(r) + "/app/billing"
	params := &stripe.BillingPortalSessionParams{
		Customer:  stripe.String(p.StripeCustomerID),
		ReturnURL: stripe.String(returnURL),
	}
	session, err := portalsession.New(params)
	if err != nil {
		h.Logger.Error("stripe portal create failed",
			"project_id", projectID, "error", err.Error())
		writeError(w, http.StatusBadGateway,
			"create Stripe Portal session: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, PortalResponse{
		OK:  true,
		URL: session.URL,
	})
}

// HandleStripeWebhook receives Stripe events. Public (no bearer);
// authenticity is verified via the Stripe-Signature header against
// the configured webhook secret. Returns 200 on every recognized
// event (even when we choose not to act) so Stripe stops retrying.
//
// The handler must read the raw request body for signature
// verification, make sure no upstream middleware consumes it
// before this runs. Today the chain is recover → log → router, and
// none of those touch the body.
func (h *Handlers) HandleStripeWebhook(w http.ResponseWriter, r *http.Request) {
	if !h.Stripe.Configured() {
		// Best to fail quietly with a 503 here rather than 200; we
		// don't want Stripe to record success for events we won't
		// actually process. Stripe will retry while config is missing.
		billingNotConfigured(w)
		return
	}

	// Cap body size to prevent abuse, Stripe events are kilobytes,
	// not megabytes; 1 MB is comfortable headroom.
	const maxBody = 1 << 20
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeError(w, http.StatusBadRequest, "read body: "+err.Error())
		return
	}

	sig := r.Header.Get("Stripe-Signature")
	if sig == "" {
		writeError(w, http.StatusBadRequest, "missing Stripe-Signature header")
		return
	}

	// Try LIVE secret first, then fall back to TEST secret if
	// configured. The two-step path lets a single endpoint URL
	// receive both live and test-mode events from Stripe; live
	// traffic dominates so we pay the second signature check only
	// for the rarer test events. Uses IgnoreAPIVersionMismatch so a
	// newer Stripe API version on the webhook endpoint (e.g. dahlia)
	// doesn't reject events when stripe-go is pinned to an older one
	// (e.g. basil). The fields we read (id, type, data.object) are
	// stable across these versions.
	event, matched, err := constructStripeEvent(body, sig, h.Stripe.WebhookSecret, h.Stripe.WebhookSecretTest)
	if err != nil {
		// Invalid signature is the normal case for misconfigured
		// secrets or replay attempts; return 400 (not 401, which
		// Stripe treats as "endpoint dead").
		h.Logger.Warn("stripe webhook signature verify failed", "error", err.Error())
		writeError(w, http.StatusBadRequest, "signature verification failed")
		return
	}

	logger := h.Logger.With(
		"stripe_event_id", event.ID,
		"stripe_event_type", string(event.Type),
		"secret_matched", matched,
		"stripe_livemode", event.Livemode,
	)
	logger.Info("stripe webhook received")

	// follow-on: swap the package-global stripe.Key to the
	// right secret BEFORE dispatch so per-handler applyKey() calls
	// observe the correct value. defer restores the live key so any
	// concurrent non-webhook code path sees the expected default.
	// See StripeConfig.applyKeyForLivemode for the race-acceptance
	// rationale.
	h.Stripe.applyKeyForLivemode(event.Livemode)
	defer h.Stripe.applyKey()

	if err := h.dispatchStripeEvent(r.Context(), event, logger); err != nil { //nolint:contextcheck
		// Logged at the dispatch site; respond 200 anyway so Stripe
		// doesn't endlessly retry events we can't currently process
		// (e.g., transient DB outage will be re-fired by a future
		// related event; long retry storms aren't useful).
		// Stripe's "Failed delivery" UI surfaces non-2xx, so for now
		// log + 200 is the right trade-off. Re-evaluate if we
		// implement idempotency keys later.
		logger.Error("stripe webhook dispatch failed", "error", err.Error())
	}
	w.WriteHeader(http.StatusOK)
}

// ── Hobby Setup Intent flow ──────────────────────────────────────
//
// Hobby projects don't go through Stripe Checkout (no subscription)
// but they DO need a payment method on file to use any execution
// past the free quota. The Setup Intent flow is how they attach one:
//
//   1. Dashboard POSTs /billing/payment-method/setup
//   2. Backend creates a Stripe customer for the project (if not yet
//      created) and a SetupIntent against that customer.
//   3. Backend returns {client_secret, customer_id} to the dashboard.
//   4. Dashboard renders Stripe Elements with the client_secret and
//      calls stripe.confirmCardSetup(...) on form submit.
//   5. Stripe processes the card. On success it fires the
//      setup_intent.succeeded webhook to our /billing/webhook endpoint.
//   6. Webhook handler sets the resulting payment method as the
//      customer's invoice_settings.default_payment_method so future
//      off-session PaymentIntents charge it automatically. It also
//      bootstraps the project's billing period bounds if NULL
//      (period_start = now, period_end = now + 1 month).
//
// At this point the project has stripe_customer_id != "", capExceeded
// reverts to the normal BillingCapUSD ceiling ($200 default), and the
// hobby billing scheduler will charge any accrued overage at period
// rollover.

type SetupCheckoutResponse struct {
	OK        bool   `json:"ok"`
	URL       string `json:"url"`
	SessionID string `json:"session_id"`
}

// HandleCreateSetupCheckout creates (or reuses) the Stripe customer
// for the calling project and returns a Stripe Checkout session URL
// in setup mode. The dashboard redirects the customer to that URL;
// Stripe hosts the card-entry form on its own domain and redirects
// back to the dashboard's success URL on completion.
//
// Setup-mode Checkout generates a SetupIntent under the hood, so
// the existing handleSetupIntentSucceeded webhook handler picks up
// the resulting payment method and sets it as the customer's
// default invoice payment method (so the hobby billing scheduler
// can charge it off-session at period close).
//
// Why Stripe Checkout instead of Stripe Elements in-app: smaller
// dashboard surface (no @stripe/stripe-js dependency, no CSP
// adjustments for the Stripe iframe), and Stripe owns all the PCI
// scope at the cost of a ~10 second redirect round-trip. For a
// solo-dev ship that trade-off is the right one.
func (h *Handlers) HandleCreateSetupCheckout(w http.ResponseWriter, r *http.Request) {
	if !h.requireRole(w, r, "admin") {
		return
	}
	if !h.Stripe.Configured() {
		billingNotConfigured(w)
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

	h.Stripe.applyKey()

	customerID := p.StripeCustomerID
	if customerID == "" {
		// First card-attach for this project. Create a Stripe customer
		// with the project's owner email so invoices land in the right
		// inbox. The Mesedi project_id goes into metadata so webhook
		// re-resolution back to a project works.
		params := &stripe.CustomerParams{
			Metadata: map[string]string{
				"mesedi_project_id": p.ProjectID,
			},
		}
		if p.OwnerEmail != "" {
			params.Email = stripe.String(p.OwnerEmail)
		}
		if p.Name != "" {
			params.Description = stripe.String("Mesedi project: " + p.Name)
		}
		cust, cErr := customer.New(params)
		if cErr != nil {
			h.Logger.Error("stripe customer create failed",
				"project_id", projectID, "error", cErr.Error())
			writeError(w, http.StatusBadGateway,
				"create Stripe customer: "+cErr.Error())
			return
		}
		customerID = cust.ID
		// Persist the customer id immediately. Even if the Checkout
		// session creation below fails, the next attempt will reuse
		// this customer rather than create a duplicate.
		// tier-cascade-exempt: same-tier persist (only customer_id
		// changes; the tier field is set to its current value).
		if upErr := h.Store.UpdateProjectBilling(
			r.Context(),
			p.ProjectID,
			normalizeTier(p.Tier),
			customerID,
			p.StripeSubscriptionID,
			p.CurrentPeriodStart,
			p.CurrentPeriodEnd,
		); upErr != nil {
			h.Logger.Error("persist stripe customer id failed",
				"project_id", projectID, "error", upErr.Error())
			writeError(w, http.StatusInternalServerError,
				"persist Stripe customer id: "+upErr.Error())
			return
		}
	}

	dashboardBase := h.resolveDashboardBase(r)
	successURL := dashboardBase + "/app/billing?status=card-attached&session_id={CHECKOUT_SESSION_ID}"
	cancelURL := dashboardBase + "/app/billing?status=card-attach-canceled"

	// Mode=setup means Stripe does not collect a payment now;
	// instead it collects the card and generates a SetupIntent that
	// fires setup_intent.succeeded on completion. usage=off_session
	// inside SetupIntentData is the magic flag that lets us charge
	// the saved card later without the customer being present (the
	// hobby billing scheduler runs at period close off-session).
	params := &stripe.CheckoutSessionParams{
		Mode:               stripe.String(string(stripe.CheckoutSessionModeSetup)),
		Customer:           stripe.String(customerID),
		PaymentMethodTypes: stripe.StringSlice([]string{"card"}),
		SuccessURL:         stripe.String(successURL),
		CancelURL:          stripe.String(cancelURL),
		ClientReferenceID:  stripe.String(p.ProjectID),
		Metadata: map[string]string{
			"mesedi_project_id": p.ProjectID,
			"mesedi_flow":       "hobby_card_attach",
		},
		SetupIntentData: &stripe.CheckoutSessionSetupIntentDataParams{
			Metadata: map[string]string{
				"mesedi_project_id": p.ProjectID,
			},
		},
	}

	session, err := checkoutsession.New(params)
	if err != nil {
		h.Logger.Error("stripe setup checkout create failed",
			"project_id", projectID, "error", err.Error())
		writeError(w, http.StatusBadGateway,
			"create Stripe Setup Checkout session: "+err.Error())
		return
	}

	writeJSON(w, http.StatusOK, SetupCheckoutResponse{
		OK:        true,
		URL:       session.URL,
		SessionID: session.ID,
	})
}

// HandleCloseAccount is the danger-zone delete. Cancels any Stripe
// subscription immediately, then hard-deletes the project and every
// dependent row via Store.DeleteProjectCascade. After this returns
// the dashboard's 401-logout handler will catch the next
// request and bounce the user to /login. Admin only. Idempotent at
// the Stripe level (canceling an already-canceled sub is a no-op).
func (h *Handlers) HandleCloseAccount(w http.ResponseWriter, r *http.Request) {
	if !h.requireRole(w, r, "admin") {
		return
	}
	if !h.requireMayWeaken(w, r, "Closing the account") {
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

	// Cancel Stripe subscription immediately if there is one. Failures
	// here are logged but do not block the cascade-delete; the customer
	// can re-cancel from the Stripe dashboard after the fact if needed,
	// and they're already losing access to dashboard either way.
	if p.StripeSubscriptionID != "" && h.Stripe.Configured() {
		h.Stripe.applyKey()
		_, sErr := subscription.Cancel(p.StripeSubscriptionID, nil)
		if sErr != nil {
			h.Logger.Warn("close account: subscription.Cancel failed",
				"project_id", projectID, "sub_id", p.StripeSubscriptionID, "error", sErr.Error())
		}
	}

	// Send the close-account confirmation BEFORE the cascade-delete
	// fires. Once DeleteProjectCascade succeeds, we lose p.OwnerEmail
	// (the project row is gone), and the customer also loses their
	// dashboard auth - so this is the last possible window to email
	// them. Best-effort: log on error but never block the close
	// (email notifications).
	if h.Mailer != nil && h.Mailer.Enabled() && p.OwnerEmail != "" {
		if mailErr := h.Mailer.SendAccountClosed(
			r.Context(),
			mail.AccountClosedInput{
				ToEmail:     p.OwnerEmail,
				ProjectName: p.Name,
				ClosedAt:    time.Now().UTC(),
				// security@, not support@: the body's pointer is
				// specifically about "I did not authorize this closure"
				// forensics, which routes to the security inbox now
				// that migration 031 preserves the audit row past
				// DeleteProjectCascade. General product questions still
				// go to support@; this inbox is for takeover triage.
				SupportEmail: "security@mesedi.ai",
			},
		); mailErr != nil {
			h.Logger.Warn("account closed email send failed",
				"project_id", projectID,
				"to_email", cleanLogText(p.OwnerEmail),
				"error", mailErr.Error())
		}
	}

	// audit log: record account-close BEFORE the cascade fires.
	// Migration 031 decoupled audit_events from projects (dropped the
	// FK, added project_name_snapshot + project_deleted_at columns).
	// We record the close, then snapshot the entire audit history
	// for this project so the rows survive DeleteProjectCascade and
	// stay queryable by admin staff for takeover-forensics (R1) and
	// support-response (R2). Retention: 7 years by default (task
	// ships the cleanup job), GDPR purge supported via task
	// . See store/audit_events.go SnapshotAuditEventsForClosedProject.
	h.recordAuditEvent(r, AuditBillingAccountClose, "project", projectID, map[string]any{
		"tier":               p.Tier,
		"had_subscription":   p.StripeSubscriptionID != "",
		"stripe_customer_id": p.StripeCustomerID,
	})

	// Snapshot the project name + mark every audit row for this
	// project as belonging to a closed project. Best-effort: log
	// on failure but do not block the close. A snapshot failure
	// just means the audit rows go through DeleteProjectCascade
	// without survival metadata; we still want the user's close
	// request honored. After migration 031 lands, the rows survive
	// the cascade because the FK was dropped; the snapshot only
	// fails-soft if the UPDATE itself errors out (e.g. DB transient).
	if snapErr := h.Store.SnapshotAuditEventsForClosedProject(
		r.Context(), projectID, p.Name,
	); snapErr != nil {
		h.Logger.Warn("close account: snapshot audit events failed",
			"project_id", projectID,
			"error", snapErr.Error())
	}

	if err := h.Store.DeleteProjectCascade(r.Context(), projectID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "project not found")
			return
		}
		writeError(w, http.StatusInternalServerError,
			"could not delete the project: "+err.Error())
		return
	}

	h.Logger.Warn("project hard-deleted via close-account flow",
		"project_id", projectID,
		"owner_email", cleanLogText(p.OwnerEmail),
		"tier", p.Tier)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": "Account closed. All project data has been deleted.",
	})
}

// HandleUpdateBillingCap lets the calling project's admin set their
// monthly overage spend cap (projects.billing_cap_usd). PUT body:
// {"cap_usd": <float>}. Validated server-side as a positive number
// less than $10,000 to avoid accidental nukes; 0 is allowed and means
// "use the constants default" (the hobby billing scheduler falls back
// to TIER_CONSTANTS.hobby.defaultCapUSD when the project field is
// zero). Returns the new value so the dashboard can update its state
// without a follow-up GET.
func (h *Handlers) HandleUpdateBillingCap(w http.ResponseWriter, r *http.Request) {
	if !h.requireRole(w, r, "admin") {
		return
	}
	projectID, ok := ProjectIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "no project context")
		return
	}
	var body struct {
		CapUSD float64 `json:"cap_usd"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if body.CapUSD < 0 {
		writeError(w, http.StatusBadRequest, "cap_usd must be >= 0")
		return
	}
	const maxCap = 10000.0
	if body.CapUSD > maxCap {
		writeError(w, http.StatusBadRequest,
			"cap_usd above $10,000 must be configured by support; this is a sanity guard, not a hard limit")
		return
	}
	// A lower cap stops recording runs sooner once reached, so it
	// weakens monitoring (weakening_changes.go).
	current, err := h.Store.GetProject(r.Context(), projectID)
	if err != nil {
		h.Logger.Error("read project for billing cap failed", "project_id", projectID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not read the current spending cap")
		return
	}
	if billingCapStopsSooner(current.BillingCapUSD, body.CapUSD) &&
		!h.requireMayWeaken(w, r, "Lowering the spending cap") {
		return
	}
	if err := h.Store.UpdateProjectBillingCap(r.Context(), projectID, body.CapUSD); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "project not found")
			return
		}
		writeError(w, http.StatusInternalServerError,
			"could not change the billing cap: "+err.Error())
		return
	}
	// audit log: capturing both new value and the project ID
	// gives a customer the row they need to attribute a sudden cap
	// change back to a specific admin login.
	h.recordAuditEvent(r, AuditBillingCapUpdate, "billing_cap", projectID, map[string]any{
		"cap_usd": body.CapUSD,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"cap_usd": body.CapUSD,
	})
}
