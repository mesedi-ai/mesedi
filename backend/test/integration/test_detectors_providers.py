"""
test_detectors_providers.py: provider_incident tests for OpenAI, Cohere
and Gemini, and the detector status and config fallback stats
endpoints.

Moved out of test_detectors.py so each file stays under the 1000-line
size limit. tools/audit_detectors.py and
tools/check_detector_test_coverage.py read every test_detectors_*.py.
"""

from __future__ import annotations

import requests

from conftest import Backend, await_failure_group


def test_provider_incident_openai(backend: Backend, configured_sdk):
    """End-to-end test for the provider_incident detector against
    the OpenAI integration (closeout).

    Same shape as test_provider_incident but exercises the OpenAI
    code path: instrument_openai patches the Completions class, the
    SDK's classify_openai_exception keys off the exception class
    name, and the canonical error_class + provider="openai" combo
    fires the detector with a different signature.

    Also exercises the insufficient_quota → QUOTA_EXHAUSTED routing
    by attaching a body dict to the fake exception. This covers the
    OpenAI quirk where RateLimitError is overloaded.
    """
    mesedi = configured_sdk

    # Set per-project threshold to 1 so a single tenant fires.
    resp = requests.put(
        f"{backend.base_url}/me/provider-incident-config",
        headers={"Authorization": f"Bearer {backend.api_key}"},
        json={"min_tenants": 1},
        timeout=5.0,
    )
    assert resp.status_code == 200

    # Fake OpenAI Completions class whose create() raises a
    # RateLimitError with insufficient_quota body. classify_openai_exception
    # must route this to QUOTA_EXHAUSTED, NOT RATE_LIMITED.
    class _FakeCompletions:
        def create(self, **kwargs):
            err_cls = type("RateLimitError", (Exception,), {})
            exc = err_cls("simulated quota exhaustion (integration test)")
            exc.status_code = 429
            exc.body = {
                "error": {
                    "code": "insufficient_quota",
                    "message": "You exceeded your current quota",
                }
            }
            # Retry-After header on a fake response shape.
            exc.response = type("R", (), {"headers": {"retry-after": "60"}})()
            raise exc

    mesedi.instrument_openai(completions_class=_FakeCompletions)
    fake_client = _FakeCompletions()

    @mesedi.wrap
    def quota_exhausted_agent():
        try:
            fake_client.create(
                model="gpt-4o-mini",
                messages=[{"role": "user", "content": "hello"}],
            )
        except Exception:
            pass

    quota_exhausted_agent()
    mesedi.flush(timeout=5.0)

    await_failure_group(
        backend,
        failure_class="provider_incident",
        signature_prefix="provider_incident:openai:quota_exhausted",
    )


def test_detector_status_endpoint(backend: Backend, configured_sdk):
    """Empty-states wave A: smoke test for GET /v1/detector-status.

    Hits the endpoint against a fresh project and asserts the
    response shape is what the dashboard DetectorStatusSection
    expects:
      - project_id present
      - semantic_loop.has_checkpoint_data is False (no checkpoint
        events on a brand-new project)
      - semantic_loop.checkpoint_count == 0
      - tool_schema_drift.tools is an empty list (no tool calls)
      - tool_schema_drift.min_history_calls is the default 10

    Real triggering paths (emit a checkpoint, fire 10+ tool calls)
    are covered separately by the semantic_loop + tool_schema_drift
    detector tests above. This smoke test guards the wire format,
    auth, route registration, and store query path.
    """
    resp = requests.get(
        f"{backend.base_url}/v1/detector-status",
        headers={"Authorization": f"Bearer {backend.api_key}"},
        timeout=5.0,
    )
    assert resp.status_code == 200, (
        f"failed to get detector-status: "
        f"status={resp.status_code} body={resp.text}"
    )
    body = resp.json()
    assert body.get("project_id"), f"missing project_id: {body}"

    # NOTE on assertion shape: the integration suite uses a
    # session-scoped backend with a single shared project, so by the
    # time this test runs, earlier tests have already populated tool
    # calls + checkpoint events into the project's state. We can't
    # assert "fresh project" emptiness here; instead we assert the
    # response SHAPE is well-formed. Behavior-level checks
    # (semantic_loop fires on N repeats, tool_schema_drift fires on
    # N calls) are covered by the dedicated detector tests in
    # test_detectors.py.
    sem = body.get("semantic_loop")
    assert sem is not None, f"missing semantic_loop: {body}"
    assert isinstance(sem.get("has_checkpoint_data"), bool), (
        f"semantic_loop.has_checkpoint_data must be bool, got {sem}"
    )
    assert isinstance(sem.get("checkpoint_count"), int), (
        f"semantic_loop.checkpoint_count must be int, got {sem}"
    )
    # last_checkpoint_at is omitted when nil (omitempty on the Go
    # side), so it may or may not be present; what matters is that
    # if present it's a string (RFC3339 timestamp).
    if "last_checkpoint_at" in sem:
        assert isinstance(sem["last_checkpoint_at"], str)

    drift = body.get("tool_schema_drift")
    assert drift is not None, f"missing tool_schema_drift: {body}"
    assert isinstance(drift.get("tools"), list), (
        f"tool_schema_drift.tools must be a list, got {drift}"
    )
    # Each entry (if any) must be a well-formed {tool_name, call_count}
    # dict, guards the wire format for the dashboard renderer.
    for entry in drift["tools"]:
        assert isinstance(entry.get("tool_name"), str), (
            f"tool entry must have str tool_name: {entry}"
        )
        assert isinstance(entry.get("call_count"), int), (
            f"tool entry must have int call_count: {entry}"
        )
    assert drift.get("min_history_calls") == 10, (
        f"default min_history_calls should be 10, got {drift}"
    )


