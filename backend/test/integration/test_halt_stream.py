"""Stopping a running agent, against the real server.

The agent's SDK listens on the run's halt stream with the send-only
key; a person stops the run with the admin key; the agent stops at its
next checkpoint and the run is recorded as halted. Before this was
tested end to end, a request-logging wrapper on every private route
made the halt stream answer "streaming unsupported", and no agent could
be stopped.
"""

from __future__ import annotations

import threading
import time

import requests

import mesedi
from mesedi._context import current_execution_context


def _auth(key: str) -> dict:
    return {"Authorization": f"Bearer {key}", "Content-Type": "application/json"}


def test_a_person_stops_a_running_agent(fresh_project) -> None:
    backend, _ = fresh_project
    seen: dict = {}
    stop_answer: dict = {}

    def stop_when_listening() -> None:
        # The SDK opens the stream on its own thread; until it has
        # subscribed, the stop answers 404 "no active halt-stream
        # subscribers". Retry until it is answered or the time is up.
        deadline = time.monotonic() + 20
        while time.monotonic() < deadline and "run" not in seen:
            time.sleep(0.05)
        while time.monotonic() < deadline:
            resp = requests.post(f"{backend.base_url}/executions/{seen['run']}/halt",
                                 headers=_auth(backend.api_key), json={"reason": "stopped by a person"},
                                 timeout=5.0)
            stop_answer["status"], stop_answer["body"] = resp.status_code, resp.text
            if resp.status_code == 200:
                return
            time.sleep(0.2)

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

    stopper = threading.Thread(target=stop_when_listening)
    stopper.start()
    started = time.monotonic()
    result = agent()
    elapsed = time.monotonic() - started
    stopper.join(timeout=25)
    mesedi.flush()

    assert stop_answer.get("status") == 200, stop_answer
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
