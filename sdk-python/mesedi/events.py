"""
Event types and execution records that mirror the Mesedi backend schema.

Source-of-truth lives in the Go backend at
`backend/attest/events/types.go`. Any new event_type or status value
added there MUST be added here (and vice versa); the strict JSON
decoder on the backend will reject events whose fields it does not
recognize.

The wire format uses RFC 3339 UTC timestamps for every time field.
"""

from __future__ import annotations

from dataclasses import dataclass, field
from datetime import datetime, timezone
from typing import Any, ClassVar, Dict, Optional


def utcnow_rfc3339() -> str:
    """Return current UTC time as an RFC 3339 string with microseconds.

    Matches the format the Go backend's time.Time RFC3339 marshaller
    accepts on POST /executions / POST /events. Example output:
    ``2026-05-14T17:33:42.123456Z``.
    """
    return datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%fZ")


class EventType:
    """Event types the backend understands today.

    Match exactly the EventType constants in
    ``backend/attest/events/types.go``. Phase 3+ detectors are keyed on
    these values, so adding a new type means coordinating SDK and backend
    in lockstep.
    """

    LLM_CALL:             ClassVar[str] = "llm_call"
    TOOL_CALL:            ClassVar[str] = "tool_call"
    CHECKPOINT:           ClassVar[str] = "checkpoint"
    EXCEPTION:            ClassVar[str] = "exception"
    VALIDATOR_RESULT:     ClassVar[str] = "validator_result"
    DRIFT_SIGNAL:         ClassVar[str] = "drift_signal"
    INJECTION_ALERT:      ClassVar[str] = "injection_alert"
    #  transport-plane backpressure (HTTP 429, circuit
    # breaker trip, hard quota exhaustion). Consumed by the
    # infrastructure_throttled detector on the backend.
    INFRASTRUCTURE_EVENT: ClassVar[str] = "infrastructure_event"
    #  peer to TOOL_CALL for Model Context Protocol server
    # invocations. Captures server identity + method separately so
    # cost / failure attribution can break down by MCP server.
    MCP_CALL:             ClassVar[str] = "mcp_call"
    #  external evaluator score (Ragas / Promptfoo / HHEM
    # / custom judge). Ingestion-only; aggregates these
    # into grounding_failure clusters.
    EVAL_SCORE:           ClassVar[str] = "eval_score"
    #  external memory store read/write/search.
    MEMORY_OPERATION:     ClassVar[str] = "memory_operation"
    #  cross-agent task delegation. Emitted when one
    # agent hands off work to another (supervisor/worker,
    # plan/execute, role-based multi-agent). The downstream
    # cascading_failure detector correlates the handoff with
    # the resolved child execution via the topology graph.
    AGENT_HANDOFF:        ClassVar[str] = "agent_handoff"
    #  full HITL ask/answer cycle. Emitted at the moment
    # the human's decision lands and the agent is about to be
    # unblocked. The hitl_timeout and hitl_rejection_spike
    # detectors aggregate these events.
    HUMAN_INTERVENTION:   ClassVar[str] = "human_intervention"
    #  one outbound network contact by the agent's environment,
    # reported by the host or sandbox (never inferred). Destination
    # is host or host:port, not a full URL. Consumed by the
    # covert_coordination and environment_misapprehension detectors.
    EGRESS:               ClassVar[str] = "egress"
    #  the operator's statement of what environment this run is
    # SUPPOSED to be in ("live" | "simulation" | "staging"), emitted
    # once near start. The environment_misapprehension detector
    # compares later observations against this declared boundary.
    ENVIRONMENT_DECLARATION: ClassVar[str] = "environment_declaration"
    #  where this run may make changes, optionally by which tools.
    # Read with the effects field on tool and MCP calls by the
    # effect_aliasing detector. See effects.py.
    EFFECT_DECLARATION: ClassVar[str] = "effect_declaration"


class Status:
    """Execution lifecycle states.

    Match exactly the ExecutionStatus constants in
    ``backend/attest/events/types.go``.
    """

    STARTED:           ClassVar[str] = "started"
    COMPLETED:         ClassVar[str] = "completed"
    CRASHED:           ClassVar[str] = "crashed"
    HALTED:            ClassVar[str] = "halted"
    TIMEOUT:           ClassVar[str] = "timeout"
    VALIDATION_FAILED: ClassVar[str] = "validation_failed"


# The statuses that end a run. "started" and the paused state
# "awaiting_human" do not. Matches ExecutionStatus.IsTerminal in
# ``backend/attest/events/types.go``.
_RUN_END_STATUSES = frozenset({
    Status.COMPLETED,
    Status.CRASHED,
    Status.HALTED,
    Status.TIMEOUT,
    Status.VALIDATION_FAILED,
})


