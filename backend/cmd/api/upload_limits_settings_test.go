package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"mesedi/backend/internal/api"
)

// The operator's limit for bodies that are not event uploads is read at
// start from MESEDI_MAX_RECORD_BODY_MB: a whole number of MB sets it.
// A value that is not one stops the server before this is read
// (settings_read_or_stop_test.go), and sets nothing here.
func TestTheRecordBodyLimitIsReadAtStart(t *testing.T) {
	t.Cleanup(func() { api.SetMaxRecordBodyMB(0) })
	spec, ok := api.LookupDetectorThresholdSpec("requests", "record_body_limit_mb")
	if !ok {
		t.Fatal("requests.record_body_limit_mb is not registered")
	}
	aboveOneMB := func() bool {
		_, err := spec.Parse("2", "")
		return err == nil
	}
	apply := func(value string) string {
		t.Setenv(api.MaxRecordBodyEnv(), value)
		var buf bytes.Buffer
		applyUploadMemoryLimits(slog.New(slog.NewTextHandler(&buf, nil)))
		return buf.String()
	}

	if logged := apply(""); strings.Contains(logged, "not event uploads") || !aboveOneMB() {
		t.Fatalf("with the setting unset a limit was set: %q", logged)
	}
	if logged := apply("1"); !strings.Contains(logged, "size limit for bodies that are not event uploads set") || aboveOneMB() {
		t.Fatalf("MESEDI_MAX_RECORD_BODY_MB=1 did not set a 1 MB server limit (a project may still set 2 MB: %v): %q", aboveOneMB(), logged)
	}
	api.SetMaxRecordBodyMB(0)
	if logged := apply("one"); strings.Contains(logged, "not event uploads") || !aboveOneMB() {
		t.Fatalf("a value that is not a number set a limit: %q", logged)
	}
}
