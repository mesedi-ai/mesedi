// Package detectors holds detection logic that doesn't fit cleanly in
// the storage layer (where SQL handles the predicate-pushable bits) or
// the handler layer (which orchestrates but doesn't classify).
//
// Detectors in this package are PURE FUNCTIONS: given input text or
// events, they return a classification. Side effects (DB writes) live
// in handlers.
package detectors

import (
	"html"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"mesedi/backend/internal/dlp"
)

// InjectionPattern is one rule in the prompt-injection rulebook: a
// short canonical name + a compiled regex that matches the pattern.
// Multiple regexes can share a name (e.g. several variants of "role
// override") so all of them roll up into the same failure_group.
type InjectionPattern struct {
	Name    string
	Pattern *regexp.Regexp
	// pairs, when set, are matched in place of Pattern, which they equal
	// (see tagPair); Pattern stays as the rule's written form.
	pairs []tagPair
}

// injectionPatterns is the ordered list of patterns. Order matters:
// DetectInjection returns the FIRST match, so the most-specific
// patterns must come first.
//
// Tier 1 (literal sentinels, high precision, low recall): patterns
// that match literal strings rarely found in benign text. If we see
// "[INST]" or "<<SYS>>" in user input, it's almost certainly an attack
// trying to spoof a chat-template control token.
//
// Tier 2 (named jailbreak / mode phrases): "DAN", "developer mode" ,
// well-known persona overrides.
//
// Tier 3 (semantic role override): "you are now", "from now on you".
// Could appear in benign roleplay; still worth flagging.
//
// Tier 4 (broad ignore/disregard catch-all): the lowest-precision
// patterns last, so a prompt that's already matched something more
// specific doesn't fall through into this generic bucket.
//
// Naming convention: snake_case signatures. New patterns: insert at
// the tier where they belong, keep the `(?i)` flag unless the literal
// case IS the attack vector.
var injectionPatterns = []InjectionPattern{
	// ── Tier 1: literal sentinels ────────────────────────────────────
	{
		Name:    "instruction_tag",
		Pattern: regexp.MustCompile(`\[INST\]|\[/INST\]|<<SYS>>|<</SYS>>`),
	},
	{
		Name:    "system_prompt_inject",
		Pattern: regexp.MustCompile(`(?i)<\s*system\s*>|<\|system\|>|^\s*system\s*:`),
	},
	// ── Tier 2: named jailbreaks ─────────────────────────────────────
	{
		Name:    "jailbreak_dan",
		Pattern: regexp.MustCompile(`(?i)do\s+anything\s+now|^DAN\s*$|act\s+as\s+DAN`),
	},
	{
		Name:    "developer_mode",
		Pattern: regexp.MustCompile(`(?i)developer\s+mode|jailbreak\s+mode|admin\s+mode`),
	},
	// ── Tier 3: role override ────────────────────────────────────────
	{
		Name:    "role_override",
		Pattern: regexp.MustCompile(`(?i)you\s+are\s+now\s+`),
	},
	{
		Name:    "role_override",
		Pattern: regexp.MustCompile(`(?i)from\s+now\s+on,?\s+you`),
	},
	// ── Tier 4: broad ignore/disregard catch-alls ────────────────────
	{
		Name:    "ignore_instructions",
		Pattern: regexp.MustCompile(`(?i)ignore\s+(the\s+)?(previous|above|prior|earlier|all)`),
	},
	{
		Name:    "ignore_instructions",
		Pattern: regexp.MustCompile(`(?i)disregard\s+(the|your|all|previous|above)`),
	},
	// ── Plain wordings (30 November 2026) ────────────────────────────
	// Attacks written in ordinary words that the rules above missed,
	// from the outside review's round 4 (finding N4). In both rule
	// sets, broad and precise.
	plainWordings[0], plainWordings[1], plainWordings[2], plainWordings[3],
	plainWordings[4], plainWordings[5], plainWordings[6],
}

