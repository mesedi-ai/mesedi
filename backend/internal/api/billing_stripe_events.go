package api

// Handlers for the individual Stripe webhook events, kept apart from
// billing.go so each file stays under the 1000-line size limit.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/stripe/stripe-go/v82"
	stripecharge "github.com/stripe/stripe-go/v82/charge"
	"github.com/stripe/stripe-go/v82/customer"
	"github.com/stripe/stripe-go/v82/invoiceitem"
	"github.com/stripe/stripe-go/v82/subscription"

	"mesedi/backend/internal/store"
)

// dispatchStripeEvent routes one verified Stripe event to its
// per-type handler. Unknown event types are logged at info and
// silently acknowledged. The context passed in is the request
// context; per-handler database calls use context.Background()
// because Stripe should not see request cancellation as "event
// failed", the response status is what controls Stripe's retry
// behavior, not whether the side effects finished.
func (h *Handlers) dispatchStripeEvent(
	ctx context.Context,
	event stripe.Event,
	logger *slog.Logger,
) error {
	_ = ctx // reserved for future per-event tracing; see comment above
	switch event.Type {
	case "checkout.session.completed":
		return h.handleCheckoutCompleted(event)
	case "customer.subscription.created", "customer.subscription.updated":
		// Stripe fires `created` when the Checkout flow finalizes a new
		// subscription and `updated` on subsequent changes (renewal,
		// cancel-at-period-end, plan switch). Both events carry the
		// same stripe.Subscription payload shape, so the same handler
		// works for both, and listening on `created` is critical
		// because the Checkout session itself doesn't carry the period
		// bounds, so without this case the dashboard would show
		// "current period syncing…" until the next renewal.
		return h.handleSubscriptionUpdated(event)
	case "customer.subscription.deleted":
		return h.handleSubscriptionDeleted(event)
	case "invoice.upcoming":
		// invoice.upcoming fires ~1 hour before Stripe finalizes the
		// next subscription invoice (configurable in Dashboard, default
		// 1 hour). This is our window to push overage as an InvoiceItem
		// attached to that upcoming invoice so the customer gets billed
		// for executions above the included quota at period close.
		return h.handleInvoiceUpcoming(event, logger)
	case "invoice.paid":
		return h.handleInvoicePaid(event)
	case "invoice.payment_failed":
		// Stripe could not collect on a finalized invoice (card
		// declined, expired, insufficient funds, etc.). Lands a
		// billing_events row so /admin/billing-events surfaces the
		// dunning case without polling Stripe.
		return h.handleInvoicePaymentFailed(event, logger)
	case "charge.dispute.created":
		// A customer initiated a chargeback through their card
		// issuer; potential fraud signal. Lands a billing_events
		// row so /admin/billing-events surfaces the dispute.
		return h.handleChargeDisputeCreated(event, logger)
	case "setup_intent.succeeded":
		// Hobby card-attach flow: customer finished Stripe Elements
		// confirmCardSetup; save the resulting payment method as the
		// customer's default so the hobby billing scheduler can charge
		// it off-session at period close.
		return h.handleSetupIntentSucceeded(event, logger)
	default:
		logger.Info("stripe event ignored (not handled)")
		return nil
	}
}

