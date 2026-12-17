// Package dlp implements the Data Loss Prevention scanner that gates
// outbound LLM prompts + tool-call arguments against a registry of
// regex rules matching secrets and PII. Hits are clustered into the
// data_leakage failure_class so SecOps gets a single page per (rule,
// architectural code path) pair rather than one alert per request.
//
// First-pass design notes:
//
//  1. Rules live in code, not in a database. They're security
//     primitives that change at human cadence and need to ship the
//     instant a customer accepts a deploy. A future revision can
//     overlay per-project rule overrides on top of this built-in
//     baseline.
//
//  2. Every rule has a severity. "critical" rules block + cluster
//     immediately (real API keys, signed tokens). "high" rules
//     redact + cluster but don't escalate to security-incident tier
//     (PII patterns like SSN where the false-positive risk is
//     non-trivial). The dashboard renders both, but webhook tiers
//     can be wired up to fire only on critical.
//
//  3. Patterns are tuned to minimize false positives at the expense
//     of some recall. Real production deployments will add their own
//     rules per-tenant once the rule-table primitive (
//     follow-up) ships. Until then we ship a conservative baseline
//     that catches the cases enterprise procurement reviewers ask
//     about: AWS keys, GCP keys, Stripe live keys, GitHub tokens,
//     Slack tokens, JWTs, private-key PEM headers, SSN, credit
//     cards.
//
//  4. The package exposes a single Scanner constructor that compiles
//     all enabled rules once at startup and reuses the *regexp.Regexp
//     instances for every scan. Go's regexp engine is RE2-based, so
//     all patterns here are guaranteed linear-time and free of
//     catastrophic-backtracking risk.
package dlp

import (
	"fmt"
	"regexp"
	"sync"
)

// Severity codes for a Rule. Affects clustering and downstream
// webhook routing but not the scan path itself.
type Severity string

const (
	SeverityCritical Severity = "critical" // real credentials / signed tokens
	SeverityHigh     Severity = "high"     // PII with non-trivial false-positive risk
	SeverityMedium   Severity = "medium"   // reserved for future rule expansion
)

// Rule is one named pattern the scanner matches against payload
// fields. ID is the stable signature used in failure_group
// clustering, callers MUST treat it as opaque (no parsing).
type Rule struct {
	// ID is the canonical, stable identifier used as the clustering
	// signature on data_leakage failure_groups (e.g. "aws_access_key").
	// Adding a new rule with the same ID as an existing one
	// re-points future hits at the same group; that's the intended
	// behavior when a rule definition is tightened to reduce false
	// positives.
	ID string
	// Label is the short human-friendly description rendered in the
	// dashboard alongside the chip ("AWS access key ID").
	Label string
	// Pattern is the regular expression evaluated against payload
	// fields. Linear-time guaranteed (RE2). Use look-anchored
	// boundaries (\b, ^, $) where false positives are likely.
	Pattern string
	// Severity controls webhook routing tier and the dashboard chip
	// color. Critical rules represent real credentials; high rules
	// represent PII with non-trivial false-positive risk; medium
	// is reserved.
	Severity Severity
	// Guard skips a match that touches an ASCII letter or digit on
	// either side, for rules whose prefix occurs inside ordinary words
	// ("task-ant-...", "highs_...") or whose digits run on ("card_4111"
	// is caught, "41111111111111112" is not). An underscore, a hyphen
	// or punctuation next to the match does not skip it. Rules without
	// Guard match glued to anything on either side (outside review
	// round 7, N28 and N29; owner decision G3, 3 December 2026).
	Guard bool
	// KeepIf, for a guarded rule, keeps a match the guard would skip
	// when this pattern is found in the match: the shape of a real key,
	// which ordinary words never have.
	KeepIf string
	// SkipInNumber skips a match that is part of a decimal number (a
	// digit and a point just before it, or a point and a digit just
	// after it) or lies inside a UUID-shaped id (8-4-4-4-12 hex). A
	// comma is not read as a decimal point, so a comma-separated list of
	// card numbers is still matched (owner decision of 4 December 2026,
	// after the batch 12 attack review found 1,330 of 10,000 random
	// decimals and 45 of 200,000 random UUIDs redacted as cards).
	SkipInNumber bool
	// Need skips a match in which this pattern is not found: a shape
	// every real key has and ordinary names lack.
	Need string
}

