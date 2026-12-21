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
//   - MESEDI_UPLOAD_QUEUE, how many of a project's event uploads may
//     wait beyond its scan lanes (requests.scan_lanes, 1 by default).
//     Default 4, so 5 uploads at once with one lane. Counted before the
//     body is read; one more is answered 429 with Retry-After, which
//     both SDKs treat as temporary and send again. "off" removes the
//     cap.
//   - MESEDI_UPLOAD_MEMORY_MB, the server-wide budget for request
//     bodies held in memory after decompression, across all projects.
//     Default 256. A body that would take the total past it is answered
//     429 with Retry-After. 0 removes the budget.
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

// uploadMemory is the server-wide budget and what bodies hold now.
var uploadMemory struct {
	budget atomic.Int64 // bytes, 0 for none
	held   atomic.Int64 // bytes held by bodies being handled
}

func init() {
	serverBodyCeiling.Store(bodyCeilingDefaultMB * 1024 * 1024)
	serverUploadQueue.Store(uploadQueueDefault)
	uploadMemory.budget.Store(uploadMemoryDefault * 1024 * 1024)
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

// SetUploadMemoryMB sets the server-wide budget; 0 removes it.
func SetUploadMemoryMB(mb int) { uploadMemory.budget.Store(int64(mb) * 1024 * 1024) }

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

// projectUploads counts each project's event uploads from the moment
// they are admitted, before the body is read, until they are answered.
type projectUploads struct {
	mu sync.Mutex
	n  map[string]int // max: one entry per project with an upload in progress
}

var uploadsInProgress = &projectUploads{n: make(map[string]int)}

// admit takes a place for one more upload, or reports false when the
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

func (p *projectUploads) leave(projectID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.n[projectID]--
	if p.n[projectID] <= 0 {
		delete(p.n, projectID)
	}
}

// isEventUpload reports whether the request is an event upload, the
// requests that wait in a project's scan lanes.
func isEventUpload(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == "/events"
}

// projectUploadQueue admits a project's event upload only while fewer
// than its lanes plus the operator's queue are in progress. It runs
// after authentication and before the body is read, so an upload
// refused here costs no memory.
func projectUploadQueue(st store.Store, logger *slog.Logger) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			queue := serverUploadQueue.Load()
			projectID, ok := ProjectIDFromContext(r.Context())
			if queue < 0 || !ok || projectID == "" || !isEventUpload(r) {
				next.ServeHTTP(w, r)
				return
			}
			max := projectScanLanes(r.Context(), st, logger, projectID) + int(queue)
			if !uploadsInProgress.admit(projectID, max) {
				if logger != nil {
					logger.Warn("upload answered busy: the project has the most uploads in progress the server allows",
						"project_id", projectID, "most", max)
				}
				w.Header().Set("Retry-After", strconv.Itoa(uploadRetryAfterSec))
				writeError(w, http.StatusTooManyRequests, fmt.Sprintf(
					"this project already has %d uploads being checked or waiting, the most this server allows "+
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

// reserveUploadMemory holds n bytes of the budget, or reports false when
// that would pass it. With no budget it always succeeds and holds
// nothing.
func reserveUploadMemory(n int64) bool {
	if !budgetOn() {
		return true
	}
	if uploadMemory.held.Add(n) > uploadMemory.budget.Load() {
		uploadMemory.held.Add(-n)
		return false
	}
	return true
}

// releaseUploadMemory gives back what reserveUploadMemory held.
func releaseUploadMemory(n int64) {
	if budgetOn() {
		uploadMemory.held.Add(-n)
	}
}

// uploadCheckFactor is how many times its unpacked size an upload holds
// from the budget while its events are decoded and checked, beyond the
// body itself. Measured on 21 December 2026 with the costliest shape,
// many tiny events: an 8 MB upload of 46,600 events raised the server's
// memory by about 85 MB beyond its body, 10.6 times its size.
const uploadCheckFactor = 12

// uploadCheckCharge is what an upload of n unpacked bytes holds for its
// checking; an unknown length (the budget off) holds nothing.
func uploadCheckCharge(n int64) int64 {
	if n <= 0 {
		return 0
	}
	return n * uploadCheckFactor
}

// errUploadMemory reports that a body would take the server past its
// memory budget.
var errUploadMemory = fmt.Errorf("the server's memory budget for uploads is in use")

// budgetReader counts the bytes it reads against the server-wide
// budget. held is what this body has taken; release returns it.
type budgetReader struct {
	r    io.Reader
	held int64
	over bool
}

func (b *budgetReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if n > 0 {
		b.held += int64(n)
		if uploadMemory.held.Add(int64(n)) > uploadMemory.budget.Load() {
			b.over = true
			return n, errUploadMemory
		}
	}
	return n, err
}

func (b *budgetReader) release() {
	if b.held > 0 {
		uploadMemory.held.Add(-b.held)
		b.held = 0
	}
}

// budgetOn reports whether the server-wide budget applies.
func budgetOn() bool { return uploadMemory.budget.Load() > 0 }

func writeUploadMemoryBusy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", strconv.Itoa(uploadRetryAfterSec))
	writeError(w, http.StatusTooManyRequests, fmt.Sprintf(
		"the server is holding as many uploads in memory as its budget allows (%s); try again in %d seconds",
		uploadMemoryEnv, uploadRetryAfterSec))
}

// uploadMemoryHeld is what bodies hold now; for tests.
func uploadMemoryHeld(context.Context) int64 { return uploadMemory.held.Load() }
