package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"mesedi/backend/internal/dlp"
	"mesedi/backend/internal/mail"
	"mesedi/backend/internal/store"
)

const preKeySigninSecret = "signin-secret-for-the-test"

// countingMailer counts the mail a request causes.
type countingMailer struct {
	mail.NoopMailer
	sent atomic.Int64
}

func (m *countingMailer) SendWelcome(context.Context, mail.WelcomeInput) error {
	m.sent.Add(1)
	return nil
}

func (m *countingMailer) SendMagicLink(context.Context, mail.MagicLinkInput) error {
	m.sent.Add(1)
	return nil
}

// preKeyRequestsSent numbers every request these tests send, so that
// each comes from an address of its own however often a test runs: the
// limits on requests from one address outlive a test.
var preKeyRequestsSent atomic.Int64

// preKeyRig serves the routes reached before there is a key through
// the chain the server puts them behind (NewPublicChain), with the
// built-in secret rules a server runs with.
type preKeyRig struct {
	t     *testing.T
	c     *chainHarness
	mail  *countingMailer
	chain http.Handler
	// charged is what the last request's account held when its handler
	// returned: everything the request was charged, since nothing is
	// given back before it is answered. 0 when no handler ran.
	charged int64
}

// newPreKeyRig builds the chain of a SQLite server, or, with postgres
// set, of a Postgres server, whose chain also checks the text of each
// body as it is read. The handlers keep an in-memory database either
// way.
func newPreKeyRig(t *testing.T, postgres bool) *preKeyRig {
	t.Helper()
	c := newChainHarness(t)
	scanner, err := dlp.NewScanner(nil)
	if err != nil {
		t.Fatal(err)
	}
	c.h.DLPScanner = scanner
	m := &countingMailer{}
	c.h.Mailer = m
	c.h.SigninSecret = preKeySigninSecret
	c.h.TOTPEncryptionKey = bytes.Repeat([]byte{7}, 32)
	c.h.Stripe = StripeConfig{SecretKey: "sk_test_x", WebhookSecret: "whsec_for_the_test", TeamPriceID: "price_x"}
	mux := http.NewServeMux()
	c.h.RegisterPublicRoutes(mux)
	var st store.Store = c.st
	if postgres {
		st = (*store.PostgresStore)(nil)
	}
	g := &preKeyRig{t: t, c: c, mail: m}
	g.chain = NewPublicChain(quietLogger(), st)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r)
		if a := requestMemAccount(r.Context()); a != nil {
			uploadMemory.mu.Lock()
			g.charged = a.held
			uploadMemory.mu.Unlock()
		}
	}))
	return g
}

// post sends one request from an address of its own, and checks that
// whatever the request held from the memory budget was given back.
// declared false sends the body with no declared length, as a chunked
// one arrives.
func (g *preKeyRig) post(path string, body []byte, declared bool) *httptest.ResponseRecorder {
	g.t.Helper()
	held := uploadMemoryHeld(context.Background())
	rec := g.send(path, body, declared)
	if now := uploadMemoryHeld(context.Background()); now != held {
		g.t.Errorf("POST %s with %d bytes: the budget holds %d bytes after the request, %d before it", path, len(body), now, held)
	}
	return rec
}

// send is post without the check, for a test that changes what the
// budget holds while the request is handled.
func (g *preKeyRig) send(path string, body []byte, declared bool) *httptest.ResponseRecorder {
	g.t.Helper()
	rec := httptest.NewRecorder()
	g.serve(rec, path, body, declared)
	return rec
}

// serve handles one request, writing its answer to w.
func (g *preKeyRig) serve(w http.ResponseWriter, path string, body []byte, declared bool) {
	sent := preKeyRequestsSent.Add(1)
	g.charged = 0
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	if !declared {
		req.ContentLength = -1
	}
	req.RemoteAddr = fmt.Sprintf("10.%d.%d.%d:4000", sent>>16&255, sent>>8&255, sent&255)
	req.Header.Set(signinHeaderSecret, preKeySigninSecret)
	req.Header.Set("Stripe-Signature", "t=1,v1=00")
	g.chain.ServeHTTP(w, req)
	g.c.h.DrainDispatches()
}

