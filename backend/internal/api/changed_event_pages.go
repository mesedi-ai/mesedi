// How often an upload holding a changed event may page the operator.
//
// Any project's key can send one event id twice with different content,
// so without a limit a misbehaving or hostile key could page the
// operator once per upload and bury real outages. Every such upload is
// still refused with 409 and logged as an error; the page for this cause
// is sent at most once per project per interval, and names the project.
// The operator sets the interval in minutes with
// MESEDI_CHANGED_EVENT_PAGE_MINUTES: default 60, and 0 pages every time
// (owner decision, 18 December 2026: "Operator setting, hourly").

package api

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	changedEventPageEnvSource = "MESEDI_CHANGED_EVENT_PAGE_MINUTES"
	changedEventPageDefault   = 60 * time.Minute
	// changedEventPageMaxMinutes is one week.
	changedEventPageMaxMinutes = 7 * 24 * 60
	// changedEventPageMaxProjects caps the remembered projects; past it,
	// entries whose interval has ended are evicted first.
	changedEventPageMaxProjects = 10000
)

// pageLimiter remembers when each project last paged for this cause.
type pageLimiter struct {
	mu    sync.Mutex
	every time.Duration
	last  map[string]time.Time // max: changedEventPageMaxProjects entries, one per project
}

// The cause is logged with each refusal. Both causes share one allowance
// per project (owner decision, 18 December 2026): a client can produce
// either, by changing an event, sending two different copies at once, or
// changing an event saved before migration 068, so neither is a signal a
// client cannot raise.
const (
	pageCauseClient = "client"
	pageCauseStore  = "store"
)

var changedEventPages = &pageLimiter{every: changedEventPageDefault, last: make(map[string]time.Time)}

// allow reports whether key (a project) may page now, and if so records
// it.
func (p *pageLimiter) allow(key string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.every <= 0 {
		return true
	}
	if at, ok := p.last[key]; ok && now.Sub(at) < p.every {
		return false
	}
	if len(p.last) >= changedEventPageMaxProjects {
		for id, at := range p.last {
			if now.Sub(at) >= p.every {
				delete(p.last, id)
			}
		}
		if len(p.last) >= changedEventPageMaxProjects {
			// Every remembered project paged within the interval: evict
			// the oldest so the newest project still pages.
			oldest, at := "", now
			for id, t := range p.last {
				if t.Before(at) {
					oldest, at = id, t
				}
			}
			delete(p.last, oldest)
		}
	}
	p.last[key] = now
	return true
}

// SetChangedEventPageInterval sets the interval for the whole server;
// 0 pages every time.
func SetChangedEventPageInterval(d time.Duration) {
	changedEventPages.mu.Lock()
	defer changedEventPages.mu.Unlock()
	changedEventPages.every = d
	changedEventPages.last = make(map[string]time.Time)
}

// ParseChangedEventPageMinutes reads the operator's interval as written
// in the environment: a whole number of minutes from 0 to one week and
// nothing else.
func ParseChangedEventPageMinutes(raw string) (time.Duration, error) {
	m, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("%q is not a whole number of minutes", raw)
	}
	if m < 0 || m > changedEventPageMaxMinutes {
		return 0, fmt.Errorf("%d is outside 0 to %d minutes", m, changedEventPageMaxMinutes)
	}
	return time.Duration(m) * time.Minute, nil
}

// ChangedEventPageEnv names the environment variable the API server
// reads for the interval.
func ChangedEventPageEnv() string { return changedEventPageEnvSource }
