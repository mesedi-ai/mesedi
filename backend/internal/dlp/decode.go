package dlp

import (
	"sort"
	"strings"
	"unicode/utf8"
)

// Decoding for the secret scan (outside review round 6, N22; owner
// decision of 2 December 2026). A key written with an invisible character
// inside it, with "%5F" for its underscore, or with "&#103;" for a letter
// is one step from usable, so text is also scanned as decoded and the
// matching span of the original is removed.
//
// The decoding is a fixed list, identical in this file, sdk-python
// mesedi/_redact.py and sdk-typescript src/redact_decode.ts: the SDKs remove
// secrets before signing, so if they decoded differently from the backend
// the backend would rewrite reports an SDK had signed. That is why there
// is no Unicode letter folding (NFKC) here: its tables follow the Unicode
// version of each runtime, and the runtimes differ.
//
// Each pass, left to right:
//   - a character on the ignorable list is dropped;
//   - "&#N;" (1 to 7 decimal digits) or "&#xH;" (1 to 6 hex digits) for a
//     valid code point, after any number of leading zeros and with or
//     without the ";", becomes that character (dropped if ignorable);
//   - "&name;" for a name in namedRefs becomes its character, and the
//     names HTML reads with no ";" (legacyRefs) are read without one;
//   - "%HH" for a value from 00 to 7F becomes that ASCII character;
//   - a backslash before "_" or "-" is dropped (markdown escapes them),
//     and "\n", "\t", "\r", "\b" and "\f" become the control characters
//     they stand for;
//   - anything else is kept.
// The invisible characters are dropped first, in a pass of their own;
// then passes repeat until nothing changes, at most three (so "%255F" and
// "&amp;#95;" read as "_"), and the positions are carried through every
// pass so the span removed is the span of the text as sent (outside
// review round 7, N30; owner decision G4, 3 December 2026). Where an
// invisible character was dropped is kept too: the scan reads it as the
// boundary it is in the text as sent.

// Ignorable reports whether r is on the fixed list of invisible
// characters both scans drop: soft hyphen, combining grapheme joiner,
// Arabic letter mark, the Hangul fillers, the Khmer inherent vowels, the
// Mongolian free variation selectors and vowel separator, the zero-width
// characters and direction marks, the embeddings and isolates, the word
// joiner and invisible operators, the variation selectors, the byte order
// mark, the specials U+FFF0 to U+FFF8, the shorthand format controls,
// the musical formatting characters and the tag characters: every
// default-ignorable code point Unicode lists (the last two were added
// after the batch 12 attack review). Written as fixed ranges, so no
// runtime Unicode table is involved; the injection scan
// (internal/detectors) and both SDKs use the same list.
func Ignorable(r rune) bool {
	switch {
	case r == 0x00AD, r == 0x034F, r == 0x061C, r == 0x3164, r == 0xFEFF, r == 0xFFA0:
		return true
	case r >= 0x115F && r <= 0x1160, r >= 0x17B4 && r <= 0x17B5,
		r >= 0x180B && r <= 0x180F, r >= 0x200B && r <= 0x200F,
		r >= 0x202A && r <= 0x202E, r >= 0x2060 && r <= 0x206F,
		r >= 0xFE00 && r <= 0xFE0F, r >= 0xFFF0 && r <= 0xFFF8,
		r >= 0x1BCA0 && r <= 0x1BCA3, r >= 0x1D173 && r <= 0x1D17A,
		r >= 0xE0000 && r <= 0xE0FFF:
		return true
	}
	return false
}

// namedRefs is the fixed set of HTML named references decoded: the five
// XML ones, the names of characters keys are written with, and the names
// of invisible characters and spaces.
var namedRefs = map[string]rune{
	"amp": '&', "lt": '<', "gt": '>', "quot": '"', "apos": '\'',
	"lowbar": '_', "UnderBar": '_', "period": '.', "colon": ':',
	"equals": '=', "sol": '/', "num": '#', "percnt": '%', "plus": '+',
	"shy": 0x00AD, "zwnj": 0x200C, "zwj": 0x200D, "lrm": 0x200E, "rlm": 0x200F,
	"nbsp": 0x00A0, "hyphen": 0x2010,
}

