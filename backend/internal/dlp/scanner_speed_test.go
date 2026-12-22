package dlp

import (
	"math/rand"
	"regexp/syntax"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// plainScan is Scan with every rule searched by its whole pattern, every
// refused span read again, and the search after each match started again
// one character after its start, not sameRuleOverlap characters before its
// end: the slow form the fast one must equal.
func plainScan(s *Scanner, input string) []Hit { return plainScanGaps(s, input, nil) }

func plainScanGaps(s *Scanner, input string, gaps []bool) []Hit {
	var covered []bool
	var hits []Hit
	for round := 0; round < 8; round++ {
		hits = nil
		var held []heldMatch
		for i, re := range s.compiled {
			rule := s.rules[i]
			last := -1
			for pos := 0; pos <= len(input); {
				idx := re.FindStringIndex(input[pos:])
				if idx == nil {
					break
				}
				start, end := pos+idx[0], pos+idx[1]
				_, size := utf8.DecodeRuneInString(input[start:])
				pos = start + max(size, 1)
				afterKey := last >= 0 && start > hits[last].Start && start <= hits[last].End
				left := rule.Guard && !afterKey && touchesLeft(input, start, covered, gaps)
				right := rule.Guard && touchesRight(input, end, covered, gaps)
				guarded := (left || right) &&
					(s.keepIf[i] == nil || !s.keepIf[i].MatchString(input[start:end]))
				if guarded && !(last >= 0 && start < hits[last].End && end <= hits[last].End) {
					held = append(held, heldMatch{start: start, end: end, rule: i, left: left, right: right})
				}
				if guarded || (rule.SkipInNumber && inNumberOrID(input, start, end, covered, gaps)) ||
					(s.need[i] != nil && !s.need[i].MatchString(input[start:end])) ||
					last >= 0 && start < hits[last].End && end <= hits[last].End {
					continue
				}
				if last >= 0 && start < hits[last].End {
					if !s.wholeKey(i, input[hits[last].Start:start]) {
						hits[last].End = end
						continue
					}
					hits[last].End = start
				}
				hits = append(hits, Hit{RuleID: rule.ID, Start: start, End: end})
				last = len(hits) - 1
			}
		}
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
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Start != hits[j].Start {
			return hits[i].Start < hits[j].Start
		}
		return hits[i].End > hits[j].End
	})
	return mergeOverlapping(hits)
}

// The fast search finds exactly what the plain one finds, on text built
// from key starts, the characters a guard reads, and digits.
func TestTheFastSearchFindsWhatThePlainSearchFinds(t *testing.T) {
	s, err := NewScanner(nil)
	if err != nil {
		t.Fatal(err)
	}
	if countTails(s) < 3 {
		t.Fatalf("the OpenAI, Anthropic and Hugging Face rules should take the fast search; %d do", countTails(s))
	}
	parts := []string{"sk-", "sk-ant-", "api03-", "admin01-", "proj-", "hf_", "api_org_", "x", "a", "B", "1", "7",
		"-", "_", ".", " ", "\n", "AKIA", "aaaaaaaaaa", "AbCdEfGhIj", "0123456789", "é", "ghp_", "gho_"}
	for _, in := range []string{
		"eyJ.eyJaaaaaaaaaa.aaaaaaaaaa.aaaaaaaaaa",
		"xsk-ant-zzsk-ant-api03-aaaaaaaaaaaaaaaaaaaa",
		"sk-aaaaaaaaaaaaaaaaaaaaaaaa sk-aaaaaaaaaaaaaaaaaaaa1",
		"sk-sk-sk-aaaaaaaaaaaaaaaaaaaaaaaa.sk-aaaaaaaaaaaaaaaaaaaa1",
		"xhf_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-hf_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	} {
		if got, want := spans(s.Scan(in)), spans(plainScan(s, in)); got != want {
			t.Fatalf("%q: fast %s; plain %s", in, got, want)
		}
	}
	r := rand.New(rand.NewSource(12))
	for n := 0; n < 30000; n++ {
		var b strings.Builder
		for k := r.Intn(40); k >= 0; k-- {
			b.WriteString(parts[r.Intn(len(parts))])
		}
		in := b.String()
		got, want := spans(s.Scan(in)), spans(plainScan(s, in))
		if got != want {
			t.Fatalf("%q: fast %s; plain %s", in, got, want)
		}
	}
}

