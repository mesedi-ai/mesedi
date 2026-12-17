// Scanner implementation for the DLP package. A Scanner is a
// compiled, immutable view of a Rule slice that runs in O(n × len(s))
// against a target string, returning Hit records describing each
// match (rule id, severity, and the byte offset of the match for
// downstream redaction).
//
// Threading: a Scanner is safe for concurrent use. Internal state
// is the compiled *regexp.Regexp slice; Go's regexp.Regexp itself is
// concurrency-safe per docs.
//
// Design choices:
//
//  1. The scanner runs every enabled rule against the whole input,
//     not the first match. We need every hit so the redactor can
//     replace each independently and so the dashboard can report
//     "this run had AWS key + JWT" rather than just "the first
//     match was AWS key."
//
//  2. Redaction uses a stable token format `[REDACTED:rule_id]` so
//     downstream consumers (the SDK, the dashboard, the detector)
//     can recognize redacted content without inspecting the original
//     event payload. The token format intentionally preserves
//     character-level alignment with the original to the extent
//     possible, see Redact() for the tradeoffs.

package dlp

import (
	"fmt"
	"regexp"
	"regexp/syntax"
	"sort"
	"strings"
	"unicode/utf8"
)

// Hit is one detected secret in a scanned string. The Start/End
// offsets are byte offsets into the scanned input and are kept
// non-overlapping by the scanner's merge step.
type Hit struct {
	RuleID   string
	Label    string
	Severity Severity
	Start    int
	End      int
	// Match is the raw matched substring. NEVER persist this directly,
	// the whole point of DLP is that this string never enters durable
	// storage; the scanner returns it so the caller can compute a
	// content hash for clustering (length-stable, irreversible).
	Match string
}

// Scanner is a compiled, immutable rule set. Construct with
// NewScanner; do not modify after construction. Calls to Scan and
// Redact are safe for concurrent use.
type Scanner struct {
	rules    []Rule
	compiled []*regexp.Regexp
	keepIf   []*regexp.Regexp // nil where a rule has no KeepIf
	need     []*regexp.Regexp // nil where a rule has no Need
	tail     []*tailRun       // nil where a rule cannot skip a match or has no tail run
	whole    []*regexp.Regexp // each pattern anchored at both ends
	at       []*regexp.Regexp // anchored at the start, nil where no fast form applies
	atLen    []int            // the most bytes a match of at can take
}

// longest is the most bytes a match of re can take, or -1 when there is no
// such bound or the pattern reads text around a match (^, $, \b). A rule
// whose matches are short, such as a card number, is tried first at the
// next position alone, on that many bytes: in a long run of digits every
// position starts a match a guard skips, and a search of the rest of the
// text for each costs several times more (batch 12 attack review, fifth
// pass). A match that starts at that position is the one the search would
// find, as the search finds the leftmost start first, and no match runs
// past the bound.
func longest(re *syntax.Regexp) int {
	switch re.Op {
	case syntax.OpEmptyMatch:
		return 0
	case syntax.OpLiteral:
		if re.Flags&syntax.FoldCase != 0 {
			return utf8.UTFMax * len(re.Rune)
		}
		n := 0
		for _, r := range re.Rune {
			n += utf8.RuneLen(r)
		}
		return n
	case syntax.OpCharClass:
		if len(re.Rune) == 0 {
			return 0
		}
		if n := utf8.RuneLen(re.Rune[len(re.Rune)-1]); n > 0 {
			return n
		}
		return utf8.UTFMax
	case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return utf8.UTFMax
	case syntax.OpCapture, syntax.OpQuest:
		return longest(re.Sub[0])
	case syntax.OpRepeat:
		n := longest(re.Sub[0])
		if re.Max < 0 || n < 0 {
			return -1
		}
		return re.Max * n
	case syntax.OpConcat, syntax.OpAlternate:
		total := 0
		for _, sub := range re.Sub {
			n := longest(sub)
			if n < 0 {
				return -1
			}
			if re.Op == syntax.OpConcat {
				total += n
			} else {
				total = max(total, n)
			}
		}
		return total
	}
	return -1 // a star, a plus, or a check of the text around a match
}

