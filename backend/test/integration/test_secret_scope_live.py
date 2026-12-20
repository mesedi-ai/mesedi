"""No secret is stored anywhere in a run, on the real server (outside review
round 5, finding N13, 1 December 2026).

The reviewer ran a tool returning a GitHub token and an Anthropic key
against the released backend: return_value was stored redacted and
result_summary, beside it, held both keys in clear, while the
data_leakage alert said a secret had been removed. These tests export the
run from the real binary and assert that Mesedi's redactor finds no
secret anywhere in the file: once for reports from this SDK, which cleans every value
before signing, and once for reports sent as an older SDK sends them,
unredacted, in report kinds the server did not scan before.
"""

from __future__ import annotations

import base64
import json
import time
import uuid

import requests

from conftest import Backend

GITHUB = "gh" + "p_" + "a" * 36
ANTHROPIC = "sk-" + "ant-" + "api03-" + "A" * 95
AWS = "AKIA" + "ABCDEFGHIJKLMNOP"


def _auth(backend: Backend) -> dict:
    return {"Authorization": f"Bearer {backend.api_key}"}


def _rule_matches(text: str) -> list:
    """The secret rules Mesedi's own redactor finds in text. The raw rule
    patterns are not enough on their own: they also match inside values
    that hold no secret, such as 16 digits in a row inside a SHA-256
    fingerprint, which the redactor rightly leaves alone; the raw
    patterns made these tests fail about one run in four."""
    from mesedi._redact import redact_text

    return redact_text(text)[1]


def _export_text(backend: Backend, execution_id: str) -> str:
    """The run file, with every report's payload decoded, as one text."""
    body = {}
    for _ in range(25):
        r = requests.get(f"{backend.base_url}/executions/{execution_id}/export", headers=_auth(backend), timeout=5.0)
        assert r.status_code == 200, r.text
        body = r.json()
        if body.get("events"):
            break
        time.sleep(0.2)
    decoded = [base64.b64decode(e["payload_b64"]).decode() for e in body.get("events") or []]
    assert decoded, f"the run file holds no reports: {body}"
    return json.dumps(body) + "\n" + "\n".join(decoded)


def test_the_reviewers_tool_answer_is_stored_with_no_secret(backend: Backend, configured_sdk):
    mesedi = configured_sdk
    holder = {}

    @mesedi.tool
    def fetch_config():
        return {"db": "ok", "token": GITHUB, "note": "anthropic key is " + ANTHROPIC}

    @mesedi.wrap
    def agent():
        from mesedi._context import current_execution_context

        holder["id"] = current_execution_context().execution_id
        fetch_config()

    agent()
    mesedi.flush(timeout=5.0)
    text = _export_text(backend, holder["id"])
    assert _rule_matches(text) == [], text[:2000]
    assert "[REDACTED:github_personal_token]" in text


def test_an_older_sdks_unredacted_reports_are_stored_with_no_secret(backend: Backend):
    """Sent as an SDK before 0.12.0 sends them: secrets in clear, in a
    tool's result_summary and in report kinds the server did not scan
    before 1 December 2026."""
    execution_id = f"exec-{uuid.uuid4().hex[:12]}"
    r = requests.post(f"{backend.base_url}/executions", headers=_auth(backend),
                      json={"execution_id": execution_id, "status": "started"}, timeout=5.0)
    assert r.status_code in (200, 201), r.text
    batch = [
        {"event_type": "tool_call", "payload": {"tool_name": "fetch_config", "status": "ok",
                                                 "result_summary": "{'token': '" + GITHUB + "'}"}},
        {"event_type": "memory_operation", "payload": {"operation": "write", "key": "notes",
                                                        "value": {"text": "the key is " + AWS}}},
        {"event_type": "checkpoint", "payload": {"node": "plan", "state": {"creds": [ANTHROPIC]}}},
        # A secret used as a field name: until 3 December 2026 the alert
        # listed it as sent (outside review round 6, N20).
        {"event_type": "tool_call", "payload": {"tool_name": "k", "status": "ok", GITHUB.replace("a", "e"): "value"}},
    ]
    for i, e in enumerate(batch, start=1):
        e.update({"event_id": f"evt-{uuid.uuid4().hex[:12]}", "execution_id": execution_id, "sequence": i})
    r = requests.post(f"{backend.base_url}/events", headers=_auth(backend), json=batch, timeout=5.0)
    assert r.status_code in (200, 201, 202), r.text
    text = _export_text(backend, execution_id)
    assert _rule_matches(text) == [], text[:2000]
    for rule in ("github_personal_token", "aws_access_key", "anthropic_api_key"):
        assert f"[REDACTED:{rule}]" in text, rule


def test_a_runs_own_record_is_stored_with_no_secret(backend: Backend):
    """tenant_id and the run's input and output summaries are text a client
    writes outside any report; Mesedi's own curl tool fills the summaries
    with prompt previews (outside review round 6, N24)."""
    execution_id = f"exec-{uuid.uuid4().hex[:12]}"
    r = requests.post(f"{backend.base_url}/executions", headers=_auth(backend), timeout=5.0,
                      json={"execution_id": execution_id, "status": "started",
                            "tenant_id": "customer " + GITHUB, "input_summary": "prompt " + AWS})
    assert r.status_code in (200, 201), r.text
    # A crash signature with a key in it, as Mesedi's curl tool used to
    # send (outside review round 7, N26).
    r = requests.patch(f"{backend.base_url}/executions/{execution_id}", headers=_auth(backend), timeout=5.0,
                       json={"status": "crashed", "output_summary": "answer " + ANTHROPIC,
                             "crash_signature": "connection_error: url /v1?key=" + GITHUB})
    assert r.status_code == 200, r.text
    detail = requests.get(f"{backend.base_url}/executions/{execution_id}", headers=_auth(backend), timeout=5.0)
    assert detail.status_code == 200, detail.text
    assert _rule_matches(detail.text) == [], detail.text[:2000]
    assert "[REDACTED:" in detail.text
    groups = requests.get(f"{backend.base_url}/failure-groups?limit=50", headers=_auth(backend), timeout=5.0)
    assert groups.status_code == 200, groups.text
    assert _rule_matches(groups.text) == [], groups.text[:2000]
    runs = requests.get(f"{backend.base_url}/executions?limit=20", headers=_auth(backend), timeout=5.0)
    assert runs.status_code == 200, runs.text
    assert _rule_matches(runs.text) == [], runs.text[:2000]
