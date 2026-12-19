/**
 * Direct-emission helpers for events that don't fit the HOF pattern.
 *
 * `wrap()` and `tool()` wrap functions; `checkpoint()` and
 * `validatorResult()` are markers inserted at points of interest
 * inside agent code, often inside the same function `wrap()` already
 * covers. For those, a plain function call is the right API:
 *
 *     checkpoint("after_retrieval", { documents: 5, used_cache: true });
 *
 *     if (!result) {
 *       validatorResult("non-empty-response", false, {
 *         message: "LLM returned empty content",
 *         severity: "error",
 *       });
 *     }
 *
 * Both helpers no-op silently when called outside an active wrap()
 * execution context, same fail-open pattern as `tool()`.
 */

import { cutClean } from "./redact.js";
import { getClient } from "./client.js";
import { currentExecutionContext, newEventId } from "./context.js";
import { Event, EventType, utcNowRfc3339 } from "./events.js";
import { cutAt } from "./text_cut.js";

const MAX_VALIDATOR_MSG = 500;
// Granular-signature wave: customer-supplied validator category gets
// concatenated into the failure_group signature backend-side as
// "<name>:<category>". 80 chars matches the backend's
// signaturePartMaxLen helper; longer values are truncated client-side.
const MAX_VALIDATOR_CATEGORY = 80;

/**
 * Emit a `checkpoint` event marking a notable point in execution.
 *
 * A checkpoint is a free-form marker: a name + arbitrary metadata.
 * Typical uses: "after_retrieval", "before_synthesis", "cache_hit".
 * Useful both for Phase 3+ detector hooks (drift, cost-velocity)
 * and for ad-hoc debugging, replay UI in a future phase will
 * render checkpoints as anchored markers on the execution timeline.
 *
 * Outside `wrap()`: silent no-op.
 */
export function checkpoint(
  name: string,
  metadata: Record<string, unknown> = {},
): void {
  const ctx = currentExecutionContext();
  if (!ctx) return;

  // Halt-safe boundary: checkpoint is the canonical place for users
  // to insert their own "ok to halt here" markers. Budget check runs
  // first so a halt fires before the event is emitted; the user's
  // checkpoint call effectively becomes a yield point for halt.
  ctx.checkBudget();
  if (ctx.budgetTracker) {
    ctx.budgetTracker.incrementSteps();
  }

  const client = getClient();
  const event: Event = {
    event_id: newEventId(),
    execution_id: ctx.executionId,
    event_type: EventType.CHECKPOINT,
    sequence: ctx.nextSequence(),
    timestamp: utcNowRfc3339(),
    payload: { name, metadata },
  };
  client.submitEvent(event);
}

/** "info" from 0.11.0. "error" and "critical" both alert as critical. */
export type ValidatorSeverity = "info" | "warning" | "error" | "critical";

const VALIDATOR_SEVERITIES: ReadonlySet<string> = new Set(["info", "warning", "error", "critical"]);
const warnedSeverities = new Set<string>();

export interface ValidatorResultOptions {
  message?: string;
  severity?: ValidatorSeverity;
  /**
   * Optional sub-classification of WHY the validator failed (e.g.
   * "schema_mismatch", "hallucination", "missing_required_field").
   * Granular-signature wave: when supplied, the backend concatenates
   * it into the failure_group signature as "<name>:<category>" so a
   * single `quality_check` validator failing for 50 different reasons
   * surfaces as 50 clusters instead of one impossibly-coarse cluster.
   * Truncated to 80 chars client-side + control characters stripped
   * backend-side. Backward-compat: omitting `category` (the default)
   * preserves the original "<name>"-only signature shape.
   */
  category?: string;
}

/**
 * Report a validator outcome as a `validator_result` event.
 *
 * Validators are checks the agent (or its framework) runs against
 * intermediate or final outputs: schema conformance, factuality,
 * relevance, safety. The result, pass or fail, becomes a discrete
 * event so Phase-3 detection can spot patterns like "validator X
 * has been failing 90% of the time on this model."
 *
 * Outside `wrap()`: silent no-op.
 */
