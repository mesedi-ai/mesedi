package api

// A person who switched the second step on is asked for the code at
// every sign-in, on both databases, and when the server cannot tell
// whether it is on, nobody is signed in on the first step alone.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"

	"mesedi/backend/internal/store"
)

// signedInCall calls one of the settings page's handlers as email.
func (g *signInRig) signedInCall(handle http.HandlerFunc, email string, body map[string]string) (int, map[string]any) {
	g.t.Helper()
	payload, err := json.Marshal(body)
	if err != nil {
		g.t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/me/2fa", strings.NewReader(string(payload)))
	rec := httptest.NewRecorder()
	handle(rec, r.WithContext(context.WithValue(r.Context(), ctxKeyUserID, email)))
	out := map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		g.t.Fatalf("an answer that is not JSON: %d %.200s", rec.Code, rec.Body.String())
	}
	return rec.Code, out
}

// The whole way a person goes: switch it on in the settings, sign in
// and be asked, see it is on, switch it off, sign in and not be asked.
func TestASecondStepSwitchedOnIsAskedForUntilItIsSwitchedOff(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		t.Cleanup(func() { _ = g.st.DeleteUserTOTP(context.Background(), g.email) })
		digits := func(secret string) string {
			code, err := totp.GenerateCode(secret, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			return code
		}
		status, made := g.signedInCall(g.h.HandleTOTPSetupInit, g.email, nil)
		secret, _ := made["secret_base32"].(string)
		if status != http.StatusOK || secret == "" {
			t.Fatalf("setup: %d %v", status, made)
		}
		if status, out := g.signedInCall(g.h.HandleTOTPSetupVerify, g.email, map[string]string{"secret_base32": secret, "code": digits(secret)}); status != http.StatusOK {
			t.Fatalf("switching it on: %d %v", status, out)
		}
		if status, out := g.signedInCall(g.h.HandleTOTPStatus, g.email, nil); status != http.StatusOK || out["enabled"] != true {
			t.Fatalf("status once on: %d %v", status, out)
		}

		paused := g.signIn(g.email, store.APIKeySourceSSOLogin, nil)
		if code, _ := paused["handoff_code"].(string); code != "" {
			t.Fatal("the first step alone gave a code to sign in with")
		}
		if code := g.secondStep(paused, secret); !strings.HasPrefix(code, "handoff_") {
			t.Fatalf("the second step gave no code: %q", code)
		}

		if status, out := g.signedInCall(g.h.HandleTOTPDisable, g.email, map[string]string{"code": digits(secret)}); status != http.StatusOK {
			t.Fatalf("switching it off: %d %v", status, out)
		}
		if code := g.codeFor(g.email, ""); code == "" {
			t.Fatal("no code once the second step is off")
		}
	})
}

// secondStepUnreadable is a store whose read of the second step's
// record fails. It counts the keys saved through it: a sign-in's own
// key is in no list of keys.
type secondStepUnreadable struct {
	store.Store
	keysSaved int
}

func (*secondStepUnreadable) GetUserTOTP(context.Context, string) (*store.UserTOTP, error) {
	return nil, errors.New("the database went away")
}

func (s *secondStepUnreadable) CreateAPIKey(ctx context.Context, k *store.APIKey) error {
	s.keysSaved++
	return s.Store.CreateAPIKey(ctx, k)
}

func TestASignInWhoseSecondStepCannotBeLookedUpIsRefused(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		ctx := context.Background()
		unreadable := &secondStepUnreadable{Store: g.st}
		g.h.Store = unreadable
		for _, source := range []string{store.APIKeySourceSSOLogin, store.APIKeySourceMagicLink} {
			status, out := g.server(http.MethodPost, "/signin", map[string]string{"email": g.email, "source": source})
			if status != http.StatusInternalServerError {
				t.Fatalf("%s: %d %v, want refused", source, status, out)
			}
			for _, given := range []string{"handoff_code", "pending_2fa_token", "api_key", "key_prefix"} {
				if out[given] != nil {
					t.Fatalf("%s: a refused sign-in gave out %s", source, given)
				}
			}
			if said, _ := out["error"].(string); !strings.Contains(said, "sign in again") || strings.Contains(said, "went away") {
				t.Fatalf("%s: the refusal says %q", source, said)
			}
		}
		// Nothing says a sign-in happened, and nothing was left behind.
		if unreadable.keysSaved != 0 {
			t.Fatalf("refused sign-ins saved %d keys", unreadable.keysSaved)
		}
		if rows, err := g.st.ListAuditEventsByProject(ctx, g.project, 10); err != nil || len(rows) != 0 {
			t.Fatalf("audit rows after refused sign-ins: %d %v, want none", len(rows), err)
		}
		if n := g.sessionsOf(g.email); n != 0 {
			t.Fatalf("%d sessions after refused sign-ins", n)
		}
		if logged := g.logs.String(); !strings.Contains(logged, "the second step could not be looked up") {
			t.Fatalf("the log does not say why:\n%s", logged)
		}

		// Once the record can be read again the same person signs in.
		g.h.Store = g.st
		if g.codeFor(g.email, "") == "" {
			t.Fatal("no code once the record can be read")
		}
	})
}

// Switching the second step on while a sign-in waits, as a code or on
// the page that asks, makes that sign-in worth nothing: it passed the
// first step alone.
func TestASignInThatWaitedWhileTheSecondStepWasSwitchedOnIsRefused(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		t.Cleanup(func() { _ = g.st.DeleteUserTOTP(context.Background(), g.email) })
		begun, other := g.newBrowser(), g.newBrowser()
		direct := g.codeFor(g.email, begun.begin())
		page := other.askedOn(g.codeFor(g.email, ""), rigNext)
		g.turnOnTwoStep(g.email)

		begun.sentToSignInWith(begun.arrive(direct, rigNext), "session-handoff-failed")
		other.sentToSignInWith(other.press(signInChoiceContinue, pageTokenOf(t, page), rigNext), signInConfirmFailed)
		if n := g.sessionsOf(g.email); n != 0 {
			t.Fatalf("%d sessions from sign-ins that passed the first step alone", n)
		}
	})
}

// The same look, when it cannot be made, signs nobody in.
func TestAWaitingSignInWhoseSecondStepCannotBeLookedUpIsRefused(t *testing.T) {
	onBothDatabases(t, func(t *testing.T, g *signInRig) {
		b := g.newBrowser()
		code := g.codeFor(g.email, b.begin())
		g.h.Store = &secondStepUnreadable{Store: g.st}
		b.sentToSignInWith(b.arrive(code, rigNext), "backend-error")
		if n := g.sessionsOf(g.email); n != 0 {
			t.Fatalf("%d sessions though the second step could not be looked up", n)
		}
	})
}