// handleCheckoutCompleted upgrades the project to Pro and records
// the Stripe customer + subscription identifiers. The
// ClientReferenceID we set on session creation gives us the project_id
// without an extra Stripe round-trip.
func (h *Handlers) handleCheckoutCompleted(event stripe.Event) error {
	var session stripe.CheckoutSession
	if err := json.Unmarshal(event.Data.Raw, &session); err != nil {
		return fmt.Errorf("unmarshal checkout.session: %w", err)
	}
	projectID := strings.TrimSpace(session.ClientReferenceID)
	if projectID == "" {
		// Fall back to metadata if ClientReferenceID is empty.
		if session.Metadata != nil {
			projectID = strings.TrimSpace(session.Metadata["mesedi_project_id"])
		}
	}
	if projectID == "" {
		return fmt.Errorf("checkout.session.completed missing project_id")
	}
	customerID := ""
	if session.Customer != nil {
		customerID = session.Customer.ID
	}
	// CRITICAL (Robert): the SAME checkout.session.completed event
	// fires for both Team-tier subscription Checkout AND Hobby-tier
	// setup-mode Checkout (the card-attach flow). The previous code
	// unconditionally set TierTeam, which silently upgraded any Hobby
	// customer who attached a card to Team without ever opening a
	// subscription. Distinguishing on session.Mode is the only reliable
	// signal: "subscription" is a real upgrade, "setup" is just
	// collecting a card.
	if session.Mode == stripe.CheckoutSessionModeSetup {
		// Hobby card-attach. The Stripe customer id is already
		// persisted by HandleCreateSetupCheckout; the
		// setup_intent.succeeded webhook will save the resulting
		// payment method and bootstrap period bounds. Nothing to do
		// here.
		return nil
	}
	subscriptionID := ""
	if session.Subscription != nil {
		subscriptionID = session.Subscription.ID
	}
	// Period bounds may not be on the Checkout session itself; the
	// subsequent customer.subscription.updated event will fill them
	// in. For now, set to nil, the dashboard handles missing bounds
	// gracefully.
	fromTier := ""
	if p, gerr := h.Store.GetProject(context.Background(), projectID); gerr == nil && p != nil {
		fromTier = p.Tier
	}
	if err := h.Store.UpdateProjectBilling(
		context.Background(),
		projectID, TierTeam, customerID, subscriptionID, nil, nil,
	); err != nil {
		return err
	}
	// Tier-clamp wave: Checkout completion is an upgrade (Hobby→Team). The
	// cascade no-ops on upgrades but we call it anyway for symmetry
	// with the other tier-flip sites and CI-guard coverage. Actor is
	// AuditActorBillingSystem: Checkout succeeded, no customer email
	// on the request context.
	if cerr := h.applyTierChangeCascade(
		context.Background(), projectID, AuditActorBillingSystem, fromTier, TierTeam,
	); cerr != nil {
		h.Logger.Warn("checkout-session: tier-change cascade failed",
			"project_id", projectID,
			"error", cerr.Error())
	}
	return nil
}

// handleSubscriptionUpdated refreshes period bounds and (if the
// subscription was canceled at period end) records the downgrade
// signal. Actual downgrade happens on customer.subscription.deleted.
func (h *Handlers) handleSubscriptionUpdated(event stripe.Event) error {
	var sub stripe.Subscription
	if err := json.Unmarshal(event.Data.Raw, &sub); err != nil {
		return fmt.Errorf("unmarshal subscription: %w", err)
	}
	if sub.Customer == nil {
		return fmt.Errorf("subscription.updated missing customer")
	}
	p, err := h.Store.GetProjectByStripeCustomerID(context.Background(), sub.Customer.ID)
	if err != nil {
		return fmt.Errorf("lookup project by customer %s: %w", sub.Customer.ID, err)
	}
	periodStart, periodEnd := subscriptionPeriodBounds(&sub)
	fromTier := normalizeTier(p.Tier)
	tier := fromTier
	if sub.Status == stripe.SubscriptionStatusActive ||
		sub.Status == stripe.SubscriptionStatusTrialing {
		tier = TierTeam
	}
	if err := h.Store.UpdateProjectBilling(
		context.Background(),
		p.ProjectID, tier, sub.Customer.ID, sub.ID, periodStart, periodEnd,
	); err != nil {
		return err
	}
	// Tier-clamp wave: settings that now exceed the new tier's
	// caps. In practice this path only upgrades (Hobby→Team when a
	// subscription goes Active or Trialing), so the cascade is a
	// no-op on the current code path. Called anyway for symmetry with
	// the other tier-change sites and to satisfy the CI drift guard
	// in tools/check-tier-constants.sh, future refactors that make
	// this path capable of a downgrade will inherit the clamp for
	// free. Actor is the project owner: subscription events are
	// customer-initiated.
	if cerr := h.applyTierChangeCascade(
		context.Background(), p.ProjectID, p.OwnerEmail, fromTier, tier,
	); cerr != nil {
		h.Logger.Warn("subscription-updated: tier-change cascade failed",
			"project_id", p.ProjectID,
			"error", cerr.Error())
	}
	return nil
}

