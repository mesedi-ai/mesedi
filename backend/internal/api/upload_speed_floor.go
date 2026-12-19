package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"mesedi/backend/internal/store"
)

// An optional floor on how fast a request body must arrive. Without one
// the server waits as long as a client likes for a body (it limits only
// the time to read the headers), so a few deliberately slow uploads can
// hold connections open indefinitely.
//
// Off by default, which is how the service has always behaved. Two
// settings turn it on, and the stricter of the two applies:
//
//   - the server's operator, for every request including sign-up and
//     sign-in, with MESEDI_MIN_UPLOAD_KB_PER_SEC (SetServerUploadFloor);
//   - a project, for its own keys, with requests.min_upload_kb_per_s.
//
// A body must average at least the floor, counted from when reading
// starts, after uploadFloorGrace. A body slower than that is refused
// with 408 and a message naming the floor. The check moves the
// connection's read deadline forward as bytes arrive, so a client that
// sends nothing at all is cut off too, not only one that sends a
// little.
const (
	uploadFloorKey       = "min_upload_kb_per_s"
	uploadFloorMaxKB     = 1024 * 1024
	uploadFloorEnvSource = "MESEDI_MIN_UPLOAD_KB_PER_SEC"
)

// uploadFloorGrace is how long a body may take before the floor starts
// to count. A variable only so tests can shorten it.
var uploadFloorGrace = 10 * time.Second

// serverUploadFloor is the operator's floor in bytes per second, 0 for
// none. Set once at startup.
var serverUploadFloor atomic.Int64

// SetServerUploadFloor sets the operator's floor, in KB per second;
// 0 or less switches it off. Values over the setting's range are
// capped to it.
func SetServerUploadFloor(kbPerSec int) {
	if kbPerSec <= 0 {
		serverUploadFloor.Store(0)
		return
	}
	if kbPerSec > uploadFloorMaxKB {
		kbPerSec = uploadFloorMaxKB
	}
	serverUploadFloor.Store(int64(kbPerSec) * 1024)
}

// ParseUploadFloor reads the operator's floor as written in the
// environment: a whole number of KB per second from 0 to 1048576 and
// nothing else, so "16abc", "1.5" or "0x10" is refused rather than
// read as some other number.
func ParseUploadFloor(raw string) (int, error) {
	kb, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("%q is not a whole number of KB per second", raw)
	}
	if kb < 0 || kb > uploadFloorMaxKB {
		return 0, fmt.Errorf("%d is outside 0 to %d KB per second", kb, uploadFloorMaxKB)
	}
	return kb, nil
}

// UploadFloorEnv names the environment variable the API server reads
// for the operator's floor.
func UploadFloorEnv() string { return uploadFloorEnvSource }

func init() {
	registerThresholdSpec(&DetectorThresholdSpec{
		Detector:     requestBodyLimitGroup,
		ThresholdKey: uploadFloorKey,
		ValueType:    "int",
		Description: "The slowest a request body from this project's " +
			"keys may arrive, in KB per second, averaged from when " +
			"reading starts after 10 seconds of grace. A slower body is " +
			"refused with 408 and a message naming the floor. Default 0: " +
			"the project sets no floor of its own. The server's operator " +
			"can set a floor for every request (Mesedi Cloud sets 16 KB " +
			"per second); the stricter of the two applies. Range 0 to " +
			"1048576.",
		Default: 0,
		Parse: func(valueJSON, _ string) (any, error) { // any: the registry's Parse signature, shared by every spec
			v, err := parseIntJSON(valueJSON)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", uploadFloorKey, err)
			}
			if err := boundInt(v, 0, uploadFloorMaxKB, uploadFloorKey); err != nil {
				return nil, err
			}
			return v, nil
		},
	})
}

// projectUploadFloorBytes returns the floor that applies to a project's
// request, in bytes per second: the stricter of the operator's and the
// project's own. A store error or an unreadable stored value keeps the
// operator's floor and logs, rather than switching a floor off.
func projectUploadFloorBytes(ctx context.Context, st store.Store, logger *slog.Logger, projectID string) int64 {
	floor := serverUploadFloor.Load()
	if projectID == "" || st == nil {
		return floor
	}
	spec, ok := LookupDetectorThresholdSpec(requestBodyLimitGroup, uploadFloorKey)
	if !ok {
		return floor
	}
	rows, err := st.ListProjectDetectorThresholds(ctx, projectID, requestBodyLimitGroup)
	if err != nil {
		if logger != nil {
			logger.Warn("upload speed floor read failed; using the server's floor",
				"project_id", projectID, "error", err.Error())
		}
		return floor
	}
	for _, row := range rows {
		if row.ThresholdKey != uploadFloorKey {
			continue
		}
		v, perr := spec.Parse(row.ValueJSON, "")
		if perr != nil {
			if logger != nil {
				logger.Warn("stored upload speed floor is not valid; using the server's floor",
					"project_id", projectID, "error", perr.Error())
			}
			return floor
		}
		if kb, isInt := v.(int); isInt && int64(kb)*1024 > floor {
			return int64(kb) * 1024
		}
	}
	return floor
}

