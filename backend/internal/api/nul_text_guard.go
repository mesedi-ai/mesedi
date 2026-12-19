package api

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"mesedi/backend/internal/store"
)

// nulTextRefused answers a request holding text a Postgres server cannot
// store. It is the sender's input, so it is a 400 and pages no one.
const nulTextRefused = "this request holds a NUL character (\\u0000 or %00) or bytes that are not UTF-8, which this server cannot store"

var errNULText = errors.New(nulTextRefused)

// stripeWebhookPath is not checked: Stripe's notices are signed as sent,
// verified by the handler, and answered 200 whatever they hold so Stripe
// stops sending them again; Mesedi keeps none of their text.
const stripeWebhookPath = "/billing/webhook"

// NULTextGuard refuses, on a server whose database is Postgres, any
// request whose path, query or JSON body holds a NUL character or bytes
// that are not UTF-8, which a Postgres text column cannot keep and which
// would otherwise fail as a server error that pages the operator. The
// body is checked as the handler reads it, never held whole; a handler
// then answers 400 as for any unreadable body. The bodies of uploads,
// run starts and run ends are not checked here (agentRecordRoute).
// Stripe's signed notices are not checked either (stripeWebhookPath).
// A server on SQLite is unchanged.
func NULTextGuard(s store.Store) Middleware {
	if _, onPostgres := s.(*store.PostgresStore); !onPostgres {
		return func(next http.Handler) http.Handler { return next }
	}
	return guardNULText
}

func guardNULText(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		repairHeaderText(r.Header)
		if r.Method == http.MethodPost && r.URL.Path == stripeWebhookPath {
			next.ServeHTTP(w, r)
			return
		}
		if unstorableText(r.URL.Path) || queryUnstorable(r.URL.RawQuery) {
			writeError(w, http.StatusBadRequest, nulTextRefused)
			return
		}
		if r.Body != nil && !agentRecordRoute(r) {
			r.Body = &nulTextBody{ReadCloser: r.Body}
		}
		next.ServeHTTP(w, r)
	})
}

// repairHeaderText replaces each byte that is not UTF-8 in a header
// value with U+FFFD. Some header values are saved (a sign-in keeps the
// browser's User-Agent), and Go's server already refuses a NUL
// character in a header, so this is all a header needs.
func repairHeaderText(h http.Header) {
	for _, values := range h {
		for i, v := range values {
			if !utf8.ValidString(v) {
				values[i] = strings.ToValidUTF8(v, string(utf8.RuneError))
			}
		}
	}
}

// agentRecordRoute is a route carrying what an agent did: an upload, a
// run start or a run end. Their bodies are not checked here: text
// Postgres cannot keep is repaired so every check still reads it, and
// ids decoding would change are refused (ids_rewritten.go).
func agentRecordRoute(r *http.Request) bool {
	switch r.Method {
	case http.MethodPost:
		return r.URL.Path == "/events" || r.URL.Path == "/executions"
	case http.MethodPatch:
		rest, ok := strings.CutPrefix(r.URL.Path, "/executions/")
		return ok && rest != "" && !strings.Contains(rest, "/")
	}
	return false
}

// unstorableText reports text holding a NUL character or bytes that are
// not UTF-8.
func unstorableText(s string) bool {
	return strings.ContainsRune(s, 0) || !utf8.ValidString(s)
}

// queryUnstorable reports a query holding text unstorableText reports
// once its escapes are decoded. Every well-formed escape is decoded even
// when another one is malformed: a handler can still read the
// well-formed parts, as r.URL.Query() keeps the values it could decode.
func queryUnstorable(raw string) bool {
	return unstorableText(decodeEscapes(raw))
}

// decodeEscapes decodes each %XX escape of s and keeps every other byte.
func decodeEscapes(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if b, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				out = append(out, byte(b))
				i += 2
				continue
			}
		}
		out = append(out, s[i])
	}
	return string(out)
}

// nulTextBody fails the read that reaches the escape \u0000 or a byte
// that is not UTF-8. A character split between two reads is held back
// until the rest of it arrives.
type nulTextBody struct {
	io.ReadCloser
	scan    store.NULEscapeScan
	partial []byte // max 3 bytes: the start of a character the next read completes
	failed  bool
}

func (b *nulTextBody) Read(p []byte) (int, error) {
	if b.failed {
		return 0, errNULText
	}
	n, err := b.ReadCloser.Read(p)
	b.scan.Scan(p[:n])
	if b.scan.Found || !b.validUTF8(p[:n], err == io.EOF) {
		b.failed = true
		return 0, errNULText
	}
	return n, err
}

// validUTF8 checks the bytes read so far; at the end, a character left
// unfinished is not UTF-8.
func (b *nulTextBody) validUTF8(p []byte, end bool) bool {
	buf := append(b.partial, p...)
	cut := len(buf)
	for i := len(buf) - 1; i >= 0 && i >= len(buf)-utf8.UTFMax; i-- {
		if utf8.RuneStart(buf[i]) {
			if !utf8.FullRune(buf[i:]) {
				cut = i
			}
			break
		}
	}
	if !utf8.Valid(buf[:cut]) {
		return false
	}
	b.partial = append(b.partial[:0], buf[cut:]...)
	return !end || len(b.partial) == 0
}