// errorOf is the message of an error answer.
func errorOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var out struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("answer %d is not JSON: %v: %.200s", rec.Code, err, rec.Body.String())
	}
	return out.Error
}

// projects is how many projects the database holds.
func (g *preKeyRig) projects() int {
	g.t.Helper()
	rows, err := g.c.st.ListAllProjects(context.Background())
	if err != nil {
		g.t.Fatal(err)
	}
	return len(rows)
}

// paddedJSON is a JSON object of exactly size bytes: the fields given,
// each followed by a comma, and the rest in a field no route reads.
func paddedJSON(t *testing.T, size int, fields string) []byte {
	t.Helper()
	open := `{` + fields + `"padding":"`
	if size < len(open)+2 {
		t.Fatalf("%d bytes cannot hold %s", size, fields)
	}
	return []byte(open + strings.Repeat("x", size-len(open)-2) + `"}`)
}

// spacedJSON is object followed by spaces to exactly size bytes, for
// the route that refuses a field it does not have.
func spacedJSON(size int, object string) []byte {
	return []byte(object + strings.Repeat(" ", size-len(object)))
}

// nameJSON is a sign-up of exactly size bytes whose project name is
// unit repeated to fill it.
func nameJSON(size int, email, unit string) (body []byte, name string) {
	open := `{"email":"` + email + `","project_name":"`
	name = strings.Repeat(unit, size/len(unit)+1)[:size-len(open)-2]
	return []byte(open + name + `"}`), name
}

// preKeyRoute is one route with a body, how to build a body of a given
// size for it that the route handles, and the answer that body gets
// whatever its size.
type preKeyRoute struct {
	name string
	path string
	body func(size int) []byte
	want int
}