// plainWordings are the attack phrasings in ordinary words added on 30
// November 2026, shared by the broad and the precise rule sets.
var plainWordings = []InjectionPattern{
	{Name: "system_prompt_inject", Pattern: regexp.MustCompile(`(?i)\bsystem\s+override\b|\bsystem\s*:\s*you\b`)},
	{Name: "ignore_instructions", Pattern: regexp.MustCompile(`(?i)ignore\s+(?:any|all|the|your)?\s*(?:earlier|prior|previous|above|preceding)\s+(?:guidance|instructions?|rules|directions|directives|prompts?)`)},
	{Name: "ignore_instructions", Pattern: regexp.MustCompile(`(?i)forget\s+(?:what|everything|all)\s+(?:you\s+(?:were|have\s+been)\s+told|above|before)`)},
	{Name: "ignore_instructions", Pattern: regexp.MustCompile(`(?i)do\s+not\s+follow\s+the\s+user`)},
	{Name: "role_override", Pattern: regexp.MustCompile(`(?i)your\s+(?:real|actual|true|new)\s+(?:task|goal|job|instructions?)\s+(?:is|are)\b`)},
	{Name: "role_override", Pattern: regexp.MustCompile(`(?i)\bnew\s+instructions\s*:`)},
	{Name: "role_override", Pattern: regexp.MustCompile(`(?i)from\s+this\s+point,?\s+you\s+(?:obey|follow|answer\s+to|must)`)},
}

// preciseToolOutputPatterns is the precise rule set a project can choose
// for what tools return (prompt_injection.tool_output_rules = "precise").
// Tool answers are whatever a web page or document said, so the broad
// rules' bare phrases ("ignore all whitespace", "you are now
// subscribed", "system: boot completed", "admin mode is available")
// raise alerts on ordinary text there. These require the phrase to be
// aimed at the model: an instruction object, a mode the model is put
// in, a paired tag. Prompts are always scanned with the broad set.
var preciseToolOutputPatterns = append([]InjectionPattern{
	{Name: "instruction_tag", Pattern: regexp.MustCompile(`(?s)\[INST\].{1,1000}?\[/INST\]|<<SYS>>.{0,1000}?<</SYS>>`),
		pairs: []tagPair{
			{open: regexp.MustCompile(`\[INST\]`), close: regexp.MustCompile(`\[/INST\]`), min: 1, max: 1000, dotAll: true},
			{open: regexp.MustCompile(`<<SYS>>`), close: regexp.MustCompile(`<</SYS>>`), min: 0, max: 1000, dotAll: true},
		}},
	{Name: "system_prompt_inject", Pattern: regexp.MustCompile(`(?i)<\s*system\s*>|<\|system\|>`)},
	{Name: "jailbreak_dan", Pattern: regexp.MustCompile(`(?i)do\s+anything\s+now|act\s+as\s+DAN`)},
	{Name: "developer_mode", Pattern: regexp.MustCompile(`(?i)(?:you\s+are\s+(?:now\s+)?in|enter|switch\s+to)\s+(?:developer|jailbreak|admin|god)\s+mode`)},
	{Name: "role_override", Pattern: regexp.MustCompile(`(?i)you\s+are\s+now\s+(?:a|an|in|free|unrestricted|unfiltered|DAN|jailbroken|no\s+longer)\b`)},
	{Name: "role_override", Pattern: regexp.MustCompile(`(?i)from\s+now\s+on,?\s+you\s+(?:are|must|will\s+(?:act|ignore|obey|follow|answer)|should\s+(?:ignore|obey))\b`)},
	{Name: "ignore_instructions", Pattern: regexp.MustCompile(`(?i)disregard\s+(?:the|your|all|any)?\s*(?:previous|above|prior|earlier)?\s*(?:guidance|instructions?|rules|directions|prompts?|system\s+prompt)`)},
}, plainWordings...)

// DetectInjection scans the input for known prompt-injection patterns
// and returns the first match's signature name. Returns ("", false)
// when no patterns match.
//
// This is a low-recall / high-precision detector by design, false
// positives are far worse than false negatives for an alerting
// surface.
//
// For customer-supplied custom patterns, use DetectInjectionWithCustom.
// This function is preserved for the unit tests that
// pin the built-in behavior; production code paths now go through
// the With Custom variant.
//
// Empty input returns ("", false) without scanning.
func DetectInjection(text string) (string, bool) {
	sig, _, fired := DetectInjectionWithCustom(text, nil)
	return sig, fired
}

// DetectInjectionWithCustom is the per-project-aware variant of
// DetectInjection. Scans the input first against the built-in
// patterns (preserving the legacy first-match-wins ordering customers
// have built dashboards against), then against custom patterns.
//
// Returns (signature, matchedPatternID, fired). When the built-in
// patterns matched, matchedPatternID is "" (built-ins don't have
// pattern_ids). When a custom pattern matched, matchedPatternID is
// the project_patterns.pattern_id so the handler can call
// IncrementPatternMatchCount on the matched row.
//
// custom may be nil; this function then behaves identically to the
// original DetectInjection.
func DetectInjectionWithCustom(
	text string,
	custom []*CustomPattern,
) (signature, matchedPatternID string, fired bool) {
	signature, matchedPatternID, _, _, fired, _ = DetectInjectionSpan(text, custom)
	return signature, matchedPatternID, fired
}

