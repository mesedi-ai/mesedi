package detectors

import (
	"regexp"
	"sort"
	"unicode/utf8"
)

// tagPair is an opening and a closing tag with a gap of min to max
// characters between them, the form of the precise "[INST] ... [/INST]"
// and "<<SYS>> ... <</SYS>>" rules. Matched as a pattern, a gap of up to a
// thousand characters cost a thousand steps for every character after an
// opening tag, on each of the seven readings: 512 KB of "[INST]" took 9
// seconds (batch 12 attack review, seventh pass). Found here from the
// tags' own positions instead, it costs the same however long the gap may
// be. In a marked reading each mark in the gap counts as a space or as
// nothing, as everywhere else. dotAll lets the gap hold a line break, as
// "(?s)" does.
type tagPair struct {
	open, close *regexp.Regexp
	min, max    int
	dotAll      bool
}

// findPairs finds what the pattern "open.{min,max}?close|..." finds: the
// leftmost opening tag that has a closing tag within reach, the first pair
// listed when two start together. It ends at the nearest closing tag that
// fits. In a marked reading whose gap holds only marks, the rewritten
// pattern can run on to a farther closing tag; whether a match is found,
// and where it starts, are the same (batch 12 attack review, eighth pass).
func findPairs(pairs []tagPair, text string, marked bool) (start, end int, ok bool) {
	var counts *gapCounts
	for _, p := range pairs {
		opens := p.open.FindAllStringIndex(text, -1)
		if len(opens) == 0 {
			continue
		}
		closes := p.close.FindAllStringIndex(text, -1)
		if len(closes) == 0 {
			continue
		}
		if counts == nil {
			counts = countGaps(text, marked)
		}
		if s, e, found := p.find(opens, closes, counts); found && (!ok || s < start) {
			start, end, ok = s, e, true
		}
	}
	return start, end, ok
}

func (p tagPair) find(opens, closes [][]int, c *gapCounts) (int, int, bool) {
	for _, o := range opens {
		j := sort.Search(len(closes), func(k int) bool { return closes[k][0] >= o[1] })
		for ; j < len(closes); j++ {
			from, to := o[1], closes[j][0]
			chars, marks := c.chars[to]-c.chars[from], c.marks[to]-c.marks[from]
			if chars > p.max || !p.dotAll && c.lines[to] > c.lines[from] {
				break
			}
			if chars+marks >= p.min {
				return o[0], closes[j][1], true
			}
		}
	}
	return 0, 0, false
}

// gapCounts holds, for each byte offset, how many characters other than
// marks, how many marks and how many line breaks come before it.
type gapCounts struct{ chars, marks, lines []int }

func countGaps(text string, marked bool) *gapCounts {
	c := &gapCounts{make([]int, len(text)+1), make([]int, len(text)+1), make([]int, len(text)+1)}
	for i := 0; i < len(text); {
		r, n := utf8.DecodeRuneInString(text[i:])
		ch, mk, ln := c.chars[i], c.marks[i], c.lines[i]
		switch {
		case marked && r == breakMark:
			mk++
		default:
			ch++
		}
		if r == '\n' {
			ln++
		}
		for k := 1; k <= n; k++ {
			c.chars[i+k], c.marks[i+k], c.lines[i+k] = ch, mk, ln
		}
		i += n
	}
	return c
}

// markPairs rewrites each pair's tags for the marked readings.
func markPairs(pairs []tagPair) ([]tagPair, error) {
	if pairs == nil {
		return nil, nil
	}
	out := make([]tagPair, len(pairs))
	for i, p := range pairs {
		open, err := markBreaks(p.open)
		if err != nil {
			return nil, err
		}
		cl, err := markBreaks(p.close)
		if err != nil {
			return nil, err
		}
		out[i] = tagPair{open: open, close: cl, min: p.min, max: p.max, dotAll: p.dotAll}
	}
	return out, nil
}
