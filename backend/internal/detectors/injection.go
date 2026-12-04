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
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// InjectionPattern is one rule in the prompt-injection rulebook: a
// short canonical name + a compiled regex that matches the pattern.
// Multiple regexes can share a name (e.g. several variants of "role
// override") so all of them roll up into the same failure_group.
type InjectionPattern struct {
	Name    string
	Pattern *regexp.Regexp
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
	{Name: "instruction_tag", Pattern: regexp.MustCompile(`(?s)\[INST\].{1,1000}?\[/INST\]|<<SYS>>.{0,1000}?<</SYS>>`)},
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
	return detectInjectionSpan(injectionPatterns, text, custom)
}

// DetectInjectionSpanPrecise is DetectInjectionSpan with the precise
// built-in rules (see preciseToolOutputPatterns), for the tool answers
// of a project that chose them. Custom patterns run unchanged.
func DetectInjectionSpanPrecise(
	text string,
	custom []*CustomPattern,
) (signature, matchedPatternID string, start, end int, fired bool, scanned string) {
	return detectInjectionSpan(preciseToolOutputPatterns, text, custom)
}

// detectInjectionSpan scans the text as it was sent, and, when nothing
// matches, its decoded form: what the model reads when a page carries
// "&lt;system&gt;", "ig\*nore" or full-width letters. The text as sent
// is always scanned first and unchanged, so every match made before
// 1 December 2026 is still made (outside review round 5, N16).
func detectInjectionSpan(
	builtins []InjectionPattern,
	text string,
	custom []*CustomPattern,
) (signature, matchedPatternID string, start, end int, fired bool, scanned string) {
	if text == "" {
		return "", "", 0, 0, false, ""
	}
	if signature, matchedPatternID, start, end, fired = matchInjection(builtins, text, custom); fired {
		return signature, matchedPatternID, start, end, true, text
	}
	if decoded := normalizeForInjection(text); decoded != text {
		if signature, matchedPatternID, start, end, fired = matchInjection(builtins, decoded, custom); fired {
			return signature, matchedPatternID, start, end, true, decoded
		}
	}
	return "", "", 0, 0, false, ""
}

func matchInjection(
	builtins []InjectionPattern,
	text string,
	custom []*CustomPattern,
) (signature, matchedPatternID string, start, end int, fired bool) {
	for _, p := range builtins {
		if loc := p.Pattern.FindStringIndex(text); loc != nil {
			return p.Name, "", loc[0], loc[1], true
		}
	}
	for _, c := range custom {
		if c == nil || c.Compiled == nil {
			continue
		}
		if loc := c.Compiled.FindStringIndex(text); loc != nil {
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
	formattingTag  = regexp.MustCompile(`(?i)</?(?:a|abbr|b|bdi|bdo|big|cite|code|del|dfn|em|font|i|ins|kbd|mark|q|s|samp|small|span|strike|strong|sub|sup|tt|u|var|wbr)(?:\s[^<>]{0,60})?/?>`)
	inWordEmphasis = regexp.MustCompile(`(\pL)(?:\*\*|__|\*|_|~~)(\pL)`)
	edgeEmphasis   = regexp.MustCompile(`(^|[\s(\["'])(?:\*\*|__|\*|_|~~)(\pL)|(\pL)(?:\*\*|__|\*|_|~~)($|[\s.,;:!?)\]"'])`)
	percentByte    = regexp.MustCompile(`%[0-7][0-9A-Fa-f]`)
	unicodeEscape  = regexp.MustCompile(`\\u[0-9A-Fa-f]{4}`)
)

// injectionIgnorable lists the invisible characters dropped from the
// decoded text: soft hyphen, combining grapheme joiner, Arabic letter
// mark, Hangul fillers, Khmer vowel inherents, Mongolian free variation
// selectors and vowel separator, zero-width space, non-joiner and joiner,
// direction marks and embeddings, word joiner and invisible operators,
// isolates and other format controls in that block, variation selectors,
// the byte order mark and the halfwidth Hangul filler.
func injectionIgnorable(r rune) bool {
	switch {
	case r == 0x00AD, r == 0x034F, r == 0x061C, r == 0x115F, r == 0x1160,
		r == 0x17B4, r == 0x17B5, r == 0x3164, r == 0xFEFF, r == 0xFFA0:
		return true
	case r >= 0x180B && r <= 0x180F, r >= 0x200B && r <= 0x200F,
		r >= 0x202A && r <= 0x202E, r >= 0x2060 && r <= 0x206F,
		r >= 0xFE00 && r <= 0xFE0F:
		return true
	}
	return false
}

// normalizeForInjection is the text as a model reads it after the cheap
// disguises common in scraped pages are undone:
//   - HTML character references, ASCII percent codes and \uXXXX escapes
//     decoded, repeated until nothing changes (at most three rounds), so
//     "&amp;lt;", "%3C" and "\u003c" read as "<";
//   - invisible characters (injectionIgnorable) dropped, so a zero-width
//     or soft hyphen inside a word no longer breaks it;
//   - accents removed (NFD, then combining marks dropped) and letters
//     folded to their plain form (NFKC: full-width "ｉｇｎｏｒｅ" reads as
//     "ignore");
//   - inline HTML formatting tags removed; markdown emphasis removed
//     inside a word and at a word's edge; markdown's backslash escapes
//     removed, with the escaped mark too when it sits inside a word.
//
// It is a decoding of what is there, not a guess at meaning; homoglyphs
// from other scripts, base64, leetspeak and rewordings stay out of scope
// (outside review rounds 5 and 6, N16 and N23).
func normalizeForInjection(text string) string {
	out := text
	for i := 0; i < 3; i++ {
		next := percentByte.ReplaceAllStringFunc(html.UnescapeString(out), func(m string) string {
			v, err := strconv.ParseUint(m[1:], 16, 8)
			if err != nil {
				return m
			}
			return string(rune(v))
		})
		next = unicodeEscape.ReplaceAllStringFunc(next, func(m string) string {
			v, err := strconv.ParseUint(m[2:], 16, 32)
			if err != nil || (v >= 0xD800 && v <= 0xDFFF) {
				return m
			}
			return string(rune(v))
		})
		if next == out {
			break
		}
		out = next
	}
	out = strings.Map(func(r rune) rune {
		if injectionIgnorable(r) {
			return -1
		}
		return r
	}, out)
	out = norm.NFD.String(out)
	out = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return r
	}, out)
	out = norm.NFKC.String(out)
	// Each in-word pattern twice: matches of a pattern that ends on a
	// letter cannot overlap in one pass, so "a\*b\*c" needs a second.
	out = formattingTag.ReplaceAllString(out, "")
	for _, re := range []*regexp.Regexp{inWordEscape, inWordEmphasis} {
		out = re.ReplaceAllString(out, "$1$2")
		out = re.ReplaceAllString(out, "$1$2")
	}
	out = markdownEscape.ReplaceAllString(out, "$1")
	out = edgeEmphasis.ReplaceAllString(out, "$1$2$3$4")
	return edgeEmphasis.ReplaceAllString(out, "$1$2$3$4")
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
}

// DefaultPromptInjectionThresholds returns the defaults: tool output
// is scanned, with the broad rules.
func DefaultPromptInjectionThresholds() PromptInjectionThresholds {
	return PromptInjectionThresholds{ScanToolOutput: true}
}
