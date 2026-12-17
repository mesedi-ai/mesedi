"""The OpenAI and Cohere integrations after their split into three files.

On 17 December 2026 openai_integration.py and cohere_integration.py were
each split into the original file, a helpers file and a non-chat file.
These tests hold three promises of that split:

1. The original modules still offer every name they offered, as the very
   objects the new files define (one patched-class registry, not two).
2. Code that moved reads the SDK client through the original module, so
   swapping ``<module>.get_client`` in a test reaches it.
3. Cohere streaming, which had no test before, records an llm_call with
   the streamed text and token counts for both Cohere API versions.
"""

from __future__ import annotations

import ast
import sys
from types import SimpleNamespace
from typing import Any, Dict, List

import pytest

import mesedi
from mesedi import (
    cohere_helpers,
    cohere_integration,
    cohere_non_chat,
    openai_helpers,
    openai_integration,
    openai_non_chat,
)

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


def _swap_client(monkeypatch: pytest.MonkeyPatch) -> _Capture:
    cap = _Capture()
    for mod in (openai_integration, cohere_integration, wrap_mod):
        monkeypatch.setattr(mod, "get_client", lambda *_a, **_k: cap)
    return cap


def _llm_calls(cap: _Capture) -> List[Dict[str, Any]]:
    return [
        ev.payload for ev in cap.events
        # event_type is a str alias or an enum with .value, as in the
        # embeddings tests.
        if getattr(ev.event_type, "value", ev.event_type) == "llm_call"
    ]


# 1. Names and shared objects ----------------------------------------------

def _defined_here(module: Any) -> List[str]:
    """Top-level names a module's own source defines (not its imports)."""
    names: List[str] = []
    for node in ast.parse(open(module.__file__).read()).body:
        if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef)):
            names.append(node.name)
        elif isinstance(node, ast.Assign):
            names += [t.id for t in node.targets if isinstance(t, ast.Name)]
        elif isinstance(node, ast.AnnAssign) and isinstance(node.target, ast.Name):
            names.append(node.target.id)
    return names


@pytest.mark.parametrize("main, part", [
    (openai_integration, openai_helpers),
    (openai_integration, openai_non_chat),
    (cohere_integration, cohere_helpers),
    (cohere_integration, cohere_non_chat),
])
def test_every_moved_name_is_offered_by_the_original_module_as_the_same_object(main, part):
    names = [n for n in _defined_here(part) if n != "_get_client"]
    assert len(names) > 5
    for name in names:
        assert getattr(main, name) is getattr(part, name), f"{main.__name__}.{name}"


def test_the_patched_class_registries_are_shared_not_copied():
    assert openai_integration._patched_classes is openai_helpers._patched_classes
    assert openai_non_chat._patched_classes is openai_helpers._patched_classes
    assert cohere_integration._patched_classes is cohere_helpers._patched_classes
    assert cohere_integration._stream_patched_classes is cohere_helpers._stream_patched_classes
    assert cohere_integration._embed_patched_classes is cohere_non_chat._embed_patched_classes
    assert cohere_integration._rerank_patched_classes is cohere_non_chat._rerank_patched_classes


# 2. The client lookup ------------------------------------------------------

@pytest.mark.parametrize("moved", [openai_non_chat, cohere_helpers, cohere_non_chat])
def test_moved_code_reads_the_client_through_the_original_module(monkeypatch, moved):
    cap = _swap_client(monkeypatch)
    assert moved._get_client() is cap


# 3. Cohere streaming -------------------------------------------------------

def _v1_chunks() -> List[Any]:
    tokens = SimpleNamespace(input_tokens=11, output_tokens=7)
    return [
        SimpleNamespace(event_type="text-generation", text="Hello, "),
        SimpleNamespace(event_type="text-generation", text="world"),
        SimpleNamespace(event_type="stream-end", response=SimpleNamespace(meta=SimpleNamespace(tokens=tokens))),
    ]


def _v2_chunks() -> List[Any]:
    def delta(text: str) -> Any:
        return SimpleNamespace(type="content-delta", delta=SimpleNamespace(
            message=SimpleNamespace(content=SimpleNamespace(text=text))))
    tokens = SimpleNamespace(input_tokens=5, output_tokens=3)
    return [delta("Bon"), delta("jour"),
            SimpleNamespace(type="message-end", delta=SimpleNamespace(usage=SimpleNamespace(tokens=tokens)))]


def test_cohere_v1_stream_records_the_streamed_text_and_tokens(monkeypatch):
    cap = _swap_client(monkeypatch)

    class Client:
        def chat_stream(self, **_kwargs: Any) -> Any:
            return iter(_v1_chunks())

    cohere_integration._patch_v1_stream(Client)

    @mesedi.wrap
    def agent() -> str:
        return "".join(getattr(c, "text", "") for c in Client().chat_stream(
            model="command-r", message="greet me", preamble="be brief"))

    assert agent() == "Hello, world"
    [call] = _llm_calls(cap)
    assert call["provider"] == "cohere"
    assert call["streaming"] is True
    assert call["response_text"] == "Hello, world"
    assert (call["input_tokens"], call["output_tokens"]) == (11, 7)
    assert call["user_message"] == "greet me"
    assert call["system_prompt"] == "be brief"


def test_cohere_v2_stream_records_the_streamed_text_and_tokens(monkeypatch):
    cap = _swap_client(monkeypatch)

    class ClientV2:
        def chat_stream(self, **_kwargs: Any) -> Any:
            return iter(_v2_chunks())

    cohere_integration._patch_v2_stream(ClientV2)

    @mesedi.wrap
    def agent() -> int:
        return sum(1 for _ in ClientV2().chat_stream(
            model="command-r-plus", messages=[{"role": "user", "content": "hi"}]))

    assert agent() == 3
    [call] = _llm_calls(cap)
    assert call["response_text"] == "Bonjour"
    assert (call["input_tokens"], call["output_tokens"]) == (5, 3)
    assert call["streaming"] is True


def test_cohere_stream_chunk_readers_ignore_unknown_chunks():
    state: Dict[str, Any] = {"text_parts": [], "input_tokens": 0, "output_tokens": 0}
    cohere_integration._accumulate_cohere_v1_chunk(SimpleNamespace(event_type="other"), state)
    cohere_integration._accumulate_cohere_v2_chunk(SimpleNamespace(type="other", delta=None), state)
    assert state == {"text_parts": [], "input_tokens": 0, "output_tokens": 0}
