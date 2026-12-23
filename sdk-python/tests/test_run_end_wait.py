"""The wait at the end of a run.

The server answers a run end (the PATCH /executions/{id} with a final
status) after its checks of the run finish, and the SDK waits for that
answer. The rules, the same in both SDKs:

  - by default nothing changes: the SDK waits, and sends no Prefer
    header;
  - with ``wait_for_checks=False`` the SDK sends ``Prefer:
    respond-async`` on run ends, and on nothing else, so the server
    answers as soon as the run is saved;
  - when every attempt at a run end was sent and went unanswered for
    the whole wait, the warning says so, and does not say the send
    failed: the run may already be saved and still being checked.
    Until 0.15.0 that case read "failed after 4 attempts: timed out"
    while the server had answered 200 each time, too late to be heard;
  - an answer with ``checks_finished`` and one without (an older
    server) are both accepted;
  - when a run end the SDK waited for is answered with
    ``"checks_finished": false``, one info line says the run was saved
    and its checks had not finished. Nothing is said for true, for an
    answer without the key, or when the wait is off.

Twin of sdk-typescript/src/run_end_wait.test.ts.
"""

from __future__ import annotations

import importlib
import json
import logging
from typing import Any, Callable, Dict, List, Optional

import httpx
import pytest

from mesedi._shipper import EventShipper, note_checks_not_finished, update_execution_description
from mesedi.client import MesediClient
from mesedi.events import Event, Execution, Status, is_run_end

client_module = importlib.import_module("mesedi.client")
wrap_module = importlib.import_module("mesedi.wrap")
observe_module = importlib.import_module("mesedi.observe")

RUN_END_STATUSES = ["completed", "crashed", "halted", "timeout", "validation_failed"]


def _event(run: str = "exec-wait-test") -> Event:
    return Event(
        event_id=f"{run}-e1",
        execution_id=run,
        event_type="llm_call",
        sequence=1,
        payload={"note": "run end wait fixture"},
    )


def _ended(status: str = Status.COMPLETED, run: str = "exec-wait-test") -> Execution:
    return Execution(execution_id=run, status=status, duration_ms=5, ended_at="2026-12-22T00:00:00Z")


class _Seen:
    """What each request carried: method, path and its Prefer header
    (None when it had none)."""

    def __init__(self, answer: Optional[Callable[[httpx.Request], httpx.Response]] = None) -> None:
        self.requests: List[Dict[str, Any]] = []
        self._answer = answer or (lambda request: httpx.Response(200, json={"ok": True}))

    def __call__(self, request: httpx.Request) -> httpx.Response:
        self.requests.append({
            "method": request.method,
            "path": request.url.path,
            "prefer": request.headers.get("Prefer"),
        })
        return self._answer(request)

    def prefer_of(self, method: str, path_start: str) -> List[Optional[str]]:
        return [
            r["prefer"] for r in self.requests
            if r["method"] == method and r["path"].startswith(path_start)
        ]


def _client(seen: _Seen, **kwargs: Any) -> MesediClient:
    client = MesediClient(api_key="mesedi_sk_run_end_wait_test", base_url="http://test", **kwargs)
    client._http._transport = httpx.MockTransport(seen)
    return client


def _send_one_run(client: MesediClient, status: str = Status.COMPLETED) -> None:
    client.submit_execution_start(Execution(execution_id="exec-wait-test"))
    client.submit_event(_event())
    client.submit_execution_end(_ended(status))
    assert client.flush(timeout=5.0)


# ── The header ──────────────────────────────────────────────────────


def test_by_default_no_request_asks_for_an_early_answer() -> None:
    seen = _Seen()
    client = _client(seen)
    try:
        assert client.wait_for_checks is True
        _send_one_run(client)
        client.update_execution(_ended())
    finally:
        client.close()
    assert len(seen.requests) == 4, seen.requests
    assert [r["prefer"] for r in seen.requests] == [None, None, None, None], seen.requests