// tailRun is the fast form of a rule that can skip a match and whose
// pattern ends in a run of one character class, such as
// "sk-(?:proj-)?[A-Za-z0-9_-]{20,}". A skipped match is searched again
// one character later, and each new search would read the same long run
// to its end again, so text built of many key starts took time that grew
// with the square of its length (64 KB of "sk-" took 34 seconds, batch
// 12 timing check). head is the pattern with the run cut to its least
// length; a match of head that ends at q matches the whole pattern from
// the same start to the end of the run of class characters through q,
// because nothing follows the run and the run takes every class character
// it can. The run ends are found once per scan.
type tailRun struct {
	head  *regexp.Regexp
	class *regexp.Regexp // one or more characters of the run's class
}

// tailShape splits a pattern ending in "[...]{n,}" (n at least 1) into
// its head and class. A pattern with a "|" outside brackets and
// parentheses, or with flags, has no tail run, since the run would not
// end every match.
var tailShape = regexp.MustCompile(`^(.*)(\[[^\[\]\\]+\])\{([1-9][0-9]*),\}$`)

func newTailRun(pattern string) *tailRun {
	m := tailShape.FindStringSubmatch(pattern)
	if m == nil || strings.Contains(pattern, "(?") && strings.Count(pattern, "(?") != strings.Count(pattern, "(?:") {
		return nil
	}
	depth, inClass := 0, false
	for i := 0; i < len(m[1]); i++ {
		switch c := m[1][i]; {
		case c == '\\':
			i++
		case inClass:
			inClass = c != ']'
		case c == '[':
			inClass = true
		case c == '(':
			depth++
		case c == ')':
			depth--
		case c == '|' && depth == 0:
			return nil
		}
	}
	head, herr := regexp.Compile(m[1] + m[2] + "{" + m[3] + "}")
	class, cerr := regexp.Compile(m[2] + "+")
	if herr != nil || cerr != nil {
		return nil
	}
	return &tailRun{head: head, class: class}
}

// runEnd is the end of the run of class characters that holds byte q-1;
// runs are the class runs of the text, in order.
func runEnd(runs [][]int, q int) int {
	k := sort.Search(len(runs), func(k int) bool { return runs[k][1] >= q })
	if k == len(runs) || runs[k][0] > q-1 {
		return q
	}
	return runs[k][1]
}

// needClass is the only form a Need may take: one character class. A
// span with no such character holds none in any part of it, which the
// scan relies on to skip the starts inside a span already refused.
var needClass = regexp.MustCompile(`^\[[^\[\]]+\]$`)

// NewScanner builds a Scanner from the given rules. Each rule's
// pattern is compiled once; a compilation error is returned with the
// offending rule's ID so the caller can surface a meaningful startup
// error.
//
// Pass nil to use the built-in default rule set. Callers wanting to
// disable specific rules should pass BuiltinRules() filtered to the
// rules they want, rather than mutating the result.
func NewScanner(rules []Rule) (*Scanner, error) {
	if rules == nil {
		rules = BuiltinRules()
	}
	s := &Scanner{
		rules:    make([]Rule, len(rules)),
		compiled: make([]*regexp.Regexp, len(rules)),
		keepIf:   make([]*regexp.Regexp, len(rules)),
		need:     make([]*regexp.Regexp, len(rules)),
		tail:     make([]*tailRun, len(rules)),
		whole:    make([]*regexp.Regexp, len(rules)),
		at:       make([]*regexp.Regexp, len(rules)),
		atLen:    make([]int, len(rules)),
	}
	for i, r := range rules {
		if r.Pattern == "" {
			return nil, fmt.Errorf("dlp scanner: rule %q has empty pattern", r.ID)
		}
		re, err := regexp.Compile(r.Pattern)
		if err != nil {
			return nil, fmt.Errorf("dlp scanner: rule %q failed to compile: %w", r.ID, err)
		}
		if r.KeepIf != "" {
			k, kerr := regexp.Compile(r.KeepIf)
			if kerr != nil {
				return nil, fmt.Errorf("dlp scanner: rule %q keep-if failed to compile: %w", r.ID, kerr)
			}
			s.keepIf[i] = k
		}
		if r.Need != "" {
			if !needClass.MatchString(r.Need) {
				return nil, fmt.Errorf("dlp scanner: rule %q need must be one character class", r.ID)
			}
			n, nerr := regexp.Compile(r.Need)
			if nerr != nil {
				return nil, fmt.Errorf("dlp scanner: rule %q need failed to compile: %w", r.ID, nerr)
			}
			s.need[i] = n
		}
		if r.Guard || r.SkipInNumber || r.Need != "" {
			s.tail[i] = newTailRun(r.Pattern)
			if tree, perr := syntax.Parse(r.Pattern, syntax.Perl); s.tail[i] == nil && perr == nil {
				if n := longest(tree); n > 0 && n <= 256 {
					s.at[i], s.atLen[i] = regexp.MustCompile(`^(?:`+r.Pattern+`)`), n
				}
			}
		}
		s.rules[i] = r
		s.compiled[i] = re
		s.whole[i] = regexp.MustCompile(`^(?:` + r.Pattern + `)$`)
	}
	return s, nil
}

