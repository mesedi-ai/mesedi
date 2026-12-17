"""The Cohere embed and rerank pieces in mesedi/cohere_non_chat.py: the
request and usage readers, and that the patchers really replace the
provider's methods.

Moved out of cohere_integration.py on 17 December 2026 and tested
directly from that day.
"""

from __future__ import annotations

from types import SimpleNamespace
from typing import Any

from mesedi import cohere_non_chat as nc


def test_extract_embed_input_handles_each_input_shape():
    assert nc._extract_embed_input({"texts": ["a", "b"]}) == "a\nb"
    assert nc._extract_embed_input({"inputs": "one"}) == "one"
    assert nc._extract_embed_input({"inputs": [{"image": "x"}]}) == "<1 embed input(s)>"
    assert nc._extract_embed_input({}) == "<0 embed input(s)>"


def test_extract_embed_response_tokens_reads_billed_input_tokens():
    resp = SimpleNamespace(meta=SimpleNamespace(billed_units=SimpleNamespace(input_tokens=12)))
    assert nc._extract_embed_response_tokens(resp) == 12
    assert nc._extract_embed_response_tokens(object()) == 0


def test_extract_rerank_input_records_the_query_and_documents():
    assert nc._extract_rerank_input({"query": "q", "documents": ["d1", "d2"]}) == "query: q\n---\ndocs:\nd1\nd2"
    assert nc._extract_rerank_input({"query": "q", "documents": [{"text": "d"}]}) == "query: q (docs: 1)"


def test_rerank_usage_readers():
    assert nc._extract_rerank_response_tokens(object()) == 0
    assert nc._extract_rerank_results_count(SimpleNamespace(results=[1, 2, 3])) == 3
    assert nc._extract_rerank_results_count(object()) == 0


def test_the_embed_and_rerank_patchers_replace_the_provider_methods():
    class Client:
        def embed(self, **_kwargs: Any) -> Any:
            return None

        def rerank(self, **_kwargs: Any) -> Any:
            return None

    nc._patch_embed_sync(Client)
    nc._patch_rerank_sync(Client)
    assert Client.embed.__code__.co_name == "patched_embed"
    assert Client.rerank.__code__.co_name == "patched_rerank"
