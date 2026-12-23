// Package mail sends transactional email via Resend.
//
// The Mailer interface decouples the signup handler from the
// concrete provider; a server without RESEND_API_KEY configured uses
// NoopMailer, which sends nothing and writes each email to the log.
//
// Welcome email is the only template that ships in this
// slice. Day-1 and day-3 nudges land later once a scheduled-job
// mechanism is in place.
package mail

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// formatThousands renders an integer with comma separators
// (10000 -> "10,000"). Used in email templates that need to render
// numbers in customer-readable form without depending on a heavy
// i18n library.
func formatThousands(n int) string {
	if n < 0 {
		return "-" + formatThousands(-n)
	}
	if n < 1000 {
		return fmt.Sprintf("%d", n)
	}
	return formatThousands(n/1000) + "," + fmt.Sprintf("%03d", n%1000)
}

// Mailer is the narrow interface signup and other handlers depend on.
// Implementations: ResendMailer (production) and NoopMailer (dev/test).
type Mailer interface {
	SendWelcome(ctx context.Context, in WelcomeInput) error
	SendSuspensionWarning(ctx context.Context, in SuspensionWarningInput) error
	SendBudgetCeilingBreach(ctx context.Context, in BudgetCeilingBreachInput) error
	SendOrgInvite(ctx context.Context, in OrgInviteInput) error
	SendHobbyBillingNotification(ctx context.Context, in HobbyBillingNotificationInput) error
	// customer-initiated lifecycle confirmations. Both fire from
	// the danger-zone flow on /app/settings. SendDowngradeScheduled
	// confirms that Cloud Team will cancel at the current period end;
	// SendAccountClosed confirms the project has been hard-deleted.
	SendDowngradeScheduled(ctx context.Context, in DowngradeScheduledInput) error
	SendAccountClosed(ctx context.Context, in AccountClosedInput) error
	// SendTierSettingsClamped ships the post-downgrade notification
	// telling the customer that one of their per-project settings
	// (currently: retention) was reduced to fit the new tier's cap.
	// Fires from applyTierChangeCascade after the clamp is persisted.
	// See internal/api/tier_change_cascade.go for the trigger site.
	SendTierSettingsClamped(ctx context.Context, in TierSettingsClampedInput) error
	// SendMagicLink ships the one-time sign-in link (commit 2).
	// The body contains a single tappable URL and a short explanation
	// of the 15-minute expiry window; no marketing, no images.
	SendMagicLink(ctx context.Context, in MagicLinkInput) error
	Enabled() bool
}

// NoopMailer is the mailer of a server with no mail service (no
// RESEND_API_KEY). It sends nothing and writes each email it would have
// sent to the server's own log at Info instead, so the person running
// the server can pass it on. The emails that carry a one-time code or
// link (the welcome email with its confirm link, the sign-in link and
// the team invite) are logged whole, link included; the rest are
// logged by kind and their main facts.
//
// Anyone who can read that log can use a link in it: a sign-in link
// signs them in as the person it was meant for. An operator whose log
// is read by others, or shipped to an outside service, sets
// MESEDI_LOG_UNSENT_MAIL=0 (KeepOutOfLog). The log then says only that
// an email of a given kind was not sent: no link, no code, no text and
// no address.
type NoopMailer struct {
	Logger *slog.Logger
	// KeepOutOfLog leaves every unsent email's contents out of the log.
	// False, the default, logs each email as described above.
	KeepOutOfLog bool
}

// unsentMessage labels every email a NoopMailer logs.
const unsentMessage = "mail not sent: this server has no mail service (RESEND_API_KEY is not set); the email it would have sent follows"

// unsentMessageKindOnly labels an unsent email whose contents are kept
// out of the log.
const unsentMessageKindOnly = "mail not sent: this server has no mail service (RESEND_API_KEY is not set), and " +
	logUnsentMailEnv + "=0 keeps the email itself out of this log"

// logUnsentMailEnv is the operator setting that decides whether unsent
// emails are written to the log. On unless set to 0.
const logUnsentMailEnv = "MESEDI_LOG_UNSENT_MAIL"

// LogUnsentMailEnv names that setting for main.go and the docs.
func LogUnsentMailEnv() string { return logUnsentMailEnv }

