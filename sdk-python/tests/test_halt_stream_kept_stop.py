"""A stop the server kept for a run stops the run when the listener
connects.

A server that keeps stops saves a stop on the run and sends it to every
stream that connects for that run while the run is going, right after
the stream's first line. So the stop can be the first thing a listener
hears: on its first connection, when the stop was sent before the
listener had connected, and on a later connection, when the stop was
sent while the listener was between two connections.

The server here plays both ways the two writes can arrive: the first
line and the stop in two sends ("halt"), and both in one send
("stop-at-once"). Twin of
sdk-typescript/src/halt_stream_kept_stop.test.ts.
"""

from __future__ import annotations

import logging
import time
from typing import Any, List
from unittest.mock import patch

import pytest

from mesedi.halt import Budget

from .test_halt_stream_support import (
    RUN,
    _CaptureClient,
    _StopStreamServer,
    _ended,
    _listener_threads,
    _reader,
    _said,
    _wait_until,
    observe_module,
    wrap_module,
)

# The two ways a kept stop can arrive after the stream's first line.
AT_ONCE = ["halt", "stop-at-once"]
# What can come before the connection that brings the kept stop: the
# stream is closed, the stream is ended on purpose at its lifetime cap,
# the server refuses for now, or something else answers in its place.
BEFORE = ["close", "announce-now", 503, "page"]


@pytest.mark.parametrize("part", AT_ONCE)
def test_a_kept_stop_on_the_first_connection_reaches_the_listener(
    part: str, caplog: pytest.LogCaptureFixture
) -> None:
    """The stop was sent before the listener connected. It arrives
    right after the first line of the first stream: the listener hands
    it on once, ends, and says nothing, because nothing was lost."""
    server = _StopStreamServer([part, "silent"])
    reasons: List[str] = []
    reader = _reader(server, on_halt=reasons.append)
    try:
        with caplog.at_level(logging.INFO, logger="mesedi.halt_stream"):
            reader.start()
            assert _wait_until(lambda: reasons != []), "the kept stop never reached the listener"
            assert _ended(reader)
        assert reasons == ["stopped from the dashboard"]
        assert server.connections == 1
        assert _said(caplog, logging.WARNING) == []
        assert _said(caplog, logging.INFO) == []
    finally:
        reader.stop()
        server.close()


@pytest.mark.parametrize("part", AT_ONCE)
@pytest.mark.parametrize("before", BEFORE)
def test_a_kept_stop_on_a_reconnection_reaches_the_listener(
    before: Any, part: str, caplog: pytest.LogCaptureFixture
) -> None:
    """The stop was sent while the listener was between connections.
    The connection that follows brings it right after its first line:
    the listener hands it on once and ends."""
    server = _StopStreamServer([before, part, "silent"])
    reasons: List[str] = []
    reader = _reader(server, on_halt=reasons.append)
    try:
        with caplog.at_level(logging.INFO, logger="mesedi.halt_stream"):
            reader.start()
            assert _wait_until(lambda: reasons != []), "the kept stop never reached the listener"
            assert _ended(reader)
        assert reasons == ["stopped from the dashboard"]
        assert server.connections == 2
        # A planned end is not a loss, so it brings no warning; each of
        # the others is the run's one warning, and its words are true
        # of what happened next: the stop reached the run once the
        # listener was connected again.
        warnings = _said(caplog, logging.WARNING)
        if before == "announce-now":
            assert warnings == []
        else:
            assert len(warnings) == 1, warnings
            assert f"the stop listener for run {RUN} is not connected to" in warnings[0]
            assert "reaches this run only once the listener is connected again" in warnings[0]
    finally:
        reader.stop()
        server.close()


@pytest.mark.parametrize("part", AT_ONCE)
@pytest.mark.parametrize("before", [[], ["close"], ["announce-now"], [503]])
def test_a_kept_stop_halts_a_wrapped_run(before: List[Any], part: str) -> None:
    """End to end through @wrap: the stop is the first thing the run's
    listener hears, on its first connection (nothing before it) or on
    the connection after a loss, and the run ends as halted by a remote
    signal."""
    server = _StopStreamServer([*before, part, "silent"])
    client = _CaptureClient(server.url)
    steps: List[int] = []
    try:
        with (
            patch.object(wrap_module, "get_client", return_value=client),
            patch.object(observe_module, "get_client", return_value=client),
        ):
            @wrap_module.wrap(budget=Budget(max_wall_clock_seconds=30))
            def agent() -> str:
                for step in range(1000):
                    steps.append(step)
                    observe_module.checkpoint("step")
                    time.sleep(0.01)
                return "ran to the end"

            result = agent()
        connections = server.connections
    finally:
        server.close()

    assert result is None, "the run was not halted"
    assert len(steps) < 1000
    assert connections == len(before) + 1
    assert len(client.ends) == 1
    assert client.ends[0].status == "halted"
    assert client.ends[0].crash_signature == "halt:remote_signal"
    assert _wait_until(lambda: _listener_threads() == [], 3.0), "the listener outlived the run"
