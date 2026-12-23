package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"mesedi/backend/internal/api"
)

// MESEDI_KEY_PINS_NEED_CONFIRMATION is read at start: 1 switches the
// requirement on for every project, and unset or 0 leaves it to each
// project. Any other value stops the server before this is read
// (settings_read_or_stop_test.go), and sets nothing here.
func TestThePinConfirmationSettingIsReadAtStart(t *testing.T) {
	t.Cleanup(func() { api.SetServerKeyPinsNeedConfirmation(false) })
	apply := func(value string) string {
		t.Setenv(api.KeyPinsNeedConfirmationEnv(), value)
		var buf bytes.Buffer
		applyKeyPinsNeedConfirmation(slog.New(slog.NewTextHandler(&buf, nil)))
		return buf.String()
	}
	if logged := apply(""); logged != "" || api.ServerKeyPinsNeedConfirmation() {
		t.Fatalf("with the setting unset something was logged or set: %q", logged)
	}
	if logged := apply("maybe"); logged != "" || api.ServerKeyPinsNeedConfirmation() {
		t.Fatalf("a value that is neither 1 nor 0: %q; want nothing set and nothing said", logged)
	}
	if logged := apply("1"); !strings.Contains(logged, "tool pin confirmation setting set") || !api.ServerKeyPinsNeedConfirmation() {
		t.Fatalf("MESEDI_KEY_PINS_NEED_CONFIRMATION=1 did not switch the requirement on: %q", logged)
	}
	if logged := apply("0"); !strings.Contains(logged, "required=false") || api.ServerKeyPinsNeedConfirmation() {
		t.Fatalf("MESEDI_KEY_PINS_NEED_CONFIRMATION=0 did not switch the requirement off: %q", logged)
	}
}
