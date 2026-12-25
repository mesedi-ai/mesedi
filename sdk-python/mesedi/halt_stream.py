"""
SSE halt-stream reader, sub-slice 21b.2.

When `@mesedi.wrap` is entered with a `budget=Budget(...)` set, the
wrap layer spawns a `HaltStreamReader` daemon thread for the lifetime
of the execution. The thread opens an HTTP stream to
`GET /executions/{id}/halt-stream` (a Server-Sent Events endpoint
shipped in sub-slice 21b.1). When the backend pushes an
`event: halt` frame, the reader parses the reason and calls
`tracker.signal_remote_halt(reason)`. The next halt-safe-boundary
check inside the wrapped agent code then raises `MesediHalt` with
`trigger="remote_signal"`.

Design points:

  - **Daemon thread.** The reader is `daemon=True` so it can't prevent
    process shutdown. When `@wrap` exits (normally or via halt /
    crash), it calls `reader.stop()` which sets a stop event and
    closes the streaming HTTP connection, the reader thread sees
    the close and exits cleanly.

  - **Fail-open posture.** A subscription that fails (backend
    unreachable, 4xx/5xx response, network blip) never crashes the
    wrapped agent, which keeps running with whatever local budget it
    was given.

  - **Connected means the stop stream itself answered.** The reader
    counts itself connected when the answer is 200, says it is an
    event stream (`Content-Type: text/event-stream`), and its first
    line is the comment every backend writes once the stream is
    registered (`: subscribed execution=...`). A 200 that is anything
    else, such as a proxy's sign-in page, is a failed attempt like any
    other: the reader waits and tries again, and never says it is
    connected.

  - **Reconnects while the run is going.** When the stream closes,
    errors, or brings no complete line for 45 seconds (the backend
    sends a `: keepalive` comment every 15, so that is three missed
    in a row), the reader connects again, waiting a little longer
    after each failure up to a cap. The 45 seconds are counted from
    the last complete line, so bytes that never end a line do not
    hold the stream open, and a line that passes 1 MiB without ending
    is given up at once and its bytes are let go. Until 0.15.0 the
    reader gave up for good at the first failure and said so only at
    debug level, so a stop pressed afterwards never reached the agent
    and nothing told the developer. An answer that trying again
    cannot change (400, 401, 403, 404) ends the reader.

  - **A planned end is not a loss.** The backend ends every stream
    after one hour and says so first with a `stream-end` event. The
    reader then connects again at once and logs only at debug level.
    If that connection fails, it is a loss like any other. A stream
    that closes without the event (also every stream of a backend from
    before the event) is a loss.

  - **A stream that was connected comes straight back.** A stream that
    was connected for at least 5 seconds and then closed or went
    silent is connected again at once, with no wait, so behind a proxy
    that cuts idle connections the reader is connected nearly all the
    time. The growing wait is for attempts that fail to connect, and
    for streams that end within 5 seconds of connecting, so nothing
    can make the reader connect in a tight loop.

  - **One warning per run.** The first time the connection is lost or
    refused, one warning says what becomes of a stop sent while the
    listener is not connected: a server that keeps stops sends it when
    the listener connects again, and a server that does not keep them
    never sends it. Later changes
    (connected again, lost again) are logged at info level, every
    failed attempt at debug level. After the warning, a stream that
    was connected for at least 5 seconds and is connected again at
    once is logged at debug level only; if that reconnect fails, the
    loss is logged at info level as before.

  - **One-shot semantics.** After the reader fires
    `tracker.signal_remote_halt()`, it returns. The backend closes
    the SSE connection after the same event; both sides agree the
    halt is a single signal per subscription.

  - **No SDK API surface.** `HaltStreamReader` is internal, customers
    don't construct it directly. It's exposed only to `wrap.py`'s
    halt-safe setup code.
"""

from __future__ import annotations

import json
import logging
import random
import re
import socket
import threading
import time
from typing import Callable, List, Optional, Tuple

