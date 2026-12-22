package api

// An optional limit on how much a run may hold: the total size of its
// saved event payloads, each event counting 1 KB more for its record
// (owner decision of 21 December 2026, "Count, stream, one at a
// time"). Off by default. Counting each event's record
// keeps a run of many tiny events inside the limit too, so the memory
// its whole-run reads are charged stays within a few times the limit.
//
//   - MESEDI_MAX_RUN_MB, the operator's limit for every project. 0, the
//     default, sets none.
//   - requests.run_size_limit_mb, a project's own limit, at most the
//     operator's when the operator set one. 0, the default, means the
//     operator's limit, or none.
//
// An event that would take its run past the limit is refused, with the
// reason, and the rest of the upload is saved. Uploads to the same run
// take turns from reading the run's size to saving, so uploads sent at
// once cannot pass the limit together. A run whose checks need
// more memory than the server's whole budget is checked alone
// (memory_budget.go); this limit is how an operator or a project bounds
// what such a run can use. Turning a project's limit on or lowering it
// refuses events that would have been kept, so it counts as weakening
// monitoring (weakening_changes.go).

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

const (
	maxRunEnv        = "MESEDI_MAX_RUN_MB"
	runSizeLimitKey  = "run_size_limit_mb"
	runSizeLimitMax  = operatorLimitMaxMB
	runSizeLimitNote = "requests." + runSizeLimitKey
	// runSizeEventBytes is what each event counts toward the limit beyond
	// its payload: the record the server keeps and reads with it.
	runSizeEventBytes = 1024
)

// serverMaxRun is the operator's run size limit in bytes, 0 for none.
var serverMaxRun atomic.Int64

// MaxRunEnv names the operator setting for main.go and the docs.
func MaxRunEnv() string { return maxRunEnv }

// SetMaxRunMB sets the operator's run size limit; 0 removes it.
func SetMaxRunMB(mb int) { serverMaxRun.Store(int64(mb) * 1024 * 1024) }

func init() {
	registerThresholdSpec(&DetectorThresholdSpec{
		Detector:     requestBodyLimitGroup,
		ThresholdKey: runSizeLimitKey,
		ValueType:    "int",
		Description: "The most a run may hold, in megabytes: the total size " +
			"of its saved event payloads, each event counting 1 KB more for " +
			"its record. An event that would take its run " +
			"past it is refused, with the reason, and the rest of the upload " +
			"is saved. 0, the default, means the server's limit " +
			"(MESEDI_MAX_RUN_MB), or none when the server sets none. At most " +
			"the server's limit. Turning it on or lowering it counts as " +
			"weakening monitoring. Range 0 to 1048576.",
		Default: 0,
		Parse: func(valueJSON, _ string) (any, error) { // any: the registry's Parse signature, shared by every spec
			v, err := parseIntJSON(valueJSON)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", runSizeLimitKey, err)
			}
			if err := boundInt(v, 0, runSizeLimitMax, runSizeLimitKey); err != nil {
				return nil, err
			}
			if op := serverMaxRun.Load(); op > 0 && int64(v)*1024*1024 > op {
				return nil, fmt.Errorf("%s: %d MB is above this server's limit of %s (%s); "+
					"use a value up to it, or 0 for the server's limit",
					runSizeLimitKey, v, formatBodyLimit(op), maxRunEnv)
			}
			return v, nil
		},
	})
}

// projectRunSizeLimit is the run size limit that applies to the
// project, in bytes, 0 for none: the project's own when it set one below
// the operator's, otherwise the operator's.
func projectRunSizeLimit(ctx context.Context, st store.Store, logger *slog.Logger, projectID string) int64 {
	op := serverMaxRun.Load()
	own := int64(projectIntSetting(ctx, st, logger, projectID, runSizeLimitKey, 0)) * 1024 * 1024
	if own > 0 && (op <= 0 || own < op) {
		return own
	}
	return op
}

// runSizeLocks lets one upload at a time, per run with a size limit,
// go from reading the run's size to saving.
var runSizeLocks = struct {
	mu sync.Mutex
	m  map[string]*runSizeLock // max: one entry per run being uploaded to now
}{m: make(map[string]*runSizeLock)}

type runSizeLock struct {
	sync.Mutex
	users int // guarded by runSizeLocks.mu
}

// lockRuns takes the size lock of each run, in sorted order so that two
// uploads never wait on each other, and returns the release.
func lockRuns(keys []string) func() {
	sort.Strings(keys)
	held := make([]*runSizeLock, 0, len(keys))
	for _, k := range keys {
		runSizeLocks.mu.Lock()
		l := runSizeLocks.m[k]
		if l == nil {
			l = &runSizeLock{}
			runSizeLocks.m[k] = l
		}
		l.users++
		runSizeLocks.mu.Unlock()
		l.Lock()
		held = append(held, l)
	}
	return func() {
		for i, l := range held {
			l.Unlock()
			runSizeLocks.mu.Lock()
			l.users--
			if l.users == 0 {
				delete(runSizeLocks.m, keys[i])
			}
			runSizeLocks.mu.Unlock()
		}
	}
}

func eventRunSize(e events.Event) int64 { return int64(len(e.Payload)) + runSizeEventBytes }

// refuseOverRunSize refuses each event that would take its run past the
// run size limit, in upload order, and returns the rest. With a limit
// set it holds each named run's size lock until release is called, after
// the upload is saved or refused; release is never nil.
func (h *Handlers) refuseOverRunSize(ctx context.Context, projectID string, batch []events.Event) (kept []events.Event, refused []ingestRefusal, release func(), err error) {
	limit := projectRunSizeLimit(ctx, h.Store, h.Logger, projectID)
	if limit <= 0 || len(batch) == 0 {
		return batch, nil, func() {}, nil
	}
	// Request-scoped: max one entry per run named in this upload.
	held := make(map[string]int64)
	var keys []string
	for _, e := range batch {
		if _, seen := held[e.ExecutionID]; !seen {
			held[e.ExecutionID] = -1
			keys = append(keys, projectID+"\x00"+e.ExecutionID)
		}
	}
	release = lockRuns(keys)
	kept = make([]events.Event, 0, len(batch))
	for _, e := range batch {
		now := held[e.ExecutionID]
		if now < 0 {
			size, err := h.Store.RunEventSize(ctx, e.ExecutionID, projectID, false)
			if err != nil {
				release()
				return nil, nil, func() {}, err
			}
			now = size.PayloadBytes + size.Events*runSizeEventBytes
		}
		if now+eventRunSize(e) > limit {
			held[e.ExecutionID] = now
			refused = append(refused, ingestRefusal{EventID: h.shownID(ctx, projectID, e.EventID), Reason: fmt.Sprintf(
				"the run would hold more than its %s size limit (%s, or the server's %s)",
				formatBodyLimit(limit), runSizeLimitNote, maxRunEnv)})
			continue
		}
		held[e.ExecutionID] = now + eventRunSize(e)
		kept = append(kept, e)
	}
	return kept, refused, release, nil
}
