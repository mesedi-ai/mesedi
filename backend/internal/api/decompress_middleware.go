// Request-body decompression middleware.
//
// Transparently decompresses inbound request bodies when the client
// sends a recognized Content-Encoding value. Downstream handlers see
// a normal uncompressed body and never need to know compression was
// used on the wire.
//
// Old SDK versions that do not declare Content-Encoding keep working
// unchanged because the middleware is a no-op when the header is
// absent. New SDK versions can opt in to compression for any payload
// they choose; the SDK default is to compress only above a small
// threshold so tiny calls do not pay the framing overhead.
//
// Why two formats: the Python SDK ships with the `zstandard` package
// and uses zstd (better ratios, ~5-10x on JSON). The TypeScript SDK
// uses Node's built-in `node:zlib` gzip to avoid adding a runtime
// dependency or a WASM binary to the SDK download size. Both reach
// the backend through this same middleware; the Content-Encoding
// header picks the right decoder.
//
// Failure modes:
//
//   - Header absent: pass through unchanged (the common case for
//     legacy SDKs and curl smoke tests).
//   - Header is "zstd" or "gzip": wrap r.Body with the matching
//     decoder so downstream readers see the original uncompressed
//     bytes. On any decoder stream error mid-read, the downstream
//     JSON decoder surfaces a 400 ("invalid JSON") which is the same
//     shape callers already handle for any malformed request body.
//   - Header is any other value: return 415 immediately so the
//     caller knows we do not speak that encoding. Keeps the
//     negotiated surface explicit rather than silently accepting
//     bytes we cannot read.
//
// Placement in the chain: this middleware MUST run after auth (so
// unauthenticated requests skip the decompression cost) and after
// oversized-payload detection (so the abuse signal observes the
// actual wire size rather than the inflated post-decompression
// size). See NewAuthChain in middleware.go for the wired-in order.
package api

import (
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

// Content-Encoding values this backend accepts on inbound request
// bodies. SDKs and curl callers that wish to compress must declare
// one of these exact values; any other declared encoding returns 415.
const (
	EncodingZstd = "zstd"
	EncodingGzip = "gzip"
)

// SupportedRequestEncoding is retained as an alias for the primary
// (zstd) encoding so older test code that referenced it still
// compiles. New code should use the EncodingZstd / EncodingGzip
// constants directly.
const SupportedRequestEncoding = EncodingZstd

// supportedRequestEncodings is the full set this middleware accepts.
// Used to build the 415 error message so callers see the complete
// list of values they can declare.
var supportedRequestEncodings = []string{EncodingZstd, EncodingGzip}

// decompressMiddleware wraps r.Body with the matching decoder when
// the client declared a recognized Content-Encoding. No-op when the
// header is absent. Returns 415 on any other declared encoding. A body
// that fell below the upload speed floor while the decoder read its
// header gets the floor's 408, not a stream error.
func decompressMiddleware() Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			enc := r.Header.Get("Content-Encoding")
			switch enc {
			case "":
				next.ServeHTTP(w, r)
				return
			case EncodingZstd:
				// The unpacker's own memory is held from the server's
				// upload memory budget for the whole request, and the
				// window a stream may declare is capped, so streams that
				// declare a huge window and then wait cannot take memory
				// the budget never sees (upload_memory_limits.go).
				acct, w, withAcct, done := memAccountFor(w, r)
				r = withAcct
				defer done()
				if !acct.takeWait(r.Context(), zstdDecoderReserve, memoryWait) {
					writeUploadMemoryBusy(w)
					return
				}
				defer acct.give(zstdDecoderReserve)
				zr, err := zstd.NewReader(r.Body, zstdDecoderOptions()...)
				if err != nil {
					if slow := floorReaderFrom(r.Context()); slow != nil && slow.tooSlow {
						writeUploadTooSlow(w, slow.perSec)
						return
					}
					writeError(w, http.StatusBadRequest,
						"invalid Content-Encoding: zstd reader rejected the stream: "+err.Error())
					return
				}
				body := &zstdRequestBody{decoder: zr, underlying: r.Body}
				// Closed when the handler returns on every path (a 413 or
				// 408 included): the server closes only the body it made,
				// and an unclosed zstd decoder keeps its goroutines.
				answer := &decodedBodyAnswer{ResponseWriter: w, ended: &body.ended}
				defer closeDecodedBody(answer, body)
				r.Body = body
				clearEncodingMetadata(r)
				next.ServeHTTP(answer, r)
				return
			case EncodingGzip:
				gr, err := gzip.NewReader(r.Body)
				if err != nil {
					if slow := floorReaderFrom(r.Context()); slow != nil && slow.tooSlow {
						writeUploadTooSlow(w, slow.perSec)
						return
					}
					writeError(w, http.StatusBadRequest,
						"invalid Content-Encoding: gzip reader rejected the stream: "+err.Error())
					return
				}
				body := &gzipRequestBody{decoder: gr, underlying: r.Body}
				answer := &decodedBodyAnswer{ResponseWriter: w, ended: &body.ended}
				defer closeDecodedBody(answer, body)
				r.Body = body
				clearEncodingMetadata(r)
				next.ServeHTTP(answer, r)
				return
			default:
				writeError(w, http.StatusUnsupportedMediaType,
					"unsupported Content-Encoding: "+enc+" (this backend accepts: "+strings.Join(supportedRequestEncodings, ", ")+")")
				return
			}
		})
	}
}