import httpx

logger = logging.getLogger("mesedi.halt_stream")

# Connect timeout for the SSE stream. We don't want to hang the
# wrapped agent's startup if the backend is unreachable, fail-fast,
# fall back to local-budget-only operation.
_CONNECT_TIMEOUT_SECONDS = 5.0

# The backend sends a `: keepalive` comment every 15 seconds. A stream
# that has brought no complete line for three of them is treated as
# dead: a proxy that dropped the connection without telling either
# side looks exactly like this. The time is counted from the last
# complete line, not from the last byte, so a stream that sends bytes
# and never ends a line is given up after the same wait.
SILENCE_SECONDS = 45.0

# What makes an answer the stop stream. Every backend sends both, the
# header with its 200 and the line as soon as the stream is registered
# to receive stops, so the line's arrival is what makes "a stop sent
# from now on reaches this run" true.
EVENT_STREAM_TYPE = "text/event-stream"
SUBSCRIBED_PREFIX = ": subscribed"

# The most bytes of one line the reader holds while the line has not
# ended, and the most data one event may carry. A stream that passes
# either is given up as lost and the bytes are let go. The backend's
# own lines are a few dozen bytes; only the reason of a stop can be
# long, and a stop whose reason is longer than this still stops the
# run, with the reason left out.
MAX_LINE_BYTES = 1024 * 1024

# The wait before connecting again after an attempt that failed to
# connect: this long after the first failure, doubling after each
# further one, never more than the cap. Each wait is shortened by a
# random part of up to half, so the runs of one process (or of many,
# after a backend restart) do not all reconnect in the same instant.
RECONNECT_FIRST_SECONDS = 1.0
RECONNECT_MAX_SECONDS = 30.0

# A stream that was connected for at least this long and then closed
# or went silent is connected again at once, with no wait, and the
# wait starts over from the first. That is what a proxy with an idle
# limit does to a healthy stream, as often as every few seconds, and a
# stop sent during a wait would be missed. A stream that ended sooner
# is followed by the growing wait above, so something that accepts
# each connection and closes it straight away cannot make the reader
# connect in a tight loop: at the worst there is one connection every
# 5 seconds.
RECONNECT_AT_ONCE_AFTER_SECONDS = 5.0

# The event the backend sends before it closes a stream on purpose, at
# the stream's lifetime cap of one hour. A stream that ends after it
# was not lost: the reader connects again at once and warns nobody.
STREAM_END_EVENT = "stream-end"

# Answers that trying again cannot change, so the reader ends rather
# than asking forever: 400 (the backend refuses this SDK's schema
# version), 401 (the key is not accepted), 403 (the key may not listen
# for halts), 404 (no halt stream at this address: a wrong base_url,
# or a backend from before the stream existed). The backend does not
# answer 404 for a run it has not seen yet; it accepts the stream and
# waits. Every other answer (408, 429, 5xx) may pass, and is retried.
NO_RETRY_STATUSES = frozenset({400, 401, 403, 404})

# What one connection attempt came to.
_HALTED = "halted"      # a halt arrived and was passed on
_STOPPED = "stopped"    # stop() was called
_LOST = "lost"          # closed, failed or silent: connect again
_PLANNED = "planned"    # the backend said it was closing: connect again
_REFUSED = "refused"    # an answer trying again cannot change


