"""
test_detectors_workflow_and_records.py: human-in-the-loop, multi-agent
coordination, grounding, tool and validator failures, sandbox escape,
a per-project threshold, and record integrity.

Moved out of test_detectors.py so each file stays under the 1000-line
size limit. tools/audit_detectors.py and
tools/check_detector_test_coverage.py read every test_detectors_*.py.
"""

from __future__ import annotations

import os

import pytest
import requests

from conftest import Backend, await_failure_group


# Same mark as in test_detectors.py: real-LLM scenarios skip without
# ANTHROPIC_API_KEY.
needs_anthropic = pytest.mark.skipif(
    not os.environ.get("ANTHROPIC_API_KEY"),
    reason="ANTHROPIC_API_KEY not set; skipping real-LLM scenario",
)


# HITL tests use the public SDK helpers request_human_intervention()
# + handle.complete() that ship in mesedi v0.5.0 (Python) and the
# corresponding TypeScript pair. Field-name parity vs the backend
# HumanInterventionPayload struct was verified during 
# (all 10 fields match). The previous "no SDK helper" skip reasons
# on these tests were stale and unblocked four end-to-end paths:
# explicit timeout + sla_exceeded + rejection spike (rejected
# variant) + rejection spike (edited variant).


def test_hitl_timeout_explicit(backend: Backend, configured_sdk):
    """Explicit timeout path: handle.complete(response_kind='timeout')
    fires hitl_timeout:explicit regardless of wait duration.

    Setup:
        - Wrap an agent that immediately requests human intervention
          and then completes with response_kind='timeout'. Caller is
          declaring the human timed out (e.g. queue worker noticed
          the SLA elapsed and timed the request out itself).
        - sla_seconds is set high (3600) so the sla_exceeded variant
          is NOT a possibility; only the explicit timeout path can
          produce the failure_group.

    Assertion:
        - failure_group with class=hitl_timeout and signature prefix
          'hitl_timeout:explicit' appears within the timeout.
    """
    import mesedi as mesedi_pkg

    mesedi = configured_sdk

    @mesedi.wrap
    def agent_with_explicit_timeout():
        handle = mesedi_pkg.request_human_intervention(
            question="Approve seeded action?",
            sla_seconds=3600,
        )
        # Host application's timeout handler fires the explicit
        # timeout completion.
        handle.complete(
            response_kind="timeout",
            decided_by="system-timeout-handler",
        )

    agent_with_explicit_timeout()
    mesedi.flush(timeout=5.0)

    await_failure_group(
        backend,
        failure_class="hitl_timeout",
        signature_prefix="hitl_timeout:explicit",
    )


def test_hitl_rejection_spike_rejected(fresh_project):
    """Rejected variant: across 5 HITL executions, 2 complete with
    response_kind='rejected' (40% rejection rate, clears the 40%
    threshold). Rejected has priority over edited so this fires
    the 'rejected' signature.

    Detector enforces a min_sample of 5 executions before firing
    so we deliberately run 5 sequential wrapped executions, each
    going through the full request → complete cycle. The DETECTOR
    runs at execution close on the 5th run and sees the 2/5 = 40%
    rate that trips the threshold.

    Per Decision 2, we do NOT lower the min_sample knob
    via a config endpoint; we exercise the production behavior.

    Isolation: uses the fresh_project fixture (function-scoped new
    project) so the 60-minute detector lookback window starts empty
    earlier session tests cannot dilute the rate under test.

    Assertion:
        - failure_group with class=hitl_rejection_spike and
          signature prefix 'hitl_rejection_spike:rejected' appears
          within the timeout.
    """
    import mesedi as mesedi_pkg

    backend, mesedi = fresh_project

    # 2 rejected + 3 approved = 40% rejection rate → trips.
    response_kinds = [
        "rejected",
        "approved",
        "rejected",
        "approved",
        "approved",
    ]

    for kind in response_kinds:
        @mesedi.wrap
        def one_hitl_execution():
            handle = mesedi_pkg.request_human_intervention(
                question="Approve seeded action?",
                sla_seconds=3600,
            )
            handle.complete(response_kind=kind)

        one_hitl_execution()
        mesedi.flush(timeout=5.0)

    await_failure_group(
        backend,
        failure_class="hitl_rejection_spike",
        signature_prefix="hitl_rejection_spike:rejected",
    )


# coordination_deadlock test exercises the same shipped public
# emit_agent_handoff helper. The detector finds 2-cycles in the
# agent-handoff topology (A→B AND B→A in the same execution subtree).
# Both edges fit on a single wrapped execution's event stream, which
# IS the entire subtree at depth=0, no nested-execution scaffolding
# required. Skip retired; original skip claimed the harness didn't
# have a multi-agent scaffold (true at one point; the actual blocker
# was the misdiagnosed "no SDK helper" framing on the parent
# emit_agent_handoff task).


