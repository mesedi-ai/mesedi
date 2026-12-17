/**
 * OpenAI embeddings, images and audio: the patchers for every OpenAI
 * call that is not a chat or responses call.
 *
 * Moved out of openai_integration.ts on 17 December 2026 so the Python
 * and TypeScript SDKs keep the same layout (the Python SDK has the same
 * pieces in mesedi/openai_non_chat.py). openai_integration.ts still
 * exports every patcher here.
 */

import { getClient } from "./client.js";
import { currentExecutionContext, newEventId } from "./context.js";
import { classifyOpenAIException, extractHttpStatus, extractRetryAfter } from "./errors.js";
import { EventType, utcNowRfc3339 } from "./events.js";
import { _maybeEmitThrottlingEvent } from "./observe.js";
import {
  CreateFn,
  MAX_USER_MSG,
  PROVIDER,
  _patched,
  buildFailureEvent,
  truncate,
} from "./openai_helpers.js";

// ── non-chat surfaces (TS twin) ────────────────────────────────

export interface EndpointClassLike {
  // eslint-disable-next-line @typescript-eslint/no-explicit-any -- the provider SDKs type create loosely
  prototype: { create: (...args: any[]) => Promise<any> }; // the provider SDKs type these methods loosely
}

/** Factory: build a patch function for any non-chat OpenAI surface
 * whose method signature is `create(args, options?)` returning a
 * Promise. Each call site supplies the surface tag, the
 * infrastructure_event endpoint string, request/response field
 * extractors, and a constant response-text sentinel (image / audio
 * responses are binary/URL blobs we don't store verbatim). */
function makeNonChatPatcher(opts: {
  surface: string;
  endpoint: string;
  extractUserMessage: (args: Record<string, unknown>) => string;
  extractInputTokens: (response: unknown) => number;
  responseText: string;
}): (cls: EndpointClassLike) => void {
  return function patch(cls: EndpointClassLike): void {
    if (_patched.has(cls)) return;
    const originalCreate = cls.prototype.create as CreateFn;

    cls.prototype.create = async function patchedCreate(
      this: unknown,
      ...args: unknown[]
    ): Promise<unknown> {
      const ctx = currentExecutionContext();
      if (!ctx) return originalCreate.apply(this, args);
      ctx.checkBudget();
      if (ctx.budgetTracker) ctx.budgetTracker.incrementSteps();

      const client = getClient();
      const sequence = ctx.nextSequence();
      const eventId = newEventId();

      const firstArg = (args[0] ?? {}) as Record<string, unknown>;
      const model = (firstArg.model as string) ?? "unknown";
      const userMessage = opts.extractUserMessage(firstArg);

      const start = performance.now();
      try {
        const response = await originalCreate.apply(this, args);
        const durationMs = Math.round(performance.now() - start);
        const inputTokens = opts.extractInputTokens(response);
        if (ctx.budgetTracker) {
          ctx.budgetTracker.addTokens(inputTokens, 0);
        }
        client.submitEvent({
          event_id: eventId,
          execution_id: ctx.executionId,
          event_type: EventType.LLM_CALL,
          sequence,
          timestamp: utcNowRfc3339(),
          duration_ms: durationMs,
          payload: {
            provider: PROVIDER,
            surface: opts.surface,
            model,
            user_message: truncate(userMessage, MAX_USER_MSG),
            response_text: opts.responseText,
            status: "ok",
            input_tokens: inputTokens,
            output_tokens: 0,
          },
        });
        return response;
      } catch (err) {
        const durationMs = Math.round(performance.now() - start);
        client.submitEvent(
          buildFailureEvent({
            eventId,
            executionId: ctx.executionId,
            sequence,
            durationMs,
            model,
            systemText: "",
            userMessage,
            err,
            surface: opts.surface,
          }),
        );
        _maybeEmitThrottlingEvent({
          provider: PROVIDER,
          errorClass: classifyOpenAIException(err),
          httpStatus: extractHttpStatus(err),
          retryAfterSeconds: extractRetryAfter(err),
          endpoint: opts.endpoint,
        });
        throw err;
      }
    } as CreateFn;

    _patched.add(cls);
  };
}

// Per-surface extractors.

function extractEmbeddingsInput(args: Record<string, unknown>): string {
  const input = args.input;
  if (typeof input === "string") return input;
  if (Array.isArray(input)) {
    if (input.length > 0 && typeof input[0] === "string") {
      return input.map((x) => String(x)).join("\n");
    }
    return `<${input.length} token-id input(s)>`;
  }
  return String(input ?? "");
}

function extractImagePrompt(args: Record<string, unknown>): string {
  const prompt = args.prompt;
  return typeof prompt === "string" ? prompt : String(prompt ?? "");
}

function extractAudioInputFile(args: Record<string, unknown>): string {
  const f = args.file;
  if (typeof f === "string") return `<audio input: ${f}>`;
  return "<audio input>";
}

function extractAudioSpeechInput(args: Record<string, unknown>): string {
  const input = args.input;
  return typeof input === "string" ? input : String(input ?? "");
}

function noTokens(_response: unknown): number {
  return 0;
}

function extractEmbeddingsTokens(response: unknown): number {
  try {
    const r = response as { usage?: { prompt_tokens?: number } };
    return Number(r?.usage?.prompt_tokens ?? 0) || 0;
  } catch {
    return 0;
  }
}

function extractAudioTokens(response: unknown): number {
  try {
    const r = response as { usage?: { input_tokens?: number } };
    return Number(r?.usage?.input_tokens ?? 0) || 0;
  } catch {
    return 0;
  }
}

export const patchEmbeddings = makeNonChatPatcher({
  surface: "embeddings",
  endpoint: "/v1/embeddings",
  extractUserMessage: extractEmbeddingsInput,
  extractInputTokens: extractEmbeddingsTokens,
  responseText: "<embedding vectors>",
});

export const patchImages = makeNonChatPatcher({
  surface: "image",
  endpoint: "/v1/images/generations",
  extractUserMessage: extractImagePrompt,
  extractInputTokens: noTokens,
  responseText: "<image output>",
});

export const patchAudioTranscriptions = makeNonChatPatcher({
  surface: "audio_stt",
  endpoint: "/v1/audio/transcriptions",
  extractUserMessage: extractAudioInputFile,
  extractInputTokens: extractAudioTokens,
  responseText: "<audio transcription>",
});

export const patchAudioTranslations = makeNonChatPatcher({
  surface: "audio_stt",
  endpoint: "/v1/audio/translations",
  extractUserMessage: extractAudioInputFile,
  extractInputTokens: extractAudioTokens,
  responseText: "<audio translation>",
});

export const patchAudioSpeech = makeNonChatPatcher({
  surface: "audio_tts",
  endpoint: "/v1/audio/speech",
  extractUserMessage: extractAudioSpeechInput,
  extractInputTokens: noTokens,
  responseText: "<audio output>",
});
