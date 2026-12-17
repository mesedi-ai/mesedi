"""
test_detectors_extra_paths.py: the second code path of detectors whose
first test is in test_detectors.py (HITL SLA and edited variants, the
three-agent deadlock, MCP tool failures), plus time_budget and the
allowlist primitive.

Moved out of test_detectors.py so each file stays under the 1000-line
size limit. tools/audit_detectors.py and
tools/check_detector_test_coverage.py read every test_detectors_*.py.
"""

from __future__ import annotations

import requests

from conftest import Backend, await_failure_group


def test_time_budget(backend: Backend, configured_sdk):
    """End-to-end test for the time_budget detector against the
    per-project threshold added in (migration 041).

    Setup:
        - Lower the project's time_budget_ms to 100 via the new
          PUT /me/time-budget-config endpoint, so an execution that
          runs longer than 100 ms trips the detector. (Default 60000
          would require holding the suite for 60s per run.)
        - Wrap an agent whose body just sleeps 150 ms, no
          tool/LLM/validator calls, so nothing else in the detector
          chain can claim the execution. Pure time-budget signal.

    Assertion:
        - failure_group with class=loops and signature prefix
          "time_budget_" appears within the timeout. Backend uses
          FailureClassLoops + TimeBudgetSignature(effectiveDurationMs);
          a 150 ms run buckets to "time_budget_1s+".

    Exercises: per-project threshold read inside the handlers.go
    chain, the per-project store method, and the existing
    GroupTimeBudgetExceedance grouping path.
    """
    import time

    mesedi = configured_sdk

    # Set per-project threshold to 100 ms so a 150 ms agent fires.
    resp = requests.put(
        f"{backend.base_url}/me/time-budget-config",
        headers={"Authorization": f"Bearer {backend.api_key}"},
        json={"threshold_ms": 100},
        timeout=5.0,
    )
    assert resp.status_code == 200, (
        f"failed to set time_budget_ms: "
        f"status={resp.status_code} body={resp.text}"
    )

    @mesedi.wrap
    def slow_agent():
        # Pure wall-clock burn. No tool/LLM/validator events emitted,
        # so no other detector in the chain can race time_budget for
        # the failure_group.
        time.sleep(0.15)

    slow_agent()
    mesedi.flush(timeout=5.0)

    await_failure_group(
        backend,
        failure_class="loops",
        signature_prefix="time_budget_",
    )


def test_hitl_timeout_sla_exceeded(backend: Backend, configured_sdk):
    """SLA-exceeded path: response_kind is approved (NOT timeout),
    but wait_duration_ms exceeds sla_seconds * 1000, the detector
    flags it as an SLA breach via the second-pass heuristic.

    Setup:
        - sla_seconds=1 (1-second SLA window)
        - Agent sleeps 1.5s between request and complete so
          wait_duration_ms ~= 1500 > 1000.
        - response_kind='approved' so the explicit-timeout first
          pass DOES NOT match; the sla_exceeded second pass owns
          the firing path.

    Assertion:
        - failure_group with class=hitl_timeout and signature prefix
          'hitl_timeout:sla_exceeded' appears within the timeout.
    """
    import time
    import mesedi as mesedi_pkg

    mesedi = configured_sdk

    @mesedi.wrap
    def agent_with_sla_breach():
        handle = mesedi_pkg.request_human_intervention(
            question="Approve seeded action?",
            sla_seconds=1,
        )
        # Wait longer than the SLA window. 1.5s gives a 50% margin
        # over the 1.0s SLA so timing flake on slow test runners
        # doesn't false-negative.
        time.sleep(1.5)
        handle.complete(
            response_kind="approved",
            response_payload={"approver": "alice@example.com"},
            decided_by="alice@example.com",
        )

    agent_with_sla_breach()
    mesedi.flush(timeout=5.0)

    await_failure_group(
        backend,
        failure_class="hitl_timeout",
        signature_prefix="hitl_timeout:sla_exceeded",
    )