class HaltStreamReader:
    """Background thread that subscribes to the backend's SSE
    halt-stream for one execution and signals remote halts.

    Owned by the `@wrap` invocation that created it. Started after
    the execution-id is allocated and before the wrapped function
    runs; stopped after the wrapped function returns (or halts, or
    crashes).
    """

    def __init__(
        self,
        execution_id: str,
        base_url: str,
        api_key: str,
        on_halt: Callable[[str], None],
        schema_version: str = "1",
        silence_seconds: float = SILENCE_SECONDS,
        reconnect_first_seconds: float = RECONNECT_FIRST_SECONDS,
        reconnect_max_seconds: float = RECONNECT_MAX_SECONDS,
        reconnect_at_once_after_seconds: Optional[float] = None,
    ):
        self._execution_id = execution_id
        self._base_url = base_url.rstrip("/")
        self._api_key = api_key
        self._on_halt = on_halt
        self._schema_version = schema_version
        self._silence_seconds = silence_seconds
        self._reconnect_first_seconds = reconnect_first_seconds
        self._reconnect_max_seconds = reconnect_max_seconds
        self._reconnect_at_once_after_seconds = (
            RECONNECT_AT_ONCE_AFTER_SECONDS
            if reconnect_at_once_after_seconds is None
            else reconnect_at_once_after_seconds
        )
        # When the stream of the attempt in progress was connected, by
        # the monotonic clock; None while it is not. Touched only by
        # the reader thread.
        self._connected_since: Optional[float] = None
        # What has been said about the connection so far, so that a run
        # gets one warning and not one per attempt. Touched only by the
        # reader thread.
        self._warned = False
        self._lost = False
        self._stop = threading.Event()
        self._thread: Optional[threading.Thread] = None
        # Hold the open httpx Response so .stop() can close it
        # promptly, otherwise the reader thread blocks in
        # iter_lines() until the next keepalive arrives or the
        # silence limit passes.
        self._response_lock = threading.Lock()
        self._open_response: Optional[httpx.Response] = None

    def start(self) -> None:
        """Spawn the reader thread. Idempotent, second call is a no-op."""
        if self._thread is not None:
            return
        self._thread = threading.Thread(
            target=self._run,
            daemon=True,
            name=f"mesedi-halt-stream-{self._execution_id[:12]}",
        )
        self._thread.start()

    def stop(self) -> None:
        """Signal the reader to exit and end any open HTTP stream.

        Safe to call multiple times. Does NOT join the thread , 
        daemon=True means it dies with the process; we just unblock
        it so it exits gracefully. A reader waiting to reconnect
        wakes at once and exits without connecting again.
        """
        self._stop.set()
        with self._response_lock:
            resp = self._open_response
            self._open_response = None
        if resp is not None:
            _wake_reader(resp)

    # ── Internal ────────────────────────────────────────────────

    def _run(self) -> None:
        """Thread body. Never lets an exception out: the reader is
        fail-open."""
        try:
            self._listen()
        except Exception as exc:  # noqa: BLE001 fail-open: a listener fault is logged and goes no further
            logger.debug(
                "halt-stream reader crashed (fail-open)",
                extra={"execution_id": self._execution_id, "error": str(exc)},
            )

    def _listen(self) -> None:
        """Keep one stream open for as long as the run is going:
        connect, read until the stream ends, wait, connect again."""
        wait = self._reconnect_first_seconds
        while not self._stop.is_set():
            began = time.monotonic()
            self._connected_since = None
            outcome, why = self._connect_once()
            if outcome in (_HALTED, _STOPPED) or self._stop.is_set():
                return
            if outcome == _REFUSED:
                self._note_refused(why)
                return
            held = time.monotonic() - began
            if outcome == _PLANNED:
                if held >= self._reconnect_first_seconds:
                    # Routine: the backend closed the stream at its
                    # lifetime cap and said so. Nothing was lost, so
                    # no warning and no wait.
                    wait = self._reconnect_first_seconds
                    continue
                # A stream that announced its end within moments of
                # opening. The backend does not do that; whatever did
                # is answered at the pace of any other reconnect, still
                # without a warning, so it cannot make the reader
                # connect in a tight loop.
            else:
                connected_for = (
                    time.monotonic() - self._connected_since
                    if self._connected_since is not None else 0.0
                )
                if (
                    self._connected_since is not None
                    and connected_for >= self._reconnect_at_once_after_seconds
                ):
                    # The stream was really connected for a while and
                    # then closed or went silent, as behind a proxy
                    # with an idle limit. Connect again at once: a stop
                    # sent during a wait would be missed.
                    wait = self._reconnect_first_seconds
                    if self._warned:
                        # The run has had its warning. A stream that
                        # is cut again and again and comes straight
                        # back is told at debug level only, not twice
                        # at info level every few seconds for hours.
                        logger.debug(
                            "halt-stream ended after it was connected, connecting again at once",
                            extra={
                                "execution_id": self._execution_id,
                                "why": why,
                                "connected_seconds": round(connected_for, 1),
                            },
                        )
                    else:
                        self._note_lost(why)
                    continue
                self._note_lost(why)
            pause = wait * (0.5 + random.random() / 2)
            wait = min(wait * 2, self._reconnect_max_seconds)
            # Event.wait returns True the moment stop() is called, so a
            # reader between attempts ends with the run.
            if self._stop.wait(pause):
                return

    def _connect_once(self) -> Tuple[str, str]:
        """Open the stream once and read it until a halt arrives, the
        backend says it is closing the stream, or the stream ends.
        Returns what happened and, for a stream that was lost or
        refused, why in a few words."""
        url = f"{self._base_url}/executions/{self._execution_id}/halt-stream"
        headers = {
            "Authorization": f"Bearer {self._api_key}",
            "X-Mesedi-Schema-Version": self._schema_version,
            "Accept": "text/event-stream",
        }
        # Connect timeout caps how long we'll wait to establish the
        # subscription. The read timeout is the silence limit: the
        # backend's `: keepalive` comments every 15s keep a healthy
        # stream well inside it, and a stream that sends nothing for
        # that long raises httpx.ReadTimeout and is connected again.
        # write/pool timeouts are conservative because neither path
        # matters for a single GET stream.
        timeout = httpx.Timeout(
            connect=_CONNECT_TIMEOUT_SECONDS,
            read=self._silence_seconds,
            write=10.0,
            pool=10.0,
        )
        # The read timeout above starts again at every byte. The watch
        # counts from the last complete line instead, and ends the read
        # when that was the silence limit ago.
        watch: Optional[_SilenceWatch] = None
        lines = _LineBuffer(MAX_LINE_BYTES)
        try:
            with httpx.stream("GET", url, headers=headers, timeout=timeout) as resp:
                if resp.status_code != 200:
                    logger.debug(
                        "halt-stream subscription rejected by backend",
                        extra={
                            "execution_id": self._execution_id,
                            "status_code": resp.status_code,
                        },
                    )
                    why = f"HTTP {resp.status_code}"
                    if resp.status_code in NO_RETRY_STATUSES:
                        return _REFUSED, why
                    return _LOST, why
                # A 200 that does not say it is an event stream is
                # something else answering at this address (a proxy's
                # sign-in page, say), not the stop stream.
                content_type = resp.headers.get("content-type", "")
                if not _is_event_stream(content_type):
                    logger.debug(
                        "halt-stream answer was not an event stream",
                        extra={
                            "execution_id": self._execution_id,
                            "content_type": content_type[:100],
                        },
                    )
                    return _LOST, "the answer was not the stop stream"
                with self._response_lock:
                    self._open_response = resp
                # stop() may have run while this connection was being
                # made, before there was a response for it to close.
                if self._stop.is_set():
                    return _STOPPED, ""
                watch = _SilenceWatch(
                    self._silence_seconds,
                    lambda: _wake_reader(resp),
                    name=f"mesedi-halt-stream-silence-{self._execution_id[:12]}",
                )
                watch.start()

                # SSE parser. We track the current event-type
                # (defaults to "message") and accumulate data lines
                # until a blank line dispatches the event. The
                # backend sends two event types, "halt" and
                # "stream-end", so the parser stays tiny.
                connected = False
                current_event = "message"
                data_buf: List[str] = []
                data_size = 0
                for received in resp.iter_bytes():
                    if self._stop.is_set():
                        return _STOPPED, ""
                    for line in lines.feed(received):
                        # A complete line: the stream is alive.
                        watch.seen()
                        if not connected:
                            # The first line tells the stop stream from
                            # any other event stream, and says the
                            # backend has registered this one.
                            if not line.startswith(SUBSCRIBED_PREFIX):
                                logger.debug(
                                    "halt-stream answer did not begin as the stop stream does",
                                    extra={"execution_id": self._execution_id},
                                )
                                return _LOST, "the answer was not the stop stream"
                            connected = True
                            self._connected_since = time.monotonic()
                            self._note_connected()
                            continue
                        if not line:
                            # Blank line dispatches the accumulated event.
                            if current_event == "halt" and data_buf:
                                self._dispatch_halt("\n".join(data_buf))
                                return _HALTED, ""  # one-shot, done
                            if current_event == STREAM_END_EVENT:
                                logger.debug(
                                    "halt-stream ended by the backend as planned, connecting again",
                                    extra={"execution_id": self._execution_id},
                                )
                                return _PLANNED, ""
                            current_event = "message"
                            data_buf = []
                            data_size = 0
                            continue
                        if line.startswith(":"):
                            # Comment / keepalive, ignore.
                            continue
                        if line.startswith("event:"):
                            current_event = line[len("event:"):].strip() or "message"
                        elif line.startswith("data:"):
                            # `data:` may have a leading space per spec.
                            chunk = line[len("data:"):]
                            if chunk.startswith(" "):
                                chunk = chunk[1:]
                            data_size += len(chunk)
                            if data_size > MAX_LINE_BYTES:
                                return self._too_much(current_event)
                            data_buf.append(chunk)
                    if lines.too_long:
                        # Checked after the lines that came before the
                        # long one, so a stop whose reason is the long
                        # line is known to be a stop.
                        return self._too_much(current_event)
                if self._stop.is_set():
                    # stop() ended this stream; the backend did not.
                    return _STOPPED, ""
                if watch.fired:
                    return _LOST, self._silent_why(lines)
                logger.debug(
                    "halt-stream closed by the backend",
                    extra={"execution_id": self._execution_id},
                )
                return _LOST, "the server closed the stream"
        except httpx.ReadTimeout as exc:
            logger.debug(
                "halt-stream connection failed (fail-open)",
                extra={"execution_id": self._execution_id, "error": str(exc)},
            )
            return _LOST, self._silent_why(lines)
        except httpx.HTTPError as exc:
            logger.debug(
                "halt-stream connection failed (fail-open)",
                extra={"execution_id": self._execution_id, "error": str(exc)},
            )
            if watch is not None and watch.fired:
                # The watch ended the read; the error is only how the
                # read came to notice.
                return _LOST, self._silent_why(lines)
            return _LOST, _describe(exc)
        except Exception as exc:  # noqa: BLE001 any failed read is a lost stream, never a crashed run
            logger.debug(
                "halt-stream read ended with an unexpected error (fail-open)",
                extra={"execution_id": self._execution_id, "error": str(exc)},
            )
            if watch is not None and watch.fired:
                return _LOST, self._silent_why(lines)
            return _LOST, _describe(exc)
        finally:
            if watch is not None:
                watch.cancel()
            lines.clear()
            with self._response_lock:
                self._open_response = None

    def _silent_why(self, lines: "_LineBuffer") -> str:
        """Why a stream that brought no complete line in time was given
        up: it sent nothing at all, or bytes that never ended a line."""
        if lines.pending:
            return f"no complete line received for {self._silence_seconds:g} seconds"
        return f"nothing received for {self._silence_seconds:g} seconds"

    def _too_much(self, current_event: str) -> Tuple[str, str]:
        """A line, or the data of one event, passed MAX_LINE_BYTES. The
        stream is given up as lost. One case is not a loss: the data
        belongs to a stop (`event: halt` came before it), so the stop
        is passed on without its reason, since a stop must stop the run
        whatever its reason weighs."""
        if current_event == "halt":
            logger.debug(
                "halt-stream stop carried a reason too long to keep, passing the stop on without it",
                extra={"execution_id": self._execution_id},
            )
            self._dispatch_halt("")
            return _HALTED, ""
        logger.debug(
            "halt-stream sent more than the reader holds without ending a line or an event",
            extra={"execution_id": self._execution_id},
        )
        return _LOST, f"the stream sent more than {MAX_LINE_BYTES} bytes without ending a line"

    # ── What the developer is told ──────────────────────────────

    def _note_lost(self, why: str) -> None:
        """The stream was lost or refused for now. The first time in a
        run this is the run's one warning; a loss after a reconnect is
        logged at info level, and each failed attempt in between only
        at debug level (in _connect_once)."""
        if not self._warned:
            self._warned = True
            logger.warning(
                "mesedi: the stop listener for run %s is not connected to %s (%s). "
                "A stop sent while the listener is not connected reaches this run only "
                "once the listener is connected again, and only from a server that keeps "
                "stops; a server that does not keep them never sends it. "
                "The SDK keeps trying to reconnect while the run is going.",
                self._execution_id,
                self._base_url,
                why,
            )
        elif not self._lost:
            logger.info(
                "mesedi: the stop listener for run %s lost its connection again (%s); "
                "reconnecting.",
                self._execution_id,
                why,
            )
        self._lost = True

    def _note_connected(self) -> None:
        """The stop stream is open and its first line has arrived.
        Says so only after a loss was reported."""
        if self._lost:
            self._lost = False
            logger.info(
                "mesedi: the stop listener for run %s is connected again; a stop "
                "sent from now on reaches this run.",
                self._execution_id,
            )

    def _note_refused(self, why: str) -> None:
        """The backend gave an answer that trying again cannot change,
        so the reader is ending. The run's one warning if none was
        given yet, an info line otherwise."""
        log = logger.info if self._warned else logger.warning
        self._warned = True
        self._lost = True
        log(
            "mesedi: the stop listener for run %s was refused by %s (%s) and has "
            "ended, because trying again cannot change that answer. A stop sent "
            "for this run will not reach it. Check the API key and the "
            "base_url.",
            self._execution_id,
            self._base_url,
            why,
        )

    def _dispatch_halt(self, raw_data: str) -> None:
        """Parse the data payload and signal the halt back to the wrap.

        Defensive: malformed JSON falls back to a generic reason
        string. The reader's job is to fire the halt, we never want
        a parse glitch to silently swallow the signal.
        """
        reason = "remote halt"
        try:
            data = json.loads(raw_data)
            if isinstance(data, dict) and isinstance(data.get("reason"), str):
                reason = data["reason"]
        except json.JSONDecodeError:
            logger.debug(
                "halt-stream data was not JSON, using generic reason",
                extra={"execution_id": self._execution_id, "raw": raw_data[:200]},
            )
        try:
            self._on_halt(reason)
        except Exception as exc:  # noqa: BLE001 the callback is the caller's code: what it raises is logged
            logger.warning(
                "halt-stream on_halt callback raised, halt may not have fired",
                extra={"execution_id": self._execution_id, "error": str(exc)},
            )