func countTails(s *Scanner) int {
	n := 0
	for _, t := range s.tail {
		if t != nil {
			n++
		}
	}
	return n
}

func spans(hits []Hit) string {
	var b strings.Builder
	for _, h := range hits {
		b.WriteString(h.RuleID + ":" + strconv.Itoa(h.Start) + "-" + strconv.Itoa(h.End) + " ")
	}
	return b.String()
}

// A pattern takes the fast search only when its last run ends every
// match: no "|" outside brackets, no flags, a least length of one.
func TestOnlyATrueTailRunTakesTheFastSearch(t *testing.T) {
	for p, want := range map[string]bool{
		`sk-(?:proj-)?[A-Za-z0-9_-]{20,}`:  true,
		`(?:hf_|api_org_)[A-Za-z0-9]{30,}`: true,
		`a|b[A-Z]{3,}`:                     false,
		`(?i)ab[A-Z]{3,}`:                  false,
		`ab[A-Z]{0,}`:                      false,
		`ab[A-Z]{3}`:                       false,
		`ab[A-Z]{3,9}`:                     false,
		`[a|b]x[A-Z]{3,}`:                  true,
		`(a|b)x[A-Z]{3,}`:                  true,
		`a\|b[A-Z]{3,}`:                    true,
	} {
		if got := newTailRun(p) != nil; got != want {
			t.Errorf("%s: fast search %v; want %v", p, got, want)
		}
	}
	if _, err := NewScanner([]Rule{{ID: "x", Pattern: "ab", Need: "[0-9]+"}}); err == nil {
		t.Error("a Need that is not one character class was accepted")
	}
}

// Text built of many key starts, or of many card-shaped runs that are
// skipped, is scanned in time that grows with its length, not with its
// square (batch 12 timing check: 64 KB of "sk-" took 34 seconds).
func TestHostileTextIsScannedInLinearTime(t *testing.T) {
	skipStopwatchUnderRace(t)
	s, err := NewScanner(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"sk-", "sk-ant-", "xsk-", "xsk-ant-", "ask-1", "ask-ant-1", "hf_", "xhf_a", "api_org_",
		"4111111111111111.", "0.4111111111111111 ", "123-45-", "4111 1111 1111 1111123-45-6789", "xgho_", "eyJ", "xeyJ", "eyJa.", "4", "1sk-", `\u{`, "&#", "%E2%80"} {
		// Linear time grows eight times from 64 KB to 512 KB; square
		// time sixty-four times. The ratio catches a slow growth that a
		// fixed limit would let through.
		// A busy machine slows one try, so a slow try is measured again,
		// up to three tries; square time is slow on every try.
		var took [2]time.Duration
		slow := func() bool {
			return took[1] > 3*time.Second || (took[1] > 50*time.Millisecond && took[1] > 20*took[0])
		}
		for attempt := 0; attempt < 3; attempt++ {
			for k, n := range []int{65536, 524288} {
				// The last letter makes a glued chain of the whole text fall
				// match by match (sixth attack pass: square time).
				in := strings.Repeat(f, n/len(f)+1)[:n-1] + "Z"
				t0 := time.Now()
				s.ScanAndRedactDecoded(in)
				took[k] = time.Since(t0)
			}
			if !slow() {
				break
			}
		}
		if slow() {
			t.Errorf("%q: 64 KB took %v, 512 KB took %v", f, took[0], took[1])
		}
	}
}

