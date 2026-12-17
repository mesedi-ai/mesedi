/**
 * OpenAI SDK monkey-patch: auto-emit llm_call events for every
 * chat.completions.create() and responses.create() call inside a
 * wrap()'d execution.
 *
 * Mirrors instrumentAnthropic shape (same fail-open semantics, same
 * canonical error vocabulary, same idempotency guarantee), with
 * OpenAI-shape adjustments:
 *
 *   - System prompt lives inside `messages` (role: "system"), not
 *     a separate `system=` parameter like Anthropic.
 *   - Response text is `choices[0].message.content` for chat
 *     completions, OR `output_text` for the Responses API.
 *   - Token names: `prompt_tokens` / `completion_tokens` for chat,
 *     `input_tokens` / `output_tokens` for Responses: both
 *     normalized to the canonical input_tokens/output_tokens on
 *     payload.
 *
 * Patches two surfaces:
 *   - openai.OpenAI.Chat.Completions.prototype.create
 *   - openai.OpenAI.Responses.prototype.create (openai>=4.50)
 *
 * Out of scope for v1 (filed as follow-ups):
 *   - AsyncOpenAI patching gap shared with instrumentAnthropic
 *   - Streaming responses
 *   - Embeddings / image generation / audio endpoints
 *
 * Dependency injection: instrumentOpenAI accepts optional
 * completionsClass + responsesClass arguments so this code path
 * is testable without installing the actual openai package.
 */

import { getClient } from "./client.js";
import { currentExecutionContext, newEventId } from "./context.js";
import {
  classifyOpenAIException,
  extractHttpStatus,
  extractRetryAfter,
} from "./errors.js";
import { EventType, utcNowRfc3339 } from "./events.js";
import { _maybeEmitThrottlingEvent } from "./observe.js";
import {
  ChatMessage,
  ChatCompletionResponse,
  CreateFn,
  MAX_RESPONSE,
  MAX_SYSTEM,
  MAX_USER_MSG,
  PROVIDER,
  ResponsesCreateArgs,
  ResponsesResponse,
  _patched,
  buildFailureEvent,
  extractChatResponseFields,
  extractFirstSystemMessage,
  extractLastUserMessage,
  extractResponsesFields,
  extractResponsesInput,
  truncate,
} from "./openai_helpers.js";
import {
  EndpointClassLike,
  patchAudioSpeech,
  patchAudioTranscriptions,
  patchAudioTranslations,
  patchEmbeddings,
  patchImages,
} from "./openai_non_chat.js";

// Moved to openai_non_chat.ts on 17 December 2026; still exported here.
export {
  patchAudioSpeech,
  patchAudioTranscriptions,
  patchAudioTranslations,
  patchEmbeddings,
  patchImages,
};


export interface CompletionsClassLike {
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  prototype: { create: (...args: any[]) => Promise<any> };
}
export interface ResponsesClassLike {
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  prototype: { create: (...args: any[]) => Promise<any> };
}

interface ChatCompletionArgs {
  model?: string;
  messages?: ChatMessage[];
}


/**
 * Patch the OpenAI SDK's chat.completions.create and
 * responses.create to emit llm_call events. Returns true if at
 * least one surface was patched (or already patched on a prior
 * call). Returns false if neither could be located AND the openai
 * package isn't installed.
 */
export async function instrumentOpenAI(
  completionsClass?: CompletionsClassLike,
  responsesClass?: ResponsesClassLike,
  opts?: {
    embeddingsClass?: EndpointClassLike;
    imagesClass?: EndpointClassLike;
    audioTranscriptionsClass?: EndpointClassLike;
    audioTranslationsClass?: EndpointClassLike;
    audioSpeechClass?: EndpointClassLike;
  },
): Promise<boolean> {
  let patchedAny = false;

  let completions = completionsClass;
  let responses = responsesClass;
  let embeddings = opts?.embeddingsClass;
  let images = opts?.imagesClass;
  let audioTranscriptions = opts?.audioTranscriptionsClass;
  let audioTranslations = opts?.audioTranslationsClass;
  let audioSpeech = opts?.audioSpeechClass;

  // Auto-locate any class the caller didn't inject. Single dynamic
  // import so non-chat surfaces share the same fail-open
  // posture as chat, package absent = no-op, no crash.
  if (
    !completions ||
    !responses ||
    !embeddings ||
    !images ||
    !audioTranscriptions ||
    !audioTranslations ||
    !audioSpeech
  ) {
    try {
      // eslint-disable-next-line @typescript-eslint/ban-ts-comment
      // @ts-ignore, package may not be installed; this is by design.
      const mod = (await import("openai")) as unknown as {
        OpenAI?: {
          Chat?: { Completions?: CompletionsClassLike };
          Responses?: ResponsesClassLike;
          Embeddings?: EndpointClassLike;
          Images?: EndpointClassLike;
          Audio?: {
            Transcriptions?: EndpointClassLike;
            Translations?: EndpointClassLike;
            Speech?: EndpointClassLike;
          };
        };
      };
      const openai = mod?.OpenAI;
      if (!completions) completions = openai?.Chat?.Completions;
      if (!responses) responses = openai?.Responses;
      if (!embeddings) embeddings = openai?.Embeddings;
      if (!images) images = openai?.Images;
      if (!audioTranscriptions) audioTranscriptions = openai?.Audio?.Transcriptions;
      if (!audioTranslations) audioTranslations = openai?.Audio?.Translations;
      if (!audioSpeech) audioSpeech = openai?.Audio?.Speech;
    } catch {
      console.warn(
        "mesedi: openai package not installed; instrumentOpenAI() is a no-op. " +
          "Install with `npm install openai` to enable, or pass class arguments explicitly.",
      );
      return false;
    }
  }

  if (completions) {
    patchChatCompletions(completions);
    patchedAny = true;
  }
  if (responses) {
    patchResponses(responses);
    patchedAny = true;
  }
  if (embeddings) {
    patchEmbeddings(embeddings);
    patchedAny = true;
  }
  if (images) {
    patchImages(images);
    patchedAny = true;
  }
  if (audioTranscriptions) {
    patchAudioTranscriptions(audioTranscriptions);
    patchedAny = true;
  }
  if (audioTranslations) {
    patchAudioTranslations(audioTranslations);
    patchedAny = true;
  }
  if (audioSpeech) {
    patchAudioSpeech(audioSpeech);
    patchedAny = true;
  }
  return patchedAny;
}

