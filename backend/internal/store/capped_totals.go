package store

import (
	"errors"
	"math"
	"strconv"
)

// A client sends its runs' tokens and cost, and its model calls' tokens
// and cost inside event content. None of them is bounded, so a total or
// a read of them must never fail: one run claiming the largest number
// would otherwise break every report that adds it up, for the whole
// project, until the run is deleted. Totals in the database stop at the
// largest value their type holds (the queries adding up
// estimated_cost_usd, total_tokens_in and total_tokens_out), and numbers
// read from event content go through eventNumber.

// eventNumber reads a number from event content however the database
// returned it. A number beyond float64 stops at its largest value; text
// that is not a number, and a missing value, count as 0.
func eventNumber(v any) float64 { // any: each database driver returns a scanned number as its own type
	switch n := v.(type) {
	case float64:
		return finiteNumber(n)
	case int64:
		return float64(n)
	case []byte:
		return eventNumber(string(n))
	case string:
		f, err := strconv.ParseFloat(n, 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return 0
		}
		return finiteNumber(f)
	}
	return 0
}

// finiteNumber stops infinities at the largest float64 and reads NaN as 0.
func finiteNumber(f float64) float64 {
	switch {
	case math.IsNaN(f):
		return 0
	case math.IsInf(f, 1):
		return math.MaxFloat64
	case math.IsInf(f, -1):
		return -math.MaxFloat64
	}
	return f
}

// tokenCount converts a number read from event content to a token count,
// stopping at the largest int either way.
func tokenCount(f float64) int {
	switch {
	case f >= math.MaxInt:
		return math.MaxInt
	case f <= math.MinInt:
		return math.MinInt
	}
	return int(f)
}

// cappedTokenSum adds two token totals, stopping at the largest int64
// rather than wrapping round to a negative total.
func cappedTokenSum(a, b int64) int64 {
	switch {
	case b > 0 && a > math.MaxInt64-b:
		return math.MaxInt64
	case b < 0 && a < math.MinInt64-b:
		return math.MinInt64
	}
	return a + b
}
