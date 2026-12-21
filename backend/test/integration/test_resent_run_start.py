"""A run's start sent again, against the real server.

Until batch 14 a second start of one run id was a server error, which
paged the operator, and the SDK tried three more times. Now it follows
the rules of a resent event (owner decision, 18 December 2026): an
identical start is answered as started and a changed one is refused with
409 and changes nothing. Run ids are unique within a project (owner
decision, 20 December 2026), so another project's start under the same id
starts that project's own run and changes nothing of the first.
"""

from __future__ import annotations

import uuid

import requests

from conftest import _signup_test_project


def _auth(key: str) -> dict:
    return {"Authorization": f"Bearer {key}", "Content-Type": "application/json"}


def test_a_resent_run_start_follows_the_event_rules(backend) -> None:
    run = f"exec-{uuid.uuid4().hex}"
    start = {"execution_id": run, "status": "started", "sdk_version": "1.0",
             "started_at": "2026-12-18T12:00:00Z"}
    for _ in range(2):
        resp = requests.post(f"{backend.base_url}/executions", headers=_auth(backend.api_key),
                             json=start, timeout=5.0)
        assert resp.status_code == 200, resp.text

    changed = dict(start, sdk_version="2.0")
    resp = requests.post(f"{backend.base_url}/executions", headers=_auth(backend.api_key),
                         json=changed, timeout=5.0)
    assert resp.status_code == 409, resp.text
    assert "already started with different content" in resp.text

    _, other_key, _ = _signup_test_project(backend.base_url)
    theirs = dict(start, sdk_version="9.9")
    resp = requests.post(f"{backend.base_url}/executions", headers=_auth(other_key),
                         json=theirs, timeout=5.0)
    assert resp.status_code == 200, resp.text
    resp = requests.get(f"{backend.base_url}/executions/{run}", headers=_auth(other_key), timeout=5.0)
    assert resp.status_code == 200, resp.text
    assert resp.json()["execution"]["sdk_version"] == "9.9"

    resp = requests.get(f"{backend.base_url}/executions/{run}", headers=_auth(backend.api_key), timeout=5.0)
    assert resp.status_code == 200, resp.text
    assert resp.json()["execution"]["sdk_version"] == "1.0"