// WideRules returns the built-in rules with matching as it was before
// 4 December 2026: cards inside decimal numbers and UUID-shaped ids
// (cards), and OpenAI-shaped names with no digit and Hugging Face tokens
// glued to a letter or digit (names). A project chooses each with a
// setting; the server applies it when it re-scans.
func WideRules(cards, names bool) []Rule {
	out := BuiltinRules()
	for i := range out {
		if cards {
			out[i].SkipInNumber = false
		}
		if names {
			switch out[i].ID {
			case "openai_api_key":
				out[i].Need = ""
			case "huggingface_token":
				out[i].Guard = false
			}
		}
	}
	return out
}

// builtinRules is the package's baseline rule registry. Adding a
// rule here ships with the next deploy. Keep entries in alphabetical
// order by ID so diffs stay clean.
//
// Patterns sourced from each vendor's official documentation at the
// time the rule was added; revisit annually as new key formats ship.
var builtinRules = []Rule{
	{
		ID:    "anthropic_api_key",
		Label: "Anthropic API key",
		// Covers both the modern project-scoped sk-ant-api03- form
		// and the legacy sk-ant- form. Mesedi customers are the
		// most-exposed segment for these, they instrument LLM
		// calls, so an Anthropic key leaking through a prompt,
		// tool argument, or validator message reaches the same
		// observability pipeline as the call itself. Alphabetized
		// BEFORE openai_api_key intentionally, the OpenAI rule's
		// pattern `\bsk-...` would otherwise also match Anthropic
		// keys; ordering this rule first lets mergeOverlapping
		// keep the more-specific match.
		Pattern:  `sk-ant-(?:api03-|admin01-)?[A-Za-z0-9_-]{20,}`,
		Severity: SeverityCritical,
		Guard:    true,
		KeepIf:   `^sk-ant-(?:api03|admin01)-`,
	},
	{
		ID:       "aws_access_key",
		Label:    "AWS access key ID",
		Pattern:  `AKIA[0-9A-Z]{16}`,
		Severity: SeverityCritical,
	},
	{
		ID:       "aws_temporary_token",
		Label:    "AWS temporary credentials token",
		Pattern:  `ASIA[0-9A-Z]{16}`,
		Severity: SeverityCritical,
	},
	{
		ID:    "credit_card_pan",
		Label: "Credit card primary account number",
		// 16 digits in four groups of four, starting 4 (Visa), 51 to 55
		// or 2221 to 2720 (Mastercard), 34 or 37, 6011 or 65 (Discover);
		// or 15 digits in groups of 4, 6 and 5 starting 34 or 37
		// (American Express). Groups may be separated by a space, a
		// non-breaking space or a dash. Guarded, so a longer digit run
		// does not match, and no Luhn check is applied: a number of one
		// of these shapes matches whether or not it is a valid card.
		// Severity=High keeps it out of the default promotion.
		Pattern:      "(?:(?:4\\d{3}|5[1-5]\\d{2}|2(?:22[1-9]|2[3-9]\\d|[3-6]\\d{2}|7[01]\\d|720)|3[47]\\d{2}|6011|65\\d{2})[ \u00a0-]?\\d{4}[ \u00a0-]?\\d{4}[ \u00a0-]?\\d{4}|3[47]\\d{2}[ \u00a0-]?\\d{6}[ \u00a0-]?\\d{5})",
		Severity:     SeverityHigh,
		Guard:        true,
		SkipInNumber: true,
	},
	{
		ID:    "gcp_service_account_json",
		Label: "GCP service-account JSON key fragment",
		// Look for the unmistakeable header that prefixes every
		// downloaded GCP service-account JSON key body. Other forms
		// of GCP credentials (OAuth refresh tokens, etc.) need
		// future rules.
		Pattern:  `"type"[\t\n\f\r ]*:[\t\n\f\r ]*"service_account"`,
		Severity: SeverityCritical,
	},
	{
		ID:    "gemini_api_key",
		Label: "Google AI / Gemini API key",
		// Google AI Studio / Gemini API keys use the unambiguous
		// AIza prefix followed by exactly 35 alphanumeric +
		// underscore + hyphen characters (39 chars total). The
		// prefix is unique enough that this rule has near-zero
		// false-positive rate. Same Critical severity as other
		// provider-key patterns.
		Pattern:  `AIza[A-Za-z0-9_-]{35}`,
		Severity: SeverityCritical,
	},
	{
		ID:    "github_personal_token",
		Label: "GitHub personal access token (classic / fine-grained)",
		// Covers ghp_ (classic) and github_pat_ (fine-grained). PEM
		// quotes the prefix list because both variants are present
		// in production today.
		Pattern:  `(?:ghp_[A-Za-z0-9]{36}|github_pat_[A-Za-z0-9_]{82})`,
		Severity: SeverityCritical,
	},
	{
		ID:       "github_oauth_token",
		Label:    "GitHub OAuth user token",
		Pattern:  `(?:gho|ghu|ghs|ghr)_[A-Za-z0-9]{36}`,
		Severity: SeverityCritical,
		Guard:    true,
		KeepIf:   `_(?:[A-Za-z]+[0-9]|[0-9]+[A-Za-z])`,
	},
	{
		ID:    "huggingface_token",
		Label: "Hugging Face access token (hf_) or organization API token (api_org_)",
		// Hugging Face publishes no length or character set; its docs
		// show "hf_..." only. gitleaks and trufflehog both match 34
		// characters after hf_ or api_org_ (one letters only, one
		// letters and digits); 30 or more letters or digits catches
		// both and a longer future format (owner decision, 3 December
		// 2026). Guarded from 4 December 2026: in random base64 text
		// "hf_" followed by 30 letters or digits turned up in 11 of 200
		// 32 KB blocks, always glued to a letter or digit.
		Pattern:  `(?:hf_|api_org_)[A-Za-z0-9]{30,}`,
		Severity: SeverityCritical,
		Guard:    true,
	},
	{
		ID:    "jwt",
		Label: "JSON Web Token (JWT)",
		// Three or more base64url segments separated by dots. The
		// first segment must start with "eyJ" (base64 of {"). This
		// constraint cuts the false-positive rate dramatically vs
		// matching three generic base64 segments. Every further
		// segment is taken too: a token glued to another one runs its
		// signature into the next token's header, and with three only
		// the next token's payload and signature stayed (batch 12
		// attack review, fourth pass).
		Pattern:  `eyJ[A-Za-z0-9_-]{8,}(?:\.[A-Za-z0-9_-]{8,}){2,}`,
		Severity: SeverityCritical,
	},
	{
		ID:    "openai_api_key",
		Label: "OpenAI API key",
		// Covers the legacy sk- form and the newer project-scoped
		// sk-proj- form. A match must hold a digit: every OpenAI key
		// format holds "T3BlbkFJ" (gitleaks rule openai-api-key), and
		// names such as "sk-learn_pipeline_with_standard_scaler" do not
		// (owner decision of 4 December 2026).
		Pattern:  `sk-(?:proj-)?[A-Za-z0-9_-]{20,}`,
		Severity: SeverityCritical,
		Guard:    true,
		Need:     `[0-9]`,
	},
	{
		ID:    "private_key_pem",
		Label: "Private key (PEM, SSH2 or PuTTY)",
		// The whole key: from -----BEGIN ... PRIVATE KEY----- (any key
		// type, and the SSH2 "---- BEGIN ... ----" form) through every
		// following line of key text and armor headers (indented, quoted
		// with ">", ending in spaces, or joined by spaces on one line) and
		// its END line when there is one; and a PuTTY file's Private-Lines
		// block. Each step reads forward only, so the SDKs' regex engines
		// stay linear on text with many BEGIN lines and no END.
		// Until batch 12 only the BEGIN line was removed and the key
		// itself stayed (batch 12 attack review, both passes). Line breaks
		// are matched as sent (CR, LF, U+2028, U+2029, U+0085, vertical
		// tab, form feed), as code writes them with any number of
		// backslashes ("\n", and "\\n" in JSON inside JSON), as "<br>",
		// "<p>" or "<div>" tags, after a quoted-printable "=", and joined
		// by commas or by quotes (a key split into adjacent string
		// literals); "\/" is read as "/" by the decoding (batch 12 attack
		// review, fifth pass). Strings joined with "+" are not followed:
		// a key line can start with "+", and reading both ways made the
		// SDKs' regex engines take time that grew with the square of the
		// text.
		Pattern:  "(?:-{4,5}[ +]?BEGIN[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5}[^-]*(?:-(?:(?:[ +]?(?:B(?:E(?:GI?)?)?)?)-)*(?:[^ +B-]|[ +](?:[^B-]|B(?:[^E-]|E(?:[^G-]|G(?:[^I-]|I[^N-]))))|B(?:[^E-]|E(?:[^G-]|G(?:[^I-]|I[^N-]))))[^-]*)*(?:-(?:(?:[ +]?(?:B(?:E(?:GI?)?)?)?)-)*(?:[ +]?(?:B(?:E(?:GI?)?)?)?))?-{4,5}[ +]?END[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5}|-{4,5}[ +]?BEGIN[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5}(?:[A-Za-z0-9+/]+={0,2})?(?:(?:(?:(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)|\\\\*[\"']\\\\*[\"'](?:\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)?)(?:(?:[A-Za-z0-9+/]{20,}={0,2}|(?:[A-Za-z0-9+/]{2})*(?:==|[A-Za-z0-9+/]=))|(?:[Pp][Rr][Oo][Cc]-[Tt][Yy][Pp][Ee]|[Dd][Ee][Kk]-[Ii][Nn][Ff][Oo]|[Cc][Oo][Mm][Mm][Ee][Nn][Tt]|[Vv][Ee][Rr][Ss][Ii][Oo][Nn]|[Cc][Hh][Aa][Rr][Ss][Ee][Tt]|[Hh][Aa][Ss][Hh]|[Mm][Ee][Ss][Ss][Aa][Gg][Ee][Ii][Dd]|[Ss][Uu][Bb][Jj][Ee][Cc][Tt]|[Xx]-[A-Za-z0-9-]+):(?:-{4,5}[ +]?BEGIN[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5}[^-]*(?:-(?:(?:[ +]?(?:B(?:E(?:GI?)?)?)?)-)*(?:[^ +B-]|[ +](?:[^B-]|B(?:[^E-]|E(?:[^G-]|G(?:[^I-]|I[^N-]))))|B(?:[^E-]|E(?:[^G-]|G(?:[^I-]|I[^N-]))))[^-]*)*(?:-(?:(?:[ +]?(?:B(?:E(?:GI?)?)?)?)-)*(?:[ +]?(?:B(?:E(?:GI?)?)?)?))?-{4,5}[ +]?END[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5}|[^\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|<+(?:/(?:/|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|<*\\\\+(?:[^\\\\<rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|<+(?:/(?:/|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])))*(?:\\\\+(?:\\r\\n|[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)(?:-{0,3}(?:[^\\\\<\\r\\n\u2028\u2029\u0085\\v\\f-]|<+(?:/(?:/|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|<*\\\\+(?:[^\\\\<rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|<+(?:/(?:/|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])))(?:-{4,5}[ +]?BEGIN[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5}[^-]*(?:-(?:(?:[ +]?(?:B(?:E(?:GI?)?)?)?)-)*(?:[^ +B-]|[ +](?:[^B-]|B(?:[^E-]|E(?:[^G-]|G(?:[^I-]|I[^N-]))))|B(?:[^E-]|E(?:[^G-]|G(?:[^I-]|I[^N-]))))[^-]*)*(?:-(?:(?:[ +]?(?:B(?:E(?:GI?)?)?)?)-)*(?:[ +]?(?:B(?:E(?:GI?)?)?)?))?-{4,5}[ +]?END[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5}|[^\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|<+(?:/(?:/|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|<*\\\\+(?:[^\\\\<rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|<+(?:/(?:/|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])))*)?)?))*(?:(?:(?:(?:(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)|\\\\*[\"']\\\\*[\"'](?:\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)?)(?:[A-Za-z0-9+/]{1,19}={0,2}(?:(?:(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)|\\\\*[\"']\\\\*[\"'](?:\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)?))?(?:=[A-Za-z0-9+/]{4}(?:(?:(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)|\\\\*[\"']\\\\*[\"'](?:\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)?))?)?-{4,5}[ +]?END[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5})?|Private-Lines:[\\t ]*[0-9]+(?:(?:(?:(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)|\\\\*[\"']\\\\*[\"'](?:\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)?)[A-Za-z0-9+/]*[0-9+/][A-Za-z0-9+/]*={0,2})+)",
		Severity: SeverityCritical,
	},
	{
		ID:       "slack_token",
		Label:    "Slack token",
		Pattern:  `xox[baprs]-[A-Za-z0-9-]{10,}`,
		Severity: SeverityCritical,
	},
	{
		ID:    "ssn_us",
		Label: "US Social Security Number",
		// Conservative: requires the canonical XXX-XX-XXXX format
		// with hyphens. False-positive risk on long phone numbers
		// is non-zero, so we ship as High not Critical.
		Pattern:  `\d{3}-\d{2}-\d{4}`,
		Severity: SeverityHigh,
		Guard:    true,
	},
	{
		ID:       "stripe_live_publishable_key",
		Label:    "Stripe live publishable key",
		Pattern:  `pk_live_[0-9a-zA-Z]{24,}`,
		Severity: SeverityCritical,
	},
	{
		ID:       "stripe_live_restricted_key",
		Label:    "Stripe live restricted key",
		Pattern:  `rk_live_[0-9a-zA-Z]{24,}`,
		Severity: SeverityCritical,
	},
	{
		ID:       "stripe_live_secret_key",
		Label:    "Stripe live secret key",
		Pattern:  `sk_live_[0-9a-zA-Z]{24,}`,
		Severity: SeverityCritical,
	},
}

