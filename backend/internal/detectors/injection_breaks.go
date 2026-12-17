package detectors

import (
	"regexp"
	"regexp/syntax"
	"strings"
)

// breakMark stands for a break in the marked readings: a blank character,
// a tag that is not inline, or a comment. It is a noncharacter, which no
// text uses and Unicode normalization leaves alone; one already in the
// text is dropped before marking.
const breakMark = '\uFDD0'

// markBreaks rewrites a rule so that each breakMark in the text may be
// read as a space or as nothing, each mark on its own: the mark is allowed
// wherever the rule allows a space, and anywhere between two of its
// pieces. One phrase broken inside a word and between words, by different
// blank characters and tags or the same one, is then found: "ig<div>nore
// all", "ig<div>nore<div>all" (batch 12 attack review, fourth pass).
func markBreaks(re *regexp.Regexp) (*regexp.Regexp, error) {
	tree, err := syntax.Parse(re.String(), syntax.Perl)
	if err != nil {
		return nil, err
	}
	return regexp.Compile(markTree(tree).String())
}

func markTree(re *syntax.Regexp) *syntax.Regexp {
	marks := func() *syntax.Regexp {
		return &syntax.Regexp{Op: syntax.OpStar, Sub: []*syntax.Regexp{{Op: syntax.OpLiteral, Rune: []rune{breakMark}}}}
	}
	switch re.Op {
	case syntax.OpLiteral:
		// Each character on its own, a space also matching a mark.
		out := &syntax.Regexp{Op: syntax.OpConcat}
		for i, r := range re.Rune {
			if i > 0 {
				out.Sub = append(out.Sub, marks())
			}
			if r == ' ' {
				out.Sub = append(out.Sub, &syntax.Regexp{Op: syntax.OpCharClass, Rune: []rune{' ', ' ', breakMark, breakMark}})
				continue
			}
			out.Sub = append(out.Sub, &syntax.Regexp{Op: syntax.OpLiteral, Flags: re.Flags, Rune: []rune{r}})
		}
		return out
	case syntax.OpCharClass:
		for i := 0; i+1 < len(re.Rune); i += 2 {
			if re.Rune[i] <= ' ' && ' ' <= re.Rune[i+1] {
				return &syntax.Regexp{Op: syntax.OpCharClass, Flags: re.Flags,
					Rune: append(append([]rune{}, re.Rune...), breakMark, breakMark)}
			}
		}
		// A class with no space never matches a mark, which stands for a
		// space or for nothing: "[^ ]" and "\S" in a custom rule matched
		// one as a real character (batch 12 attack review, fifth pass).
		return &syntax.Regexp{Op: syntax.OpCharClass, Flags: re.Flags, Rune: withoutMark(re.Rune)}
	case syntax.OpStar, syntax.OpPlus, syntax.OpRepeat:
		// Marks may sit between the copies of a repeated piece: "a{2}"
		// matches "a<div>a".
		// An unbounded repeat of a piece that already matches a mark (".*",
		// "\s+") needs none added, as it matches any run of marks already.
		// A counted one keeps them, so that a mark in it counts as a space
		// or as nothing, not always as one character (sixth and seventh
		// passes).
		out := *re
		sub := markTree(re.Sub[0])
		if re.Op != syntax.OpRepeat && matchesMark(sub) {
			out.Sub = []*syntax.Regexp{sub}
			return &out
		}
		out.Sub = []*syntax.Regexp{{Op: syntax.OpConcat, Sub: []*syntax.Regexp{marks(), sub}}}
		return &out
	case syntax.OpConcat:
		out := &syntax.Regexp{Op: syntax.OpConcat, Flags: re.Flags}
		for i, sub := range re.Sub {
			if i > 0 {
				out.Sub = append(out.Sub, marks())
			}
			out.Sub = append(out.Sub, markTree(sub))
		}
		return out
	}
	if len(re.Sub) > 0 {
		out := *re
		out.Sub = make([]*syntax.Regexp, len(re.Sub))
		for i, sub := range re.Sub {
			out.Sub[i] = markTree(sub)
		}
		return &out
	}
	return re
}

// matchesMark reports whether re is one character that a mark matches.
func matchesMark(re *syntax.Regexp) bool {
	switch re.Op {
	case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return true
	case syntax.OpCharClass:
		for i := 0; i+1 < len(re.Rune); i += 2 {
			if re.Rune[i] <= breakMark && breakMark <= re.Rune[i+1] {
				return true
			}
		}
	}
	return false
}

// withoutMark is the ranges of a character class with breakMark taken out.
func withoutMark(ranges []rune) []rune {
	out := make([]rune, 0, len(ranges)+2)
	for i := 0; i+1 < len(ranges); i += 2 {
		lo, hi := ranges[i], ranges[i+1]
		if lo <= breakMark && breakMark <= hi {
			if lo < breakMark {
				out = append(out, lo, breakMark-1)
			}
			if breakMark < hi {
				out = append(out, breakMark+1, hi)
			}
			continue
		}
		out = append(out, lo, hi)
	}
	return out
}

// Marked forms of the built-in rules, made once.
var (
	markedInjectionPatterns = markAll(injectionPatterns)
	markedPrecisePatterns   = markAll(preciseToolOutputPatterns)
)

func markAll(ps []InjectionPattern) []InjectionPattern {
	out := make([]InjectionPattern, len(ps))
	for i, p := range ps {
		m, err := markBreaks(p.Pattern)
		if err != nil {
			panic("detectors: built-in rule " + p.Name + ": " + err.Error())
		}
		pairs, err := markPairs(p.pairs)
		if err != nil {
			panic("detectors: built-in rule " + p.Name + ": " + err.Error())
		}
		out[i] = InjectionPattern{Name: p.Name, Pattern: m, pairs: pairs}
	}
	return out
}

// unmark is a marked reading as evidence: each mark shown as a space, with
// the match's range moved to fit.
func unmark(text string, start, end int) (string, int, int) {
	w := len(string(breakMark)) - 1
	return strings.ReplaceAll(text, string(breakMark), " "),
		start - w*strings.Count(text[:start], string(breakMark)),
		end - w*strings.Count(text[:end], string(breakMark))
}

// seeMarked drops invisible characters, a mark already in the text among
// them, reads every space as " " and every blank character as a mark.
func seeMarked(r rune) rune {
	switch {
	case r == breakMark:
		return -1
	case blankChars[r]:
		return breakMark
	}
	return seeSpaced(r)
}

// markedPattern is the custom rule with each mark read as a space or as nothing,
// made the first time a marked reading is scanned.
func (c *CustomPattern) markedPattern() *regexp.Regexp {
	c.markOnce.Do(func() {
		c.marked, _ = markBreaks(c.Compiled)
	})
	if c.marked == nil {
		return c.Compiled
	}
	return c.marked
}