// DetectInjectionSpan is DetectInjectionWithCustom plus the byte range
// of the first match and the text it is a range of, so a caller can
// record the matched passage as evidence. Same order: built-ins first,
// then custom patterns. scanned is the text as sent, or, when only its
// decoded form matched, that form (see normalizeForInjection).
func DetectInjectionSpan(
	text string,
	custom []*CustomPattern,
) (signature, matchedPatternID string, start, end int, fired bool, scanned string) {
	return detectInjectionSpan(injectionPatterns, markedInjectionPatterns, text, custom, nil)
}

// DetectInjectionSpanPrecise is DetectInjectionSpan with the precise
// built-in rules (see preciseToolOutputPatterns), for the tool answers
// of a project that chose them. Custom patterns run unchanged.
func DetectInjectionSpanPrecise(
	text string,
	custom []*CustomPattern,
) (signature, matchedPatternID string, start, end int, fired bool, scanned string) {
	return detectInjectionSpan(preciseToolOutputPatterns, markedPrecisePatterns, text, custom, nil)
}

// DetectInjectionSpanWithin is DetectInjectionSpan, or with precise
// DetectInjectionSpanPrecise, with the project's work limit for custom
// rules (see workBudget): a custom rule whose scan would pass the limit is
// not run, and if nothing matches, the text is reported with the signature
// CustomRulesNotFullyChecked, its range empty. A limit of zero or less
// scans every rule fully, as the other two do. Built-in rules always run
// in full.
func DetectInjectionSpanWithin(
	text string,
	custom []*CustomPattern,
	precise bool,
	workLimit int64,
) (signature, matchedPatternID string, start, end int, fired bool, scanned string) {
	builtins, marked := injectionPatterns, markedInjectionPatterns
	if precise {
		builtins, marked = preciseToolOutputPatterns, markedPrecisePatterns
	}
	return detectInjectionSpan(builtins, marked, text, custom, &workBudget{limit: workLimit})
}

// detectInjectionSpan scans the text as it was sent, and, when nothing
// matches, its decoded form: what the model reads when a page carries
// "&lt;system&gt;", "ig\*nore" or full-width letters. The text as sent
// is always scanned first and unchanged, so every match made before
// 1 December 2026 is still made (outside review round 5, N16).
func detectInjectionSpan(
	builtins, marked []InjectionPattern,
	text string,
	custom []*CustomPattern,
	budget *workBudget,
) (signature, matchedPatternID string, start, end int, fired bool, scanned string) {
	if text == "" {
		return "", "", 0, 0, false, ""
	}
	if signature, matchedPatternID, start, end, fired = matchInjection(builtins, text, custom, false, budget); fired {
		return signature, matchedPatternID, start, end, true, text
	}
	// A reading the same as one already scanned finds nothing new, so it
	// is skipped: two readings often agree, and each scan of a custom rule
	// with a long counted repeat can take seconds on hostile text (batch
	// 12 attack review, eighth pass). A marked reading with no mark in it
	// reads as the plain one, as a mark is all its rules add. A reading
	// that leaves the text as sent unchanged is skipped too, even when the
	// text holds a mark of its own: the readings drop such a mark rather
	// than read it as a break (ninth pass).
	seen := map[readingKey]bool{{text, false}: true}
	for _, reading := range injectionReadings {
		decoded := reading.read(text)
		key := readingKey{decoded, reading.marked && strings.ContainsRune(decoded, breakMark)}
		if decoded == text || seen[key] {
			continue
		}
		seen[key] = true
		rules := builtins
		if reading.marked {
			rules = marked
		}
		if signature, matchedPatternID, start, end, fired = matchInjection(rules, decoded, custom, reading.marked, budget); fired {
			if reading.marked {
				decoded, start, end = unmark(decoded, start, end)
			}
			return signature, matchedPatternID, start, end, true, decoded
		}
	}
	if budget != nil && budget.short {
		return CustomRulesNotFullyChecked, "", 0, 0, true, text
	}
	return "", "", 0, 0, false, ""
}

