package api

// What a request made before there is a key holds from the memory
// budget: sign-up, sign-in and its second step, a magic link, an email
// check, an invite, and Stripe's notices (RegisterPublicRoutes). They
// are the signed-out requests, which together may hold an eighth of the
// budget (memory_budget.go).
//
// Such a request is charged for what it really costs, in two parts:
//
//   - Its body, as it is read, and then preKeyCheckFactor times its
//     size while the handler decodes it. These handlers bound every
//     field before they do anything costly with it, with the two
//     exceptions below, so the body costs far less than a run's start
//     or end, whose text is checked for secrets field by field
//     (bodyCheckFactor).
//   - Text the handler checks for secrets over its whole length before
//     it bounds it: preKeyTextFactor times the text's size more, taken
//     just before the check (holdPreKeyText). There are two: the
//     project name of a sign-up, cleaned of secrets and then refused
//     when it is longer than 80 bytes, and the message naming a field an invite's acceptance
//     does not have, which quotes the field's name and is cleaned of
//     secrets like every error message.
//
// The two parts together are never more than the body and
// bodyCheckFactor times the body, which is what every such request
// held before the parts were told apart, so a request that fitted in
// the eighth then fits now.
//
// A request that could never fit in the eighth is refused with 413 and
// a message naming the limit, since "busy, try again" would be untrue
// every time: a body larger than preKeyBodyMost, and a sign-up or an
// acceptance whose text is too large to check alongside its body. That
// last 413 names what the sender can change: the request's size when
// the text is short (preKeyTextOrdinary), the text's size when it is
// not. A request that fits while other signed-out requests hold the
// eighth waits and is answered 429 with Retry-After, as before.

import (
	"fmt"
	"net/http"
)

// preKeyCheckFactor is how many times its size a body sent before there
// is a key holds from the budget while its handler decodes it, beyond
// the body itself. Measured on 22 December 2026 with 1 MB bodies on
// every such route, behind the chain those routes run behind, over the
// shapes found costly: one field filling the body with plain text,
// card-like digit groups, private key headers, key shapes,
// percent-encoding, escaped letters, upper case, spaces and email-like
// text; one field name filling it; a number filling it; nested arrays;
// an array of zeros; many small unknown fields. Leaving out the
// checking of the two texts charged for separately (preKeyTextFactor),
// the costliest was an invite's acceptance naming one field of 1 MB,
// whose decoding alone took up to 21.9 times its body; next a sign-up
// whose email fills the body, up to 17.5 times. Charged at 23, which
// with the body itself is 24 times, above the costliest measured. A
// 1 MB body then holds 24 MB of the 32 MB signed-out requests may hold
// together at the default budget, which leaves 8 MB for a text: a
// project name of at most 114912 bytes in a sign-up of 1 MB.
const preKeyCheckFactor = 23

// preKeyTextFactor is how many times its size a text checked for
// secrets whole holds in addition (the file comment lists them). It is
// what brings a body that is all such text to bodyCheckFactor, which
// is what the body held before the text was charged for apart: a
// larger factor would refuse requests that fitted then. It does not
// cover every such body. Measured on the same day, a sign-up that is
// all project name and an acceptance that is all one field name took
// between 46 and 110 times their body at 345921 bytes, the largest
// that fits at the default budget, and up to 138 times at 200 KB
// (prekey_body_memory_ceiling_test.go logs them).
const preKeyTextFactor = bodyCheckFactor - preKeyCheckFactor

// signedOutRequest reports whether the request's memory is counted with
// the signed-out requests.
func signedOutRequest(r *http.Request) bool {
	if a := requestMemAccount(r.Context()); a != nil {
		return a.signedOut
	}
	_, signedOut := requestParty(r)
	return signedOut
}

// preKeyBodyMost is the largest body a request made before there is a
// key can ever be checked with: the eighth of the budget signed-out
// requests may hold together, divided by what each byte of such a body
// holds. That is the budget divided by 192: 1 MB at a budget of 192 MB,
// 349525 bytes (about 341 KB) at 64 MB. 0 when there is no budget.
func preKeyBodyMost() int64 {
	uploadMemory.mu.Lock()
	defer uploadMemory.mu.Unlock()
	if uploadMemory.budget <= 0 {
		return 0
	}
	return uploadMemory.budget / signedOutShareDiv / (1 + preKeyCheckFactor)
}

// writePreKeyBodyTooLarge refuses a body sent before there is a key
// that is larger than the server's memory budget lets it check.
func writePreKeyBodyTooLarge(w http.ResponseWriter, limit int64) {
	writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf(
		"request body is larger than the %s limit this server's memory budget (%s) sets for a request "+
			"made before there is a key; send a smaller request",
		formatBodyLimit(limit), uploadMemoryEnv))
}

// writeSignedOutNeverFits refuses a signed-out request whose charge
// could never fit in the eighth of the budget such requests may hold.
func writeSignedOutNeverFits(w http.ResponseWriter) {
	writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf(
		"this request needs more memory to check than this server allows a request made before there is a key, "+
			"an eighth of its memory budget (%s); send a smaller request",
		uploadMemoryEnv))
}

// preKeyTextRoom is the largest text of this kind the request could
// still be charged for, whatever other requests hold.
func (a *memAccount) preKeyTextRoom() int64 {
	uploadMemory.mu.Lock()
	defer uploadMemory.mu.Unlock()
	room := uploadMemory.budget/signedOutShareDiv - a.held
	if room < 0 {
		room = 0
	}
	return room / preKeyTextFactor
}

