"""The OpenAI embeddings, images and audio pieces in
mesedi/openai_non_chat.py: the request and usage readers and the two
patcher factories every images and audio patcher is built from.

Moved out of openai_integration.py on 17 December 2026 and tested
directly from that day.
"""

from __future__ import annotations

import asyncio
import sys
from types import SimpleNamespace
from typing import Any, Dict, List

import mesedi
from mesedi import openai_integration
from mesedi import openai_non_chat as nc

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
    monkeypatch.setattr(openai_integration, "get_client", lambda *_a, **_k: cap)
    monkeypatch.setattr(wrap_mod, "get_client", lambda *_a, **_k: cap)
    return cap


def _llm_calls(cap: _Capture) -> List[Dict[str, Any]]:
    return [e.payload for e in cap.events if getattr(e.event_type, "value", e.event_type) == "llm_call"]


def test_extract_embeddings_input_handles_each_input_shape():
    assert nc._extract_embeddings_input("one") == "one"
    assert nc._extract_embeddings_input(["a", "b"]) == "a\nb"
    assert nc._extract_embeddings_input([1, 2, 3]) == "<3 token-id input(s)>"
    assert nc._extract_embeddings_input(7) == "7"


def test_extract_embeddings_response_tokens_reads_prompt_tokens_only():
    assert nc._extract_embeddings_response_tokens(SimpleNamespace(usage=SimpleNamespace(prompt_tokens=9))) == 9
    assert nc._extract_embeddings_response_tokens(object()) == 0


def test_image_and_audio_request_readers():
    assert nc._extract_image_prompt({"prompt": "a cat"}) == "a cat"
    assert nc._extract_image_prompt({"prompt": ["x"]}) == "['x']"
    assert nc._extract_audio_input_file({"file": "talk.mp3"}) == "<audio input: talk.mp3>"
    assert nc._extract_audio_input_file({"file": b"\x00"}) == "<audio input>"
    assert nc._extract_audio_speech_input({"input": "read this"}) == "read this"


def test_usage_readers_for_surfaces_with_and_without_tokens():
    assert nc._no_tokens(object()) == 0
    assert nc._extract_audio_response_tokens(SimpleNamespace(usage=SimpleNamespace(input_tokens=6))) == 6
    assert nc._extract_audio_response_tokens(object()) == 0


def test_sync_patcher_factory_records_its_surface_and_fixed_response_text(monkeypatch):
    cap = _swap_client(monkeypatch)
    patcher = nc._make_non_chat_sync_patcher(
        surface="test_surface", endpoint="/v1/test", extract_user_message=nc._extract_image_prompt,
        extract_input_tokens=nc._no_tokens, response_text="<test output>",
    )

    class Images:
        def create(self, **_kwargs: Any) -> Any:
            return SimpleNamespace()

    patcher(Images)
    assert Images.create.__code__.co_name == "patched_create"  # the class now runs the patch

    @mesedi.wrap
    def agent() -> Any:
        return Images().create(model="dall-e-3", prompt="a fox")

    agent()
    [call] = _llm_calls(cap)
    assert (call["surface"], call["response_text"], call["user_message"]) == ("test_surface", "<test output>", "a fox")


def test_async_patcher_factory_records_its_surface(monkeypatch):
    cap = _swap_client(monkeypatch)
    patcher = nc._make_non_chat_async_patcher(
        surface="test_async_surface", endpoint="/v1/test", extract_user_message=nc._extract_audio_speech_input,
        extract_input_tokens=nc._no_tokens, response_text="<audio output>",
    )

    class Speech:
        async def create(self, **_kwargs: Any) -> Any:
            return SimpleNamespace()

    patcher(Speech)

    @mesedi.wrap
    async def agent() -> Any:
        return await Speech().create(model="tts-1", input="hello there")

    asyncio.run(agent())
    [call] = _llm_calls(cap)
    assert (call["surface"], call["user_message"]) == ("test_async_surface", "hello there")
