/**
 * Event types and execution records, the TypeScript mirror of the Go
 * backend's wire format and the Python SDK's data model.
 *
 * Source-of-truth lives in the Go backend at
 * `backend/attest/events/types.go`. Any new EventType or Status
 * added there MUST be added here too, strict-JSON decoding on the
 * backend will reject events whose fields it doesn't recognize.
 *
 * The wire format uses RFC 3339 UTC timestamps for every time field.
 */

/**
 * RFC 3339 UTC timestamp with microsecond precision, the format the
 * Go backend's time.Time RFC3339 marshaller accepts. Example:
 * "2026-05-14T22:17:33.123456Z".
 *
 * JavaScript's `Date.prototype.toISOString()` produces millisecond
 * precision; we pad to microseconds for byte-identical compatibility
 * with the Python SDK's output (which uses Python's %f for
 * microseconds).
 */
export function utcNowRfc3339(): string {
  const d = new Date();
  // toISOString gives "...123Z" (millisecond precision). Strip the Z,
  // add three zero-padded extra digits to reach microseconds, then
  // re-attach Z. Matches the Python SDK formatter exactly.
  return d.toISOString().replace(/Z$/, "000Z");
}

/**
 * Seven event types. Must match `EventType` constants in
 * backend/attest/events/types.go exactly.
 */
export const EventType = {
  LLM_CALL: "llm_call",
  TOOL_CALL: "tool_call",
  CHECKPOINT: "checkpoint",
  EXCEPTION: "exception",
  VALIDATOR_RESULT: "validator_result",
  DRIFT_SIGNAL: "drift_signal",
  INJECTION_ALERT: "injection_alert",
  //  transport-plane backpressure (HTTP 429, circuit breaker
  // trip, hard quota exhaustion). Consumed by the
  // infrastructure_throttled detector on the backend.
  INFRASTRUCTURE_EVENT: "infrastructure_event",
  //  Model Context Protocol server invocation. Peer to
  // TOOL_CALL but with explicit server identity so cost / failure
  // attribution can break down per MCP server.
  MCP_CALL: "mcp_call",
  //  external evaluator score (Ragas / Promptfoo / HHEM
  // / custom). Ingestion-only; aggregates these into
  // grounding_failure clusters.
  EVAL_SCORE: "eval_score",
  //  external memory store read/write/search.
  MEMORY_OPERATION: "memory_operation",
  //  cross-agent task delegation. The downstream
  // cascading_failure detector correlates the handoff with
  // the resolved child execution via the topology graph.
  AGENT_HANDOFF: "agent_handoff",
  //  one full HITL ask/answer cycle. Emitted at the
  // moment the human's decision lands. Aggregated by the
  // hitl_timeout and hitl_rejection_spike detectors.
  HUMAN_INTERVENTION: "human_intervention",
  //  one outbound network contact by the agent's environment,
  // reported by the host or sandbox (never inferred). Destination
  // is host or host:port, not a full URL. Consumed by the
  // covert_coordination and environment_misapprehension detectors.
  EGRESS: "egress",
  //  the operator's statement of what environment this run is
  // SUPPOSED to be in ("live" | "simulation" | "staging"), emitted
  // once near start. The environment_misapprehension detector
  // compares later observations against this declared boundary.
  ENVIRONMENT_DECLARATION: "environment_declaration",
  // Where this run may make changes, optionally by which tools. Read
  // with the effects field on tool and MCP calls by the effect_aliasing
  // detector. See effects.ts.
  EFFECT_DECLARATION: "effect_declaration",
} as const;
export type EventType = (typeof EventType)[keyof typeof EventType];

/**
 * Execution lifecycle states. Must match `ExecutionStatus` constants
 * in backend/attest/events/types.go exactly.
 */
export const Status = {
  STARTED: "started",
  COMPLETED: "completed",
  CRASHED: "crashed",
  HALTED: "halted",
  TIMEOUT: "timeout",
  VALIDATION_FAILED: "validation_failed",
} as const;
export type Status = (typeof Status)[keyof typeof Status];

const RUN_END_STATUSES: readonly string[] = [
  Status.COMPLETED,
  Status.CRASHED,
  Status.HALTED,
  Status.TIMEOUT,
  Status.VALIDATION_FAILED,
];

/**
 * True when `status` ends a run (completed, crashed, halted, timeout,
 * validation_failed). "started" and the paused state "awaiting_human"
 * do not. Matches ExecutionStatus.IsTerminal in
 * `backend/attest/events/types.go`.
 */
