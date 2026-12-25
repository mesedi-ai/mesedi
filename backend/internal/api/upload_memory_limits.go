package api

// Limits that keep one project's uploads from taking the server's
// memory (outside review round 8, N34; owner decision of 20 December
// 2026, "Four parts, operator sets"). Each is an operator setting:
//
//   - MESEDI_MAX_BODY_MB, the size ceiling. A project chooses its own
//     limit with requests.body_limit_mb, at most the ceiling; 0 there
//     means as large as the ceiling allows. Default 8. An operator who
//     sets 0 has no ceiling, and a project's 0 then switches its limit
//     off, as before the ceiling existed.
//   - MESEDI_UPLOAD_QUEUE, how many of a project's requests with a body
//     (event uploads, run starts and ends, settings) may wait beyond its
//     scan lanes (requests.scan_lanes, 1 by default). Default 4, so 5 at
//     once with one lane. Counted before the body is read; one more
//     waits up to 5 seconds for a place and is then answered 429 with
//     Retry-After, which both SDKs' senders treat as temporary and send
//     again. "off" removes the cap.
//   - MESEDI_UPLOAD_MEMORY_MB, the server-wide budget for what requests
//     hold in memory, across all projects: bodies after decompression,
//     the checking of them, and reads of a whole run. Default 256. 0
//     removes the budget. How it is held and shared is in
//     memory_budget.go.
//
// The fourth part, an event whose payload is over the per-event limit
// being refused while the upload is unpacked rather than after, is in
// decodeUpload (ingest_resends.go).

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"

	"mesedi/backend/internal/store"
)

const (
	bodyCeilingEnv       = "MESEDI_MAX_BODY_MB"
	bodyCeilingDefaultMB = 8
	uploadQueueEnv       = "MESEDI_UPLOAD_QUEUE"
	uploadQueueDefault   = 4
	uploadMemoryEnv      = "MESEDI_UPLOAD_MEMORY_MB"
	uploadMemoryDefault  = 256
	// The largest value each setting accepts, so a typing mistake
	// cannot ask for more than any server has.
	operatorLimitMaxMB  = 1024 * 1024
	uploadQueueMax      = 10000
	uploadRetryAfterSec = busyRetryAfterSeconds
)

// BodyCeilingEnv, UploadQueueEnv and UploadMemoryEnv name the settings
// for main.go and the docs.
func BodyCeilingEnv() string  { return bodyCeilingEnv }
func UploadQueueEnv() string  { return uploadQueueEnv }
func UploadMemoryEnv() string { return uploadMemoryEnv }

// serverBodyCeiling is the size ceiling in bytes, 0 for none.
var serverBodyCeiling atomic.Int64

// serverUploadQueue is how many uploads may wait beyond a project's
// lanes, -1 for no cap.
var serverUploadQueue atomic.Int64

func init() {
	serverBodyCeiling.Store(bodyCeilingDefaultMB * 1024 * 1024)
	serverUploadQueue.Store(uploadQueueDefault)
}

// SetBodyCeilingMB sets the size ceiling; 0 removes it.
func SetBodyCeilingMB(mb int) { serverBodyCeiling.Store(int64(mb) * 1024 * 1024) }

// SetUploadQueue sets how many uploads may wait beyond a project's
// lanes; a negative value removes the cap.
func SetUploadQueue(n int) {
	if n < 0 {
		n = -1
	}
	serverUploadQueue.Store(int64(n))
}

// ParseOperatorMB reads a size setting as written in the environment:
// a whole number of MB from 0 to 1048576, 0 meaning none.
func ParseOperatorMB(raw string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 0 || n > operatorLimitMaxMB {
		return 0, fmt.Errorf("want a whole number of MB from 0 to %d, got %q", operatorLimitMaxMB, raw)
	}
	return n, nil
}