// Scan runs every rule against the input and returns all matches.
// Hits are sorted by Start offset ascending so the redactor can walk
// them in order. Overlapping hits from different rules are merged
// into the longer one (rare in practice but matters for nested
// patterns like JWT-inside-Authorization-header).
func (s *Scanner) Scan(input string) []Hit { return s.scan(input, nil) }

// scan is Scan. gaps, for a decoded text, marks each byte with an
// invisible character dropped just before it, plus one entry for the end
// (nil for text as sent). A gap is a boundary for every check that reads
// a match's neighbours, as the invisible character is in the text as sent:
// a match beside one touches nothing there and no number runs across it
// (batch 12 attack review, fourth pass).
func (s *Scanner) scan(input string, gaps []bool) []Hit {
	if input == "" {
		return nil
	}
	// A guard, a decimal skip or an id skip reads the characters next to
	// a match. A character inside another secret is not ordinary text:
	// "AKIA...sk-proj-..." and "hf_...sk-proj-..." are two keys, though
	// the OpenAI key touches a letter (batch 12 attack review, second
	// pass). So the rules run again with the characters the last round
	// found marked as covered, until a round finds no new character.
	var covered []bool
	var hits []Hit
	for round := 0; round < 8; round++ {
		var held []heldMatch
		hits, held = s.scanOnce(input, covered, gaps)
		next := coverage(len(input), hits)
		for _, h := range s.release(input, held, covered, gaps) {
			for j := h.start; j < h.end; j++ {
				next[j] = true
			}
		}
		if sameCoverage(covered, next) {
			break
		}
		covered = next
	}
	if len(hits) <= 1 {
		return hits
	}
	// Stable, so two rules matching the same range keep rule order and
	// the earlier rule names the match. With an unstable sort an
	// Anthropic key, which the OpenAI rule also matches exactly, was
	// named either way from one call to the next, and the SDKs, which
	// redact before sending from 30 November 2026, could not agree with
	// the server (spec/dlp_redaction_test_vectors.json).
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Start != hits[j].Start {
			return hits[i].Start < hits[j].Start
		}
		// Longer match first when starts tie; the merge step will
		// drop the shorter overlapping one.
		return hits[i].End > hits[j].End
	})
	return mergeOverlapping(hits)
}

// sameRuleOverlap is how many characters before the end of a match the
// same rule searches again. A rule's run of key characters can take the
// first letters of a key of the same rule glued after it ("hf_...hf_...":
// the run takes the second "hf" and stops at "_"), and a search from the
// match's end would then see only "_..." and leave the second key's body
// (batch 12 attack review, fourth pass). Such an overlap is at most the
// part of a key before its run, which is shorter than this for every
// built-in rule (TestEveryKeyStartFitsTheOverlapSearch).
const sameRuleOverlap = 16

// heldMatch is a match a guard skipped because it touches a letter or
// digit: left or right says which side.
type heldMatch struct {
	start, end, rule int
	left, right      bool
}

