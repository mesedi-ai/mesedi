package api

// Stripe configuration, event verification and a direct Stripe lookup,
// kept apart from billing.go so each file stays under the 1000-line
// size limit.

import (
	"github.com/stripe/stripe-go/v82"
	"github.com/stripe/stripe-go/v82/customer"
	"github.com/stripe/stripe-go/v82/webhook"
)

// ── config ─────────────────────────────────────────────────────

// StripeConfig is the minimum set of Stripe identifiers and shared
// secrets the billing handlers need at runtime. Constructed from
// environment variables in main; passed into api.New so handler
// methods can access it via h.Stripe.
//
// SecretKey: the LIVE secret API key. Begins with "sk_live_" (or
// "sk_test_" in pure-dev deployments without a live key yet). Set via
// MESEDI_STRIPE_SECRET_KEY. Used for every Stripe call on live-mode
// events and for the customer-facing endpoints (portal, etc.).
//
// SecretKeyTest (follow-on): optional test-mode secret API key
// (`sk_test_...`). When set together with WebhookSecretTest, the
// webhook handler swaps the global stripe.Key to this value for the
// duration of a test-mode event dispatch so callbacks like
// `charge.Get(...)` can read test-mode objects. When unset, test-mode
// events still pass signature validation but Stripe callbacks 401
// (live keys cannot query test objects). Set via
// MESEDI_STRIPE_SECRET_KEY_TEST.
//
// WebhookSecret: the signing secret for the configured LIVE webhook
// endpoint. Begins with "whsec_". Set via MESEDI_STRIPE_WEBHOOK_SECRET.
//
// WebhookSecretTest: optional second signing secret for a
// test-mode Stripe webhook endpoint. When set, the webhook handler
// tries the live secret first and falls back to this one on signature
// failure, so a single endpoint URL can receive both live and
// test-mode events. Lets us exercise charge.dispute.created and
// invoice.payment_failed (added by `adf09be`) from the Stripe test
// dashboard without ever firing real disputes or payment failures.
// Empty / unset = behavior identical to the single-secret
// path. Set via MESEDI_STRIPE_WEBHOOK_SECRET_TEST.
//
// TeamPriceID: the Stripe Price ID for the $99/mo Team plan. Begins
// with "price_". Set via MESEDI_STRIPE_TEAM_PRICE_ID; the legacy
// MESEDI_STRIPE_PRO_PRICE_ID is still honored at startup as a
// fallback so an in-flight deploy doesn't lose billing on the env
// rename.
//
// If any of the three is empty the billing endpoints respond with
// 503; this lets the backend run in local-dev without Stripe configured.
type StripeConfig struct {
	SecretKey         string
	SecretKeyTest     string
	WebhookSecret     string
	WebhookSecretTest string
	TeamPriceID       string
}

// Configured returns true iff all three required Stripe values are
// present. When false, billing endpoints return 503 with a clear
// message instead of crashing on missing config. WebhookSecretTest is
// not part of the required set, it stays optional so the live-only
// deployment path is unchanged.
func (c StripeConfig) Configured() bool {
	return c.SecretKey != "" && c.WebhookSecret != "" && c.TeamPriceID != ""
}

// constructStripeEvent validates a Stripe webhook signature against
// the live secret first and falls back to the test secret if
// configured. Returns the parsed event, a short label
// describing which secret matched (`"live"` or `"test"`) for logging,
// and any final error. When the test secret is unset, behavior is
// identical to the single-secret path.
//
// Both arms set IgnoreAPIVersionMismatch so a Stripe API version
// drift between the webhook endpoint and our pinned stripe-go does
// not reject events on fields we know are stable.
func constructStripeEvent(body []byte, sig string, liveSecret, testSecret string) (stripe.Event, string, error) {
	opts := webhook.ConstructEventOptions{IgnoreAPIVersionMismatch: true}

	event, err := webhook.ConstructEventWithOptions(body, sig, liveSecret, opts)
	if err == nil {
		return event, "live", nil
	}
	if testSecret == "" {
		return event, "", err
	}
	event, terr := webhook.ConstructEventWithOptions(body, sig, testSecret, opts)
	if terr == nil {
		return event, "test", nil
	}
	// Both failed; surface the LIVE error as canonical so existing log
	// scraping tooling sees the same message shape it did .
	return event, "", err
}

// applyKey sets the package-global stripe.Key once per request from
// the configured LIVE SecretKey. The Stripe Go SDK uses a global for
// the default backend; setting it on each call is cheap and safe (no
// hidden mutation across goroutines beyond the assignment itself,
// which is a same-value write after the first call). Use
// applyKeyForLivemode below when the call is dispatched from a
// webhook so test-mode events get the test-mode key.
func (c StripeConfig) applyKey() {
	stripe.Key = c.SecretKey
}

// applyKeyForLivemode sets stripe.Key to the right secret based on
// the event's livemode (follow-on). When livemode=true, uses
// SecretKey (live). When livemode=false AND SecretKeyTest is set,
// uses the test key so callbacks like charge.Get can read test-mode
// objects. When livemode=false but SecretKeyTest is empty, falls back
// to SecretKey, those callbacks will 401, but signature validation
// already succeeded so the receive log line is still useful.
//
// Race note: stripe.Key is a package global; concurrent live + test
// webhook deliveries can race here. At our webhook volume (single-
// digit per minute) this is acceptable. Worst-case outcome of a race
// is one Stripe callback uses the wrong key and gets 401, which the
// existing error paths log gracefully. A proper fix (per-call
// backend) is filed as a post-launch task.
func (c StripeConfig) applyKeyForLivemode(livemode bool) {
	if !livemode && c.SecretKeyTest != "" {
		stripe.Key = c.SecretKeyTest
		return
	}
	stripe.Key = c.SecretKey
}

// stripeCustomerHasPaymentMethod live-queries Stripe for the
// customer's invoice_settings.default_payment_method. Returns false
// for empty customer id, unconfigured Stripe, or any API error (we
// fail closed so a Stripe outage doesn't accidentally show "Card on
// file" when the truth is unknown). The Stripe call adds ~50-150ms
// to GET /billing in the worst case; the page is not on a hot path.
func stripeCustomerHasPaymentMethod(h *Handlers, customerID string) bool {
	if customerID == "" || !h.Stripe.Configured() {
		return false
	}
	h.Stripe.applyKey()
	cust, err := customer.Get(customerID, nil)
	if err != nil || cust == nil {
		h.Logger.Warn("stripe customer fetch for has_payment_method failed",
			"customer_id", customerID,
			"error", func() string {
				if err != nil {
					return err.Error()
				}
				return "nil customer"
			}())
		return false
	}
	if cust.InvoiceSettings != nil &&
		cust.InvoiceSettings.DefaultPaymentMethod != nil &&
		cust.InvoiceSettings.DefaultPaymentMethod.ID != "" {
		return true
	}
	return false
}