def test_hitl_rejection_spike_edited(fresh_project):
    """Edited variant: across 5 HITL executions, 2 complete with
    response_kind='edited' and ZERO with 'rejected' (40% edit
    rate clears the 30% edit threshold; rejected priority does NOT
    pre-empt it because there are no rejections to count).

    The 'edited' threshold is intentionally lower (30%) than
    'rejected' (40%) because edits are a weaker negative signal,
    the human approved with modifications rather than outright
    rejecting, and we want to surface persistent quality drift
    even when the agent is not being outright rejected.

    Isolation: uses the fresh_project fixture (function-scoped new
    project) so the rejected-variant test's executions cannot
    dilute the 2/5 = 40% edit rate to 2/10 = 20% (below the 30%
    threshold).

    Assertion:
        - failure_group with class=hitl_rejection_spike and
          signature prefix 'hitl_rejection_spike:edited' appears
          within the timeout.
    """
    import mesedi as mesedi_pkg

    backend, mesedi = fresh_project

    # 2 edited + 3 approved = 40% edit rate (above 30% threshold).
    # ZERO rejected so the rejected-variant priority does NOT
    # claim the failure_group.
    response_kinds = [
        "edited",
        "approved",
        "edited",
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
        signature_prefix="hitl_rejection_spike:edited",
    )


def test_coordination_deadlock_three_cycle(backend: Backend, configured_sdk):
    """End-to-end test of the Tarjan SCC fallback for N>=3 cycles.

    Closes coordination_deadlock.G1, the v1 detector only found
    2-cycles, so a 3-cycle topology (planner → researcher →
    executor → planner) silently missed. The new Tarjan pass runs
    when no 2-cycle is present and emits a signature with all
    cycle members sorted alphabetically under the same
    coordination_deadlock: prefix as 2-cycles.

    Test scaffold:
        1. Wrap a single agent.
        2. Inside the wrap, emit three handoff events forming a
           3-cycle. No edge has its reverse, there's no 2-cycle
           anywhere in the topology, so the fast path must miss
           and Tarjan must take over.
        3. Close the wrap. The detector chain runs on terminal
           status; Tarjan finds the SCC; signature includes all
           three sorted members.

    Assertion:
        failure_group with class=coordination_deadlock and
        signature exactly
        'coordination_deadlock:executor:planner:researcher'
        (alphabetized cycle members). Identical 2-cycle test
        above asserts on the prefix only; this one pins the
        exact 3-member signature so a regression in SCC ordering
        or member-selection would surface.
    """
    import mesedi as mesedi_pkg

    mesedi = configured_sdk

    @mesedi.wrap
    def agent_in_three_cycle_deadlock():
        # 3-cycle: planner → researcher → executor → planner.
        # No reverse edges, so 2-cycle detection finds nothing
        # and the Tarjan fallback must catch it.
        mesedi_pkg.emit_agent_handoff(
            from_agent="planner",
            to_agent="researcher",
            handoff_kind="delegate",
            task_summary="planner delegates research to researcher",
        )
        mesedi_pkg.emit_agent_handoff(
            from_agent="researcher",
            to_agent="executor",
            handoff_kind="delegate",
            task_summary="researcher hands findings to executor",
        )
        mesedi_pkg.emit_agent_handoff(
            from_agent="executor",
            to_agent="planner",
            handoff_kind="delegate",
            task_summary="executor escalates back to planner, closes the 3-cycle",
        )

    agent_in_three_cycle_deadlock()
    mesedi.flush(timeout=5.0)

    await_failure_group(
        backend,
        failure_class="coordination_deadlock",
        signature_prefix="coordination_deadlock:executor:planner:researcher",
    )


