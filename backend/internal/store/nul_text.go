package store

import (
	"context"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// Postgres cannot keep a NUL character in text, and refuses a JSON value
// holding the escape \u0000 when it reads it as JSON. A request holding
// one is refused before it reaches a handler (api NULTextGuard), and an
// event holding one is refused on its own (SaveEventsSent).

// NULEscapeScan finds the JSON escape \u0000 in bytes read in pieces,
// so a request body is checked as it is read, never held whole. An
// escaped backslash followed by u0000 is ordinary text and not found.
type NULEscapeScan struct {
	odd   bool // the last run of backslashes was odd: the next byte is escaped
	zeros int  // after \u: one more than the zeros seen so far
	Found bool
}

// Scan reads the next piece of the bytes.
func (n *NULEscapeScan) Scan(p []byte) {
	for _, b := range p {
		if n.Found {
			return
		}
		if n.zeros > 0 {
			if b == '0' {
				n.zeros++
				if n.zeros == 5 {
					n.Found = true
				}
				continue
			}
			n.zeros = 0
		}
		if b == '\\' {
			n.odd = !n.odd
			continue
		}
		if n.odd && b == 'u' {
			n.zeros = 1
		}
		n.odd = false
	}
}

// HoldsNULEscape reports JSON text holding the escape \u0000.
func HoldsNULEscape(b []byte) bool {
	var n NULEscapeScan
	n.Scan(b)
	return n.Found
}

// unstorableEvent reports an event Postgres cannot keep in any case: an
// id or type holding a NUL character. One too long to index is found by
// eventsTooLongToIndex. Its content is repaired instead (repairJSON).
func unstorableEvent(e *events.Event) bool {
	return unstorableID(e.EventID) || unstorableID(e.ExecutionID) || unstorableID(string(e.EventType))
}

// UnstorableEvents is empty on SQLite, which keeps any text.
func (s *SQLiteStore) UnstorableEvents(ctx context.Context, batch []events.Event) (map[string]bool, error) {
	return nil, nil
}

// UnstorableEvents returns the events of batch whose ids or type Postgres
// cannot keep, so an upload refuses them all at once: a NUL character,
// or an entry too long for an index, as Postgres itself finds. Their
// content is repaired instead (RepairEvents), never refused.
func (s *PostgresStore) UnstorableEvents(ctx context.Context, batch []events.Event) (map[string]bool, error) {
	out := map[string]bool{} // max: one entry per event of the batch
	rest := make([]events.Event, 0, len(batch))
	for i := range batch {
		if unstorableEvent(&batch[i]) {
			out[batch[i].EventID] = true
		} else {
			rest = append(rest, batch[i])
		}
	}
	long, err := s.eventsTooLongToIndex(ctx, rest)
	if err != nil {
		return nil, err
	}
	for id := range long {
		out[id] = true
	}
	return out, nil
}

// RepairEvents changes nothing on SQLite, which keeps any text as sent.
func (s *SQLiteStore) RepairEvents(batch []events.Event) int { return 0 }

// RepairEvents repairs, in place, event content Postgres cannot keep or
// read back (repairJSON), so the event is saved and every check reads
// it (owner decision of 18 December 2026, repair and keep). It returns
// how many repairs were made.
func (s *PostgresStore) RepairEvents(batch []events.Event) int {
	n := 0
	for i := range batch {
		if fixed, k := repairJSON(batch[i].Payload); k > 0 {
			batch[i].Payload = fixed
			n += k
		}
	}
	return n
}

// RepairRunText changes nothing on SQLite, which keeps any text as sent.
func (s *SQLiteStore) RepairRunText(e *events.Execution) int { return 0 }

// RepairRunText replaces each NUL character in a run's own text (its
// summaries, crash text and SDK fields, never its ids) with the
// replacement character U+FFFD, so a run end holding one is saved and
// checked. Text that is not UTF-8, or half a character, never reaches
// here: decoding a request already replaces it with U+FFFD.
func (s *PostgresStore) RepairRunText(e *events.Execution) int {
	n := 0
	for _, f := range []*string{&e.InputSummary, &e.OutputSummary, &e.CrashSignature, &e.CrashType, &e.SDKVersion, &e.SDKLanguage} {
		if k := strings.Count(*f, "\x00"); k > 0 {
			*f = strings.ReplaceAll(*f, "\x00", "\uFFFD")
			n += k
		}
	}
	return n
}

// repairJSON returns JSON Postgres can keep and read: each NUL escape,
// unpaired surrogate escape and byte that is not UTF-8 inside a string
// becomes the replacement character U+FFFD, and each number beyond
// Postgres's range becomes a string of its own digits. It returns the
// bytes unchanged, and 0, when nothing needs repair. The bytes must
// already be valid JSON apart from their UTF-8.
func repairJSON(b []byte) ([]byte, int) {
	if utf8.Valid(b) && !HoldsNULEscape(b) && !jsonbCannotRead(b) {
		return b, 0
	}
	const fffd = `\ufffd`
	out := make([]byte, 0, len(b)+16)
	n := 0
	inString := false
	for i := 0; i < len(b); {
		c := b[i]
		if !inString {
			if c == '"' {
				inString = true
			} else if c == '-' || (c >= '0' && c <= '9') {
				j := i
				for j < len(b) && strings.IndexByte("0123456789.eE+-", b[j]) >= 0 {
					j++
				}
				if numberOutOfRange(string(b[i:j])) {
					out = append(append(append(out, '"'), b[i:j]...), '"')
					n++
				} else {
					out = append(out, b[i:j]...)
				}
				i = j
				continue
			}
			out = append(out, c)
			i++
			continue
		}
		switch {
		case c == '"':
			inString = false
			out = append(out, c)
			i++
		case c == '\\' && i+1 < len(b) && b[i+1] == 'u' && i+6 <= len(b):
			unit, err := strconv.ParseUint(string(b[i+2:i+6]), 16, 16)
			switch {
			case err != nil:
				out = append(out, b[i:i+6]...)
			case unit == 0:
				out = append(out, fffd...)
				n++
			case unit >= 0xD800 && unit <= 0xDBFF:
				if i+12 <= len(b) && b[i+6] == '\\' && b[i+7] == 'u' {
					if low, err := strconv.ParseUint(string(b[i+8:i+12]), 16, 16); err == nil && low >= 0xDC00 && low <= 0xDFFF {
						out = append(out, b[i:i+12]...)
						i += 12
						continue
					}
				}
				out = append(out, fffd...)
				n++
			case unit >= 0xDC00 && unit <= 0xDFFF:
				out = append(out, fffd...)
				n++
			default:
				out = append(out, b[i:i+6]...)
			}
			i += 6
		case c == '\\' && i+1 < len(b):
			out = append(out, b[i:i+2]...)
			i += 2
		default:
			r, size := utf8.DecodeRune(b[i:])
			if r == utf8.RuneError && size <= 1 {
				out = append(out, fffd...)
				n++
				i++
				continue
			}
			out = append(out, b[i:i+size]...)
			i += size
		}
	}
	return out, n
}

// Postgres's limits for a JSON number, measured on Postgres 17: the
// leading digit at most at 10^131071, at most 16383 digits after the
// point, and an exponent at most 2^30 - 1 either way, which matters
// only for zero (any other number meets one of the first two limits
// sooner).
const (
	jsonbMaxLeadingPower  = 131071
	jsonbMaxFractionDigit = 16383
	jsonbMaxExponent      = 1073741823
)

// jsonbCannotRead reports JSON that Postgres keeps as text but refuses to
// read as JSON, which every check reading event content does: an
// unpaired UTF-16 surrogate escape, or a number outside the limits
// above. The bytes must already be valid JSON.
func jsonbCannotRead(b []byte) bool {
	inString, pendingHigh := false, false
	for i := 0; i < len(b); i++ {
		c := b[i]
		if !inString {
			if c == '"' {
				inString = true
			} else if c == '-' || (c >= '0' && c <= '9') {
				j := i
				for j < len(b) && strings.IndexByte("0123456789.eE+-", b[j]) >= 0 {
					j++
				}
				if numberOutOfRange(string(b[i:j])) {
					return true
				}
				i = j - 1
			}
			continue
		}
		if c != '\\' {
			if pendingHigh {
				return true
			}
			if c == '"' {
				inString = false
			}
			continue
		}
		i++
		// Content cut off inside an escape is not JSON at all.
		if i >= len(b) || (b[i] == 'u' && i+5 > len(b)) {
			return true
		}
		if b[i] != 'u' {
			if pendingHigh {
				return true
			}
			continue
		}
		unit, err := strconv.ParseUint(string(b[i+1:i+5]), 16, 16)
		if err != nil {
			return true
		}
		i += 4
		switch {
		case unit >= 0xD800 && unit <= 0xDBFF:
			if pendingHigh {
				return true
			}
			pendingHigh = true
		case unit >= 0xDC00 && unit <= 0xDFFF:
			if !pendingHigh {
				return true
			}
			pendingHigh = false
		default:
			if pendingHigh {
				return true
			}
		}
	}
	return false
}

// numberOutOfRange reports a JSON number Postgres cannot read.
func numberOutOfRange(n string) bool {
	n = strings.TrimPrefix(n, "-")
	mantissa, exp := n, int64(0)
	if k := strings.IndexAny(n, "eE"); k >= 0 {
		mantissa = n[:k]
		e, err := strconv.ParseInt(strings.TrimPrefix(n[k+1:], "+"), 10, 64)
		if err != nil || e > jsonbMaxExponent || e < -jsonbMaxExponent {
			return true
		}
		exp = e
	}
	whole, frac, _ := strings.Cut(mantissa, ".")
	if int64(len(frac))-exp > jsonbMaxFractionDigit {
		return true
	}
	if k := strings.IndexFunc(whole, func(r rune) bool { return r != '0' }); k >= 0 {
		return int64(len(whole)-1-k)+exp > jsonbMaxLeadingPower
	}
	if k := strings.IndexFunc(frac, func(r rune) bool { return r != '0' }); k >= 0 {
		return int64(-(k+1))+exp > jsonbMaxLeadingPower
	}
	return false // zero
}

// RewrittenByDecoding reports a JSON string, as sent, that decoding
// changes: it holds bytes that are not UTF-8 or an unpaired surrogate
// escape, each of which decodes to U+FFFD. Two different ids sent this
// way could decode to one id, so an id like that is refused.
func RewrittenByDecoding(raw []byte) bool {
	return !utf8.Valid(raw) || jsonbCannotRead(raw)
}
