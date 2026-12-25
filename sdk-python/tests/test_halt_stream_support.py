"""What the stop listener tests share. This file holds no tests.

A small local server that plays one scripted part per connection, the
stream's bytes as the server sends them, and the helpers that start a
listener against that server and wait for what it does. Used by
test_halt_stream_reconnect.py, test_halt_stream_limits_and_end.py and
test_halt_stream_kept_stop.py.
"""

from __future__ import annotations

import importlib
import socket
import sys
import threading
import time
import traceback
from typing import Any, Callable, List, Optional

import pytest

from mesedi.halt_stream import HaltStreamReader

halt_stream_module = importlib.import_module("mesedi.halt_stream")

# The package's `from mesedi.wrap import wrap` shadows the submodule
# attribute with the function; importlib returns the real modules.
wrap_module = importlib.import_module("mesedi.wrap")
observe_module = importlib.import_module("mesedi.observe")

RUN = "exec_stoplistener"
OPEN = b"HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nConnection: close\r\n\r\n"
SUBSCRIBED = b": subscribed execution=" + RUN.encode() + b"\n\n"
HALT = b'event: halt\ndata: {"reason": "stopped from the dashboard"}\n\n'
# What the server sends before it closes a stream at its lifetime cap.
STREAM_END = b'event: stream-end\ndata: {"reason":"max_lifetime"}\n\n'
# The headers of a server from before the stream-end event, as its Go
# HTTP server writes them: the stream is sent in chunks and the
# connection is kept open.
EARLIER_OPEN = (
    b"HTTP/1.1 200 OK\r\n"
    b"Cache-Control: no-cache, no-transform\r\n"
    b"Connection: keep-alive\r\n"
    b"Content-Type: text/event-stream\r\n"
    b"X-Accel-Buffering: no\r\n"
    b"Transfer-Encoding: chunked\r\n\r\n"
)
# What a proxy that wants a sign-in answers in place of the stream.
PAGE = b"<html><body>Please sign in to the proxy</body></html>"
# How much the flood and the long stop send; the tests that use them
# set the reader's size limit to SMALL_LIMIT.
SMALL_LIMIT = 4096
FLOOD_BYTES = 64 * 1024
# The address of a listener that is never started.
IDLE_URL = "http://127.0.0.1:9"


def _chunk(data: bytes) -> bytes:
    """One chunk of a chunked HTTP body."""
    return f"{len(data):x}\r\n".encode() + data + b"\r\n"


class _StopStreamServer:
    """A local server for the halt stream. Each connection plays the
    next part of the script; the last part repeats.

    Parts:
      "close"      answer 200, send the first line, close
      "silent"     answer 200, send the first line, then nothing
      "keepalive"  answer 200, then a keepalive comment every 50 ms
      "halt"       answer 200, send the first line, then a halt
      "stop-at-once"  answer 200 with the first line and a halt in one
                   send, as a server that kept a stop for the run does
                   when its two writes leave together
      "hold"       like "silent", and send a halt when release() is called
      "announce"   answer 200, send the first line, wait announce_after
                   seconds, send the stream-end event, close
      "announce-now"  like "announce", without the wait
      "page"       answer 200 with a web page, close
      "other-stream"  answer 200 as an event stream whose first line is
                   not the stop stream's, then keepalives
      "drip"       answer 200, send the first line, then one byte every
                   20 ms and never a line end
      "drip-from-start"  like "drip", without the first line
      "flood"      answer 200, send the first line, then FLOOD_BYTES
                   with no line end, then nothing
      "long-stop"  answer 200, send the first line, then a halt whose
                   reason is FLOOD_BYTES long
      "cut-after"  answer 200, send the first line, close after
                   cut_after seconds, as a proxy with an idle limit does
      "earlier"    what a server from before the stream-end event
                   sends: its headers, the first line and keepalives
                   as chunks, and a halt when release() is called
      an integer   answer with that status and close
    """

    def __init__(self, script: List[Any], announce_after: float = 0.1, cut_after: float = 0.3) -> None:
        self.script = list(script)
        self.announce_after = announce_after
        self.cut_after = cut_after
        # When each "cut-after" connection was closed.
        self.cut_at: List[float] = []
        self.connections = 0
        self.connected_at: List[float] = []
        self.announced_at: List[float] = []
        self._release = threading.Event()
        self._closing = threading.Event()
        self._threads: List[threading.Thread] = []
        self.sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self.sock.bind(("127.0.0.1", 0))
        self.sock.listen(64)
        self.url = f"http://127.0.0.1:{self.sock.getsockname()[1]}"
        self._accepting = threading.Thread(target=self._accept, daemon=True)
        self._accepting.start()

    # Every socket is closed by the thread that reads it, and each
    # thread looks at _closing at least every 50 ms. Closing a socket
    # from another thread does not reliably wake a thread blocked on
    # it, and until that thread wakes the other end sees nothing.

    def _accept(self) -> None:
        self.sock.settimeout(0.05)
        try:
            while not self._closing.is_set():
                try:
                    conn, _ = self.sock.accept()
                except socket.timeout:
                    continue
                except OSError:
                    return
                part = self.script[min(self.connections, len(self.script) - 1)]
                self.connected_at.append(time.monotonic())
                self.connections += 1
                thread = threading.Thread(target=self._play, args=(conn, part), daemon=True)
                self._threads.append(thread)
                thread.start()
        finally:
            self.sock.close()

    def _play(self, conn: socket.socket, part: Any) -> None:
        try:
            conn.settimeout(0.05)
            request = b""
            while b"\r\n\r\n" not in request:
                if self._closing.is_set():
                    return
                try:
                    chunk = conn.recv(4096)
                except socket.timeout:
                    continue
                if not chunk:
                    return
                request += chunk
            conn.settimeout(5.0)
            if isinstance(part, int):
                conn.sendall(f"HTTP/1.1 {part} Refused\r\nContent-Length: 0\r\nConnection: close\r\n\r\n".encode())
                return
            if part == "page":
                conn.sendall(
                    b"HTTP/1.1 200 OK\r\nContent-Type: text/html\r\nContent-Length: "
                    + str(len(PAGE)).encode() + b"\r\nConnection: close\r\n\r\n" + PAGE
                )
                return
            if part == "other-stream":
                conn.sendall(OPEN + b"data: hello\n\n")
                while not self._closing.wait(0.05):
                    conn.sendall(b": keepalive\n\n")
                return
            if part == "drip-from-start":
                conn.sendall(OPEN)
                while not self._closing.wait(0.02):
                    conn.sendall(b"x")
                return
            if part == "earlier":
                conn.sendall(EARLIER_OPEN + _chunk(SUBSCRIBED))
                while not self._closing.is_set():
                    if self._release.wait(0.05):
                        conn.sendall(_chunk(HALT))
                        return
                    conn.sendall(_chunk(b": keepalive\n\n"))
                return
            if part == "stop-at-once":
                conn.sendall(OPEN + SUBSCRIBED + HALT)
                return
            conn.sendall(OPEN + SUBSCRIBED)
            if part == "cut-after":
                if not self._closing.wait(self.cut_after):
                    self.cut_at.append(time.monotonic())
                return
            if part == "drip":
                while not self._closing.wait(0.02):
                    conn.sendall(b"x")
                return
            if part == "flood":
                conn.sendall(b"x" * FLOOD_BYTES)
                self._closing.wait(30.0)
                return
            if part == "long-stop":
                conn.sendall(b'event: halt\ndata: {"reason": "' + b"x" * FLOOD_BYTES + b'"}\n\n')
                return
            if part == "close":
                return
            if part == "halt":
                conn.sendall(HALT)
                return
            if part in ("announce", "announce-now"):
                if part == "announce" and self._closing.wait(self.announce_after):
                    return
                self.announced_at.append(time.monotonic())
                conn.sendall(STREAM_END)
                return
            if part == "keepalive":
                while not self._closing.wait(0.05):
                    conn.sendall(b": keepalive\n\n")
                return
            if part == "hold":
                while not self._closing.is_set():
                    if self._release.wait(0.05):
                        conn.sendall(HALT)
                        return
                return
            # "silent": hold the connection open and send nothing more.
            self._closing.wait(30.0)
        except OSError:
            pass
        finally:
            conn.close()

    def release(self) -> None:
        """Press stop: every "hold" connection now sends its halt."""
        self._release.set()

    def close(self) -> None:
        self._closing.set()
        self._accepting.join(2.0)
        for thread in list(self._threads):
            thread.join(2.0)


