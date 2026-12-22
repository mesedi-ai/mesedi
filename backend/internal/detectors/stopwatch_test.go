package detectors

import "testing"

// skipStopwatchUnderRace skips a test whose whole purpose is a time
// bound. Under the race detector scanning runs 10 to 30 times slower,
// so a bound measured there says nothing about the scanner; the plain
// run enforces it. Such a test runs on one goroutine, so the race
// detector has nothing to find in it.
func skipStopwatchUnderRace(t *testing.T) {
	t.Helper()
	if raceDetectorOn {
		t.Skip("a time bound means nothing under the race detector; the plain run enforces it")
	}
}