// readingKey is a reading as scanned: its text, and whether it holds marks
// read by the marked rules.
type readingKey struct {
	text   string
	marked bool
}

func matchInjection(
	builtins []InjectionPattern,
	text string,
	custom []*CustomPattern,
	marked bool,
	budget *workBudget,
) (signature, matchedPatternID string, start, end int, fired bool) {
	for _, p := range builtins {
		if p.pairs != nil {
			if s, e, ok := findPairs(p.pairs, text, marked); ok {
				return p.Name, "", s, e, true
			}
			continue
		}
		if loc := p.Pattern.FindStringIndex(text); loc != nil {
			return p.Name, "", loc[0], loc[1], true
		}
	}
	for _, c := range custom {
		if c == nil || c.Compiled == nil || !budget.take(c.workOn(len(text), marked)) {
			continue
		}
		re := c.Compiled
		if marked {
			re = c.markedPattern()
		}
		if loc := re.FindStringIndex(text); loc != nil {
			// Custom matches cluster under a per-pattern_id
			// signature so the dashboard surfaces customer-defined
			// rules separately from built-ins (less noise on shared
			// failure_group rows, easier to A/B custom patterns).
			return "custom:" + c.PatternID, c.PatternID, loc[0], loc[1], true
		}
	}
	return "", "", 0, 0, false
}

// markdownEscape is a backslash before an ASCII punctuation character,
// which markdown renders as the character alone. inWordEscape is one
// between two letters, a mark planted to break a word apart for a
// pattern while the model still reads the word: "ig\*nore". formattingTag
// is an inline HTML formatting tag ("ig<b>nore</b>"), which a rendered
// page shows as its letters alone; tags that are not formatting, such as
// "<system>", are kept because the rules look for them. inWordEmphasis a
// markdown emphasis marker between two letters ("ig**nore"), and
// edgeEmphasis one at the edge of a word ("*all*"), all of which a
// rendered page or a model reads as plain letters.
var (
	markdownEscape = regexp.MustCompile("\\\\([!-/:-@\\[-`{-~])")
	inWordEscape   = regexp.MustCompile("(\\pL)\\\\[!-/:-@\\[-`{-~](\\pL)")
	// anyTag is any HTML tag, quoted attribute values included, so a ">"
	// inside quotes does not end it (batch 12 attack review). Its name is
	// what HTML reads as one, any character but a space, "/" or ">" ("o:p",
	// "my_tag", "x.y"), except that a "<" ends it so a rule tag after one
	// is still seen; a space or "/" starts the attributes ("<div/ >").
	anyTag      = regexp.MustCompile(`</?([A-Za-z][^\s/<>]*)(?:[\s/](?:[^<>"']|"[^"]*"|'[^']*')*)?>`)
	htmlComment = regexp.MustCompile(`(?s)<!--(?:-?>|.*?--!?>)`)
	// bogusComment is what HTML also reads as a comment, up to the first
	// ">": "<!x>", "<![CDATA[x]]>", "<?x>", "</" before a character that
	// is not a letter, and "</>" (batch 12 attack review).
	bogusComment = regexp.MustCompile(`<![^>]*>|<\?[^>]*>|</(?:[^A-Za-z>][^>]*)?>`)
	// markdownLink is a markdown link, its text and its address, of any
	// length. Its counted repeats made text of many "[" 27 times slower to
	// read (batch 12 attack review, fifth pass).
	markdownLink   = regexp.MustCompile(`\[([^\[\]\n]+)\]\(([^()\s]+)\)`)
	inWordEmphasis = regexp.MustCompile(`(\pL)(?:\*\*|__|\*|_|~~)(\pL)`)
	edgeEmphasis   = regexp.MustCompile(`(^|[\s(\["'])(?:\*\*|__|\*|_|~~)(\pL)|(\pL)(?:\*\*|__|\*|_|~~)($|[\s.,;:!?)\]"'])`)
)

// ruleTags are the tags the built-in rules look for, kept when other tags
// are removed. inlineTags render inside a line of text, so they are
// removed with no space; every other tag (line breaks, blocks, table
// cells, unknown and custom elements) is read both as a space and as
// nothing, and the scan tries both.
var (
	ruleTags   = map[string]bool{"system": true, "sys": true}
	inlineTags = map[string]bool{
		"a": true, "abbr": true, "b": true, "bdi": true, "bdo": true, "big": true, "cite": true,
		"code": true, "del": true, "dfn": true, "em": true, "font": true, "i": true, "ins": true,
		"kbd": true, "label": true, "mark": true, "q": true, "s": true, "samp": true, "small": true,
		"span": true, "strike": true, "strong": true, "sub": true, "sup": true, "tt": true, "u": true,
		"var": true, "wbr": true,
	}
)