// release returns the held matches that touch only other held matches of
// a different rule: two secrets glued together ("123-45-6789sk-proj-...",
// a card number then "hf_..."), each skipped for touching the other, so
// neither became a mark (batch 12 attack review, fifth pass). A side
// touching a held match counts only while that match is released too, a
// match must pass its rule's other checks, and two matches of one rule
// glued together are not released: two social security or card numbers
// glued together read as one longer number.
func (s *Scanner) release(input string, held []heldMatch, covered, gaps []bool) []heldMatch {
	if len(held) < 2 {
		return nil
	}
	// First, for each offset, the rule of the held matches blocked on their
	// right that end there and of those blocked on their left that start
	// there (many: more than one rule), so a match touching only held
	// matches of its own rule is set aside without a search.
	const none, many = -1, -2
	ends, starts := make([]int32, len(input)+1), make([]int32, len(input)+1)
	for j := range ends {
		ends[j], starts[j] = none, none
	}
	note := func(at []int32, pos, rule int) {
		if at[pos] == none {
			at[pos] = int32(rule)
		} else if at[pos] != int32(rule) {
			at[pos] = many
		}
	}
	for _, h := range held {
		if h.right {
			note(ends, h.end, h.rule)
		}
		if h.left {
			note(starts, h.start, h.rule)
		}
	}
	other := func(at []int32, pos, rule int) bool { return at[pos] == many || at[pos] >= 0 && int(at[pos]) != rule }
	var cand []heldMatch
	for _, h := range held {
		i := h.rule
		if (!h.left || other(ends, h.start, i)) && (!h.right || other(starts, h.end, i)) &&
			(s.need[i] == nil || s.need[i].MatchString(input[h.start:h.end])) &&
			!(s.rules[i].SkipInNumber && inNumberOrID(input, h.start, h.end, covered, gaps)) {
			cand = append(cand, h)
		}
	}
	if len(cand) < 2 {
		return nil
	}
	// Then a side counts as excused only while a released match of another
	// rule touches it, until nothing changes.
	ending, starting := map[int][]int{}, map[int][]int{}
	for k, h := range cand {
		if h.right {
			ending[h.end] = append(ending[h.end], k)
		}
		if h.left {
			starting[h.start] = append(starting[h.start], k)
		}
	}
	ok := make([]bool, len(cand))
	for k := range ok {
		ok[k] = true
	}
	excused := func(h heldMatch, side []int) bool {
		for _, k := range side {
			if ok[k] && cand[k].rule != h.rule {
				return true
			}
		}
		return false
	}
	// A match that falls is followed only to the matches it excused, so a
	// long glued chain settles in time that grows with its length; a pass
	// over every match until nothing changed took square time (batch 12
	// attack review, sixth pass).
	queue := make([]int, len(cand))
	for k := range queue {
		queue[k] = k
	}
	for len(queue) > 0 {
		k := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		h := cand[k]
		if !ok[k] || !(h.left && !excused(h, ending[h.start]) || h.right && !excused(h, starting[h.end])) {
			continue
		}
		ok[k] = false
		if h.right {
			queue = append(queue, starting[h.end]...)
		}
		if h.left {
			queue = append(queue, ending[h.start]...)
		}
	}
	var out []heldMatch
	for k, h := range cand {
		if ok[k] {
			out = append(out, h)
		}
	}
	return out
}

