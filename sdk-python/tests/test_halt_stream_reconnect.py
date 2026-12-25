"""The stop listener keeps its connection for as long as the run goes.

A wrapped run with a budget listens on GET /executions/{id}/halt-stream
for a stop sent for it. Until 0.15.0 the listener ended
for good the first time that connection closed, failed or was refused,
and said so only at debug level: behind any proxy that drops idle
connections, a stop pressed afterwards did nothing and nothing told the
developer. The rules now, the same in both SDKs:

  - a stream that closes, errors or stays silent (45 seconds by
    default) is connected again, for as long as the run is going;
  - an answer that trying again cannot change (400, 401, 403, 404)
    ends the listener;
  - one warning per run, the first time the connection is lost or
    refused;
  - a stop that arrives after a reconnect halts the run as before;
  - a stream the server ends on purpose, saying so first with a
    stream-end event (it does at the stream's lifetime cap of one
    hour), is not a loss: it is connected again at once and nothing is
    said above debug level;
  - the listener is connected only when the answer is the stop stream
    itself: status 200, an event stream, and the first line every
    server writes once the stream is registered. A 200 that is anything
    else is a failed attempt like any other;
  - a stream that was connected for a while (5 seconds by default) and
    then closed or went silent is connected again at once, so behind a
    proxy that cuts idle connections the listener is connected nearly
    all the time; the growing wait is for attempts that fail to
    connect and for streams that end sooner.

The limits on what a stream may send, and the listener's end with the
run, are in test_halt_stream_limits_and_end.py.

Each case runs against a small local server that plays one scripted
part per connection (test_halt_stream_support.py). Twin of
sdk-typescript/src/halt_stream.test.ts.
"""

from __future__ import annotations

import logging
import time
from typing import List
from unittest.mock import patch

import pytest

from mesedi.halt import Budget
from mesedi.halt_stream import NO_RETRY_STATUSES

from .test_halt_stream_support import (
    IDLE_URL,
    RUN,
    _CaptureClient,
    _StopStreamServer,
    _ended,
    _idle_reader,
    _listener_threads,
    _reader,
    _said,
    _wait_until,
    halt_stream_module,
    observe_module,
    wrap_module,
)


def test_the_listener_reconnects_after_the_server_closes_the_stream() -> None:
    server = _StopStreamServer(["close", "silent"])
    reader = _reader(server)
    try:
        reader.start()
        assert _wait_until(lambda: server.connections >= 2), (
            f"the listener connected {server.connections} time(s) and never again"
        )
    finally:
        reader.stop()
        server.close()
    assert _ended(reader)


def test_the_listener_reconnects_after_the_stream_stays_silent() -> None:
    """The first connection is answered and then sends nothing. After
    the silence limit (45 seconds by default, 0.3 here) the listener
    gives it up and connects again."""
    server = _StopStreamServer(["silent", "silent"])
    reader = _reader(server, silence_seconds=0.3)
    try:
        reader.start()
        assert _wait_until(lambda: server.connections >= 2), "a silent stream was never connected again"
        waited = server.connected_at[1] - server.connected_at[0]
        assert waited >= 0.3, f"reconnected after {waited:.2f}s, before the silence limit"
    finally:
        reader.stop()
        server.close()
    assert _ended(reader)


def test_keepalives_hold_the_stream_past_the_silence_limit() -> None:
    """A stream that sends a keepalive more often than the silence
    limit is healthy and is left alone."""
    server = _StopStreamServer(["keepalive"])
    reader = _reader(server, silence_seconds=0.3)
    try:
        reader.start()
        assert _wait_until(lambda: server.connections >= 1)
        time.sleep(1.0)
        assert server.connections == 1, f"a healthy stream was reconnected {server.connections - 1} time(s)"
    finally:
        reader.stop()
        server.close()
    assert _ended(reader)


def test_a_stop_that_arrives_after_a_reconnect_reaches_the_listener() -> None:
    server = _StopStreamServer(["close", "hold"])
    reasons: List[str] = []
    reader = _reader(server, on_halt=reasons.append)
    try:
        reader.start()
        assert _wait_until(lambda: server.connections >= 2)
        assert reasons == []
        server.release()
        assert _wait_until(lambda: reasons == ["stopped from the dashboard"]), reasons
        # One halt per run: the listener is done and does not connect again.
        assert _ended(reader)
        assert server.connections == 2
    finally:
        reader.stop()
        server.close()