// BuiltinRules returns a copy of the package's compiled-in rule
// registry. Callers that want to override / extend / disable specific
// rules can use this as the starting point for their own ruleset.
func BuiltinRules() []Rule {
	out := make([]Rule, len(builtinRules))
	copy(out, builtinRules)
	return out
}

// RuleByID looks up a single rule by its canonical ID. Returns nil
// when the ID isn't in the registry. Used by the data_leakage detector
// to translate clustering signatures back into human labels.
func RuleByID(id string) *Rule {
	for i := range builtinRules {
		if builtinRules[i].ID == id {
			r := builtinRules[i]
			return &r
		}
	}
	return nil
}

// validateBuiltins is called once via sync.OnceValue to compile every
// built-in rule's pattern at startup and surface any syntax error
// before the scanner is constructed. We never want a customer's first
// scan to fail because of a malformed rule shipped in code.
var validateBuiltins = sync.OnceValue(func() error {
	seen := map[string]bool{}
	for i, r := range builtinRules {
		if r.ID == "" {
			return fmt.Errorf("dlp: rule index %d has empty ID", i)
		}
		if seen[r.ID] {
			return fmt.Errorf("dlp: duplicate rule ID %q at index %d", r.ID, i)
		}
		seen[r.ID] = true
		if r.Pattern == "" {
			return fmt.Errorf("dlp: rule %q has empty pattern", r.ID)
		}
		if _, err := regexp.Compile(r.Pattern); err != nil {
			return fmt.Errorf("dlp: rule %q failed to compile: %w", r.ID, err)
		}
	}
	return nil
})

// ValidateBuiltins returns an error if any built-in rule's pattern
// fails to compile. Called once during server startup so we crash
// loudly during deploy rather than silently failing scans at runtime.
// Calling it more than once is cheap; the underlying check is memoized.
func ValidateBuiltins() error {
	return validateBuiltins()
}
