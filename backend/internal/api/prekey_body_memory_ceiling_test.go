//go:build !race

package api

// Measured against the race detector's own memory this would say
// nothing, so it runs only without it.

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// The text shapes that cost the most to check for secrets or to decode,
// and plain text for comparison. The key shapes are put together here
// so that no line of this file holds one.
var preKeyCostlyText = map[string]string{ // max: the shapes below
	"plain text":        "the quarterly shipping report says costs rose again this month ",
	"digit groups":      "4111 1111 1111 1111 ",
	"private key heads": "-----BEGIN " + `PRIVATE KEY-----\n`,
	"percent-encoding":  "%41",
	"escaped letters":   `\u0041`,
	"upper case":        "ABCDEFGH",
	"spaces":            " ",
	"email-like":        "ana@example.test ",
	"key shapes":        "AKIA" + "IOSFODNN7EXAMPLE sk_" + "live_4eC39HqLyjWDarjtT1zdp7dc ghp" + "_16C7e42F292c6912E7710c838347Ae178B4a ",
}

// fill is unit repeated to exactly n bytes.
func fill(unit string, n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat(unit, n/len(unit)+1)[:n]
}

// fieldJSON is a JSON object of exactly size bytes: the fields given,
// then one field holding unit repeated to fill it.
func fieldJSON(size int, rest, field, unit string) []byte {
	open := `{` + rest + `"` + field + `":"`
	return []byte(open + fill(unit, size-len(open)-2) + `"}`)
}

// preKeyCeilingCase is one request and the least it must be charged.
type preKeyCeilingCase struct {
	name string
	path string
	body []byte
}

// costlyBodies lists, for every route with a body reached before there
// is a key, a body of size bytes of every shape found costly: each text
// shape filling each field the route reads, and the JSON shapes that
// cost the most to decode whatever the fields.
func costlyBodies(size int) []preKeyCeilingCase {
	var out []preKeyCeilingCase
	routes := []struct {
		name, path string
		fields     []string // each as "rest|field"
	}{
		{"sign-up", "/signup", []string{`|email`, `"email":"ana@example.test",|project_name`}},
		{"sign-in", "/signin", []string{`"source":"magic_link",|email`, `"email":"ana@example.test",|source`}},
		{"second sign-in step", "/auth/2fa-verify", []string{`"code":"123456",|pending_token`, `"pending_token":"none",|code`}},
		{"magic link", "/magic-link/start", []string{`|email`}},
		{"email check", "/api/email-verify/confirm", []string{`|token`}},
		{"email check resend", "/api/email-verify/resend", []string{`|email`}},
		{"invite acceptance", "/invites/none/accept", []string{`|email`}},
		{"Stripe notice nobody signed", "/billing/webhook", []string{`"type":"charge.dispute.created",|id`}},
	}
	for _, route := range routes {
		for _, f := range route.fields {
			rest, field, _ := strings.Cut(f, "|")
			for shape, unit := range preKeyCostlyText {
				out = append(out, preKeyCeilingCase{route.name + ", " + field + " of " + shape, route.path, fieldJSON(size, rest, field, unit)})
			}
			out = append(out, preKeyCeilingCase{route.name + ", " + field + " a valid address", route.path,
				[]byte(`{` + rest + `"` + field + `":"` + fill("a", size-len(rest)-len(field)-len(`{"":"@example.test"}`)) + `@example.test"}`)})
		}
		for shape, body := range map[string]string{ // max: the shapes below
			"nested arrays":                           fill("[", size),
			"an array of zeros":                       "[" + fill("0,", size-3) + "0]",
			"many small fields":                       "{" + fill(`"a":0,`, size-7) + `"a":0}`,
			"one large field":                         string(fieldJSON(size, "", "unknown", "x")),
			"spaces then an object":                   fill(" ", size-2) + "{}",
			"a number for a text":                     `{"email":` + fill("1", size-len(`{"email":}`)) + `}`,
			"a field name of plain text filling it":   `{"` + fill("costs rose again ", size-len(`{"":0}`)) + `":0}`,
			"a field name of digit groups filling it": `{"` + fill("4111 1111 1111 1111 ", size-len(`{"":0}`)) + `":0}`,
			"a field name of key shapes filling it":   `{"` + fill(preKeyCostlyText["key shapes"], size-len(`{"":0}`)) + `":0}`,
		} {
			out = append(out, preKeyCeilingCase{route.name + ", " + shape, route.path, []byte(body)})
		}
	}
	return out
}

