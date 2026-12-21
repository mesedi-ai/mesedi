package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The sign-in link check admits only the dashboard server, which sends
// the sign-in secret; a missing, wrong or partly right secret is
// refused before the token is read (outside review round 8, N41).
func TestMagicLinkVerifyAdmitsOnlyTheSigninSecret(t *testing.T) {
	h, _, _ := recordsFixture(t)
	h.SigninSecret = "test-secret"
	for _, tc := range []struct {
		name, secret string
		want         int
	}{
		{"missing", "", http.StatusUnauthorized},
		{"wrong", "other-secret", http.StatusUnauthorized},
		{"a prefix of it", "test-secre", http.StatusUnauthorized},
		{"longer than it", "test-secretx", http.StatusUnauthorized},
		{"right", "test-secret", http.StatusBadRequest}, // past the gate: no token given
	} {
		req := httptest.NewRequest(http.MethodGet, "/magic-link/verify", nil)
		if tc.secret != "" {
			req.Header.Set(signinHeaderSecret, tc.secret)
		}
		rec := httptest.NewRecorder()
		h.HandleMagicLinkVerify(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s secret: got %d, want %d (%s)", tc.name, rec.Code, tc.want, rec.Body.String())
		}
	}
}
