/**
 * Runs the shared redaction spec (spec/dlp_redaction_test_vectors.json). The
 * backend and the Python SDK run the same file. From 0.13.0 this SDK
 * removes secrets before it fingerprints and signs a report, so all
 * three must redact identically.
 */
import { readFileSync } from "node:fs";

import { describe, expect, it } from "vitest";

import { ReportChainer, payloadBytes, reportFingerprint } from "./chain.js";
import type { Event } from "./events.js";
import { REDACTION_RULES, cutClean, redactPayload, redactText, truncateClean } from "./redact.js";

const spec = JSON.parse(
  readFileSync(new URL("../../spec/dlp_redaction_test_vectors.json", import.meta.url), "utf8"),
) as {
  rules: Array<{ id: string; pattern: string; severity: string }>;
  vectors: Array<{ name: string; text_parts: string[]; redacted_parts: string[]; rule_ids: string[] }>;
  payload_vectors: Array<{
    name: string; event_type: string; payload_parts: string[]; redacted_parts: string[]; rule_ids: string[];
  }>;
};

describe("shared redaction spec", () => {
  it("uses the backend's rules", () => {
    expect(REDACTION_RULES.map((r) => [...r])).toEqual(spec.rules.map((r) => [r.id, r.pattern, r.severity]));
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

  it("never changes the caller's payload in place", () => {
    const deep = { state: { a: [{ k: "AKIA" + "ABCDEFGHIJKLMNOP" }] } };
    const out = redactPayload("checkpoint", deep) as { state: { a: Array<{ k: string }> } };
    expect(out.state.a[0]!.k).toBe("[REDACTED:aws_access_key]");
    expect(deep.state.a[0]!.k).toBe("AKIA" + "ABCDEFGHIJKLMNOP");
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
