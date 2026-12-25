"""Sending again after a busy answer that ends the connection.

When the server is short of memory it stops a request, answers 429 with
``Retry-After`` and ``Connection: close``, and closes that connection.
The SDK then sends the same request again, and it has to go out on a
new connection and be delivered there. The rule is the same in both
SDKs.

The backend here is a real socket that speaks as the server does: the
busy answer states its length and says the connection ends, the backend
says it will send no more, reads on until the SDK closes its side, and
closes. Every later connection is answered 200. So the tests see which
connection each request arrived on.

Twin of sdk-typescript/src/busy_answer_new_connection.test.ts.
"""

from __future__ import annotations

import json
import logging
import random
import socket
import string
import threading
from typing import Any, Dict, List, Optional

import httpx
import pytest
import zstandard

from mesedi.client import MesediClient
from mesedi.events import Event, Execution, Status

RUN = "exec-busy-answer-test"
BUSY_BODY = json.dumps({
    "error": "the server is holding as much in memory for requests as its budget allows "
    "(MESEDI_UPLOAD_MEMORY_MB); try again in 10 seconds",
    "ok": False,
}).encode() + b"\n"


class _Backend:
    """Answers the first ``busy`` requests the way the server answers a
    request it has stopped, and every other request 200.

    ``early`` makes it give the busy answer as soon as it has read that
    many bytes of the request's body, before the rest has arrived, as
    the server does when it stops a request whose body is still coming
    in. ``over`` makes it stop only a request whose body is larger than
    that many bytes; smaller ones are answered 200.
    """

    def __init__(self, busy: int = 1, early: Optional[int] = None, over: int = -1) -> None:
        self._busy_left = busy
        self._early = early
        self._over = over
        self._lock = threading.Lock()
        self.requests: List[Dict[str, Any]] = []
        # For each connection, in the order they were opened: how it
        # ended. "client closed" is the SDK closing its side after the
        # backend said it would send no more.
        self.connections: List[Dict[str, Any]] = []
        self._threads: List[threading.Thread] = []
        self._sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self._sock.bind(("127.0.0.1", 0))
        self._sock.listen(16)
        self.url = "http://127.0.0.1:%d" % self._sock.getsockname()[1]
        self._accepting = threading.Thread(target=self._accept, daemon=True)
        self._accepting.start()

    def close(self) -> None:
        self._sock.close()
        self._accepting.join(timeout=5)
        for t in self._threads:
            t.join(timeout=5)

    def _accept(self) -> None:
        while True:
            try:
                conn, _ = self._sock.accept()
            except OSError:
                return
            with self._lock:
                index = len(self.connections)
                self.connections.append({"requests": 0, "ended": "open"})
            t = threading.Thread(target=self._serve, args=(conn, index), daemon=True)
            self._threads.append(t)
            t.start()

    def _serve(self, conn: socket.socket, index: int) -> None:
        conn.settimeout(10)
        buf = b""
        try:
            while True:
                while b"\r\n\r\n" not in buf:
                    chunk = conn.recv(65536)
                    if not chunk:
                        self.connections[index]["ended"] = "client closed"
                        return
                    buf += chunk
                head, buf = buf.split(b"\r\n\r\n", 1)
                lines = head.decode("latin-1").split("\r\n")
                method, path, _ = lines[0].split(" ", 2)
                headers = {k.strip().lower(): v.strip() for k, v in (line.split(":", 1) for line in lines[1:])}
                length = int(headers.get("content-length", "0"))
                with self._lock:
                    busy = self._busy_left > 0 and length > self._over
                    if busy:
                        self._busy_left -= 1
                    self.connections[index]["requests"] += 1
                entry: Dict[str, Any] = {
                    "connection": index, "method": method, "path": path, "busy": busy,
                    "encoding": headers.get("content-encoding"), "length": length,
                }
                want = length
                if busy and self._early is not None:
                    want = min(length, self._early)
                while len(buf) < want:
                    chunk = conn.recv(65536)
                    if not chunk:
                        self.connections[index]["ended"] = "client closed mid-request"
                        return
                    buf += chunk
                if not busy:
                    entry["body"], buf = buf[:length], buf[length:]
                    with self._lock:
                        self.requests.append(entry)
                    conn.sendall(
                        b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 11\r\n\r\n"
                        b'{"ok":true}'
                    )
                    continue
                entry["body_read_before_answer"] = len(buf)
                with self._lock:
                    self.requests.append(entry)
                conn.sendall(
                    b"HTTP/1.1 429 Too Many Requests\r\nConnection: close\r\nContent-Type: application/json\r\n"
                    b"Retry-After: 1\r\nContent-Length: " + str(len(BUSY_BODY)).encode() + b"\r\n\r\n" + BUSY_BODY
                )
                # Nothing more will be sent; what the SDK still sends is
                # read and thrown away until it closes its side.
                conn.shutdown(socket.SHUT_WR)
                conn.settimeout(5)
                while conn.recv(65536):
                    pass
                self.connections[index]["ended"] = "client closed after the busy answer"
                return
        except OSError as exc:
            self.connections[index]["ended"] = "error: %r" % (exc,)
        finally:
            conn.close()


