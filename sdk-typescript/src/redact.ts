/**
 * Secret redaction before a report is fingerprinted and signed.
 *
 * From version 0.13.0 the SDK removes secrets from a report before it is
 * chained, so the report's fingerprint (and signature) covers exactly
 * what Mesedi stores. Until then the backend removed them on arrival,
 * after the fingerprint was taken, so a redacted report's content no
 * longer matched its fingerprint and the evidence checker could not tell
 * redaction from a forgery (the outside review's round 4, finding N2).
 *
 * From version 0.14.0 every value of every report is scanned: every
 * string, every object key and every number, at any depth, and then each
 * top-level field's JSON text, for a secret that spans several values.
 * Until then only a fixed list of fields per report kind was scanned, so
 * a secret in any other field (a tool's result_summary, a memory write,
 * a checkpoint) was signed and stored in clear (the outside review's
 * round 5, N13).
 *
 * The rules and the results are the backend's own:
 * spec/dlp_redaction_test_vectors.json holds both, and the backend, this
 * SDK and the Python SDK each fail their tests if they differ from it.
 * The backend still scans every report as a second pass, and raises the
 * same data_leakage alert for each [REDACTED:rule] mark left here.
 */

/**
 * [rule id, pattern, severity], in the order the backend lists them. On
 * an exact tie (an Anthropic key, which the OpenAI rule also matches)
 * the rule listed first names the match. JavaScript regular expressions
 * without the u flag treat \b and \d as ASCII, as Go's do.
 */
export const REDACTION_RULES: ReadonlyArray<readonly [string, string, string]> = [
  ["anthropic_api_key", "sk-ant-(?:api03-)?[A-Za-z0-9_-]{20,}\\b", "critical"],
  ["aws_access_key", "AKIA[0-9A-Z]{16}\\b", "critical"],
  ["aws_temporary_token", "ASIA[0-9A-Z]{16}\\b", "critical"],
  ["credit_card_pan", "\\b(?:4\\d{3}|5[1-5]\\d{2}|3[47]\\d{2}|6011)[ -]?\\d{4}[ -]?\\d{4}[ -]?\\d{4}\\b", "high"],
  ["gcp_service_account_json", "\"type\"\\s*:\\s*\"service_account\"", "critical"],
  ["gemini_api_key", "AIza[A-Za-z0-9_-]{35}\\b", "critical"],
  ["github_personal_token", "(?:ghp_[A-Za-z0-9]{36}|github_pat_[A-Za-z0-9_]{82})\\b", "critical"],
  ["github_oauth_token", "(?:gho|ghu|ghs|ghr)_[A-Za-z0-9]{36}\\b", "critical"],
  ["huggingface_token", "(?:hf_|api_org_)[A-Za-z0-9]{30,}\\b", "critical"],
  ["jwt", "eyJ[A-Za-z0-9_-]{8,}\\.[A-Za-z0-9_-]{8,}\\.[A-Za-z0-9_-]{8,}\\b", "critical"],
  ["openai_api_key", "\\bsk-(?:proj-)?[A-Za-z0-9_-]{20,}\\b", "critical"],
  ["private_key_pem", "-----BEGIN (?:RSA |DSA |EC |OPENSSH |PGP |ENCRYPTED )?PRIVATE KEY-----", "critical"],
  ["slack_token", "xox[baprs]-[A-Za-z0-9-]{10,}\\b", "critical"],
  ["ssn_us", "\\b\\d{3}-\\d{2}-\\d{4}\\b", "high"],
  ["stripe_live_publishable_key", "pk_live_[0-9a-zA-Z]{24,}\\b", "critical"],
  ["stripe_live_restricted_key", "rk_live_[0-9a-zA-Z]{24,}\\b", "critical"],
  ["stripe_live_secret_key", "sk_live_[0-9a-zA-Z]{24,}\\b", "critical"],
];

const COMPILED = REDACTION_RULES.map(([id, pattern]) => [id, new RegExp(pattern, "g")] as const);

type Match = [number, number, string];

/** Merged matches in text: overlapping matches keep the longer; an exact tie keeps the rule listed first. */
function scan(text: string): Match[] {
  const hits: Match[] = [];
  for (const [id, rx] of COMPILED) {
    rx.lastIndex = 0;
    for (const m of text.matchAll(rx)) {
      const start = m.index ?? 0;
      hits.push([start, start + m[0].length, id]);
    }
  }
  if (hits.length === 0) return [];
  // Array.prototype.sort is stable, so rule order survives an exact tie.
  hits.sort((a, b) => (a[0] !== b[0] ? a[0] - b[0] : b[1] - a[1]));
  const merged: Match[] = [hits[0]!];
  for (const h of hits.slice(1)) {
    const last = merged[merged.length - 1]!;
    if (h[0] < last[1]) {
      if (h[1] > last[1]) {
        last[1] = h[1];
        last[2] = h[2];
      }
      continue;
    }
    merged.push([h[0], h[1], h[2]]);
  }
  return merged;
}