def test_tool_failures_mcp(backend: Backend, configured_sdk):
    """Quick-wins-bundle wave, closes tool_failures.G6. The detector
    is routing-agnostic: a failing tool whose name carries the
    canonical MCP routing prefix ('mcp_<server>_<tool>') should
    produce a tool_failures failure_group the same way a
    directly-invoked tool failure does. The detector treats
    tool_call events identically regardless of how the SDK
    populated the tool_name, so routing through MCP, LangGraph,
    OpenAI-Agents, or a direct @mesedi.tool call all cluster
    cleanly under tool_failures.

    Closes the audit's 'MCP coverage claimed but not integration-
    tested' framing: the claim is now backed by a real test rather
    than just a marketing assertion. Verifies the signature carries
    the MCP-shaped tool name so dashboard clustering tells SREs
    which MCP server/tool failed, not just 'some tool failed'.
    """
    mesedi = configured_sdk

    # Python identifier rules forbid ':' or '/' so we encode the
    # MCP shape via the function name using underscores. The
    # detector uses tool_name verbatim as the failure_group
    # signature, so the cluster reads as the MCP path. Real MCP
    # routing in the SDK populates this same field (via the SDK's
    # MCP integration); the test exercises the detector's view of
    # that payload shape.
    @mesedi.tool
    def mcp_filesystem_read_file(path: str = "/dev/null"):
        raise RuntimeError("inttest mcp-routed tool failure")

    @mesedi.wrap
    def agent_calls_mcp_tool():
        try:
            mcp_filesystem_read_file(path="/etc/hosts")
        except RuntimeError:
            pass

    agent_calls_mcp_tool()
    mesedi.flush(timeout=5.0)

    # Detector should fire under the tool_failures class. Signature
    # contains the MCP-prefixed tool name so SREs see the routed-tool
    # cluster rather than a generic 'unknown tool' group.
    await_failure_group(
        backend,
        failure_class="tool_failures",
        signature_prefix="mcp_filesystem",
    )


# ──────────────────────────────────────────────────────────────────────
# Allowlist primitive, end-to-end (Allowlist.d)
# ──────────────────────────────────────────────────────────────────────