// handleSubscriptionDeleted downgrades the project back to Hobby
// when the Stripe subscription is canceled (either at period end or
// immediately).
func (h *Handlers) handleSubscriptionDeleted(event stripe.Event) error {
	var sub stripe.Subscription
	if err := json.Unmarshal(event.Data.Raw, &sub); err != nil {
		return fmt.Errorf("unmarshal subscription: %w", err)
	}
	if sub.Customer == nil {
		return fmt.Errorf("subscription.deleted missing customer")
	}
	p, err := h.Store.GetProjectByStripeCustomerID(context.Background(), sub.Customer.ID)
	if err != nil {
		return fmt.Errorf("lookup project by customer %s: %w", sub.Customer.ID, err)
	}
	// Keep the customer id so the user can re-subscribe later
	// without re-collecting card data; clear the subscription id and
	// period bounds. Tier returns to Hobby.
	fromTier := normalizeTier(p.Tier)
	if err := h.Store.UpdateProjectBilling(
		context.Background(),
		p.ProjectID, TierHobby, sub.Customer.ID, "", nil, nil,
	); err != nil {
		return err
	}
	// Tier-clamp wave: clamp settings that now exceed Hobby's caps.
	// This is the canonical downgrade path: a Team-tier project that
	// cancels its subscription lands here, its retention_days=90 gets
	// clamped to 7, an audit row lands, and the customer gets an email
	// heads-up before the nightly scheduler prunes their old data.
	// Actor is the project owner: subscription-deleted is customer-
	// initiated (they clicked Cancel in Stripe or from /app/billing).
	if cerr := h.applyTierChangeCascade(
		context.Background(), p.ProjectID, p.OwnerEmail, fromTier, TierHobby,
	); cerr != nil {
		h.Logger.Warn("subscription-deleted: tier-change cascade failed",
			"project_id", p.ProjectID,
			"error", cerr.Error())
	}
	return nil
}

// handleInvoicePaid resets the per-period execution counter when a
// new invoice is paid (i.e., a new billing period begins). Idempotent:
// if Stripe re-delivers the same event the counter resets to zero
// again on the (already-active) new period.
func (h *Handlers) handleInvoicePaid(event stripe.Event) error {
	var invoice stripe.Invoice
	if err := json.Unmarshal(event.Data.Raw, &invoice); err != nil {
		return fmt.Errorf("unmarshal invoice: %w", err)
	}
	if invoice.Customer == nil {
		// Not all invoices have a customer (one-off payments etc.);
		// for a subscription product we expect one. Log and move on.
		return nil
	}
	p, err := h.Store.GetProjectByStripeCustomerID(context.Background(), invoice.Customer.ID)
	if err != nil {
		return fmt.Errorf("lookup project by customer %s: %w", invoice.Customer.ID, err)
	}
	periodStart, periodEnd := invoicePeriodBounds(&invoice)
	if periodStart == nil || periodEnd == nil {
		// Invoice without period bounds, nothing to roll over.
		return nil
	}
	return h.Store.ResetExecutionsThisPeriod(
		context.Background(),
		p.ProjectID, *periodStart, *periodEnd,
	)
}