# ── A planned end of the stream ─────────────────────────────────────


def test_an_announced_end_is_connected_again_at_once_and_nothing_is_said(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """The server ends the stream on purpose and says so first. The
    listener connects again without the wait that follows a loss (here
    one second at least), and logs no warning and no info line."""
    server = _StopStreamServer(["announce", "keepalive"], announce_after=2.05)
    reader = _reader(server, reconnect_first_seconds=2.0, reconnect_max_seconds=2.0)
    try:
        with caplog.at_level(logging.DEBUG, logger="mesedi.halt_stream"):
            reader.start()
            assert _wait_until(lambda: server.connections >= 2), "an announced end was never connected again"
            time.sleep(0.2)
    finally:
        reader.stop()
        server.close()
    assert _ended(reader)
    waited = server.connected_at[1] - server.announced_at[0]
    assert waited < 0.5, f"reconnected {waited:.2f}s after the announced end, not at once"
    assert _said(caplog, logging.WARNING) == []
    assert _said(caplog, logging.INFO) == []
    assert _said(caplog, logging.DEBUG) == [
        "halt-stream ended by the backend as planned, connecting again"
    ]


@pytest.mark.parametrize(
    "then, said",
    [
        (401, "was refused by"),
        (503, "is not connected to"),
    ],
    ids=["refused", "failed"],
)
def test_an_announced_end_followed_by_a_reconnect_that_fails_gives_the_one_warning(
    then: int, said: str, caplog: pytest.LogCaptureFixture
) -> None:
    """The planned end itself says nothing. The connection after it is
    refused (401) or fails for now (503): that is a loss like any
    other, and the run gets its one warning."""
    server = _StopStreamServer(["announce", then, "silent"])
    reader = _reader(server)
    try:
        with caplog.at_level(logging.INFO, logger="mesedi.halt_stream"):
            reader.start()
            assert _wait_until(lambda: len(_said(caplog, logging.WARNING)) >= 1), "no warning"
            time.sleep(0.3)  # many times the reconnect wait
    finally:
        reader.stop()
        server.close()
    assert _ended(reader)
    warnings = _said(caplog, logging.WARNING)
    assert len(warnings) == 1, warnings
    assert said in warnings[0] and f"HTTP {then}" in warnings[0], warnings
    if then == 401:
        assert server.connections == 2, "a refused listener connected again"
    else:
        assert server.connections == 3
        assert sum("is connected again" in m for m in _said(caplog, logging.INFO)) == 1


def test_a_close_that_was_not_announced_still_warns(caplog: pytest.LogCaptureFixture) -> None:
    """The same close without the stream-end event before it is a
    lost connection: the run's one warning, as before."""
    server = _StopStreamServer(["close", "silent"])
    reader = _reader(server)
    try:
        with caplog.at_level(logging.INFO, logger="mesedi.halt_stream"):
            reader.start()
            assert _wait_until(lambda: server.connections >= 2)
            time.sleep(0.1)
    finally:
        reader.stop()
        server.close()
    assert _ended(reader)
    warnings = _said(caplog, logging.WARNING)
    assert len(warnings) == 1, warnings
    assert "is not connected to" in warnings[0]
    assert "(the server closed the stream)" in warnings[0]


def test_a_stop_after_an_announced_end_reaches_the_listener_and_nothing_else_is_said(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """The stop is the first thing on the stream connected after the
    planned end."""
    server = _StopStreamServer(["announce", "halt"])
    reasons: List[str] = []
    reader = _reader(server, on_halt=reasons.append)
    try:
        with caplog.at_level(logging.INFO, logger="mesedi.halt_stream"):
            reader.start()
            assert _wait_until(lambda: reasons == ["stopped from the dashboard"]), reasons
            assert _ended(reader)
            assert server.connections == 2
    finally:
        reader.stop()
        server.close()
    assert [r.getMessage() for r in caplog.records if r.name == "mesedi.halt_stream"] == []


def test_a_server_from_before_the_announcement_is_treated_as_before(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """An older server closes its stream at the cap without a word.
    The listener warns once, connects again, says it is connected
    again, and a stop given then reaches it."""
    server = _StopStreamServer(["close", "hold"])
    reasons: List[str] = []
    reader = _reader(server, on_halt=reasons.append)
    try:
        with caplog.at_level(logging.INFO, logger="mesedi.halt_stream"):
            reader.start()
            assert _wait_until(lambda: server.connections >= 2)
            assert _wait_until(lambda: len(_said(caplog, logging.INFO)) >= 1)
            server.release()
            assert _wait_until(lambda: reasons == ["stopped from the dashboard"]), reasons
            assert _ended(reader)
    finally:
        reader.stop()
        server.close()
    assert len(_said(caplog, logging.WARNING)) == 1, _said(caplog, logging.WARNING)
    assert _said(caplog, logging.INFO) == [
        f"mesedi: the stop listener for run {RUN} is connected again; a stop "
        "sent from now on reaches this run."
    ]


def test_a_stream_that_announces_its_end_at_once_is_not_connected_in_a_tight_loop(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """The server announces a planned end only on a stream that has
    been open for an hour. Something that answers every connection
    with the event straight away is connected again at the pace of any
    other reconnect (here 0.1 to 0.2 seconds apart), still without a
    warning, and not as fast as the machine can."""
    server = _StopStreamServer(["announce-now"])
    reader = _reader(server, reconnect_first_seconds=0.2, reconnect_max_seconds=0.2)
    try:
        with caplog.at_level(logging.INFO, logger="mesedi.halt_stream"):
            reader.start()
            time.sleep(1.0)
            connections = server.connections
    finally:
        reader.stop()
        server.close()
    assert _ended(reader)
    assert 2 <= connections <= 12, f"{connections} connections in one second"
    assert [r.getMessage() for r in caplog.records if r.name == "mesedi.halt_stream"] == []


# ── Connected means the stop stream itself answered ─────────────────


@pytest.mark.parametrize("part", ["page", "other-stream"])
def test_a_200_answer_that_is_not_the_stop_stream_is_a_failed_attempt(
    part: str, caplog: pytest.LogCaptureFixture
) -> None:
    """Something other than the stop stream answers 200 at the stream's
    address: a proxy's sign-in page, or an event stream that does not
    begin as the stop stream does. Each answer is a failed attempt: the
    run gets its one warning, the next attempt waits as after any
    failure (here 0.1 to 0.2 seconds), and the listener never says it
    is connected."""
    server = _StopStreamServer([part])
    reader = _reader(server, reconnect_first_seconds=0.2, reconnect_max_seconds=0.2)
    try:
        with caplog.at_level(logging.INFO, logger="mesedi.halt_stream"):
            reader.start()
            time.sleep(1.0)
            connections = server.connections
    finally:
        reader.stop()
        server.close()
    assert _ended(reader)
    assert 2 <= connections <= 12, f"{connections} connections in one second"
    warnings = _said(caplog, logging.WARNING)
    assert len(warnings) == 1, warnings
    assert "is not connected to" in warnings[0]
    assert "(the answer was not the stop stream)" in warnings[0]
    assert (
        "A stop sent while the listener is not connected reaches this run only once the "
        "listener is connected again, and only from a server that keeps stops; a server "
        "that does not keep them never sends it."
    ) in warnings[0]
    assert _said(caplog, logging.INFO) == [], "the listener said it was connected"


def test_connected_again_is_said_only_when_the_stop_stream_answers(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """Two sign-in pages, then the stop stream. The line that a stop
    now reaches the run is logged once, for the stream, and a stop
    given then reaches the listener."""
    server = _StopStreamServer(["page", "page", "hold"])
    reasons: List[str] = []
    reader = _reader(server, on_halt=reasons.append)
    try:
        with caplog.at_level(logging.INFO, logger="mesedi.halt_stream"):
            reader.start()
            assert _wait_until(lambda: server.connections >= 3)
            assert _wait_until(lambda: len(_said(caplog, logging.INFO)) >= 1)
            server.release()
            assert _wait_until(lambda: reasons == ["stopped from the dashboard"]), reasons
            assert _ended(reader)
    finally:
        reader.stop()
        server.close()
    assert len(_said(caplog, logging.WARNING)) == 1, _said(caplog, logging.WARNING)
    assert _said(caplog, logging.INFO) == [
        f"mesedi: the stop listener for run {RUN} is connected again; a stop "
        "sent from now on reaches this run."
    ]


def test_a_server_from_before_the_stream_end_event_counts_as_connected(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """The rule asks only for what every server has always sent: 200,
    the event-stream content type, and the subscribed comment as the
    first line. Against the exact answer of an earlier server the
    listener connects, says so after a loss, and receives a stop."""
    server = _StopStreamServer([503, "earlier"])
    reasons: List[str] = []
    reader = _reader(server, on_halt=reasons.append)
    try:
        with caplog.at_level(logging.INFO, logger="mesedi.halt_stream"):
            reader.start()
            assert _wait_until(lambda: len(_said(caplog, logging.INFO)) >= 1), "never connected"
            time.sleep(0.3)
            assert server.connections == 2, "an earlier server's stream was not held"
            server.release()
            assert _wait_until(lambda: reasons == ["stopped from the dashboard"]), reasons
            assert _ended(reader)
    finally:
        reader.stop()
        server.close()
    assert _said(caplog, logging.INFO) == [
        f"mesedi: the stop listener for run {RUN} is connected again; a stop "
        "sent from now on reaches this run."
    ]


@pytest.mark.parametrize(
    "content_type, is_stream",
    [
        ("text/event-stream", True),
        ("text/event-stream; charset=utf-8", True),
        ("Text/Event-Stream", True),
        ("text/html", False),
        ("application/json", False),
        ("text/event-stream-like", False),
        ("", False),
    ],
)
def test_only_the_event_stream_content_type_is_taken_as_the_stream(
    content_type: str, is_stream: bool
) -> None:
    assert halt_stream_module._is_event_stream(content_type) is is_stream


# ── A stream that was connected comes straight back ─────────────────


def test_a_stream_cut_after_it_was_connected_is_connected_again_at_once(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """A proxy with an idle limit closes every stream a while after it
    connected (0.3 seconds here; the stream counts as having been
    connected after 0.2). Each time the listener connects again at
    once, with no wait and no growing wait: across seven cuts no gap
    is longer than a quarter of a second, where the wait after a
    failed attempt would be 0.5 to 8 seconds. The run gets its one
    warning and one line that it is connected again, and the later
    cuts are told at debug level only."""
    server = _StopStreamServer(["cut-after"], cut_after=0.3)
    try:
        with (
            patch.object(halt_stream_module, "RECONNECT_AT_ONCE_AFTER_SECONDS", 0.2, create=True),
            caplog.at_level(logging.INFO, logger="mesedi.halt_stream"),
        ):
            reader = _reader(server, reconnect_first_seconds=1.0, reconnect_max_seconds=8.0)
            try:
                reader.start()
                assert _wait_until(lambda: server.connections >= 8, 8.0), (
                    f"{server.connections} connections in 8 seconds: the wait grew after each cut"
                )
            finally:
                reader.stop()
    finally:
        server.close()
    assert _ended(reader)
    gaps = [server.connected_at[i + 1] - server.cut_at[i] for i in range(7)]
    assert max(gaps) < 0.25, f"gaps between a cut and the next connection: {[round(g, 2) for g in gaps]}"
    assert len(_said(caplog, logging.WARNING)) == 1, _said(caplog, logging.WARNING)
    assert _said(caplog, logging.INFO) == [
        f"mesedi: the stop listener for run {RUN} is connected again; a stop "
        "sent from now on reaches this run."
    ]


def test_a_stream_that_ends_as_soon_as_it_connects_is_not_connected_in_a_tight_loop(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """Something accepts every connection, sends the first line and
    closes. No stream lasts the 5 seconds that earn a reconnect at
    once, so each is followed by the wait after a failure (here 0.1 to
    0.2 seconds), not by as many connections as the machine can make."""
    server = _StopStreamServer(["close"])
    reader = _reader(server, reconnect_first_seconds=0.2, reconnect_max_seconds=0.2)
    try:
        with caplog.at_level(logging.INFO, logger="mesedi.halt_stream"):
            reader.start()
            time.sleep(1.0)
            connections = server.connections
    finally:
        reader.stop()
        server.close()
    assert _ended(reader)
    assert 2 <= connections <= 12, f"{connections} connections in one second"
    assert len(_said(caplog, logging.WARNING)) == 1, _said(caplog, logging.WARNING)


def test_a_reconnect_at_once_that_fails_is_told_as_a_loss(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """Two cuts, then the server refuses for now (503), then a stream.
    The first cut is the run's warning and the stream after it the
    line that it is connected again. The second cut comes straight
    back and is not told. The 503 is a real loss: it is told at info
    level, and so is the connection after it."""
    server = _StopStreamServer(["cut-after", "cut-after", 503, "silent"], cut_after=0.3)
    try:
        with (
            patch.object(halt_stream_module, "RECONNECT_AT_ONCE_AFTER_SECONDS", 0.2, create=True),
            caplog.at_level(logging.INFO, logger="mesedi.halt_stream"),
        ):
            reader = _reader(server)
            try:
                reader.start()
                assert _wait_until(lambda: len(_said(caplog, logging.INFO)) >= 3, 8.0), _said(caplog, logging.INFO)
                time.sleep(0.1)
            finally:
                reader.stop()
    finally:
        server.close()
    assert _ended(reader)
    again = (
        f"mesedi: the stop listener for run {RUN} is connected again; a stop "
        "sent from now on reaches this run."
    )
    assert len(_said(caplog, logging.WARNING)) == 1, _said(caplog, logging.WARNING)
    assert _said(caplog, logging.INFO) == [
        again,
        f"mesedi: the stop listener for run {RUN} lost its connection again (HTTP 503); reconnecting.",
        again,
    ]


def test_a_stop_after_a_reconnect_halts_a_wrapped_run() -> None:
    """End to end through @wrap: the first stream is closed by the
    server, the listener reconnects, the stop arrives on the second
    stream, and the run ends as halted by a remote signal, exactly as a
    stop on a first connection does."""
    server = _StopStreamServer(["close", "hold"])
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
                    if server.connections >= 2:
                        server.release()
                    observe_module.checkpoint("step")
                    time.sleep(0.01)
                return "ran to the end"

            result = agent()
    finally:
        server.close()

    assert result is None, "the run was not halted"
    assert len(steps) < 1000
    assert len(client.ends) == 1
    assert client.ends[0].status == "halted"
    assert client.ends[0].crash_signature == "halt:remote_signal"
    assert _wait_until(lambda: _listener_threads() == [], 3.0), "the listener outlived the run"


def test_a_stop_after_an_announced_end_halts_a_wrapped_run() -> None:
    """End to end through @wrap: the server ends the first stream on
    purpose, the listener connects again, the stop is the first thing
    on the second stream, and the run ends as halted by a remote
    signal."""
    server = _StopStreamServer(["announce", "halt"])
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
    finally:
        server.close()

    assert result is None, "the run was not halted"
    assert len(steps) < 1000
    assert server.connections == 2
    assert len(client.ends) == 1
    assert client.ends[0].status == "halted"
    assert client.ends[0].crash_signature == "halt:remote_signal"
    assert _wait_until(lambda: _listener_threads() == [], 3.0), "the listener outlived the run"


def test_the_answers_that_end_the_listener_are_400_401_403_and_404() -> None:
    assert sorted(NO_RETRY_STATUSES) == [400, 401, 403, 404]


@pytest.mark.parametrize("status", [400, 401, 403, 404])
def test_an_answer_that_trying_again_cannot_change_ends_the_listener(status: int, caplog: pytest.LogCaptureFixture) -> None:
    server = _StopStreamServer([status])
    reader = _reader(server)
    try:
        with caplog.at_level(logging.DEBUG, logger="mesedi.halt_stream"):
            reader.start()
            assert _ended(reader), f"the listener kept running after HTTP {status}"
            time.sleep(0.3)  # many times the reconnect wait
        assert server.connections == 1, f"HTTP {status} was retried {server.connections - 1} time(s)"
    finally:
        reader.stop()
        server.close()
    warnings = [r.getMessage() for r in caplog.records if r.levelno == logging.WARNING]
    assert len(warnings) == 1, warnings
    assert f"HTTP {status}" in warnings[0]
    assert "A stop sent for this run will not reach it" in warnings[0]


def test_an_answer_that_may_pass_is_tried_again() -> None:
    """503 and 429 are passing states: the listener keeps trying, and
    connects when the server is ready."""
    server = _StopStreamServer([503, 429, "hold"])
    reasons: List[str] = []
    reader = _reader(server, on_halt=reasons.append)
    try:
        reader.start()
        assert _wait_until(lambda: server.connections >= 3)
        server.release()
        assert _wait_until(lambda: len(reasons) == 1)
    finally:
        reader.stop()
        server.close()


def test_a_run_gets_exactly_one_warning_however_often_the_stream_is_lost(caplog: pytest.LogCaptureFixture) -> None:
    """Lost, refused for now, connected again, lost again: one warning
    for the run, in plain words. The rest is told at info level."""
    server = _StopStreamServer(["close", 503, 503, "close", "close", "silent"])
    reader = _reader(server)
    try:
        with caplog.at_level(logging.DEBUG, logger="mesedi.halt_stream"):
            reader.start()
            assert _wait_until(lambda: server.connections >= 6)
            time.sleep(0.1)
    finally:
        reader.stop()
        server.close()
    assert _ended(reader)
    records = [r for r in caplog.records if r.name == "mesedi.halt_stream"]
    warnings = [r.getMessage() for r in records if r.levelno == logging.WARNING]
    assert len(warnings) == 1, warnings
    assert RUN in warnings[0]
    assert "A stop sent while the listener is not connected reaches this run only once" in warnings[0]
    infos = [r.getMessage() for r in records if r.levelno == logging.INFO]
    assert sum("is connected again" in m for m in infos) >= 2, infos
    assert sum("lost its connection again" in m for m in infos) >= 2, infos


def test_a_stream_that_never_fails_says_nothing(caplog: pytest.LogCaptureFixture) -> None:
    server = _StopStreamServer(["keepalive"])
    reader = _reader(server)
    try:
        with caplog.at_level(logging.INFO, logger="mesedi.halt_stream"):
            reader.start()
            assert _wait_until(lambda: server.connections >= 1)
            time.sleep(0.3)
    finally:
        reader.stop()
        server.close()
    assert _ended(reader)
    assert [r.getMessage() for r in caplog.records if r.name == "mesedi.halt_stream"] == []


# ── What the developer is told, line by line ────────────────────────

CONNECTED_AGAIN = (
    f"mesedi: the stop listener for run {RUN} is connected again; a stop "
    "sent from now on reaches this run."
)


def test_the_first_loss_is_the_one_warning_and_a_loss_after_a_reconnect_an_info_line(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """_note_lost, called as the listener calls it. The first loss of a
    run is its warning. While the listener is still not connected a
    further loss says nothing. A loss that follows a reconnect is told
    at info level, with why."""
    reader = _idle_reader()
    with caplog.at_level(logging.DEBUG, logger="mesedi.halt_stream"):
        reader._note_lost("HTTP 503")
        reader._note_lost("the server closed the stream")
        assert _said(caplog, logging.WARNING) == [
            f"mesedi: the stop listener for run {RUN} is not connected to {IDLE_URL} (HTTP 503). "
            "A stop sent while the listener is not connected reaches this run only once the "
            "listener is connected again, and only from a server that keeps stops; a server "
            "that does not keep them never sends it. "
            "The SDK keeps trying to reconnect while the run is going."
        ]
        assert _said(caplog, logging.INFO) == []
        reader._note_connected()
        reader._note_lost("nothing received for 45 seconds")
        reader._note_lost("HTTP 503")
    assert len(_said(caplog, logging.WARNING)) == 1, _said(caplog, logging.WARNING)
    assert _said(caplog, logging.INFO) == [
        CONNECTED_AGAIN,
        f"mesedi: the stop listener for run {RUN} lost its connection again "
        "(nothing received for 45 seconds); reconnecting.",
    ]


def test_connected_is_said_once_and_only_after_a_loss(caplog: pytest.LogCaptureFixture) -> None:
    """_note_connected, called as the listener calls it. The first
    connection of a run is not news. After a loss was told, the next
    connection is told once."""
    reader = _idle_reader()
    with caplog.at_level(logging.DEBUG, logger="mesedi.halt_stream"):
        reader._note_connected()
        assert [r.getMessage() for r in caplog.records if r.name == "mesedi.halt_stream"] == []
        reader._note_lost("HTTP 503")
        reader._note_connected()
        reader._note_connected()
    assert _said(caplog, logging.INFO) == [CONNECTED_AGAIN]
    assert len(_said(caplog, logging.WARNING)) == 1


def test_a_failure_is_described_by_its_own_text_or_else_by_its_class() -> None:
    """_describe gives the words that go between the brackets of a
    warning when a connection failed with an error."""
    assert halt_stream_module._describe(OSError("connection reset by peer")) == "connection reset by peer"
    assert halt_stream_module._describe(TimeoutError()) == "TimeoutError"
