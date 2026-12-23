"""The stop listener gives up a stream that breaks its limits, and
ends with the run.

A wrapped run with a budget listens on GET /executions/{id}/halt-stream
for a stop sent for it, and connects again when that stream is lost
(test_halt_stream_reconnect.py). The rules here, the same in both SDKs:

  - the silence limit counts from the last complete line, so bytes that
    never end a line do not hold a stream open, and a line that passes
    the size limit is given up at once;
  - the listener ends with the run and leaves no thread behind.

Each case runs against a small local server that plays one scripted
part per connection (test_halt_stream_support.py). Twin of
sdk-typescript/src/halt_stream.test.ts.
"""

from __future__ import annotations

import logging
import socket
import threading
import time
from typing import Any, Dict, List
from unittest.mock import patch

import pytest

from mesedi.halt import Budget
from mesedi.halt_stream import HaltStreamReader

from .test_halt_stream_support import (
    RUN,
    SMALL_LIMIT,
    _CaptureClient,
    _StopStreamServer,
    _ended,
    _idle_reader,
    _listener_threads,
    _reader,
    _said,
    _wait_until,
    halt_stream_module,
    wrap_module,
)


# ── The silence limit counts complete lines ─────────────────────────


@pytest.mark.parametrize("part", ["drip", "drip-from-start"])
def test_bytes_that_never_end_a_line_do_not_hold_the_stream_open(
    part: str, caplog: pytest.LogCaptureFixture
) -> None:
    """The stream sends a byte every 20 ms and never a line end. No
    complete line arrives, so after the silence limit (0.3 seconds
    here) the listener gives the stream up and connects again."""
    server = _StopStreamServer([part, "silent"])
    reader = _reader(server, silence_seconds=0.3)
    try:
        with caplog.at_level(logging.INFO, logger="mesedi.halt_stream"):
            reader.start()
            assert _wait_until(lambda: server.connections >= 2, 3.0), (
                "a stream that never ended a line was held open"
            )
            waited = server.connected_at[1] - server.connected_at[0]
    finally:
        reader.stop()
        server.close()
    assert _ended(reader)
    assert 0.3 <= waited < 1.5, f"reconnected after {waited:.2f}s, want soon after the 0.3 s limit"
    warnings = _said(caplog, logging.WARNING)
    assert len(warnings) == 1, warnings
    assert "(no complete line received for 0.3 seconds)" in warnings[0]
    assert _listener_threads() == []