// handleInvoicePaymentFailed lands a billing_events row when Stripe
// fails to collect on a finalized invoice. The customer-facing failure
// modes are usually card expired, lost, blocked, or insufficient
// funds; functionally it's a dunning signal that ops needs to nudge
// the customer to update payment method before service is interrupted
// .
//
// We do NOT auto-downgrade or auto-suspend on this event. Stripe's
// own Smart Retries scheduler keeps trying the card on its dunning
// cadence; the customer.subscription.deleted webhook is what
// eventually downgrades them if the dunning sequence fails. This
// handler only records the signal so admin can act sooner if they
// want (e.g., reach out personally to a Team customer).
//
// Idempotency: the Stripe event_id is the natural primary key on
// billing_events, so a Stripe redelivery becomes a no-op INSERT.
func (h *Handlers) handleInvoicePaymentFailed(event stripe.Event, logger *slog.Logger) error {
	var invoice stripe.Invoice
	if err := json.Unmarshal(event.Data.Raw, &invoice); err != nil {
		return fmt.Errorf("unmarshal invoice.payment_failed: %w", err)
	}
	if invoice.Customer == nil {
		// Non-subscription invoice without a customer; nothing to
		// attribute. Log and drop, matching handleInvoicePaid.
		logger.Info("invoice.payment_failed: invoice has no customer; dropping")
		return nil
	}
	customerID := invoice.Customer.ID
	p, err := h.Store.GetProjectByStripeCustomerID(context.Background(), customerID)
	if err != nil {
		// Customer present but no Mesedi project resolves. Could
		// happen if a project was hard-deleted (GDPR purge) while
		// the invoice was in flight. Log and drop rather than fail
		// the webhook, which would put Stripe into redelivery loop.
		logger.Warn("invoice.payment_failed: cannot resolve project",
			"customer_id", customerID, "error", err.Error())
		return nil
	}

	// Build the detail JSON. Fields are chosen so the admin page
	// can render a useful summary without re-fetching from Stripe.
	detail := map[string]any{
		"invoice_id":        invoice.ID,
		"attempt_count":     invoice.AttemptCount,
		"amount_due":        invoice.AmountDue,
		"amount_remaining":  invoice.AmountRemaining,
		"hosted_invoice":    invoice.HostedInvoiceURL,
		"invoice_pdf":       invoice.InvoicePDF,
		"billing_reason":    string(invoice.BillingReason),
		"collection_method": string(invoice.CollectionMethod),
	}
	if invoice.NextPaymentAttempt != 0 {
		detail["next_payment_attempt"] = invoice.NextPaymentAttempt
	}
	detailJSON, err := json.Marshal(detail)
	if err != nil {
		return fmt.Errorf("marshal payment_failed detail: %w", err)
	}

	be := &store.BillingEvent{
		EventID:          event.ID,
		ProjectID:        p.ProjectID,
		StripeCustomerID: customerID,
		Kind:             store.BillingEventKindStripePaymentFailed,
		Severity:         store.BillingEventSeverityMedium,
		StripeObjectID:   invoice.ID,
		AmountCents:      invoice.AmountDue,
		Currency:         strings.ToLower(string(invoice.Currency)),
		DetailJSON:       string(detailJSON),
		ReceivedAt:       time.Now().UTC(),
	}
	if err := h.Store.CreateBillingEvent(context.Background(), be); err != nil {
		return fmt.Errorf("create billing event (payment_failed): %w", err)
	}
	logger.Info("invoice.payment_failed: billing event recorded",
		"project_id", p.ProjectID,
		"invoice_id", invoice.ID,
		"attempt_count", invoice.AttemptCount)
	return nil
}