// ParseUploadQueue reads MESEDI_UPLOAD_QUEUE: a whole number from 0 to
// 10000, or "off" for no cap (returned as -1).
func ParseUploadQueue(raw string) (int, error) {
	v := strings.TrimSpace(raw)
	if strings.EqualFold(v, "off") {
		return -1, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > uploadQueueMax {
		return 0, fmt.Errorf("want a whole number from 0 to %d, or off, got %q", uploadQueueMax, raw)
	}
	return n, nil
}

// bodyCeilingBytes is the ceiling now, 0 for none.
func bodyCeilingBytes() int64 { return serverBodyCeiling.Load() }

// underCeiling applies the ceiling to a project's limit: a limit of 0
// (none) or one above the ceiling becomes the ceiling. With no
// ceiling the project's limit stands, 0 included.
func underCeiling(projectLimit int64) int64 {
	ceiling := bodyCeilingBytes()
	if ceiling <= 0 {
		return projectLimit
	}
	if projectLimit <= 0 || projectLimit > ceiling {
		return ceiling
	}
	return projectLimit
}

// projectUploads counts each project's requests with a body from the
// moment they are admitted, before the body is read, until they are
// answered.
type projectUploads struct {
	mu      sync.Mutex
	n       map[string]int // max: one entry per project with a request in progress
	changed chan struct{}  // closed and replaced whenever a place is freed
}

var uploadsInProgress = &projectUploads{n: make(map[string]int), changed: make(chan struct{})}

// lineWait is how long a request waits for a place in its project's
// line before 429. A variable so tests can shorten it.
var lineWait = 5 * time.Second

// admit takes a place for one more request, or reports false when the
// project already has max in progress.
func (p *projectUploads) admit(projectID string, max int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.n[projectID] >= max {
		return false
	}
	p.n[projectID]++
	return true
}

// admitWait waits up to wait for a place. A waiting request has not
// read its body, so it holds no memory.
func (p *projectUploads) admitWait(ctx context.Context, projectID string, max int, wait time.Duration) bool {
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		p.mu.Lock()
		if p.n[projectID] < max {
			p.n[projectID]++
			p.mu.Unlock()
			return true
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-deadline.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

func (p *projectUploads) leave(projectID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.n[projectID]--
	if p.n[projectID] <= 0 {
		delete(p.n, projectID)
	}
	close(p.changed)
	p.changed = make(chan struct{})
}

// isEventUpload reports whether the request is an event upload, whose
// checking is measured separately from other bodies.
func isEventUpload(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == "/events"
}

// hasBody reports whether the request carries a body: a declared
// length above 0, or an unknown one (-1, as a chunked body has).
func hasBody(r *http.Request) bool {
	return r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0
}

// projectUploadQueue gives every signed-in request its memory account
// (memory_budget.go), and admits a project's request with a body only
// while fewer than its lanes plus the operator's queue are in progress.
// It runs after authentication and before the body is read, so a
// request refused here costs no memory.
func projectUploadQueue(st store.Store, logger *slog.Logger) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, w, r, done := memAccountFor(w, r)
			defer done()
			queue := serverUploadQueue.Load()
			projectID, ok := ProjectIDFromContext(r.Context())
			if queue < 0 || !ok || projectID == "" || !hasBody(r) {
				next.ServeHTTP(w, r)
				return
			}
			max := projectScanLanes(r.Context(), st, logger, projectID) + int(queue)
			if !uploadsInProgress.admitWait(r.Context(), projectID, max, lineWait) {
				if logger != nil {
					logger.Warn("request answered busy: the project has the most requests with a body in progress the server allows",
						"project_id", projectID, "most", max, "path", cleanPath(r.URL.Path))
				}
				w.Header().Set("Retry-After", strconv.Itoa(uploadRetryAfterSec))
				writeError(w, http.StatusTooManyRequests, fmt.Sprintf(
					"this project already has %d requests with a body being checked or waiting, the most this server allows "+
						"(the project's scan lanes plus %s); try again in %d seconds",
					max, uploadQueueEnv, uploadRetryAfterSec))
				return
			}
			defer uploadsInProgress.leave(projectID)
			next.ServeHTTP(w, r)
		})
	}
}