// floorReader enforces a floor on one body. Before each read it sets
// the connection's read deadline to the moment the body would fall
// below the floor, so a stalled client is cut off by the connection
// itself. done clears the deadline once the body is read or the
// handler returns. Go's server also clears it when a body is read to
// its end, and resets it for the next request on the connection; done
// covers a body left partly read, so no deadline of ours outlives it.
type floorReader struct {
	r        io.Reader
	rc       *http.ResponseController
	perSec   int64
	start    time.Time
	got      int64
	want     int64 // the declared length, or -1 when not declared
	tooSlow  bool
	unusable bool
}

func newFloorReader(w http.ResponseWriter, body io.Reader, perSec, want int64) *floorReader {
	return &floorReader{r: body, rc: http.NewResponseController(w), perSec: perSec, start: time.Now(), want: want}
}

type floorReaderKey struct{}

// floorReaderFrom returns the floor applied to this request's body by
// uploadFloorMiddleware, or nil when none applies.
func floorReaderFrom(ctx context.Context) *floorReader {
	f, _ := ctx.Value(floorReaderKey{}).(*floorReader)
	return f
}

// uploadFloorMiddleware puts the floor on the body as it comes off the
// connection, before decompression: a decompressor starts reading as
// soon as it is made, and the floor counts the bytes the client sends.
// The body limit middleware further in reads the body whole and turns
// a body that fell below the floor into 408. The deadline is cleared
// when the handler returns, whatever it read.
func uploadFloorMiddleware(floorFor func(*http.Request) int64) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0 {
				next.ServeHTTP(w, r)
				return
			}
			floor := floorFor(r)
			if floor <= 0 {
				next.ServeHTTP(w, r)
				return
			}
			slow := newFloorReader(w, r.Body, floor, r.ContentLength)
			defer slow.done()
			r.Body = readCloser{Reader: slow, Closer: r.Body}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), floorReaderKey{}, slow)))
		})
	}
}

// projectUploadFloor is uploadFloorMiddleware with the calling
// project's floor; it runs after authentication.
func projectUploadFloor(st store.Store, logger *slog.Logger) Middleware {
	return uploadFloorMiddleware(func(r *http.Request) int64 {
		projectID, _ := ProjectIDFromContext(r.Context())
		return projectUploadFloorBytes(r.Context(), st, logger, projectID)
	})
}

// due is when the body would fall below the floor: the grace, plus the
// time the bytes so far are allowed at the floor's rate. Split into
// whole seconds and the rest so a large body cannot overflow.
func (f *floorReader) due() time.Time {
	whole := time.Duration(f.got/f.perSec) * time.Second
	rest := time.Duration(f.got%f.perSec) * time.Second / time.Duration(f.perSec)
	return f.start.Add(uploadFloorGrace + whole + rest)
}

func (f *floorReader) Read(p []byte) (int, error) {
	if f.tooSlow {
		return 0, errUploadTooSlow
	}
	deadline := f.due()
	if !f.unusable {
		if err := f.rc.SetReadDeadline(deadline); err != nil {
			f.unusable = true
		}
	}
	n, err := f.r.Read(p)
	f.got += int64(n)
	if err == io.EOF {
		f.done()
		return n, err
	}
	late := !time.Now().Before(deadline)
	switch {
	case err != nil && (errors.Is(err, os.ErrDeadlineExceeded) || late):
		// The connection's deadline cut the read. A decompressor may
		// hand the error back unwrapped, so the clock decides too.
		f.tooSlow = true
		return n, errUploadTooSlow
	case err == nil && late:
		// Where the deadline cannot be set, a slow trickle is still
		// caught here, one read late.
		f.tooSlow = true
		return n, errUploadTooSlow
	}
	if f.want > 0 && f.got >= f.want {
		// The whole declared body is in: clear the deadline now, in
		// this read, before the server starts its own read of the
		// connection for the next request. A deadline left in place
		// even briefly could cut that read and cancel the handler's
		// context.
		f.done()
	}
	return n, err
}

var errUploadTooSlow = errors.New("request body arrived slower than the upload speed floor")

func (f *floorReader) done() {
	if !f.unusable {
		_ = f.rc.SetReadDeadline(time.Time{})
	}
}

func writeUploadTooSlow(w http.ResponseWriter, perSec int64) {
	w.Header().Set("Connection", "close")
	writeError(w, http.StatusRequestTimeout, fmt.Sprintf(
		"request body arrived slower than the %d KB per second floor "+
			"(after %d seconds of grace); the server's operator sets a "+
			"floor for every request, and a project can set its own with "+
			"the %s.%s setting; the stricter one applies",
		perSec/1024, int(uploadFloorGrace/time.Second), requestBodyLimitGroup, uploadFloorKey))
}