export function isRunEnd(status: string): boolean {
  return RUN_END_STATUSES.includes(status);
}

/**
 * An agent run as the Mesedi backend records it. Mirrors the Python
 * SDK's `Execution` dataclass and the Go backend's struct.
 */
export interface Execution {
  execution_id: string;
  status: Status;
  started_at: string;
  ended_at?: string;
  duration_ms?: number;
  total_tokens_in?: number;
  total_tokens_out?: number;
  estimated_cost_usd?: number;
  sdk_language: "typescript";
  sdk_version: string;
  crash_signature?: string;
  /**
   *  optional per-execution tenant identifier from the
   * host SaaS application. When set, surfaces in the cost-by-tenant
   * report; absent means "not supplied" and the run rolls up under
   * the "(unattributed)" bucket on the dashboard.
   */
  tenant_id?: string;
  /**
   * The enclosing wrap()'s execution_id when this run is nested inside
   * another, set automatically by wrap() (2026-11-16). The backend's
   * topology view and multi-agent detectors read it.
   */
  parent_execution_id?: string;
  /**
   * Error class name of a crash ("TypeError"), sent with the
   * crash_signature hash so the crash allowlist can match the type.
   * Needs a backend from 2026-11-16 or later.
   */
  crash_type?: string;
  /** The run's declared end, set by the client as the run-finished message is sent (chain.ts). */
  report_chain_end?: { hash: string; signature?: { key_id: string; sig: string } };
}

/**
 * A single observation within an execution. Payload is opaque JSON , 
 * the backend stores it as a raw blob; per-event-type payload shapes
 * are defined in the typed payload helpers below.
 */
export interface Event {
  event_id: string;
  execution_id: string;
  event_type: EventType;
  sequence: number;
  timestamp: string;
  duration_ms?: number;
  payload: Record<string, unknown>;
  /** Report chaining (chain.ts): set by the shipper, never by the caller. */
  chain_prev?: string;
  /** Report signature (chain.ts): set by the shipper when signing. */
  signature?: { key_id: string; sig: string };
}

/**
 * Build the body for POST /executions, only the fields valid at
 * execution start.
 */
export function executionStartPayload(e: Execution): Record<string, unknown> {
  const out: Record<string, unknown> = {
    execution_id: e.execution_id,
    status: e.status,
    started_at: e.started_at,
    sdk_language: e.sdk_language,
    sdk_version: e.sdk_version,
  };
  if (e.tenant_id !== undefined) out["tenant_id"] = e.tenant_id;
  if (e.parent_execution_id !== undefined) out["parent_execution_id"] = e.parent_execution_id;
  return out;
}

/**
 * Build the body for PATCH /executions/{id}, omit any undefined
 * fields so the backend's strict-decode doesn't reject them.
 */
export function executionEndPayload(e: Execution): Record<string, unknown> {
  const out: Record<string, unknown> = { status: e.status };
  if (e.ended_at !== undefined) out["ended_at"] = e.ended_at;
  if (e.duration_ms !== undefined) out["duration_ms"] = e.duration_ms;
  if (e.total_tokens_in !== undefined) out["total_tokens_in"] = e.total_tokens_in;
  if (e.total_tokens_out !== undefined) out["total_tokens_out"] = e.total_tokens_out;
  if (e.estimated_cost_usd !== undefined) out["estimated_cost_usd"] = e.estimated_cost_usd;
  if (e.crash_signature !== undefined) out["crash_signature"] = e.crash_signature;
  if (e.crash_type !== undefined) out["crash_type"] = e.crash_type;
  if (e.report_chain_end !== undefined) out["report_chain_end"] = e.report_chain_end;
  return out;
}

/**
 * Wire-format dict for POST /events (which accepts an array).
 */
export function eventToWire(e: Event): Record<string, unknown> {
  const out: Record<string, unknown> = {
    event_id: e.event_id,
    execution_id: e.execution_id,
    event_type: e.event_type,
    sequence: e.sequence,
    timestamp: e.timestamp,
    payload: e.payload,
  };
  if (e.duration_ms !== undefined) out["duration_ms"] = e.duration_ms;
  if (e.chain_prev !== undefined) out["chain_prev"] = e.chain_prev;
  if (e.signature !== undefined) out["signature"] = e.signature;
  return out;
}
