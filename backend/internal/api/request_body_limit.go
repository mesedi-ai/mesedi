package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"mesedi/backend/internal/store"
)

// Every request body is limited, measured after decompression so a
// small compressed upload cannot unpack into an unbounded one.
//
//   - Signed-in requests: 8 MB by default. A project can lower or raise
//     it with the requests.body_limit_mb setting, up to the operator's
//     ceiling (MESEDI_MAX_BODY_MB, 8 MB unless the operator changes it);
//     0 there means as large as the ceiling allows. With no ceiling (the
//     operator set 0), a project's 0 switches its limit off, as before
//     the ceiling existed (upload_memory_limits.go).
//   - Sign-up, sign-in and the other requests made before there is a
//     key: 1 MB, fixed, or less on a server whose memory budget could
//     never check a body that large (preKeyBodyMost,
//     prekey_body_memory.go).
//   - The founder admin routes: 8 MB, fixed.
//
// The same middleware applies the optional upload speed floor; see
// upload_speed_floor.go.
//
// A body over the limit is refused with 413 and a message naming the
// limit, before any handler sees it. Both SDKs split their uploads to
// stay under the default, so a large batch still arrives in full.
const (
	SignedInRequestBodyLimit int64 = 8 * 1024 * 1024
	PublicRequestBodyLimit   int64 = 1 * 1024 * 1024

	requestBodyLimitGroup = "requests"
	requestBodyLimitKey   = "body_limit_mb"
	requestBodyLimitMaxMB = 1024
)

func init() {
	registerThresholdSpec(&DetectorThresholdSpec{
		Detector:     requestBodyLimitGroup,
		ThresholdKey: requestBodyLimitKey,
		ValueType:    "int",
		Description: "The largest request body this project's keys may " +
			"send, in megabytes, measured after decompression. A larger " +
			"request is refused with 413 and a message naming the limit; " +
			"both SDKs split their uploads to stay under the default. " +
			"Default 8. At most the server's ceiling (MESEDI_MAX_BODY_MB, " +
			"8 unless the operator changed it); 0 means as large as the " +
			"ceiling allows, and switches the limit off only on a server " +
			"with no ceiling. Range 0 to 1024.",
		Default: 8,
		Parse: func(valueJSON, _ string) (any, error) { // any: the registry's Parse signature, shared by every spec
			v, err := parseIntJSON(valueJSON)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", requestBodyLimitKey, err)
			}
			if err := boundInt(v, 0, requestBodyLimitMaxMB, requestBodyLimitKey); err != nil {
				return nil, err
			}
			if c := bodyCeilingBytes(); c > 0 && int64(v)*1024*1024 > c {
				return nil, fmt.Errorf("%s: %d MB is above this server's ceiling of %s (%s); "+
					"use a value up to it, or 0 for as large as it allows",
					requestBodyLimitKey, v, formatBodyLimit(c), bodyCeilingEnv)
			}
			return v, nil
		},
	})
}

// RequestBodyLimit refuses a body over a fixed number of bytes, and one
// slower than the operator's upload speed floor when one is set. Used
// for the routes that have no project to read a setting from.
//
// A request that reaches it with no project and no operator behind it
// is one made before there is a key: its body is charged at its own
// measured cost, and is also refused with 413 when it is larger than
// the server's memory budget could ever check (prekey_body_memory.go).
func RequestBodyLimit(limit int64, logger *slog.Logger) Middleware {
	return chain(
		uploadFloorMiddleware(func(*http.Request) int64 { return serverUploadFloor.Load() }),
		sizeLimitMiddleware(func(*http.Request) (int64, bool) { return limit, false }, true, logger),
	)
}

// projectRequestBodyLimit reads the calling project's size limit. It
// runs inside the signed-in chain, after authentication, the upload
// speed floor and decompression.
//
// A body that is not an event upload may have a smaller limit of its
// own, off unless the operator or the project sets it
// (record_body_limit.go).
func projectRequestBodyLimit(st store.Store, logger *slog.Logger) Middleware {
	return sizeLimitMiddleware(func(r *http.Request) (int64, bool) {
		projectID, _ := ProjectIDFromContext(r.Context())
		general := underCeiling(projectBodyLimitBytes(r.Context(), st, logger, projectID))
		return recordBodyLimitFor(r, st, logger, projectID, general)
	}, false, logger)
}

// projectBodyLimitBytes returns the project's limit in bytes, 0 when
// the project switched it off. A store error or an unreadable stored
// value falls back to the default rather than to no limit.
func projectBodyLimitBytes(ctx context.Context, st store.Store, logger *slog.Logger, projectID string) int64 {
	if projectID == "" || st == nil {
		return SignedInRequestBodyLimit
	}
	spec, ok := LookupDetectorThresholdSpec(requestBodyLimitGroup, requestBodyLimitKey)
	if !ok {
		return SignedInRequestBodyLimit
	}
	rows, err := st.ListProjectDetectorThresholds(ctx, projectID, requestBodyLimitGroup)
	if err != nil {
		if logger != nil {
			logger.Warn("request body limit read failed; using the default",
				"project_id", projectID, "error", err.Error())
		}
		return SignedInRequestBodyLimit
	}
	for _, row := range rows {
		if row.ThresholdKey != requestBodyLimitKey {
			continue
		}
		// A value above a ceiling lowered since it was saved is read as
		// the ceiling (underCeiling), not refused.
		if mb, ierr := parseIntJSON(row.ValueJSON); ierr == nil && mb > 0 && mb <= requestBodyLimitMaxMB &&
			bodyCeilingBytes() > 0 && int64(mb)*1024*1024 > bodyCeilingBytes() {
			return bodyCeilingBytes()
		}
		v, perr := spec.Parse(row.ValueJSON, "")
		if perr != nil {
			if logger != nil {
				logger.Warn("stored request body limit is not valid; using the default",
					"project_id", projectID, "error", perr.Error())
			}
			return SignedInRequestBodyLimit
		}
		if mb, isInt := v.(int); isInt {
			return int64(mb) * 1024 * 1024
		}
	}
	return SignedInRequestBodyLimit
}