def test_with_the_wait_off_only_the_run_end_asks_for_an_early_answer() -> None:
    seen = _Seen()
    client = _client(seen, wait_for_checks=False)
    try:
        _send_one_run(client)
    finally:
        client.close()
    assert seen.prefer_of("POST", "/executions") == [None]
    assert seen.prefer_of("POST", "/events") == [None]
    assert seen.prefer_of("PATCH", "/executions/") == ["respond-async"]


@pytest.mark.parametrize("status", RUN_END_STATUSES)
def test_every_status_that_ends_a_run_counts_as_a_run_end(status: str) -> None:
    assert is_run_end(status)
    seen = _Seen()
    client = _client(seen, wait_for_checks=False)
    try:
        client.submit_execution_end(_ended(status))
        assert client.flush(timeout=5.0)
        client.update_execution(_ended(status))
    finally:
        client.close()
    assert seen.prefer_of("PATCH", "/executions/") == ["respond-async", "respond-async"]


@pytest.mark.parametrize("status", ["started", "awaiting_human"])
def test_an_update_that_does_not_end_the_run_never_asks(status: str) -> None:
    assert not is_run_end(status)
    seen = _Seen()
    client = _client(seen, wait_for_checks=False)
    try:
        client.submit_execution_end(Execution(execution_id="exec-wait-test", status=status))
        assert client.flush(timeout=5.0)
        client.update_execution(Execution(execution_id="exec-wait-test", status=status))
    finally:
        client.close()
    assert seen.prefer_of("PATCH", "/executions/") == [None, None]


def test_pause_and_resume_never_ask_for_an_early_answer(monkeypatch: pytest.MonkeyPatch) -> None:
    """A whole wrapped run with the wait off, paused for a person and
    resumed: of its three updates only the last, the run end, carries
    the header."""
    statuses: List[str] = []

    def answer(request: httpx.Request) -> httpx.Response:
        if request.method == "PATCH":
            statuses.append(json.loads(request.content)["status"])
        return httpx.Response(200, json={"ok": True})

    seen = _Seen(answer)
    monkeypatch.setattr(client_module, "_default_client", None)
    client = client_module.configure(
        api_key="mesedi_sk_run_end_wait_test", base_url="http://test", wait_for_checks=False
    )
    client._http._transport = httpx.MockTransport(seen)
    try:
        @wrap_module.wrap()
        def agent() -> str:
            observe_module.pause_for_human()
            observe_module.resume_for_agent()
            return "done"

        assert agent() == "done"
        assert client.flush(timeout=5.0)
    finally:
        client.close()
    assert statuses == ["awaiting_human", "started", "completed"]
    assert seen.prefer_of("PATCH", "/executions/") == [None, None, "respond-async"]
    assert seen.prefer_of("POST", "/") == [None] * len(seen.prefer_of("POST", "/"))


# ── The option and its environment variable ─────────────────────────


@pytest.mark.parametrize(
    "env, argument, expected",
    [
        (None, None, True),
        ("0", None, False),
        ("false", None, False),
        ("No", None, False),
        ("1", None, True),
        ("", None, True),
        ("0", True, True),
        (None, False, False),
        ("1", False, False),
    ],
)
def test_configure_reads_the_option_then_the_environment(
    monkeypatch: pytest.MonkeyPatch, env: Optional[str], argument: Optional[bool], expected: bool
) -> None:
    monkeypatch.setattr(client_module, "_default_client", None)
    if env is None:
        monkeypatch.delenv("MESEDI_WAIT_FOR_CHECKS", raising=False)
    else:
        monkeypatch.setenv("MESEDI_WAIT_FOR_CHECKS", env)
    kwargs: Dict[str, Any] = {} if argument is None else {"wait_for_checks": argument}
    client = client_module.configure(api_key="mesedi_sk_run_end_wait_test", base_url="http://test", **kwargs)
    try:
        assert client.wait_for_checks is expected
        assert client._shipper._wait_for_checks is expected
    finally:
        client.close()


# ── The message when the wait runs out ──────────────────────────────


def _shipper(handler: Callable[[httpx.Request], httpx.Response], **kwargs: Any) -> EventShipper:
    http = httpx.Client(transport=httpx.MockTransport(handler), base_url="http://test", timeout=10.0)
    return EventShipper(http, flush_interval_ms=10, max_retries=1, **kwargs)


