package api

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"mesedi/backend/internal/store"
)

// Every request body is limited, measured after decompression so a
// small compressed upload cannot unpack into an unbounded one.
//
//   - Signed-in requests: 8 MB by default. A project can raise it, lower
//     it, or switch it off (0) with the requests.body_limit_mb setting;
//     switched off is the behaviour before the limit existed.
//   - Sign-up, sign-in and the other requests made before there is a
//     key: 1 MB, fixed.
//   - The founder admin routes: 8 MB, fixed.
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
			"Default 8. 0 switches the limit off, which is how the " +
			"service behaved before the limit existed. Range 0 to 1024.",
		Default: 8,
		Parse: func(valueJSON, _ string) (any, error) { // any: the registry's Parse signature, shared by every spec
			v, err := parseIntJSON(valueJSON)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", requestBodyLimitKey, err)
			}
			if err := boundInt(v, 0, requestBodyLimitMaxMB, requestBodyLimitKey); err != nil {
				return nil, err
			}
			return v, nil
		},
	})
}

// RequestBodyLimit refuses a body over a fixed number of bytes. Used for
// the routes that have no project to read a setting from.
func RequestBodyLimit(limit int64) Middleware {
	return bodyLimitMiddleware(func(*http.Request) int64 { return limit })
}

// projectRequestBodyLimit reads the calling project's limit. It runs
// inside the signed-in chain, after authentication and decompression.
func projectRequestBodyLimit(st store.Store, logger *slog.Logger) Middleware {
	return bodyLimitMiddleware(func(r *http.Request) int64 {
		projectID, _ := ProjectIDFromContext(r.Context())
		return projectBodyLimitBytes(r.Context(), st, logger, projectID)
	})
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
// the limit: 413. At or under: the handler gets the same bytes, and a
// read error (a corrupt compressed stream, say) reaches the handler
// after them exactly as it did before, so its own message is unchanged.
// A limit of 0 or less passes the body through untouched.
func bodyLimitMiddleware(limitFor func(*http.Request) int64) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0 {
				next.ServeHTTP(w, r)
				return
			}
			limit := limitFor(r)
			if limit <= 0 {
				next.ServeHTTP(w, r)
				return
			}
			if r.ContentLength > limit {
				writeBodyTooLarge(w, limit)
				return
			}
			buf, readErr := io.ReadAll(io.LimitReader(r.Body, limit+1))
			if int64(len(buf)) > limit {
				writeBodyTooLarge(w, limit)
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
			"for event uploads), or a project can raise or switch off its "+
			"limit with the %s.%s setting",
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
