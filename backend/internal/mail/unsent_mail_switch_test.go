package mail

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// linkEmails sends each kind of email that carries a link, with a link,
// a one-time code and an address that must never be confused with
// anything else in a log line.
func linkEmails(ctx context.Context) []struct {
	kind, field, link, code, address string
	send                             func(NoopMailer) error
} {
	const (
		confirm = "https://mesedi.example.test/verify-email/confirm/tok-welcome-7f3a"
		signIn  = "https://mesedi.example.test/api/auth/magic-link/handoff?token=tok-signin-9c1d"
		invite  = "https://mesedi.example.test/invites/tok-invite-5b2e"
	)
	return []struct {
		kind, field, link, code, address string
		send                             func(NoopMailer) error
	}{
		{"welcome", "confirm_link", confirm, "tok-welcome-7f3a", "owner@example.test", func(m NoopMailer) error {
			return m.SendWelcome(ctx, WelcomeInput{ToEmail: "owner@example.test", ProjectName: "p", VerifyURL: confirm})
		}},
		{"sign-in link", "sign_in_link", signIn, "tok-signin-9c1d", "owner@example.test", func(m NoopMailer) error {
			return m.SendMagicLink(ctx, MagicLinkInput{ToEmail: "owner@example.test", SignInURL: signIn, ExpiresAt: time.Now().Add(15 * time.Minute)})
		}},
		{"team invite", "accept_link", invite, "tok-invite-5b2e", "member@example.test", func(m NoopMailer) error {
			return m.SendOrgInvite(ctx, OrgInviteInput{ToEmail: "member@example.test", OrgName: "o", InviterEmail: "inviter@example.test",
				Role: "member", AcceptURL: invite, ExpiresAt: time.Now().Add(time.Hour)})
		}},
	}
}

// With unsent emails kept out of the log, each email that carries a
// link leaves one line saying only which kind of email was not sent:
// the link, its one-time code, the email's text and every address stay
// out of the whole line, whatever field they would have been in.
func TestUnsentEmailsKeptOutOfTheLogLeaveOnlyTheirKind(t *testing.T) {
	for _, c := range linkEmails(context.Background()) {
		t.Run(c.kind, func(t *testing.T) {
			var buf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			if err := c.send(NoopMailer{Logger: logger, KeepOutOfLog: true}); err != nil {
				t.Fatal(err)
			}
			line := strings.TrimSpace(buf.String())
			if strings.Count(line, "\n") != 0 || line == "" {
				t.Fatalf("want exactly one log line, got %q", line)
			}
			for _, secret := range []string{c.link, c.code, c.address, "inviter@example.test", "mesedi.example.test", "token=", "http"} {
				if strings.Contains(line, secret) {
					t.Errorf("the log line holds %q: %s", secret, line)
				}
			}
			rec := map[string]any{} // any: a JSON log record
			if err := jsonLine(line, &rec); err != nil {
				t.Fatal(err)
			}
			if rec["level"] != "INFO" || rec["msg"] != unsentMessageKindOnly || rec["kind"] != c.kind {
				t.Errorf("the line does not say at Info that an email of kind %q was not sent: %v", c.kind, rec)
			}
			for field := range rec {
				switch field {
				case "time", "level", "msg", "kind":
				default:
					t.Errorf("the line carries %q, more than the kind of the email", field)
				}
			}
			if !strings.HasPrefix(unsentMessageKindOnly, "mail not sent") || !strings.Contains(unsentMessageKindOnly, LogUnsentMailEnv()) {
				t.Errorf("the message does not start as every unsent email's does, or does not name the setting: %q", unsentMessageKindOnly)
			}
		})
	}
}

// The default is unchanged: with nothing set, each email that carries a
// link is logged whole, link included, under the message it always had.
func TestUnsentEmailsAreLoggedWholeUnlessKeptOut(t *testing.T) {
	for _, c := range linkEmails(context.Background()) {
		t.Run(c.kind, func(t *testing.T) {
			logger, records := infoLog(t)
			if err := c.send(NoopMailer{Logger: logger}); err != nil {
				t.Fatal(err)
			}
			recs := records()
			if len(recs) != 1 {
				t.Fatalf("want one record, got %d", len(recs))
			}
			r := recs[0]
			if r["msg"] != unsentMessage || r["kind"] != c.kind || r[c.field] != c.link || r["to"] != c.address {
				t.Errorf("the email is not logged whole by default: %v", r)
			}
			if text, _ := r["text"].(string); !strings.Contains(text, c.link) {
				t.Errorf("the logged text does not hold the link: %q", text)
			}
		})
	}
}

// Every other email is kept out of the log the same way: its kind, and
// nothing of what it says or who it was for.
func TestEveryUnsentEmailIsKeptOutOfTheLog(t *testing.T) {
	ctx := context.Background()
	var buf bytes.Buffer
	m := NoopMailer{Logger: slog.New(slog.NewJSONHandler(&buf, nil)), KeepOutOfLog: true}
	sends := []error{
		m.SendSuspensionWarning(ctx, SuspensionWarningInput{ToEmail: "a@example.test", ProjectName: "secret-project"}),
		m.SendBudgetCeilingBreach(ctx, BudgetCeilingBreachInput{ToEmail: "a@example.test"}),
		m.SendHobbyBillingNotification(ctx, HobbyBillingNotificationInput{ToEmail: "a@example.test", ProjectName: "secret-project"}),
		m.SendDowngradeScheduled(ctx, DowngradeScheduledInput{ToEmail: "a@example.test", ProjectName: "secret-project"}),
		m.SendTierSettingsClamped(ctx, TierSettingsClampedInput{ToEmail: "a@example.test", ProjectName: "secret-project"}),
		m.SendAccountClosed(ctx, AccountClosedInput{ToEmail: "a@example.test", ProjectName: "secret-project"}),
	}
	for i, err := range sends {
		if err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != len(sends) {
		t.Fatalf("want %d lines, got %d", len(sends), len(lines))
	}
	for _, line := range lines {
		if strings.Contains(line, "a@example.test") || strings.Contains(line, "secret-project") {
			t.Errorf("a line holds the address or the project: %s", line)
		}
		rec := map[string]any{} // any: a JSON log record
		if err := jsonLine(line, &rec); err != nil {
			t.Fatal(err)
		}
		if rec["msg"] != unsentMessageKindOnly || rec["kind"] == "" || rec["kind"] == nil {
			t.Errorf("a line does not name the kind of email that was not sent: %v", rec)
		}
	}
}

// The setting reads as on unless it is plainly switched off, and a value
// that is neither is an error that leaves it on.
func TestParseLogUnsentMail(t *testing.T) {
	if LogUnsentMailEnv() != "MESEDI_LOG_UNSENT_MAIL" {
		t.Fatalf("setting renamed to %s; the README names the old one", LogUnsentMailEnv())
	}
	for raw, want := range map[string]bool{"": true, "1": true, "true": true, " TRUE ": true, "0": false, "false": false, " False ": false} {
		got, err := ParseLogUnsentMail(raw)
		if err != nil || got != want {
			t.Errorf("ParseLogUnsentMail(%q) = %v, %v; want %v", raw, got, err, want)
		}
	}
	for _, raw := range []string{"no", "off", "2", "yes"} {
		got, err := ParseLogUnsentMail(raw)
		if err == nil || !got {
			t.Errorf("ParseLogUnsentMail(%q) = %v, %v; want an error and the default, on", raw, got, err)
		}
	}
}