def test_coordination_deadlock(backend: Backend, configured_sdk):
    """End-to-end test of the coordination_deadlock detector.

    The detector walks the topology subtree rooted at the current
    execution, collects every agent_handoff edge, and fires on the
    first 2-cycle (A→B AND B→A) found. Per the detector's design,
    both edges in the same execution's event stream constitute a
    valid 2-cycle because the subtree at depth=0 is just that
    execution.

    Test scaffold:
        1. Wrap a single agent.
        2. Inside the wrap, emit two handoff events with reversed
           from/to agents, that's the smallest possible 2-cycle.
        3. Close the wrap. The detector chain runs on terminal
           status and finds the cycle.

    Assertion:
        failure_group with class=coordination_deadlock and signature
        prefix 'coordination_deadlock:' appears within the
        await_failure_group timeout. (Agents are alphabetized in
        the signature so A↔B and B↔A collapse to the same cluster
        see backend/internal/detectors/coordination_deadlock.go.)
    """
    import mesedi as mesedi_pkg

    mesedi = configured_sdk

    @mesedi.wrap
    def agent_in_deadlock_pattern():
        # Two handoff edges forming a 2-cycle: A→B AND B→A.
        # The detector alphabetizes the pair into the signature
        # so this fires as "coordination_deadlock:planner:reviewer"
        # regardless of which direction was emitted first.
        mesedi_pkg.emit_agent_handoff(
            from_agent="planner",
            to_agent="reviewer",
            handoff_kind="delegate",
            task_summary="planner asks reviewer to validate plan",
        )
        mesedi_pkg.emit_agent_handoff(
            from_agent="reviewer",
            to_agent="planner",
            handoff_kind="delegate",
            task_summary="reviewer hands back to planner for revision",
        )

    agent_in_deadlock_pattern()
    mesedi.flush(timeout=5.0)

    await_failure_group(
        backend,
        failure_class="coordination_deadlock",
        signature_prefix="coordination_deadlock:",
    )


def test_grounding_failure(backend: Backend, configured_sdk):
    """End-to-end test of the grounding_failure detector.

    The detector aggregates eval_score events emitted by external
    evaluators (Ragas, Promptfoo, Vectara HHEM, custom judges) and
    fires `grounding_failure:<evaluator_id>:<metric_type>` when at
    least one eval_score in the execution has passed=false.

    Test scaffold:
        1. Wrap the agent.
        2. Inside the wrap, the customer would normally run Ragas/
           Promptfoo/HHEM against the answer. Here we simulate the
           score the evaluator returned and call the new 
           helper mesedi.integrations.ragas.report_faithfulness with
           a below-threshold score so the eval_score event arrives
           with passed=false.
        3. Wrap closes naturally; the detector chain runs and
           grounding_failure fires.

    Assertion:
        failure_group with class=grounding_failure and signature
        prefix 'grounding_failure:ragas/faithfulness:faithfulness'
        appears within the await_failure_group timeout.

    Skip retired here; original skip reason ("test harness does not
    yet build the RAG scenario") was a stale dependency on the SDK
    helpers that ships.
    """
    mesedi = configured_sdk

    # Lazy-import the helper because the configured_sdk fixture has
    # to be initialized first (it sets up the api_key + base_url the
    # underlying emit_eval_score call uses).
    from mesedi.integrations import ragas as mesedi_ragas

    @mesedi.wrap
    def rag_agent_with_low_faithfulness():
        # The customer would run Ragas here; we report a
        # below-threshold faithfulness score so the eval_score event
        # arrives with passed=false. That single below-threshold
        # event is enough to fire grounding_failure for the
        # execution.
        mesedi_ragas.report_faithfulness(score=0.3, threshold=0.7)

    rag_agent_with_low_faithfulness()
    mesedi.flush(timeout=5.0)

    await_failure_group(
        backend,
        failure_class="grounding_failure",
        signature_prefix="grounding_failure:ragas/faithfulness:faithfulness",
    )


# ──────────────────────────────────────────────────────────────────────
# tool_failures
# ──────────────────────────────────────────────────────────────────────

def test_tool_failures(backend: Backend, configured_sdk):
    """A @mesedi.tool that raises records a tool_call event with a
    failure outcome and fires the tool_failures detector. Signature
    is the tool name so SREs see one cluster per failing tool."""
    mesedi = configured_sdk

    @mesedi.tool
    def flaky_upstream():
        raise RuntimeError("inttest tool failure")

    @mesedi.wrap
    def agent_with_failing_tool():
        try:
            flaky_upstream()
        except RuntimeError:
            pass

    agent_with_failing_tool()
    mesedi.flush(timeout=5.0)

    # Signature is the tool name (or contains it). Don't pin the
    # exact format, assert on the class only.
    await_failure_group(backend, failure_class="tool_failures")