export function validatorResult(
  name: string,
  passed: boolean,
  opts: ValidatorResultOptions = {},
): void {
  const ctx = currentExecutionContext();
  if (!ctx) return;

  let severity: string = opts.severity ?? "error";
  if (!VALIDATOR_SEVERITIES.has(severity)) {
    // Don't throw: the caller's agent must not fail because of an
    // SDK-side check. Until 2026-11-16 an unknown value became "error",
    // a critical alert, and "info" was not accepted at all though the
    // docs recommended it (the outside review of 2026-11-15). Now an unknown
    // value becomes "warning", the backend's own default, and says so once.
    if (!warnedSeverities.has(severity)) {
      warnedSeverities.add(severity);
      console.warn(
        `mesedi: validator severity ${JSON.stringify(severity)} is not one of info, warning, error, critical; recording it as warning.`,
      );
    }
    severity = "warning";
  }

  const payload: Record<string, unknown> = { name, passed, severity };
  if (opts.message) {
    payload["message"] = cutClean(opts.message, MAX_VALIDATOR_MSG);
  }
  if (opts.category) {
    // Truncate client-side so the wire payload stays bounded;
    // backend re-sanitizes (strips control chars + re-caps) as
    // defense-in-depth.
    payload["category"] = cutClean(opts.category, MAX_VALIDATOR_CATEGORY);
  }

  const client = getClient();
  const event: Event = {
    event_id: newEventId(),
    execution_id: ctx.executionId,
    event_type: EventType.VALIDATOR_RESULT,
    sequence: ctx.nextSequence(),
    timestamp: utcNowRfc3339(),
    payload,
  };
  client.submitEvent(event);
}

/**
 * Options for emitInfrastructureEvent. Mirrors the Go
 * InfrastructureEventPayload struct in
 * backend/attest/events/types.go field-for-field, omitting `reason`
 * which is the positional first arg of the emitter.
 */
export interface InfrastructureEventOptions {
  /** Short provider identifier ("anthropic", "openai", "google"...). */
  provider?: string;
  /** Provider URL path that triggered the event. */
  endpoint?: string;
  /** HTTP status returned (429, 503...). */
  statusCode?: number;
  /** Server-suggested backoff window in ms (from Retry-After). */
  retryAfterMs?: number;
  /** Calls / tokens still available, from x-ratelimit-remaining. */
  quotaRemaining?: number;
  /** Maximum on this quota, from x-ratelimit-limit. */
  quotaLimit?: number;
  /**
   * Stable string identifier for the quota dimension that breached
   * ("tokens_per_minute", "requests_per_second", etc.). Used as a
   * signature dimension by the backend's infrastructure_throttled
   * detector.
   */
  quotaDimension?: string;
  /** How long the caller actually waited before retrying. */
  backoffAppliedMs?: number;
  /**
   * When reason="circuit_breaker", one of "open" / "half_open" /
   * "closed". Empty defaults to "open" in the backend signature
   * assembly.
   */
  circuitState?: string;
}

/**
 * Reason codes recognized by ThrottlingSignature on the backend.
 * Other strings are accepted (they cluster as "<reason>:<provider>")
 * so SDKs can emit forward-compatible reasons before the detector
 * adds explicit support.
 */
export type InfrastructureReason =
  | "rate_limit"
  | "circuit_breaker"
  | "quota_exhausted"
  | (string & {});

/**
 * Canonical error_class values that signal per-tenant throttling: used
 * by the instrument_* modules to decide whether to auto-emit an
 * infrastructure_event alongside their failed llm_call event so the
 * infrastructure_throttled detector picks up the pattern. Deliberately
 * narrow: rate_limited and quota_exhausted are unambiguous throttling
 * signals. Anthropic's OverloadedError (HTTP 529) is NOT here because
 * the canonical error class set conflates it with service_unavailable
 * (which also catches network outages and 5xx). A future wave that
 * splits service_unavailable into separate classes can extend this
 * set; for now we err toward false-negatives over false-positives.
 */
const THROTTLING_ERROR_CLASSES = new Set<string>([
  "rate_limited",
  "quota_exhausted",
]);

const REASON_BY_ERROR_CLASS: Record<string, InfrastructureReason> = {
  rate_limited: "rate_limit",
  quota_exhausted: "quota_exhausted",
};

/**
 * If the canonical error_class is a throttling signal, emit an
 * infrastructure_event alongside the failed llm_call so the backend's
 * infrastructure_throttled detector picks up the per-tenant
 * backpressure pattern. No-op for non-throttling errors. Internal
 * helper used by the four instrument_* modules (anthropic, openai,
 * cohere, gemini) so the throttling-class filter and reason mapping
 * live in one place.
 */