def _reader(server: _StopStreamServer, on_halt: Optional[Callable[[str], None]] = None, **kwargs: Any) -> HaltStreamReader:
    kwargs.setdefault("reconnect_first_seconds", 0.02)
    kwargs.setdefault("reconnect_max_seconds", 0.05)
    return HaltStreamReader(
        execution_id=RUN,
        base_url=server.url,
        api_key="mesedi_sk_stop_listener_test",
        on_halt=on_halt or (lambda reason: None),
        **kwargs,
    )


def _idle_reader(on_halt: Optional[Callable[[str], None]] = None, **kwargs: Any) -> HaltStreamReader:
    """A listener that is never started, for the cases that call one of
    its methods directly. Nothing connects to its address."""
    return HaltStreamReader(
        execution_id=RUN,
        base_url=IDLE_URL,
        api_key="mesedi_sk_stop_listener_test",
        on_halt=on_halt or (lambda reason: None),
        **kwargs,
    )


def _wait_until(condition: Callable[[], bool], seconds: float = 5.0) -> bool:
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        if condition():
            return True
        time.sleep(0.01)
    return condition()


def _listener_threads() -> List[threading.Thread]:
    return [t for t in threading.enumerate() if t.name.startswith("mesedi-halt-stream-")]


def _ended(reader: HaltStreamReader, seconds: float = 3.0) -> bool:
    """True when the listener's thread has ended. When it has not, says
    where it is, so a failure names the call it is stuck in."""
    thread = reader._thread
    assert thread is not None
    thread.join(timeout=seconds)
    if thread.is_alive() and thread.ident is not None:
        frame = sys._current_frames().get(thread.ident)
        if frame is not None:
            print("the listener thread is still in:\n" + "".join(traceback.format_stack(frame)[-12:]))
    return not thread.is_alive()


def _said(caplog: pytest.LogCaptureFixture, level: int) -> List[str]:
    """The listener's log lines at exactly this level."""
    return [
        r.getMessage() for r in caplog.records
        if r.name == "mesedi.halt_stream" and r.levelno == level
    ]


class _CaptureClient:
    """Stands in for the configured client: wrap reads base_url and
    api_key from it for the stop listener, and hands it the run."""

    api_key = "mesedi_sk_stop_listener_test"

    def __init__(self, base_url: str) -> None:
        self.base_url = base_url
        self.ends: List[Any] = []

    def submit_event(self, event: Any) -> None:
        pass

    def submit_execution_start(self, execution: Any) -> None:
        pass

    def submit_execution_end(self, execution: Any) -> None:
        self.ends.append(execution)
