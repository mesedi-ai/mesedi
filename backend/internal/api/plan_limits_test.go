package api

// A server that takes no payments applies no plan limits: no run
// quota or billing cap, no retention cap, no retention window on a new
// project, no gate or monthly count on AI explanations, no Team-only
// invites, audit log or request record, and the highest caps on
// detector settings. A server with payments set up applies them as
// Mesedi Cloud does. Each test checks both.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"mesedi/backend/internal/anthropic"
	"mesedi/backend/internal/mail"
	"mesedi/backend/internal/store"
)

// takesPayments is the Stripe setup of a server that takes payments,
// for tests of Mesedi Cloud's plan limits. The values are
// placeholders: no test reaches Stripe with them.
var takesPayments = StripeConfig{SecretKey: "placeholder", WebhookSecret: "placeholder", TeamPriceID: "placeholder"}

func TestNoRunQuotaWithoutPayments(t *testing.T) {
	const projectID = "proj_plan_quota"
	h, st := newHandlerCoverageHarness(t, projectID)
	// A Hobby project with no card, far past its included runs.
	h.Store = &pastCapStore{Store: st}

	if rec := createRun(t, h, projectID, `{"execution_id":"past-quota","status":"started"}`); rec.Code != http.StatusOK {
		t.Fatalf("a run past the quota on a server without payments: %d %s, want 200", rec.Code, rec.Body.String())
	}
	billing := func() BillingStatusResponse {
		t.Helper()
		rec := httptest.NewRecorder()
		h.HandleGetBilling(rec, coverageRequest("GET", "/billing", "", projectID))
		if rec.Code != http.StatusOK {
			t.Fatalf("billing status: %d %s", rec.Code, rec.Body.String())
		}
		var got BillingStatusResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := billing(); got.PlanLimits || got.IncludedExecutions != 0 || got.OveragePricePerExecution != 0 ||
		got.OverageCostThisPeriodUSD != 0 || got.EffectiveCapUSD != 0 {
		t.Fatalf("billing status on a server without payments: %+v; want no plan limits and no quota", got)
	}

	h.Stripe = takesPayments
	if rec := createRun(t, h, projectID, `{"execution_id":"past-quota-paid","status":"started"}`); rec.Code != http.StatusPaymentRequired {
		t.Fatalf("a run past the quota on a server with payments: %d, want 402", rec.Code)
	}
	if got := billing(); !got.PlanLimits || got.IncludedExecutions == 0 || got.OverageCostThisPeriodUSD == 0 {
		t.Fatalf("billing status with payments: %+v; want plan limits and the quota", got)
	}
}

func TestNoRetentionCapWithoutPayments(t *testing.T) {
	const projectID = "proj_plan_retention"
	h, _ := newHandlerCoverageHarness(t, projectID)
	do := func(fn http.HandlerFunc, method, body string) (int, string) {
		rec := httptest.NewRecorder()
		fn(rec, coverageRequest(method, "/me/retention", body, projectID))
		return rec.Code, rec.Body.String()
	}
	if code, body := do(h.HandleGetRetention, "GET", ""); code != http.StatusOK ||
		!strings.Contains(body, `"allow_indefinite":true`) || !strings.Contains(body, `"max_days":3650`) {
		t.Fatalf("retention caps without payments: %d %s; want indefinite allowed", code, body)
	}
	for _, body := range []string{`{"retention_days":365}`, `{"is_indefinite":true}`} {
		if code, resp := do(h.HandleSetRetention, "PUT", body); code != http.StatusOK {
			t.Fatalf("set %s without payments: %d %s, want 200", body, code, resp)
		}
	}

	h.Stripe = takesPayments
	for _, body := range []string{`{"retention_days":365}`, `{"is_indefinite":true}`} {
		if code, _ := do(h.HandleSetRetention, "PUT", body); code != http.StatusForbidden {
			t.Fatalf("set %s with payments on Hobby: %d, want 403", body, code)
		}
	}
}

func TestSignupSetsNoRetentionWindowWithoutPayments(t *testing.T) {
	t.Setenv("MESEDI_DISABLE_SIGNUP_RATE_LIMIT", "1")
	st, err := store.OpenSQLite(":memory:", quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := &Handlers{Logger: quietLogger(), Store: st, HaltSubs: NewHaltSubscribers(), Mailer: mail.NoopMailer{Logger: quietLogger()}}
	t.Cleanup(h.DrainDispatches)
	signup := func(email string) *int {
		t.Helper()
		rec := httptest.NewRecorder()
		h.HandleSignup(rec, httptest.NewRequest("POST", "/signup", strings.NewReader(`{"email":"`+email+`"}`)))
		if rec.Code != http.StatusCreated {
			t.Fatalf("signup: %d %s", rec.Code, rec.Body.String())
		}
		var got SignupResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		days, err := st.GetProjectRetentionDays(context.Background(), got.ProjectID)
		if err != nil {
			t.Fatal(err)
		}
		return days
	}
	if days := signup("free@example.test"); days != nil {
		t.Fatalf("a new project on a server without payments is deleted after %d days; want kept", *days)
	}
	h.Stripe = takesPayments
	if days := signup("paid@example.test"); days == nil || *days != HobbyDefaultRetentionDays {
		t.Fatalf("a new project on a server with payments: retention %v; want %d days", days, HobbyDefaultRetentionDays)
	}
}

func TestAIExplanationsAreNotGatedWithoutPayments(t *testing.T) {
	// The model answers with an error, so a request that passes the
	// gates ends there; what is counted is whether it got that far.
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"test"}}`))
	}))
	t.Cleanup(model.Close)

	for _, tc := range []struct {
		name  string
		tier  string
		count int
	}{
		{"Hobby with no card", TierHobby, 0},
		{"Hobby past its monthly count", TierHobby, HobbyAIAnalysisLimit},
		{"Team past its monthly count with no card", TierTeam, TeamAIAnalysisLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &stubAnalyzeStore{
				project:         newAnalyzeStubProject(tc.tier, tc.tier == TierHobby && tc.count > 0),
				failureGroup:    newAnalyzeStubGroup(),
				aiAnalysesCount: tc.count,
			}
			h := &Handlers{Store: st, Anthropic: anthropic.New("placeholder", model.URL, ""), Logger: quietLogger()}
			before := calls.Load()
			if rec := callAnalyzeHandler(t, h, "proj_test", "fg_test"); rec.Code == http.StatusPaymentRequired ||
				rec.Code == http.StatusTooManyRequests || calls.Load() != before+1 {
				t.Fatalf("without payments: %d %s, model called %d times; want the request to reach the model",
					rec.Code, rec.Body.String(), calls.Load()-before)
			}

			h.Stripe = takesPayments
			before = calls.Load()
			if rec := callAnalyzeHandler(t, h, "proj_test", "fg_test"); (rec.Code != http.StatusPaymentRequired &&
				rec.Code != http.StatusTooManyRequests) || calls.Load() != before {
				t.Fatalf("with payments: %d %s; want refused before the model", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestAIExplanationUsageCountsNothingWithoutPayments(t *testing.T) {
	st := &stubAIUsageStore{project: &store.Project{ProjectID: "proj_usage", Tier: TierHobby}}
	h := &Handlers{Store: st}
	usage := func() AIAnalysesUsageResponse {
		t.Helper()
		req := httptest.NewRequest("GET", "/billing/ai-analyses-usage", nil)
		req = req.WithContext(context.WithValue(req.Context(), ctxKeyProjectID, "proj_usage"))
		rec := httptest.NewRecorder()
		h.HandleGetAIAnalysesUsage(rec, req)
		var got AIAnalysesUsageResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := usage(); got.Applicable || got.Limit != 0 || got.PricePerAnalysisUSD != nil {
		t.Fatalf("usage without payments: %+v; want no limit and no price", got)
	}
	h.Stripe = takesPayments
	if got := usage(); !got.Applicable || got.Limit == 0 || got.PricePerAnalysisUSD == nil {
		t.Fatalf("usage with payments: %+v; want the Hobby limit and price", got)
	}
}

func TestTeamInvitesOnEveryTierWithoutPayments(t *testing.T) {
	const (
		projectID = "proj-plan-invite"
		actor     = "admin@example.com"
		orgID     = "org-plan-invite"
	)
	s := teamCaptureSetup(t, projectID, actor, orgID)
	s.project.Tier = TierHobby
	h := newCaptureHandlers(s)
	invite := func(email string) int {
		r := newJSONRequest(t, http.MethodPost, "/me/team/invites", projectID, actor, map[string]any{
			"email": email,
			"role":  "write",
		})
		w := httptest.NewRecorder()
		h.HandleCreateInvite(w, r)
		return w.Code
	}
	if code := invite("free@example.com"); code != http.StatusOK {
		t.Fatalf("a Hobby invite on a server without payments: %d, want 200", code)
	}
	h.Stripe = takesPayments
	if code := invite("paid@example.com"); code != http.StatusPaymentRequired {
		t.Fatalf("a Hobby invite on a server with payments: %d, want 402", code)
	}
}

func TestAuditLogOnEveryTierWithoutPayments(t *testing.T) {
	s := &stubAuditStore{projectTier: TierHobby}
	h := &Handlers{Store: s, Logger: quietLogger()}
	list := func() int {
		r := httptest.NewRequest(http.MethodGet, "/audit-log", nil)
		r = r.WithContext(withProjectID(r.Context(), "proj-hobby"))
		w := httptest.NewRecorder()
		h.HandleListAuditEvents(w, r)
		return w.Code
	}
	if code := list(); code != http.StatusOK {
		t.Fatalf("the audit log of a Hobby project without payments: %d, want 200", code)
	}
	h.Stripe = takesPayments
	if code := list(); code != http.StatusPaymentRequired {
		t.Fatalf("the audit log of a Hobby project with payments: %d, want 402", code)
	}
}

func TestRequestRecordOnEveryTierWithoutPayments(t *testing.T) {
	for _, noPlanLimits := range []bool{true, false} {
		st := openRolesStore(t) // a Hobby project
		h := &Handlers{Logger: quietLogger(), Store: st, HaltSubs: NewHaltSubscribers()}
		t.Cleanup(h.DrainDispatches)
		mux := http.NewServeMux()
		h.RegisterRoutes(mux)
		rl := &RequestLogger{Store: st, Logger: quietLogger(), NoPlanLimits: noPlanLimits}
		private := rl.Middleware(NewAuthChain(quietLogger(), st, nil)(mux))
		raw := mintRoleKey(t, st, apiKeyRoleAdmin)
		req := httptest.NewRequest("GET", "/executions?limit=1", nil)
		req.Header.Set("Authorization", "Bearer "+raw)
		private.ServeHTTP(httptest.NewRecorder(), req)

		keys, err := st.ListAPIKeysForProject(context.Background(), "proj_roles")
		if err != nil || len(keys) != 1 {
			t.Fatalf("%d keys, %v", len(keys), err)
		}
		rows, err := st.ListRequestLog(context.Background(), store.RequestLogFilter{APIKeyID: keys[0].KeyID})
		if err != nil {
			t.Fatal(err)
		}
		if want := map[bool]int{true: 1, false: 0}[noPlanLimits]; len(rows) != want {
			t.Fatalf("no plan limits %v: %d request records for a Hobby project, want %d", noPlanLimits, len(rows), want)
		}
	}
}

func TestDetectorSettingsGetTheHighestCapsWithoutPayments(t *testing.T) {
	const projectID = "proj_plan_caps"
	h, _ := newHandlerCoverageHarness(t, projectID)
	put := func(fn http.HandlerFunc, target, body string) (int, string) {
		rec := httptest.NewRecorder()
		r := coverageRequest("PUT", target, body, projectID)
		if strings.HasPrefix(target, "/me/detector-thresholds/") {
			r.SetPathValue("detector", "token_waste")
			r.SetPathValue("threshold_key", "prefix_window_chars")
		}
		fn(rec, r)
		return rec.Code, rec.Body.String()
	}
	// Each value is over the Hobby cap and within the hand-sold one.
	settings := []struct {
		fn     http.HandlerFunc
		target string
		body   string
	}{
		{h.HandleSetTimeBudgetConfig, "/me/time-budget-config", `{"threshold_ms":3600000}`},
		{h.HandleSetToolReturnValueConfig, "/me/tool-return-value-config", `{"max_bytes":1048576}`},
		{h.HandleSetDetectorThreshold, "/me/detector-thresholds/token_waste/prefix_window_chars", `{"value":65536}`},
	}
	for _, s := range settings {
		if code, body := put(s.fn, s.target, s.body); code != http.StatusOK {
			t.Fatalf("%s %s without payments: %d %s, want 200", s.target, s.body, code, body)
		}
	}
	// The caps shown are the ones applied.
	for _, g := range []struct {
		fn         http.HandlerFunc
		target     string
		key        string
		wantMaxCap float64
	}{
		{h.HandleGetTimeBudgetConfig, "/me/time-budget-config", "max_ms_for_tier", 86_400_000},
		{h.HandleGetToolReturnValueConfig, "/me/tool-return-value-config", "max_bytes_for_tier", 1 << 20},
	} {
		rec := httptest.NewRecorder()
		g.fn(rec, coverageRequest("GET", g.target, "", projectID))
		if got := decodeCoverageBody(t, rec); got[g.key] != g.wantMaxCap {
			t.Fatalf("%s without payments shows %s = %v, want %v", g.target, g.key, got[g.key], g.wantMaxCap)
		}
	}
	// What was saved is read back as saved, not put back to the default
	// for being over a plan cap: one setting, then the detector's list.
	rec := httptest.NewRecorder()
	r := coverageRequest("GET", "/me/detector-thresholds/token_waste/prefix_window_chars", "", projectID)
	r.SetPathValue("detector", "token_waste")
	r.SetPathValue("threshold_key", "prefix_window_chars")
	h.HandleGetDetectorThreshold(rec, r)
	if got := decodeCoverageBody(t, rec); got["value"] != float64(65536) || got["is_default"] != false {
		t.Fatalf("the saved prefix window without payments reads back as %v", got)
	}
	rec = httptest.NewRecorder()
	r = coverageRequest("GET", "/me/detector-thresholds/token_waste", "", projectID)
	r.SetPathValue("detector", "token_waste")
	h.HandleListDetectorThresholds(rec, r)
	var listed struct {
		Thresholds []map[string]any `json:"thresholds"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range listed.Thresholds {
		if item["threshold_key"] == "prefix_window_chars" {
			found = item["value"] == float64(65536) && item["is_default"] == false
		}
	}
	if !found {
		t.Fatalf("the saved prefix window without payments is listed as %s", rec.Body.String())
	}

	h.Stripe = takesPayments
	for _, s := range settings {
		if code, _ := put(s.fn, s.target, s.body); code != http.StatusBadRequest {
			t.Fatalf("%s %s with payments on Hobby: %d, want 400", s.target, s.body, code)
		}
	}
}

func TestADowngradeClampsNoRetentionWithoutPayments(t *testing.T) {
	for _, payments := range []bool{false, true} {
		const projectID = "p1"
		s := &stubCascadeStore{
			retentionByProject: map[string]*int{projectID: nil}, // indefinite
			projectByID: map[string]*store.Project{
				projectID: {ProjectID: projectID, Name: "test-project", OwnerEmail: "owner@example.com"},
			},
		}
		h := &Handlers{Store: s, Mailer: &stubClampMailer{}, Logger: quietLogger()}
		if payments {
			h.Stripe = takesPayments
		}
		if err := h.applyTierChangeCascade(context.Background(), projectID, "owner@example.com", TierProduction, TierHobby); err != nil {
			t.Fatal(err)
		}
		if want := map[bool]int{false: 0, true: 1}[payments]; s.setCalls != want {
			t.Fatalf("payments %v: %d retention clamps on a downgrade, want %d", payments, s.setCalls, want)
		}
	}
}
