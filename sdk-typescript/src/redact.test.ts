/**
 * Runs the shared redaction spec (spec/dlp_redaction_test_vectors.json and
 * the case files it lists). The backend and the Python SDK run the same files. From 0.13.0 this SDK
 * removes secrets before it fingerprints and signs a report, so all
 * three must redact identically.
 */
import { readFileSync, readdirSync } from "node:fs";

import { describe, expect, it } from "vitest";

import { ReportChainer, payloadBytes, reportFingerprint } from "./chain.js";
import type { Event } from "./events.js";
import { REDACTION_RULES, cutClean, redactPayload, redactText, scanInternals, truncateClean } from "./redact.js";

type Vector = { name: string; text_parts: string[]; redacted_parts: string[]; rule_ids: string[] };
const SPEC_DIR = new URL("../../spec/", import.meta.url);
const spec = JSON.parse(readFileSync(new URL("dlp_redaction_test_vectors.json", SPEC_DIR), "utf8")) as {
  rules: Array<{ id: string; pattern: string; severity: string; guard: boolean; keep_if: string; skip_in_number: boolean; need: string }>;
  // The text cases sit in the files vector_files lists, grouped by kind of
  // secret; vector_count is their total (see the test below).
  vector_files: string[];
  vector_count: number;
  vectors: Vector[];
  ordinary_texts: string[];
  payload_vectors: Array<{
    name: string; event_type: string; payload_parts: string[]; redacted_parts: string[]; rule_ids: string[];
  }>;
};
spec.vectors = spec.vector_files.flatMap(
  (name) => (JSON.parse(readFileSync(new URL(name, SPEC_DIR), "utf8")) as { vectors: Vector[] }).vectors,
);

// A case file that goes missing, is added without being listed, or loses or
// gains a case fails here, so the three implementations cannot be tested
// against different sets of cases without anyone noticing.
describe("the shared case files", () => {
  it("are all listed and hold the stated number of cases", () => {
    expect(spec.vectors.length).toBe(spec.vector_count);
    const onDisk = readdirSync(new URL("dlp_redaction_vectors/", SPEC_DIR))
      .filter((f) => f.endsWith(".json"))
      .map((f) => "dlp_redaction_vectors/" + f)
      .sort();
    expect(onDisk).toEqual([...spec.vector_files].sort());
    expect(new Set(spec.vectors.map((v) => v.name)).size).toBe(spec.vectors.length);
  });
});

// Texts where removing one secret changes what sits beside another: a match
// skipped because it touched a letter or digit is found once its neighbour,
// often hidden behind an invisible character or a code, has become a mark.
// The backend uses the same pieces in spec_vectors_test.go and the Python SDK
// in test_redaction_vectors.py.
const REDACT_TWICE_PARTS = ["123-45-" + "6789", "4111" + "111111111111", "AKIA\u200b" + "ABCDEFGHIJKLMNOP",
  "AKIA&#173;" + "ABCDEFGHIJKLMNOP", "AKIA" + "ABCDEFGHIJKLMNOP", "ghp\u200b_" + "abcdefghijklmnopqrstuvwxyz0123456789",
  "ghp_" + "abcdefghijklmnopqrstuvwxyz0123456789", "sk-proj-" + "abcdefghijk%6Cmnopqrstuvwx1",
  "hf_" + "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdef1", "\u200b", "&#173;", "&shy", "&#65;", "%41", "\\063", "\\u0041",
  "x", " ", "9", ".", "-", "_"];

