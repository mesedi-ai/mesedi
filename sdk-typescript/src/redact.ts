/**
 * Secret redaction before a report is fingerprinted and signed.
 *
 * From version 0.13.0 the SDK removes secrets from a report before it is
 * chained, so the secret never leaves this process and the report's
 * fingerprint (and signature) covers exactly what Mesedi stores. Until
 * then the backend removed them on arrival, after the fingerprint was
 * taken, so a redacted report's content no longer matched its
 * fingerprint and the evidence checker could not tell redaction from a
 * forgery (the outside review's round 4, finding N2).
 *
 * The rules, the fields scanned and the results are the backend's own:
 * spec/dlp_redaction_test_vectors.json holds all three, and the backend, this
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

/** The fields scanned for each event type. */
export const REDACTION_FIELDS: Readonly<Record<string, readonly string[]>> = {
  llm_call: ["system_prompt", "user_message", "response_text", "exception_message"],
  tool_call: ["arguments", "return_value", "error", "exception_message"],
  mcp_call: ["arguments", "return_value", "error"],
  validator_result: ["reason", "message"],
  exception: ["message"],
};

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

/**
 * The payload with secrets removed from the scanned fields of its event
 * type. A string field is scanned as it is; any other value as its JSON
 * text, replaced by the redacted text only when something was found, as
 * the backend does. The payload is copied, never changed in place; a
 * payload with nothing to remove is returned as it is.
 */
export function redactPayload(eventType: string, payload: Record<string, unknown>): Record<string, unknown> {
  const fields = REDACTION_FIELDS[eventType];
  if (!fields || !payload || typeof payload !== "object" || Array.isArray(payload)) return payload;
  let changed: Record<string, unknown> | null = null;
  for (const key of fields) {
    if (!(key in payload)) continue;
    const value = payload[key];
    let text: string;
    if (typeof value === "string") {
      text = value;
    } else {
      try {
        const s = sortedJson(value);
        if (s === undefined) continue;
        text = s;
      } catch {
        continue;
      }
    }
    const r = redactText(text);
    if (r.ruleIds.length > 0) {
      changed = changed ?? { ...payload };
      changed[key] = r.text;
    }
  }
  return changed ?? payload;
}
