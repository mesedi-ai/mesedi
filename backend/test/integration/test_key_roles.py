"""Key roles against the real server.

Signup returns a send-only key for the agent and an admin key for the
person. The send-only key sends runs and events and can do nothing
else; a change that weakens monitoring needs a signed-in person unless
the server or the project allows API keys to make it. This suite runs
the server with MESEDI_API_KEYS_MAY_WEAKEN=1, so a project that turns
the setting off shows the project's choice winning over the server's.
"""

from __future__ import annotations

import uuid

import requests


def _auth(key: str) -> dict:
    return {"Authorization": f"Bearer {key}", "Content-Type": "application/json"}


def test_the_send_only_key_sends_and_cannot_read(fresh_project) -> None:
    backend, _ = fresh_project
    run = f"exec-{uuid.uuid4().hex[:12]}"
    resp = requests.post(f"{backend.base_url}/executions", headers=_auth(backend.send_key),
                         json={"execution_id": run, "status": "started"}, timeout=5.0)
    assert resp.status_code in (200, 201), resp.text

    resp = requests.get(f"{backend.base_url}/executions/{run}", headers=_auth(backend.send_key), timeout=5.0)
    assert resp.status_code == 403, resp.text
    assert "send-only API key" in resp.text

    resp = requests.put(f"{backend.base_url}/me/retention", headers=_auth(backend.send_key),
                        json={"retention_days": 1}, timeout=5.0)
    assert resp.status_code == 403, resp.text

    resp = requests.get(f"{backend.base_url}/executions/{run}", headers=_auth(backend.api_key), timeout=5.0)
    assert resp.status_code == 200, resp.text


def test_a_project_that_turns_it_off_refuses_weakening_by_api_key(fresh_project) -> None:
    backend, _ = fresh_project
    pin = f"{backend.base_url}/me/tool-pins/lookup/description"
    resp = requests.put(pin, headers=_auth(backend.api_key), json={"pinned_hash": "a" * 64}, timeout=5.0)
    assert resp.status_code == 200, resp.text

    resp = requests.put(f"{backend.base_url}/me/api-key-policy", headers=_auth(backend.api_key),
                        json={"may_weaken_monitoring": False}, timeout=5.0)
    assert resp.status_code == 200, resp.text
    assert resp.json()["may_weaken_monitoring"] is False and resp.json()["server_default"] is True

    resp = requests.delete(pin, headers=_auth(backend.api_key), timeout=5.0)
    assert resp.status_code == 403, resp.text
    assert "weakens monitoring" in resp.text

    resp = requests.put(f"{backend.base_url}/me/api-key-policy", headers=_auth(backend.api_key),
                        json={"may_weaken_monitoring": True}, timeout=5.0)
    assert resp.status_code == 403, resp.text
    assert "signed in" in resp.text
