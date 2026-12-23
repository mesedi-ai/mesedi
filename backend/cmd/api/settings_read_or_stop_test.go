package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mesedi/backend/internal/api"
	"mesedi/backend/internal/mail"
)

// The three settings, with a value the server cannot read for each and
// the whole error it gives: the setting, the value, the values accepted.
var settingsReadOrStop = []struct {
	env, unreadable, wantError string
	others                     []string
}{
	{"MESEDI_LOG_UNSENT_MAIL", "off",
		`MESEDI_LOG_UNSENT_MAIL is set to "off", which this server cannot read; accepted values: 1 or true (unsent emails ` +
			`are written to the log whole), 0 or false (the log record of an unsent email then says only what kind it was), or unset (the same as 1)`,
		[]string{"no", "on", "yes", "2", "0 # off", "disabled"}},
	{"MESEDI_KEY_PINS_NEED_CONFIRMATION", "yes",
		`MESEDI_KEY_PINS_NEED_CONFIRMATION is set to "yes", which this server cannot read; accepted values: 1 or true ` +
			`(on for every project), 0 or false (each project decides), or unset (the same as 0)`,
		[]string{"on", "off", "required", "2", "-1"}},
	{"MESEDI_MAX_RECORD_BODY_MB", "1MB",
		`MESEDI_MAX_RECORD_BODY_MB is set to "1MB", which this server cannot read; accepted values: a whole number of MB ` +
			`from 0 to 1048576, with no unit, or unset (0 and unset: no such limit)`,
		[]string{"one", "1.5", "-1", "1048577", "0x10", "true"}},
}

// clearSettingsReadOrStop unsets the three settings for the test.
func clearSettingsReadOrStop(t *testing.T) {
	t.Helper()
	for _, s := range settingsReadOrStop {
		t.Setenv(s.env, "")
	}
}

// Each of the three settings, given a value the server cannot read, is
// listed with an error that names the setting, the value and what is
// accepted, and one error line is written for it. The names are the
// ones the packages that use the settings read.
func TestAValueTheServerCannotReadIsToldWithItsSettingAndWhatIsAccepted(t *testing.T) {
	if got := []string{mail.LogUnsentMailEnv(), api.KeyPinsNeedConfirmationEnv(), api.MaxRecordBodyEnv()}; got[0] != settingsReadOrStop[0].env ||
		got[1] != settingsReadOrStop[1].env || got[2] != settingsReadOrStop[2].env {
		t.Fatalf("the settings are named %v", got)
	}
	for _, s := range settingsReadOrStop {
		t.Run(s.env, func(t *testing.T) {
			clearSettingsReadOrStop(t)
			t.Setenv(s.env, s.unreadable)
			var buf bytes.Buffer
			if !settingsStopTheStart(slog.New(slog.NewJSONHandler(&buf, nil))) {
				t.Fatalf("%s=%s does not stop the start", s.env, s.unreadable)
			}
			lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
			if len(lines) != 1 {
				t.Fatalf("%d lines written, want one: %s", len(lines), buf.String())
			}
			var line struct{ Level, Msg, Env, Value, Accepted string }
			if err := json.Unmarshal([]byte(lines[0]), &line); err != nil {
				t.Fatal(err)
			}
			if line.Level != "ERROR" || line.Msg != "server not started: "+s.wantError || line.Env != s.env || line.Value != s.unreadable ||
				!strings.HasSuffix(s.wantError, line.Accepted) || line.Accepted == "" {
				t.Errorf("the line written is %s\nwant an error saying: server not started: %s", lines[0], s.wantError)
			}
			for _, value := range s.others {
				t.Setenv(s.env, value)
				bad := unreadableSettings()
				if len(bad) != 1 || bad[0].env != s.env || bad[0].value != value {
					t.Errorf("%s=%q: listed as unreadable: %v, want that one setting with that value", s.env, value, bad)
				}
			}
		})
	}
	// Two unreadable values are two errors, one for each.
	clearSettingsReadOrStop(t)
	t.Setenv(settingsReadOrStop[0].env, "off")
	t.Setenv(settingsReadOrStop[2].env, "1MB")
	if bad := unreadableSettings(); len(bad) != 2 || bad[0].Error() != settingsReadOrStop[0].wantError || bad[1].Error() != settingsReadOrStop[2].wantError {
		t.Errorf("with two unreadable values: %v", bad)
	}
}