def _unpacked(request: Dict[str, Any]) -> Any:
    body = request["body"]
    if request["encoding"] == "zstd":
        body = zstandard.ZstdDecompressor().decompress(body, max_output_size=64 << 20)
    return json.loads(body)


def _client(backend: _Backend, flush_interval_ms: int = 20) -> MesediClient:
    return MesediClient(
        api_key="mesedi_sk_busy_answer_test", base_url=backend.url, flush_interval_ms=flush_interval_ms
    )


def _event(n: int = 1, pad: int = 0) -> Event:
    return Event(
        event_id=f"{RUN}-e{n}",
        execution_id=RUN,
        event_type="llm_call",
        sequence=n,
        payload={"note": "busy answer fixture", "pad": "p" * pad},
    )


def _assert_sent_again_on_a_new_connection(backend: _Backend, method: str, path: str) -> Dict[str, Any]:
    """The request was answered busy on the first connection and
    delivered on a second one; the first carried nothing else and the
    SDK closed it."""
    sent = [r for r in backend.requests if r["method"] == method and r["path"] == path]
    assert [r["busy"] for r in sent] == [True, False], backend.requests
    assert sent[0]["connection"] != sent[1]["connection"], (
        "the request was sent again on the connection the server had ended: %r" % (backend.requests,)
    )
    first = backend.connections[sent[0]["connection"]]
    assert first == {"requests": 1, "ended": "client closed after the busy answer"}, backend.connections
    return sent[1]


def test_an_event_upload_answered_busy_is_sent_again_on_a_new_connection(
    caplog: pytest.LogCaptureFixture,
) -> None:
    backend = _Backend()
    client = _client(backend)
    try:
        with caplog.at_level(logging.WARNING, logger="mesedi.shipper"):
            client.submit_event(_event())
            assert client.flush(timeout=20.0)
        stats = client.stats()
    finally:
        client.close()
        backend.close()
    delivered = _assert_sent_again_on_a_new_connection(backend, "POST", "/events")
    assert [e["event_id"] for e in _unpacked(delivered)] == [f"{RUN}-e1"]
    assert (stats.delivered, stats.rejected, stats.retries_exhausted) == (1, 0, 0), stats
    assert caplog.records == [], [r.getMessage() for r in caplog.records]