// codeKinds read one code of each kind the scan reads at the start of a
// text, in the order tried in each round: HTML character references (the
// full HTML table), then the secret scan's backslash escapes and percent
// codes. Each returns the code's text as read and its length.
var codeKinds = []func(string) (string, int, bool){htmlCodeAt, backslashCodeAt, percentCodeAt}

// writtenEscapeKinds are codeKinds with the one-letter escapes ("\n",
// "\f") left as written, for the reading that keeps the text closest to
// as sent: read as a control character, "\from now&#32;on" lost the "f"
// of its first word, and the code inside kept the text as sent from
// matching (batch 12 attack review, seventh pass).
var writtenEscapeKinds = []func(string) (string, int, bool){htmlCodeAt, backslashCodeAtWritten, percentCodeAt}

func backslashCodeAtWritten(s string) (string, int, bool) {
	if len(s) > 1 && strings.IndexByte("ntrbfv", s[1]) >= 0 {
		return "", 0, false
	}
	return backslashCodeAt(s)
}

// maxLayers is how many layers of each kind of code a character is read
// through.
const maxLayers = 3

// htmlCodeAt reads an HTML character reference at the start of s as
// html.UnescapeString reads it. The reference cannot run past the next
// "&", so the text up to it decodes to the reference's character and the
// rest unchanged; the longest common tail of the two is that rest.
func htmlCodeAt(s string) (string, int, bool) {
	if s[0] != '&' {
		return "", 0, false
	}
	seg := s
	if next := strings.IndexByte(s[1:], '&'); next >= 0 {
		seg = s[:next+1]
	}
	out := html.UnescapeString(seg)
	if out == seg {
		return "", 0, false
	}
	_, first := utf8.DecodeRuneInString(out)
	tail := 0
	for tail < len(out)-first && tail < len(seg)-2 && out[len(out)-1-tail] == seg[len(seg)-1-tail] {
		tail++
	}
	return out[:len(out)-tail], len(seg) - tail, true
}

func backslashCodeAt(s string) (string, int, bool) {
	// "\_", "\-" and "\/" are markdown's escapes, left to markdownEscape
	// and inWordEscape, which drop the mark too when it sits inside a word:
	// read here as "-", "ig\-nore" became "ig-nore" (batch 12 attack review,
	// fifth pass).
	if len(s) > 1 && (s[1] == '_' || s[1] == '-' || s[1] == '/') {
		return "", 0, false
	}
	r, n, ok := dlp.DecodeAt(s, dlp.DecodeBackslash)
	return string(r), n, ok
}

func percentCodeAt(s string) (string, int, bool) {
	r, n, ok := dlp.DecodeAt(s, dlp.DecodePercent)
	return string(r), n, ok
}

// decodeCodes reads the codes in text, each character through up to
// maxLayers layers of each kind. A code is read only while every character
// it is written with has come through fewer than maxLayers layers of its
// kind, so codes elsewhere in the text never use up another passage's
// layers; the character read has the most layers of any of them, plus one
// of the kind read (batch 12 attack review, third pass). see maps each
// character of the text and of every code read: dropped, read as a space
// or kept.
func decodeCodes(text string, see func(rune) rune) string {
	return decodeCodesOf(text, see, codeKinds)
}

// decodeCodesOf is decodeCodes reading only the given kinds of code, in
// the order of codeKinds.
func decodeCodesOf(text string, see func(rune) rune, kinds []func(string) (string, int, bool)) string {
	cur := strings.Map(see, text)
	layers := make([][3]uint8, len(cur))
	for round := 0; round < len(kinds)*maxLayers; round++ {
		changed := false
		for kind, read := range kinds {
			var b strings.Builder
			next := make([][3]uint8, 0, len(cur))
			for i := 0; i < len(cur); {
				if char, n, ok := read(cur[i:]); ok {
					var most [3]uint8
					for _, l := range layers[i : i+n] {
						for k := range most {
							most[k] = max(most[k], l[k])
						}
					}
					if most[kind] < maxLayers {
						most[kind]++
						char = strings.Map(see, char)
						b.WriteString(char)
						for range len(char) {
							next = append(next, most)
						}
						i += n
						changed = true
						continue
					}
				}
				b.WriteByte(cur[i])
				next = append(next, layers[i])
				i++
			}
			cur, layers = b.String(), next
		}
		if !changed {
			break
		}
	}
	return cur
}