// What a request made before there is a key is charged covers the
// memory it really uses: the heap's peak rise while it is handled, on
// the chain of a Postgres server, stays at or under what its account
// held when its handler returned.
//
//   - A 1 MB body of every costly shape on every route, charged 24
//     times its size. The costliest is an invite's acceptance that
//     names one field of 1 MB: decoding it, before it is refused, has
//     measured up to 21.9 times its size.
//   - A sign-up of 1 MB whose project name is 16 KB, 64 KB and 110 KB of
//     each costly text, which is cleaned of secrets whole and charged
//     73 times its size more.
//   - A sign-up that is all project name, or an acceptance that is all
//     one field name, of 341 KB and of 1 MB: refused as too large to
//     check, or checked when its escapes decode to few enough bytes.
//
// A path that starts using more than it is charged fails here.
//
// Two kinds of request are measured and logged here without being held
// to their charge, because the charge is known not to cover them:
//
//   - A request that is all one text checked for secrets and that
//     fitted before the text was charged for apart, here 200 KB and
//     345921 bytes (about 338 KB, the largest that fits when the text
//     decodes to as many bytes as the body). It holds exactly what it
//     held then, its body and bodyCheckFactor times it, and that cannot
//     rise without refusing a request that fitted. The peak for the
//     same request has measured from two thirds of that to four tenths
//     above it, depending on when the collector last ran.
//   - A refused acceptance of 341 KB. Every answer costs about 1.4 MB
//     whatever the request's size, which no charge that follows the
//     size covers in a small request; with it this one has measured up
//     to 8.35 MB against the 7.99 MB it holds.
func TestARequestBeforeAKeyIsChargedForTheMemoryItUses(t *testing.T) {
	withUploadMemory(t, uploadMemoryDefault)
	g := newPreKeyRig(t, true)
	run := func(name, path string, body []byte) (peak int64, code int) {
		t.Helper()
		w := &discardWriter{header: http.Header{}}
		peak = heapPeak(func() { g.serve(w, path, body, true) })
		if code = w.code; code == 0 {
			code = http.StatusOK
		}
		t.Logf("%s (%d bytes): %d, peak %.2f MB, charged %.2f MB", name, len(body), code,
			float64(peak)/(1<<20), float64(g.charged)/(1<<20))
		if code == http.StatusTooManyRequests {
			t.Errorf("%s (%d bytes) was answered 429", name, len(body))
		}
		return peak, code
	}
	measure := func(name, path string, body []byte, want ...int) {
		t.Helper()
		peak, code := run(name, path, body)
		if peak > g.charged {
			t.Errorf("%s (%d bytes) used %d bytes at its peak, more than the %d it was charged", name, len(body), peak, g.charged)
		}
		if len(want) > 0 && code != want[0] {
			t.Errorf("%s (%d bytes) was answered %d, want %d", name, len(body), code, want[0])
		}
	}
	const mb = 1 << 20
	for _, c := range costlyBodies(mb) {
		if len(c.body) != mb {
			t.Fatalf("%s: built %d bytes, want %d", c.name, len(c.body), mb)
		}
		measure(c.name, c.path, c.body)
		// The body's own charge, and for an acceptance that is not
		// JSON the little its error message is charged.
		if most := int64(mb * (1 + preKeyCheckFactor)); g.charged < most || g.charged >= most+mb/100 {
			t.Errorf("%s: a 1 MB body was charged %d bytes, want %d times its size", c.name, g.charged, 1+preKeyCheckFactor)
		}
	}

	nameShapes := []string{"digit groups", "private key heads", "key shapes", "percent-encoding", "plain text"}
	for _, shape := range nameShapes {
		for _, nameSize := range []int{16 << 10, 64 << 10, 110 << 10} {
			rest := `"email":"ana@example.test","project_name":"` + fill(preKeyCostlyText[shape], nameSize-1) + `x",`
			measure(fmt.Sprintf("sign-up of 1 MB, a %d KB name of %s", nameSize>>10, shape), "/signup",
				fieldJSON(mb, rest, "unknown", "x"), http.StatusBadRequest)
		}
	}

	const largest = 345921
	allName := func(size int, shape string) []byte {
		return fieldJSON(size, `"email":"ana@example.test",`, "project_name", preKeyCostlyText[shape])
	}
	allFieldName := func(size int, shape string) []byte {
		return []byte(`{"` + fill(preKeyCostlyText[shape], size-len(`{"":0}`)) + `":0}`)
	}
	for _, shape := range nameShapes {
		for _, size := range []int{200 << 10, largest, 341 << 10, mb} {
			for name, q := range map[string]preKeyCeilingCase{ // max: the two texts charged for apart
				"sign-up that is all a name of " + shape:          {path: "/signup", body: allName(size, shape)},
				"acceptance that is all a field name of " + shape: {path: "/invites/none/accept", body: allFieldName(size, shape)},
			} {
				peak, code := run(name, q.path, q.body)
				held := int64(len(q.body)) * (1 + bodyCheckFactor)
				refused := code == http.StatusRequestEntityTooLarge
				switch {
				case size <= largest:
					if code != http.StatusBadRequest || g.charged > held {
						t.Errorf("%s (%d bytes): answered %d holding %d bytes, want 400 holding at most the %d it held before",
							name, size, code, g.charged, held)
					}
				case !refused && code != http.StatusBadRequest:
					t.Errorf("%s (%d bytes): answered %d, want 413, or 400 when its text decodes to few enough bytes", name, size, code)
				case peak > g.charged && !(refused && q.path != "/signup" && size < mb):
					t.Errorf("%s (%d bytes), answered %d, used %d bytes at its peak, more than the %d it was charged",
						name, size, code, peak, g.charged)
				}
			}
		}
	}
}