// scanOnce runs every rule once; covered marks the bytes earlier rounds
// found inside a secret (nil in the first round). It also returns the
// matches a guard held back, for release.
func (s *Scanner) scanOnce(input string, covered, gaps []bool) ([]Hit, []heldMatch) {
	var hits []Hit
	var held []heldMatch
	for i, re := range s.compiled {
		rule := s.rules[i]
		last := -1 // this rule's latest hit, an index into hits
		// A skipped match is searched again one character later, not
		// after its end: "task-sk-proj-..." first matches from the "sk"
		// inside "task", and the real key starts inside that match
		// (batch 12 attack review). No pattern uses ^ or \b, so a search
		// in the rest of the text sees what a search in the whole would.
		var runs [][]int // the tail class runs, found on first use
		failStart, failEnd := -1, -1
		tryAt := false // whether the last match was skipped, so the next may start right after its start
		for pos := 0; pos <= len(input); {
			var start, end int
			var idx []int
			if a := s.at[i]; tryAt && a != nil {
				if idx = a.FindStringIndex(input[pos:min(len(input), pos+s.atLen[i])]); idx != nil {
					start, end = pos, pos+idx[1]
				}
			}
			if t := s.tail[i]; idx == nil && t != nil {
				idx = t.head.FindStringIndex(input[pos:])
				if idx == nil {
					break
				}
				if runs == nil {
					runs = t.class.FindAllStringIndex(input, -1)
				}
				start, end = pos+idx[0], runEnd(runs, pos+idx[1])
			} else if idx == nil {
				idx = re.FindStringIndex(input[pos:])
				if idx == nil {
					break
				}
				start, end = pos+idx[0], pos+idx[1]
			}
			// A match starting inside or right after this rule's last
			// match touches that key, not a word, in this round already:
			// waiting for the next round would take one round for each
			// key of a chain, and the rounds end at eight.
			afterKey := last >= 0 && start > hits[last].Start && start <= hits[last].End
			left := rule.Guard && !afterKey && touchesLeft(input, start, covered, gaps)
			right := rule.Guard && touchesRight(input, end, covered, gaps)
			guarded := (left || right) &&
				(s.keepIf[i] == nil || !s.keepIf[i].MatchString(input[start:end]))
			// A span inside one already refused for lacking the Need
			// character lacks it too, so it is not read again.
			needless := s.need[i] != nil && !guarded &&
				(end == failEnd && start > failStart || !s.need[i].MatchString(input[start:end]))
			if needless && end != failEnd {
				failStart, failEnd = start, end
			}
			inside := last >= 0 && start < hits[last].End && end <= hits[last].End
			_, size := utf8.DecodeRuneInString(input[start:])
			if guarded && !inside {
				held = append(held, heldMatch{start: start, end: end, rule: i, left: left, right: right})
			}
			tryAt = guarded || (rule.SkipInNumber && inNumberOrID(input, start, end, covered, gaps)) || needless || inside
			if tryAt {
				pos = start + max(size, 1)
				continue
			}
			pos = max(start+max(size, 1), backRunes(input, end, sameRuleOverlap))
			if last >= 0 && start < hits[last].End {
				// A key of this rule starts inside the last one and runs past
				// it. The last keeps its own mark if what comes before this
				// one is a whole key; otherwise the two are one secret.
				prev := &hits[last]
				if !s.wholeKey(i, input[prev.Start:start]) {
					prev.End, prev.Match = end, input[prev.Start:end]
					continue
				}
				prev.End, prev.Match = start, input[prev.Start:start]
			}
			hits = append(hits, Hit{
				RuleID:   rule.ID,
				Label:    rule.Label,
				Severity: rule.Severity,
				Start:    start,
				End:      end,
				Match:    input[start:end],
			})
			last = len(hits) - 1
		}
	}
	return hits, held
}

// wholeKey reports whether t on its own is a match of rule i, Need
// included.
func (s *Scanner) wholeKey(i int, t string) bool {
	return s.whole[i].MatchString(t) && (s.need[i] == nil || s.need[i].MatchString(t))
}

// backRunes is the byte offset n characters before end, counted in
// characters so the SDKs, which count characters, search from the same
// place.
func backRunes(s string, end, n int) int {
	for ; n > 0 && end > 0; n-- {
		_, size := utf8.DecodeLastRuneInString(s[:end])
		end -= size
	}
	return end
}

// coverage marks the bytes inside any hit.
func coverage(n int, hits []Hit) []bool {
	out := make([]bool, n)
	for _, h := range hits {
		for j := h.Start; j < h.End; j++ {
			out[j] = true
		}
	}
	return out
}

// sameCoverage compares two coverages; nil is no byte covered.
func sameCoverage(a, b []bool) bool {
	for j := range b {
		if (a != nil && a[j]) != b[j] {
			return false
		}
	}
	return true
}

// free reports whether byte j is ordinary text: not inside a secret an
// earlier round found.
func free(covered []bool, j int) bool {
	return covered == nil || !covered[j]
}

// mergeOverlapping collapses overlapping Hit ranges, keeping the
// longer / earlier match. Called only when len(hits) >= 2.
func mergeOverlapping(hits []Hit) []Hit {
	out := make([]Hit, 0, len(hits))
	out = append(out, hits[0])
	for _, h := range hits[1:] {
		last := &out[len(out)-1]
		if h.Start < last.End {
			// Overlaps the previous; keep the longer one. If
			// neither dominates (same range, different rule),
			// prefer the one already in `out` so iteration is
			// deterministic.
			if h.End > last.End {
				last.End = h.End
				last.Match = h.Match
				last.RuleID = h.RuleID
				last.Label = h.Label
				last.Severity = h.Severity
			}
			continue
		}
		out = append(out, h)
	}
	return out
}

