package mail

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// infoLog returns a logger that keeps Info and above, as a server does,
// and a function that reads back every record it wrote.
func infoLog(t *testing.T) (*slog.Logger, func() []map[string]any) { // any: a JSON log record
	t.Helper()
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	return logger, func() []map[string]any { // any: a JSON log record
		var out []map[string]any // any: a JSON log record
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			if line == "" {
				continue
			}
			var rec map[string]any // any: a JSON log record
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatalf("log line %q: %v", line, err)
			}
			out = append(out, rec)
		}
		return out
	}
}

// A server with no mail service writes the emails that carry a confirm
// link, a sign-in link or an invite link to its log at Info, whole and
// clearly labelled, so the person running it can pass the link on.
func TestAServerWithoutMailLogsEachLinkItWouldHaveSent(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		kind, field, link string
		send              func(NoopMailer, string) error
	}{
		{"welcome", "confirm_link", "https://mesedi.example.test/verify-email/confirm/tok-welcome",
			func(m NoopMailer, link string) error {
				return m.SendWelcome(ctx, WelcomeInput{ToEmail: "owner@example.test", ProjectName: "p", VerifyURL: link})
			}},
		{"sign-in link", "sign_in_link", "https://mesedi.example.test/api/auth/magic-link/handoff?token=tok-signin",
			func(m NoopMailer, link string) error {
				return m.SendMagicLink(ctx, MagicLinkInput{ToEmail: "owner@example.test", SignInURL: link, ExpiresAt: time.Now().Add(15 * time.Minute)})
			}},
		{"team invite", "accept_link", "https://mesedi.example.test/invites/tok-invite",
			func(m NoopMailer, link string) error {
				return m.SendOrgInvite(ctx, OrgInviteInput{ToEmail: "member@example.test", OrgName: "o", InviterEmail: "owner@example.test", Role: "member", AcceptURL: link, ExpiresAt: time.Now().Add(time.Hour)})
			}},
	}
	for _, c := range cases {
		t.Run(c.kind, func(t *testing.T) {
			logger, records := infoLog(t)
			if err := c.send(NoopMailer{Logger: logger}, c.link); err != nil {
				t.Fatal(err)
			}
			recs := records()
			if len(recs) != 1 {
				t.Fatalf("want one log record at Info, got %d: %v", len(recs), recs)
			}
			r := recs[0]
			if r["level"] != "INFO" || r["msg"] != unsentMessage || r["kind"] != c.kind {
				t.Errorf("record not labelled as an unsent email at Info: %v", r)
			}
			if r[c.field] != c.link {
				t.Errorf("%s: got %v, want %s", c.field, r[c.field], c.link)
			}
			if text, _ := r["text"].(string); !strings.Contains(text, c.link) {
				t.Errorf("the logged email text does not hold the link: %q", text)
			}
		})
	}
}

// Every other email is logged at Info too, by kind, so nothing a
// server would have sent disappears without a trace.
func TestAServerWithoutMailLogsEveryEmailAtInfo(t *testing.T) {
	ctx := context.Background()
	logger, records := infoLog(t)
	m := NoopMailer{Logger: logger}
	sends := []error{
		m.SendSuspensionWarning(ctx, SuspensionWarningInput{ToEmail: "a@example.test"}),
		m.SendBudgetCeilingBreach(ctx, BudgetCeilingBreachInput{ToEmail: "a@example.test"}),
		m.SendHobbyBillingNotification(ctx, HobbyBillingNotificationInput{ToEmail: "a@example.test"}),
		m.SendDowngradeScheduled(ctx, DowngradeScheduledInput{ToEmail: "a@example.test"}),
		m.SendTierSettingsClamped(ctx, TierSettingsClampedInput{ToEmail: "a@example.test"}),
		m.SendAccountClosed(ctx, AccountClosedInput{ToEmail: "a@example.test"}),
	}
	for i, err := range sends {
		if err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
	}
	recs := records()
	if len(recs) != len(sends) {
		t.Fatalf("want %d records at Info, got %d", len(sends), len(recs))
	}
	for _, r := range recs {
		if r["level"] != "INFO" || r["msg"] != unsentMessage || r["kind"] == "" || r["to"] != "a@example.test" {
			t.Errorf("record not labelled as an unsent email at Info: %v", r)
		}
	}
	if m.Enabled() {
		t.Error("a mailer with no mail service says it delivers email")
	}
}

// jsonLine reads one JSON log line into rec.
func jsonLine(line string, rec *map[string]any) error { // any: a JSON log record
	return json.Unmarshal([]byte(line), rec)
}
