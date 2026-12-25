"""Stopping a running agent, against the real server.

The agent's SDK listens on the run's halt stream with the send-only
key; a person stops the run with the admin key; the agent stops at its
next checkpoint and the run is recorded as halted. Before this was
tested end to end, a request-logging wrapper on every private route
made the halt stream answer "streaming unsupported", and no agent could
be stopped.

A stop is kept on the run until the run ends. So the person's stop is
answered 200 when the agent's listener was open on the server at that
moment and 202 when it was not yet, and either way the agent stops; and
a stop sent while no listener is connected reaches the stream that
connects afterwards.
"""

from __future__ import annotations

import threading
import time
import uuid

import requests

import mesedi
from mesedi._context import current_execution_context


def _auth(key: str) -> dict:
    return {"Authorization": f"Bearer {key}", "Content-Type": "application/json"}


def test_a_person_stops_a_running_agent(fresh_project) -> None:
    backend, _ = fresh_project
    seen: dict = {}
    stop_answer: dict = {}

    def stop_once_the_run_is_saved() -> None:
        # The SDK sends the run's start from a queue; until the server
        # has saved it, the stop answers 404 as for any run the project
        # does not have. Send the stop again while that is the answer,
        # and once only after that: the stop is kept, so it does not
        # matter whether the listener has connected yet.
        deadline = time.monotonic() + 20
        while time.monotonic() < deadline and "run" not in seen:
            time.sleep(0.05)
        while time.monotonic() < deadline:
            resp = requests.post(f"{backend.base_url}/executions/{seen['run']}/halt",
                                 headers=_auth(backend.api_key), json={"reason": "stopped by a person"},
                                 timeout=5.0)
            stop_answer["status"], stop_answer["body"] = resp.status_code, resp.text
            if resp.status_code != 404:
                return
            time.sleep(0.05)

    @mesedi.wrap(budget=mesedi.Budget(max_wall_clock_seconds=60))
    def agent() -> int:
        seen["run"] = current_execution_context().execution_id
        steps = 0
        started = time.monotonic()
        while time.monotonic() - started < 30:
            mesedi.checkpoint("step", n=steps)
            steps += 1
            time.sleep(0.1)
        return steps

    stopper = threading.Thread(target=stop_once_the_run_is_saved)
    stopper.start()
    started = time.monotonic()
    result = agent()
    elapsed = time.monotonic() - started
    stopper.join(timeout=25)
    mesedi.flush()

    assert stop_answer.get("status") in (200, 202), stop_answer
    assert result is None, f"the agent ran to the end ({result} steps) instead of stopping"
    assert elapsed < 25, f"the agent took {elapsed:.1f}s to stop"

    deadline = time.monotonic() + 10
    status = ""
    while time.monotonic() < deadline:
        resp = requests.get(f"{backend.base_url}/executions/{seen['run']}", headers=_auth(backend.api_key), timeout=5.0)
        assert resp.status_code == 200, resp.text
        status = resp.json().get("execution", resp.json()).get("status", "")
        if status == "halted":
            break
        time.sleep(0.2)
    assert status == "halted", f"run status {status!r}, want 'halted'"
    # The run's record says the stop was asked and reached a listener.
    stop = resp.json().get("stop")
    assert stop is not None, resp.text
    assert stop["reason"] == "stopped by a person"
    assert stop["delivered"] is True and stop["waiting"] is False, stop
    assert stop["delivered_at"] >= stop["requested_at"], stop


def _stream_lines(base_url: str, key: str, run: str, wanted: int) -> list:
    """Open the run's stop stream and return its first non-empty lines,
    as many as wanted, or fewer if the stream sends no more within 3
    seconds."""
    lines: list = []
    try:
        with requests.get(f"{base_url}/executions/{run}/halt-stream", headers=_auth(key),
                          stream=True, timeout=(5.0, 3.0)) as resp:
            assert resp.status_code == 200, resp.text
            for raw in resp.iter_lines():
                if raw:
                    lines.append(raw.decode())
                if len(lines) >= wanted:
                    break
    except (requests.exceptions.ConnectionError, requests.exceptions.ReadTimeout):
        pass  # nothing more came within the wait
    return lines


def test_a_stop_sent_with_no_listener_is_kept_for_the_one_that_connects(fresh_project) -> None:
    backend, _ = fresh_project
    run = f"exec-{uuid.uuid4().hex}"
    resp = requests.post(f"{backend.base_url}/executions", headers=_auth(backend.send_key),
                         json={"execution_id": run, "status": "started", "sdk_version": "1.0",
                               "started_at": "2026-12-23T12:00:00Z"}, timeout=5.0)
    assert resp.status_code == 200, resp.text

    # No stream is open for the run: the stop is accepted and kept.
    resp = requests.post(f"{backend.base_url}/executions/{run}/halt", headers=_auth(backend.api_key),
                         json={"reason": "stopped while nobody listened"}, timeout=5.0)
    assert resp.status_code == 202, resp.text
    answer = resp.json()
    assert answer["ok"] is True and answer["kept"] is True and answer["delivered"] is False, answer
    assert answer["notified"] == 0 and answer["reason"] == "stopped while nobody listened", answer

    resp = requests.get(f"{backend.base_url}/executions/{run}", headers=_auth(backend.api_key), timeout=5.0)
    assert resp.status_code == 200, resp.text
    waiting = resp.json()["stop"]
    assert waiting["waiting"] is True and waiting["delivered"] is False, waiting
    assert "delivered_at" not in waiting, waiting

    # The stream that connects afterwards, with the agent's send-only
    # key, is sent the stop right after its first line; so is the next.
    for _ in range(2):
        assert _stream_lines(backend.base_url, backend.send_key, run, 3) == [
            f": subscribed execution={run}",
            "event: halt",
            'data: {"reason":"stopped while nobody listened"}',
        ]
    resp = requests.get(f"{backend.base_url}/executions/{run}", headers=_auth(backend.api_key), timeout=5.0)
    delivered = resp.json()["stop"]
    assert delivered["delivered"] is True and delivered["waiting"] is False, delivered
    assert delivered["requested_at"] == waiting["requested_at"], (waiting, delivered)

    # Once the run has ended the stop is no longer sent, a new stop is
    # refused as too late, and the record keeps what happened.
    resp = requests.patch(f"{backend.base_url}/executions/{run}", headers=_auth(backend.send_key),
                          json={"status": "completed", "ended_at": "2026-12-23T12:05:00Z"}, timeout=30.0)
    assert resp.status_code == 200, resp.text
    assert _stream_lines(backend.base_url, backend.send_key, run, 3) == [f": subscribed execution={run}"]
    resp = requests.post(f"{backend.base_url}/executions/{run}/halt", headers=_auth(backend.api_key),
                         json={"reason": "too late"}, timeout=5.0)
    assert resp.status_code == 409, resp.text
    assert resp.json()["kept"] is False and resp.json()["delivered"] is False, resp.text
    resp = requests.get(f"{backend.base_url}/executions/{run}", headers=_auth(backend.api_key), timeout=5.0)
    after = resp.json()["stop"]
    assert after["reason"] == "stopped while nobody listened" and after["waiting"] is False, after
    assert after["delivered_at"] == delivered["delivered_at"], (delivered, after)
