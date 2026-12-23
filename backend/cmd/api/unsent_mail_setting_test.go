package main

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"mesedi/backend/internal/mail"
)

// A server with no mail service writes unsent emails to its log unless
// the operator sets MESEDI_LOG_UNSENT_MAIL=0. A value that is neither
// stops the server before this is read (settings_read_or_stop_test.go).
func TestTheUnsentMailSettingDecidesWhatTheServerLogs(t *testing.T) {
	const link = "https://dash.example.test/api/auth/magic-link/handoff?token=tok-startup-4e8a"
	cases := []struct {
		name, value string
		set         bool
		wantLink    bool
	}{
		{"unset", "", false, true},
		{"on", "1", true, true},
		{"on in words", "true", true, true},
		{"off", "0", true, false},
		{"off in words", "false", true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.set {
				t.Setenv(mail.LogUnsentMailEnv(), c.value)
			} else {
				t.Setenv(mail.LogUnsentMailEnv(), "")
			}
			var buf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&buf, nil))
			if got := logsUnsentMail(); got != c.wantLink {
				t.Errorf("logsUnsentMail = %v, want %v", got, c.wantLink)
			}
			m := noMailServiceMailer(logger, "https://dash.example.test")
			startup := buf.String()
			if c.wantLink && !strings.Contains(startup, "is written to this log instead") {
				t.Errorf("the start line does not say emails are written to the log: %s", startup)
			}
			if !c.wantLink && !strings.Contains(startup, "no email is written to this log") {
				t.Errorf("the start line does not say emails are kept out of the log: %s", startup)
			}
			buf.Reset()
			if err := m.SendMagicLink(context.Background(), mail.MagicLinkInput{
				ToEmail: "owner@example.test", SignInURL: link, ExpiresAt: time.Now().Add(15 * time.Minute)}); err != nil {
				t.Fatal(err)
			}
			logged := buf.String()
			if !strings.Contains(logged, "mail not sent") {
				t.Fatalf("the unsent email left no line: %q", logged)
			}
			if got := strings.Contains(logged, "tok-startup-4e8a"); got != c.wantLink {
				t.Errorf("sign-in link in the log: %v, want %v: %s", got, c.wantLink, logged)
			}
			if !c.wantLink && strings.Contains(logged, "owner@example.test") {
				t.Errorf("the address is in the log with unsent emails kept out: %s", logged)
			}
		})
	}
}