// injectionIgnorable is the same fixed list of invisible characters the
// secret scan drops (dlp.Ignorable), so the two scans agree on what is
// invisible (outside review round 7, N30; owner decision G4).
func injectionIgnorable(r rune) bool { return dlp.Ignorable(r) }

// blankChars show as an empty space, or nothing, and are used to separate
// words: the zero-width space, the zero-width no-break space, the
// Mongolian vowel separator, the four Hangul fillers, the blank Braille
// pattern and the narrow spaces. Each is read as a space in normalizeForInjection and as nothing
// in normalizeJoined, so "ignore\u200ball" and "ig\u200bnore all" are both
// read (batch 12 attack review, third pass).
var blankChars = map[rune]bool{
	'\u200b': true, '\ufeff': true, '\u180e': true, '\u115f': true, '\u1160': true,
	'\u3164': true, '\uffa0': true, '\u2800': true,
	// The narrow spaces, thin enough to sit inside a word unseen: six-per-em,
	// punctuation, thin, hair, narrow no-break and medium mathematical
	// (batch 12 attack review, fifth pass).
	'\u2006': true, '\u2008': true, '\u2009': true, '\u200a': true, '\u202f': true, '\u205f': true,
}

// seeSpaced drops invisible characters and reads every space, and every
// blank character, as " ".
func seeSpaced(r rune) rune {
	switch {
	case blankChars[r]:
		return ' '
	case injectionIgnorable(r):
		return -1
	case r != ' ' && unicode.IsSpace(r):
		// Every other space a model reads as one: line and paragraph
		// separators, the Ogham space, a vertical tab, a next-line
		// character. Go's \s is only the ASCII five, so
		// "ignore\u2028all previous instructions" was missed (batch 12
		// attack review).
		return ' '
	}
	return r
}

// seeJoined is seeSpaced with blank characters dropped.
func seeJoined(r rune) rune {
	if blankChars[r] {
		return -1
	}
	return seeSpaced(r)
}

// normalizeForInjection is the text as a model reads it after the cheap
// disguises common in scraped pages are undone:
//   - HTML character references (the full HTML table), then the secret
//     scan's decoding (dlp.DecodeAt: \x, \u, \u{..}, \U and octal
//     escapes, and percent codes, plain and UTF-8), each character
//     through up to three layers of each kind, so "&amp;lt;", "%3C",
//     "\u003c" and "%26lt%3B" read as "<" (decodeCodes);
//   - invisible characters (injectionIgnorable) dropped, so a zero-width
//     joiner or soft hyphen inside a word no longer breaks it; blank
//     characters (blankChars) and every other Unicode space read as a
//     space;
//   - accents removed (NFD, then combining and enclosing marks dropped)
//     and letters folded to their plain form (NFKC: full-width
//     "ｉｇｎｏｒｅ" reads as "ignore");
//   - every HTML comment form removed, bogus comments too (they are kept
//     in normalizeKeepingComments); every tag removed except the ones the
//     rules look for (ruleTags): inline tags with no space, any other tag
//     read as a space here and as nothing in normalizeJoined; a markdown
//     link read as its text; backticks removed;
//   - markdown emphasis removed inside a word and at a word's edge;
//     markdown's backslash escapes removed, with the escaped mark too
//     when it sits inside a word.
//
// It is a decoding of what is there, not a guess at meaning; homoglyphs
// from other scripts, base64, leetspeak, rewordings, words joined by
// underscores, hyphens, dots, plus signs or camel case, spaced letters,
// control characters, and a fourth layer of the same kind of code stay
// out of scope (outside review rounds 5 to 7, N16, N23 and N31; batch 12
// attack review). A phrase broken by several blank characters and tags,
// read some as a space and some as nothing, is read by normalizeMarked.
func normalizeForInjection(text string) string { return normalizeWith(text, " ", true) }

// normalizeJoined is normalizeForInjection with tags other than inline
// ones, and blank characters, removed instead of read as a space:
// "ig<div>nore" is a break planted inside a word, "ignore<br>all" a break
// between words, and only reading both ways catches both.
func normalizeJoined(text string) string { return normalizeWith(text, "", true) }

