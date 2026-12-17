/**
 * The OpenAI and Cohere integrations after their split into three files
 * on 17 December 2026 (the same split as the Python SDK). Tests the
 * shared helpers directly, and that the original modules still export
 * every patcher and type they exported before.
 */

import { describe, expect, it } from "vitest";

import * as openaiIntegration from "./openai_integration.js";
import * as openaiNonChat from "./openai_non_chat.js";
import {
  buildFailureEvent,
  extractChatResponseFields,
  extractFirstSystemMessage as openaiFirstSystem,
  extractLastUserMessage as openaiLastUser,
  extractResponsesFields,
  extractResponsesInput,
  truncate as openaiTruncate,
  MAX_EXC_MSG,
} from "./openai_helpers.js";
import * as cohereIntegration from "./cohere_integration.js";
import * as cohereNonChat from "./cohere_non_chat.js";
import {
  extractFirstSystemMessage as cohereFirstSystem,
  extractLastUserMessage as cohereLastUser,
  failureEvent,
  successEvent,
  truncate as cohereTruncate,
} from "./cohere_helpers.js";

describe("the original modules still export what they exported before", () => {
  it("OpenAI patchers are the same functions", () => {
    for (const name of ["patchEmbeddings", "patchImages", "patchAudioTranscriptions", "patchAudioTranslations", "patchAudioSpeech"] as const) {
      expect(openaiIntegration[name]).toBe(openaiNonChat[name]);
    }
  });
  it("Cohere patchers are the same functions", () => {
    for (const name of ["patchEmbedV1", "patchEmbedV2", "patchRerankV1", "patchRerankV2"] as const) {
      expect(cohereIntegration[name]).toBe(cohereNonChat[name]);
    }
  });
});

describe("OpenAI helpers", () => {
  it("buildFailureEvent carries the canonical failure fields", () => {
    const ev = buildFailureEvent({
      eventId: "evt-1", executionId: "exec-1", sequence: 2, durationMs: 9,
      model: "gpt-4o", systemText: "sys", userMessage: "hi", err: new TypeError("x".repeat(900)),
      surface: "image",
    });
    expect(ev.event_id).toBe("evt-1");
    expect(ev.payload.provider).toBe("openai");
    expect(ev.payload.surface).toBe("image");
    expect(ev.payload.status).toBe("failed");
    expect(ev.payload.exception_type).toBe("TypeError");
    expect(String(ev.payload.exception_message).length).toBeLessThanOrEqual(MAX_EXC_MSG + 3);
  });

  it("reads system and user messages", () => {
    const msgs = [{ role: "system", content: "be kind" }, { role: "user", content: "one" }, { role: "user", content: [{ type: "text", text: "two" }] }];
    expect(openaiFirstSystem(msgs)).toBe("be kind");
    expect(openaiLastUser(msgs)).toBe("two");
  });

  it("extractResponsesInput handles each input shape", () => {
    expect(extractResponsesInput("just ask")).toEqual({ userMessage: "just ask", systemFromInput: "" });
    expect(extractResponsesInput([{ role: "system", content: "s" }, { role: "user", content: "u" }])).toEqual({ userMessage: "u", systemFromInput: "s" });
    expect(extractResponsesInput(undefined)).toEqual({ userMessage: "", systemFromInput: "" });
  });

  it("extractChatResponseFields translates token names", () => {
    expect(extractChatResponseFields({ choices: [{ message: { content: "hello" } }], usage: { prompt_tokens: 5, completion_tokens: 2 } }))
      .toEqual({ responseText: "hello", inputTokens: 5, outputTokens: 2 });
    expect(extractChatResponseFields({})).toEqual({ responseText: "", inputTokens: 0, outputTokens: 0 });
  });

  it("extractResponsesFields prefers output_text, then joins output blocks", () => {
    expect(extractResponsesFields({ output_text: "direct", usage: { input_tokens: 8, output_tokens: 1 } }))
      .toEqual({ responseText: "direct", inputTokens: 8, outputTokens: 1 });
    expect(extractResponsesFields({ output: [{ content: [{ text: "a" }, { text: "b" }] }] }).responseText).toBe("a\nb");
  });

  it("truncate leaves short text alone and shortens long text", () => {
    expect(openaiTruncate("short", 10)).toBe("short");
    expect(openaiTruncate("x".repeat(50), 10).length).toBeLessThan(50);
  });
});

describe("Cohere helpers", () => {
  const common = { eventId: "evt-2", executionId: "exec-2", sequence: 1, durationMs: 3, model: "command-r", systemText: "", userMessage: "hi" };

  it("successEvent carries the canonical fields", () => {
    const ev = successEvent({ ...common, responseText: "hello", inputTokens: 4, outputTokens: 1 });
    expect(ev.payload.provider).toBe("cohere");
    expect(ev.payload.status).toBe("ok");
    expect([ev.payload.response_text, ev.payload.input_tokens, ev.payload.output_tokens]).toEqual(["hello", 4, 1]);
  });

  it("failureEvent carries the canonical failure fields", () => {
    const ev = failureEvent({ ...common, err: new RangeError("bad") });
    expect(ev.payload.status).toBe("failed");
    expect(ev.payload.exception_type).toBe("RangeError");
  });

  it("reads system and user messages and truncates", () => {
    const msgs = [{ role: "system", content: "s" }, { role: "user", content: "u" }];
    expect(cohereFirstSystem(msgs)).toBe("s");
    expect(cohereLastUser(msgs)).toBe("u");
    expect(cohereTruncate("x".repeat(50), 10).length).toBeLessThan(50);
  });
});
