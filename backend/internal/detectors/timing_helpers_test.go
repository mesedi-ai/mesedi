package detectors

import (
	"math"
	"time"
)

// fastestOfThree runs f three times and returns the shortest time. The
// speed tests compare one text's scan with another's; a single run can
// be slowed by whatever else the machine is doing (one took 4.8 seconds
// instead of under 1 while other test suites ran), but a scan that is
// really slow is slow every time, so the fastest run is the fair one.
func fastestOfThree(f func()) time.Duration {
	fastest := time.Duration(math.MaxInt64)
	for range 3 {
		start := time.Now()
		f()
		if took := time.Since(start); took < fastest {
			fastest = took
		}
	}
	return fastest
}