// decodeForSecrets drops the invisible characters, then runs decodePass
// until nothing changes, at most three times. It returns the decoded text;
// for every byte of it, the byte offset in the input where the character
// it came from starts, plus one final entry equal to len(input); and the
// gaps: each byte with an invisible character dropped just before it, plus
// one entry for the end. The first pass, which only drops, is not one of
// the three, so an invisible character inside a code does not use up a
// layer (batch 12 attack review, fourth pass).
//
// With reveal, text hidden in tag characters (U+E0020 to U+E007E, an
// invisible copy of printable ASCII) is read as the letters it mirrors
// instead of dropped, a tag letter written as a code too. sawTag, when not
// nil, is set if any tag letter was met (owner decision, batch 12 attack
// review, fourth pass).
func decodeForSecrets(in string, reveal bool, sawTag *bool) (string, []int, []bool) {
	var tags DecodeKind
	if reveal {
		tags = decodeTagLetters
	}
	cur, pos, gaps := decodePassWith(in, nil, tags, sawTag)
	for round := 0; round < 3; round++ {
		next, idx, nextGaps := decodePassWith(cur, gaps, DecodeBackslash|DecodePercent|decodeRefs|tags, sawTag)
		if next == cur {
			break
		}
		composed := make([]int, len(idx))
		for i, j := range idx {
			composed[i] = pos[j]
		}
		cur, pos, gaps = next, composed, nextGaps
	}
	return cur, pos, gaps
}

// DecodeKind selects the codes one decoding pass reads.
type DecodeKind uint8

const (
	// DecodeBackslash reads \x, \u, \u{..}, \U, octal and \n, \t, \r,
	// \b, \f and \v escapes and a
	// backslash before "_", "-" or "/".
	DecodeBackslash DecodeKind = 1 << iota
	// DecodePercent reads percent codes, plain and UTF-8.
	DecodePercent
	decodeRefs       // the secret scan's HTML character references
	decodeTagLetters // tag letters read as the ASCII they mirror
)

// isTagLetter reports whether r is a tag character that mirrors a
// printable ASCII character. The language tag and the cancel tag are not.
func isTagLetter(r rune) bool { return r >= 0xE0020 && r <= 0xE007E }

// decodePassWith is decodePass, reading only the kinds of code given.
// inGaps marks each byte of in with an invisible character dropped just
// before it, plus one entry for the end (nil: none).
func decodePassWith(in string, inGaps []bool, kinds DecodeKind, sawTag *bool) (string, []int, []bool) {
	refs := kinds&decodeRefs != 0
	var b strings.Builder
	idx := make([]int, 0, len(in)+1)
	gaps := make([]bool, 0, len(in)+1)
	dropped := false // an invisible character dropped since the last kept one
	// Whether the last kept character was a tag letter read as the letter
	// it mirrors. Hidden text and the visible text beside it are two
	// strands, so each boundary between them is a gap: a key hidden in tag
	// letters right after "Note" does not touch the "e" (batch 12 attack
	// review, fifth pass).
	lastRevealed := false
	emit := func(r rune, at int) {
		gap := dropped || inGaps != nil && inGaps[at]
		revealed := false
		if isTagLetter(r) {
			if sawTag != nil {
				*sawTag = true
			}
			if kinds&decodeTagLetters != 0 {
				r -= 0xE0000
				revealed = true
			}
		}
		if Ignorable(r) || combiningMark(r) {
			dropped = true
			return
		}
		gap = gap || b.Len() > 0 && revealed != lastRevealed
		dropped, lastRevealed = false, revealed
		n := b.Len()
		b.WriteRune(r)
		for i := n; i < b.Len(); i++ {
			idx = append(idx, at)
			gaps = append(gaps, gap && i == n)
		}
	}
	for i := 0; i < len(in); {
		r, size := utf8.DecodeRuneInString(in[i:])
		switch {
		case r == '&' && refs:
			if cp, n, ok := charRef(in[i:]); ok {
				emit(cp, i)
				i += n
				continue
			}
		case r == '\\' && kinds&DecodeBackslash != 0:
			if cp, n, ok := backslashEscape(in[i:]); ok {
				emit(cp, i)
				i += n
				continue
			}
		case r == '%' && kinds&DecodePercent != 0:
			if cp, n, ok := percentCode(in[i:]); ok {
				emit(cp, i)
				i += n
				continue
			}
		}
		emit(r, i)
		i += size
	}
	idx = append(idx, len(in))
	gaps = append(gaps, dropped || inGaps != nil && inGaps[len(in)])
	return b.String(), idx, gaps
}