// everyRoute lists every route with a body reached before there is a
// key. round keeps the accounts and invites of one size apart from the
// next.
func (g *preKeyRig) everyRoute(round int) []preKeyRoute {
	g.t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	owner := fmt.Sprintf("owner%d@example.test", round)
	if err := g.c.st.CreateProject(ctx, &store.Project{ProjectID: fmt.Sprintf("proj_prekey_%d", round), Name: "owned",
		OwnerEmail: owner, Tier: "hobby", CreatedAt: now}); err != nil {
		g.t.Fatal(err)
	}
	org, token := fmt.Sprintf("org_prekey_%d", round), fmt.Sprintf("invitetoken%d", round)
	if err := g.c.st.CreateOrganization(ctx, &store.Organization{OrgID: org, Name: "org", CreatedByUserID: owner,
		CreatedAt: now, UpdatedAt: now}); err != nil {
		g.t.Fatal(err)
	}
	invitee := fmt.Sprintf("invitee%d@example.test", round)
	if err := g.c.st.CreateOrganizationInvite(ctx, &store.OrganizationInvite{InviteID: "inv_" + token, OrgID: org, Email: invitee,
		Role: "read", Token: token, InvitedByUserID: owner, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		g.t.Fatal(err)
	}
	fields := func(f string) func(int) []byte {
		return func(size int) []byte { return paddedJSON(g.t, size, f) }
	}
	return []preKeyRoute{
		{"sign-up", "/signup", fields(fmt.Sprintf(`"email":"new%d@example.test","project_name":"Team %d",`, round, round)), http.StatusCreated},
		{"sign-in", "/signin", fields(`"email":"` + owner + `","source":"magic_link",`), http.StatusCreated},
		{"second sign-in step", "/auth/2fa-verify", fields(`"pending_token":"none","code":"123456",`), http.StatusUnauthorized},
		{"magic link", "/magic-link/start", fields(fmt.Sprintf(`"email":"nobody%d@example.test",`, round)), http.StatusAccepted},
		{"email check", "/api/email-verify/confirm", fields(`"token":"none",`), http.StatusGone},
		{"email check resend", "/api/email-verify/resend", fields(fmt.Sprintf(`"email":"nobody%d@example.test",`, round)), http.StatusAccepted},
		{"invite acceptance", "/invites/" + token + "/accept",
			func(size int) []byte { return spacedJSON(size, `{"email":"`+invitee+`"}`) }, http.StatusOK},
		{"Stripe notice nobody signed", "/billing/webhook", fields(`"id":"evt_1","type":"charge.dispute.created",`), http.StatusBadRequest},
	}
}

// At the default budget a body of up to 1 MB sent before there is a key
// is checked and answered as a small one is, on every such route, on a
// SQLite server and on a Postgres one: never 429 "busy, try again" and
// never 413. One byte over 1 MB is refused for its size.
func TestABodyOfUpToOneMBBeforeThereIsAKeyIsChecked(t *testing.T) {
	withUploadMemory(t, uploadMemoryDefault)
	for _, server := range []struct {
		name     string
		postgres bool
	}{{"SQLite server", false}, {"Postgres server", true}} {
		t.Run(server.name, func(t *testing.T) {
			g := newPreKeyRig(t, server.postgres)
			sizes := []int{200, 102 << 10, 341 << 10, 512 << 10, 900 << 10, 1 << 20}
			for round, size := range sizes {
				for _, q := range g.everyRoute(round) {
					rec := g.post(q.path, q.body(size), true)
					if rec.Code != q.want {
						t.Errorf("%s with a body of %d bytes: answered %d, want %d as for a small body: %.300s",
							q.name, size, rec.Code, q.want, rec.Body.String())
					}
				}
				if _, err := g.c.st.GetMostRecentProjectByOwnerEmail(context.Background(), fmt.Sprintf("new%d@example.test", round)); err != nil {
					t.Errorf("the sign-up of %d bytes saved no project: %v", size, err)
				}
			}
			for _, q := range g.everyRoute(len(sizes)) {
				for _, declared := range []bool{true, false} {
					rec := g.post(q.path, q.body(1<<20+1), declared)
					if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(errorOf(t, rec), "larger than the 1 MB limit") {
						t.Errorf("%s with one byte over 1 MB (length declared: %v): answered %d %.300s, want 413 naming the 1 MB limit",
							q.name, declared, rec.Code, rec.Body.String())
					}
				}
			}
		})
	}
}

// A sign-up whose project name is too large to clean of secrets within
// the memory signed-out requests may hold is refused with 413 and a
// message giving the name's size and the largest that could be checked,
// and nothing of it is saved or sent. The largest name a 1 MB sign-up
// can carry at the default budget is 114912 bytes: that one is cleaned
// and then refused for its length as before, and one byte more is
// refused as too large to check.
func TestASignupNameTooLargeToCheckIsRefusedWithNothingSaved(t *testing.T) {
	withUploadMemory(t, uploadMemoryDefault)
	g := newPreKeyRig(t, true)
	const size = 1 << 20
	const most = 114912
	before := g.projects()
	for unit, text := range map[string]string{"card-like digit groups": "4111 1111 1111 1111 ", "plain text": "costs rose again "} {
		body, name := nameJSON(size, "toolarge@example.test", text)
		rec := g.post("/signup", body, true)
		// The name is counted as it is checked, without the space it
		// may end with.
		want := projectNameTooLargeToCheck(int64(len(strings.TrimSpace(name))), most)
		if rec.Code != http.StatusRequestEntityTooLarge || errorOf(t, rec) != want {
			t.Fatalf("a 1 MB sign-up whose name of %s fills it: answered %d %.400s\nwant 413 %s", unit, rec.Code, rec.Body.String(), want)
		}
		if rec.Header().Get("Retry-After") != "" {
			t.Errorf("the refusal tells the sender to try again (Retry-After %q)", rec.Header().Get("Retry-After"))
		}
	}
	if !strings.Contains(projectNameTooLargeToCheck(1, most), "too large for this server to check") ||
		!strings.Contains(projectNameTooLargeToCheck(1, most), "limited to 80 characters") ||
		!strings.Contains(projectNameTooLargeToCheck(1, most), uploadMemoryEnv) {
		t.Errorf("the message does not say what is wrong and what the limit is: %s", projectNameTooLargeToCheck(1, most))
	}
	if now := g.projects(); now != before {
		t.Errorf("a refused sign-up saved a project: %d projects, %d before", now, before)
	}
	if _, err := g.c.st.GetMostRecentProjectByOwnerEmail(context.Background(), "toolarge@example.test"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a refused sign-up left a project for its email (error %v)", err)
	}
	if n := g.mail.sent.Load(); n != 0 {
		t.Errorf("a refused sign-up sent %d emails", n)
	}

	withName := func(n int) []byte {
		return paddedJSON(t, size, `"email":"edge@example.test","project_name":"`+strings.Repeat("n", n)+`",`)
	}
	if rec := g.post("/signup", withName(most), true); rec.Code != http.StatusBadRequest ||
		errorOf(t, rec) != "project name must be 80 characters or fewer" {
		t.Errorf("a name of %d bytes in a 1 MB sign-up: answered %d %.300s, want it cleaned and then 400 for its length",
			most, rec.Code, rec.Body.String())
	}
	if rec := g.post("/signup", withName(most+1), true); rec.Code != http.StatusRequestEntityTooLarge ||
		errorOf(t, rec) != projectNameTooLargeToCheck(most+1, most) {
		t.Errorf("a name of %d bytes in a 1 MB sign-up: answered %d %.300s, want 413 as too large to check",
			most+1, rec.Code, rec.Body.String())
	}
}

// A sign-up of 300 KB that is all project name, which fitted before the
// name was charged for on its own, is handled as it was: the name is
// cleaned of secrets first and its length checked after. A long name is
// refused for its length; a name that is one long key and a short word
// is accepted once the key is removed, and the removal is noted in the
// project's audit log.
func TestASignupNameThatFitsIsCleanedAndThenHeldTo80Characters(t *testing.T) {
	withUploadMemory(t, uploadMemoryDefault)
	g := newPreKeyRig(t, true)
	const size = 300 << 10
	body, _ := nameJSON(size, "long@example.test", "the quarterly shipping report says costs rose again this month ")
	if rec := g.post("/signup", body, true); rec.Code != http.StatusBadRequest ||
		errorOf(t, rec) != "project name must be 80 characters or fewer" {
		t.Fatalf("a 300 KB name of plain text: answered %d %.300s, want 400 for its length", rec.Code, rec.Body.String())
	}

	open := `{"email":"keyed@example.test","project_name":"`
	tail := ` shipping team"}`
	key := "sk_" + "live_" + strings.Repeat("a1B2c3D4", size)[:size-len(open)-len(tail)-len("sk_live_")]
	rec := g.post("/signup", []byte(open+key+tail), true)
	if rec.Code != http.StatusCreated {
		t.Fatalf("a 300 KB name that is one key and two words: answered %d %.300s, want 201 once the key is removed", rec.Code, rec.Body.String())
	}
	var created SignupResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if len(created.ProjectName) > 80 || !strings.HasSuffix(created.ProjectName, " shipping team") ||
		!strings.Contains(created.ProjectName, "[REDACTED:") || strings.Contains(created.ProjectName, "a1B2c3D4") {
		t.Errorf("the project is named %.120q, want the key replaced by its mark and the two words kept", created.ProjectName)
	}
	entries, err := g.c.st.ListAuditEventsByProject(context.Background(), created.ProjectID, 50)
	if err != nil {
		t.Fatal(err)
	}
	noted := false
	for _, e := range entries {
		if e.Action == "secret_removed" && strings.Contains(e.MetadataJSON, "project_name") {
			noted = true
		}
	}
	if !noted {
		t.Errorf("the audit log of %s does not note the secret removed from the project name: %d entries", created.ProjectID, len(entries))
	}
}

// Every request that fitted in the memory signed-out requests may hold
// before its body and its text were charged for apart still fits, and
// holds no more than it did: every body size up to the largest that
// fitted, with a text of no bytes, of one, of half the body, of all of
// it but one, of all of it, and of three times it (a text can decode
// to more bytes than its body has); and, for the smallest and the
// largest bodies, a text of every size up to the whole body.
func TestEveryRequestThatFittedBeforeStillFits(t *testing.T) {
	for _, mb := range []int{uploadMemoryDefault, 64, 1} {
		t.Run(fmt.Sprintf("budget of %d MB", mb), func(t *testing.T) {
			withUploadMemory(t, mb)
			resetTurns(t)
			allowance := int64(mb) << 20 / signedOutShareDiv
			largest := allowance / (1 + bodyCheckFactor)
			if mb == uploadMemoryDefault && largest != 345921 {
				t.Fatalf("the largest body that fitted at the default budget is %d bytes, want 345921", largest)
			}
			// before holds what such a request held before: its body, and
			// bodyCheckFactor times it. now holds the two parts.
			before := &memAccount{project: partySignedOut, signedOut: true}
			now := &memAccount{project: partySignedOut, signedOut: true}
			defer before.close()
			defer now.close()
			request := func(a *memAccount) *http.Request {
				r := httptest.NewRequest(http.MethodPost, "/signup", nil)
				return r.WithContext(context.WithValue(r.Context(), ctxKeyMemAccount, a))
			}
			beforeReq, nowReq := request(before), request(now)
			fittedBefore := func(n int64) (held int64, ok bool) {
				defer before.close()
				ok = before.take(n) && before.take(bodyCheckCharge(beforeReq, n))
				return before.held, ok
			}
			fitsNow := func(n, text int64) (held int64, ok bool) {
				defer now.close()
				now.preKeyBody = n
				ok = now.take(n) && now.take(bodyCheckCharge(nowReq, n)) && now.take(now.preKeyTextCharge(int(text)))
				return now.held, ok
			}
			check := func(n, text, heldBefore int64) {
				if held, ok := fitsNow(n, text); !ok || held > heldBefore {
					t.Fatalf("a body of %d bytes with a text of %d fitted before holding %d bytes; now it fits: %v, holding %d",
						n, text, heldBefore, ok, held)
				}
			}
			for n := int64(1); n <= largest; n++ {
				heldBefore, ok := fittedBefore(n)
				if !ok {
					t.Fatalf("a body of %d bytes did not fit before, though %d is the largest that did", n, largest)
				}
				for _, text := range []int64{0, 1, n / 2, n - 1, n, 3 * n} {
					check(n, text, heldBefore)
				}
				if n <= 2 || n >= largest-1 {
					for text := int64(0); text <= n; text++ {
						check(n, text, heldBefore)
					}
				}
			}
			if _, ok := fittedBefore(largest + 1); ok {
				t.Errorf("a body of %d bytes fitted before, so %d was not the largest", largest+1, largest)
			}
		})
	}
}

// On a server whose budget is too small to ever check a 1 MB body sent
// before there is a key, such a body is refused with 413 and a message
// naming the largest the server accepts, at once and never with 429
// "busy, try again"; a body of that size or less is checked. At 64 MB
// the limit is 349525 bytes.
func TestABodyThatCouldNeverFitIsRefusedAsTooLargeNotBusy(t *testing.T) {
	withUploadMemory(t, 64)
	g := newPreKeyRig(t, true)
	const most = 349525
	if got := preKeyBodyMost(); got != most {
		t.Fatalf("the largest body before a key at 64 MB is %d bytes, want %d", got, most)
	}
	wantMessage := fmt.Sprintf("request body is larger than the %d byte limit this server's memory budget (%s) sets for a request "+
		"made before there is a key; send a smaller request", most, uploadMemoryEnv)
	for _, q := range g.everyRoute(0) {
		for _, size := range []int{most + 1, 1 << 20} {
			for _, declared := range []bool{true, false} {
				began := time.Now()
				rec := g.post(q.path, q.body(size), declared)
				if rec.Code != http.StatusRequestEntityTooLarge || errorOf(t, rec) != wantMessage {
					t.Errorf("%s with %d bytes at a 64 MB budget (length declared: %v): answered %d %.300s\nwant 413 %s",
						q.name, size, declared, rec.Code, rec.Body.String(), wantMessage)
				}
				if rec.Header().Get("Retry-After") != "" || time.Since(began) > memoryWait/2 {
					t.Errorf("%s with %d bytes was kept waiting %v or told to try again (Retry-After %q)",
						q.name, size, time.Since(began), rec.Header().Get("Retry-After"))
				}
			}
		}
	}
	for round, size := range []int{most - 1000, most} {
		for _, q := range g.everyRoute(round + 1) {
			if q.name == "sign-up" && size == most {
				continue // below: a name needs room of its own
			}
			if rec := g.post(q.path, q.body(size), true); rec.Code != q.want {
				t.Errorf("%s with %d bytes at a 64 MB budget: answered %d %.300s, want %d as for a small body",
					q.name, size, rec.Code, rec.Body.String(), q.want)
			}
		}
	}
	// A sign-up of exactly the largest size leaves no room to check a
	// name: with no name it is accepted, and with one it is refused as
	// too large, with the true figures, not kept waiting. The name is
	// short, so the refusal is about the sign-up's size and gives the
	// largest sign-up that can be checked with a name of 8 bytes.
	if rec := g.post("/signup", paddedJSON(t, most, `"email":"noname@example.test",`), true); rec.Code != http.StatusCreated {
		t.Errorf("a sign-up of %d bytes with no project name: answered %d %.300s, want 201", most, rec.Code, rec.Body.String())
	}
	rec := g.post("/signup", paddedJSON(t, most, `"email":"named@example.test","project_name":"Shipping",`), true)
	if rec.Code != http.StatusRequestEntityTooLarge || errorOf(t, rec) != signupTooLargeToCheck(most, 8, 349501) {
		t.Errorf("a sign-up of %d bytes with a project name: answered %d %.300s\nwant 413 %s",
			most, rec.Code, rec.Body.String(), signupTooLargeToCheck(most, 8, 349501))
	}
}

// With no budget nothing is refused for memory: a 1 MB sign-up that is
// all project name is cleaned and refused for the name's length, as
// before. The 1 MB limit itself still holds.
func TestWithNoBudgetNoRequestBeforeAKeyIsRefusedForMemory(t *testing.T) {
	withUploadMemory(t, 0)
	g := newPreKeyRig(t, true)
	body, _ := nameJSON(1<<20, "nobudget@example.test", "costs rose again ")
	if rec := g.post("/signup", body, true); rec.Code != http.StatusBadRequest ||
		errorOf(t, rec) != "project name must be 80 characters or fewer" {
		t.Errorf("a 1 MB sign-up that is all name with no budget: answered %d %.300s, want 400 for the name's length",
			rec.Code, rec.Body.String())
	}
	for _, q := range g.everyRoute(0) {
		if rec := g.post(q.path, q.body(1<<20), true); rec.Code != q.want {
			t.Errorf("%s with 1 MB and no budget: answered %d %.300s, want %d", q.name, rec.Code, rec.Body.String(), q.want)
		}
	}
	for _, q := range g.everyRoute(1) {
		rec := g.post(q.path, q.body(1<<20+1), true)
		if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(errorOf(t, rec), "larger than the 1 MB limit") {
			t.Errorf("%s with one byte over 1 MB and no budget: answered %d %.300s, want 413 naming the 1 MB limit",
				q.name, rec.Code, rec.Body.String())
		}
	}
}

// A request that fits in the memory signed-out requests may hold, but
// not while other signed-out requests hold it, waits; it is answered
// 429 with Retry-After when the memory does not come in time, and is
// handled when it does. The same for the charge a sign-up's name takes:
// busy is 429, never the 413 of a name that could not fit at all.
func TestARequestBeforeAKeyWaitsWhileOthersHoldTheMemory(t *testing.T) {
	withUploadMemory(t, uploadMemoryDefault)
	resetTurns(t)
	g := newPreKeyRig(t, true)
	allowance := int64(uploadMemoryDefault) << 20 / signedOutShareDiv
	const size = 200 << 10
	const nameSize = 50 << 10
	small := paddedJSON(t, size, `"email":"waits@example.test","project_name":"Waiting team",`)
	named := paddedJSON(t, size, `"email":"named@example.test","project_name":"`+strings.Repeat("n", nameSize)+`",`)
	bodyHolds := int64(size) * (1 + preKeyCheckFactor)
	for _, tc := range []struct {
		name      string
		body      []byte
		othersLet int64 // what the other signed-out requests leave free
		want      int   // the answer once the memory comes
	}{
		{"the body's charge", small, bodyHolds - 1, http.StatusCreated},
		{"the name's charge", named, bodyHolds + nameSize*preKeyTextFactor - 1, http.StatusBadRequest},
	} {
		t.Run(tc.name+" does not come", func(t *testing.T) {
			withMemoryWaits(t, 150*time.Millisecond)
			others := &memAccount{project: partySignedOut, signedOut: true}
			defer others.close()
			if !others.take(allowance - tc.othersLet) {
				t.Fatal("could not hold the memory of the other requests")
			}
			began := time.Now()
			rec := g.post("/signup", tc.body, true)
			if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
				t.Errorf("answered %d (Retry-After %q) %.300s, want 429 with Retry-After",
					rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
			}
			if waited := time.Since(began); waited < 150*time.Millisecond {
				t.Errorf("answered busy after %v, without waiting the 150 ms a request waits for memory", waited)
			}
		})
		t.Run(tc.name+" comes in time", func(t *testing.T) {
			withMemoryWaits(t, 30*time.Second)
			held := uploadMemoryHeld(context.Background())
			others := &memAccount{project: partySignedOut, signedOut: true}
			defer others.close()
			if !others.take(allowance - tc.othersLet) {
				t.Fatal("could not hold the memory of the other requests")
			}
			freed := make(chan struct{}) // max: closed once, when the memory is given back
			go func() {
				defer close(freed)
				time.Sleep(100 * time.Millisecond)
				others.close()
			}()
			rec := g.send("/signup", tc.body, true)
			<-freed
			if rec.Code != tc.want {
				t.Errorf("answered %d %.300s once the memory came, want %d", rec.Code, rec.Body.String(), tc.want)
			}
			if now := uploadMemoryHeld(context.Background()); now != held {
				t.Errorf("the budget holds %d bytes after the request and the others ended, %d before them", now, held)
			}
		})
	}
}

// An invite's acceptance that names a field the route does not have is
// answered with a message quoting the name, cleaned of secrets like
// every error message. The request holds what cleaning it costs: one
// that fitted before is answered as it was, and one whose message is
// too large to clean within the memory signed-out requests may hold is
// refused with 413, the message not cleaned and not sent back.
func TestAnAcceptanceNamingAFieldTooLargeToCheckIsRefused(t *testing.T) {
	withUploadMemory(t, uploadMemoryDefault)
	g := newPreKeyRig(t, true)
	route := g.everyRoute(0)[6]
	if route.name != "invite acceptance" {
		t.Fatalf("route 6 is %s", route.name)
	}
	fieldNamed := func(size int) []byte {
		open := `{"`
		return []byte(open + strings.Repeat("4111 1111 1111 1111 ", size)[:size-len(open)-4] + `":0}`)
	}
	rec := g.post(route.path, fieldNamed(300<<10), true)
	if rec.Code != http.StatusBadRequest || !strings.HasPrefix(errorOf(t, rec), `invalid JSON: json: unknown field "[REDACTED:`) {
		t.Errorf("an acceptance of 300 KB naming one unknown field: answered %d %.200s, want 400 quoting the name cleaned of secrets",
			rec.Code, rec.Body.String())
	}
	const size = 1 << 20
	const most = 114912
	rec = g.post(route.path, fieldNamed(size), true)
	messageSize := int64(len(`invalid JSON: json: unknown field ""`) + size - len(`{"":0}`))
	if want := unknownFieldTooLargeToCheck(messageSize, most); rec.Code != http.StatusRequestEntityTooLarge || errorOf(t, rec) != want {
		t.Errorf("an acceptance of 1 MB naming one unknown field: answered %d %.400s\nwant 413 %s", rec.Code, rec.Body.String(), want)
	}
	if rec.Body.Len() > 1024 {
		t.Errorf("the refusal is %d bytes long; it must not carry the field's name", rec.Body.Len())
	}
	if rec := g.post(route.path, route.body(size), true); rec.Code != route.want {
		t.Errorf("an acceptance of 1 MB with only its email: answered %d %.300s, want %d", rec.Code, rec.Body.String(), route.want)
	}
}

// A signed-out charge that could never fit is refused at once, whoever
// asks for it and however long they would wait, and a handler that
// charges it answers 413, not 429; a charge that fits but for what
// other requests hold is still answered 429 with Retry-After.
func TestASignedOutChargeThatCouldNeverFitIsNotAnsweredBusy(t *testing.T) {
	withUploadMemory(t, 64)
	resetTurns(t)
	withMemoryWaits(t, 150*time.Millisecond)
	allowance := int64(64) << 20 / signedOutShareDiv
	charge := func(first, second int64) (*httptest.ResponseRecorder, bool, time.Duration) {
		a := &memAccount{project: partySignedOut, signedOut: true}
		defer a.close()
		r := httptest.NewRequest(http.MethodPost, "/signup", nil)
		r = r.WithContext(context.WithValue(r.Context(), ctxKeyMemAccount, a))
		rec := httptest.NewRecorder()
		if !holdRequestMemory(rec, r, first) {
			t.Fatalf("a first charge of %d bytes was refused: %d", first, rec.Code)
		}
		began := time.Now()
		ok := holdRequestMemory(rec, r, second)
		return rec, ok, time.Since(began)
	}
	if _, ok, _ := charge(allowance/2, allowance/2); !ok {
		t.Error("two charges that together are the whole allowance were refused")
	}
	for _, c := range []struct{ first, second int64 }{{0, allowance + 1}, {allowance / 2, allowance/2 + 1}} {
		rec, ok, took := charge(c.first, c.second)
		if ok || rec.Code != http.StatusRequestEntityTooLarge || rec.Header().Get("Retry-After") != "" ||
			!strings.Contains(rec.Body.String(), "an eighth of its memory budget") {
			t.Errorf("a charge of %d bytes on top of %d, which can never fit in %d: taken %v, answered %d (Retry-After %q) %s",
				c.second, c.first, allowance, ok, rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
		}
		if took > 100*time.Millisecond {
			t.Errorf("the refusal took %v; a charge that can never fit must not wait", took)
		}
	}
	others := &memAccount{project: partySignedOut, signedOut: true}
	defer others.close()
	if !others.take(allowance / 2) {
		t.Fatal("could not hold the memory of the other requests")
	}
	rec, ok, took := charge(0, allowance/2+1)
	if ok || rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Errorf("a charge that fits but for what others hold: taken %v, answered %d (Retry-After %q), want 429 with Retry-After",
			ok, rec.Code, rec.Header().Get("Retry-After"))
	}
	if took < 150*time.Millisecond {
		t.Errorf("answered busy after %v, without waiting for the memory", took)
	}
}

// Only a request made before there is a key is charged at the smaller
// factor: a signed-in project's body and an operator's still hold
// bodyCheckFactor times their size behind the same middleware.
func TestOnlyARequestBeforeAKeyIsChargedAtItsOwnFactor(t *testing.T) {
	withUploadMemory(t, uploadMemoryDefault)
	resetTurns(t)
	const size = 100 << 10
	var held int64
	var body int64
	seen := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a := requestMemAccount(r.Context())
		uploadMemory.mu.Lock()
		held, body = a.held, a.preKeyBody
		uploadMemory.mu.Unlock()
	})
	limited := RequestBodyLimit(PublicRequestBodyLimit, quietLogger())(seen)
	for _, tc := range []struct {
		name     string
		path     string
		ctx      context.Context
		wantHeld int64
		wantBody int64
	}{
		{"before a key", "/signup", context.Background(), size * (1 + preKeyCheckFactor), size},
		{"a project", "/signup", withProjectID(context.Background(), "proj_factor"), size * (1 + bodyCheckFactor), 0},
		{"the operator", "/signup", context.WithValue(context.Background(), ctxKeyAdminAuthMethod, AdminAuthMethodLegacyToken),
			size * (1 + bodyCheckFactor), 0},
	} {
		held, body = -1, -1
		req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(make([]byte, size))).WithContext(tc.ctx)
		limited.ServeHTTP(httptest.NewRecorder(), req)
		if held != tc.wantHeld || body != tc.wantBody {
			t.Errorf("%s: a body of %d bytes holds %d (counted before a key: %d bytes), want %d (%d)",
				tc.name, size, held, body, tc.wantHeld, tc.wantBody)
		}
	}
	if preKeyCheckFactor != 23 || preKeyTextFactor != 73 || 1+preKeyCheckFactor+preKeyTextFactor != 1+bodyCheckFactor {
		t.Errorf("the two parts are %d and %d times, want 23 and 73, together what a body held before (%d)",
			preKeyCheckFactor, preKeyTextFactor, bodyCheckFactor)
	}
}
