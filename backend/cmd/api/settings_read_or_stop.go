package main

// The operator settings whose value has to be readable for the server
// to start, in their own file so the startup file stays under the size
// limit.
//
// Each of the three makes the server stricter than its default: keep
// unsent emails out of the log, hold a tool pin made with a key until a
// person confirms it, hold bodies that are not event uploads to a
// smaller size. With a value the server cannot read (a typing mistake
// such as "off" or "yes") it would run at the default, less strictly
// than its operator asked, and one line in its log would be the only
// sign. So it does not start, and says which setting, which value and
// which values it accepts.

import (
	"fmt"
	"log/slog"
	"os"
	"strings"

	"mesedi/backend/internal/api"
	"mesedi/backend/internal/mail"
)

// What each of the three settings accepts, as the error tells it.
const (
	acceptedLogUnsentMail    = "1 or true (unsent emails are written to the log whole), 0 or false (the log record of an unsent email then says only what kind it was), or unset (the same as 1)"
	acceptedKeyPinsNeedCheck = "1 or true (on for every project), 0 or false (each project decides), or unset (the same as 0)"
	acceptedMaxRecordBody    = "a whole number of MB from 0 to 1048576, with no unit, or unset (0 and unset: no such limit)"
)

// unreadableSetting is one setting whose value the server cannot read.
type unreadableSetting struct {
	env, value, accepted string
}

func (u unreadableSetting) Error() string {
	return fmt.Sprintf("%s is set to %q, which this server cannot read; accepted values: %s", u.env, u.value, u.accepted)
}

// unreadableSettings reads the three settings as the server will and
// lists those whose value it cannot read. A value is read with the
// spaces around it removed, and 1, 0, true and false in any case.
func unreadableSettings() []unreadableSetting {
	var bad []unreadableSetting
	value := func(env string) string { return strings.TrimSpace(os.Getenv(env)) }
	if raw := value(mail.LogUnsentMailEnv()); raw != "" {
		if _, err := mail.ParseLogUnsentMail(raw); err != nil {
			bad = append(bad, unreadableSetting{mail.LogUnsentMailEnv(), raw, acceptedLogUnsentMail})
		}
	}
	if raw := value(api.KeyPinsNeedConfirmationEnv()); raw != "" {
		if _, err := api.ParseKeyPinsNeedConfirmation(raw); err != nil {
			bad = append(bad, unreadableSetting{api.KeyPinsNeedConfirmationEnv(), raw, acceptedKeyPinsNeedCheck})
		}
	}
	if raw := value(api.MaxRecordBodyEnv()); raw != "" {
		if _, err := api.ParseOperatorMB(raw); err != nil {
			bad = append(bad, unreadableSetting{api.MaxRecordBodyEnv(), raw, acceptedMaxRecordBody})
		}
	}
	return bad
}

// settingsStopTheStart writes one error for each of the three settings
// whose value cannot be read and reports whether there was one. main
// exits when it reports true, before the database is opened, as it
// does when the database cannot be opened.
func settingsStopTheStart(logger *slog.Logger) bool {
	bad := unreadableSettings()
	for _, u := range bad {
		logger.Error("server not started: "+u.Error(), "env", u.env, "value", u.value, "accepted", u.accepted)
	}
	return len(bad) > 0
}