// zstdDecoderReserve is held from the budget for each zstd stream being
// unpacked: the decoder's own buffers, beyond the unpacked bytes, which
// the budget counts as they are read. Measured with the decoder options
// below; see TestAZstdStreamHoldsItsDecoderFromTheBudget.
const zstdDecoderReserve = 4 << 20

// zstdWindowFloor is the smallest window cap: a stream sent as one frame
// declares a window as large as its content, and the Python SDK sends
// each upload of up to 8 MB that way.
const zstdWindowFloor = 8 << 20

// zstdDecoderOptions keeps one stream's decoder small: one goroutine,
// buffers grown as needed, and a window no larger than the largest body
// the server accepts (the size ceiling, at least 8 MB). A stream that
// declares a larger window is refused when its frame is read.
func zstdDecoderOptions() []zstd.DOption {
	window := uint64(zstdWindowFloor)
	if c := bodyCeilingBytes(); c > int64(window) {
		window = uint64(c)
	}
	if bodyCeilingBytes() <= 0 {
		window = zstd.MaxWindowSize
	}
	return []zstd.DOption{
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderLowmem(true),
		zstd.WithDecoderMaxWindow(window),
	}
}

// uploadCheckFactor is how many times its unpacked size an event upload
// holds from the budget while its events are decoded and checked, beyond
// the body itself. Measured on 21 December 2026 with the costliest
// shape, many tiny events: an 8 MB upload of 46,600 events raised the
// server's memory by about 85 MB beyond its body, 10.6 times its size.
const uploadCheckFactor = 12

// bodyCheckFactor is the same for every other body: a run's start or
// end, whose text is cleaned of secrets field by field. Measured on 21
// December 2026 over plain text and the costliest shapes found: plain
// text 39 times its body; card-like digit groups 82 times, private key
// headers 55, percent-encoding 44 (2 MB summaries; larger ones cost
// less per byte). Charged at 96, above the costliest measured.
const bodyCheckFactor = 96

// bodyCheckCharge is what a body of n unpacked bytes holds while the
// handler checks it. A body sent before there is a key is charged at
// its own measured cost, with the texts its handler checks for secrets
// charged for separately (prekey_body_memory.go).
func bodyCheckCharge(r *http.Request, n int64) int64 {
	if n <= 0 {
		return 0
	}
	if isEventUpload(r) {
		return n * uploadCheckFactor
	}
	if a := requestMemAccount(r.Context()); a != nil && a.preKeyBody > 0 {
		return n * preKeyCheckFactor
	}
	return n * bodyCheckFactor
}

// errUploadMemory reports that a body would take the server past its
// memory budget.
var errUploadMemory = fmt.Errorf("the server's memory budget is in use")

// budgetReader charges the bytes it reads to the request's account,
// waiting for memory as takeWait does.
type budgetReader struct {
	ctx  context.Context
	r    io.Reader
	acct *memAccount
	over bool
}

func (b *budgetReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if n > 0 && !b.acct.takeWait(b.ctx, int64(n), memoryWait) {
		b.over = true
		return n, errUploadMemory
	}
	return n, err
}

// writeUploadMemoryBusy is the busy answer of the memory budget. It
// states its length, so a request that was cut off can put it on the
// wire whole before its connection is closed (cut_off_connection.go).
func writeUploadMemoryBusy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", strconv.Itoa(uploadRetryAfterSec))
	writeErrorWhole(w, http.StatusTooManyRequests, fmt.Sprintf(
		"the server is holding as much in memory for requests as its budget allows (%s); try again in %d seconds",
		uploadMemoryEnv, uploadRetryAfterSec))
}