// controlEscapes are the one-letter escapes JSON and most languages write
// for control characters.
var controlEscapes = map[byte]rune{'n': '\n', 't': '\t', 'r': '\r', 'b': '\b', 'f': '\f', 'v': '\v'}

// combiningMark reports whether r is in one of the blocks of combining
// marks: the accents and overlays a font draws on the character before.
// One inside a key ("sk-proj-abcd\u0332efgh...") leaves it readable and
// broke the match, so the secret scan drops them as it drops invisible
// characters (batch 12 attack review, fifth pass). Fixed ranges, as
// Ignorable, so both SDKs drop the same ones.
func combiningMark(r rune) bool {
	return r >= 0x0300 && r <= 0x036F || r >= 0x1AB0 && r <= 0x1AFF || r >= 0x1DC0 && r <= 0x1DFF ||
		r >= 0x20D0 && r <= 0x20FF || r >= 0xFE20 && r <= 0xFE2F
}

// legacyRefs are the names on namedRefs that HTML also reads with no
// closing ";": "&nbspx" is a no-break space and "x" (batch 12 attack
// review, second pass).
var legacyRefs = []string{"amp", "lt", "gt", "quot", "nbsp", "shy"}

// charRef reads a character reference at the start of s. "&#N" or "&#xH"
// is any number of leading zeros, then at most 7 decimal or 6 hex digits
// for a valid code point, with the ";" after it read when there is one,
// as browsers read "&#95A" as "_" then "A". "&name;" is a name on
// namedRefs, and one of legacyRefs is read with no ";" too. It reads at
// most a few letters past the "&", so text of many "&" is read in time
// that grows with its length.
func charRef(s string) (rune, int, bool) {
	if len(s) < 2 {
		return 0, 0, false
	}
	if s[1] == '#' {
		j, base, limit := 2, 10, 7
		if j < len(s) && (s[j] == 'x' || s[j] == 'X') {
			j, base, limit = 3, 16, 6
		}
		k := j
		for k < len(s) && s[k] == '0' {
			k++
		}
		sig := k
		for k < len(s) {
			if _, ok := digitValue(s[k], base); !ok {
				break
			}
			k++
		}
		if k == j || k-sig > limit {
			return 0, 0, false
		}
		cp := 0
		for q := sig; q < k; q++ {
			d, _ := digitValue(s[q], base)
			cp = cp*base + d
		}
		if !validCodePoint(cp) {
			return 0, 0, false
		}
		if k < len(s) && s[k] == ';' {
			k++
		}
		return rune(cp), k, true
	}
	k := 1
	for k < len(s) && k <= 10 && (s[k]|0x20 >= 'a' && s[k]|0x20 <= 'z') {
		k++
	}
	if k < len(s) && s[k] == ';' {
		if r, ok := namedRefs[s[1:k]]; ok {
			return r, k + 1, true
		}
	}
	for _, name := range legacyRefs {
		if strings.HasPrefix(s[1:], name) {
			return namedRefs[name], 1 + len(name), true
		}
	}
	return 0, 0, false
}

func digitValue(c byte, base int) (int, bool) {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0'), true
	case base == 16 && c >= 'a' && c <= 'f':
		return int(c-'a') + 10, true
	case base == 16 && c >= 'A' && c <= 'F':
		return int(c-'A') + 10, true
	}
	return 0, false
}

func hexByte(a, b byte) (int, bool) {
	hi, ok1 := digitValue(a, 16)
	lo, ok2 := digitValue(b, 16)
	return hi*16 + lo, ok1 && ok2
}

