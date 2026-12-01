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
import { REDACTION_FIELDS, REDACTION_RULES, redactPayload, redactText } from "./redact.js";

const spec = JSON.parse(
  readFileSync(new URL("../../spec/dlp_redaction_test_vectors.json", import.meta.url), "utf8"),
) as {
  rules: Array<{ id: string; pattern: string; severity: string }>;
  fields: Record<string, string[]>;
  vectors: Array<{ name: string; text_parts: string[]; redacted_parts: string[]; rule_ids: string[] }>;
};

describe("shared redaction spec", () => {
  it("uses the backend's rules", () => {
    expect(REDACTION_RULES.map((r) => [...r])).toEqual(spec.rules.map((r) => [r.id, r.pattern, r.severity]));
  });

  it("scans the backend's fields", () => {
    expect(REDACTION_FIELDS).toEqual(spec.fields);
  });

  it("redacts every vector as the backend does", () => {
    for (const v of spec.vectors) {
      // Stored in pieces so no file holds a whole key-shaped string.
      const text = v.text_parts.join("");
      const want = v.redacted_parts.join("");
      expect({ name: v.name, ...redactText(text) }).toEqual({ name: v.name, text: want, ruleIds: v.rule_ids });
    }
  });

  it("replaces a structured field with its redacted text only when needed", () => {
    const clean = { tool_name: "fetch", arguments: { url: "https://example.com" } };
    expect(redactPayload("tool_call", clean)).toBe(clean);
    const dirty = { tool_name: "fetch", arguments: { n: 1, key: "AKIA" + "ABCDEFGHIJKLMNOP" } };
    const out = redactPayload("tool_call", dirty);
    expect(out.arguments).toBe('{"key":"[REDACTED:aws_access_key]","n":1}');
    expect(dirty.arguments.key).toBe("AKIA" + "ABCDEFGHIJKLMNOP");
  });

  it("leaves unscanned types and fields alone", () => {
    const p = { note: "AKIA" + "ABCDEFGHIJKLMNOP" };
    expect(redactPayload("tool_call", p)).toBe(p);
    expect(redactPayload("checkpoint", { user_message: "AKIA" + "ABCDEFGHIJKLMNOP" }).user_message).toBe("AKIA" + "ABCDEFGHIJKLMNOP");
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