function patchChatCompletions(cls: CompletionsClassLike): void {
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

    const firstArg = (args[0] ?? {}) as ChatCompletionArgs;
    const model = firstArg.model ?? "unknown";
    const messages = Array.isArray(firstArg.messages) ? firstArg.messages : [];
    const systemText = extractFirstSystemMessage(messages);
    const userMessage = extractLastUserMessage(messages);

    const start = performance.now();
    try {
      const response = (await originalCreate.apply(this, args)) as ChatCompletionResponse;
      const durationMs = Math.round(performance.now() - start);
      const { responseText, inputTokens, outputTokens } =
        extractChatResponseFields(response);
      if (ctx.budgetTracker) {
        ctx.budgetTracker.addTokens(inputTokens, outputTokens);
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
          surface: "chat",
          model,
          system_prompt: truncate(systemText, MAX_SYSTEM),
          user_message: truncate(userMessage, MAX_USER_MSG),
          response_text: truncate(responseText, MAX_RESPONSE),
          status: "ok",
          input_tokens: inputTokens,
          output_tokens: outputTokens,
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
          systemText,
          userMessage,
          err,
        }),
      );
      //  auto-emit infrastructure_event on throttling-class
      // exceptions so infrastructure_throttled isn't silently inactive.
      _maybeEmitThrottlingEvent({
        provider: PROVIDER,
        errorClass: classifyOpenAIException(err),
        httpStatus: extractHttpStatus(err),
        retryAfterSeconds: extractRetryAfter(err),
        endpoint: "/v1/chat/completions",
      });
      throw err;
    }
  } as CreateFn;

  _patched.add(cls);
}

function patchResponses(cls: ResponsesClassLike): void {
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

    const firstArg = (args[0] ?? {}) as ResponsesCreateArgs;
    const model = firstArg.model ?? "unknown";
    const instructions = firstArg.instructions ?? "";
    const { userMessage, systemFromInput } = extractResponsesInput(firstArg.input);
    // `instructions` is the canonical system slot; if both are
    // present it wins over a role:system inside the input.
    const systemText = instructions || systemFromInput;

    const start = performance.now();
    try {
      const response = (await originalCreate.apply(this, args)) as ResponsesResponse;
      const durationMs = Math.round(performance.now() - start);
      const { responseText, inputTokens, outputTokens } =
        extractResponsesFields(response);
      if (ctx.budgetTracker) {
        ctx.budgetTracker.addTokens(inputTokens, outputTokens);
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
          surface: "chat",
          model,
          system_prompt: truncate(systemText, MAX_SYSTEM),
          user_message: truncate(userMessage, MAX_USER_MSG),
          response_text: truncate(responseText, MAX_RESPONSE),
          status: "ok",
          input_tokens: inputTokens,
          output_tokens: outputTokens,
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
          systemText,
          userMessage,
          err,
        }),
      );
      //  auto-emit infrastructure_event on throttling-class
      // exceptions; same rationale as the chat completions path.
      _maybeEmitThrottlingEvent({
        provider: PROVIDER,
        errorClass: classifyOpenAIException(err),
        httpStatus: extractHttpStatus(err),
        retryAfterSeconds: extractRetryAfter(err),
        endpoint: "/v1/responses",
      });
      throw err;
    }
  } as CreateFn;

  _patched.add(cls);
}