// preKeyTextOrdinary is the size up to which a text of these kinds is
// not what makes its request too large to check. A request refused
// with a text this short is refused because the request itself is near
// the largest the server can check, and its 413 says so and gives the
// largest request that can be checked with a text of that size
// (preKeyBodyRoom). 1 KiB is well above a project name the server
// accepts (80 bytes once cleaned of secrets) and above the message
// naming an unknown field of ordinary length, and such a text holds
// under 75 KB, far less than a request near the limit does.
const preKeyTextOrdinary = 1024

// preKeyBodyRoom is the largest body a request made before there is a
// key can have and still be checked with a text of size bytes: the
// eighth of the budget, less what the text holds, divided by what each
// byte of the body holds. At a budget of 64 MB that is 349507 bytes
// with a text of 6 bytes and 349282 with one of 80.
func preKeyBodyRoom(size int64) int64 {
	uploadMemory.mu.Lock()
	defer uploadMemory.mu.Unlock()
	room := uploadMemory.budget/signedOutShareDiv - size*preKeyTextFactor
	if room < 0 {
		room = 0
	}
	return room / (1 + preKeyCheckFactor)
}

// preKeyTooLarge is the two 413 messages for one text holdPreKeyText
// charges for: text when the text is the large part, and request when
// the text is short and the request itself is near the limit.
type preKeyTooLarge struct {
	text    func(size, most int64) string
	request func(body, size, mostBody int64) string
}

var (
	projectNameTooLarge  = preKeyTooLarge{text: projectNameTooLargeToCheck, request: signupTooLargeToCheck}
	unknownFieldTooLarge = preKeyTooLarge{text: unknownFieldTooLargeToCheck, request: acceptanceTooLargeToCheck}
)

// message picks the 413 for a text of size bytes in a request whose
// body is body bytes. A short text gets the message about the request,
// as long as a smaller request would in fact be checked.
func (m preKeyTooLarge) message(body, size, mostText int64) string {
	if size <= preKeyTextOrdinary {
		if mostBody := preKeyBodyRoom(size); mostBody > 0 && mostBody < body {
			return m.request(body, size, mostBody)
		}
	}
	return m.text(size, mostText)
}

// signupTooLargeToCheck and acceptanceTooLargeToCheck are the 413
// messages for a request refused with a short text: the request, not
// the text, is what has to shrink.
func signupTooLargeToCheck(body, size, mostBody int64) string {
	return fmt.Sprintf("this sign-up is too large for this server to check: it is %d bytes, and with a project name of "+
		"%d bytes the server can check a sign-up of at most %d bytes at its memory budget (%s); send a smaller request",
		body, size, mostBody, uploadMemoryEnv)
}

func acceptanceTooLargeToCheck(body, size, mostBody int64) string {
	return fmt.Sprintf("invalid JSON: the request names a field this route does not have, and the request is too large "+
		"for this server to say which: it is %d bytes, and with the %d bytes of the message naming that field the server "+
		"can check a request of at most %d bytes at its memory budget (%s); send only the email field",
		body, size, mostBody, uploadMemoryEnv)
}

// projectNameTooLargeToCheck and unknownFieldTooLargeToCheck are the
// 413 messages for the two texts holdPreKeyText charges for, when the
// text is the large part.
func projectNameTooLargeToCheck(size, most int64) string {
	return fmt.Sprintf("the project name is too large for this server to check: it is %d bytes, and in a request of "+
		"this size the server can check a name of at most %d bytes at its memory budget (%s); "+
		"project names are limited to 80 characters", size, most, uploadMemoryEnv)
}

func unknownFieldTooLargeToCheck(size, most int64) string {
	return fmt.Sprintf("invalid JSON: the request names a field this route does not have, and the name is too large "+
		"for this server to check: the message naming it is %d bytes, and in a request of this size the server can "+
		"check at most %d bytes at its memory budget (%s); send only the email field", size, most, uploadMemoryEnv)
}

// preKeyTextCharge is what holdPreKeyText charges for a text of size
// bytes. Only a request whose body was charged at preKeyCheckFactor is
// charged; any other already holds bodyCheckFactor times its body. The
// charge counts at most as many bytes as the body has, so that it and
// the body's own are never more than such a request held before the
// two were told apart.
func (a *memAccount) preKeyTextCharge(size int) int64 {
	if a == nil || a.preKeyBody <= 0 {
		return 0
	}
	counted := int64(size)
	if counted > a.preKeyBody {
		counted = a.preKeyBody
	}
	return counted * preKeyTextFactor
}

// holdPreKeyText charges the request for a text of size bytes that is
// about to be checked for secrets whole, for the rest of the request
// (preKeyTextCharge).
//
// On false it has answered and the text must not be checked: 413 with
// one of tooLarge's messages when the charge could never fit beside
// what the request holds, and 429 with Retry-After when the memory is
// in use by other signed-out requests and did not come in time.
func (h *Handlers) holdPreKeyText(w http.ResponseWriter, r *http.Request, size int, tooLarge preKeyTooLarge) bool {
	a := requestMemAccount(r.Context())
	charge := a.preKeyTextCharge(size)
	if charge == 0 || a.takeWait(r.Context(), charge, memoryWait) {
		return true
	}
	if a.neverFits(charge) {
		most := a.preKeyTextRoom()
		h.Logger.Warn("request refused: a text it holds is too large to check within the memory signed-out requests may hold",
			"path", cleanPath(r.URL.Path), "body_bytes", a.preKeyBody, "text_bytes", size, "most_text_bytes", most)
		writeError(w, http.StatusRequestEntityTooLarge, tooLarge.message(a.preKeyBody, int64(size), most))
		return false
	}
	h.Logger.Warn("request answered busy: checking a text it holds would pass the memory signed-out requests may hold",
		"path", cleanPath(r.URL.Path), "body_bytes", a.preKeyBody, "text_bytes", size)
	writeUploadMemoryBusy(w)
	return false
}