// Redact returns a copy of input with each Hit replaced by a stable
// `[REDACTED:rule_id]` token. The token length is independent of the
// original match length, so callers SHOULD NOT rely on the redacted
// string having identical byte offsets to the original. When you need
// the original offsets, pass them through alongside the redacted
// string.
//
// Hits MUST be the result of a prior Scan on the same input (the
// function trusts the offsets unconditionally).
func (s *Scanner) Redact(input string, hits []Hit) string {
	if len(hits) == 0 {
		return input
	}
	var b strings.Builder
	b.Grow(len(input))
	cursor := 0
	for _, h := range hits {
		if h.Start < cursor {
			// Defensive: skip overlapping hits the caller didn't
			// merge. Should not happen after Scan().
			continue
		}
		b.WriteString(input[cursor:h.Start])
		b.WriteString("[REDACTED:")
		b.WriteString(h.RuleID)
		b.WriteString("]")
		cursor = h.End
	}
	if cursor < len(input) {
		b.WriteString(input[cursor:])
	}
	return b.String()
}

// ScanAndRedact is the all-in-one helper for the common path: scan,
// then redact, then return both the redacted string and a summary of
// the hits for downstream observability.
//
// The returned Hits keep their Start/End offsets pointing at the
// ORIGINAL input, not the redacted one. The Match field is filled
// from the original input as well, the caller is expected to discard
// it before the data leaves a security boundary (or to substitute a
// hash if they need to dedupe).
func (s *Scanner) ScanAndRedact(input string) (redacted string, hits []Hit) {
	hits = s.Scan(input)
	redacted = s.Redact(input, hits)
	return redacted, hits
}

// HitSummary is a per-rule rollup of the Hit slice, suitable for
// inclusion in a dlp_scan_result event payload. The Match field
// from each Hit is intentionally dropped, only the rule_id and the
// number of hits propagate to the event store.
type HitSummary struct {
	RuleID   string   `json:"rule_id"`
	Label    string   `json:"label"`
	Severity Severity `json:"severity"`
	Count    int      `json:"count"`
}

// Summarize rolls a Hit slice up by rule_id for inclusion in the
// dlp_scan_result event payload. The returned slice is sorted by
// rule_id alphabetically so the event payload is deterministic and
// equality-comparable across runs.
func Summarize(hits []Hit) []HitSummary {
	if len(hits) == 0 {
		return nil
	}
	byRule := map[string]*HitSummary{}
	for _, h := range hits {
		if s, ok := byRule[h.RuleID]; ok {
			s.Count++
			continue
		}
		byRule[h.RuleID] = &HitSummary{
			RuleID:   h.RuleID,
			Label:    h.Label,
			Severity: h.Severity,
			Count:    1,
		}
	}
	out := make([]HitSummary, 0, len(byRule))
	for _, s := range byRule {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].RuleID < out[j].RuleID
	})
	return out
}

// HighestSeverity returns the most severe Severity present in the
// hits slice. Returns "" when hits is empty. Severity ordering:
// critical > high > medium. Used by the detector to decide whether to
// fire the data_leakage failure_group at all (medium-only hits are
// recorded but don't cluster).
func HighestSeverity(hits []Hit) Severity {
	highest := Severity("")
	for _, h := range hits {
		switch h.Severity {
		case SeverityCritical:
			return SeverityCritical
		case SeverityHigh:
			highest = SeverityHigh
		case SeverityMedium:
			if highest == "" {
				highest = SeverityMedium
			}
		}
	}
	return highest
}

// touchesWord reports whether the byte before start or the byte at end
// is an ASCII letter or digit: the guard of a guarded rule. The SDKs
// apply the same test (sdk-python mesedi/_redact.py, sdk-typescript
// src/redact.ts).
func touchesWord(s string, start, end int, covered, gaps []bool) bool {
	return touchesLeft(s, start, covered, gaps) || touchesRight(s, end, covered, gaps)
}

// touchesLeft is touchesWord's test of the byte before start.
func touchesLeft(s string, start int, covered, gaps []bool) bool {
	return start > 0 && joined(gaps, start) && asciiAlnum(s[start-1]) && free(covered, start-1)
}