// bodyLimitMiddleware reads the body up to one byte past the limit. Over
// the limit: 413. Slower than the upload speed floor, when one applies
// (uploadFloorMiddleware runs first): 408. Otherwise the handler gets
// the same bytes, and a read error (a corrupt compressed stream, say)
// reaches the handler after them exactly as it did before, so its own
// message is unchanged. With no limit (0 or less) and no floor the body
// passes through untouched; with a floor and no limit it is read whole
// here, as the handler would have read it, so a slow body still gets
// the 408 and its message.
func bodyLimitMiddleware(limitFor func(*http.Request) int64, logger *slog.Logger) Middleware {
	return sizeLimitMiddleware(func(r *http.Request) (int64, bool) { return limitFor(r), false }, false, logger)
}

// sizeLimitMiddleware is bodyLimitMiddleware for a limit that may be the
// smaller one for bodies that are not event uploads: limitFor also
// reports whether it is, and the 413 then names that limit and its
// settings instead of the general one. preKeyRoutes says the routes
// behind it are reached before there is a key (RequestBodyLimit).
func sizeLimitMiddleware(limitFor func(*http.Request) (limit int64, isRecordLimit bool), preKeyRoutes bool, logger *slog.Logger) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0 {
				next.ServeHTTP(w, r)
				return
			}
			limit, isRecordLimit := limitFor(r)
			tooLarge := writeBodyTooLarge
			if isRecordLimit {
				tooLarge = writeRecordBodyTooLarge
			}
			// A body sent before there is a key can be no larger than
			// the memory signed-out requests may hold could ever check;
			// a larger one is refused here, never told to try again.
			preKey := preKeyRoutes && signedOutRequest(r)
			if most := preKeyBodyMost(); preKey && most > 0 && (limit <= 0 || most < limit) {
				limit, tooLarge = most, writePreKeyBodyTooLarge
			}
			if limit > 0 && r.ContentLength > limit {
				tooLarge(w, limit)
				return
			}
			slow := floorReaderFrom(r.Context())
			if limit <= 0 && slow == nil && !budgetOn() {
				next.ServeHTTP(w, r)
				return
			}
			var src io.Reader = r.Body
			if limit > 0 {
				src = io.LimitReader(src, limit+1)
			}
			// Every byte held, and then the checking of the body at its
			// measured cost, is charged to the request's account until
			// the request is answered (memory_budget.go).
			acct, w, withAcct, done := memAccountFor(w, r)
			r = withAcct
			defer done()
			budget := &budgetReader{ctx: r.Context(), r: src, acct: acct}
			buf, readErr := io.ReadAll(budget)
			if budget.over || acct.cutOff() {
				if logger != nil {
					logger.Warn("request answered busy: the server's memory budget is in use",
						"path", cleanPath(r.URL.Path), "bytes_read", len(buf))
				}
				writeUploadMemoryBusy(w)
				return
			}
			if slow != nil {
				slow.done()
				if slow.tooSlow {
					if logger != nil {
						logger.Warn("request body slower than the upload speed floor",
							"path", cleanPath(r.URL.Path), "floor_kb_per_s", slow.perSec/1024, "bytes_read", slow.got)
					}
					writeUploadTooSlow(w, slow.perSec)
					return
				}
				if slow.unusable && logger != nil {
					logger.Warn("upload speed floor could not set a read deadline; only a slow trickle is caught",
						"path", cleanPath(r.URL.Path))
				}
			}
			if limit > 0 && int64(len(buf)) > limit {
				tooLarge(w, limit)
				return
			}
			if errors.Is(readErr, errZstdWindow) {
				writeError(w, http.StatusRequestEntityTooLarge, errZstdWindow.Error())
				return
			}
			if preKey {
				acct.preKeyBody = int64(len(buf))
			}
			if readErr == nil && !holdRequestMemory(w, r, bodyCheckCharge(r, int64(len(buf)))) {
				if logger != nil {
					logger.Warn("request answered busy: checking its body would pass the server's memory budget",
						"path", cleanPath(r.URL.Path), "body_bytes", len(buf))
				}
				return
			}
			var body io.Reader = bytes.NewReader(buf)
			if readErr != nil {
				body = io.MultiReader(body, errReader{readErr})
			} else {
				r.ContentLength = int64(len(buf))
			}
			r.Body = readCloser{Reader: body, Closer: r.Body}
			next.ServeHTTP(w, r)
		})
	}
}

func writeBodyTooLarge(w http.ResponseWriter, limit int64) {
	writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf(
		"request body is larger than the %s limit, measured after "+
			"decompression; send it in smaller pieces (both SDKs do this "+
			"for event uploads), or a project can raise its limit, up to "+
			"the server's ceiling, with the %s.%s setting",
		formatBodyLimit(limit), requestBodyLimitGroup, requestBodyLimitKey))
}

func formatBodyLimit(limit int64) string {
	const mb = 1024 * 1024
	if limit%mb == 0 {
		return fmt.Sprintf("%d MB", limit/mb)
	}
	return fmt.Sprintf("%d byte", limit)
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// readCloser keeps the original body's Close, so a decompressor still
// releases its resources when the server closes the request.
type readCloser struct {
	io.Reader
	io.Closer
}