// ParseLogUnsentMail reads the operator's value: empty, 1 or true
// writes unsent emails to the log, as before the setting existed; 0 or
// false keeps them out. Anything else is an error, so a typing mistake
// is reported instead of guessed at.
func ParseLogUnsentMail(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "1", "true":
		return true, nil
	case "0", "false":
		return false, nil
	}
	return true, fmt.Errorf("%s must be 1 or 0, got %q", logUnsentMailEnv, raw)
}

// logUnsent writes one unsent email to the log. attrs are the facts
// that email carries, after its kind and recipient. With KeepOutOfLog
// only the kind is written.
func (m NoopMailer) logUnsent(kind, to string, attrs ...any) { // any: slog's key and value pairs
	if m.Logger == nil {
		return
	}
	if m.KeepOutOfLog {
		m.Logger.Info(unsentMessageKindOnly, "kind", kind)
		return
	}
	m.Logger.Info(unsentMessage, append([]any{"kind", kind, "to", logAddress(to)}, attrs...)...) // any: slog's key and value pairs
}

func (m NoopMailer) SendWelcome(ctx context.Context, in WelcomeInput) error {
	m.logUnsent("welcome", in.ToEmail,
		"subject", "Welcome to Mesedi",
		"confirm_link", in.VerifyURL,
		"text", welcomeText(in),
	)
	return nil
}

func (m NoopMailer) SendSuspensionWarning(ctx context.Context, in SuspensionWarningInput) error {
	m.logUnsent("suspension warning", in.ToEmail,
		"project", in.ProjectName,
		"signal_kind", in.SignalKind,
	)
	return nil
}

func (m NoopMailer) SendBudgetCeilingBreach(ctx context.Context, in BudgetCeilingBreachInput) error {
	m.logUnsent("budget ceiling breach", in.ToEmail,
		"burn_usd", in.BurnUSD,
		"ceiling_usd", in.CeilingUSD,
	)
	return nil
}

func (m NoopMailer) SendOrgInvite(ctx context.Context, in OrgInviteInput) error {
	subject, text := orgInviteText(in)
	m.logUnsent("team invite", in.ToEmail,
		"subject", subject,
		"accept_link", in.AcceptURL,
		"text", text,
	)
	return nil
}

func (m NoopMailer) SendHobbyBillingNotification(ctx context.Context, in HobbyBillingNotificationInput) error {
	m.logUnsent("billing notification", in.ToEmail,
		"billing_kind", string(in.Kind),
		"project", in.ProjectName,
		"amount_usd", in.AmountUSD,
	)
	return nil
}

func (m NoopMailer) SendDowngradeScheduled(ctx context.Context, in DowngradeScheduledInput) error {
	m.logUnsent("downgrade scheduled", in.ToEmail,
		"project", in.ProjectName,
		"period_end", in.PeriodEnd,
		"immediate_flip", in.ImmediateFlip,
	)
	return nil
}

func (m NoopMailer) SendTierSettingsClamped(ctx context.Context, in TierSettingsClampedInput) error {
	m.logUnsent("plan settings reduced", in.ToEmail,
		"project", in.ProjectName,
		"setting", in.Setting,
		"old_value", in.OldValue,
		"new_value", in.NewValue,
		"new_tier", in.NewTier,
	)
	return nil
}

func (m NoopMailer) SendAccountClosed(ctx context.Context, in AccountClosedInput) error {
	m.logUnsent("account closed", in.ToEmail,
		"project", in.ProjectName,
		"closed_at", in.ClosedAt,
	)
	return nil
}

func (m NoopMailer) SendMagicLink(ctx context.Context, in MagicLinkInput) error {
	subject, text := magicLinkText(in)
	m.logUnsent("sign-in link", in.ToEmail,
		"subject", subject,
		"sign_in_link", in.SignInURL,
		"expires_at", in.ExpiresAt,
		"text", text,
	)
	return nil
}

// Enabled reports whether this mailer delivers email. Always false;
// callers use it to skip work only a delivered email needs.
func (m NoopMailer) Enabled() bool { return false }

// ResendMailer posts transactional sends to Resend's HTTP API. No
// SDK dependency: Resend's surface is small enough that a single
// JSON POST suffices.
type ResendMailer struct {
	APIKey     string
	From       string // e.g. "Mesedi <hello@mesedi.ai>"
	HTTPClient *http.Client
	Logger     *slog.Logger
}

