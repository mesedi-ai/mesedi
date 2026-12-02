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
  ["anthropic_api_key", "\\bsk-ant-(?:api03-)?[A-Za-z0-9_-]{20,}\\b", "critical"],
  ["aws_access_key", "\\bAKIA[0-9A-Z]{16}\\b", "critical"],
  ["aws_temporary_token", "\\bASIA[0-9A-Z]{16}\\b", "critical"],
  ["credit_card_pan", "\\b(?:4\\d{3}|5[1-5]\\d{2}|3[47]\\d{2}|6011)[ -]?\\d{4}[ -]?\\d{4}[ -]?\\d{4}\\b", "high"],
  ["gcp_service_account_json", "\"type\"\\s*:\\s*\"service_account\"", "critical"],
  ["gemini_api_key", "\\bAIza[A-Za-z0-9_-]{35}\\b", "critical"],
  ["github_personal_token", "\\b(?:ghp_[A-Za-z0-9]{36}|github_pat_[A-Za-z0-9_]{82})\\b", "critical"],
  ["github_oauth_token", "\\b(?:gho|ghu|ghs|ghr)_[A-Za-z0-9]{36}\\b", "critical"],
  ["jwt", "\\beyJ[A-Za-z0-9_-]{8,}\\.[A-Za-z0-9_-]{8,}\\.[A-Za-z0-9_-]{8,}\\b", "critical"],
  ["openai_api_key", "\\bsk-(?:proj-)?[A-Za-z0-9_-]{20,}\\b", "critical"],
  ["private_key_pem", "-----BEGIN (?:RSA |DSA |EC |OPENSSH |PGP |ENCRYPTED )?PRIVATE KEY-----", "critical"],
  ["slack_token", "\\bxox[baprs]-[A-Za-z0-9-]{10,}\\b", "critical"],
  ["ssn_us", "\\b\\d{3}-\\d{2}-\\d{4}\\b", "high"],
  ["stripe_live_publishable_key", "\\bpk_live_[0-9a-zA-Z]{24,}\\b", "critical"],
  ["stripe_live_restricted_key", "\\brk_live_[0-9a-zA-Z]{24,}\\b", "critical"],
  ["stripe_live_secret_key", "\\bsk_live_[0-9a-zA-Z]{24,}\\b", "critical"],
];

const COMPILED = REDACTION_RULES.map(([id, pattern]) => [id, new RegExp(pattern, "g")] as const);

/**
 * Replace each secret in text with [REDACTED:<rule id>]. Returns the new
 * text and the rule ids, in order. Overlapping matches keep the longer;
 * an exact tie keeps the rule listed first.
 */
export function redactText(text: string): { text: string; ruleIds: string[] } {
  const hits: Array<[number, number, string]> = [];
  for (const [id, rx] of COMPILED) {
    rx.lastIndex = 0;
    for (const m of text.matchAll(rx)) {
      const start = m.index ?? 0;
      hits.push([start, start + m[0].length, id]);
    }
  }
  if (hits.length === 0) return { text, ruleIds: [] };
  // Array.prototype.sort is stable, so rule order survives an exact tie.
  hits.sort((a, b) => (a[0] !== b[0] ? a[0] - b[0] : b[1] - a[1]));
  const merged: Array<[number, number, string]> = [hits[0]!];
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
  let out = "";
  let cursor = 0;
  for (const [start, end, id] of merged) {
    out += text.slice(cursor, start) + "[REDACTED:" + id + "]";
    cursor = end;
  }
  return { text: out + text.slice(cursor), ruleIds: merged.map((h) => h[2]) };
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