// handleChargeDisputeCreated lands a billing_events row when a
// customer initiates a chargeback through their card issuer. Often a
// fraud signal (stolen-card-used-on-Mesedi pattern), so this is
// marked HIGH severity by default; the dispute reason refines that
// .
//
// The Stripe Dispute object on the webhook contains the charge as a
// string ID only; we fetch the Charge once to resolve the customer.
// One additional Stripe round-trip per dispute is fine for the
// volumes we expect, disputes are rare events.
//
// We do NOT take automated remediation here (no auto-suspend, no
// auto-refund). Disputes need human review: the operator on the
// admin/billing-events page can decide whether to (a) accept and
// refund, (b) submit evidence, or (c) flag the customer for closer
// monitoring.
func (h *Handlers) handleChargeDisputeCreated(event stripe.Event, logger *slog.Logger) error {
	var dispute stripe.Dispute
	if err := json.Unmarshal(event.Data.Raw, &dispute); err != nil {
		return fmt.Errorf("unmarshal charge.dispute.created: %w", err)
	}
	if dispute.Charge == nil || dispute.Charge.ID == "" {
		// Dispute without an associated charge is malformed; Stripe
		// shouldn't emit this. Log and drop.
		logger.Warn("charge.dispute.created: dispute has no charge; dropping",
			"dispute_id", dispute.ID)
		return nil
	}

	// Resolve customer via the underlying charge. The webhook does
	// not expand the charge's customer for us, so we fetch.
	ch, err := stripecharge.Get(dispute.Charge.ID, nil)
	if err != nil {
		// Stripe-side failure to fetch the charge. Return the error
		// so Stripe redelivers the webhook; this is a transient
		// integration problem, not a malformed event.
		return fmt.Errorf("fetch charge %s for dispute %s: %w",
			dispute.Charge.ID, dispute.ID, err)
	}
	if ch.Customer == nil || ch.Customer.ID == "" {
		// Charge without a customer (one-off Payment Intent paid by
		// a guest card, etc.). Nothing to attribute to a Mesedi
		// project. Log and drop.
		logger.Warn("charge.dispute.created: charge has no customer; dropping",
			"dispute_id", dispute.ID, "charge_id", dispute.Charge.ID)
		return nil
	}
	customerID := ch.Customer.ID
	p, err := h.Store.GetProjectByStripeCustomerID(context.Background(), customerID)
	if err != nil {
		logger.Warn("charge.dispute.created: cannot resolve project",
			"customer_id", customerID,
			"dispute_id", dispute.ID,
			"error", err.Error())
		return nil
	}

	// Severity: HIGH for fraud-flavored reasons (likely stolen-card
	// use of Mesedi), MEDIUM for everything else (genuine dispute
	// over service, subscription confusion, etc.).
	severity := store.BillingEventSeverityMedium
	switch dispute.Reason {
	case stripe.DisputeReasonFraudulent, stripe.DisputeReasonUnrecognized:
		severity = store.BillingEventSeverityHigh
	}

	detail := map[string]any{
		"dispute_id":     dispute.ID,
		"charge_id":      dispute.Charge.ID,
		"reason":         string(dispute.Reason),
		"status":         string(dispute.Status),
		"amount":         dispute.Amount,
		"currency":       string(dispute.Currency),
		"is_refundable":  dispute.IsChargeRefundable,
		"network_reason": dispute.NetworkReasonCode,
	}
	if dispute.EvidenceDetails != nil {
		detail["evidence_due_by"] = dispute.EvidenceDetails.DueBy
		detail["has_evidence"] = dispute.EvidenceDetails.HasEvidence
		detail["submission_count"] = dispute.EvidenceDetails.SubmissionCount
	}
	detailJSON, err := json.Marshal(detail)
	if err != nil {
		return fmt.Errorf("marshal dispute detail: %w", err)
	}

	be := &store.BillingEvent{
		EventID:          event.ID,
		ProjectID:        p.ProjectID,
		StripeCustomerID: customerID,
		Kind:             store.BillingEventKindStripeDispute,
		Severity:         severity,
		StripeObjectID:   dispute.ID,
		AmountCents:      dispute.Amount,
		Currency:         strings.ToLower(string(dispute.Currency)),
		DetailJSON:       string(detailJSON),
		ReceivedAt:       time.Now().UTC(),
	}
	if err := h.Store.CreateBillingEvent(context.Background(), be); err != nil {
		return fmt.Errorf("create billing event (dispute): %w", err)
	}
	logger.Warn("charge.dispute.created: billing event recorded",
		"project_id", p.ProjectID,
		"dispute_id", dispute.ID,
		"reason", string(dispute.Reason),
		"severity", severity)
	return nil
}

