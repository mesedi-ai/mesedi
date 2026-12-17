package mail

// The input structs each Send method takes, kept apart from mailer.go
// so each file stays under the 1000-line size limit.

import (
	"time"
)

// MagicLinkInput carries everything the magic-link template renders.
// SignInURL is the full https URL the recipient clicks; the dashboard
// server's /api/auth/magic-link/verify route handles the token. We
// pass the full URL rather than the raw token so the template stays
// composable -- the email layer never assembles the URL itself.
type MagicLinkInput struct {
	ToEmail   string
	SignInURL string
	ExpiresAt time.Time
}

// HobbyBillingNotificationKind enumerates the three email kinds the
// HobbyBillingScheduler emits.
type HobbyBillingNotificationKind string

const (
	HobbyBillingNotificationChargeFailed HobbyBillingNotificationKind = "charge_failed"
	HobbyBillingNotificationCardDetached HobbyBillingNotificationKind = "card_detached"
	HobbyBillingNotificationReceipt      HobbyBillingNotificationKind = "receipt"
)

// HobbyBillingNotificationInput is the typed payload the scheduler
// passes to SendHobbyBillingNotification. Kind discriminates which
// template the mailer renders.
type HobbyBillingNotificationInput struct {
	Kind            HobbyBillingNotificationKind
	ToEmail         string
	ProjectName     string
	DashboardURL    string
	AmountUSD       float64 // populated for charge_failed and receipt
	FailureCount    int     // populated for charge_failed
	FailureCeiling  int     // populated for charge_failed and card_detached
	PaymentIntentID string  // populated for receipt
	// IncludedExecutions is the Hobby free-quota size injected by the
	// scheduler from the api.HobbyExecutionLimit constant. Passed
	// via the input rather than imported here so the mail package
	// does not create a circular dependency with the api package.
	// Used in the card_detached template body. Defaults to 10000 if
	// the caller passes zero (defensive).
	IncludedExecutions int
}

// OrgInviteInput is everything the team-invite email template needs
// . Sent when an admin clicks 'Invite' on /app/team. AcceptURL
// carries the invite token and lands the invitee on the public
// accept page.
type OrgInviteInput struct {
	ToEmail      string
	OrgName      string
	InviterEmail string
	Role         string
	AcceptURL    string
	ExpiresAt    time.Time
}

// BudgetCeilingBreachInput is everything the tenant-budget-ceiling
// breach email needs. Sent the first time a tenant's
// month-to-date burn crosses its configured ceiling. One send per
// breach per calendar month.
type BudgetCeilingBreachInput struct {
	ToEmail      string
	BurnUSD      float64
	CeilingUSD   float64
	BreachAction string // "warn" | "halt"
	ProjectCount int
	DashboardURL string
}

// SuspensionWarningInput is everything the suspension-warning
// template needs. Sent 24h after an abuse signal is detected; the
// recipient has 24h more before auto-suspension fires.
type SuspensionWarningInput struct {
	ToEmail      string
	ProjectName  string
	SignalKind   string
	DetectedAt   time.Time
	DashboardURL string
}

// DowngradeScheduledInput carries everything the downgrade-scheduled
// confirmation email template renders. Sent immediately when
// the customer clicks Downgrade in the danger zone; the cancellation
// itself fires at PeriodEnd.
type DowngradeScheduledInput struct {
	ToEmail      string
	ProjectName  string
	PeriodEnd    time.Time // when Cloud Team coverage ends
	DashboardURL string
	// ImmediateFlip is true on the corrupted-state code path where the
	// DB tier flipped to Hobby instantly because no Stripe
	// subscription existed. The template tells the customer the
	// downgrade is already effective in that case.
	ImmediateFlip bool
}

// TierSettingsClampedInput carries everything the post-downgrade
// settings-clamp email template renders. Fired ONCE per tier flip
// per setting that had to be reduced (retention today; more settings
// as the tier-cap surface grows). The template is short and
// action-oriented: it tells the customer what changed, why, and
// gives them the upgrade path back if they want the old value.
type TierSettingsClampedInput struct {
	ToEmail     string
	ProjectName string
	// Setting is a customer-readable label (e.g. "retention",
	// "custom-pattern count"). Avoids exposing the underlying
	// column name.
	Setting string
	// OldValue and NewValue are pre-formatted strings ("90 days" or
	// "indefinite", not raw integers). The cascade layer formats
	// them to keep unit-handling out of the mail template.
	OldValue string
	NewValue string
	// NewTier is the tier the project landed on (customer-readable
	// slug: "hobby" | "team" | "enterprise"). Used to phrase
	// "your project is now on Cloud <NewTier>".
	NewTier      string
	DashboardURL string
}

// AccountClosedInput carries everything the account-closed
// confirmation email template renders. Sent after
// DeleteProjectCascade succeeds; this is the last touch with the
// recipient because their dashboard credentials are gone.
type AccountClosedInput struct {
	ToEmail     string
	ProjectName string
	ClosedAt    time.Time
	// SupportEmail is the address customers can reply to if they
	// closed by mistake (we cannot undo the cascade but we can help
	// them re-create the project with their data).
	SupportEmail string
}

// WelcomeInput is everything the welcome template needs.
type WelcomeInput struct {
	ToEmail      string // recipient
	ProjectName  string // human-readable project name from signup
	APIKeyPrefix string // e.g. "mesedi_sk_abc123..." prefix only
	DashboardURL string // e.g. https://app.mesedi.ai
	DocsURL      string // e.g. https://app.mesedi.ai/docs/quickstart
	// VerifyURL is populated for raw-email signups, the
	// one-click link the recipient must click before the dashboard
	// unlocks. Empty string means "skip the verify block" (e.g. SSO
	// signups inherit a verified email from the IdP and don't need it).
	VerifyURL string
}
