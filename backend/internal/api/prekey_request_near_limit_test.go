package api

// A sign-up or an invite's acceptance that is refused with 413 because
// the request is near the largest this server can check, while the
// text it is charged for apart is short, is told that the request is
// too large and how large a request the server can check with a text
// of that size. It is not told that a name of 6 bytes is too large.

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// signupOf is a sign-up of exactly size bytes whose project name is
// nameBytes long, from an email of its own.
func signupOf(t *testing.T, size, nameBytes int, who string) []byte {
	t.Helper()
	return paddedJSON(t, size, `"email":"`+who+`@example.test","project_name":"`+strings.Repeat("n", nameBytes)+`",`)
}

// At a budget where the memory limit is what bounds a request made
// before there is a key (64 MB, and 192 MB, where that limit is the
// 1 MB every such body is held to), a sign-up with a short name is
// accepted up to a size that depends on the name, and refused above it
// with a 413 that says the sign-up is too large, gives its size and
// the name's, and gives the largest sign-up the server can check with
// a name of that size. The number it gives is exact: a sign-up of that
// size is accepted and one byte more is refused.
func TestASignupTooLargeWithAShortNameIsToldTheLargestSignupThatFits(t *testing.T) {
	for _, c := range []struct {
		mb, nameBytes int
		limit, most   int64
	}{
		{64, 6, 349525, 349507},
		{64, 80, 349525, 349282},
		{64, 1, 349525, 349522},
		{192, 6, 1 << 20, 1048557},
		{192, 80, 1 << 20, 1048332},
	} {
		t.Run(fmt.Sprintf("budget of %d MB and a name of %d bytes", c.mb, c.nameBytes), func(t *testing.T) {
			withUploadMemory(t, c.mb)
			resetTurns(t)
			g := newPreKeyRig(t, true)
			if limit := preKeyBodyMost(); limit != c.limit {
				t.Fatalf("the largest body before there is a key is %d bytes at this budget, want %d", limit, c.limit)
			}
			// The largest sign-up that fits, worked out from the rule:
			// the eighth of the budget, less 73 times the name, over 24.
			if byRule := (int64(c.mb)<<20/8 - int64(c.nameBytes)*73) / 24; byRule != c.most {
				t.Fatalf("by the rule the largest sign-up is %d bytes, want %d", byRule, c.most)
			}
			who := fmt.Sprintf("near%d-%d", c.mb, c.nameBytes)
			before := g.projects()
			for _, size := range []int64{c.limit, c.most + 1} {
				rec := g.post("/signup", signupOf(t, int(size), c.nameBytes, who+"-refused"), true)
				want := fmt.Sprintf("this sign-up is too large for this server to check: it is %d bytes, and with a project "+
					"name of %d bytes the server can check a sign-up of at most %d bytes at its memory budget "+
					"(MESEDI_UPLOAD_MEMORY_MB); send a smaller request", size, c.nameBytes, c.most)
				if rec.Code != http.StatusRequestEntityTooLarge || errorOf(t, rec) != want {
					t.Errorf("a sign-up of %d bytes: answered %d %.400s\nwant 413 %s", size, rec.Code, rec.Body.String(), want)
				}
				if rec.Header().Get("Retry-After") != "" {
					t.Errorf("the refusal tells the sender to try again (Retry-After %q)", rec.Header().Get("Retry-After"))
				}
			}
			if now := g.projects(); now != before {
				t.Errorf("a refused sign-up saved a project: %d projects, %d before", now, before)
			}
			if rec := g.post("/signup", signupOf(t, int(c.most), c.nameBytes, who+"-largest"), true); rec.Code != http.StatusCreated {
				t.Errorf("a sign-up of %d bytes, the size the refusal gives: answered %d %.300s, want 201",
					c.most, rec.Code, rec.Body.String())
			}
		})
	}
}

