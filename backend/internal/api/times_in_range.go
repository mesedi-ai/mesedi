package api

import "time"

// A time outside the years 1 to 9999 (in UTC) is saved by both databases
// but cannot be written back in a JSON reply, so every read of its run
// would fail. Such a time is refused as it arrives.
const (
	reasonTimeOutOfRange = "its timestamp is outside the years 1 to 9999"
	runTimeOutOfRange    = "started_at and ended_at must fall in the years 1 to 9999"
)

// timeOutOfRange reports a time no reply could carry.
func timeOutOfRange(t time.Time) bool {
	y := t.UTC().Year()
	return y < 1 || y > 9999
}

// runTimesOutOfRange reports a run whose start or end no reply could carry.
func runTimesOutOfRange(start time.Time, end *time.Time) bool {
	return timeOutOfRange(start) || (end != nil && timeOutOfRange(*end))
}