def test_a_line_that_passes_the_size_limit_is_given_up_at_once(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """The stream sends 64 KiB with no line end and then goes quiet.
    With the limit at 4 KiB the listener gives the stream up as soon as
    the line passes it, long before the silence limit of 45 seconds,
    and holds none of those bytes afterwards."""
    server = _StopStreamServer(["flood", "silent"])
    reader = _reader(server)
    held: List[int] = []
    feed = getattr(halt_stream_module, "_LineBuffer", None)
    try:
        with (
            patch.object(halt_stream_module, "MAX_LINE_BYTES", SMALL_LIMIT, create=True),
            caplog.at_level(logging.INFO, logger="mesedi.halt_stream"),
        ):
            if feed is not None:
                real_feed = feed.feed

                def counting_feed(self: Any, received: bytes) -> List[str]:
                    try:
                        return real_feed(self, received)
                    finally:
                        held.append(self.pending)

                with patch.object(feed, "feed", counting_feed):
                    reader.start()
                    assert _wait_until(lambda: server.connections >= 2, 3.0), (
                        "a line longer than the limit was held"
                    )
            else:
                reader.start()
                assert _wait_until(lambda: server.connections >= 2, 3.0), (
                    "a line longer than the limit was held"
                )
    finally:
        reader.stop()
        server.close()
    assert _ended(reader)
    assert held and max(held) <= SMALL_LIMIT, f"held up to {max(held)} bytes of one line"
    assert held[-1] == 0, "the bytes of the line were kept after the stream was given up"
    warnings = _said(caplog, logging.WARNING)
    assert len(warnings) == 1, warnings
    assert f"(the stream sent more than {SMALL_LIMIT} bytes without ending a line)" in warnings[0]


def test_a_stop_whose_reason_passes_the_size_limit_still_stops_the_run(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """A stop must stop the run whatever its reason weighs. A halt
    whose reason is longer than the limit is passed on without the
    reason, and nothing is logged as lost."""
    server = _StopStreamServer(["long-stop"])
    reasons: List[str] = []
    reader = _reader(server, on_halt=reasons.append)
    try:
        with (
            patch.object(halt_stream_module, "MAX_LINE_BYTES", SMALL_LIMIT, create=True),
            caplog.at_level(logging.INFO, logger="mesedi.halt_stream"),
        ):
            reader.start()
            assert _wait_until(lambda: len(reasons) == 1), "the stop was lost"
            assert _ended(reader)
    finally:
        reader.stop()
        server.close()
    assert reasons == ["remote halt"]
    assert server.connections == 1
    assert [r.getMessage() for r in caplog.records if r.name == "mesedi.halt_stream"] == []


def test_lines_end_with_lf_crlf_or_cr_wherever_the_chunks_fall() -> None:
    lines = halt_stream_module._LineBuffer(64)
    got: List[str] = []
    for received in [b": sub", b"scribed\n\nevent: ha", b"lt\r", b"\ndata: {}\r\n\r", b"\n: keep\ralive\n", b"\xc3", b"\xa9\n"]:
        got.extend(lines.feed(received))
    assert got == [": subscribed", "", "event: halt", "data: {}", "", ": keep", "alive", "\u00e9"]
    assert lines.pending == 0


def test_a_line_buffer_holds_at_most_its_limit_and_then_lets_go() -> None:
    lines = halt_stream_module._LineBuffer(8)
    assert lines.feed(b"12345678") == []
    assert lines.pending == 8
    assert not lines.too_long
    # The lines that end before the long one are still handed over.
    assert lines.feed(b"\nevent: halt\n" + b"x" * 9) == ["12345678", "event: halt"]
    assert lines.too_long
    assert lines.pending == 0


def test_a_long_chunk_of_short_lines_is_not_a_long_line() -> None:
    lines = halt_stream_module._LineBuffer(8)
    assert lines.feed(b"ab\n" * 100) == ["ab"] * 100
    assert not lines.too_long


def test_a_silent_stream_is_told_apart_from_one_that_never_ended_a_line() -> None:
    """_silent_why gives the words for a stream given up at the silence
    limit: nothing came at all, or bytes came and no line ended."""
    reader = _idle_reader(silence_seconds=0.3)
    lines = halt_stream_module._LineBuffer(64)
    assert reader._silent_why(lines) == "nothing received for 0.3 seconds"
    assert lines.feed(b"xxx") == []
    assert reader._silent_why(lines) == "no complete line received for 0.3 seconds"
    # The default limit is told as a whole number of seconds.
    assert _idle_reader()._silent_why(lines) == "no complete line received for 45 seconds"


def test_data_past_the_size_limit_is_a_lost_stream_unless_it_belongs_to_a_stop() -> None:
    """_too_much is what the listener answers when a line or an event
    passes the size limit. Under any other event the stream is lost and
    no stop is passed on. Under a halt event the stop is passed on
    without its reason."""
    reasons: List[str] = []
    reader = _idle_reader(on_halt=reasons.append)
    assert reader._too_much("message") == (
        halt_stream_module._LOST,
        f"the stream sent more than {halt_stream_module.MAX_LINE_BYTES} bytes without ending a line",
    )
    assert reasons == []
    assert reader._too_much("halt") == (halt_stream_module._HALTED, "")
    assert reasons == ["remote halt"]


# ── The listener ends with the run ──────────────────────────────────


def test_a_stream_ended_by_stop_is_not_called_closed_by_the_backend(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """stop() ends the read of an open stream. That is the run ending,
    not the backend closing the stream, and no log line says otherwise."""
    server = _StopStreamServer(["silent"])
    reader = _reader(server)
    try:
        with caplog.at_level(logging.DEBUG, logger="mesedi.halt_stream"):
            reader.start()
            assert _wait_until(lambda: server.connections >= 1)
            time.sleep(0.2)  # the listener is now reading the stream
            reader.stop()
            assert _ended(reader, 2.0)
    finally:
        reader.stop()
        server.close()
    assert [r.getMessage() for r in caplog.records if r.name == "mesedi.halt_stream"] == []


@pytest.mark.parametrize("outcome", ["lost", "refused"])
def test_a_connection_that_fails_while_the_run_is_ending_says_nothing(
    outcome: str, caplog: pytest.LogCaptureFixture
) -> None:
    """stop() can arrive while an attempt is ending as lost or refused.
    The run is over by then: no warning, and no further attempt."""
    reader = HaltStreamReader(
        execution_id=RUN,
        base_url="http://127.0.0.1:9",
        api_key="mesedi_sk_stop_listener_test",
        on_halt=lambda reason: None,
        reconnect_first_seconds=0.01,
        reconnect_max_seconds=0.01,
    )
    attempts: List[str] = []

    def attempt() -> Any:
        attempts.append(outcome)
        if len(attempts) == 1:
            reader._stop.set()
        return (
            halt_stream_module._LOST if outcome == "lost" else halt_stream_module._REFUSED,
            "HTTP 503" if outcome == "lost" else "HTTP 401",
        )

    with patch.object(reader, "_connect_once", attempt):
        with caplog.at_level(logging.INFO, logger="mesedi.halt_stream"):
            reader._listen()
    assert attempts == [outcome]
    assert [r.getMessage() for r in caplog.records if r.name == "mesedi.halt_stream"] == []


@pytest.mark.parametrize("part", ["silent", "keepalive"])
def test_the_listener_ends_at_once_when_stopped_while_connected(part: str) -> None:
    """On a silent stream the listener thread is blocked waiting for
    the next line, for up to the silence limit; stop() must wake it. On
    a stream with keepalives it must not connect again."""
    server = _StopStreamServer([part])
    reader = _reader(server)
    try:
        reader.start()
        assert _wait_until(lambda: server.connections >= 1)
        time.sleep(0.2)  # the listener is now reading the stream
        reader.stop()
        assert _ended(reader, 2.0), "the listener thread outlived stop()"
        time.sleep(0.3)
        assert server.connections == 1, "the listener connected again after stop()"
    finally:
        reader.stop()
        server.close()
    assert _listener_threads() == []


def test_the_listener_ends_at_once_when_stopped_between_attempts() -> None:
    """The server is refusing for now and the listener is waiting a
    long while before its next attempt. stop() ends that wait at once,
    so nothing of the listener outlives the run."""
    server = _StopStreamServer([503])
    reader = _reader(server, reconnect_first_seconds=60.0, reconnect_max_seconds=60.0)
    try:
        reader.start()
        assert _wait_until(lambda: server.connections >= 1)
        time.sleep(0.2)  # the listener is now in its wait
        reader.stop()
        assert _ended(reader, 2.0), "the listener thread sat out its wait after stop()"
        assert server.connections == 1
    finally:
        reader.stop()
        server.close()
    assert _listener_threads() == []


def test_the_listener_of_a_wrapped_run_ends_with_the_run() -> None:
    """A run that finishes while its listener is still reconnecting
    leaves no listener thread behind."""
    server = _StopStreamServer([503])
    client = _CaptureClient(server.url)
    try:
        with patch.object(wrap_module, "get_client", return_value=client):
            @wrap_module.wrap(budget=Budget(max_wall_clock_seconds=30))
            def agent() -> str:
                assert _wait_until(lambda: server.connections >= 1)
                assert len(_listener_threads()) == 1
                return "done"

            assert agent() == "done"
        assert _wait_until(lambda: _listener_threads() == [], 3.0), "the listener outlived the run"
    finally:
        server.close()
    assert client.ends[0].status == "completed"


class _OpenResponse:
    """Stands in for a streaming response that another thread is
    reading: the extensions that lead to its socket, and whether
    close() was called on it."""

    def __init__(self, extensions: Dict[str, Any]) -> None:
        self.extensions = extensions
        self.closed = False

    def close(self) -> None:
        self.closed = True


class _NetworkStream:
    """Stands in for httpx's network stream: it hands out its socket,
    or raises when it has none to give."""

    def __init__(self, sock: Any) -> None:
        self._sock = sock

    def get_extra_info(self, name: str) -> Any:
        if isinstance(self._sock, Exception):
            raise self._sock
        return self._sock if name == "socket" else None


def test_waking_the_reader_shuts_its_socket_down_and_does_not_close_it() -> None:
    """_wake_reader ends a read that another thread is blocked in. The
    socket is shut down, which wakes that thread at once, and is left
    open for the thread that reads it to close."""
    ours, theirs = socket.socketpair()
    ours.settimeout(5.0)
    got: List[Any] = []

    def read() -> None:
        try:
            got.append(ours.recv(16))
        except OSError as exc:
            got.append(exc)

    reading = threading.Thread(target=read, daemon=True)
    resp = _OpenResponse({"network_stream": _NetworkStream(ours)})
    try:
        reading.start()
        time.sleep(0.2)  # the thread is now blocked in its read
        assert got == []
        halt_stream_module._wake_reader(resp)
        reading.join(2.0)
        assert not reading.is_alive(), "the blocked read was not woken"
        assert got == [b""], got
        assert ours.fileno() != -1, "the socket was closed from the other thread"
        assert not resp.closed
    finally:
        theirs.close()
        reading.join(6.0)
        ours.close()


@pytest.mark.parametrize(
    "extensions",
    [
        {},
        {"network_stream": None},
        {"network_stream": _NetworkStream(None)},
        {"network_stream": _NetworkStream(RuntimeError("no socket here"))},
    ],
    ids=["no network stream", "network stream is None", "stream without a socket", "stream that raises"],
)
def test_waking_a_reader_whose_socket_cannot_be_reached_closes_the_response(
    extensions: Dict[str, Any],
) -> None:
    resp = _OpenResponse(extensions)
    halt_stream_module._wake_reader(resp)
    assert resp.closed


def test_waking_a_reader_whose_socket_is_already_closed_raises_nothing() -> None:
    """The other end closed the stream first, and the reading thread
    closed the socket. Shutting it down again fails, and that failure
    stays inside _wake_reader."""
    ours, theirs = socket.socketpair()
    ours.close()
    theirs.close()
    resp = _OpenResponse({"network_stream": _NetworkStream(ours)})
    halt_stream_module._wake_reader(resp)
    assert not resp.closed