// A private key's BEGIN line followed by a long run of one piece of a
// separator: a separator that can split such a run more than one way takes
// square time in a backtracking search (batch 12 attack review, tenth pass).
func TestALongRunAfterAPrivateKeyBeginLineIsScannedInLinearTime(t *testing.T) {
	skipStopwatchUnderRace(t)
	s, err := NewScanner(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, piece := range []string{"\\", "\\\\", "\\\n", "\\\n\\\t", "\\ ", "\\t", "\n", " ", "\t", "\"", "\"\"", "'", ",", "=", "A", "<br>", "</p>", "\u00A0", "\u00A0\n", "\\\u00A0", "&nbsp;", "\r\n", "\\\t", "\\\u3000", "\\<br>", "=\n", "\\\"a", "Comment: x\\\n", "Comment: \"a\\\n", "Comment: \\"} {
		var took [2]time.Duration
		slow := func() bool { return took[1] > 50*time.Millisecond && took[1] > 20*took[0] }
		for attempt := 0; attempt < 3; attempt++ {
			for k, n := range []int{4096, 32768} {
				in := "-----BEGIN RSA PRIVATE KEY-----" + strings.Repeat(piece, n/len(piece)+1)[:n] + "Z"
				t0 := time.Now()
				s.ScanAndRedactDecoded(in)
				took[k] = time.Since(t0)
			}
			if !slow() {
				break
			}
		}
		if slow() {
			t.Errorf("%q: 4 KB took %v, 32 KB took %v", piece, took[0], took[1])
		}
	}
}

// longest bounds a match by its bytes, and refuses a pattern that reads
// text around a match or has no bound; the card rule takes the fast form.
func TestLongestBoundsShortRulesOnly(t *testing.T) {
	for p, want := range map[string]int{
		`\d{3}-\d{2}-\d{4}`: 11,
		`ab|c{2,3}`:         3,
		`x[ -]?y`:           3,
		`(?i)k`:             utf8.UTFMax,
		`é`:                 2,
		`[aé]`:              2,
		`a+`:                -1,
		`a{2,}`:             -1,
		`\bab`:              -1,
		`ab$`:               -1,
	} {
		tree, err := syntax.Parse(p, syntax.Perl)
		if err != nil {
			t.Fatal(err)
		}
		if got := longest(tree); got != want {
			t.Errorf("%s: got %d, want %d", p, got, want)
		}
	}
	s, err := NewScanner(nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range s.rules {
		if r.ID == "credit_card_pan" && s.at[i] == nil {
			t.Error("the card rule should take the fast form")
		}
	}
}

// The fast form gives what the plain search gives for a rule whose
// longest match can start right after a skipped one: "ab{0,2}[éè]|a|-" on
// "-abbé " skips "-" for touching "a", then finds "abbé", five bytes, at
// the next position; read on fewer bytes it would be "a" alone. No
// built-in rule has a match that long one character after a skipped one,
// so this rule stands in for a future one.
func TestTheFastFormFindsWhatThePlainSearchFinds(t *testing.T) {
	s, err := NewScanner([]Rule{{ID: "t", Label: "t", Severity: SeverityHigh, Pattern: `ab{0,2}[éè]|a|-`, Guard: true}})
	if err != nil {
		t.Fatal(err)
	}
	if s.at[0] == nil || s.atLen[0] != 5 {
		t.Fatalf("the rule should take the fast form with a bound of 5, got %v %d", s.at[0] != nil, s.atLen[0])
	}
	parts := []string{"a", "b", "é", "è", "z", " ", "1", "-"}
	rng := rand.New(rand.NewSource(5))
	for n := 0; n < 20000; n++ {
		var b strings.Builder
		for k := rng.Intn(12) + 1; k > 0; k-- {
			b.WriteString(parts[rng.Intn(len(parts))])
		}
		text := b.String()
		if got, want := spans(s.Scan(text)), spans(plainScan(s, text)); got != want {
			t.Fatalf("%q: fast %s; plain %s", text, got, want)
		}
	}
}