export function _maybeEmitThrottlingEvent(args: {
  provider: string;
  errorClass: string;
  httpStatus?: number;
  retryAfterSeconds?: number;
  endpoint?: string;
  quotaDimension?: string;
}): void {
  if (!THROTTLING_ERROR_CLASSES.has(args.errorClass)) return;
  const reason = REASON_BY_ERROR_CLASS[args.errorClass] ?? args.errorClass;
  const retryAfterMs =
    args.retryAfterSeconds && args.retryAfterSeconds > 0
      ? Math.trunc(args.retryAfterSeconds * 1000)
      : 0;
  emitInfrastructureEvent(reason, {
    provider: args.provider,
    endpoint: args.endpoint,
    statusCode: args.httpStatus,
    retryAfterMs,
    quotaDimension: args.quotaDimension,
  });
}

/**
 * Emit an `infrastructure_event` for transport-plane backpressure.
 *
 * Used when the SDK or caller observes an HTTP 429, hits a provider
 * quota header, trips a local circuit breaker, or otherwise gets a
 * signal from the network plane that the agent's logic is fine but
 * the underlying infrastructure is pushing back. The Mesedi backend's
 * `infrastructure_throttled` detector consumes these events and
 * clusters them by (reason, provider, quota_dimension) so SRE teams
 * get a single page per affected provider instead of one page per
 * request.
 *
 * Typical caller pattern (Vercel AI SDK / OpenAI / Anthropic):
 *
 *     try {
 *       const res = await fetch(endpoint, { method: "POST", body });
 *       if (res.status === 429) {
 *         emitInfrastructureEvent("rate_limit", {
 *           provider: "anthropic",
 *           endpoint: "/v1/messages",
 *           statusCode: 429,
 *           retryAfterMs: Number(
 *             res.headers.get("retry-after-ms") ?? 0,
 *           ),
 *           quotaDimension: "tokens_per_minute",
 *           quotaRemaining: Number(
 *             res.headers.get("x-ratelimit-remaining") ?? 0,
 *           ),
 *         });
 *       }
 *     } catch (err) {
 *       // ...
 *     }
 *
 * Outside `wrap()`: silent no-op. Mirrors the fail-open pattern of
 * every other observe-layer primitive. The SDK does NOT retry on
 * its own; emitting this event is purely observational.
 */
export function emitInfrastructureEvent(
  reason: InfrastructureReason,
  opts: InfrastructureEventOptions = {},
): void {
  const ctx = currentExecutionContext();
  if (!ctx) return;

  const payload: Record<string, unknown> = { event_type: reason };
  if (opts.provider) payload["provider"] = opts.provider;
  if (opts.endpoint) payload["endpoint"] = opts.endpoint;
  if (opts.statusCode) payload["status_code"] = Math.trunc(opts.statusCode);
  if (opts.retryAfterMs) payload["retry_after_ms"] = Math.trunc(opts.retryAfterMs);
  if (opts.quotaRemaining)
    payload["quota_remaining"] = Math.trunc(opts.quotaRemaining);
  if (opts.quotaLimit) payload["quota_limit"] = Math.trunc(opts.quotaLimit);
  if (opts.quotaDimension) payload["quota_dimension"] = opts.quotaDimension;
  if (opts.backoffAppliedMs)
    payload["backoff_applied_ms"] = Math.trunc(opts.backoffAppliedMs);
  if (opts.circuitState) payload["circuit_state"] = opts.circuitState;

  const client = getClient();
  const event: Event = {
    event_id: newEventId(),
    execution_id: ctx.executionId,
    event_type: EventType.INFRASTRUCTURE_EVENT,
    sequence: ctx.nextSequence(),
    timestamp: utcNowRfc3339(),
    payload,
  };
  client.submitEvent(event);
}

// emitMcpCall moved to mcp.ts on 2026-09-10; re-exported so existing
// imports keep working.
export { emitMcpCall, type McpCallOptions } from "./mcp.js";