function apply(text: string, merged: Match[]): string {
  let out = "";
  let cursor = 0;
  for (const [start, end, id] of merged) {
    if (start < cursor) continue;
    out += text.slice(cursor, start) + "[REDACTED:" + id + "]";
    cursor = end;
  }
  return out + text.slice(cursor);
}

/*
 * Decoding for the secret scan (outside review round 6, N22). A key written
 * with an invisible character inside it, "%5F" for its underscore, or
 * "&#103;" for a letter is one step from usable, so text is also scanned as
 * decoded, and the matching span of the original is removed. The list is
 * fixed and identical in the backend (internal/dlp/decode.go) and the
 * Python SDK; there is no Unicode letter folding, whose tables differ
 * between runtimes.
 */
const IGNORABLE_RANGES: ReadonlyArray<readonly [number, number]> = [
  [0x00ad, 0x00ad], [0x034f, 0x034f], [0x061c, 0x061c], [0x180e, 0x180e],
  [0x200b, 0x200f], [0x202a, 0x202e], [0x2060, 0x2064], [0x2066, 0x2069],
  [0xfeff, 0xfeff],
];
const NAMED_REFS: Readonly<Record<string, string>> = {
  amp: "&", lt: "<", gt: ">", quot: '"', apos: "'",
  lowbar: "_", UnderBar: "_", period: ".", colon: ":",
  equals: "=", sol: "/", num: "#", percnt: "%", plus: "+",
};
const HEX = /^[0-9a-fA-F]$/;

function ignorable(cp: number): boolean {
  return IGNORABLE_RANGES.some(([lo, hi]) => cp >= lo && cp <= hi);
}

/** The character "&#N;", "&#xH;" or "&name;" at text[i] stands for, and its length. */
function charRef(text: string, i: number): [string, number] | null {
  const end = text.indexOf(";", i);
  if (end < i + 2 || end > i + 10) return null;
  const body = text.slice(i + 1, end);
  if (body[0] !== "#") {
    return Object.prototype.hasOwnProperty.call(NAMED_REFS, body) ? [NAMED_REFS[body]!, end + 1 - i] : null;
  }
  let digits = body.slice(1);
  let base = 10;
  if (digits[0] === "x" || digits[0] === "X") {
    digits = digits.slice(1);
    base = 16;
  }
  if (digits.length === 0 || (base === 10 && digits.length > 7) || (base === 16 && digits.length > 6)) return null;
  const allowed = base === 16 ? /^[0-9a-fA-F]+$/ : /^[0-9]+$/;
  if (!allowed.test(digits)) return null;
  const cp = parseInt(digits, base);
  if (cp === 0 || cp > 0x10ffff || (cp >= 0xd800 && cp <= 0xdfff)) return null;
  return [String.fromCodePoint(cp), end + 1 - i];
}

/** The decoded text and, for each of its code units, the index in text where its character starts, plus text.length. */
function decode(text: string): [string, number[]] {
  let out = "";
  const idx: number[] = [];
  const emit = (ch: string, at: number): void => {
    if (ignorable(ch.codePointAt(0)!)) return;
    out += ch;
    for (let k = 0; k < ch.length; k++) idx.push(at);
  };
  let i = 0;
  while (i < text.length) {
    const cp = text.codePointAt(i)!;
    const ch = String.fromCodePoint(cp);
    if (ch === "&") {
      const ref = charRef(text, i);
      if (ref) {
        emit(ref[0], i);
        i += ref[1];
        continue;
      }
    } else if (ch === "%" && i + 2 < text.length && HEX.test(text[i + 1]!) && HEX.test(text[i + 2]!)) {
      const v = parseInt(text.slice(i + 1, i + 3), 16);
      if (v <= 0x7f) {
        emit(String.fromCharCode(v), i);
        i += 3;
        continue;
      }
    }
    emit(ch, i);
    i += ch.length;
  }
  idx.push(text.length);
  return [out, idx];
}

/**
 * Replace each secret in text with [REDACTED:<rule id>]. Returns the new
 * text and the rule ids, in order: the matches in the text as sent, then
 * those found only once it is decoded (see decode).
 */