// handleInvoiceUpcoming pushes the project's accumulated overage onto
// the upcoming invoice as a Stripe InvoiceItem. Called when Stripe
// emits invoice.upcoming, which by default fires ~1 hour before the
// next subscription invoice finalizes (configurable per webhook
// endpoint in the Stripe Dashboard).
//
// Only Team-tier projects act here. Hobby has no Stripe subscription
// so it never emits invoice.upcoming; Hobby overage is collected by a
// separate scheduler that charges the saved payment method directly.
// Enterprise has a contract-driven rate ($0/exec at this layer) so
// computeOverageCostUSD returns 0 and we short-circuit.
//
// Idempotency: the Stripe event ID is used as the request idempotency
// key on invoiceitem.New, so a Stripe-side re-delivery of the same
// event produces the same InvoiceItem (Stripe dedupes server-side)
// rather than double-charging the customer.
//
// Cap respect: if the project has a billing_cap_usd set, the pushed
// amount is min(computed_cost, cap). This mirrors the ingest-path cap
// behavior so the customer never sees a charge larger than they
// agreed to.
//
// Rounding: per-execution rate is $0.001 (sub-cent). We compute the
// total in dollars then round to the nearest cent. Sub-cent residue
// is discarded; over a full period this is at most $0.005 of
// rounding loss in the customer's favor, which is the right
// direction.
func (h *Handlers) handleInvoiceUpcoming(event stripe.Event, logger *slog.Logger) error {
	var invoice stripe.Invoice
	if err := json.Unmarshal(event.Data.Raw, &invoice); err != nil {
		return fmt.Errorf("unmarshal invoice.upcoming: %w", err)
	}
	if invoice.Customer == nil {
		// Not a customer-attached invoice; nothing to bill.
		return nil
	}
	customerID := invoice.Customer.ID
	p, err := h.Store.GetProjectByStripeCustomerID(context.Background(), customerID)
	if err != nil {
		return fmt.Errorf("lookup project by customer %s: %w", customerID, err)
	}
	// Only Team-tier customers go through this path. Hobby has no
	// Stripe subscription (so no invoice.upcoming ever fires for them).
	// Enterprise is contract-driven; computeOverageCostUSD returns 0
	// for them which would already short-circuit below, but bail
	// explicitly so the log is clearer.
	tier := normalizeTier(p.Tier)
	if tier != TierTeam {
		logger.Info("invoice.upcoming ignored: non-Team tier",
			"project_id", p.ProjectID, "tier", tier)
		return nil
	}

	execCost := computeOverageCostUSD(p)

	// : Compute AI analysis overage cost alongside execution
	// overage. Above the TeamAIAnalysisLimit (200), each analysis
	// bills at TeamAIAnalysisOveragePriceUSD ($0.50). Pushed as a
	// separate InvoiceItem so the customer's Stripe invoice shows
	// the breakdown cleanly.
	analysisCost, analysisOverageCount := h.computeTeamAIAnalysisOverageCostUSD(
		context.Background(), p, logger,
	)

	if execCost <= 0 && analysisCost <= 0 {
		// Inside the included quota on both axes; nothing to bill.
		logger.Info("invoice.upcoming: no overage to bill",
			"project_id", p.ProjectID,
			"executions_this_period", p.ExecutionsThisPeriod,
			"ai_analyses_overage", analysisOverageCount)
		return nil
	}

	// Respect the billing cap. A cap of zero means uncapped (no
	// adjustment). Most Team customers run uncapped; this branch
	// matters only for customers who opted into a self-imposed
	// ceiling via the dashboard (follow-up).
	//
	// Cap is enforced across the combined exec + analysis spend so
	// $200 cap means $200 max regardless of which axis drove it.
	// Apply to execCost first (existing behavior), then give
	// analysisCost whatever headroom is left.
	if p.BillingCapUSD > 0 {
		if execCost > p.BillingCapUSD {
			execCost = p.BillingCapUSD
		}
		remainingCap := p.BillingCapUSD - execCost
		if remainingCap < 0 {
			remainingCap = 0
		}
		if analysisCost > remainingCap {
			analysisCost = remainingCap
		}
	}

	included := tierExecutionLimit(tier) + p.GrantedExecutions
	if included < 0 {
		included = 0
	}
	overUnits := p.ExecutionsThisPeriod - included
	if overUnits < 0 {
		overUnits = 0
	}

	h.Stripe.applyKey()

	// Push the execution-overage InvoiceItem when applicable.
	// math.Round to handle the standard float-to-int boundary; at
	// our sub-cent rate the residue is negligible.
	if execCents := int64(math.Round(execCost * 100)); execCents > 0 {
		desc := fmt.Sprintf(
			"Mesedi Team overage: %d executions x $%.3f",
			overUnits, TeamOveragePriceUSD,
		)
		params := &stripe.InvoiceItemParams{
			Customer:    stripe.String(customerID),
			Amount:      stripe.Int64(execCents),
			Currency:    stripe.String(string(stripe.CurrencyUSD)),
			Description: stripe.String(desc),
			Metadata: map[string]string{
				"mesedi_project_id":      p.ProjectID,
				"mesedi_stripe_event_id": event.ID,
				"mesedi_overage_units":   fmt.Sprintf("%d", overUnits),
				"mesedi_tier":            tier,
				"mesedi_overage_kind":    "executions",
			},
		}
		// Idempotency key = Stripe event ID + kind. If Stripe
		// re-delivers this exact event, the duplicate
		// invoiceitem.New call returns the already-created item
		// rather than creating a second one. Adding "-exec" lets
		// the analysis-overage InvoiceItem below use its own
		// idempotency key without colliding.
		params.IdempotencyKey = stripe.String(event.ID + "-exec")
		ii, err := invoiceitem.New(params)
		if err != nil {
			return fmt.Errorf("create execution overage invoice item: %w", err)
		}
		logger.Info("invoice.upcoming: execution overage pushed",
			"project_id", p.ProjectID,
			"overage_units", overUnits,
			"amount_cents", execCents,
			"invoice_item_id", ii.ID,
		)
	}

	// Push the AI-analysis-overage InvoiceItem when applicable.
	if analysisCents := int64(math.Round(analysisCost * 100)); analysisCents > 0 {
		desc := fmt.Sprintf(
			"Mesedi Team AI root-cause overage: %d analyses x $%.2f",
			analysisOverageCount, TeamAIAnalysisOveragePriceUSD,
		)
		params := &stripe.InvoiceItemParams{
			Customer:    stripe.String(customerID),
			Amount:      stripe.Int64(analysisCents),
			Currency:    stripe.String(string(stripe.CurrencyUSD)),
			Description: stripe.String(desc),
			Metadata: map[string]string{
				"mesedi_project_id":      p.ProjectID,
				"mesedi_stripe_event_id": event.ID,
				"mesedi_overage_units":   fmt.Sprintf("%d", analysisOverageCount),
				"mesedi_tier":            tier,
				"mesedi_overage_kind":    "ai_analyses",
			},
		}
		params.IdempotencyKey = stripe.String(event.ID + "-ai")
		ii, err := invoiceitem.New(params)
		if err != nil {
			return fmt.Errorf("create ai analysis overage invoice item: %w", err)
		}
		logger.Info("invoice.upcoming: AI analysis overage pushed",
			"project_id", p.ProjectID,
			"overage_units", analysisOverageCount,
			"amount_cents", analysisCents,
			"invoice_item_id", ii.ID,
		)
	}

	return nil
}