/** Options for emitEvalScore beyond the required core fields. */
export interface EvalScoreOptions {
  /** Optional cutoff value the evaluator used. */
  threshold?: number;
  /**
   * True for faithfulness / relevance / correctness; false for
   * inverse metrics like hallucination_rate. Default true.
   */
  higherIsBetter?: boolean;
  /** Optional explanation the evaluator returned. */
  reason?: string;
  /** Optional [0, 1] self-confidence the evaluator reports. */
  confidence?: number;
}

/**
 * Emit an `eval_score` event recording one external evaluator
 * verdict on an execution's output.
 *
 * Use this when you run Ragas, Promptfoo, Vectara HHEM, or a custom
 * judge against an execution's output and want Mesedi to track the
 * score over time. aggregates these into
 * grounding_failure clusters when scores trend below threshold.
 *
 * Outside `wrap()`: silent no-op.
 */
export function emitEvalScore(
  evaluatorId: string,
  metricType: string,
  score: number,
  passed: boolean,
  opts: EvalScoreOptions = {},
): void {
  const ctx = currentExecutionContext();
  if (!ctx) return;

  const payload: Record<string, unknown> = {
    evaluator_id: evaluatorId,
    metric_type: metricType,
    score,
    passed,
    higher_is_better: opts.higherIsBetter ?? true,
  };
  if (opts.threshold !== undefined) payload["threshold"] = opts.threshold;
  if (opts.reason) payload["reason"] = opts.reason;
  if (opts.confidence !== undefined) payload["confidence"] = opts.confidence;

  const client = getClient();
  const event: Event = {
    event_id: newEventId(),
    execution_id: ctx.executionId,
    event_type: EventType.EVAL_SCORE,
    sequence: ctx.nextSequence(),
    timestamp: utcNowRfc3339(),
    payload,
  };
  client.submitEvent(event);
}

/** Options for emitMemoryOperation. */
export interface MemoryOperationOptions {
  storeType?: string;
  storeName?: string;
  query?: string;
  documentCount?: number;
  tokenCount?: number;
  topScore?: number;
  latencyMs?: number;
  cacheHit?: boolean;
  error?: string;
  errorClass?: string;
}

/**
 * Emit a `memory_operation` event for one external memory store
 * read / write / search.
 */
export function emitMemoryOperation(
  operation: "read" | "write" | "search" | "delete" | (string & {}),
  opts: MemoryOperationOptions = {},
): void {
  const ctx = currentExecutionContext();
  if (!ctx) return;

  const payload: Record<string, unknown> = { operation };
  if (opts.storeType) payload["store_type"] = opts.storeType;
  if (opts.storeName) payload["store_name"] = opts.storeName;
  if (opts.query) payload["query"] = cutAt(opts.query, 1000);
  if (opts.documentCount) payload["document_count"] = Math.trunc(opts.documentCount);
  if (opts.tokenCount) payload["token_count"] = Math.trunc(opts.tokenCount);
  if (opts.topScore) payload["top_score"] = opts.topScore;
  if (opts.latencyMs) payload["latency_ms"] = Math.trunc(opts.latencyMs);
  if (opts.cacheHit) payload["cache_hit"] = true;
  if (opts.error) payload["error"] = opts.error;
  if (opts.errorClass) payload["error_class"] = opts.errorClass;

  const client = getClient();
  const event: Event = {
    event_id: newEventId(),
    execution_id: ctx.executionId,
    event_type: EventType.MEMORY_OPERATION,
    sequence: ctx.nextSequence(),
    timestamp: utcNowRfc3339(),
    duration_ms: opts.latencyMs,
    payload,
  };
  client.submitEvent(event);
}

/**
 * Options for {@link emitAgentHandoff}.
 *
 * . Use this at the moment one agent invokes another
 * (supervisor/worker, plan/execute, role-based router). The
 * downstream cascading_failure detector joins this event
 * back to the topology graph so that a handoff whose child
 * execution crashes within a short window can be surfaced as
 * one logical failure rather than two unrelated ones.
 *
 * Well-known handoffKind values:
 *
 *  - "delegate"  one-shot, expects a return value
 *  - "spawn"     fire-and-forget background sub-agent
 *  - "transfer"  control transferred (no return)
 *  - "consult"   short Q&A, return text only
 */
export interface AgentHandoffOptions {
  handoffKind?: "delegate" | "spawn" | "transfer" | "consult" | (string & {});
  taskSummary?: string;
  childExecutionId?: string;
  latencyMs?: number;
  error?: string;
  errorClass?: string;
}