def test_allowlist_suppresses_matching_tool_failure(
    backend: Backend, configured_sdk
):
    """End-to-end test for the Allowlist primitive, using
    tool_failures as the representative consuming detector.

    Proves the full pipeline: POST /me/allowlist/tool_failures →
    store insert → CheckAllowlistMatch hot path read at execution-
    close → GroupToolFailure short-circuits → no failure_group
    created → match_count incremented for the allowlisted entry.
    The other 2 consuming detectors (crashes, validator_failures)
    are wired through the same Handlers.checkAllowlistAndMaybeSkip
    helper, so this one passing + the Go-side
    Test_AllowlistHelperWiredFromAllDetectors regression guard
    together prove the wiring works for all three. Per-detector
    trigger coverage for the other two is banked as a follow-up
    (matches the / scope-reduction pattern).

    Setup:
        - Create a tool_failures allowlist entry for the tool name
          'flaky_upstream' via POST /me/allowlist/tool_failures.
        - Emit a tool_call whose @mesedi.tool flaky_upstream raises
          (same shape as test_tool_failures above). Without the
          allowlist, this fires the detector. WITH the allowlist
          entry, the detector should short-circuit and create no
          failure_group, AND the entry's match_count should
          increment from 0 to 1.

    Assertions:
        1. POST returns the allowlist entry with match_count = 0.
        2. After the failing tool_call, NO failure_group with
           class=tool_failures appears within the polling window.
           (Default behavior would produce one; see the parallel
           test_tool_failures.)
        3. Subsequent GET /me/allowlist/tool_failures shows the
           entry's match_count is now 1 (telemetry hot path also
           wired correctly, surfaces in the dashboard editor).

    Cleanup:
        - DELETE the allowlist entry so a re-run of the test suite
          (or a later test) doesn't see the suppression. Test
          isolation discipline, every test must leave the project
          in the state it found it.

    Exercises: HandleCreateAllowlist server-side validation,
    sanitizeAllowlistKey trim path, CheckAllowlistMatch indexed
    lookup, GroupToolFailure early-return, IncrementAllowlistMatchCount
    update path, HandleListAllowlist read for telemetry assertion.
    """
    mesedi = configured_sdk

    # 1) Create the allowlist entry. allowlist_key for tool_failures
    #    is the tool name (per the Allowlist.a docstring + the
    #    dashboard editor's keyPlaceholder='my_search_tool').
    #    Tool name MUST be unique to this test, earlier tests like
    #    test_tool_failures use "flaky_upstream" and the session-
    #    scoped backend retains those groups. A shared name would
    #    false-positive the "no group appeared" assertion below.
    allowlisted_tool_name = "allowlisted_flaky_upstream_inttest"

    create_resp = requests.post(
        f"{backend.base_url}/me/allowlist/tool_failures",
        headers={"Authorization": f"Bearer {backend.api_key}"},
        json={
            "allowlist_key": allowlisted_tool_name,
            "reason": "integration-test setup",
        },
        timeout=5.0,
    )
    assert create_resp.status_code == 201, (
        f"failed to create allowlist entry: "
        f"status={create_resp.status_code} body={create_resp.text}"
    )
    created = create_resp.json()
    allowlist_id = created.get("allowlist_id")
    assert allowlist_id, f"missing allowlist_id in response: {created}"
    assert created.get("match_count") == 0, (
        f"newly-created entry should have match_count=0, got {created}"
    )

    try:
        # 2) Emit the same shape of failure as test_tool_failures,
        #    but the decorated function's own name IS the tool name
        #    (per @mesedi.tool's __name__ semantic), so naming the
        #    function the same unique string we put in the allowlist
        #    keeps the two in sync.
        @mesedi.tool
        def allowlisted_flaky_upstream_inttest():
            raise RuntimeError("inttest tool failure (allowlist suppression)")

        @mesedi.wrap
        def agent_with_failing_tool():
            try:
                allowlisted_flaky_upstream_inttest()
            except RuntimeError:
                pass

        agent_with_failing_tool()
        mesedi.flush(timeout=5.0)

        # 3) Assert NO failure_group with class=tool_failures appears
        #    FOR THIS SPECIFIC TOOL. Earlier tests in the suite
        #    (test_tool_failures, test_tool_failures_mcp) legitimately
        #    create tool_failures groups for OTHER tools; we must
        #    scope the assertion to the allowlisted tool name only.
        #    Tool_failures signatures embed the tool name as the
        #    leading segment, so a startswith("flaky_upstream") check
        #    excludes unrelated groups.
        #
        #    Poll the failure-groups REST surface for the full window,
        #    if a failure_group materializes mid-poll the assertion
        #    must catch it. We intentionally use the same polling
        #    window as await_failure_group so the test isn't faster /
        #    slower than the positive-case parallel test.
        import time

        deadline = time.monotonic() + 5.0
        seen_tool_failure = False
        while time.monotonic() < deadline:
            resp = requests.get(
                f"{backend.base_url}/failure-groups",
                headers={"Authorization": f"Bearer {backend.api_key}"},
                timeout=2.0,
            )
            if resp.status_code == 200:
                groups = resp.json().get("groups") or resp.json().get(
                    "failure_groups", []
                )
                for g in groups:
                    if g.get("failure_class") != "tool_failures":
                        continue
                    # Tool_failures signatures embed the tool name as
                    # their leading segment. Anchor on the unique
                    # allowlisted_tool_name so earlier tests'
                    # tool_failures groups for OTHER tools don't
                    # false-trigger this assertion.
                    sig = g.get("signature", "")
                    if allowlisted_tool_name in sig:
                        seen_tool_failure = True
                        break
                if seen_tool_failure:
                    break
            time.sleep(0.25)

        assert not seen_tool_failure, (
            "tool_failures failure_group was created despite an "
            "active allowlist entry for the matching tool name, "
            "allowlist short-circuit is not working."
        )

        # 4) Assert match_count incremented from 0 to 1.
        list_resp = requests.get(
            f"{backend.base_url}/me/allowlist/tool_failures",
            headers={"Authorization": f"Bearer {backend.api_key}"},
            timeout=5.0,
        )
        assert list_resp.status_code == 200, (
            f"failed to list allowlist entries: "
            f"status={list_resp.status_code} body={list_resp.text}"
        )
        entries = list_resp.json().get("entries") or []
        matched_entry = next(
            (e for e in entries if e.get("allowlist_id") == allowlist_id),
            None,
        )
        assert matched_entry is not None, (
            f"created entry not found in list: {entries}"
        )
        assert matched_entry.get("match_count") == 1, (
            f"match_count should be 1 after one suppressed failure, "
            f"got {matched_entry}"
        )

    finally:
        # 5) Cleanup so subsequent test runs / tests see a clean
        #    project state. Idempotent on the DELETE side, 404 is
        #    fine if the entry was somehow already gone.
        requests.delete(
            f"{backend.base_url}/me/allowlist/tool_failures/{allowlist_id}",
            headers={"Authorization": f"Bearer {backend.api_key}"},
            timeout=5.0,
        )


# ──────────────────────────────────────────────────────────────────────