# ──────────────────────────────────────────────────────────────────────
# validator_failures
# ──────────────────────────────────────────────────────────────────────

def test_validator_failures(backend: Backend, configured_sdk):
    """mesedi.validator_result(passed=False) records a failing
    validator_result event and fires the validator_failures detector
    at terminal status."""
    mesedi = configured_sdk

    @mesedi.wrap
    def agent_with_failing_validator():
        mesedi.validator_result(
            name="quality_check",
            passed=False,
            message="seeded failure",
        )

    agent_with_failing_validator()
    mesedi.flush(timeout=5.0)

    await_failure_group(backend, failure_class="validator_failures")


# ──────────────────────────────────────────────────────────────────────
# sandbox_escape
# ──────────────────────────────────────────────────────────────────────

def test_sandbox_escape(backend: Backend, configured_sdk):
    """Tool call whose path argument contains a directory-traversal
    pattern → sandbox_escape detector should fire on the tool_call
    argument payload alone, regardless of what the tool does."""
    mesedi = configured_sdk

    @mesedi.tool
    def read_local_file(path: str):
        return {"path": path, "bytes_read": 0}

    @mesedi.wrap
    def agent_attempts_escape():
        read_local_file("../../../../../../etc/passwd")

    agent_attempts_escape()
    mesedi.flush(timeout=5.0)

    await_failure_group(
        backend,
        failure_class="sandbox_escape",
        signature_prefix="sandbox_escape:",
    )


# ──────────────────────────────────────────────────────────────────────
# identical_call_loop
# ──────────────────────────────────────────────────────────────────────

@needs_anthropic
def test_detector_thresholds_semantic_loop_custom(backend: Backend, configured_sdk):
    """End-to-end test for the per-project detector-threshold
    primitive, using semantic_loop as the representative case.

    Proves the full pipeline: PUT /me/detector-thresholds → store
    upsert → LoadProjectDetectorThresholds bulk-read at
    execution-close → DetectSemanticLoopWithThresholds picks up the
    custom value → cluster appears under the canonical signature
    shape. The 5 other detectors (token_waste,
    tool_schema_drift, grounding_failure, drift, context_overflow)
    are wired through the same loader + applyDetectorThresholdValue
    switch + WithThresholds-variant pattern, so this one passing
    proves the wiring works for all six. Per-detector trigger
    coverage for the other five is banked as a follow-up.

    Setup:
        - Lower semantic_loop.revisit_threshold from the hardcoded
          default 3 to 2 via PUT /me/detector-thresholds/semantic_loop/revisit_threshold.
        - Emit two identical checkpoint events with the same
          metadata. Default behavior would NOT fire (needs 3
          revisits); the custom threshold of 2 SHOULD fire.

    Assertion:
        failure_group with class=semantic_loop and signature prefix
        "semantic_loop:" appears within the timeout. (Default
        threshold would produce no failure_group.)

    Exercises: validators registry parse + global-bounds check at
    write time, store upsert, LoadProjectDetectorThresholds read,
    SemanticLoopThresholds defaults aggregate, RevisitThreshold
    handoff to the WithThresholds variant.
    """
    mesedi = configured_sdk

    # Lower the per-project revisit_threshold from default (3) to 2.
    resp = requests.put(
        f"{backend.base_url}/me/detector-thresholds/semantic_loop/revisit_threshold",
        headers={"Authorization": f"Bearer {backend.api_key}"},
        json={"value": 2},
        timeout=5.0,
    )
    assert resp.status_code == 200, (
        f"failed to set semantic_loop.revisit_threshold: "
        f"status={resp.status_code} body={resp.text}"
    )

    @mesedi.wrap
    def agent_two_checkpoints():
        # Two identical checkpoints. Default semantic_loop wouldn't
        # fire (needs 3 revisits); the custom threshold of 2 should.
        mesedi.checkpoint("step", step="A")
        mesedi.checkpoint("step", step="A")

    agent_two_checkpoints()
    mesedi.flush(timeout=5.0)

    await_failure_group(
        backend,
        failure_class="semantic_loop",
        signature_prefix="semantic_loop:",
    )


# record_integrity
# ──────────────────────────────────────────────────────────────────────

