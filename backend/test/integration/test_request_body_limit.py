"""
test_request_body_limit.py: the request size limit against the real server.

Every request body is limited after decompression: 8 MB by default for
requests with a key (a project can lower it, or raise it up to the
server's ceiling, with requests.body_limit_mb), 1 MB for sign-up and
sign-in. The SDK splits an
event upload to stay under the limit, so a batch over 8 MB still lands
in full. Each test runs in its own project, so a changed setting does
not leak into other tests.
"""

from __future__ import annotations

import uuid

import pytest
import requests

NINE_MB = 9 * 1024 * 1024


def _auth(backend) -> dict:
    return {"Authorization": f"Bearer {backend.api_key}", "Content-Type": "application/json"}


def _set_limit(backend, value: int) -> None:
    resp = requests.put(
        f"{backend.base_url}/me/detector-thresholds/requests/body_limit_mb",
        headers={"Authorization": f"Bearer {backend.api_key}"},
        json={"value": value},
        timeout=5.0,
    )
    assert resp.status_code == 200, f"set body_limit_mb={value}: {resp.status_code} {resp.text}"


def test_an_upload_over_8_mb_is_refused_with_413(fresh_project):
    backend, _ = fresh_project
    resp = requests.post(f"{backend.base_url}/events", headers=_auth(backend),
                         data=b"[" + b" " * NINE_MB + b"]", timeout=30.0)
    assert resp.status_code == 413, resp.text[:300]
    assert "8 MB" in resp.text and "requests.body_limit_mb" in resp.text


def test_a_small_compressed_upload_that_unpacks_past_8_mb_is_refused(fresh_project):
    zstandard = pytest.importorskip("zstandard")
    backend, _ = fresh_project
    body = zstandard.ZstdCompressor().compress(b"[" + b" " * NINE_MB + b"]")
    assert len(body) < 1024 * 1024
    resp = requests.post(f"{backend.base_url}/events",
                         headers={**_auth(backend), "Content-Encoding": "zstd"},
                         data=body, timeout=30.0)
    assert resp.status_code == 413, resp.text[:300]


def test_a_project_chooses_its_limit_up_to_the_ceiling(fresh_project):
    # The server's ceiling is 8 MB unless the operator changes it
    # (MESEDI_MAX_BODY_MB). A value above it is refused when saved; 0
    # means as large as the ceiling allows, so 9 MB is still refused; a
    # lower value applies.
    backend, _ = fresh_project
    resp = requests.put(
        f"{backend.base_url}/me/detector-thresholds/requests/body_limit_mb",
        headers={"Authorization": f"Bearer {backend.api_key}"},
        json={"value": 16},
        timeout=5.0,
    )
    assert resp.status_code == 400 and "MESEDI_MAX_BODY_MB" in resp.text, resp.text[:300]
    oversize = b"[" + b" " * NINE_MB + b"]"
    _set_limit(backend, 0)
    resp = requests.post(f"{backend.base_url}/events", headers=_auth(backend),
                         data=oversize, timeout=60.0)
    assert resp.status_code == 413 and "8 MB" in resp.text, resp.text[:300]
    _set_limit(backend, 1)
    resp = requests.post(f"{backend.base_url}/events", headers=_auth(backend),
                         data=b"[" + b" " * (2 * 1024 * 1024) + b"]", timeout=30.0)
    assert resp.status_code == 413 and "1 MB" in resp.text, resp.text[:300]


def test_sign_up_is_limited_to_1_mb(backend):
    resp = requests.post(f"{backend.base_url}/signup",
                         headers={"Content-Type": "application/json"},
                         data=b'{"pad":"' + b"x" * (2 * 1024 * 1024) + b'"}', timeout=30.0)
    assert resp.status_code == 413, resp.text[:300]
    assert "1 MB" in resp.text


def test_the_sdk_splits_a_batch_over_8_mb_and_every_event_lands(fresh_project):
    # Imported here, as the other live tests do, so collecting the suite
    # does not need the SDK on the path.
    from mesedi.client import MesediClient
    from mesedi.events import Event, Execution

    backend, _ = fresh_project
    client = MesediClient(api_key=backend.send_key, base_url=backend.base_url, timeout=60.0)
    try:
        run_id = f"exec_split_{uuid.uuid4().hex[:12]}"
        client.create_execution(Execution(execution_id=run_id))
        # 300 events of about 30 KB each, just under the per-event cap:
        # about 9 MB in one call, so the SDK must split it.
        events = [
            Event(event_id=f"{run_id}_e{n}", execution_id=run_id, event_type="checkpoint",
                  sequence=n, payload={"name": "step", "pad": "a" * 30_000})
            for n in range(1, 301)
        ]
        reply = client.send_events(events)
    finally:
        client.close()
    assert reply["accepted"] == 300 and reply["rejected"] == 0, reply
    resp = requests.get(f"{backend.base_url}/executions/{run_id}",
                        headers={"Authorization": f"Bearer {backend.api_key}"}, timeout=30.0)
    assert resp.status_code == 200, resp.text[:300]
    landed = [e for e in resp.json()["events"] if e["event_type"] == "checkpoint"]
    assert len(landed) == 300
