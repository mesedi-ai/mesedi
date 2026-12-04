package dlp

import (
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
// mesedi/_redact.py and sdk-typescript src/redact.ts: the SDKs remove
// secrets before signing, so if they decoded differently from the backend
// the backend would rewrite reports an SDK had signed. That is why there
// is no Unicode letter folding (NFKC) here: its tables follow the Unicode
// version of each runtime, and the runtimes differ.
//
// One pass, left to right:
//   - a character on the ignorable list is dropped;
//   - "&#N;" (1 to 7 decimal digits) or "&#xH;" (1 to 6 hex digits) for a
//     valid code point becomes that character (dropped if ignorable);
//   - "&name;" for a name in namedRefs becomes its character;
//   - "%HH" for a value from 00 to 7F becomes that ASCII character;
//   - anything else is kept.

// ignorable lists the invisible characters dropped before matching: soft
// hyphen, combining grapheme joiner, Arabic letter mark, Mongolian vowel
// separator, zero-width space, non-joiner and joiner, the direction marks
// and embeddings, word joiner and invisible operators, the isolates, and
// the byte order mark.
func ignorable(r rune) bool {
	switch {
	case r == 0x00AD, r == 0x034F, r == 0x061C, r == 0x180E, r == 0xFEFF:
		return true
	case r >= 0x200B && r <= 0x200F, r >= 0x202A && r <= 0x202E,
		r >= 0x2060 && r <= 0x2064, r >= 0x2066 && r <= 0x2069:
		return true
	}
	return false
}

// namedRefs is the fixed set of HTML named references decoded: the five
// XML ones and the names of characters keys are written with.
var namedRefs = map[string]rune{
	"amp": '&', "lt": '<', "gt": '>', "quot": '"', "apos": '\'',
	"lowbar": '_', "UnderBar": '_', "period": '.', "colon": ':',
	"equals": '=', "sol": '/', "num": '#', "percnt": '%', "plus": '+',
}

// decodeForSecrets returns the decoded text and, for every byte of it, the
// byte offset in the input where the character it came from starts, plus
// one final entry equal to len(input).
func decodeForSecrets(in string) (string, []int) {
	var b strings.Builder
	idx := make([]int, 0, len(in)+1)
	emit := func(r rune, at int) {
		if ignorable(r) {
			return
		}
		n := b.Len()
		b.WriteRune(r)
		for i := n; i < b.Len(); i++ {
			idx = append(idx, at)
		}
	}
	for i := 0; i < len(in); {
		r, size := utf8.DecodeRuneInString(in[i:])
		switch {
		case r == '&':
			if cp, n, ok := charRef(in[i:]); ok {
				emit(cp, i)
				i += n
				continue
			}
		case r == '%' && i+2 < len(in):
			if v, ok := hexByte(in[i+1], in[i+2]); ok && v <= 0x7F {
				emit(rune(v), i)
				i += 3
				continue
			}
		}
		emit(r, i)
		i += size
	}
	idx = append(idx, len(in))
	return b.String(), idx
}

// charRef reads "&#N;", "&#xH;" or "&name;" at the start of s.
func charRef(s string) (rune, int, bool) {
	end := strings.IndexByte(s, ';')
	if end < 2 || end > 10 {
		return 0, 0, false
	}
	body := s[1:end]
	if body[0] != '#' {
		r, ok := namedRefs[body]
		return r, end + 1, ok
	}
	digits, base := body[1:], 10
	if len(digits) > 0 && (digits[0] == 'x' || digits[0] == 'X') {
		digits, base = digits[1:], 16
	}
	if len(digits) == 0 || (base == 10 && len(digits) > 7) || (base == 16 && len(digits) > 6) {
		return 0, 0, false
	}
	cp := 0
	for i := 0; i < len(digits); i++ {
		d, ok := digitValue(digits[i], base)
		if !ok {
			return 0, 0, false
		}
		cp = cp*base + d
	}
	if cp == 0 || cp > 0x10FFFF || (cp >= 0xD800 && cp <= 0xDFFF) {
		return 0, 0, false
	}
	return rune(cp), end + 1, true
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

// ScanAndRedactDecoded is ScanAndRedact, then the same rules over the
// decoded form of what is left; a match there removes the span of the
// text it was decoded from. Hits from the text as sent come first.
func (s *Scanner) ScanAndRedactDecoded(input string) (string, []Hit) {
	redacted, hits := s.ScanAndRedact(input)
	decoded, idx := decodeForSecrets(redacted)
	if decoded == redacted {
		return redacted, hits
	}
	found := s.Scan(decoded)
	if len(found) == 0 {
		return redacted, hits
	}
	mapped := make([]Hit, len(found))
	for i, h := range found {
		h.Start, h.End = idx[h.Start], idx[h.End]
		mapped[i] = h
	}
	return s.Redact(redacted, mapped), append(hits, mapped...)
}