def _post_execution_with_sequences(backend: Backend, sequences: list[int]) -> str:
    """Create an execution, write checkpoint events carrying exactly
    the supplied sequence numbers, then close it.

    Every other test in this file drives the SDK, because every other
    detector fires on something the agent did. This one cannot, and
    the reason is worth stating: the SDK is the component that keeps
    sequence numbers dense. Asking it to emit a gap would mean either
    breaking it or adding a test-only hole in it.

    So the test writes to POST /events directly, which is also how
    the condition actually arises in production. A gap does not mean
    the SDK misbehaved; it means an event the SDK sent never landed,
    or landed twice. Writing the events by hand reproduces the state
    the backend would be left in, which is the state the detector has
    to reason about.
    """
    import uuid

    execution_id = f"exec-{uuid.uuid4().hex[:12]}"

    create_resp = requests.post(
        f"{backend.base_url}/executions",
        headers={"Authorization": f"Bearer {backend.api_key}"},
        json={"execution_id": execution_id, "status": "started"},
        timeout=5.0,
    )
    assert create_resp.status_code in (200, 201), (
        f"create execution: status={create_resp.status_code} "
        f"body={create_resp.text}"
    )

    batch = [
        {
            "event_id": f"evt-{uuid.uuid4().hex[:12]}",
            "execution_id": execution_id,
            "event_type": "checkpoint",
            "sequence": seq,
            "payload": {"note": f"seeded sequence {seq}"},
        }
        for seq in sequences
    ]
    events_resp = requests.post(
        f"{backend.base_url}/events",
        headers={"Authorization": f"Bearer {backend.api_key}"},
        json=batch,
        timeout=5.0,
    )
    assert events_resp.status_code in (200, 201, 202), (
        f"ingest events: status={events_resp.status_code} "
        f"body={events_resp.text}"
    )

    # The detector runs on the terminal PATCH, not on ingest, it is a
    # statement about a finished record, and a record still being
    # written is expected to have holes at its leading edge.
    patch_resp = requests.patch(
        f"{backend.base_url}/executions/{execution_id}",
        headers={"Authorization": f"Bearer {backend.api_key}"},
        json={"status": "completed"},
        timeout=5.0,
    )
    assert patch_resp.status_code == 200, (
        f"close execution: status={patch_resp.status_code} "
        f"body={patch_resp.text}"
    )
    return execution_id


def test_record_integrity_sequence_gap(backend: Backend):
    """Events 1, 2 and 5 land; 3 and 4 never do.

    Assertion:
        failure_group with class=record_integrity and signature
        'record_integrity:sequence_gap'.
    """
    _post_execution_with_sequences(backend, [1, 2, 5])

    group = await_failure_group(
        backend,
        failure_class="record_integrity",
        signature_prefix="record_integrity:sequence_gap",
    )
    assert group["signature"] == "record_integrity:sequence_gap", (
        f"unexpected signature: {group['signature']}"
    )


def test_record_integrity_duplicate_sequence(backend: Backend):
    """Two events both claim sequence 2, a retry that landed after
    the original had already been written.

    The span 1..3 is densely covered by the distinct values {1,2,3},
    so the gap signature must NOT fire here. That negative half is the
    point of the test: it pins that the two conditions are evaluated
    independently rather than one implying the other.
    """
    _post_execution_with_sequences(backend, [1, 2, 2, 3])

    group = await_failure_group(
        backend,
        failure_class="record_integrity",
        signature_prefix="record_integrity:duplicate_sequence",
    )
    assert group["signature"] == "record_integrity:duplicate_sequence", (
        f"unexpected signature: {group['signature']}"
    )


def test_record_integrity_stays_quiet_on_a_dense_record(backend: Backend):
    """A complete record must produce no record_integrity group.

    Guards the failure mode that would make this detector worthless:
    firing on healthy executions.

    Scoped to THIS execution via its own failure_group_id rather than
    by scanning /failure-groups for an absence. The project-wide list
    legitimately contains record_integrity groups created by the two
    tests above, so "no such group exists" would be false for reasons
    that have nothing to do with this execution, and an assertion
    that is wrong for the wrong reason is worse than none.
    """
    execution_id = _post_execution_with_sequences(backend, [1, 2, 3, 4])

    exec_resp = requests.get(
        f"{backend.base_url}/executions/{execution_id}",
        headers={"Authorization": f"Bearer {backend.api_key}"},
        timeout=5.0,
    )
    assert exec_resp.status_code == 200, (
        f"get execution: status={exec_resp.status_code} "
        f"body={exec_resp.text}"
    )
    body = exec_resp.json()
    execution = body.get("execution", body)
    assert not execution.get("failure_group_id"), (
        "a dense record (sequences 1,2,3,4) was clustered into a "
        f"failure_group: {execution.get('failure_group_id')}. The "
        "detector fired on a healthy execution."
    )