// ScanAndRedactDecoded is ScanAndRedact over the text as sent and over its
// decoded form together; a match in the decoded form removes the span of
// the text it was decoded from (see redactDecodedOnce). Hits are in the
// order of the text.
//
// The whole is repeated on its own result until nothing more is found, at
// most redactRounds times, as both SDKs do. A match can be skipped because
// it touches a letter that belongs to a key seen only once decoded
// ("x\u200b123-45-6789AKIA\u200b..."); once that key is replaced, the
// match no longer touches anything. Done once, the text an SDK signed
// still held the number and the backend's own pass rewrote it (batch 12
// attack review, third pass).
func (s *Scanner) ScanAndRedactDecoded(input string) (string, []Hit) {
	out, hits := s.redactDecodedOnce(input)
	for round := 1; round < redactRounds && len(hits) > 0; round++ {
		next, more := s.redactDecodedOnce(out)
		if len(more) == 0 {
			break
		}
		out, hits = next, append(hits, more...)
	}
	return out, hits
}

// redactRounds bounds the repeats of ScanAndRedactDecoded; the SDKs use
// the same number.
const redactRounds = 8

// redactDecodedOnce is one round of ScanAndRedactDecoded. The text as sent
// and its decoded readings are all scanned, and a match in a reading
// removes the span of the text it was decoded from; where matches overlap
// the longer span is removed. Scanning the readings of the text as sent,
// not of what the first scan left, matters when an invisible character or
// a code sits inside a key after the part that is already a key: the first
// scan removes that part, and the decoded form of what it leaves
// ("[REDACTED:...]" then the rest of the key) matches nothing, so the rest
// stayed (batch 12 attack review, fourth pass).
//
// The readings are the text with invisible characters dropped and nothing
// decoded, and the text fully decoded. Decoding can take a key's first
// characters into a code before it: "\rk_live_..." reads "\r" as a line
// break, "C:\123-45-6789" reads "\123" as "S", "50%4111..." reads "%41"
// as "A". With an invisible character also inside the key, only the
// reading that decodes nothing still finds it (batch 12 attack review,
// fifth pass). Text with tag letters is also read with them revealed, both
// ways.
func (s *Scanner) redactDecodedOnce(input string) (string, []Hit) {
	hits := s.Scan(input)
	type reading struct {
		text string
		idx  []int
		gaps []bool
	}
	sawTag := false
	var readings []reading
	add := func(text string, idx []int, gaps []bool) { readings = append(readings, reading{text, idx, gaps}) }
	add(decodePassWith(input, nil, 0, &sawTag))
	add(decodeForSecrets(input, false, &sawTag))
	if sawTag {
		// Text hidden in tag letters, read as the letters it mirrors.
		add(decodePassWith(input, nil, decodeTagLetters, nil))
		add(decodeForSecrets(input, true, nil))
	}
	var extra []Hit
	seen := map[string]bool{input: true}
	for _, r := range readings {
		if seen[r.text] {
			continue
		}
		seen[r.text] = true
		for _, h := range s.scan(r.text, r.gaps) {
			h.Start, h.End = r.idx[h.Start], r.idx[h.End]
			extra = append(extra, h)
		}
	}
	if len(extra) > 0 {
		hits = append(hits, extra...)
		sort.SliceStable(hits, func(i, j int) bool {
			if hits[i].Start != hits[j].Start {
				return hits[i].Start < hits[j].Start
			}
			return hits[i].End > hits[j].End
		})
		hits = mergeOverlapping(hits)
	}
	return s.Redact(input, hits), hits
}