/**
 * Object-form options for the new {@link emitAgentHandoff} overload
 * (). Use this when calling inside a `wrap()` whose
 * `agentName` option supplies the source agent: the `fromAgent`
 * field becomes optional and falls back to the wrapped execution's
 * agent name.
 */
export interface EmitAgentHandoffArgs extends AgentHandoffOptions {
  fromAgent?: string;
  toAgent: string;
}

/**
 * Emit an `agent_handoff` event marking that the current agent
 * delegated work to another agent.
 *
 * Two call shapes:
 *
 * Positional (original, fully backward-compatible):
 *
 *     emitAgentHandoff("planner", "reviewer", { handoffKind: "delegate" });
 *
 * Object-form (new, terser when `wrap({ agentName: "planner" }, ...)`
 * already declared the source agent):
 *
 *     emitAgentHandoff({ toAgent: "reviewer", handoffKind: "delegate" });
 *
 * Resolution of the source agent:
 *
 *   1. Explicit `fromAgent` argument wins if supplied (positional or
 *      in the object form).
 *   2. Otherwise, the `agentName` set on the active
 *      `wrap({ agentName: ... }, fn)` is used.
 *   3. If neither is supplied while inside `wrap()`, this function
 *      throws Error rather than silently emitting an `unknown` source
 *      agent: polluting the topology graph would degrade
 *      cascading_failure / coordination_deadlock clustering at scale.
 *
 * Outside `wrap()` / `runInExecutionContext`: no-op (matches the
 * existing fail-open contract).
 */
export function emitAgentHandoff(args: EmitAgentHandoffArgs): void;
export function emitAgentHandoff(
  fromAgent: string,
  toAgent: string,
  opts?: AgentHandoffOptions,
): void;
export function emitAgentHandoff(
  fromAgentOrArgs: string | EmitAgentHandoffArgs,
  maybeToAgent?: string,
  maybeOpts: AgentHandoffOptions = {},
): void {
  // Normalize the two call shapes into (fromAgentRaw, toAgent, opts).
  let fromAgentRaw: string | undefined;
  let toAgent: string;
  let opts: AgentHandoffOptions;
  if (typeof fromAgentOrArgs === "string") {
    fromAgentRaw = fromAgentOrArgs;
    toAgent = maybeToAgent ?? "";
    opts = maybeOpts;
  } else {
    const { fromAgent, toAgent: ta, ...rest } = fromAgentOrArgs;
    fromAgentRaw = fromAgent;
    toAgent = ta;
    opts = rest;
  }

  const ctx = currentExecutionContext();
  if (!ctx) return;

  // Resolve the effective source agent. Explicit wins; otherwise the
  // wrap()'s agentName fallback. Missing both inside wrap() is a
  // caller-side logic bug we surface loudly so the customer fixes it
  // in dev rather than polluting the topology graph in prod.
  const effectiveFrom = fromAgentRaw ?? ctx.agentName;
  if (!effectiveFrom) {
    throw new Error(
      "emitAgentHandoff: no source agent identity available. " +
        "Either pass fromAgent explicitly, or call " +
        "wrap({ agentName: '...' }, fn).",
    );
  }
  if (!toAgent) {
    throw new Error(
      "emitAgentHandoff: toAgent is required (cannot be empty).",
    );
  }

  const payload: Record<string, unknown> = {
    from_agent: effectiveFrom,
    to_agent: toAgent,
  };
  if (opts.handoffKind) payload["handoff_kind"] = opts.handoffKind;
  if (opts.taskSummary) payload["task_summary"] = cutAt(opts.taskSummary, 1000);
  if (opts.childExecutionId) payload["child_execution_id"] = opts.childExecutionId;
  if (opts.latencyMs) payload["latency_ms"] = Math.trunc(opts.latencyMs);
  if (opts.error) payload["error"] = opts.error;
  if (opts.errorClass) payload["error_class"] = opts.errorClass;

  const client = getClient();
  const event: Event = {
    event_id: newEventId(),
    execution_id: ctx.executionId,
    event_type: EventType.AGENT_HANDOFF,
    sequence: ctx.nextSequence(),
    timestamp: utcNowRfc3339(),
    duration_ms: opts.latencyMs,
    payload,
  };
  client.submitEvent(event);
}

