"""An upload writes only into its own project's runs, against the real server.

Until batch 14 an upload made with one project's key could add events to
another project's run, and the owner saw them in their own record (found
18 December 2026). Now each such event is refused, with the same reason
whether the run is another project's or does not exist, and the rest of
the upload is saved (owner decision, 18 December 2026).
"""

from __future__ import annotations

import json
import uuid

import requests

from conftest import _signup_test_project

REASON = "its execution_id does not name a run of this project"


def _auth(key: str) -> dict:
    return {"Authorization": f"Bearer {key}", "Content-Type": "application/json"}


def _event(execution_id: str, seq: int, note: str) -> dict:
    return {"event_id": f"evt-{uuid.uuid4().hex[:12]}", "execution_id": execution_id,
            "event_type": "tool_call", "sequence": seq,
            "timestamp": "2026-12-18T12:00:01Z",
            "payload": {"tool_name": "lookup", "return_value": note}}


def test_another_projects_key_cannot_write_into_a_run(backend) -> None:
    _, other_key, _ = _signup_test_project(backend.base_url)
    run = f"exec-{uuid.uuid4().hex[:12]}"
    resp = requests.post(f"{backend.base_url}/executions", headers=_auth(backend.api_key),
                         json={"execution_id": run, "status": "started"}, timeout=5.0)
    assert resp.status_code in (200, 201), resp.text

    planted = _event(run, 7, "planted by another project")
    resp = requests.post(f"{backend.base_url}/events", headers=_auth(other_key),
                         data=json.dumps([planted]), timeout=10.0)
    assert resp.status_code == 200, resp.text
    body = resp.json()
    assert body["accepted"] == 0 and body["rejected"] == 1, body
    assert body["refused"] == [{"event_id": planted["event_id"], "reason": REASON}], body

    own = _event(run, 1, "ok")
    missing = _event(f"exec-{uuid.uuid4().hex[:12]}", 1, "no such run")
    resp = requests.post(f"{backend.base_url}/events", headers=_auth(backend.api_key),
                         data=json.dumps([own, missing]), timeout=10.0)
    assert resp.status_code == 200, resp.text
    body = resp.json()
    assert body["accepted"] == 1 and body["refused"] == [{"event_id": missing["event_id"], "reason": REASON}], body

    resp = requests.get(f"{backend.base_url}/executions/{run}", headers=_auth(backend.api_key), timeout=5.0)
    assert resp.status_code == 200, resp.text
    assert [e["event_id"] for e in resp.json()["events"]] == [own["event_id"]]


def test_an_id_another_project_uses_is_saved_in_each_project(backend) -> None:
    """Event ids are unique within a project (owner decision, 20 December
    2026). An id another project already uses is a new event of this
    project, saved with the rest of its upload, and neither project sees
    the other's event."""
    _, other_key, _ = _signup_test_project(backend.base_url)
    mine = f"exec-{uuid.uuid4().hex}"
    theirs = f"exec-{uuid.uuid4().hex}"
    for key, run in ((backend.api_key, mine), (other_key, theirs)):
        resp = requests.post(f"{backend.base_url}/executions", headers=_auth(key),
                             json={"execution_id": run, "status": "started"}, timeout=5.0)
        assert resp.status_code in (200, 201), resp.text

    shared = _event(mine, 1, "first")
    resp = requests.post(f"{backend.base_url}/events", headers=_auth(backend.api_key),
                         data=json.dumps([shared]), timeout=10.0)
    assert resp.status_code == 200 and resp.json()["accepted"] == 1, resp.text

    same_id = dict(_event(theirs, 1, "second"), event_id=shared["event_id"])
    own = _event(theirs, 2, "theirs")
    resp = requests.post(f"{backend.base_url}/events", headers=_auth(other_key),
                         data=json.dumps([own, same_id]), timeout=10.0)
    assert resp.status_code == 200, resp.text
    body = resp.json()
    assert body["accepted"] == 2 and body["rejected"] == 0, body

    resp = requests.get(f"{backend.base_url}/executions/{mine}", headers=_auth(backend.api_key), timeout=5.0)
    assert [e["payload"]["return_value"] for e in resp.json()["events"]] == ["first"]
    resp = requests.get(f"{backend.base_url}/executions/{theirs}", headers=_auth(other_key), timeout=5.0)
    assert sorted(e["payload"]["return_value"] for e in resp.json()["events"]) == ["second", "theirs"]