// clearEncodingMetadata hides the on-wire encoding from downstream
// so handlers and middleware see a "normal" uncompressed request
// shape, and clears the declared length since the decompressed size
// is unknown until the stream drains.
func clearEncodingMetadata(r *http.Request) {
	r.Header.Del("Content-Encoding")
	r.ContentLength = -1
}

// closeDecodedBody closes a decompressed body when the handler returns.
// A body refused before its end (413 or 408) may still have a read
// waiting on the connection: the zstd decoder reads ahead, and closing
// the server's body reads on to discard the rest. Against a client that
// has stopped sending, either would hold the answer back. So when the
// body was not read to its end, the connection's read deadline is set
// to now first: the waiting read returns at once, and the server then
// closes the connection rather than wait for the rest. A body read to
// its end is closed as it is: the server is by then reading the
// connection itself, and a deadline of now would cut that read and
// cancel the request's context while outer middleware still uses it.
//
// A connection whose read deadline was set here is never used for
// another request (cut_off_connection.go says why): when what was left
// of the body had already arrived, the server would keep the
// connection, and every later request on it would begin with its
// context ended. So the answer to a body not read to its end says
// "Connection: close" (decodedBodyAnswer), and the server closes the
// connection after it.
func closeDecodedBody(answer *decodedBodyAnswer, body io.Closer) {
	if !*answer.ended {
		answer.begin() // for a handler that wrote nothing
		_ = http.NewResponseController(answer.ResponseWriter).SetReadDeadline(time.Now())
	}
	_ = body.Close()
}

// decodedBodyAnswer is the answer to a request with a compressed body.
// When it begins before the body was read to its end, it says that the
// connection ends with it.
type decodedBodyAnswer struct {
	http.ResponseWriter
	ended *bool // the body was read to its end
	begun bool
}

func (a *decodedBodyAnswer) begin() {
	if a.begun {
		return
	}
	a.begun = true
	if !*a.ended {
		a.Header().Set("Connection", "close")
	}
}

func (a *decodedBodyAnswer) WriteHeader(status int) {
	if status >= http.StatusOK { // an informational answer is not the answer
		a.begin()
	}
	a.ResponseWriter.WriteHeader(status)
}

func (a *decodedBodyAnswer) Write(p []byte) (int, error) {
	a.begin()
	return a.ResponseWriter.Write(p)
}

// Flush and FlushError let a flush reach the connection. A flush before
// any answer begins the answer, as the server's own flush does.
func (a *decodedBodyAnswer) Flush() { _ = a.FlushError() }

func (a *decodedBodyAnswer) FlushError() error {
	a.begin()
	return http.NewResponseController(a.ResponseWriter).Flush()
}

// Unwrap lets http.ResponseController reach the connection.
func (a *decodedBodyAnswer) Unwrap() http.ResponseWriter { return a.ResponseWriter }

// zstdRequestBody adapts a zstd.Decoder into the io.ReadCloser shape
// http.Request.Body expects. The decoder itself is an io.Reader; we
// own the Close so we can release both the decoder's internal buffers
// and the original underlying body in one call (connection pooling
// inside net/http depends on r.Body.Close() returning when the handler
// is done).
type zstdRequestBody struct {
	decoder    *zstd.Decoder
	underlying io.ReadCloser
	ended      bool // a read reached the end of the body
	closeOnce  sync.Once
	closeErr   error
}

func (z *zstdRequestBody) Read(p []byte) (int, error) {
	n, err := z.decoder.Read(p)
	if err == io.EOF {
		z.ended = true
	}
	if errors.Is(err, zstd.ErrWindowSizeExceeded) {
		err = errZstdWindow
	}
	return n, err
}

// errZstdWindow is a zstd stream that declares a window larger than this
// server accepts (zstdDecoderOptions). The size limit middleware answers
// it with 413 and this message rather than as invalid JSON.
var errZstdWindow = errors.New("the zstd window this body declares is larger than this server allows; " +
	"compress it with a smaller window (both SDKs do), or send it in smaller pieces")

// Close is safe to call more than once: the middleware closes the body
// when the handler returns, and the handler may have closed it too.
func (z *zstdRequestBody) Close() error {
	z.closeOnce.Do(func() {
		z.decoder.Close()
		z.closeErr = z.underlying.Close()
	})
	return z.closeErr
}

// gzipRequestBody mirrors zstdRequestBody for the gzip case. The
// stdlib gzip.Reader is itself an io.ReadCloser, so we could
// technically embed it; we keep the explicit shape to match
// zstdRequestBody for symmetry and to be explicit about closing the
// underlying body too.
type gzipRequestBody struct {
	decoder    *gzip.Reader
	underlying io.ReadCloser
	ended      bool // a read reached the end of the body
	closeOnce  sync.Once
	closeErr   error
}

func (g *gzipRequestBody) Read(p []byte) (int, error) {
	n, err := g.decoder.Read(p)
	if err == io.EOF {
		g.ended = true
	}
	return n, err
}

// Close is safe to call more than once, as zstdRequestBody's is.
func (g *gzipRequestBody) Close() error {
	g.closeOnce.Do(func() {
		_ = g.decoder.Close()
		g.closeErr = g.underlying.Close()
	})
	return g.closeErr
}