// handleSetupIntentSucceeded fires when the dashboard's Stripe
// Elements confirmCardSetup call succeeds. The webhook payload
// carries the attached payment_method ID; we save it as the
// customer's default invoice payment method so the hobby billing
// scheduler can charge it off-session at period close.
//
// Also bootstraps the project's billing period bounds for Hobby
// projects whose period_start/end are NULL. We do this at first
// card-attach (not at signup) because before a card is on file
// there's no need to track a period boundary (overage is hard-
// capped at zero so there's nothing to bill).
func (h *Handlers) handleSetupIntentSucceeded(event stripe.Event, logger *slog.Logger) error {
	var si stripe.SetupIntent
	if err := json.Unmarshal(event.Data.Raw, &si); err != nil {
		return fmt.Errorf("unmarshal setup_intent: %w", err)
	}
	if si.Customer == nil || si.Customer.ID == "" {
		// No customer attached to the SetupIntent. Shouldn't happen
		// (we always create them against a customer) but bail
		// cleanly rather than panic.
		return nil
	}
	if si.PaymentMethod == nil || si.PaymentMethod.ID == "" {
		// No payment method on the succeeded intent. Also shouldn't
		// happen for our flow.
		return nil
	}

	customerID := si.Customer.ID
	pmID := si.PaymentMethod.ID

	// Set the new payment method as the customer's default for
	// future invoices.
	h.Stripe.applyKey()
	custParams := &stripe.CustomerParams{
		InvoiceSettings: &stripe.CustomerInvoiceSettingsParams{
			DefaultPaymentMethod: stripe.String(pmID),
		},
	}
	if _, err := customer.Update(customerID, custParams); err != nil {
		return fmt.Errorf("set default payment method on customer %s: %w", customerID, err)
	}

	// Bootstrap period bounds for Hobby on first card-attach.
	p, err := h.Store.GetProjectByStripeCustomerID(context.Background(), customerID)
	if err != nil {
		return fmt.Errorf("lookup project by customer %s: %w", customerID, err)
	}
	if normalizeTier(p.Tier) == TierHobby &&
		(p.CurrentPeriodStart == nil || p.CurrentPeriodEnd == nil) {
		now := time.Now().UTC()
		end := now.AddDate(0, 1, 0)
		if err := h.Store.ResetExecutionsThisPeriod(
			context.Background(),
			p.ProjectID, now, end,
		); err != nil {
			return fmt.Errorf("bootstrap period bounds for %s: %w", p.ProjectID, err)
		}
		logger.Info("hobby period bounds bootstrapped on card-attach",
			"project_id", p.ProjectID,
			"period_start", now,
			"period_end", end,
		)
	}

	// : Flip card_on_file = TRUE so the cap-check and AI
	// analysis paths know there's a card to bill. Covers first
	// attach AND re-attach after a prior customer-initiated removal.
	if err := h.Store.MarkCardAttached(context.Background(), p.ProjectID); err != nil {
		// Best-effort: log but don't fail the webhook. The card IS
		// attached at Stripe; worst case the cap-check stays in
		// "no card" mode briefly and a later GET /billing reconciles.
		logger.Warn("setup_intent.succeeded: mark card attached failed",
			"project_id", p.ProjectID, "error", err.Error())
	}
	// step C / PL3, card add is the security-parity counterpart
	// to billing.payment_method_removed. Webhook handlers have no
	// caller request context (Stripe-to-server), so we use the
	// no-request variant and populate ActorEmail from the project's
	// OwnerEmail. setup_intent webhooks can be redelivered by Stripe
	// on retry, which would produce duplicate audit rows; v2
	// idempotency hardening will dedupe by stripe_setup_intent_id.
	h.recordAuditEventForProject(
		context.Background(),
		p.ProjectID,
		p.OwnerEmail,
		AuditBillingPaymentMethodAdd,
		"payment_method",
		customerID,
		map[string]any{
			"tier":                   p.Tier,
			"stripe_setup_intent_id": si.ID,
			"stripe_payment_method":  pmID,
		},
	)

	// : For Team, if the subscription was scheduled to cancel
	// at period end because of a prior card removal, unschedule it.
	// The customer changed their mind and re-added a card, keep
	// them on Team seamlessly. Best-effort; subscription stays in
	// cancel_at_period_end on failure but the customer has a card
	// now so the next renewal will at least charge successfully.
	if normalizeTier(p.Tier) == TierTeam && p.StripeSubscriptionID != "" {
		cancelAtPeriodEnd := false
		if _, sErr := subscription.Update(
			p.StripeSubscriptionID,
			&stripe.SubscriptionParams{CancelAtPeriodEnd: &cancelAtPeriodEnd},
		); sErr != nil {
			logger.Warn("setup_intent.succeeded: clear cancel_at_period_end failed",
				"project_id", p.ProjectID,
				"sub_id", p.StripeSubscriptionID,
				"error", sErr.Error())
		} else {
			logger.Info("setup_intent.succeeded: team re-add cleared cancel_at_period_end",
				"project_id", p.ProjectID,
				"sub_id", p.StripeSubscriptionID)
		}
	}

	logger.Info("setup_intent.succeeded: default payment method set",
		"project_id", p.ProjectID,
		"customer_id", customerID,
		"payment_method_id", pmID,
	)
	return nil
}