def _never_answers(request: httpx.Request) -> httpx.Response:
    raise httpx.ReadTimeout("timed out", request=request)


def _warnings(caplog: pytest.LogCaptureFixture) -> List[str]:
    return [r.getMessage() for r in caplog.records if r.name == "mesedi.shipper" and r.levelno == logging.WARNING]


def test_a_run_end_the_server_did_not_answer_in_time_is_not_called_failed(caplog: pytest.LogCaptureFixture) -> None:
    shipper = _shipper(_never_answers)
    try:
        with caplog.at_level(logging.DEBUG, logger="mesedi.shipper"):
            shipper.submit_execution_end(_ended())
            assert shipper.flush(timeout=5.0)
    finally:
        shipper.shutdown()
    said = _warnings(caplog)
    assert len(said) == 1, said
    assert said[0] == (
        "mesedi: update_execution exec-wait-test: the run end was sent, and the server had "
        "not answered within the wait (2 attempts of 10s each). The run may already be saved "
        "and still being checked. To not wait for the checks, pass wait_for_checks=False to "
        "mesedi.configure()."
    )
    assert "failed" not in said[0]
    # The SDK could not confirm the delivery, so stats() still counts it.
    assert shipper.stats().retries_exhausted == 1


def test_with_the_wait_already_off_the_message_does_not_offer_the_option(caplog: pytest.LogCaptureFixture) -> None:
    shipper = _shipper(_never_answers, wait_for_checks=False)
    try:
        with caplog.at_level(logging.DEBUG, logger="mesedi.shipper"):
            shipper.submit_execution_end(_ended())
            assert shipper.flush(timeout=5.0)
    finally:
        shipper.shutdown()
    said = _warnings(caplog)
    assert len(said) == 1, said
    assert "the run end was sent, and the server had not answered within the wait" in said[0]
    assert "wait_for_checks is already off" in said[0]
    assert "pass wait_for_checks=False" not in said[0]
    assert "failed" not in said[0]


def _refuses_connections(request: httpx.Request) -> httpx.Response:
    raise httpx.ConnectError("connection refused", request=request)


def _timeout_then_503() -> Callable[[httpx.Request], httpx.Response]:
    calls: List[int] = []

    def handler(request: httpx.Request) -> httpx.Response:
        calls.append(1)
        if len(calls) == 1:
            raise httpx.ReadTimeout("timed out", request=request)
        return httpx.Response(503, json={"ok": False})

    return handler


@pytest.mark.parametrize(
    "handler, expected",
    [
        (_refuses_connections, "mesedi: update_execution exec-wait-test failed after 2 attempts: connection refused"),
        (lambda request: httpx.Response(503), "mesedi: update_execution exec-wait-test failed after 2 attempts: HTTP 503"),
        (_timeout_then_503(), "mesedi: update_execution exec-wait-test failed after 2 attempts: HTTP 503"),
    ],
    ids=["connection refused", "server error", "one timeout then a server error"],
)
def test_other_run_end_failures_keep_their_message(
    caplog: pytest.LogCaptureFixture, handler: Callable[[httpx.Request], httpx.Response], expected: str
) -> None:
    shipper = _shipper(handler)
    try:
        with caplog.at_level(logging.DEBUG, logger="mesedi.shipper"):
            shipper.submit_execution_end(_ended())
            assert shipper.flush(timeout=5.0)
    finally:
        shipper.shutdown()
    assert _warnings(caplog) == [expected]


def test_a_refused_run_end_keeps_its_message(caplog: pytest.LogCaptureFixture) -> None:
    shipper = _shipper(lambda request: httpx.Response(404, text="execution not found"))
    try:
        with caplog.at_level(logging.DEBUG, logger="mesedi.shipper"):
            shipper.submit_execution_end(_ended())
            assert shipper.flush(timeout=5.0)
    finally:
        shipper.shutdown()
    assert _warnings(caplog) == ["mesedi: update_execution exec-wait-test rejected with 404: execution not found"]