// Every value the three settings accept, with spaces around it and in
// any case, lets the server start, and so does leaving them unset or
// setting them to nothing but spaces, which is read as unset.
func TestEveryValueTheThreeSettingsAcceptLetsTheServerStart(t *testing.T) {
	onOrOff := []string{"", " ", "1", "0", "true", "false", "TRUE", "False", " 1 ", "\t0\n"}
	for env, values := range map[string][]string{
		"MESEDI_LOG_UNSENT_MAIL":            onOrOff,
		"MESEDI_KEY_PINS_NEED_CONFIRMATION": onOrOff,
		"MESEDI_MAX_RECORD_BODY_MB":         {"", " ", "0", "1", " 12 ", "1048576"},
	} {
		for _, value := range values {
			clearSettingsReadOrStop(t)
			t.Setenv(env, value)
			var buf bytes.Buffer
			if settingsStopTheStart(slog.New(slog.NewJSONHandler(&buf, nil))) || buf.Len() != 0 {
				t.Errorf("%s=%q stops the start or is reported: %s", env, value, buf.String())
			}
		}
	}
}

// startServerForTest makes a run of this test binary start the server
// itself, as the mesedi-api program does.
const startServerForTest = "MESEDI_TEST_START_THE_SERVER"

// The server itself, started with one of the three settings unreadable,
// ends at once with exit code 1 and one error naming the setting, the
// value and what is accepted. It ends before it opens its database (the
// database file is not made) and so before it listens. A mail service
// being set makes no difference to the unsent mail setting.
func TestTheServerDoesNotStartWithASettingItCannotRead(t *testing.T) {
	if os.Getenv(startServerForTest) == "1" {
		main()
		return
	}
	for _, s := range settingsReadOrStop {
		for _, mailService := range []string{"", "re_key_for_the_test"} {
			name := s.env
			if mailService != "" {
				name += " with a mail service"
			}
			t.Run(name, func(t *testing.T) {
				database := filepath.Join(t.TempDir(), "never-opened.db")
				cmd := exec.Command(os.Args[0], "-test.run=^TestTheServerDoesNotStartWithASettingItCannotRead$")
				cmd.Env = append(os.Environ(),
					startServerForTest+"=1",
					"MESEDI_LOG_UNSENT_MAIL=", "MESEDI_KEY_PINS_NEED_CONFIRMATION=", "MESEDI_MAX_RECORD_BODY_MB=",
					s.env+"="+s.unreadable,
					"RESEND_API_KEY="+mailService,
					"MESEDI_DB_URL_POSTGRES=",
					"MESEDI_DB_URL=file:"+database+"?_pragma=foreign_keys(on)",
					"MESEDI_PORT=18471",
				)
				var out bytes.Buffer
				cmd.Stdout, cmd.Stderr = &out, &out
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				ended := make(chan error, 1)
				go func() { ended <- cmd.Wait() }()
				var err error
				select {
				case err = <-ended:
				case <-time.After(20 * time.Second):
					_ = cmd.Process.Kill()
					<-ended
					t.Fatalf("the server was still running after 20 seconds with %s=%s:\n%s", s.env, s.unreadable, out.String())
				}
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 1 {
					t.Fatalf("the server ended with %v, want exit code 1:\n%s", err, out.String())
				}
				var errorLines []string
				for _, line := range strings.Split(out.String(), "\n") {
					if strings.Contains(line, `"level":"ERROR"`) {
						errorLines = append(errorLines, line)
					}
				}
				if len(errorLines) != 1 || !strings.Contains(errorLines[0], strings.ReplaceAll("server not started: "+s.wantError, `"`, `\"`)) {
					t.Errorf("the errors written are %q\nwant one saying: server not started: %s", errorLines, s.wantError)
				}
				if _, err := os.Stat(database); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the database file exists (%v): the server went on to open it", err)
				}
			})
		}
	}
}