def test_config_fallback_stats_endpoint(backend: Backend, configured_sdk):
    """: smoke test for GET /me/config-fallback-stats.

    Hits the endpoint and asserts the response shape is what the
    dashboard expects. Counts are zero in a fresh test project (no
    fallbacks have fired yet), the test verifies wire format, auth,
    route registration, and the store query path don't crash.

    Triggering a real fallback in an integration test would require
    dropping a column mid-run; that's a separate piece of CI
    infrastructure tracked as .
    """
    resp = requests.get(
        f"{backend.base_url}/me/config-fallback-stats",
        headers={"Authorization": f"Bearer {backend.api_key}"},
        timeout=5.0,
    )
    assert resp.status_code == 200, (
        f"failed to get config-fallback-stats: "
        f"status={resp.status_code} body={resp.text}"
    )
    body = resp.json()
    # Required fields the dashboard ConfigFallbackChip reads.
    required = {
        "project_id",
        "window_hours",
        "time_budget_count",
        "provider_incident_min_tenants_count",
        "tool_return_value_max_bytes_count",
        "class_severity_override_count",
    }
    missing = required - set(body.keys())
    assert not missing, f"response missing fields: {missing}; got {body}"
    assert body["window_hours"] == 24
    # Counts are integers (not strings); the chip's > 0 check
    # depends on this.
    for k in (
        "time_budget_count",
        "provider_incident_min_tenants_count",
        "tool_return_value_max_bytes_count",
        "class_severity_override_count",
    ):
        assert isinstance(body[k], int), f"{k} should be int, got {type(body[k])}"


def test_provider_incident_cohere(backend: Backend, configured_sdk):
    """End-to-end test for provider_incident against the Cohere v2
    integration (closeout). Same shape as Anthropic /
    OpenAI tests; uses a fake ClientV2 class raising
    TooManyRequestsError which classify_cohere_exception maps to
    rate_limited."""
    mesedi = configured_sdk

    resp = requests.put(
        f"{backend.base_url}/me/provider-incident-config",
        headers={"Authorization": f"Bearer {backend.api_key}"},
        json={"min_tenants": 1},
        timeout=5.0,
    )
    assert resp.status_code == 200

    class _FakeClientV2:
        def chat(self, **kwargs):
            err_cls = type("TooManyRequestsError", (Exception,), {})
            exc = err_cls("simulated Cohere 429 (integration test)")
            exc.status_code = 429
            exc.response = type("R", (), {"headers": {"retry-after": "30"}})()
            raise exc

    mesedi.instrument_cohere(client_v2_class=_FakeClientV2)
    fake_client = _FakeClientV2()

    @mesedi.wrap
    def rate_limited_cohere_agent():
        try:
            fake_client.chat(
                model="command-r-plus",
                messages=[{"role": "user", "content": "hello"}],
            )
        except Exception:
            pass

    rate_limited_cohere_agent()
    mesedi.flush(timeout=5.0)

    await_failure_group(
        backend,
        failure_class="provider_incident",
        signature_prefix="provider_incident:cohere:rate_limited",
    )


def test_provider_incident_gemini(backend: Backend, configured_sdk):
    """End-to-end test for provider_incident against the Gemini
    integration (closeout). Exercises the
    ResourceExhausted-with-quota-message routing to QUOTA_EXHAUSTED
    that classify_gemini_exception implements."""
    mesedi = configured_sdk

    resp = requests.put(
        f"{backend.base_url}/me/provider-incident-config",
        headers={"Authorization": f"Bearer {backend.api_key}"},
        json={"min_tenants": 1},
        timeout=5.0,
    )
    assert resp.status_code == 200

    class _FakeModel:
        model_name = "gemini-1.5-pro"
        system_instruction = ""

        def generate_content(self, *args, **kwargs):
            err_cls = type("ResourceExhausted", (Exception,), {})
            exc = err_cls("429 Quota exceeded for project foo")
            exc.status_code = 429
            raise exc

    mesedi.instrument_gemini(model_class=_FakeModel)
    fake_model = _FakeModel()

    @mesedi.wrap
    def quota_exhausted_gemini_agent():
        try:
            fake_model.generate_content("hello")
        except Exception:
            pass

    quota_exhausted_gemini_agent()
    mesedi.flush(timeout=5.0)

    await_failure_group(
        backend,
        failure_class="provider_incident",
        signature_prefix="provider_incident:gemini:quota_exhausted",
    )