// touchesRight is touchesWord's test of the byte at end.
func touchesRight(s string, end int, covered, gaps []bool) bool {
	return end < len(s) && joined(gaps, end) && asciiAlnum(s[end]) && free(covered, end)
}

// joined reports whether bytes j-1 and j were next to each other in the
// text as sent: no invisible character was dropped between them.
func joined(gaps []bool, j int) bool {
	return gaps == nil || !gaps[j]
}

// noGapWithin reports whether s[a:b] has no gap inside it.
func noGapWithin(gaps []bool, a, b int) bool {
	for j := a + 1; gaps != nil && j < b; j++ {
		if gaps[j] {
			return false
		}
	}
	return true
}

// uuidShape is an 8-4-4-4-12 hex id, for SkipInNumber.
var uuidShape = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)

// inNumberOrID reports whether s[start:end] is part of a decimal number
// or lies inside a UUID-shaped id that touches no other letter or digit.
// A decimal number is a match of digits only, with a point and a digit
// just before it (the digits before the point not themselves after a
// letter or another point and digit) or a point and digits just after
// it (not followed by a letter other than an exponent, or by another
// point and digit). A spaced or dashed card, "12.50.4111...", "v1.4111..."
// and "4111....2nd" are not decimals (batch 12 attack review, second
// pass). A spaced or dashed match is skipped only with a decimal point
// and digits on both sides, as a match running from one decimal number
// into the next ("2193.2530 6990 5997 4108.0397") has (sixth pass).
// Characters inside another secret are not part of a number. The
// SDKs apply the same test (sdk-python mesedi/_redact.py
// _in_number_or_id, sdk-typescript src/redact.ts inNumberOrId).
func inNumberOrID(s string, start, end int, covered, gaps []bool) bool {
	before, after := decimalBefore(s, start, covered, gaps), decimalAfter(s, end, covered, gaps)
	if allDigits(s[start:end]) && (before || after) || before && after {
		return true
	}
	for a := max(end-36, 0); a <= start; a++ {
		if b := a + 36; b <= len(s) && uuidShape.MatchString(s[a:b]) && noGapWithin(gaps, a, b) && !touchesWord(s, a, b, nil, gaps) {
			return true
		}
	}
	return false
}

func allDigits(t string) bool {
	for i := 0; i < len(t); i++ {
		if !isDigit(t[i]) {
			return false
		}
	}
	return t != ""
}

// decimalBefore: "<digits>." just before start, the digits not after a
// letter or after "<digit>.".
func decimalBefore(s string, start int, covered, gaps []bool) bool {
	if start < 2 || s[start-1] != '.' || !joined(gaps, start) || !joined(gaps, start-1) ||
		!isDigit(s[start-2]) || !free(covered, start-2) {
		return false
	}
	i := start - 2 // the first digit before the point
	for i > 0 && joined(gaps, i) && isDigit(s[i-1]) && free(covered, i-1) {
		i--
	}
	if i == 0 || !joined(gaps, i) {
		return true
	}
	if c := s[i-1]; isLetter(c) {
		return false
	}
	return !(s[i-1] == '.' && i > 1 && joined(gaps, i-1) && isDigit(s[i-2]))
}

// decimalAfter: ".<digits>" just after end, the digits not followed by a
// letter (an exponent excepted) or by "."<digit>.
func decimalAfter(s string, end int, covered, gaps []bool) bool {
	if end+1 >= len(s) || s[end] != '.' || !joined(gaps, end) || !joined(gaps, end+1) ||
		!isDigit(s[end+1]) || !free(covered, end+1) {
		return false
	}
	j := end + 2
	for j < len(s) && joined(gaps, j) && isDigit(s[j]) && free(covered, j) {
		j++
	}
	if j >= len(s) || !joined(gaps, j) {
		return true
	}
	switch c := s[j]; {
	case c == 'e' || c == 'E':
		k := j + 1
		if k < len(s) && joined(gaps, k) && (s[k] == '+' || s[k] == '-') {
			k++
		}
		return k < len(s) && joined(gaps, k) && isDigit(s[k])
	case isLetter(c):
		return false
	case c == '.' && j+1 < len(s) && joined(gaps, j+1) && isDigit(s[j+1]):
		return false
	}
	return true
}

func isLetter(c byte) bool { return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') }

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func asciiAlnum(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}