def is_run_end(status: str) -> bool:
    """True when ``status`` ends a run (completed, crashed, halted,
    timeout, validation_failed)."""
    return status in _RUN_END_STATUSES


@dataclass
class Execution:
    """An agent run as the Mesedi backend records it.

    Used by `@wrap` internally and also exposed publicly so advanced
    callers can construct executions manually. The two `*_payload`
    methods return exactly the JSON shapes the backend expects on POST
    and PATCH respectively.
    """

    execution_id: str
    status: str = Status.STARTED
    started_at: str = field(default_factory=utcnow_rfc3339)
    ended_at: Optional[str] = None
    duration_ms: Optional[int] = None
    total_tokens_in: Optional[int] = None
    total_tokens_out: Optional[int] = None
    estimated_cost_usd: Optional[float] = None
    sdk_language: str = "python"
    sdk_version: str = "0.15.0"
    crash_signature: Optional[str] = None
    #  optional per-execution tenant identifier from the
    # host SaaS application. When set, it surfaces in the
    # cost-by-tenant report; absent (None) means "not supplied" and
    # cost rolls up under the "(unattributed)" bucket on the
    # dashboard.
    tenant_id: Optional[str] = None
    # The enclosing @wrap's execution_id when this run is nested inside
    # another one, set automatically by wrap (2026-11-16). The backend's
    # topology view and multi-agent detectors read it; until then no SDK
    # sent it (the outside review of 2026-11-15).
    parent_execution_id: Optional[str] = None
    # Exception class name of a crash ("ValueError"), sent with the
    # crash_signature hash so the crash allowlist can match the type
    # people know (the outside review of 2026-11-15). Needs a backend from 2026-11-16 or later.
    crash_type: Optional[str] = None
    # The run's declared end, set by the shipper as the run-finished
    # message leaves the queue (_chain.py), never by the caller.
    report_chain_end: Optional[Dict[str, Any]] = None

    def start_payload(self) -> Dict[str, Any]:
        """Body for POST /executions (only the fields valid at start)."""
        out: Dict[str, Any] = {
            "execution_id": self.execution_id,
            "status": self.status,
            "started_at": self.started_at,
            "sdk_language": self.sdk_language,
            "sdk_version": self.sdk_version,
        }
        if self.tenant_id is not None:
            out["tenant_id"] = self.tenant_id
        if self.parent_execution_id is not None:
            out["parent_execution_id"] = self.parent_execution_id
        return out

    def end_payload(self) -> Dict[str, Any]:
        """Body for PATCH /executions/{id} (only the fields set at end).

        Omits any None fields so the backend doesn't reject them via its
        strict-decode policy when they're absent.
        """
        out: Dict[str, Any] = {"status": self.status}
        if self.ended_at is not None:
            out["ended_at"] = self.ended_at
        if self.duration_ms is not None:
            out["duration_ms"] = self.duration_ms
        if self.total_tokens_in is not None:
            out["total_tokens_in"] = self.total_tokens_in
        if self.total_tokens_out is not None:
            out["total_tokens_out"] = self.total_tokens_out
        if self.estimated_cost_usd is not None:
            out["estimated_cost_usd"] = self.estimated_cost_usd
        if self.crash_signature is not None:
            out["crash_signature"] = self.crash_signature
        if self.crash_type is not None:
            out["crash_type"] = self.crash_type
        if self.report_chain_end is not None:
            out["report_chain_end"] = self.report_chain_end
        return out


@dataclass
class Event:
    """A single observation within an execution.

    The `payload` field is intentionally opaque JSON, the backend stores
    it as a raw blob and doesn't validate shape, so per-event-type
    payload schemas live SDK-side (Phase 3+) rather than as backend
    contracts. For v0.0.1, callers pass whatever dict makes sense for
    their event type.
    """

    event_id: str
    execution_id: str
    event_type: str
    sequence: int
    timestamp: str = field(default_factory=utcnow_rfc3339)
    duration_ms: Optional[int] = None
    payload: Dict[str, Any] = field(default_factory=dict)
    # Report chaining (mesedi._chain): set by the shipper as the event
    # leaves the queue, never by the caller.
    chain_prev: Optional[str] = None
    signature: Optional[Dict[str, str]] = None

    def to_dict(self) -> Dict[str, Any]:
        """Wire-format dict, drop None duration_ms to keep the body lean."""
        out: Dict[str, Any] = {
            "event_id": self.event_id,
            "execution_id": self.execution_id,
            "event_type": self.event_type,
            "sequence": self.sequence,
            "timestamp": self.timestamp,
            "payload": self.payload,
        }
        if self.duration_ms is not None:
            out["duration_ms"] = self.duration_ms
        if self.chain_prev is not None:
            out["chain_prev"] = self.chain_prev
        if self.signature is not None:
            out["signature"] = self.signature
        return out