describe("shared redaction spec", () => {
  it("uses the backend's rules", () => {
    expect(REDACTION_RULES.map((r) => [...r])).toEqual(spec.rules.map((r) => [r.id, r.pattern, r.severity, r.guard, r.keep_if, r.skip_in_number, r.need]));
  });

  // A rule must compile under the Unicode flag too: a needless escape such
  // as \' is refused there (batch 12 attack review, eleventh pass).
  it("compiles every rule under the Unicode flag", () => {
    for (const r of spec.rules) expect(() => new RegExp(r.pattern, "u"), r.id).not.toThrow();
  });

  it("redacts every vector as the backend does", () => {
    for (const v of spec.vectors) {
      // Stored in pieces so no file holds a whole key-shaped string.
      const text = v.text_parts.join("");
      const want = v.redacted_parts.join("");
      expect({ name: v.name, ...redactText(text) }).toEqual({ name: v.name, text: want, ruleIds: v.rule_ids });
    }
  });

  it("redacts every payload vector as the backend does (every value, round 5 N13)", () => {
    expect(spec.payload_vectors.length).toBeGreaterThanOrEqual(10);
    for (const v of spec.payload_vectors) {
      const payload = JSON.parse(v.payload_parts.join("")) as Record<string, unknown>;
      const want = JSON.parse(v.redacted_parts.join("")) as unknown;
      const got = redactPayload(v.event_type, payload);
      expect({ name: v.name, got }).toEqual({ name: v.name, got: want });
      const marks = [...JSON.stringify(got).matchAll(/\[REDACTED:([a-z_]+)\]/g)].map((m) => m[1]).sort();
      expect({ name: v.name, marks }).toEqual({ name: v.name, marks: v.rule_ids });
    }
  });

  it("never touches ordinary text (the shared false-alarm set, round 7 N29)", () => {
    expect(spec.ordinary_texts.length).toBeGreaterThanOrEqual(15);
    for (const text of spec.ordinary_texts) {
      expect({ text, ...redactText(text) }).toEqual({ text, text: text, ruleIds: [] });
    }
  });

  // 20,000 seeded texts take about 3.5 s alone, too close to the 5 s
  // default: it timed out once on a busy machine (20 December 2026).
  it("changes nothing when it redacts a redacted text (batch 12 third attack pass)", { timeout: 60_000 }, () => {
    const texts: string[] = [...spec.ordinary_texts, ...spec.vectors.map((v) => v.text_parts.join(""))];
    // mulberry32, seeded, as in redact.speed.test.ts.
    let seed = 7;
    const rnd = (n: number): number => {
      seed = (seed + 0x6d2b79f5) | 0;
      let t = Math.imul(seed ^ (seed >>> 15), 1 | seed);
      t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
      return ((t ^ (t >>> 14)) >>> 0) % n;
    };
    for (let k = 0; k < 20000; k++) {
      let text = "";
      for (let j = rnd(13); j >= 0; j--) text += REDACT_TWICE_PARTS[rnd(REDACT_TWICE_PARTS.length)];
      texts.push(text);
    }
    for (const text of texts) {
      const once = redactText(text).text;
      expect({ text, ...redactText(once) }).toEqual({ text, text: once, ruleIds: [] });
    }
  });

  it("changes nothing when it cleans a cleaned report", () => {
    for (const v of spec.payload_vectors) {
      const once = JSON.parse(v.redacted_parts.join("")) as Record<string, unknown>;
      expect({ name: v.name, got: redactPayload(v.event_type, once) }).toEqual({ name: v.name, got: once });
    }
  });

  it("removes a key glued to copies of itself in full", () => {
    // The same rule searches again from a few characters before the end of
    // each match, which reaches back past the start of the next key, as the
    // backend checks (TestEveryKeyStartFitsTheOverlapSearch). Social
    // security and card numbers glued to a copy read as one longer number,
    // which is left alone.
    const sample = new Map<string, string>();
    for (const v of spec.vectors) {
      const text = v.text_parts.join("");
      for (const [start, end, id] of scanInternals.scan(text)) {
        const key = text.slice(start, end);
        const own = scanInternals.scan(key);
        if (!sample.has(id) && own.length === 1 && own[0]![0] === 0 && own[0]![1] === key.length && own[0]![2] === id) {
          sample.set(id, key);
        }
      }
    }
    for (const rule of spec.rules) {
      expect(sample.has(rule.id), rule.id).toBe(true);
      if (rule.id === "ssn_us" || rule.id === "credit_card_pan") continue;
      for (const n of [2, 3, 4]) {
        const out = redactText(sample.get(rule.id)!.repeat(n)).text;
        expect({ id: rule.id, n, rest: out.replace(/\[REDACTED:[a-z_]+\]/g, "") }).toEqual({ id: rule.id, n, rest: "" });
      }
    }
  });

  it("never changes the caller's payload in place", () => {
    const deep = { state: { a: [{ k: "AKIA" + "ABCDEFGHIJKLMNOP" }] } };
    const out = redactPayload("checkpoint", deep) as { state: { a: Array<{ k: string }> } };
    expect(out.state.a[0]!.k).toBe("[REDACTED:aws_access_key]");
    expect(deep.state.a[0]!.k).toBe("AKIA" + "ABCDEFGHIJKLMNOP");
  });

  it("keeps a field named __proto__ when another field changes", () => {
    const key = ["gh", "p_"].join("") + "a".repeat(36);
    const payload = JSON.parse(`{"__proto__":{"x":1},"note":"${key}"}`) as Record<string, unknown>;
    const out = redactPayload("tool_call", payload);
    expect(Object.keys(out)).toEqual(["__proto__", "note"]);
    expect(JSON.stringify(out)).toBe('{"__proto__":{"x":1},"note":"[REDACTED:github_personal_token]"}');
  });

  it("returns a clean payload as it is", () => {
    const clean = { tool_name: "fetch", arguments: { url: "https://example.com" }, n: 4 };
    expect(redactPayload("tool_call", clean)).toBe(clean);
  });

  it("removes secrets before cutting text", () => {
    const key = "sk-" + "ant-" + "api03-" + "A".repeat(40);
    const text = "x".repeat(10) + " " + key + " " + "y".repeat(100);
    for (const cut of [truncateClean(text, 30), cutClean(text, 30)]) {
      expect(cut).not.toContain("AAAA");
      expect(cut).not.toContain("sk-ant");
      expect(cut.length).toBeLessThanOrEqual(30);
    }
    expect(truncateClean(text, 30).endsWith("...")).toBe(true);
    expect(truncateClean("short", 30)).toBe("short");
  });

  it("fingerprints and signs the redacted payload", async () => {
    const e = {
      event_id: "e1", execution_id: "x1", event_type: "llm_call", sequence: 1,
      timestamp: "2026-11-30T12:00:00.000Z",
      payload: { user_message: "my key is " + "sk_" + "live_" + "abcdefghijklmnopqrstuvwx" },
    } as unknown as Event;
    const signed: string[] = [];
    const chainer = new ReportChainer(async (fp: Uint8Array) => {
      signed.push(Buffer.from(fp).toString("hex"));
      return { keyId: "k1", signature: new Uint8Array(64) };
    });
    await chainer.chain(e);
    expect(e.payload).toEqual({ user_message: "my key is [REDACTED:stripe_live_secret_key]" });
    const want = reportFingerprint({
      eventId: "e1", executionId: "x1", eventType: "llm_call", sequence: 1,
      timestamp: e.timestamp, durationMs: e.duration_ms, payload: payloadBytes(e.payload), chainPrev: e.chain_prev!,
    });
    expect(signed).toEqual([want]);
  });
});
