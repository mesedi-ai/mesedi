package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"mesedi/backend/internal/mail"
	"mesedi/backend/internal/store"
)

// lockedBuffer is a log destination safe for the goroutines that send
// email.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// loggedField waits for the log record of an unsent email of the given
// kind and returns its field.
func (b *lockedBuffer) loggedField(t *testing.T, kind, field string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.Lock()
		lines := strings.Split(b.buf.String(), "\n")
		b.mu.Unlock()
		for _, line := range lines {
			var rec map[string]any // any: a JSON log record
			if json.Unmarshal([]byte(line), &rec) != nil {
				continue
			}
			if rec["kind"] == kind && rec["level"] == "INFO" {
				v, _ := rec[field].(string)
				return v
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no unsent %s email was logged", kind)
	return ""
}

// On a server with no mail service, the confirm link of a new sign-up
// and the sign-in link it sends both reach the server's log at Info,
// and both point at the server's own dashboard, MESEDI_DASHBOARD_URL,
// not at Mesedi Cloud.
func TestLoggedLinksPointAtThisServersDashboard(t *testing.T) {
	t.Setenv("MESEDI_DISABLE_SIGNUP_RATE_LIMIT", "1")
	const dashboard = "https://mesedi.example.test"
	st, err := store.OpenSQLite(":memory:", quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	var logs lockedBuffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	h := &Handlers{Logger: quietLogger(), Store: st, HaltSubs: NewHaltSubscribers(),
		DashboardURL: dashboard + "/", Mailer: mail.NoopMailer{Logger: logger}}
	t.Cleanup(h.DrainDispatches)

	rec := httptest.NewRecorder()
	h.HandleSignup(rec, httptest.NewRequest("POST", "/signup",
		strings.NewReader(`{"email":"links@example.test","project_name":"links"}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("signup: %d %s", rec.Code, rec.Body.String())
	}
	confirm := logs.loggedField(t, "welcome", "confirm_link")
	if !strings.HasPrefix(confirm, dashboard+"/verify-email/confirm/") || len(confirm) <= len(dashboard+"/verify-email/confirm/") {
		t.Errorf("logged confirm link %q is not on this server's dashboard", confirm)
	}

	// The logged confirm link works: its token confirms the email.
	token := strings.TrimPrefix(confirm, dashboard+"/verify-email/confirm/")
	rec = httptest.NewRecorder()
	h.HandleEmailVerifyConfirm(rec, httptest.NewRequest("POST", "/api/email-verify/confirm",
		strings.NewReader(`{"token":"`+token+`"}`)))
	if rec.Code != http.StatusOK {
		t.Errorf("the logged confirm link did not confirm the email: %d %s", rec.Code, rec.Body.String())
	}

	// The per-address limit on sign-in links outlives one test run, so
	// this address starts with no requests counted.
	const ip = "192.0.2.77"
	forgetIP := func() {
		magicLinkIPMu.Lock()
		delete(magicLinkIPCounts, ip)
		magicLinkIPMu.Unlock()
	}
	forgetIP()
	t.Cleanup(forgetIP)
	req := httptest.NewRequest("POST", "/magic-link/start", strings.NewReader(`{"email":"links@example.test"}`))
	req.RemoteAddr = ip + ":4000"
	rec = httptest.NewRecorder()
	h.HandleMagicLinkStart(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("magic-link start: %d %s", rec.Code, rec.Body.String())
	}
	signIn := logs.loggedField(t, "sign-in link", "sign_in_link")
	if !strings.HasPrefix(signIn, dashboard+"/api/auth/magic-link/handoff?token=") {
		t.Errorf("logged sign-in link %q is not on this server's dashboard", signIn)
	}
}