/**
 * Synchronously transition the current execution to
 * `awaiting_human` ().
 *
 * Call this from inside a `wrap()`-ed function at the moment the
 * agent reaches a decision that requires a human in the loop. The
 * backend records the pause timestamp, increments pause_count, and
 * starts the HITL clock. A subsequent {@link resumeForAgent} call
 * adds the elapsed time to total_paused_ms so a long HITL wait
 * does not falsely trip the agent's time budget.
 *
 * The host application is responsible for actually blocking the
 * agent until the human responds (typically the wrap()-ed function
 * body itself awaits a queue / websocket / database row). This
 * helper only updates Mesedi's lifecycle state; it does not block.
 *
 * Outside `wrap()`: no-op.
 *
 * Important: this is a SYNCHRONOUS PATCH (await) rather than the
 * asynchronous shipper path that events take. The pause / resume
 * transitions must be committed before the host application
 * suspends the agent, so async-only delivery would race against
 * the human responding.
 */
export async function pauseForHuman(): Promise<void> {
  const ctx = currentExecutionContext();
  if (!ctx) return;
  const client = getClient();
  // Drain pending shipper traffic first so the POST /executions
  // that opened this wrap() has landed on the backend. Without
  // this, the synchronous PATCH races the async POST and
  // returns 404 when pause is called immediately after the
  // agent starts.
  await client.flush(5_000);
  const res = await fetch(`${client.baseUrl}/executions/${ctx.executionId}`, {
    method: "PATCH",
    headers: {
      "Content-Type": "application/json",
      Authorization: `Bearer ${client.apiKey}`,
    },
    body: JSON.stringify({ status: "awaiting_human" }),
  });
  if (!res.ok) {
    const body = await res.text().catch(() => "");
    throw new Error(`pauseForHuman: PATCH ${res.status} ${body}`);
  }
}

/**
 * Synchronously transition the current execution from
 * `awaiting_human` back to `started` ().
 *
 * Call this from the host application's HITL response handler the
 * moment the human's decision lands and the agent is about to be
 * unblocked. The backend computes the wait duration and adds it
 * to total_paused_ms so the time-budget detector reads only the
 * agent's actual working time.
 *
 * Outside `wrap()`: no-op.
 */
export async function resumeForAgent(): Promise<void> {
  const ctx = currentExecutionContext();
  if (!ctx) return;
  const client = getClient();
  const res = await fetch(`${client.baseUrl}/executions/${ctx.executionId}`, {
    method: "PATCH",
    headers: {
      "Content-Type": "application/json",
      Authorization: `Bearer ${client.apiKey}`,
    },
    body: JSON.stringify({ status: "started" }),
  });
  if (!res.ok) {
    const body = await res.text().catch(() => "");
    throw new Error(`resumeForAgent: PATCH ${res.status} ${body}`);
  }
}

/**
 * Serializable handle to an in-flight HITL request.
 *
 * Returned by {@link requestHumanIntervention}. The shape is plain
 * JSON so the host application can stash it in Redis, a database
 * row, a websocket session, or a queue payload while waiting for
 * the human response, then reconstruct a working handle from the
 * stored data via {@link rehydrateHumanInterventionHandle}.
 */
export interface HumanInterventionHandleData {
  executionId: string;
  requestId: string;
  question: string;
  slaSeconds: number;
  requestedAt: string;
  metadata?: Record<string, unknown>;
}

/**
 * Options for completing a HITL request via
 * {@link completeHumanIntervention}.
 *
 * Well-known {@link responseKind} values: `"approved"`, `"rejected"`,
 * `"edited"`, `"timeout"`, `"cancelled"`. Custom strings are
 * accepted but downstream HITL detectors (, ) only recognize
 * the five well-known values.
 */
export interface CompleteHumanInterventionOptions {
  responseKind: string;
  responsePayload?: Record<string, unknown>;
  decidedBy?: string;
}

/**
 * Pause the current execution and return a handle.
 *
 * Synchronously transitions the execution into `awaiting_human`
 * and returns a {@link HumanInterventionHandleData} carrying the
 * correlation data needed to complete the cycle later. The host
 * application is responsible for actually waiting on the human
 * response (queue, websocket, DB poll) and then calling
 * {@link completeHumanIntervention} with the answer.
 *
 * Outside `wrap()`: no-op, returns `null`.
 *
 * `slaSeconds` is optional metadata describing the customer's own
 * SLA expectation. The hitl_timeout detector reads this to
 * fire when the actual wait exceeds the configured SLA. Customers
 * without an explicit SLA can omit it and will fall back to a
 * project-level default.
 */
