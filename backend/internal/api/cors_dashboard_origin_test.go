package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// corsAllows reports whether the CORS middleware lets a browser on
// origin read the response with its credentials.
func corsAllows(origin string) bool {
	h := CORSMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	r := httptest.NewRequest(http.MethodOptions, "/stats", nil)
	r.Header.Set("Origin", origin)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Header().Get("Access-Control-Allow-Origin") == origin &&
		w.Header().Get("Access-Control-Allow-Credentials") == "true"
}

// A self-hosted dashboard on its own hostname may call the API: the
// origin of MESEDI_DASHBOARD_URL is allowed, written however the
// address is written, and the fixed Cloud and localhost origins stay
// allowed exactly as before. Nothing else is.
func TestTheDashboardsOwnOriginIsAllowed(t *testing.T) {
	t.Cleanup(func() { _ = AllowDashboardOrigin("") })
	fixed := []string{
		"https://mesedi.ai",
		"https://app.mesedi.ai",
		"http://localhost:3000",
		"http://localhost:3001",
		"http://127.0.0.1:3000",
		"https://mesedi-web.example.workers.dev",
	}

	if err := AllowDashboardOrigin(""); err != nil {
		t.Fatal(err)
	}
	for _, o := range fixed {
		if !corsAllows(o) {
			t.Errorf("fixed origin %s is not allowed with no dashboard address", o)
		}
	}
	if corsAllows("https://mesedi.example.com") {
		t.Error("an origin nobody named is allowed")
	}

	for _, c := range []struct{ setting, origin string }{
		{"https://mesedi.example.com", "https://mesedi.example.com"},
		{"https://Mesedi.Example.com:443/app/", "https://mesedi.example.com"},
		{"http://mesedi.internal:3000", "http://mesedi.internal:3000"},
		{"http://mesedi.internal:80", "http://mesedi.internal"},
		{"  https://mesedi.example.com/  ", "https://mesedi.example.com"},
		{"http://[::1]:3000", "http://[::1]:3000"},
	} {
		if err := AllowDashboardOrigin(c.setting); err != nil {
			t.Fatalf("%q: %v", c.setting, err)
		}
		if !corsAllows(c.origin) {
			t.Errorf("dashboard address %q: origin %s is not allowed", c.setting, c.origin)
		}
		for _, o := range fixed {
			if !corsAllows(o) {
				t.Errorf("dashboard address %q: fixed origin %s is no longer allowed", c.setting, o)
			}
		}
		for _, other := range []string{"https://evil.example.com", "https://mesedi.example.com.evil.test", "http://mesedi.example.com:8443", "null"} {
			if other != c.origin && corsAllows(other) {
				t.Errorf("dashboard address %q: unrelated origin %s is allowed", c.setting, other)
			}
		}
	}
}

// An address that names no web origin is refused, and the origin set
// before it is kept.
func TestADashboardAddressThatIsNoOriginIsRefused(t *testing.T) {
	t.Cleanup(func() { _ = AllowDashboardOrigin("") })
	if err := AllowDashboardOrigin("https://mesedi.example.com"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"mesedi.example.com", "ftp://mesedi.example.com", "https://", "https://user@mesedi.example.com", "://x"} {
		if err := AllowDashboardOrigin(bad); err == nil {
			t.Errorf("%q was accepted as a dashboard address", bad)
		}
	}
	if !corsAllows("https://mesedi.example.com") {
		t.Error("a refused address dropped the origin set before it")
	}
}
