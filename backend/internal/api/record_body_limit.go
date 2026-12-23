package api

// An optional, smaller size limit for request bodies that are not event
// uploads: a run's start (POST /executions), its end
// (PATCH /executions/{id}) and every other body sent with a key or a
// session, such as a settings change. Off by default: such a body may
// then be as large as the general limit allows (requests.body_limit_mb,
// 8 MB unless changed), exactly as before this limit existed.
//
//   - MESEDI_MAX_RECORD_BODY_MB, the operator's limit for every project.
//     0, the default, sets none.
//   - requests.record_body_limit_mb, a project's own limit, at most the
//     operator's when the operator set one. 0, the default, means the
//     operator's limit, or none.
//
// Why an operator or a project would set it: the text of a run's start
// or end is cleaned of secrets field by field, which is charged to the
// server's memory budget at 96 times the body's size
// (upload_memory_limits.go). An 8 MB body is charged more than the
// default budget, so it is checked alone, with every other request
// waiting (memory_budget.go). At 1 MB the charge is 97 MB, under a
// project's half of the default budget, so such a body never needs to
// be checked alone.
//
// A larger body is refused whole with 413 and a message naming the limit
// and both settings, before the handler sees it, so nothing of it is
// saved. Event uploads (POST /events) keep the general limit. The limit
// never raises the general one: the smaller of the two applies. Turning
// a project's limit on or lowering it refuses run starts and ends that
// would have been kept, so it counts as weakening monitoring
// (weakening_changes.go).

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"

	"mesedi/backend/internal/store"
)

const (
	maxRecordBodyEnv    = "MESEDI_MAX_RECORD_BODY_MB"
	recordBodyLimitKey  = "record_body_limit_mb"
	recordBodyLimitMax  = operatorLimitMaxMB
	recordBodyLimitNote = requestBodyLimitGroup + "." + recordBodyLimitKey
)

// serverMaxRecordBody is the operator's limit in bytes, 0 for none.
var serverMaxRecordBody atomic.Int64

// MaxRecordBodyEnv names the operator setting for main.go and the docs.
func MaxRecordBodyEnv() string { return maxRecordBodyEnv }

// SetMaxRecordBodyMB sets the operator's limit; 0 removes it.
func SetMaxRecordBodyMB(mb int) { serverMaxRecordBody.Store(int64(mb) * 1024 * 1024) }

func init() {
	registerThresholdSpec(&DetectorThresholdSpec{
		Detector:     requestBodyLimitGroup,
		ThresholdKey: recordBodyLimitKey,
		ValueType:    "int",
		Description: "The largest request body this project's keys may send " +
			"that is not an event upload, in megabytes, measured after " +
			"decompression: a run's start, its end, and every other request " +
			"with a body. A larger one is refused whole with 413 and a " +
			"message naming the limit, and nothing of it is saved. 0, the " +
			"default, means the server's limit (MESEDI_MAX_RECORD_BODY_MB), " +
			"or none when the server sets none; the general limit " +
			"(requests.body_limit_mb) applies either way. At most the " +
			"server's limit. Turning it on or lowering it counts as " +
			"weakening monitoring. Range 0 to 1048576.",
		Default: 0,
		Parse: func(valueJSON, _ string) (any, error) { // any: the registry's Parse signature, shared by every spec
			v, err := parseIntJSON(valueJSON)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", recordBodyLimitKey, err)
			}
			if err := boundInt(v, 0, recordBodyLimitMax, recordBodyLimitKey); err != nil {
				return nil, err
			}
			if op := serverMaxRecordBody.Load(); op > 0 && int64(v)*1024*1024 > op {
				return nil, fmt.Errorf("%s: %d MB is above this server's limit of %s (%s); "+
					"use a value up to it, or 0 for the server's limit",
					recordBodyLimitKey, v, formatBodyLimit(op), maxRecordBodyEnv)
			}
			return v, nil
		},
	})
}

// projectRecordBodyLimit is the limit that applies to the project's
// bodies that are not event uploads, in bytes, 0 for none: the project's
// own when it set one, otherwise the operator's. A project's own is
// never above the operator's: the setting's check above runs on every
// read as well as when the value is set, so a stored value above an
// operator's limit lowered since it was saved is not valid any more and
// reads as 0, and the operator's applies. That check is the only thing
// that makes a stored value give way; nothing here repeats it.
func projectRecordBodyLimit(ctx context.Context, st store.Store, logger *slog.Logger, projectID string) int64 {
	if own := int64(projectIntSetting(ctx, st, logger, projectID, recordBodyLimitKey, 0)) * 1024 * 1024; own > 0 {
		return own
	}
	return serverMaxRecordBody.Load()
}

// recordBodyLimitFor applies the limit to one request: general is the
// limit the request has without it (0 for none). It returns the limit to
// use and whether that is this limit, so the refusal can name it.
func recordBodyLimitFor(r *http.Request, st store.Store, logger *slog.Logger, projectID string, general int64) (limit int64, isRecordLimit bool) {
	if isEventUpload(r) {
		return general, false
	}
	record := projectRecordBodyLimit(r.Context(), st, logger, projectID)
	if record > 0 && (general <= 0 || record < general) {
		return record, true
	}
	return general, false
}

func writeRecordBodyTooLarge(w http.ResponseWriter, limit int64) {
	writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf(
		"request body is larger than the %s limit for requests that are not "+
			"event uploads (a run's start, its end, a settings change), measured "+
			"after decompression, so nothing of it was saved; send shorter text "+
			"fields, or raise or switch off the limit (%s for this project, %s "+
			"for the server)",
		formatBodyLimit(limit), recordBodyLimitNote, maxRecordBodyEnv))
}
