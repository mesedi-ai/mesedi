/**
 * Shared pieces of the Cohere integration: the provider name, size
 * budgets and patched-class registry, the success and failure event
 * builders, and the request readers.
 *
 * Moved out of cohere_integration.ts on 17 December 2026 so the Python
 * and TypeScript SDKs keep the same layout (the Python SDK has the same
 * shared pieces in mesedi/cohere_helpers.py).
 */

import { truncateClean } from "./redact.js";
import { classifyCohereException, extractHttpStatus, extractRetryAfter } from "./errors.js";
import { Event, EventType, utcNowRfc3339 } from "./events.js";

export const MAX_SYSTEM = 1000;
export const MAX_USER_MSG = 1000;
export const MAX_RESPONSE = 1000;
export const MAX_EXC_MSG = 500;

export const PROVIDER = "cohere";

export const _patched = new WeakSet<object>();

export interface ChatMessage {
  role?: string;
  content?: string | Array<{ type?: string; text?: string }>;
}

export interface EventArgsCommon {
  eventId: string;
  executionId: string;
  sequence: number;
  durationMs: number;
  model: string;
  systemText: string;
  userMessage: string;
}

export interface SuccessEventArgs extends EventArgsCommon {
  responseText: string;
  inputTokens: number;
  outputTokens: number;
  surface?: string;
}

export function successEvent(args: SuccessEventArgs): Event {
  return {
    event_id: args.eventId,
    execution_id: args.executionId,
    event_type: EventType.LLM_CALL,
    sequence: args.sequence,
    timestamp: utcNowRfc3339(),
    duration_ms: args.durationMs,
    payload: {
      provider: PROVIDER,
      surface: args.surface ?? "chat",
      model: args.model,
      system_prompt: truncate(args.systemText, MAX_SYSTEM),
      user_message: truncate(args.userMessage, MAX_USER_MSG),
      response_text: truncate(args.responseText, MAX_RESPONSE),
      status: "ok",
      input_tokens: args.inputTokens,
      output_tokens: args.outputTokens,
    },
  };
}

export interface FailureEventArgs extends EventArgsCommon {
  err: unknown;
  surface?: string;
}

export function failureEvent(args: FailureEventArgs): Event {
  const payload: Record<string, unknown> = {
    provider: PROVIDER,
    surface: args.surface ?? "chat",
    model: args.model,
    system_prompt: truncate(args.systemText, MAX_SYSTEM),
    user_message: truncate(args.userMessage, MAX_USER_MSG),
    status: "failed",
    error_class: classifyCohereException(args.err),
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
  if (httpStatus !== undefined) payload.http_status = httpStatus;
  const retryAfter = extractRetryAfter(args.err);
  if (retryAfter !== undefined) payload.retry_after_seconds = retryAfter;
  return {
    event_id: args.eventId,
    execution_id: args.executionId,
    event_type: EventType.LLM_CALL,
    sequence: args.sequence,
    timestamp: utcNowRfc3339(),
    duration_ms: args.durationMs,
    payload,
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

function contentToString(content: ChatMessage["content"]): string {
  if (typeof content === "string") return content;
  if (Array.isArray(content)) {
    const parts: string[] = [];
    for (const b of content) {
      if (b?.type === "text" && typeof b.text === "string") parts.push(b.text);
    }
    return parts.join("\n");
  }
  return "";
}

export function truncate(s: string, max: number): string {
  if (s.length <= max) return s;
  return truncateClean(s, max);
}
