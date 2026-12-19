"""An upload sent again after it was saved, against the real server.

An SDK sends an upload again when it never heard the answer (the
connection dropped, or it stopped waiting just after the save). Until
batch 14 the repeat was refused by the events table's unique id with a
500, which paged the operator, and after four tries the SDK reported as
lost an upload that was saved. Now an identical resend is answered as
saved and stored once; a resend that changes an already-saved event is
refused with 409 and nothing of it is saved (owner decision, 18 December
2026).
"""

from __future__ import annotations

import json
import uuid

import requests


def _auth(backend) -> dict:
    return {"Authorization": f"Bearer {backend.api_key}", "Content-Type": "application/json"}


def test_an_identical_resend_is_saved_once_and_a_changed_one_refused(backend) -> None:
    execution_id = f"exec-{uuid.uuid4().hex[:12]}"
    resp = requests.post(f"{backend.base_url}/executions", headers=_auth(backend),
                         json={"execution_id": execution_id, "status": "started"}, timeout=5.0)
    assert resp.status_code in (200, 201), resp.text

    event = {"event_id": f"evt-{uuid.uuid4().hex[:12]}", "execution_id": execution_id,
             "event_type": "tool_call", "sequence": 1,
             "timestamp": "2026-12-18T12:00:01.000000Z",
             "payload": {"tool_name": "lookup", "return_value": "ok"}}
    body = json.dumps([event]).encode()
    for attempt in (1, 2):
        resp = requests.post(f"{backend.base_url}/events", headers=_auth(backend), data=body, timeout=10.0)
        assert resp.status_code == 200, f"send {attempt}: {resp.status_code} {resp.text}"
        assert resp.json()["accepted"] == 1, resp.text

    changed = dict(event, payload={"tool_name": "lookup", "return_value": "changed"})
    fresh = dict(event, event_id=f"evt-{uuid.uuid4().hex[:12]}", sequence=2)
    resp = requests.post(f"{backend.base_url}/events", headers=_auth(backend),
                         data=json.dumps([fresh, changed]).encode(), timeout=10.0)
    assert resp.status_code == 409, f"{resp.status_code} {resp.text}"
    assert "already saved with different content" in resp.text

    resp = requests.get(f"{backend.base_url}/executions/{execution_id}",
                        headers=_auth(backend), timeout=5.0)
    assert resp.status_code == 200, resp.text
    saved = resp.json()["events"]
    assert [e["event_id"] for e in saved] == [event["event_id"]], saved
    assert saved[0]["payload"]["return_value"] == "ok", saved


def test_a_resend_repeats_no_finding_and_an_event_without_a_time_is_the_same(backend) -> None:
    execution_id = f"exec-{uuid.uuid4().hex[:12]}"
    resp = requests.post(f"{backend.base_url}/executions", headers=_auth(backend),
                         json={"execution_id": execution_id, "status": "started"}, timeout=5.0)
    assert resp.status_code in (200, 201), resp.text
    secret = "ghp_" + "A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8"
    event = {"event_id": f"evt-{uuid.uuid4().hex[:12]}", "execution_id": execution_id,
             "event_type": "tool_call", "sequence": 1,
             "payload": {"tool_name": "deploy", "arguments": {"token": secret}}}
    body = json.dumps([event]).encode()
    for attempt in (1, 2):
        resp = requests.post(f"{backend.base_url}/events", headers=_auth(backend), data=body, timeout=10.0)
        assert resp.status_code == 200, f"send {attempt}: {resp.status_code} {resp.text}"
        assert resp.json()["accepted"] == 1, resp.text  # never the finding Mesedi wrote
    resp = requests.post(f"{backend.base_url}/events", headers=_auth(backend),
                         data=json.dumps([event, event]).encode(), timeout=10.0)
    assert resp.status_code == 200, resp.text

    resp = requests.get(f"{backend.base_url}/executions/{execution_id}", headers=_auth(backend), timeout=5.0)
    assert resp.status_code == 200, resp.text
    kinds = sorted(e["event_type"] for e in resp.json()["events"])
    assert kinds == ["dlp_scan_result", "tool_call"], kinds
    assert secret not in resp.text
