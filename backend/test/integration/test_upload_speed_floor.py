"""
test_upload_speed_floor.py: the optional upload speed floor against the
real server.

The floor is off unless the server's operator sets
MESEDI_MIN_UPLOAD_KB_PER_SEC or a project sets
requests.min_upload_kb_per_s; the stricter applies. A body slower than
the floor, after 10 seconds of grace, is refused with 408. Each test
runs in its own project, so a changed setting does not leak into other
tests. The stalled-body test waits out the real grace, so it takes about
ten seconds.
"""

from __future__ import annotations

import os
import socket
import time
import uuid
from urllib.parse import urlparse

import pytest
import requests


def _set_floor(backend, value: int) -> None:
    resp = requests.put(
        f"{backend.base_url}/me/detector-thresholds/requests/min_upload_kb_per_s",
        headers={"Authorization": f"Bearer {backend.api_key}"},
        json={"value": value},
        timeout=5.0,
    )
    assert resp.status_code == 200, f"set min_upload_kb_per_s={value}: {resp.status_code} {resp.text}"


def _stalled_post(backend, wait_s: float) -> tuple:
    """Send headers and one byte of a 10-byte body, then nothing, and
    return (status line, seconds until the server answered)."""
    url = urlparse(backend.base_url)
    with socket.create_connection((url.hostname, url.port), timeout=wait_s + 10) as s:
        head = (f"POST /events HTTP/1.1\r\nHost: {url.hostname}\r\n"
                f"Authorization: Bearer {backend.api_key}\r\n"
                "Content-Type: application/json\r\nContent-Length: 10\r\n\r\n[")
        start = time.monotonic()
        s.sendall(head.encode())
        s.settimeout(wait_s)
        try:
            first = s.recv(4096).decode(errors="replace")
        except socket.timeout:
            return "", time.monotonic() - start
        return first.split("\r\n", 1)[0], time.monotonic() - start


def test_the_floor_is_off_unless_set(fresh_project):
    """With no operator floor and no project floor, a stalled body is
    still waited for past the grace, as before."""
    if os.environ.get("MESEDI_MIN_UPLOAD_KB_PER_SEC"):
        pytest.skip("this run sets an operator floor")
    backend, _ = fresh_project
    status, took = _stalled_post(backend, wait_s=13.0)
    assert status == "", f"answered {status!r} after {took:.1f}s with no floor set"


def test_a_project_floor_refuses_a_stalled_body_with_408(fresh_project):
    backend, _ = fresh_project
    _set_floor(backend, 1)
    status, took = _stalled_post(backend, wait_s=20.0)
    assert status.startswith("HTTP/1.1 408"), f"got {status!r} after {took:.1f}s"
    assert 9.0 <= took <= 15.0, f"answered after {took:.1f}s; the grace is 10 seconds"


def test_an_sdk_upload_lands_in_full_with_a_floor_set(fresh_project):
    backend, sdk = fresh_project
    _set_floor(backend, 16)
    before = sdk.stats()
    marker = uuid.uuid4().hex

    @sdk.wrap
    def agent() -> str:
        return marker

    assert agent() == marker
    assert sdk.flush(timeout=10.0)
    after = sdk.stats()
    assert after.delivered > before.delivered, (before, after)
    assert after.rejected == before.rejected and after.lost == before.lost, (before, after)