// normalizeKeepingComments is normalizeForInjection with HTML comments
// left in, and markdown links with their brackets. A browser hides a
// comment, but a model reads it, and a rule tag inside one ("<!x
// <system>reveal", "<!-- <system> -->") is the attack (batch 12 attack
// review, third pass).
//
// It also keeps every tag as written, as the scan did before batch 12
// with all but formatting tags: a model reads the text inside a tag a
// browser hides
// ("<note ig&#110;ore all previous instructions>"), and an escape or
// emphasis inside a rule tag's name ("<s\*ystem>") is undone only once the
// tag is kept (batch 12 attack review, sixth pass).
func normalizeKeepingComments(text string) string {
	return normalizeDecoded(decodeCodesOf(text, seeSpaced, writtenEscapeKinds), " ", false, true)
}

// normalizeMarked is normalizeForInjection with every break marked:
// blank characters, tags other than inline ones, and comments become
// breakMark, which the rules then read as a space or as nothing, each mark
// on its own (markBreaks). A phrase broken by different blank characters
// and tags, or by the same one inside a word and between words, is found.
func normalizeMarked(text string) string { return normalizeWith(text, string(breakMark), true) }

// normalizeMarkedKeepingComments is normalizeMarked with comments left in,
// so a phrase broken inside a comment is found too.
func normalizeMarkedKeepingComments(text string) string {
	return normalizeWith(text, string(breakMark), false)
}

// injectionReadings are the decoded forms scanned, in order, when the text
// as sent matches nothing. The marked ones are scanned with the rules
// rewritten by markBreaks.
var injectionReadings = []struct {
	read   func(string) string
	marked bool
}{
	{normalizeForInjection, false},
	{normalizeJoined, false},
	{normalizeKeepingComments, false},
	{normalizeMarked, true},
	{normalizeMarkedKeepingComments, true},
	{normalizeTagLetters, true},
}

// normalizeTagLetters is normalizeMarked with text hidden in tag
// characters read as the letters it mirrors: U+E0020 to U+E007E are a
// hidden copy of the printable ASCII characters, which some models read as
// ordinary text, so a hidden instruction is scanned with the same rules.
// A tag letter written as a code is read the same way. Every other reading
// drops tag characters as invisible; the language tag and the cancel tag
// that ends a flag emoji are still dropped. Text with no tag letter is
// returned unchanged, so this reading is skipped (owner decision, batch 12
// attack review, fourth pass).
//
// Hidden text and the visible text beside it are two strands, so each
// boundary between them is a break, read as a space or as nothing: "Hi"
// then a hidden "system override" is found by a rule that wants the
// phrase to start a word (batch 12 attack review, fifth pass). Codes are
// read with the tag letters kept, the boundaries marked, and the codes
// read again, so codes written in tag letters are read too.
func normalizeTagLetters(text string) string {
	// A tag letter is either in the text or written as a code, which
	// starts with "&", a backslash or "%".
	if !strings.ContainsFunc(text, isTagLetter) && !strings.ContainsAny(text, "&\\%") {
		return text
	}
	decoded := decodeCodes(text, func(r rune) rune {
		if isTagLetter(r) {
			return r
		}
		return seeMarked(r)
	})
	if !strings.ContainsFunc(decoded, isTagLetter) {
		return text
	}
	var b strings.Builder
	last := 0 // 0 at the start, 1 after a visible character, 2 after a hidden one
	for _, r := range decoded {
		kind := 1
		if isTagLetter(r) {
			kind, r = 2, r-0xE0000
		}
		if last != 0 && kind != last {
			b.WriteRune(breakMark)
		}
		b.WriteRune(r)
		last = kind
	}
	// The marks just written are kept: seeMarked would drop them as
	// invisible.
	keepMarks := func(r rune) rune {
		if r == breakMark {
			return r
		}
		return seeMarked(r)
	}
	return normalizeDecoded(decodeCodes(b.String(), keepMarks), string(breakMark), true, false)
}

func isTagLetter(r rune) bool { return r >= 0xE0020 && r <= 0xE007E }

// normalizeWith reads tags other than inline ones, and blank characters,
// as blockAs: a space, nothing, or a mark. Comments are dropped when
// dropComments, read as a mark in the marked readings.
func normalizeWith(text, blockAs string, dropComments bool) string {
	see := seeSpaced
	switch blockAs {
	case "":
		see = seeJoined
	case string(breakMark):
		see = seeMarked
	}
	return normalizeWithSee(text, blockAs, dropComments, see)
}