// backslashEscape reads, at the start of s: a backslash before "_" or
// "-" (markdown's escape) or "/" (JSON's, which PHP writes for every
// slash, so a key's "/" reads "\/"); \n, \t, \r, \b, \f or \v; \xHH; \uHHHH, a
// surrogate pair of them, or
// \u{H...}; \UHHHHHHHH; or a three-digit octal escape \[0-3][0-7][0-7]
// (batch 12 attack review).
func backslashEscape(s string) (rune, int, bool) {
	if len(s) < 2 {
		return 0, 0, false
	}
	switch c := s[1]; {
	case c == '_' || c == '-' || c == '/':
		return rune(c), 2, true
	case c == 'n' || c == 't' || c == 'r' || c == 'b' || c == 'f' || c == 'v':
		// A typed "\n" before a key is a line break in double-encoded
		// JSON and stack traces, not the letter n touching the key
		// (batch 12 attack review, third pass).
		return controlEscapes[c], 2, true
	case c == 'x':
		return hexEscape(s, 2, 2)
	case c == 'U':
		return hexEscape(s, 2, 8)
	case c == 'u' && len(s) > 2 && s[2] == '{':
		// The "}" is looked for in the next ten bytes only, so text of
		// many "\u{" is read in time that grows with its length.
		end := strings.IndexByte(s[:min(len(s), 10)], '}')
		if end < 4 || end > 9 {
			return 0, 0, false
		}
		cp, _, ok := hexEscape(s[:end], 3, end-3)
		return cp, end + 1, ok
	case c == 'u':
		hi, ok := hexValue(s, 2, 4)
		if !ok {
			return 0, 0, false
		}
		if hi >= 0xD800 && hi <= 0xDBFF && len(s) >= 12 && s[6] == '\\' && s[7] == 'u' {
			if lo, ok := hexValue(s, 8, 4); ok && lo >= 0xDC00 && lo <= 0xDFFF {
				return rune(0x10000 + (hi-0xD800)<<10 + (lo - 0xDC00)), 12, true
			}
		}
		if !validCodePoint(hi) {
			return 0, 0, false
		}
		return rune(hi), 6, true
	case c >= '0' && c <= '3':
		if len(s) < 4 || s[2] < '0' || s[2] > '7' || s[3] < '0' || s[3] > '7' {
			return 0, 0, false
		}
		cp := int(c-'0')*64 + int(s[2]-'0')*8 + int(s[3]-'0')
		if !validCodePoint(cp) {
			return 0, 0, false
		}
		return rune(cp), 4, true
	}
	return 0, 0, false
}

// hexEscape reads n hex digits at s[at:] as one code point, with the
// escape's length.
func hexEscape(s string, at, n int) (rune, int, bool) {
	cp, ok := hexValue(s, at, n)
	if !ok || !validCodePoint(cp) {
		return 0, 0, false
	}
	return rune(cp), at + n, true
}

func hexValue(s string, at, n int) (int, bool) {
	if len(s) < at+n {
		return 0, false
	}
	cp := 0
	for k := at; k < at+n; k++ {
		d, ok := digitValue(s[k], 16)
		if !ok {
			return 0, false
		}
		cp = cp*16 + d
	}
	return cp, true
}

// percentCode reads %HH for a plain character, or the %HH codes of one
// character in UTF-8 ("%E2%80%8B", a zero-width space), at the start of s
// (batch 12 attack review).
func percentCode(s string) (rune, int, bool) {
	v, ok := percentByte(s, 0)
	if !ok {
		return 0, 0, false
	}
	if v <= 0x7F {
		return rune(v), 3, true
	}
	var need int
	switch {
	case v >= 0xC2 && v <= 0xDF:
		need = 1
	case v >= 0xE0 && v <= 0xEF:
		need = 2
	case v >= 0xF0 && v <= 0xF4:
		need = 3
	default:
		return 0, 0, false
	}
	buf := []byte{v}
	for k := 1; k <= need; k++ {
		c, ok := percentByte(s, 3*k)
		if !ok {
			return 0, 0, false
		}
		buf = append(buf, c)
	}
	r, size := utf8.DecodeRune(buf)
	// Invalid bytes decode as one byte of RuneError; "%EF%BF%BD" is the
	// valid code of RuneError itself and is read like any other character.
	if size != len(buf) || !validCodePoint(int(r)) {
		return 0, 0, false
	}
	return r, 3 * (need + 1), true
}

func percentByte(s string, at int) (byte, bool) {
	if len(s) < at+3 || s[at] != '%' {
		return 0, false
	}
	v, ok := hexByte(s[at+1], s[at+2])
	return byte(v), ok
}

func validCodePoint(cp int) bool {
	return cp > 0 && cp <= 0x10FFFF && (cp < 0xD800 || cp > 0xDFFF)
}

// DecodeAt reads one code of the kind given at the start of s, as the
// secret scan reads it, and returns its character and length; never an
// HTML character reference. The prompt-injection scan reads HTML codes with
// the full HTML table and the other kinds with this, so both scans read the
// same forms, and it counts each character's layers of each kind (batch 12
// attack review).
func DecodeAt(s string, kind DecodeKind) (rune, int, bool) {
	switch {
	case s == "":
	case s[0] == '\\' && kind&DecodeBackslash != 0:
		return backslashEscape(s)
	case s[0] == '%' && kind&DecodePercent != 0:
		return percentCode(s)
	}
	return 0, 0, false
}