export async function requestHumanIntervention(
  question: string,
  options: { slaSeconds?: number; metadata?: Record<string, unknown> } = {},
): Promise<HumanInterventionHandleData | null> {
  const ctx = currentExecutionContext();
  if (!ctx) return null;
  const client = getClient();
  const requestId = `hitl-${cryptoRandomId()}`;
  const requestedAt = utcNowRfc3339();
  // Drain pending shipper traffic so the POST /executions for
  // this wrap() has landed. Without this, calling
  // requestHumanIntervention immediately after the agent starts
  // races the async POST and returns 404.
  await client.flush(5_000);
  const res = await fetch(`${client.baseUrl}/executions/${ctx.executionId}`, {
    method: "PATCH",
    headers: {
      "Content-Type": "application/json",
      Authorization: `Bearer ${client.apiKey}`,
    },
    body: JSON.stringify({ status: "awaiting_human" }),
  });
  if (!res.ok) {
    const body = await res.text().catch(() => "");
    throw new Error(`requestHumanIntervention: PATCH ${res.status} ${body}`);
  }
  return {
    executionId: ctx.executionId,
    requestId,
    question,
    slaSeconds: options.slaSeconds ?? 0,
    requestedAt,
    metadata: options.metadata,
  };
}

/**
 * Complete a HITL request.
 *
 * Emits the `human_intervention` event with the full ask/answer
 * payload, then synchronously transitions the execution from
 * `awaiting_human` back to `started` so the agent code can
 * continue. Idempotent only insofar as a re-call from `started`
 * is a no-op resume (the backend rejects illegal transitions).
 */
export async function completeHumanIntervention(
  handle: HumanInterventionHandleData,
  opts: CompleteHumanInterventionOptions,
): Promise<void> {
  const client = getClient();
  const decidedAtDate = new Date();
  const decidedAt = decidedAtDate.toISOString();
  let waitDurationMs = 0;
  try {
    const requestedAtDate = new Date(handle.requestedAt);
    waitDurationMs = Math.max(0, decidedAtDate.getTime() - requestedAtDate.getTime());
  } catch {
    waitDurationMs = 0;
  }

  const payload: Record<string, unknown> = {
    request_id: handle.requestId,
    question: handle.question,
    requested_at: handle.requestedAt,
    response_kind: opts.responseKind,
    decided_at: decidedAt,
    wait_duration_ms: waitDurationMs,
  };
  if (handle.slaSeconds > 0) payload["sla_seconds"] = Math.trunc(handle.slaSeconds);
  if (opts.responsePayload) payload["response_payload"] = opts.responsePayload;
  if (opts.decidedBy) payload["decided_by"] = opts.decidedBy;
  if (handle.metadata) payload["metadata"] = handle.metadata;

  // Send the human_intervention event synchronously so it lands
  // before (or at worst at the same time as) the resume PATCH.
  // The async shipper would risk losing it if the process exits
  // immediately after resume.
  const event: Event = {
    event_id: newEventId(),
    execution_id: handle.executionId,
    event_type: EventType.HUMAN_INTERVENTION,
    sequence: 0,
    timestamp: decidedAt,
    duration_ms: waitDurationMs,
    payload,
  };
  const eventsRes = await fetch(`${client.baseUrl}/events`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Authorization: `Bearer ${client.apiKey}`,
    },
    body: JSON.stringify([event]),
  });
  if (!eventsRes.ok) {
    const body = await eventsRes.text().catch(() => "");
    throw new Error(`completeHumanIntervention event POST ${eventsRes.status} ${body}`);
  }

  // Resume the lifecycle.
  const patchRes = await fetch(
    `${client.baseUrl}/executions/${handle.executionId}`,
    {
      method: "PATCH",
      headers: {
        "Content-Type": "application/json",
        Authorization: `Bearer ${client.apiKey}`,
      },
      body: JSON.stringify({ status: "started" }),
    },
  );
  if (!patchRes.ok) {
    const body = await patchRes.text().catch(() => "");
    throw new Error(`completeHumanIntervention PATCH ${patchRes.status} ${body}`);
  }
}