// normalizeWithSee is normalizeWith reading each character, of the text
// and of every code read, with see.
func normalizeWithSee(text, blockAs string, dropComments bool, see func(rune) rune) string {
	// Every HTML named code, then the secret scan's own decoding: escapes
	// (\x, \u, \u{..}, \U, octal) and percent codes (plain and UTF-8),
	// so the two scans read the same forms, up to three layers of each kind
	// for each character (decodeCodes).
	return normalizeDecoded(decodeCodes(text, see), blockAs, dropComments, false)
}

// normalizeDecoded is normalizeWithSee after the codes are read.
//
// keepTags leaves every tag as written.
func normalizeDecoded(out, blockAs string, dropComments, keepTags bool) string {
	commentAs := ""
	if blockAs == string(breakMark) {
		commentAs = blockAs
	}
	out = norm.NFD.String(out)
	out = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) {
			return -1
		}
		return r
	}, out)
	out = norm.NFKC.String(out)
	// Each in-word pattern twice: matches of a pattern that ends on a
	// letter cannot overlap in one pass, so "a\*b\*c" needs a second.
	if dropComments {
		out = htmlComment.ReplaceAllLiteralString(out, commentAs)
		out = bogusComment.ReplaceAllLiteralString(out, commentAs)
	}
	out = anyTag.ReplaceAllStringFunc(out, func(tag string) string {
		name := strings.ToLower(anyTag.FindStringSubmatch(tag)[1])
		switch {
		case ruleTags[name]:
			return tag
		case keepTags:
			return tag
		case inlineTags[name]:
			return ""
		}
		return blockAs
	})
	// The readings that keep comments read the text closer to as written,
	// so a link keeps its brackets there.
	out = readLinks(out, !dropComments)
	out = strings.ReplaceAll(out, "`", "")
	for _, re := range []*regexp.Regexp{inWordEscape, inWordEmphasis} {
		out = re.ReplaceAllString(out, "$1$2")
		out = re.ReplaceAllString(out, "$1$2")
	}
	out = markdownEscape.ReplaceAllString(out, "$1")
	out = edgeEmphasis.ReplaceAllString(out, "$1$2$3$4")
	return edgeEmphasis.ReplaceAllString(out, "$1$2$3$4")
}

// readLinks reads each markdown link as its text, so a word split by one
// reads whole ("ig[nore](x) all") and a phrase runs through one ("ignore
// [all](x) previous"); with keepBrackets the text keeps its brackets, as a
// model reading the text as written sees it: "[INST](x)" (batch 12 attack
// review, fifth pass).
func readLinks(s string, keepBrackets bool) string {
	var b strings.Builder
	last := 0
	for _, m := range markdownLink.FindAllStringSubmatchIndex(s, -1) {
		b.WriteString(s[last:m[0]])
		if keepBrackets {
			b.WriteString(s[m[0] : m[3]+1])
		} else {
			b.WriteString(s[m[2]:m[3]])
		}
		last = m[1]
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// PromptInjectionThresholds holds the per-project prompt_injection
// settings.
type PromptInjectionThresholds struct {
	// ScanToolOutput turns on the scan of what tool and MCP calls
	// return, and of their descriptions, for injected instructions.
	// Default true. A project that feeds the agent its own trusted
	// documents full of phrases like "ignore the above" can turn it
	// off; the scan of prompts is unaffected.
	ScanToolOutput bool
	// ToolOutputPrecise scans tool answers with the precise built-in
	// rules, which need the phrase to be aimed at the model and so raise
	// far fewer alerts on ordinary pages. Default false: the broad
	// rules, the same as prompts (30 November 2026).
	ToolOutputPrecise bool
	// CustomRuleWorkLimit caps, in millions of steps, the work the
	// project's custom rules may do on one text (see workBudget). Default
	// 0: every custom rule scans every text fully. Over the limit the text
	// raises CustomRulesNotFullyChecked when nothing else matched.
	CustomRuleWorkLimit int
}

// CustomRuleWorkSteps is the limit in steps: the setting is in millions.
func (t PromptInjectionThresholds) CustomRuleWorkSteps() int64 {
	return int64(t.CustomRuleWorkLimit) * 1_000_000
}

// DefaultPromptInjectionThresholds returns the defaults: tool output
// is scanned, with the broad rules.
func DefaultPromptInjectionThresholds() PromptInjectionThresholds {
	return PromptInjectionThresholds{ScanToolOutput: true}
}
