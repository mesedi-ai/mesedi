/**
 * Shared pieces of the OpenAI integration: the provider name, size
 * budgets and patched-class registry, the failure-event builder, and the
 * request and response readers.
 *
 * Moved out of openai_integration.ts on 17 December 2026 so the Python
 * and TypeScript SDKs keep the same layout (the Python SDK has the same
 * pieces in mesedi/openai_helpers.py).
 */

import { truncateClean } from "./redact.js";
import { classifyOpenAIException, extractHttpStatus, extractRetryAfter } from "./errors.js";
import { Event, EventType, utcNowRfc3339 } from "./events.js";

export const MAX_SYSTEM = 1000;
export const MAX_USER_MSG = 1000;
export const MAX_RESPONSE = 1000;
export const MAX_EXC_MSG = 500;

/** Stable lowercase provider identifier. Backend detectors cluster
 * cross-tenant signals on (provider, error_class), so this string
 * must NOT change between SDK versions without a coordinated
 * backend change. */
export const PROVIDER = "openai";

export const _patched = new WeakSet<object>();

export type CreateFn = (this: unknown, ...args: unknown[]) => Promise<unknown>;

export interface ChatMessage {
  role?: string;
  content?: string | Array<{ type?: string; text?: string }>;
}
export interface ChatCompletionResponse {
  choices?: Array<{ message?: { content?: string } }>;
  usage?: { prompt_tokens?: number; completion_tokens?: number };
}
export interface ResponsesCreateArgs {
  model?: string;
  instructions?: string;
  input?: string | ChatMessage[];
}
export interface ResponsesResponse {
  output_text?: string;
  output?: Array<{ content?: Array<{ text?: string }> }>;
  usage?: { input_tokens?: number; output_tokens?: number };
}

export interface FailureEventArgs {
  eventId: string;
  executionId: string;
  sequence: number;
  durationMs: number;
  model: string;
  systemText: string;
  userMessage: string;
  err: unknown;
  surface?: string;
}

export function buildFailureEvent(args: FailureEventArgs): Event {
  const failurePayload: Record<string, unknown> = {
    provider: PROVIDER,
    surface: args.surface ?? "chat",
    model: args.model,
    system_prompt: truncate(args.systemText, MAX_SYSTEM),
    user_message: truncate(args.userMessage, MAX_USER_MSG),
    status: "failed",
    error_class: classifyOpenAIException(args.err),
    exception_type:
      args.err instanceof Error && args.err.constructor.name
        ? args.err.constructor.name
        : typeof args.err,
    exception_message: truncate(
      args.err instanceof Error ? args.err.message : String(args.err),
      MAX_EXC_MSG,
    ),
  };
  const httpStatus = extractHttpStatus(args.err);
  if (httpStatus !== undefined) failurePayload.http_status = httpStatus;
  const retryAfter = extractRetryAfter(args.err);
  if (retryAfter !== undefined) failurePayload.retry_after_seconds = retryAfter;
  return {
    event_id: args.eventId,
    execution_id: args.executionId,
    event_type: EventType.LLM_CALL,
    sequence: args.sequence,
    timestamp: utcNowRfc3339(),
    duration_ms: args.durationMs,
    payload: failurePayload,
  };
}

export function extractFirstSystemMessage(messages: ChatMessage[]): string {
  for (const m of messages) {
    if (m?.role !== "system") continue;
    return contentToString(m.content);
  }
  return "";
}

export function extractLastUserMessage(messages: ChatMessage[]): string {
  for (let i = messages.length - 1; i >= 0; i--) {
    const m = messages[i];
    if (!m || m.role !== "user") continue;
    return contentToString(m.content);
  }
  return "";
}

export function extractResponsesInput(input: ResponsesCreateArgs["input"]): {
  userMessage: string;
  systemFromInput: string;
} {
  if (typeof input === "string") {
    return { userMessage: input, systemFromInput: "" };
  }
  if (Array.isArray(input)) {
    return {
      userMessage: extractLastUserMessage(input),
      systemFromInput: extractFirstSystemMessage(input),
    };
  }
  return { userMessage: "", systemFromInput: "" };
}

function contentToString(content: ChatMessage["content"]): string {
  if (typeof content === "string") return content;
  if (Array.isArray(content)) {
    const parts: string[] = [];
    for (const block of content) {
      if (block && block.type === "text" && typeof block.text === "string") {
        parts.push(block.text);
      }
    }
    return parts.join("\n");
  }
  return "";
}

export function extractChatResponseFields(response: ChatCompletionResponse): {
  responseText: string;
  inputTokens: number;
  outputTokens: number;
} {
  let responseText = "";
  let inputTokens = 0;
  let outputTokens = 0;
  try {
    const text = response?.choices?.[0]?.message?.content;
    if (typeof text === "string") responseText = text;
  } catch {
    /* best-effort; leave empty */
  }
  try {
    if (response?.usage) {
      inputTokens = Number(response.usage.prompt_tokens ?? 0) || 0;
      outputTokens = Number(response.usage.completion_tokens ?? 0) || 0;
    }
  } catch {
    /* best-effort; leave zero */
  }
  return { responseText, inputTokens, outputTokens };
}

export function extractResponsesFields(response: ResponsesResponse): {
  responseText: string;
  inputTokens: number;
  outputTokens: number;
} {
  let responseText = "";
  let inputTokens = 0;
  let outputTokens = 0;
  try {
    if (typeof response?.output_text === "string") {
      responseText = response.output_text;
    } else if (Array.isArray(response?.output)) {
      const parts: string[] = [];
      for (const block of response.output) {
        for (const cb of block?.content ?? []) {
          if (typeof cb?.text === "string") parts.push(cb.text);
        }
      }
      responseText = parts.join("\n");
    }
  } catch {
    /* best-effort */
  }
  try {
    if (response?.usage) {
      inputTokens = Number(response.usage.input_tokens ?? 0) || 0;
      outputTokens = Number(response.usage.output_tokens ?? 0) || 0;
    }
  } catch {
    /* best-effort */
  }
  return { responseText, inputTokens, outputTokens };
}

export function truncate(s: string, max: number): string {
  if (s.length <= max) return s;
  return truncateClean(s, max);
}