def test_a_run_end_answered_busy_is_sent_again_on_a_new_connection(
    caplog: pytest.LogCaptureFixture,
) -> None:
    backend = _Backend()
    client = _client(backend)
    try:
        with caplog.at_level(logging.WARNING, logger="mesedi.shipper"):
            client.submit_execution_end(
                Execution(execution_id=RUN, status=Status.COMPLETED, duration_ms=5, ended_at="2026-12-23T00:00:00Z")
            )
            assert client.flush(timeout=20.0)
        stats = client.stats()
    finally:
        client.close()
        backend.close()
    delivered = _assert_sent_again_on_a_new_connection(backend, "PATCH", f"/executions/{RUN}")
    assert _unpacked(delivered)["status"] == "completed"
    assert (stats.delivered, stats.rejected, stats.retries_exhausted) == (1, 0, 0), stats
    assert caplog.records == [], [r.getMessage() for r in caplog.records]


def test_an_upload_answered_busy_before_its_body_has_arrived_is_sent_again_whole() -> None:
    """The server can stop an upload while its body is still coming in.
    The busy answer is then on the wire before the SDK has finished
    sending; the SDK still reads it, and sends the whole upload again
    on a new connection."""
    backend = _Backend(early=16 << 10, over=256 << 10)
    # With a long pause between timed sends, the 100 events below go out
    # together when the hundredth is queued, as one full batch.
    client = _client(backend, flush_interval_ms=60_000)
    try:
        # 100 events of 24 KB that do not compress away: one upload of
        # about 2 MB on the wire. Each is under the 32 KB an event's
        # payload may be before the SDK cuts it. The backend stops the
        # first upload over 256 KB.
        rng = random.Random(20261223)
        letters = string.ascii_letters + string.digits
        events = [
            Event(
                event_id=f"{RUN}-big{n}",
                execution_id=RUN,
                event_type="llm_call",
                sequence=n,
                payload={"pad": "".join(rng.choices(letters, k=24_000))},
            )
            for n in range(1, 101)
        ]
        for e in events:
            client.submit_event(e)
        assert client.flush(timeout=30.0)
        stats = client.stats()
    finally:
        client.close()
        backend.close()
    sent = [r for r in backend.requests if r["path"] == "/events"]
    stopped = [r for r in sent if r["busy"]]
    assert len(stopped) == 1, [(r["busy"], r["length"]) for r in sent]
    assert stopped[0]["body_read_before_answer"] < stopped[0]["length"], stopped
    assert backend.connections[stopped[0]["connection"]] == {
        "requests": 1, "ended": "client closed after the busy answer",
    }, backend.connections
    delivered = [e["event_id"] for r in sent if not r["busy"] for e in _unpacked(r)]
    assert sorted(delivered) == sorted(e.event_id for e in events), delivered
    assert all(r["connection"] != stopped[0]["connection"] for r in sent if not r["busy"]), sent
    assert (stats.rejected, stats.retries_exhausted) == (0, 0), stats


def test_the_direct_calls_meet_the_busy_answer_and_the_next_call_is_answered() -> None:
    """update_execution and send_events do not retry: a busy answer is
    raised to the caller. The connection it came on is not used again,
    so the caller's next call is answered."""
    backend = _Backend(busy=2)
    client = _client(backend)
    ended = Execution(execution_id=RUN, status=Status.COMPLETED, duration_ms=5, ended_at="2026-12-23T00:00:00Z")
    try:
        with pytest.raises(httpx.HTTPStatusError) as raised:
            client.update_execution(ended)
        assert raised.value.response.status_code == 429
        assert raised.value.response.headers["Retry-After"] == "1"
        with pytest.raises(httpx.HTTPStatusError) as raised:
            client.send_events([_event()])
        assert raised.value.response.status_code == 429
        assert client.update_execution(ended) == {"ok": True}
        assert client.send_events([_event()])["ok"] is True
    finally:
        client.close()
        backend.close()
    assert [(r["method"], r["busy"]) for r in backend.requests] == [
        ("PATCH", True), ("POST", True), ("PATCH", False), ("POST", False),
    ], backend.requests
    # Each busy answer ended its connection; the calls that followed
    # went out on a third one, which was then kept for both.
    assert [c["requests"] for c in backend.connections] == [1, 1, 2], backend.connections
    assert [c["ended"] for c in backend.connections[:2]] == ["client closed after the busy answer"] * 2
