/**
 * Secrets are removed from every field the SDK writes (outside review
 * round 5, finding N13, 1 December 2026). Twin of
 * sdk-python/tests/test_secret_scope.py.
 *
 * The reviewer's case: a tool returning a GitHub token and an Anthropic
 * key was stored with return_value redacted and result_summary, the text
 * form the SDK writes beside it, holding both keys in clear.
 */

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import * as clientModule from "./client.js";
import { MesediClient } from "./client.js";
import * as contextModule from "./context.js";
import type { Event } from "./events.js";
import { REDACTION_RULES, redactPayload } from "./redact.js";
import { tool } from "./tool.js";

const GITHUB = "gh" + "p_" + "a".repeat(36);
const ANTHROPIC = "sk-" + "ant-" + "api03-" + "A".repeat(95);

function rulesMatching(text: string): string[] {
  return REDACTION_RULES.filter(([, pattern]) => new RegExp(pattern).test(text)).map(([id]) => id);
}

const events: Event[] = [];
const fakeCtx = { executionId: "exec-test", nextSequence: () => 1, checkBudget: () => {}, budgetTracker: null };

beforeEach(() => {
  events.length = 0;
  // eslint-disable-next-line @typescript-eslint/no-explicit-any -- a test double standing in for the client
  vi.spyOn(clientModule, "getClient").mockReturnValue({ submitEvent: (e: Event) => events.push(e) } as any);
  // eslint-disable-next-line @typescript-eslint/no-explicit-any -- a test double standing in for the run context
  vi.spyOn(contextModule, "currentExecutionContext").mockReturnValue(fakeCtx as any);
});

afterEach(() => {
  vi.restoreAllMocks();
});

describe("no secret in any field the SDK writes", () => {
  it("cleans the reviewer's tool answer in every field", async () => {
    const fetchConfig = tool({ name: "fetch_config" }, async () => ({ db: "ok", token: GITHUB, note: "anthropic key is " + ANTHROPIC }));
    await fetchConfig();
    const call = events[events.length - 1]!;
    // What the chain will sign and send: the same cleaning it applies.
    const sent = redactPayload(call.event_type, call.payload as Record<string, unknown>);
    expect(rulesMatching(JSON.stringify(sent))).toEqual([]);
    expect(String(sent["result_summary"])).toContain("[REDACTED:github_personal_token]");
  });

  it("keeps no piece of a secret the summary is cut through", async () => {
    const leaky = tool({ name: "leaky" }, async () => "x".repeat(470) + " " + ANTHROPIC);
    await leaky();
    const summary = String((events[events.length - 1]!.payload as Record<string, unknown>)["result_summary"]);
    expect(summary).not.toContain("AAAAAAAA");
    expect(summary).not.toContain("sk-ant");
  });

  it("cuts an oversized payload only after secrets are removed", async () => {
    const client = new MesediClient({
      apiKey: "mesedi_sk_scope_test", baseUrl: "http://127.0.0.1:9", flushIntervalMs: 60_000, maxPayloadBytes: 1024,
    });
    const e = {
      event_id: "e1", execution_id: "x1", event_type: "memory_operation", sequence: 1,
      timestamp: new Date().toISOString(),
      // Placed so the cap's cut, without cleaning first, would leave
      // "sk-ant-api03-" and nine letters: too short for the rule.
      payload: { value: "y".repeat(686) + " " + ANTHROPIC + " " + "z".repeat(2000) },
    } as unknown as Event;
    client.submitEvent(e);
    const text = JSON.stringify(e.payload);
    expect(text).not.toContain("AAAAAAAA");
    expect(text).not.toContain("sk-ant");
    await client.shutdown(100);
  });
});