def test_an_unanswered_upload_that_is_not_a_run_end_keeps_its_message(caplog: pytest.LogCaptureFixture) -> None:
    """The new wording is for run ends only. An event upload, a run
    start, or an update that does not end the run still says failed."""
    shipper = _shipper(_never_answers)
    try:
        with caplog.at_level(logging.DEBUG, logger="mesedi.shipper"):
            shipper.submit_event(_event())
            assert shipper.flush(timeout=5.0)
            shipper.submit_execution_start(Execution(execution_id="exec-wait-test"))
            assert shipper.flush(timeout=5.0)
            shipper.submit_execution_end(Execution(execution_id="exec-wait-test", status="awaiting_human"))
            assert shipper.flush(timeout=5.0)
    finally:
        shipper.shutdown()
    assert _warnings(caplog) == [
        "mesedi: send_events batch of 1 failed after 2 attempts: timed out",
        "mesedi: create_execution exec-wait-test failed after 2 attempts: timed out",
        "mesedi: update_execution exec-wait-test failed after 2 attempts: timed out",
    ]


# ── The answer ──────────────────────────────────────────────────────


@pytest.mark.parametrize(
    "wait_for_checks, answer, answer_headers",
    [
        (True, {"ok": True}, {}),
        (False, {"ok": True}, {}),
        (True, {"ok": True, "checks_finished": True}, {}),
        (True, {"ok": True, "checks_finished": False}, {}),
        (False, {"ok": True, "checks_finished": False}, {"Preference-Applied": "respond-async"}),
    ],
    ids=[
        "older server",
        "older server, wait off",
        "checks finished",
        "checks could not finish",
        "answered before the checks",
    ],
)
def test_an_answer_with_or_without_checks_finished_is_accepted(
    caplog: pytest.LogCaptureFixture,
    wait_for_checks: bool,
    answer: Dict[str, Any],
    answer_headers: Dict[str, str],
) -> None:
    seen = _Seen(lambda request: httpx.Response(200, json=answer, headers=answer_headers))
    client = _client(seen, wait_for_checks=wait_for_checks)
    try:
        with caplog.at_level(logging.WARNING, logger="mesedi"):
            _send_one_run(client)
            stats = client.stats()
            # The call that returns the server's answer passes it on whole.
            assert client.update_execution(_ended()) == answer
    finally:
        client.close()
    assert stats.delivered == 3 and stats.complete, stats
    assert [r.getMessage() for r in caplog.records] == []


def test_an_answer_that_is_not_json_does_not_break_the_shipper(caplog: pytest.LogCaptureFixture) -> None:
    seen = _Seen(lambda request: httpx.Response(200, text="ok"))
    client = _client(seen)
    try:
        with caplog.at_level(logging.WARNING, logger="mesedi"):
            _send_one_run(client)
            stats = client.stats()
    finally:
        client.close()
    assert stats.delivered == 3 and stats.complete, stats
    assert [r.getMessage() for r in caplog.records] == []


# ── The line when the checks had not finished ───────────────────────

NOT_FINISHED = (
    "mesedi: update_execution exec-wait-test: the run was saved, and the server's checks "
    "of it had not finished when the server answered. The server goes on with them "
    "afterwards; until they finish, the run's detail shows its checks as not finished."
)


def _shipper_said(caplog: pytest.LogCaptureFixture) -> List[Any]:
    """Every line on the SDK's loggers, as (level, text)."""
    return [(r.levelno, r.getMessage()) for r in caplog.records if r.name.startswith("mesedi")]


def test_a_waited_run_end_whose_checks_had_not_finished_says_so_once(caplog: pytest.LogCaptureFixture) -> None:
    seen = _Seen(lambda request: httpx.Response(200, json={"ok": True, "checks_finished": False}))
    client = _client(seen)
    try:
        with caplog.at_level(logging.DEBUG, logger="mesedi"):
            _send_one_run(client)
    finally:
        client.close()
    # The run start and the event upload got the same answer; only the
    # run end speaks.
    assert _shipper_said(caplog) == [(logging.INFO, NOT_FINISHED)]


