"""The shared OpenAI pieces in mesedi/openai_helpers.py: the failure-event
builder, the request and response readers, and the stream wrappers.

These ran before 17 December 2026 only through whole chat calls. They
moved to their own file that day and are now tested directly.
"""

from __future__ import annotations

import asyncio
from types import SimpleNamespace
from typing import Any, List, Optional

import pytest

from mesedi import openai_helpers as h


class _Capture:
    def __init__(self) -> None:
        self.events: List[Any] = []

    def submit_event(self, event: Any) -> None:
        self.events.append(event)


def _ctx() -> Any:
    return SimpleNamespace(execution_id="exec-test", budget_tracker=None)


def _wrapper(cls: Any, inner: Any, client: Any, accumulate: Any = h._accumulate_chat_chunk) -> Any:
    return cls(
        inner=inner, ctx=_ctx(), client=client, event_id="evt-1", sequence=3,
        model="gpt-test", system_text="sys", user_message="user", start=0.0,
        endpoint="/v1/chat/completions", accumulate_chunk=accumulate,
    )


def test_build_failure_event_carries_the_canonical_failure_fields():
    ev = h._build_failure_event(
        event_id="evt-9", execution_id="exec-9", sequence=4, duration_ms=12,
        model="gpt-4o", system_text="s" * 2000, user_message="u",
        exc=ValueError("x" * 900), surface="embeddings",
    )
    p = ev.payload
    assert (ev.event_id, ev.execution_id, ev.sequence, ev.duration_ms) == ("evt-9", "exec-9", 4, 12)
    assert p["provider"] == "openai" and p["surface"] == "embeddings" and p["status"] == "failed"
    assert p["exception_type"] == "ValueError"
    assert len(p["system_prompt"]) <= h._MAX_SYSTEM + 3
    assert len(p["exception_message"]) <= h._MAX_EXC_MSG + 3


def test_extract_chat_response_fields_reads_text_and_translates_token_names():
    resp = SimpleNamespace(
        choices=[SimpleNamespace(message=SimpleNamespace(content="hello"))],
        usage=SimpleNamespace(prompt_tokens=5, completion_tokens=2),
    )
    assert h._extract_chat_response_fields(resp) == ("hello", 5, 2)
    assert h._extract_chat_response_fields(object()) == ("", 0, 0)


def test_extract_responses_input_handles_each_input_shape():
    assert h._extract_responses_input("just ask") == ("just ask", "")
    msgs = [{"role": "system", "content": "be kind"}, {"role": "user", "content": "hi"}]
    assert h._extract_responses_input(msgs) == ("hi", "be kind")
    assert h._extract_responses_input(42) == ("42", "")


def test_extract_responses_response_fields_prefers_output_text_then_blocks():
    usage = SimpleNamespace(input_tokens=8, output_tokens=1)
    assert h._extract_responses_response_fields(SimpleNamespace(output_text="direct", usage=usage)) == ("direct", 8, 1)
    blocks = [SimpleNamespace(content=[SimpleNamespace(text="a"), SimpleNamespace(text="b")])]
    assert h._extract_responses_response_fields(SimpleNamespace(output=blocks)) == ("a\nb", 0, 0)


def test_accumulate_responses_chunk_collects_deltas_and_final_usage():
    state = {"text_parts": [], "input_tokens": 0, "output_tokens": 0}
    h._accumulate_responses_chunk(SimpleNamespace(type="response.output_text.delta", delta="He"), state)
    h._accumulate_responses_chunk(SimpleNamespace(type="response.output_text.delta", delta="y"), state)
    done = SimpleNamespace(type="response.completed", response=SimpleNamespace(usage=SimpleNamespace(input_tokens=4, output_tokens=2)))
    h._accumulate_responses_chunk(done, state)
    assert state == {"text_parts": ["He", "y"], "input_tokens": 4, "output_tokens": 2}


class _Inner:
    """A provider stream: iterable, a context manager, with one attribute."""

    response_id = "resp-1"

    def __init__(self, chunks: List[Any], fail: Optional[BaseException] = None) -> None:
        self._chunks = list(chunks)
        self._fail = fail
        self.entered = False
        self.exited = False

    def __next__(self) -> Any:
        if self._chunks:
            return self._chunks.pop(0)
        if self._fail is not None:
            raise self._fail
        raise StopIteration

    def __enter__(self) -> Any:
        self.entered = True
        return self

    def __exit__(self, *_exc: Any) -> None:
        self.exited = True


def _chat_chunk(text: str) -> Any:
    return SimpleNamespace(choices=[SimpleNamespace(delta=SimpleNamespace(content=text))], usage=None)


def test_stream_wrapper_passes_chunks_through_and_records_one_success():
    cap = _Capture()
    w = _wrapper(h._OpenAIStreamIteratorWrapper, _Inner([_chat_chunk("Hi"), _chat_chunk("!")]), cap)
    assert w.__iter__() is w
    assert w.response_id == "resp-1"  # read through __getattr__ from the inner stream
    assert [c.choices[0].delta.content for c in w] == ["Hi", "!"]
    w._emit_success()  # a second call must not record a second event
    assert len(cap.events) == 1
    assert cap.events[0].payload["response_text"] == "Hi!"
    assert cap.events[0].payload["streaming"] is True


def test_stream_wrapper_records_a_mid_stream_failure_once():
    cap = _Capture()
    w = _wrapper(h._OpenAIStreamIteratorWrapper, _Inner([_chat_chunk("a")], fail=RuntimeError("cut")), cap)
    assert w.__next__().choices[0].delta.content == "a"
    with pytest.raises(RuntimeError):
        w.__next__()
    w._emit_failure(RuntimeError("again"))
    assert [e.payload["status"] for e in cap.events] == ["failed"]


def test_stream_wrapper_as_context_manager_enters_the_inner_stream_and_records_an_error():
    cap = _Capture()
    inner = _Inner([])
    w = _wrapper(h._OpenAIStreamIteratorWrapper, inner, cap)
    assert w.__enter__() is w and inner.entered
    w.__exit__(ValueError, ValueError("caller broke"), None)
    assert inner.exited
    assert cap.events[0].payload["exception_type"] == "ValueError"


def test_async_stream_wrapper_iterates_and_records_success():
    class _AsyncInner:
        def __init__(self) -> None:
            self._chunks = [_chat_chunk("as"), _chat_chunk("ync")]

        async def __anext__(self) -> Any:
            if self._chunks:
                return self._chunks.pop(0)
            raise StopAsyncIteration

    cap = _Capture()
    w = _wrapper(h._OpenAIAsyncStreamIteratorWrapper, _AsyncInner(), cap)
    assert w.__aiter__() is w

    async def drain() -> List[str]:
        return [c.choices[0].delta.content async for c in w]

    assert asyncio.run(drain()) == ["as", "ync"]
    assert cap.events[0].payload["response_text"] == "async"
