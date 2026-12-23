package main

// What a server with no mail service does with the emails it cannot
// send, in its own file so the startup file stays under the size limit.

import (
	"log/slog"
	"os"
	"strings"

	"mesedi/backend/internal/mail"
)

// logsUnsentMail reads MESEDI_LOG_UNSENT_MAIL. Unset or 1: a server with
// no mail service writes each email it would have sent, its confirm,
// invite or sign-in link included, to its own log, so a self-hosted
// server works from its first start. Anyone who can read that log can
// use those links. 0 keeps the emails out of the log: it then says only
// that an email of a given kind was not sent. With any other value the
// server has not started (settings_read_or_stop.go).
func logsUnsentMail() bool {
	logged, _ := mail.ParseLogUnsentMail(strings.TrimSpace(os.Getenv(mail.LogUnsentMailEnv())))
	return logged
}

// noMailServiceMailer is the mailer of a server with no RESEND_API_KEY,
// and says at start what it will do with each email.
func noMailServiceMailer(logger *slog.Logger, dashboardURL string) mail.Mailer {
	if !logsUnsentMail() {
		logger.Info("transactional email disabled: no email is sent, and no email is written to this log",
			"reason", "RESEND_API_KEY not set and "+mail.LogUnsentMailEnv()+"=0")
		return mail.NoopMailer{Logger: logger, KeepOutOfLog: true}
	}
	logger.Info("transactional email disabled: each email, with its confirm or sign-in link, is written to this log instead",
		"reason", "RESEND_API_KEY not set", "links_point_at", dashboardURL)
	return mail.NoopMailer{Logger: logger}
}
