package api

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"mesedi/backend/internal/store"
)

// Checking an upload's text for secrets and planted instructions is the
// most expensive thing the server does per request: one 8 MB upload of
// prompt text takes about 25 seconds of processor time. Each project's
// upload checks therefore run in their own lanes, one at a time by
// default, so a project sending many heavy uploads at once queues them
// behind each other instead of running them side by side: one project
// can take at most its lane count of the server's processor time for
// these checks. Every upload that is saved was checked in full.
//
// A check whose sender has gone (the SDK gave up waiting) stops at the
// next event and frees its lane; the upload is not saved, and the SDK
// sends it again. The end-of-run prompt check is not in a lane: it
// runs once per run, and a wait there could lose the run's finding.
//
// requests.scan_lanes lets a project run more of its checks at once,
// and a change applies to the next check, even while others run.
// statusClientClosedRequest answers a request whose client has gone.
// 499 is the common convention for it (no standard code exists); it
// logs as a warning and pages no one.
const statusClientClosedRequest = 499

const (
	scanLanesKey     = "scan_lanes"
	scanLanesDefault = 1
	scanLanesMax     = 64
)

func init() {
	registerThresholdSpec(&DetectorThresholdSpec{
		Detector:     requestBodyLimitGroup,
		ThresholdKey: scanLanesKey,
		ValueType:    "int",
		Description: "How many of this project's uploads may be checked " +
			"for secrets and planted instructions at the same time. " +
			"Further uploads wait for a free lane, so a project's heavy " +
			"uploads queue behind each other instead of running side " +
			"by side; every upload that is saved was checked in full. " +
			"A change applies to the next upload. Default 1. Range 1 to 64.",
		Default: scanLanesDefault,
		Parse: func(valueJSON, _ string) (any, error) { // any: the registry's Parse signature, shared by every spec
			v, err := parseIntJSON(valueJSON)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", scanLanesKey, err)
			}
			if err := boundInt(v, 1, scanLanesMax, scanLanesKey); err != nil {
				return nil, err
			}
			return v, nil
		},
	})
}

// scanLanes holds the running count of each project that is checking or
// waiting right now. Its zero value is ready to use. A project's entry
// is removed when its last check leaves, so the map's size cap is the
// number of requests in flight; nothing stays in it between requests.
type scanLanes struct {
	mu        sync.Mutex
	byProject map[string]*projectLanes
}

type projectLanes struct {
	running int           // checks inside a lane now
	users   int           // checks inside or waiting
	waiting []*laneWaiter // checks waiting, in the order they arrived
	freed   chan struct{} // closed, and replaced, each time the line moves
}

// laneWaiter marks one waiting check's place in line. It holds a byte
// because Go may give every pointer to an empty struct the same
// address, and each waiter must compare unequal to every other.
type laneWaiter struct{ _ byte }

// enter waits for a free lane for the project, or for ctx to end. On
// success the returned leave must be called exactly once (more calls do
// nothing).
//
// Each project has one count of running checks, compared with the lane
// count the caller has just read. A changed setting therefore applies
// to the next check even while others run, and the project never runs
// more checks than the highest count its callers read: there is no
// second set of lanes for a change to add on top of the first.
//
// Waiting checks enter in the order they arrived: a new upload never
// takes a lane ahead of one already waiting, so no upload can be passed
// over again and again until its sender gives up.
func (s *scanLanes) enter(ctx context.Context, projectID string, lanes int) (leave func(), err error) {
	if lanes < 1 {
		lanes = 1
	}
	s.mu.Lock()
	if s.byProject == nil {
		s.byProject = make(map[string]*projectLanes)
	}
	l := s.byProject[projectID]
	if l == nil {
		l = &projectLanes{freed: make(chan struct{})}
		s.byProject[projectID] = l
	}
	l.users++
	if len(l.waiting) > 0 || l.running >= lanes {
		me := &laneWaiter{}
		l.waiting = append(l.waiting, me)
		for l.waiting[0] != me || l.running >= lanes {
			freed := l.freed
			s.mu.Unlock()
			select {
			case <-freed:
				s.mu.Lock()
			case <-ctx.Done():
				s.mu.Lock()
				l.removeWaiter(me)
				l.wakeLocked() // the next in line may now enter
				s.dropUserLocked(projectID, l)
				s.mu.Unlock()
				return nil, ctx.Err()
			}
		}
		l.waiting = l.waiting[1:]
		l.wakeLocked() // the next in line may fit in another free lane
	}
	l.running++
	s.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			l.running--
			l.wakeLocked()
			s.dropUserLocked(projectID, l)
			s.mu.Unlock()
		})
	}, nil
}

// wakeLocked wakes every waiting check so the one now first in line
// can look again. s.mu must be held.
func (l *projectLanes) wakeLocked() {
	close(l.freed)
	l.freed = make(chan struct{})
}

// removeWaiter takes a check that stopped waiting out of the line.
// s.mu must be held.
func (l *projectLanes) removeWaiter(me *laneWaiter) {
	for i, w := range l.waiting {
		if w == me {
			l.waiting = append(l.waiting[:i], l.waiting[i+1:]...)
			return
		}
	}
}

// dropUserLocked counts one check out of the project and removes the
// project's entry when none is left, so the map holds only projects
// with a check inside or waiting. s.mu must be held.
func (s *scanLanes) dropUserLocked(projectID string, l *projectLanes) {
	l.users--
	if l.users == 0 {
		delete(s.byProject, projectID)
	}
}

// active reports how many projects hold or wait for a lane (tests).
func (s *scanLanes) active() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.byProject)
}

// projectScanLanes reads the project's lane count. A store error or an
// unreadable stored value keeps the default of one lane and logs.
func projectScanLanes(ctx context.Context, st store.Store, logger *slog.Logger, projectID string) int {
	if projectID == "" || st == nil {
		return scanLanesDefault
	}
	spec, ok := LookupDetectorThresholdSpec(requestBodyLimitGroup, scanLanesKey)
	if !ok {
		return scanLanesDefault
	}
	rows, err := st.ListProjectDetectorThresholds(ctx, projectID, requestBodyLimitGroup)
	if err != nil {
		if logger != nil {
			logger.Warn("scan lanes read failed; using one lane",
				"project_id", projectID, "error", err.Error())
		}
		return scanLanesDefault
	}
	for _, row := range rows {
		if row.ThresholdKey != scanLanesKey {
			continue
		}
		v, perr := spec.Parse(row.ValueJSON, "")
		if perr != nil {
			if logger != nil {
				logger.Warn("stored scan lanes value is not valid; using one lane",
					"project_id", projectID, "error", perr.Error())
			}
			return scanLanesDefault
		}
		if n, isInt := v.(int); isInt {
			return n
		}
	}
	return scanLanesDefault
}

// enterScanLane waits for one of the project's scan lanes. The caller
// runs its checks and then calls leave.
func (h *Handlers) enterScanLane(ctx context.Context, projectID string) (leave func(), err error) {
	return h.scanLanes.enter(ctx, projectID, projectScanLanes(ctx, h.Store, h.Logger, projectID))
}