export function redactText(text: string): { text: string; ruleIds: string[] } {
  const merged = scan(text);
  let redacted = merged.length > 0 ? apply(text, merged) : text;
  const ruleIds = merged.map((h) => h[2]);
  const [decoded, idx] = decode(redacted);
  if (decoded !== redacted) {
    const found = scan(decoded);
    if (found.length > 0) {
      const mapped: Match[] = found.map(([s, e, r]) => [idx[s]!, idx[e]!, r]);
      redacted = apply(redacted, mapped);
      ruleIds.push(...mapped.map((h) => h[2]));
    }
  }
  return { text: redacted, ruleIds };
}

/** JSON text with object keys sorted, so the same value always scans the same. */
function sortedJson(value: unknown): string {
  return JSON.stringify(value, (_k, v: unknown) => {
    if (v && typeof v === "object" && !Array.isArray(v)) {
      const o = v as Record<string, unknown>;
      return Object.fromEntries(Object.keys(o).sort().map((k) => [k, o[k]]));
    }
    return v;
  });
}

function isPlainObject(v: unknown): v is Record<string, unknown> {
  return v !== null && typeof v === "object" && !Array.isArray(v);
}

/**
 * value with every secret in it removed, at any depth: strings, object
 * keys and numbers (a card number sent as a number is still a card
 * number). A number with a secret in it becomes its redacted text.
 * Arrays and objects are copied only when something changed.
 */
function clean(value: unknown): { value: unknown; changed: boolean } {
  if (typeof value === "string") {
    const r = redactText(value);
    return { value: r.text, changed: r.ruleIds.length > 0 };
  }
  if (typeof value === "number") {
    const r = redactText(JSON.stringify(value));
    return r.ruleIds.length > 0 ? { value: r.text, changed: true } : { value, changed: false };
  }
  if (Array.isArray(value)) {
    let changed = false;
    const items = value.map((v: unknown) => {
      const c = clean(v);
      changed = changed || c.changed;
      return c.value;
    });
    return changed ? { value: items, changed } : { value, changed: false };
  }
  if (isPlainObject(value)) {
    let changed = false;
    const out: Record<string, unknown> = {};
    for (const [k, v] of Object.entries(value)) {
      const key = redactText(k);
      const c = clean(v);
      changed = changed || key.ruleIds.length > 0 || c.changed;
      out[key.text] = c.value;
    }
    return changed ? { value: out, changed } : { value, changed: false };
  }
  return { value, changed: false };
}

/**
 * One top-level field: every value in it, then, for a structured field,
 * its JSON text, which catches a secret that spans several values (the
 * type field of a cloud service-account file). A field with a
 * secret left in its text becomes its redacted text, as before 0.14.0.
 */
function cleanField(value: unknown): { value: unknown; changed: boolean } {
  const c = clean(value);
  if (c.value !== null && typeof c.value === "object") {
    let text: string | undefined;
    try {
      text = sortedJson(c.value);
    } catch {
      text = undefined;
    }
    if (text !== undefined) {
      const r = redactText(text);
      if (r.ruleIds.length > 0) return { value: r.text, changed: true };
    }
  }
  return c;
}

/**
 * The payload with every secret removed from every value, for every
 * report kind. eventType is kept for callers; every kind is scanned the
 * same way. The payload is copied, never changed in place; a payload
 * with nothing to remove is returned as it is.
 */
export function redactPayload(_eventType: string, payload: Record<string, unknown>): Record<string, unknown> {
  if (!isPlainObject(payload)) {
    const c = cleanField(payload);
    return (c.changed ? c.value : payload) as Record<string, unknown>;
  }
  let changed = false;
  const out: Record<string, unknown> = {};
  for (const [k, v] of Object.entries(payload)) {
    const key = redactText(k);
    const c = cleanField(v);
    changed = changed || key.ruleIds.length > 0 || c.changed;
    out[key.text] = c.value;
  }
  return changed ? out : payload;
}

/**
 * text cut to max characters with a "..." marker, secrets removed first:
 * cutting first could leave part of a secret too short for its rule to
 * match, and so stored.
 */
export function truncateClean(text: string, max: number): string {
  if (text.length <= max) return text;
  const cleaned = redactText(text).text;
  if (cleaned.length <= max) return cleaned;
  return cleaned.slice(0, max - 3) + "...";
}

/** text cut to its first max characters, secrets removed first. */
export function cutClean(text: string, max: number): string {
  if (text.length <= max) return text;
  return redactText(text).text.slice(0, max);
}
