"""Event uploads are split to stay under the backend's request limit.

The backend refuses a request body over 8 MB by default, measured after
decompression, and a project can change that with its
requests.body_limit_mb setting. The SDK splits a batch by size so any
batch size keeps arriving in full, in order.
"""

from __future__ import annotations

import json
from typing import Any, List

import httpx
import pytest

from mesedi._shipper import DEFAULT_MAX_REQUEST_BYTES, EventShipper, encode_event_batches
from mesedi.client import MesediClient
from mesedi.events import Event


def _event(n: int, pad: int = 150) -> Event:
    return Event(event_id=f"run-e{n}", execution_id="run", event_type="tool_call",
                 sequence=n, payload={"tool_name": "t", "n": n, "pad": "x" * pad})


def _body(request: httpx.Request) -> bytes:
    """The body as the backend measures it: after decompression."""
    if request.headers.get("content-encoding") == "zstd":
        zstandard = pytest.importorskip("zstandard")
        return zstandard.ZstdDecompressor().decompressobj().decompress(request.content)
    return request.content


def test_the_default_matches_the_backend_default() -> None:
    assert DEFAULT_MAX_REQUEST_BYTES == 8 * 1024 * 1024


def test_each_body_is_what_json_dumps_gives_for_its_slice() -> None:
    dicts = [_event(n).to_dict() for n in range(40)]
    uploads = encode_event_batches(dicts, 1000)
    assert len(uploads) > 1
    start = 0
    for count, body in uploads:
        assert len(body) <= 1000
        assert body == json.dumps(dicts[start:start + count], separators=(",", ":")).encode("utf-8")
        start += count
    assert start == len(dicts)


def test_a_body_exactly_at_the_limit_is_not_split() -> None:
    dicts = [_event(n).to_dict() for n in range(5)]
    whole = json.dumps(dicts, separators=(",", ":")).encode("utf-8")
    assert encode_event_batches(dicts, len(whole)) == [(5, whole)]
    assert len(encode_event_batches(dicts, len(whole) - 1)) == 2


def test_bytes_are_counted_not_characters() -> None:
    dicts = [_event(1, pad=0).to_dict(), {**_event(2, pad=0).to_dict(), "payload": {"s": "\u00e9" * 100}}]
    whole = json.dumps(dicts, separators=(",", ":")).encode("utf-8")
    assert len(encode_event_batches(dicts, len(whole))) == 1
    assert len(encode_event_batches(dicts, len(whole) - 1)) == 2


def test_a_limit_of_zero_sends_one_body() -> None:
    dicts = [_event(n).to_dict() for n in range(30)]
    assert len(encode_event_batches(dicts, 0)) == 1


def test_an_event_larger_than_the_limit_goes_alone() -> None:
    dicts = [_event(1).to_dict(), _event(2, pad=5000).to_dict(), _event(3).to_dict()]
    assert [count for count, _ in encode_event_batches(dicts, 1000)] == [1, 1, 1]


def test_the_shipper_splits_a_batch_and_keeps_its_order() -> None:
    sizes: List[int] = []
    sent: List[Any] = []

    def handler(request: httpx.Request) -> httpx.Response:
        if request.url.path == "/events":
            body = _body(request)
            sizes.append(len(body))
            sent.extend(json.loads(body))
        return httpx.Response(200, json={"ok": True})

    http = httpx.Client(base_url="http://test", transport=httpx.MockTransport(handler))
    shipper = EventShipper(http=http, flush_interval_ms=10, batch_size=50, max_request_bytes=2000)
    try:
        for n in range(1, 51):
            shipper.submit_event(_event(n))
        assert shipper.flush(timeout=5.0)
    finally:
        shipper.shutdown()
    assert [e["event_id"] for e in sent] == [f"run-e{n}" for n in range(1, 51)]
    assert len(sizes) > 1 and max(sizes) <= 2000
    stats = shipper.stats()
    assert stats.delivered == len(sizes) and stats.lost == 0


def test_send_events_splits_and_adds_the_replies_together() -> None:
    calls: List[int] = []

    def handler(request: httpx.Request) -> httpx.Response:
        events = json.loads(_body(request))
        calls.append(len(events))
        refused = [{"event_id": events[0]["event_id"], "reason": "test"}]
        return httpx.Response(200, json={"ok": True, "accepted": len(events) - 1,
                                         "rejected": 1, "refused": refused})

    client = MesediClient(api_key="mesedi_sk_test", base_url="http://test", max_request_bytes=2000)
    client._http = httpx.Client(base_url="http://test", transport=httpx.MockTransport(handler))
    try:
        reply = client.send_events([_event(n) for n in range(1, 31)])
    finally:
        client._shipper.shutdown()
    assert len(calls) > 1 and sum(calls) == 30
    assert reply["ok"] is True
    assert reply["accepted"] == 30 - len(calls) and reply["rejected"] == len(calls)
    assert len(reply["refused"]) == len(calls)