def _describe(exc: BaseException) -> str:
    """A few words for a log line: the error's own text, or its class
    name when it has none."""
    return str(exc) or type(exc).__name__


def _is_event_stream(content_type: str) -> bool:
    """True when a Content-Type header names an event stream, whatever
    parameters (a charset, say) follow the type."""
    return content_type.split(";", 1)[0].strip().lower() == EVENT_STREAM_TYPE


_LINE_END = re.compile(rb"\r\n|\r|\n")


class _LineBuffer:
    """Turns the stream's bytes into lines. A line ends with LF, CRLF
    or CR, as the event-stream format allows. Of a line that has not
    ended yet, at most `limit` bytes are held; one more sets `too_long`
    and lets the held bytes go."""

    def __init__(self, limit: int) -> None:
        self._limit = limit
        self._held = bytearray()
        # A line passed the limit without ending. The stream is of no
        # more use to the reader once this is set.
        self.too_long = False
        # The last chunk ended with CR, which ended a line; an LF that
        # opens the next chunk belongs to that same line end.
        self._after_cr = False

    @property
    def pending(self) -> int:
        """How many bytes of a line that has not ended are held."""
        return len(self._held)

    def clear(self) -> None:
        self._held = bytearray()

    def feed(self, received: bytes) -> List[str]:
        """Take the next bytes of the stream and return the lines they
        complete, without their line ends. The lines completed before a
        line that passes the limit are still returned."""
        if self._after_cr and received[:1] == b"\n":
            received = received[1:]
        if not received:
            return []
        self._after_cr = received.endswith(b"\r")
        out: List[str] = []
        start = 0
        for end in _LINE_END.finditer(received):
            line = bytes(self._held) + received[start:end.start()]
            self._held = bytearray()
            out.append(line.decode("utf-8", errors="replace"))
            start = end.end()
        self._held += received[start:]
        if len(self._held) > self._limit:
            self.clear()
            self.too_long = True
        return out