// NewResendMailer is the constructor. Pass an empty APIKey to get
// an explicit panic at startup instead of mysterious 401s later.
func NewResendMailer(apiKey, from string, logger *slog.Logger) *ResendMailer {
	if apiKey == "" {
		panic("mail: NewResendMailer called with empty apiKey")
	}
	return &ResendMailer{
		APIKey: apiKey,
		From:   from,
		HTTPClient: &http.Client{
			Timeout: 10 * time.Second,
		},
		Logger: logger,
	}
}

type resendRequest struct {
	From    string   `json:"from"`
	To      []string `json:"to"`
	Subject string   `json:"subject"`
	HTML    string   `json:"html"`
	Text    string   `json:"text"`
}

type resendResponse struct {
	ID string `json:"id"`
}

// SendWelcome renders and ships the welcome email.
func (m *ResendMailer) SendWelcome(ctx context.Context, in WelcomeInput) error {
	subject := "Welcome to Mesedi"
	html := welcomeHTML(in)
	text := welcomeText(in)

	body, err := json.Marshal(resendRequest{
		From:    m.From,
		To:      []string{in.ToEmail},
		Subject: subject,
		HTML:    html,
		Text:    text,
	})
	if err != nil {
		return fmt.Errorf("mail: marshal welcome: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST",
		"https://api.resend.com/emails", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("mail: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+m.APIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := m.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("mail: post to resend: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("mail: resend returned %d: %s", resp.StatusCode, string(respBody))
	}

	var parsed resendResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		// Send succeeded but we couldn't parse the id, not a fatal
		// error from the caller's perspective.
		if m.Logger != nil {
			m.Logger.Warn("mail: welcome sent but resend response parse failed",
				"error", err.Error())
		}
		return nil
	}

	if m.Logger != nil {
		m.Logger.Info("mail: welcome sent",
			"to", logAddress(in.ToEmail),
			"resend_id", parsed.ID,
		)
	}
	return nil
}

// SendSuspensionWarning renders and ships the abuse-signal warning
// email. Body explains the signal that fired, the 24h grace window
// before auto-suspension, and how to reach support to dispute.
func (m *ResendMailer) SendSuspensionWarning(ctx context.Context, in SuspensionWarningInput) error {
	subject := "Mesedi: action required on your project"

	body, err := json.Marshal(resendRequest{
		From:    m.From,
		To:      []string{in.ToEmail},
		Subject: subject,
		HTML:    suspensionWarningHTML(in),
		Text:    suspensionWarningText(in),
	})
	if err != nil {
		return fmt.Errorf("mail: marshal suspension warning: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST",
		"https://api.resend.com/emails", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("mail: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+m.APIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := m.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("mail: post to resend: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("mail: resend returned %d: %s", resp.StatusCode, string(respBody))
	}

	if m.Logger != nil {
		m.Logger.Info("mail: suspension warning sent",
			"to", logAddress(in.ToEmail),
			"signal_kind", in.SignalKind,
		)
	}
	return nil
}

// SendBudgetCeilingBreach renders and ships the tenant budget-ceiling
// breach email. Sent the first time a tenant's MTD burn
// crosses the configured ceiling.
func (m *ResendMailer) SendBudgetCeilingBreach(ctx context.Context, in BudgetCeilingBreachInput) error {
	subject := fmt.Sprintf("Mesedi budget ceiling breached: $%.2f / $%.2f",
		in.BurnUSD, in.CeilingUSD)

	textBody := fmt.Sprintf(
		"Your Mesedi tenant just crossed its monthly budget ceiling.\n\n"+
			"Month-to-date burn: $%.2f\n"+
			"Configured ceiling: $%.2f\n"+
			"Action taken:       %s\n"+
			"Projects in tenant: %d\n\n"+
			"View the rollup: %s/app/org\n",
		in.BurnUSD, in.CeilingUSD, in.BreachAction, in.ProjectCount,
		in.DashboardURL,
	)
	htmlBody := fmt.Sprintf(
		"<p>Your Mesedi tenant just crossed its monthly budget ceiling.</p>"+
			"<ul>"+
			"<li><strong>Month-to-date burn:</strong> $%.2f</li>"+
			"<li><strong>Configured ceiling:</strong> $%.2f</li>"+
			"<li><strong>Action taken:</strong> %s</li>"+
			"<li><strong>Projects in tenant:</strong> %d</li>"+
			"</ul>"+
			"<p><a href=\"%s/app/org\">View the rollup</a></p>",
		in.BurnUSD, in.CeilingUSD, in.BreachAction, in.ProjectCount,
		in.DashboardURL,
	)

	body, err := json.Marshal(resendRequest{
		From:    m.From,
		To:      []string{in.ToEmail},
		Subject: subject,
		HTML:    htmlBody,
		Text:    textBody,
	})
	if err != nil {
		return fmt.Errorf("mail: marshal budget ceiling breach: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST",
		"https://api.resend.com/emails", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("mail: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+m.APIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := m.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("mail: post to resend: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("mail: resend returned %d: %s", resp.StatusCode, string(respBody))
	}

	if m.Logger != nil {
		m.Logger.Info("mail: budget ceiling breach sent",
			"to", logAddress(in.ToEmail),
			"burn_usd", in.BurnUSD,
			"ceiling_usd", in.CeilingUSD,
		)
	}
	return nil
}

// orgInviteText is the subject and plain text of the team-invite email.
func orgInviteText(in OrgInviteInput) (subject, text string) {
	subject = fmt.Sprintf("%s invited you to %s on Mesedi",
		in.InviterEmail, in.OrgName)
	text = fmt.Sprintf(
		"%s has invited you to join the %s organization on Mesedi as a %s.\n\n"+
			"Accept the invite: %s\n\n"+
			"This invite expires on %s. If you weren't expecting this, you can ignore the message.\n",
		in.InviterEmail, in.OrgName, in.Role,
		in.AcceptURL,
		in.ExpiresAt.Format("Jan 2, 2006"),
	)
	return subject, text
}

// SendOrgInvite renders and ships the team-invite email. The
// invitee receives a link to the accept page carrying the token.
func (m *ResendMailer) SendOrgInvite(ctx context.Context, in OrgInviteInput) error {
	subject, textBody := orgInviteText(in)
	htmlBody := fmt.Sprintf(
		"<p><strong>%s</strong> has invited you to join the <strong>%s</strong> "+
			"organization on Mesedi as a <strong>%s</strong>.</p>"+
			"<p><a href=\"%s\">Accept the invite</a></p>"+
			"<p>This invite expires on %s. If you weren't expecting this, you can ignore the message.</p>",
		in.InviterEmail, in.OrgName, in.Role,
		in.AcceptURL,
		in.ExpiresAt.Format("Jan 2, 2006"),
	)

	body, err := json.Marshal(resendRequest{
		From:    m.From,
		To:      []string{in.ToEmail},
		Subject: subject,
		HTML:    htmlBody,
		Text:    textBody,
	})
	if err != nil {
		return fmt.Errorf("mail: marshal org invite: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST",
		"https://api.resend.com/emails", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("mail: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+m.APIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := m.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("mail: post to resend: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("mail: resend returned %d: %s", resp.StatusCode, string(respBody))
	}

	if m.Logger != nil {
		m.Logger.Info("mail: org invite sent",
			"to", logAddress(in.ToEmail),
			"org", in.OrgName,
			"role", in.Role,
		)
	}
	return nil
}

// Enabled reports whether this ResendMailer will actually send.
// Always true on a non-nil ResendMailer; the NoopMailer counterpart
// returns false.
func (m *ResendMailer) Enabled() bool { return m != nil && m.APIKey != "" }

// SendHobbyBillingNotification renders one of three templates
// (charge_failed, card_detached, receipt) and sends via Resend.
func (m *ResendMailer) SendHobbyBillingNotification(
	ctx context.Context, in HobbyBillingNotificationInput,
) error {
	var subject, htmlBody, textBody string
	dashboardURL := in.DashboardURL
	if dashboardURL == "" {
		dashboardURL = "https://app.mesedi.ai"
	}

	switch in.Kind {
	case HobbyBillingNotificationChargeFailed:
		subject = fmt.Sprintf("Mesedi: your Hobby card was declined (attempt %d of %d)",
			in.FailureCount, in.FailureCeiling)
		textBody = fmt.Sprintf(
			"Your Mesedi Hobby overage charge of $%.2f did not go through.\n\n"+
				"We will try again in about 48 hours. After %d consecutive failed attempts, "+
				"we will remove the saved card from your project and you will need to attach a new one from %s/app/billing to keep using Mesedi above the free quota.\n\n"+
				"If your card has changed, please update it at: %s/app/billing\n\n"+
				"Project: %s\nAttempt: %d of %d\n",
			in.AmountUSD, in.FailureCeiling, dashboardURL, dashboardURL,
			in.ProjectName, in.FailureCount, in.FailureCeiling,
		)
		htmlBody = fmt.Sprintf(
			"<p>Your Mesedi Hobby overage charge of <strong>$%.2f</strong> did not go through.</p>"+
				"<p>We will try again in about 48 hours. After %d consecutive failed attempts, "+
				"we will remove the saved card from your project and you will need to attach a new one from "+
				"<a href=\"%s/app/billing\">%s/app/billing</a> to keep using Mesedi above the free quota.</p>"+
				"<p>Project: <strong>%s</strong><br/>Attempt: %d of %d</p>",
			in.AmountUSD, in.FailureCeiling, dashboardURL, dashboardURL,
			in.ProjectName, in.FailureCount, in.FailureCeiling,
		)
	case HobbyBillingNotificationCardDetached:
		subject = "Mesedi: your saved card has been removed"
		// Defensive default: a caller that forgot to populate
		// IncludedExecutions still gets a sensible value rather than
		// "free Hobby quota (0 executions per month)".
		includedExecs := in.IncludedExecutions
		if includedExecs <= 0 {
			includedExecs = 10000
		}
		textBody = fmt.Sprintf(
			"After %d consecutive failed charge attempts, we have removed the saved card from your Mesedi project.\n\n"+
				"Your project will continue to work at the free Hobby quota (%s executions per month). "+
				"To use Mesedi above the free quota again, please attach a new card from %s/app/billing.\n\n"+
				"Project: %s\nURL: %s/app/billing\n",
			in.FailureCeiling, formatThousands(includedExecs), dashboardURL, in.ProjectName, dashboardURL,
		)
		htmlBody = fmt.Sprintf(
			"<p>After %d consecutive failed charge attempts, we have removed the saved card from your Mesedi project.</p>"+
				"<p>Your project will continue to work at the free Hobby quota (%s executions per month). "+
				"To use Mesedi above the free quota again, please attach a new card from "+
				"<a href=\"%s/app/billing\">%s/app/billing</a>.</p>"+
				"<p>Project: <strong>%s</strong></p>",
			in.FailureCeiling, formatThousands(includedExecs), dashboardURL, dashboardURL, in.ProjectName,
		)
	case HobbyBillingNotificationReceipt:
		subject = "Mesedi: Hobby overage charged"
		textBody = fmt.Sprintf(
			"Your Mesedi Hobby overage of $%.2f has been charged successfully.\n\n"+
				"A new billing period has started. The next charge (if any) will fire after the new period closes.\n\n"+
				"Project: %s\nPayment reference: %s\n",
			in.AmountUSD, in.ProjectName, in.PaymentIntentID,
		)
		htmlBody = fmt.Sprintf(
			"<p>Your Mesedi Hobby overage of <strong>$%.2f</strong> has been charged successfully.</p>"+
				"<p>A new billing period has started. The next charge (if any) will fire after the new period closes.</p>"+
				"<p>Project: <strong>%s</strong><br/>Payment reference: <code>%s</code></p>",
			in.AmountUSD, in.ProjectName, in.PaymentIntentID,
		)
	default:
		return fmt.Errorf("mail: unknown HobbyBillingNotificationKind %q", in.Kind)
	}

	body, err := json.Marshal(resendRequest{
		From:    m.From,
		To:      []string{in.ToEmail},
		Subject: subject,
		HTML:    htmlBody,
		Text:    textBody,
	})
	if err != nil {
		return fmt.Errorf("mail: marshal hobby billing notification: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST",
		"https://api.resend.com/emails", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("mail: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+m.APIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := m.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("mail: post to resend: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("mail: resend returned %d: %s", resp.StatusCode, string(respBody))
	}

	if m.Logger != nil {
		m.Logger.Info("mail: hobby billing notification sent",
			"to", logAddress(in.ToEmail),
			"kind", string(in.Kind),
			"project", in.ProjectName,
		)
	}
	return nil
}

// SendDowngradeScheduled emails the customer that their Cloud Team
// downgrade has been recorded (danger-zone flow on /app/settings).
// Two phrasings depending on ImmediateFlip: in the normal Path-A
// flow the cancellation lands at PeriodEnd; in the corrupted-state
// Path B (DB tier=Team but no Stripe subscription) the flip happens
// instantly because there's nothing to cancel.
func (m *ResendMailer) SendDowngradeScheduled(ctx context.Context, in DowngradeScheduledInput) error {
	subject := "Mesedi: Cloud Team downgrade scheduled"
	if in.ImmediateFlip {
		subject = "Mesedi: reverted to Cloud Hobby"
	}

	periodLine := ""
	if !in.ImmediateFlip {
		periodLine = fmt.Sprintf(
			"Cloud Team coverage runs until %s. After that the project reverts to Cloud Hobby (10,000 executions / 15-day retention).\n\n",
			in.PeriodEnd.Format("January 2, 2006"),
		)
	} else {
		periodLine = "Cloud Hobby is effective immediately.\n\n"
	}

	textBody := fmt.Sprintf(
		"Hi,\n\n"+
			"This is a confirmation that you scheduled a downgrade for the Mesedi project %q.\n\n"+
			"%s"+
			"What stays:\n"+
			"  - All recent executions inside the 15-day Hobby retention window\n"+
			"  - Your API keys (they continue to authenticate against the Hobby tier)\n"+
			"  - Project settings, severity routing, webhooks\n\n"+
			"What changes:\n"+
			"  - Included executions drop from 100,000 / month to 10,000 / month\n"+
			"  - Hobby is 1 project, 1 person. Team invites are no longer accepted; if your org had other members, remove them before downgrading or the downgrade will be blocked.\n"+
			"  - Executions older than 15 days are pruned at the next period start\n\n"+
			"If this was a mistake, you can cancel the downgrade from /app/billing in the dashboard before the period ends.\n\n"+
			"View billing: %s/app/billing\n",
		in.ProjectName, periodLine, in.DashboardURL,
	)
	htmlBody := fmt.Sprintf(
		"<p>This is a confirmation that you scheduled a downgrade for the Mesedi project <strong>%s</strong>.</p>"+
			"<p>%s</p>"+
			"<p><strong>What stays:</strong></p>"+
			"<ul>"+
			"<li>All recent executions inside the 15-day Hobby retention window</li>"+
			"<li>Your API keys (they continue to authenticate against the Hobby tier)</li>"+
			"<li>Project settings, severity routing, webhooks</li>"+
			"</ul>"+
			"<p><strong>What changes:</strong></p>"+
			"<ul>"+
			"<li>Included executions drop from 100,000 / month to 10,000 / month</li>"+
			"<li>Hobby is 1 project, 1 person. Team invites are no longer accepted; if your org had other members, remove them before downgrading or the downgrade will be blocked.</li>"+
			"<li>Executions older than 15 days are pruned at the next period start</li>"+
			"</ul>"+
			"<p>If this was a mistake, you can cancel the downgrade from <a href=\"%s/app/billing\">your billing page</a> before the period ends.</p>",
		in.ProjectName, periodLine, in.DashboardURL,
	)

	body, err := json.Marshal(resendRequest{
		From:    m.From,
		To:      []string{in.ToEmail},
		Subject: subject,
		HTML:    htmlBody,
		Text:    textBody,
	})
	if err != nil {
		return fmt.Errorf("mail: marshal downgrade scheduled: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST",
		"https://api.resend.com/emails", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("mail: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+m.APIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := m.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("mail: post to resend: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("mail: resend returned %d: %s", resp.StatusCode, string(respBody))
	}

	if m.Logger != nil {
		m.Logger.Info("mail: downgrade scheduled sent",
			"to", logAddress(in.ToEmail),
			"project", in.ProjectName,
			"immediate_flip", in.ImmediateFlip,
		)
	}
	return nil
}

// SendTierSettingsClamped notifies the customer that a per-project
// setting was reduced because their project's tier changed. Fires
// AFTER the retention_days (or future setting) has already been
// clamped in the DB by applyTierChangeCascade, the email is a
// courtesy heads-up, not a request for permission.
//
// Design notes:
//   - Short body. Customer just downgraded (or was auto-downgraded on
//     a canceled subscription) and doesn't need a full re-onboarding
//     paragraph. Three lines: what changed, when it takes effect,
//     upgrade path if they want the old value back.
//   - No "was this a mistake" affordance. By the time this email
//     lands, the tier flip already happened. Reversing is a separate
//     billing flow (re-subscribe from /app/billing), so we point
//     there rather than pretend the email itself can undo anything.
func (m *ResendMailer) SendTierSettingsClamped(ctx context.Context, in TierSettingsClampedInput) error {
	subject := fmt.Sprintf("Mesedi: %s reduced to fit Cloud %s", in.Setting, in.NewTier)

	textBody := fmt.Sprintf(
		"Hi,\n\n"+
			"Your Mesedi project %q is now on Cloud %s. As part of that change, one "+
			"of your project settings was reduced to fit the new tier's cap:\n\n"+
			"  - %s: %s (was %s)\n\n"+
			"Executions that fall outside the new %s window will be pruned at the next "+
			"nightly cleanup. If you want the old value back, you can upgrade from "+
			"%s/app/billing.\n\n"+
			"See your project's audit log at %s/app/settings#audit for the full record "+
			"of this change.\n",
		in.ProjectName, in.NewTier,
		in.Setting, in.NewValue, in.OldValue,
		in.NewValue,
		in.DashboardURL, in.DashboardURL,
	)
	htmlBody := fmt.Sprintf(
		"<p>Your Mesedi project <strong>%s</strong> is now on Cloud %s. As part of "+
			"that change, one of your project settings was reduced to fit the new tier's cap:</p>"+
			"<ul><li><strong>%s:</strong> %s (was %s)</li></ul>"+
			"<p>Executions that fall outside the new %s window will be pruned at the next "+
			"nightly cleanup. If you want the old value back, you can "+
			"<a href=\"%s/app/billing\">upgrade from your billing page</a>.</p>"+
			"<p>See your project's <a href=\"%s/app/settings#audit\">audit log</a> for the "+
			"full record of this change.</p>",
		in.ProjectName, in.NewTier,
		in.Setting, in.NewValue, in.OldValue,
		in.NewValue,
		in.DashboardURL, in.DashboardURL,
	)

	body, err := json.Marshal(resendRequest{
		From:    m.From,
		To:      []string{in.ToEmail},
		Subject: subject,
		HTML:    htmlBody,
		Text:    textBody,
	})
	if err != nil {
		return fmt.Errorf("mail: marshal tier settings clamped: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST",
		"https://api.resend.com/emails", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("mail: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+m.APIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := m.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("mail: post to resend: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("mail: resend returned %d: %s", resp.StatusCode, string(respBody))
	}

	if m.Logger != nil {
		m.Logger.Info("mail: tier settings clamped sent",
			"to", logAddress(in.ToEmail),
			"project", in.ProjectName,
			"setting", in.Setting,
			"new_tier", in.NewTier,
		)
	}
	return nil
}

// SendAccountClosed confirms the close-account cascade succeeded
// . Sent immediately AFTER DeleteProjectCascade, before the
// dashboard's force-logout fires, so the customer has a paper trail.
//
// History:
//
// PL8 (Robert): an older draft promised "we can help you re-create
// the project with your information" which was false, since the
// cascade wiped everything including the audit trail, leaving us
// with nothing. We also considered pointing at security@ for
// takeover cases but dropped it because the audit row capturing
// the close was also gone, so there was nothing for security to
// investigate.
//
// Pre-launch (, migration 031): we decoupled audit_events
// from projects so audit rows now survive DeleteProjectCascade
// (project_name_snapshot + project_deleted_at columns). That
// makes the security pointer honest again -- if a victim of an
// account takeover or a member-without-permission contacts us,
// we CAN tell them who pressed Close from what IP at what time
// against what API key, because that audit row is now preserved
// for forensic queries against the admin-only search endpoint.
// So the security pointer is back in the email body, with a
// 30-day window that matches our "fast triage" support promise
// rather than the full 7-year retention window. Deleted DATA
// (executions, events, webhooks) is still unrecoverable; the
// pointer is about establishing accountability, not restoration.
//
// The SupportEmail field on AccountClosedInput is used here as
// the contact address customers reply to.
func (m *ResendMailer) SendAccountClosed(ctx context.Context, in AccountClosedInput) error {
	subject := "Mesedi: account closed"

	// Default support address if caller did not set one. Falling
	// back to a hard-coded address avoids an awkward "contact
	// {{empty}}" line if a future caller forgets to populate the
	// field.
	supportAddr := in.SupportEmail
	if supportAddr == "" {
		supportAddr = "security@mesedi.ai"
	}

	textBody := fmt.Sprintf(
		"Hi,\n\n"+
			"This confirms that the Mesedi project %q was permanently closed on %s.\n\n"+
			"What was deleted:\n"+
			"  - All executions, events, and failure groups\n"+
			"  - Every API key on the project\n"+
			"  - Webhooks and their delivery history\n"+
			"  - The project, organization, members, and pending invites\n"+
			"  - Any Stripe subscription tied to the project (canceled immediately)\n\n"+
			"If you did NOT authorize this closure, contact %s within 30 days.\n"+
			"We retain the audit trail of who pressed Close and from where, and can\n"+
			"use it to investigate. Deleted data itself cannot be recovered, but we\n"+
			"can help you establish accountability.\n\n"+
			"Thank you for trying Mesedi. We'd love to have you back anytime.\n",
		in.ProjectName,
		in.ClosedAt.Format("January 2, 2006 at 3:04 PM MST"),
		supportAddr,
	)
	htmlBody := fmt.Sprintf(
		"<p>This confirms that the Mesedi project <strong>%s</strong> was permanently closed on %s.</p>"+
			"<p><strong>What was deleted:</strong></p>"+
			"<ul>"+
			"<li>All executions, events, and failure groups</li>"+
			"<li>Every API key on the project</li>"+
			"<li>Webhooks and their delivery history</li>"+
			"<li>The project, organization, members, and pending invites</li>"+
			"<li>Any Stripe subscription tied to the project (canceled immediately)</li>"+
			"</ul>"+
			"<p>If you did <strong>NOT</strong> authorize this closure, contact "+
			"<a href=\"mailto:%s\">%s</a> within 30 days. We retain the audit "+
			"trail of who pressed Close and from where, and can use it to "+
			"investigate. Deleted data itself cannot be recovered, but we can "+
			"help you establish accountability.</p>"+
			"<p>Thank you for trying Mesedi. We'd love to have you back anytime.</p>",
		in.ProjectName,
		in.ClosedAt.Format("January 2, 2006 at 3:04 PM MST"),
		supportAddr, supportAddr,
	)

	body, err := json.Marshal(resendRequest{
		From:    m.From,
		To:      []string{in.ToEmail},
		Subject: subject,
		HTML:    htmlBody,
		Text:    textBody,
	})
	if err != nil {
		return fmt.Errorf("mail: marshal account closed: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST",
		"https://api.resend.com/emails", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("mail: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+m.APIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := m.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("mail: post to resend: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("mail: resend returned %d: %s", resp.StatusCode, string(respBody))
	}

	if m.Logger != nil {
		m.Logger.Info("mail: account closed sent",
			"to", logAddress(in.ToEmail),
			"project", in.ProjectName,
		)
	}
	return nil
}

// magicLinkText is the subject and plain text of the sign-in email.
func magicLinkText(in MagicLinkInput) (subject, text string) {
	expiresIn := time.Until(in.ExpiresAt).Round(time.Minute)
	text = fmt.Sprintf(
		"Click the link below to sign in to Mesedi.\n\n"+
			"%s\n\n"+
			"This link is valid for %s and can be used once.\n"+
			"If you did not request this, you can ignore the email.\n",
		in.SignInURL, expiresIn,
	)
	return "Your Mesedi sign-in link", text
}

// SendMagicLink ships the one-time sign-in link email. Body
// is intentionally austere: one URL, a short expiry note, no
// branding or marketing. Customers expect transactional auth mail to
// look transactional; HTML-heavy templates raise phishing concerns.
func (m *ResendMailer) SendMagicLink(ctx context.Context, in MagicLinkInput) error {
	subject, textBody := magicLinkText(in)
	expiresIn := time.Until(in.ExpiresAt).Round(time.Minute)
	htmlBody := fmt.Sprintf(
		"<p>Click the link below to sign in to Mesedi.</p>"+
			"<p><a href=\"%s\">%s</a></p>"+
			"<p>This link is valid for %s and can be used once. "+
			"If you did not request this, you can ignore the email.</p>",
		in.SignInURL, in.SignInURL, expiresIn,
	)

	body, err := json.Marshal(resendRequest{
		From:    m.From,
		To:      []string{in.ToEmail},
		Subject: subject,
		HTML:    htmlBody,
		Text:    textBody,
	})
	if err != nil {
		return fmt.Errorf("mail: marshal magic link: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST",
		"https://api.resend.com/emails", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("mail: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+m.APIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := m.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("mail: post to resend: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("mail: resend returned %d: %s", resp.StatusCode, string(respBody))
	}

	if m.Logger != nil {
		m.Logger.Info("mail: magic link sent",
			"to", logAddress(in.ToEmail),
		)
	}
	return nil
}