@pytest.mark.parametrize(
    "wait_for_checks, answer, answer_headers",
    [
        (True, {"ok": True, "checks_finished": True}, {}),
        (True, {"ok": True}, {}),
        (False, {"ok": True, "checks_finished": False}, {"Preference-Applied": "respond-async"}),
        (True, None, {}),
    ],
    ids=["checks finished", "older server, no key", "wait off", "not JSON"],
)
def test_nothing_is_said_about_the_checks_otherwise(
    caplog: pytest.LogCaptureFixture,
    wait_for_checks: bool,
    answer: Optional[Dict[str, Any]],
    answer_headers: Dict[str, str],
) -> None:
    def respond(request: httpx.Request) -> httpx.Response:
        if answer is None:
            return httpx.Response(200, text="ok")
        return httpx.Response(200, json=answer, headers=answer_headers)

    seen = _Seen(respond)
    client = _client(seen, wait_for_checks=wait_for_checks)
    try:
        with caplog.at_level(logging.DEBUG, logger="mesedi"):
            _send_one_run(client)
            if answer is not None:
                # The call that returns the answer needs it to be JSON.
                assert client.update_execution(_ended()) == answer
    finally:
        client.close()
    assert len(seen.prefer_of("PATCH", "/executions/")) == (1 if answer is None else 2)
    assert _shipper_said(caplog) == []


def test_an_update_that_does_not_end_the_run_says_nothing_about_checks(caplog: pytest.LogCaptureFixture) -> None:
    """Only a run end is checked. Whatever the answer to another update
    carries, the line is not for it."""
    seen = _Seen(lambda request: httpx.Response(200, json={"ok": True, "checks_finished": False}))
    client = _client(seen)
    paused = Execution(execution_id="exec-wait-test", status="awaiting_human")
    try:
        with caplog.at_level(logging.DEBUG, logger="mesedi"):
            client.submit_execution_end(paused)
            assert client.flush(timeout=5.0)
            client.update_execution(paused)
    finally:
        client.close()
    assert len(seen.requests) == 2
    assert _shipper_said(caplog) == []


def test_the_call_that_returns_the_answer_says_so_too(caplog: pytest.LogCaptureFixture) -> None:
    """update_execution() hands the answer to its caller, and logs the
    same one line when it waited and the checks had not finished."""
    answer = {"ok": True, "checks_finished": False}
    seen = _Seen(lambda request: httpx.Response(200, json=answer))
    client = _client(seen)
    try:
        with caplog.at_level(logging.DEBUG, logger="mesedi"):
            assert client.update_execution(_ended()) == answer
    finally:
        client.close()
    assert _shipper_said(caplog) == [(logging.INFO, NOT_FINISHED)]


def test_the_line_is_logged_for_checks_finished_false_and_for_no_other_answer(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """note_checks_not_finished, given one answer after another. Only
    the JSON value false under the key speaks. True, a missing key,
    null, 0, the word "false", a body that is not an object and a body
    that is not JSON all say nothing."""
    quiet = [
        httpx.Response(200, json={"ok": True, "checks_finished": True}),
        httpx.Response(200, json={"ok": True}),
        httpx.Response(200, json={"ok": True, "checks_finished": None}),
        httpx.Response(200, json={"ok": True, "checks_finished": 0}),
        httpx.Response(200, json={"ok": True, "checks_finished": "false"}),
        httpx.Response(200, json=[{"checks_finished": False}]),
        httpx.Response(200, text="ok"),
    ]
    with caplog.at_level(logging.DEBUG, logger="mesedi"):
        for answer in quiet:
            note_checks_not_finished(answer, "update_execution exec-wait-test")
        assert _shipper_said(caplog) == []
        note_checks_not_finished(
            httpx.Response(200, json={"ok": True, "checks_finished": False}),
            "update_execution exec-wait-test",
        )
    assert _shipper_said(caplog) == [(logging.INFO, NOT_FINISHED)]


def test_the_update_of_a_run_is_named_by_the_request_and_the_runs_id() -> None:
    """The words that name the update of a run in a log line,
    whichever way the update was sent."""
    assert update_execution_description("exec-wait-test") == "update_execution exec-wait-test"