class _SilenceWatch:
    """Ends the read of a stream that has brought no complete line for
    `limit` seconds.

    The reader is blocked in a read whose own timeout starts again at
    every byte, so the limit is kept by a second thread: it sleeps
    until the limit would be reached, looks at when the last complete
    line came, and either sleeps on or sets `fired` and wakes the
    reader. cancel() ends it at once; it never outlives the stream."""

    def __init__(self, limit: float, wake: Callable[[], None], name: str) -> None:
        self._limit = limit
        self._wake = wake
        self._last_line = time.monotonic()
        self._done = threading.Event()
        self.fired = False
        self._thread = threading.Thread(target=self._run, daemon=True, name=name)

    def start(self) -> None:
        self._last_line = time.monotonic()
        self._thread.start()

    def seen(self) -> None:
        """A complete line arrived."""
        self._last_line = time.monotonic()

    def cancel(self) -> None:
        """End the watch and wait for its thread, so none is left
        behind when the stream's read returns."""
        self._done.set()
        if self._thread.is_alive() and self._thread is not threading.current_thread():
            self._thread.join(timeout=1.0)

    def _run(self) -> None:
        while True:
            left = self._last_line + self._limit - time.monotonic()
            if left <= 0:
                break
            if self._done.wait(left):
                return
        if self._done.is_set():
            return
        self.fired = True
        try:
            self._wake()
        except Exception:  # noqa: BLE001 a wake that fails is harmless: the read timeout still applies
            pass


def _wake_reader(resp: httpx.Response) -> None:
    """End a streaming response from a thread other than the one
    reading it, so that the reader wakes at once.

    The socket is shut down, not closed. A thread blocked reading a
    socket that another thread closes is not reliably woken: on macOS
    it can sleep on until its read timeout, even when the socket was
    shut down a moment before the close. A socket that is only shut
    down always wakes its reader, which then sees the end of the
    stream and closes the response itself. The socket is reached
    through httpx's ``network_stream`` extension; only when that is
    missing is the response closed from here, as it was before 0.15.0.
    """
    sock = None
    try:
        stream = resp.extensions.get("network_stream")
        sock = stream.get_extra_info("socket") if stream is not None else None
    except Exception:  # noqa: BLE001 without the socket the response is closed instead
        sock = None
    try:
        if sock is not None:
            sock.shutdown(socket.SHUT_RDWR)
        else:
            resp.close()
    except Exception:  # noqa: BLE001 a stream that already ended needs no waking
        # A socket the other end already closed cannot be shut down
        # again; its reader has been woken by that close.
        pass
