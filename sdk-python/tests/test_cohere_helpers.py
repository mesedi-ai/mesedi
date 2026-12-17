"""The shared Cohere pieces in mesedi/cohere_helpers.py: the success and
failure event builders, the response readers, and the streaming patchers
and wrappers.

Moved out of cohere_integration.py on 17 December 2026. Cohere streaming
had no test before that day; the async patchers, the wrappers and the
failure paths are tested here.
"""

from __future__ import annotations

import asyncio
import sys
from types import SimpleNamespace
from typing import Any, Dict, List

import pytest

import mesedi
from mesedi import cohere_integration
from mesedi import cohere_helpers as h

wrap_mod = sys.modules["mesedi.wrap"]


class _Capture:
    def __init__(self) -> None:
        self.events: List[Any] = []
        self.base_url = ""
        self.api_key = ""

    def submit_event(self, event: Any) -> None:
        self.events.append(event)

    def submit_execution_start(self, _execution: Any) -> None:
        return

    def submit_execution_end(self, _execution: Any) -> None:
        return


def _swap_client(monkeypatch: Any) -> _Capture:
    cap = _Capture()
    monkeypatch.setattr(cohere_integration, "get_client", lambda *_a, **_k: cap)
    monkeypatch.setattr(wrap_mod, "get_client", lambda *_a, **_k: cap)
    return cap


def _llm_calls(cap: _Capture) -> List[Dict[str, Any]]:
    return [e.payload for e in cap.events if getattr(e.event_type, "value", e.event_type) == "llm_call"]


def _tokens(i: int, o: int) -> Any:
    return SimpleNamespace(input_tokens=i, output_tokens=o)


def test_success_event_carries_the_canonical_fields():
    ev = h._success_event(
        event_id="evt-1", execution_id="exec-1", sequence=2, duration_ms=30, model="command-r",
        system_text="sys", user_message="hi", response_text="hello", input_tokens=4, output_tokens=1,
    )
    assert ev.payload["provider"] == "cohere" and ev.payload["status"] == "ok"
    assert (ev.payload["response_text"], ev.payload["input_tokens"], ev.payload["output_tokens"]) == ("hello", 4, 1)


def test_build_failure_event_carries_the_canonical_failure_fields():
    ev = h._build_failure_event(
        event_id="evt-2", execution_id="exec-1", sequence=3, duration_ms=5, model="command-r",
        system_text="", user_message="hi", exc=TimeoutError("slow"),
    )
    assert ev.payload["status"] == "failed"
    assert ev.payload["exception_type"] == "TimeoutError"


def test_extract_v1_fields_reads_text_and_either_token_shape():
    resp = SimpleNamespace(text="reply", meta=SimpleNamespace(tokens=_tokens(3, 2)))
    assert h._extract_v1_fields(resp) == ("reply", 3, 2)
    billed = SimpleNamespace(text="r", meta=SimpleNamespace(tokens=None, billed_units=_tokens(7, 1)))
    assert h._extract_v1_fields(billed) == ("r", 7, 1)
    assert h._extract_v1_fields(object()) == ("", 0, 0)


def test_extract_v2_fields_joins_content_blocks_and_reads_usage():
    resp = SimpleNamespace(
        message=SimpleNamespace(content=[SimpleNamespace(text="a"), SimpleNamespace(text="b")]),
        usage=SimpleNamespace(tokens=_tokens(6, 2)),
    )
    assert h._extract_v2_fields(resp) == ("a\nb", 6, 2)


def test_emit_cohere_stream_failure_records_a_streaming_failure():
    cap = _Capture()
    h._emit_cohere_stream_failure(
        client=cap, ctx=SimpleNamespace(execution_id="exec-1"), event_id="evt-3", sequence=1,
        duration_ms=2, model="command-r", system_text="", user_message="hi",
        exc=ConnectionError("reset"), endpoint="/v1/chat",
    )
    [ev] = cap.events
    assert ev.payload["streaming"] is True and ev.payload["status"] == "failed"


def test_a_stream_that_fails_to_start_is_recorded_and_reraised(monkeypatch):
    cap = _swap_client(monkeypatch)

    class Client:
        def chat_stream(self, **_kwargs: Any) -> Any:
            raise ConnectionError("refused")

    h._patch_v1_stream(Client)
    assert Client.chat_stream.__code__.co_name == "patched_stream"  # the class now runs the patch

    @mesedi.wrap
    def agent() -> Any:
        return Client().chat_stream(model="command-r", message="hi")

    with pytest.raises(ConnectionError):
        agent()
    assert [c["status"] for c in _llm_calls(cap)] == ["failed"]


class _AsyncChunks:
    def __init__(self, chunks: List[Any]) -> None:
        self._chunks = list(chunks)

    async def __anext__(self) -> Any:
        if self._chunks:
            return self._chunks.pop(0)
        raise StopAsyncIteration


@pytest.mark.parametrize("patch, chunks, text", [
    (h._patch_async_v1_stream, [
        SimpleNamespace(event_type="text-generation", text="as"),
        SimpleNamespace(event_type="text-generation", text="ync"),
    ], "async"),
    (h._patch_async_v2_stream, [
        SimpleNamespace(type="content-delta", delta=SimpleNamespace(message=SimpleNamespace(content=SimpleNamespace(text="v2")))),
    ], "v2"),
])
def test_async_streams_record_the_streamed_text(monkeypatch, patch, chunks, text):
    cap = _swap_client(monkeypatch)

    class AsyncClient:
        def chat_stream(self, **_kwargs: Any) -> Any:
            return _AsyncChunks(chunks)

    patch(AsyncClient)

    @mesedi.wrap
    async def agent() -> int:
        stream = AsyncClient().chat_stream(model="command-r", message="hi", messages=[])
        assert stream.__aiter__() is stream
        return len([c async for c in stream])

    assert asyncio.run(agent()) == len(chunks)
    [call] = _llm_calls(cap)
    assert call["response_text"] == text and call["streaming"] is True


class _Inner:
    finish_reason = "COMPLETE"

    def __init__(self, chunks: List[Any], fail: Any = None) -> None:
        self._chunks = list(chunks)
        self._fail = fail

    def __next__(self) -> Any:
        if self._chunks:
            return self._chunks.pop(0)
        if self._fail is not None:
            raise self._fail
        raise StopIteration


def _wrapper(inner: Any, client: Any) -> Any:
    return h._CohereStreamIteratorWrapper(
        inner=inner, ctx=SimpleNamespace(execution_id="exec-1", budget_tracker=None), client=client,
        event_id="evt-4", sequence=1, model="command-r", system_text="", user_message="hi",
        start=0.0, endpoint="/v1/chat", accumulate_chunk=h._accumulate_cohere_v1_chunk,
    )


def test_stream_wrapper_records_success_once_and_reads_through_to_the_inner_stream():
    cap = _Capture()
    w = _wrapper(_Inner([SimpleNamespace(event_type="text-generation", text="ok")]), cap)
    assert w.__iter__() is w
    assert w.finish_reason == "COMPLETE"  # read through __getattr__
    assert w.__next__().text == "ok"
    with pytest.raises(StopIteration):
        w.__next__()
    w._emit_success()
    assert [e.payload["status"] for e in cap.events] == ["ok"]


def test_stream_wrapper_records_a_mid_stream_failure_once():
    cap = _Capture()
    w = _wrapper(_Inner([], fail=ConnectionError("dropped")), cap)
    with pytest.raises(ConnectionError):
        w.__next__()
    w._emit_failure(ConnectionError("again"))
    assert [e.payload["status"] for e in cap.events] == ["failed"]