// ── small helpers ───────────────────────────────────────────────

// subscriptionPeriodBounds extracts current_period_start and
// current_period_end from a Stripe subscription as time.Time
// pointers. Returns (nil, nil) if either is zero (Stripe represents
// "unset" as 0 unix timestamp).
func subscriptionPeriodBounds(sub *stripe.Subscription) (*time.Time, *time.Time) {
	if sub == nil {
		return nil, nil
	}
	var startPtr, endPtr *time.Time
	// In v82 the period fields live on each subscription item.
	if len(sub.Items.Data) > 0 {
		item := sub.Items.Data[0]
		if item.CurrentPeriodStart > 0 {
			t := time.Unix(item.CurrentPeriodStart, 0).UTC()
			startPtr = &t
		}
		if item.CurrentPeriodEnd > 0 {
			t := time.Unix(item.CurrentPeriodEnd, 0).UTC()
			endPtr = &t
		}
	}
	return startPtr, endPtr
}

// invoicePeriodBounds extracts the most-likely line-item period
// from an Invoice. Stripe invoices carry per-line period bounds;
// for a simple one-product subscription the first line item is the
// subscription line and its period is the billing period we want.
func invoicePeriodBounds(inv *stripe.Invoice) (*time.Time, *time.Time) {
	if inv == nil || inv.Lines == nil || len(inv.Lines.Data) == 0 {
		return nil, nil
	}
	line := inv.Lines.Data[0]
	if line.Period == nil {
		return nil, nil
	}
	var startPtr, endPtr *time.Time
	if line.Period.Start > 0 {
		t := time.Unix(line.Period.Start, 0).UTC()
		startPtr = &t
	}
	if line.Period.End > 0 {
		t := time.Unix(line.Period.End, 0).UTC()
		endPtr = &t
	}
	return startPtr, endPtr
}