function cryptoRandomId(): string {
  // Small helper for generating a 12-char hex correlation id. Uses
  // Node's webcrypto when available; falls back to Math.random for
  // older runtimes (still good enough for correlation, NOT for
  // anything security-sensitive). Typed loose because the SDK
  // targets both browser and Node runtimes and the tsconfig
  // doesn't pull in the DOM lib.
  const c = (globalThis as {
    crypto?: { getRandomValues?: (a: Uint8Array) => Uint8Array };
  }).crypto;
  if (c && typeof c.getRandomValues === "function") {
    const arr = new Uint8Array(6);
    c.getRandomValues(arr);
    return Array.from(arr).map((b) => b.toString(16).padStart(2, "0")).join("");
  }
  return Math.random().toString(16).slice(2, 14).padEnd(12, "0");
}

const MAX_LLM_TEXT = 1000;

export interface EmitLlmCallOptions {
  /** Model identifier, e.g. "gpt-4o". Feeds drift detection and cost attribution. */
  model: string;
  /** The user-role prompt. Truncated to 1000 characters. */
  userMessage: string;
  /** The system-role prompt. Truncated to 1000 characters. */
  systemPrompt?: string;
  /** The model's response. Truncated to 1000 characters; sent only when status is "ok". */
  responseText?: string;
  /** Prompt tokens; feeds cost velocity and the token budget. */
  inputTokens?: number;
  /** Response tokens; feeds cost velocity and the token budget. */
  outputTokens?: number;
  /** Wall-clock duration of the call in milliseconds. */
  durationMs?: number;
  /** "ok" when the call returned cleanly, "failed" otherwise. Default "ok". */
  status?: "ok" | "failed";
  /** Provider name, e.g. "openai". With errorClass, feeds the provider_incident detector. */
  provider?: string;
  /**
   * For a failed call: rate_limited, quota_exhausted, internal_error,
   * service_unavailable, timeout, invalid_api_key, client_error or
   * unknown, the values the built-in provider patches send.
   */
  errorClass?: string;
}

/**
 * Emit an `llm_call` event by hand, with the same wire format the
 * provider patches (instrumentAnthropic and the rest) produce. Use it
 * for clients the patches don't cover: custom HTTP clients, streaming
 * wrappers, local models. Twin of Python's `mesedi.emit_llm_call`,
 * added in 0.11.0 (the outside review of 2026-11-15).
 *
 * Halt-safe boundary: the budget check runs first. Outside `wrap()`:
 * silent no-op.
 */
export function emitLlmCall(opts: EmitLlmCallOptions): void {
  const ctx = currentExecutionContext();
  if (!ctx) return;

  ctx.checkBudget();
  const inputTokens = Math.max(0, Math.trunc(opts.inputTokens ?? 0));
  const outputTokens = Math.max(0, Math.trunc(opts.outputTokens ?? 0));
  if (ctx.budgetTracker) {
    ctx.budgetTracker.incrementSteps();
    if (inputTokens > 0 || outputTokens > 0) {
      ctx.budgetTracker.addTokens(inputTokens, outputTokens);
    }
  }

  const status = opts.status ?? "ok";
  const payload: Record<string, unknown> = {
    model: opts.model,
    system_prompt: cutClean(opts.systemPrompt ?? "", MAX_LLM_TEXT),
    user_message: cutClean(opts.userMessage ?? "", MAX_LLM_TEXT),
    status,
  };
  if (opts.provider) payload["provider"] = opts.provider;
  if (opts.errorClass) payload["error_class"] = opts.errorClass;
  if (status === "ok") {
    payload["response_text"] = cutClean(opts.responseText ?? "", MAX_LLM_TEXT);
    payload["input_tokens"] = inputTokens;
    payload["output_tokens"] = outputTokens;
  }

  const event: Event = {
    event_id: newEventId(),
    execution_id: ctx.executionId,
    event_type: EventType.LLM_CALL,
    sequence: ctx.nextSequence(),
    timestamp: utcNowRfc3339(),
    duration_ms: Math.max(0, Math.trunc(opts.durationMs ?? 0)),
    payload,
  };
  getClient().submitEvent(event);
}