// A name that is itself large keeps the message about the name: above
// 1024 bytes the name is what the sender has to change.
func TestASignupTooLargeWithALargeNameIsStillToldTheNameIsTooLarge(t *testing.T) {
	withUploadMemory(t, 64)
	resetTurns(t)
	g := newPreKeyRig(t, true)
	const limit = 349525
	rec := g.post("/signup", signupOf(t, limit, preKeyTextOrdinary, "ordinary"), true)
	if want := signupTooLargeToCheck(limit, preKeyTextOrdinary, 346410); rec.Code != http.StatusRequestEntityTooLarge || errorOf(t, rec) != want {
		t.Errorf("a name of %d bytes in a sign-up of %d: answered %d %.400s\nwant 413 %s",
			preKeyTextOrdinary, limit, rec.Code, rec.Body.String(), want)
	}
	rec = g.post("/signup", signupOf(t, limit, preKeyTextOrdinary+1, "large"), true)
	if want := projectNameTooLargeToCheck(preKeyTextOrdinary+1, 0); rec.Code != http.StatusRequestEntityTooLarge || errorOf(t, rec) != want {
		t.Errorf("a name of %d bytes in a sign-up of %d: answered %d %.400s\nwant 413 %s",
			preKeyTextOrdinary+1, limit, rec.Code, rec.Body.String(), want)
	}
	if !strings.HasPrefix(errorOf(t, rec), "the project name is too large for this server to check: it is 1025 bytes, ") {
		t.Errorf("the message about a large name changed: %s", errorOf(t, rec))
	}
}

// At the default budget every body before there is a key is held to
// 1 MB, which leaves 8 MB of the eighth for a name, so a sign-up with a
// short name is never too large to check: it is accepted at 1 MB, and
// only a name that is the large part is refused, with the message
// about the name.
func TestAtTheDefaultBudgetASignupWithAShortNameIsNeverTooLargeToCheck(t *testing.T) {
	withUploadMemory(t, uploadMemoryDefault)
	resetTurns(t)
	g := newPreKeyRig(t, true)
	const size = 1 << 20
	for _, nameBytes := range []int{6, 80} {
		who := fmt.Sprintf("default%d", nameBytes)
		if rec := g.post("/signup", signupOf(t, size, nameBytes, who), true); rec.Code != http.StatusCreated {
			t.Errorf("a 1 MB sign-up with a name of %d bytes: answered %d %.300s, want 201", nameBytes, rec.Code, rec.Body.String())
		}
	}
	const most = 114912
	rec := g.post("/signup", signupOf(t, size, most+1, "defaultlarge"), true)
	if want := projectNameTooLargeToCheck(most+1, most); rec.Code != http.StatusRequestEntityTooLarge || errorOf(t, rec) != want {
		t.Errorf("a 1 MB sign-up with a name of %d bytes: answered %d %.400s\nwant 413 %s", most+1, rec.Code, rec.Body.String(), want)
	}
	// No request this small is ever given a size to shrink to.
	if got := projectNameTooLarge.message(size, 6, most); got != projectNameTooLargeToCheck(6, most) {
		t.Errorf("with no smaller sign-up to name, the message is %s", got)
	}
}

// An invite's acceptance that names a field the route does not have is
// charged for the message naming it. Near the limit at a budget of
// 64 MB that message does not fit however short the field's name is,
// and the 413 says the request is too large and gives the largest that
// can be checked; at that size the acceptance gets the ordinary 400
// naming the field.
func TestAnAcceptanceTooLargeWithAShortUnknownFieldIsToldTheLargestRequestThatFits(t *testing.T) {
	withUploadMemory(t, 64)
	resetTurns(t)
	g := newPreKeyRig(t, true)
	route := g.everyRoute(0)[6]
	if route.name != "invite acceptance" {
		t.Fatalf("route 6 is %s", route.name)
	}
	const limit = 349525
	const naming = `invalid JSON: json: unknown field "extra"`
	most := (int64(64)<<20/8 - int64(len(naming))*73) / 24
	object := `{"email":"invitee0@example.test","extra":1}`
	for _, size := range []int64{limit, most + 1} {
		rec := g.post(route.path, spacedJSON(int(size), object), true)
		want := fmt.Sprintf("invalid JSON: the request names a field this route does not have, and the request is too large "+
			"for this server to say which: it is %d bytes, and with the %d bytes of the message naming that field the server "+
			"can check a request of at most %d bytes at its memory budget (MESEDI_UPLOAD_MEMORY_MB); send only the email field",
			size, len(naming), most)
		if rec.Code != http.StatusRequestEntityTooLarge || errorOf(t, rec) != want {
			t.Errorf("an acceptance of %d bytes with a short unknown field: answered %d %.400s\nwant 413 %s",
				size, rec.Code, rec.Body.String(), want)
		}
	}
	if rec := g.post(route.path, spacedJSON(int(most), object), true); rec.Code != http.StatusBadRequest || errorOf(t, rec) != naming {
		t.Errorf("an acceptance of %d bytes, the size the refusal gives: answered %d %.300s, want 400 %s",
			most, rec.Code, rec.Body.String(), naming)
	}
}
