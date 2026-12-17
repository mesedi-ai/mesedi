"""
Cohere embed and rerank: the patchers for every Cohere call that is not
a chat call.

Moved out of cohere_integration.py on 17 December 2026 so each file
stays under the 1,000-line limit. The TypeScript SDK keeps the same
pieces in src/cohere_non_chat.ts. cohere_integration imports every name
here back, so nothing that imported them from there changes.
"""

from __future__ import annotations

import time
import uuid
from typing import Any, Dict, Type

from mesedi._context import current_execution_context
from mesedi.errors import (
    classify_cohere_exception,
    extract_http_status,
    extract_retry_after,
)
from mesedi.observe import _maybe_emit_throttling_event
from mesedi.cohere_helpers import (
    _PROVIDER,
    _build_failure_event,
    _success_event,
    logger,
)


def _get_client() -> Any:
    """The SDK client, looked up through cohere_integration at call time.

    This code moved here from cohere_integration.py on 17 December 2026. Reading the
    client through that module keeps a test that swaps
    cohere_integration.get_client reaching this code too, as it did before.
    """
    from mesedi import cohere_integration

    return cohere_integration.get_client()


## ── non-chat surfaces (embeddings) ─────────────────────────────


_embed_patched_classes: set = set()


def _extract_embed_input(kwargs: Dict[str, Any]) -> str:
    """Cohere embed accepts ``texts=[str, ...]`` (v1+v2) or ``inputs=``
    (v2 multi-modal). Stringify so user_message records the input."""
    texts = kwargs.get("texts") or kwargs.get("inputs") or []
    if isinstance(texts, str):
        return texts
    if isinstance(texts, list):
        if texts and isinstance(texts[0], str):
            return "\n".join(str(t) for t in texts)
        return f"<{len(texts)} embed input(s)>"
    return repr(texts)


def _extract_embed_response_tokens(response: Any) -> int:
    """Pull billed input tokens from EmbedResponse.meta.billed_units."""
    try:
        meta = getattr(response, "meta", None)
        if meta is not None:
            billed = getattr(meta, "billed_units", None)
            if billed is not None:
                return int(getattr(billed, "input_tokens", 0) or 0)
    except Exception as exc:
        logger.debug("mesedi: cohere embed usage extraction failed: %s", exc)
    return 0


def _patch_embed_sync(cls: Type[Any]) -> None:
    """Wrap cls.embed to emit surface='embeddings' llm_call events.

    Safely no-ops on a Cohere client class that does not expose
    .embed (older versions, customer subclasses that don't use
    embeddings, test fakes). Mirrors the chat_stream patcher's
    hasattr guard: instrument_cohere() must never crash because
    the customer's client class lacks a surface they don't use.
    """
    if cls in _embed_patched_classes:
        return
    original_embed = getattr(cls, "embed", None)
    if original_embed is None:
        return

    def patched_embed(self: Any, *args: Any, **kwargs: Any) -> Any:
        ctx = current_execution_context()
        if ctx is None:
            return original_embed(self, *args, **kwargs)
        ctx.check_budget()

        client = _get_client()
        sequence = ctx.next_sequence()
        event_id = f"evt-{uuid.uuid4().hex[:12]}"
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.increment_steps()

        model = kwargs.get("model", "unknown")
        user_message = _extract_embed_input(kwargs)

        start = time.perf_counter()
        try:
            response = original_embed(self, *args, **kwargs)
        except BaseException as exc:
            duration_ms = int((time.perf_counter() - start) * 1000)
            client.submit_event(_build_failure_event(
                event_id=event_id,
                execution_id=ctx.execution_id,
                sequence=sequence,
                duration_ms=duration_ms,
                model=model,
                system_text="",
                user_message=user_message,
                exc=exc,
                surface="embeddings",
            ))
            _maybe_emit_throttling_event(
                provider=_PROVIDER,
                error_class=classify_cohere_exception(exc),
                http_status=extract_http_status(exc),
                retry_after_seconds=extract_retry_after(exc),
                endpoint="/v1/embed",
            )
            raise

        duration_ms = int((time.perf_counter() - start) * 1000)
        input_tokens = _extract_embed_response_tokens(response)
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.add_tokens(
                tokens_in=input_tokens, tokens_out=0,
            )
        client.submit_event(_success_event(
            event_id=event_id,
            execution_id=ctx.execution_id,
            sequence=sequence,
            duration_ms=duration_ms,
            model=model,
            system_text="",
            user_message=user_message,
            response_text="<embedding vectors>",
            input_tokens=input_tokens,
            output_tokens=0,
            surface="embeddings",
        ))
        return response

    patched_embed.__name__ = getattr(original_embed, "__name__", "embed")
    patched_embed.__doc__ = getattr(original_embed, "__doc__", None)
    cls.embed = patched_embed  # type: ignore[assignment]  # the patch replaces a method on the provider's class
    _embed_patched_classes.add(cls)


def _patch_embed_async(cls: Type[Any]) -> None:
    """Async twin of _patch_embed_sync: AsyncClient[V2].embed.

    Same hasattr guard as the sync twin.
    """
    if cls in _embed_patched_classes:
        return
    original_embed = getattr(cls, "embed", None)
    if original_embed is None:
        return

    async def patched_embed(self: Any, *args: Any, **kwargs: Any) -> Any:
        ctx = current_execution_context()
        if ctx is None:
            return await original_embed(self, *args, **kwargs)
        ctx.check_budget()

        client = _get_client()
        sequence = ctx.next_sequence()
        event_id = f"evt-{uuid.uuid4().hex[:12]}"
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.increment_steps()

        model = kwargs.get("model", "unknown")
        user_message = _extract_embed_input(kwargs)

        start = time.perf_counter()
        try:
            response = await original_embed(self, *args, **kwargs)
        except BaseException as exc:
            duration_ms = int((time.perf_counter() - start) * 1000)
            client.submit_event(_build_failure_event(
                event_id=event_id,
                execution_id=ctx.execution_id,
                sequence=sequence,
                duration_ms=duration_ms,
                model=model,
                system_text="",
                user_message=user_message,
                exc=exc,
                surface="embeddings",
            ))
            _maybe_emit_throttling_event(
                provider=_PROVIDER,
                error_class=classify_cohere_exception(exc),
                http_status=extract_http_status(exc),
                retry_after_seconds=extract_retry_after(exc),
                endpoint="/v1/embed",
            )
            raise

        duration_ms = int((time.perf_counter() - start) * 1000)
        input_tokens = _extract_embed_response_tokens(response)
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.add_tokens(
                tokens_in=input_tokens, tokens_out=0,
            )
        client.submit_event(_success_event(
            event_id=event_id,
            execution_id=ctx.execution_id,
            sequence=sequence,
            duration_ms=duration_ms,
            model=model,
            system_text="",
            user_message=user_message,
            response_text="<embedding vectors>",
            input_tokens=input_tokens,
            output_tokens=0,
            surface="embeddings",
        ))
        return response

    patched_embed.__name__ = getattr(original_embed, "__name__", "embed")
    patched_embed.__doc__ = getattr(original_embed, "__doc__", None)
    cls.embed = patched_embed  # type: ignore[assignment]  # the patch replaces a method on the provider's class
    _embed_patched_classes.add(cls)


## ── sub-ship 2, rerank surface ───────────────────────────────


_rerank_patched_classes: set = set()


def _extract_rerank_input(kwargs: Dict[str, Any]) -> str:
    """Cohere rerank kwargs: ``query=str`` + ``documents=[str, ...]``.
    Stringify both so DLP scanning still has signal; downstream
    _MAX_USER_MSG truncation caps the size."""
    query = kwargs.get("query", "")
    docs = kwargs.get("documents", []) or []
    if not isinstance(query, str):
        query = repr(query)
    if isinstance(docs, list) and docs and isinstance(docs[0], str):
        docs_preview = "\n".join(str(d) for d in docs)
        return f"query: {query}\n---\ndocs:\n{docs_preview}"
    return f"query: {query} (docs: {len(docs) if isinstance(docs, list) else 'n/a'})"


def _extract_rerank_response_tokens(response: Any) -> int:
    """Cohere rerank does not bill tokens: it bills search_units.
    Return 0 so cost computation routes through rerank-specific
    pricing when that lands (separate wave)."""
    return 0


def _extract_rerank_results_count(response: Any) -> int:
    try:
        results = getattr(response, "results", None)
        if isinstance(results, list):
            return len(results)
    except Exception:
        pass
    return 0


def _patch_rerank_sync(cls: Type[Any]) -> None:
    """Wrap cls.rerank to emit surface='rerank' llm_call events.

    Safely no-ops when the class does not expose .rerank.
    """
    if cls in _rerank_patched_classes:
        return
    original_rerank = getattr(cls, "rerank", None)
    if original_rerank is None:
        return

    def patched_rerank(self: Any, *args: Any, **kwargs: Any) -> Any:
        ctx = current_execution_context()
        if ctx is None:
            return original_rerank(self, *args, **kwargs)
        ctx.check_budget()

        client = _get_client()
        sequence = ctx.next_sequence()
        event_id = f"evt-{uuid.uuid4().hex[:12]}"
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.increment_steps()

        model = kwargs.get("model", "unknown")
        user_message = _extract_rerank_input(kwargs)

        start = time.perf_counter()
        try:
            response = original_rerank(self, *args, **kwargs)
        except BaseException as exc:
            duration_ms = int((time.perf_counter() - start) * 1000)
            client.submit_event(_build_failure_event(
                event_id=event_id,
                execution_id=ctx.execution_id,
                sequence=sequence,
                duration_ms=duration_ms,
                model=model,
                system_text="",
                user_message=user_message,
                exc=exc,
                surface="rerank",
            ))
            _maybe_emit_throttling_event(
                provider=_PROVIDER,
                error_class=classify_cohere_exception(exc),
                http_status=extract_http_status(exc),
                retry_after_seconds=extract_retry_after(exc),
                endpoint="/v1/rerank",
            )
            raise

        duration_ms = int((time.perf_counter() - start) * 1000)
        n_results = _extract_rerank_results_count(response)
        client.submit_event(_success_event(
            event_id=event_id,
            execution_id=ctx.execution_id,
            sequence=sequence,
            duration_ms=duration_ms,
            model=model,
            system_text="",
            user_message=user_message,
            response_text=f"<rerank results: {n_results}>",
            input_tokens=0,
            output_tokens=0,
            surface="rerank",
        ))
        return response

    patched_rerank.__name__ = getattr(original_rerank, "__name__", "rerank")
    patched_rerank.__doc__ = getattr(original_rerank, "__doc__", None)
    cls.rerank = patched_rerank
    _rerank_patched_classes.add(cls)


def _patch_rerank_async(cls: Type[Any]) -> None:
    """Async twin of _patch_rerank_sync: AsyncClient[V2].rerank.

    Same hasattr guard as the sync twin.
    """
    if cls in _rerank_patched_classes:
        return
    original_rerank = getattr(cls, "rerank", None)
    if original_rerank is None:
        return

    async def patched_rerank(self: Any, *args: Any, **kwargs: Any) -> Any:
        ctx = current_execution_context()
        if ctx is None:
            return await original_rerank(self, *args, **kwargs)
        ctx.check_budget()

        client = _get_client()
        sequence = ctx.next_sequence()
        event_id = f"evt-{uuid.uuid4().hex[:12]}"
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.increment_steps()

        model = kwargs.get("model", "unknown")
        user_message = _extract_rerank_input(kwargs)

        start = time.perf_counter()
        try:
            response = await original_rerank(self, *args, **kwargs)
        except BaseException as exc:
            duration_ms = int((time.perf_counter() - start) * 1000)
            client.submit_event(_build_failure_event(
                event_id=event_id,
                execution_id=ctx.execution_id,
                sequence=sequence,
                duration_ms=duration_ms,
                model=model,
                system_text="",
                user_message=user_message,
                exc=exc,
                surface="rerank",
            ))
            _maybe_emit_throttling_event(
                provider=_PROVIDER,
                error_class=classify_cohere_exception(exc),
                http_status=extract_http_status(exc),
                retry_after_seconds=extract_retry_after(exc),
                endpoint="/v1/rerank",
            )
            raise

        duration_ms = int((time.perf_counter() - start) * 1000)
        n_results = _extract_rerank_results_count(response)
        client.submit_event(_success_event(
            event_id=event_id,
            execution_id=ctx.execution_id,
            sequence=sequence,
            duration_ms=duration_ms,
            model=model,
            system_text="",
            user_message=user_message,
            response_text=f"<rerank results: {n_results}>",
            input_tokens=0,
            output_tokens=0,
            surface="rerank",
        ))
        return response

    patched_rerank.__name__ = getattr(original_rerank, "__name__", "rerank")
    patched_rerank.__doc__ = getattr(original_rerank, "__doc__", None)
    cls.rerank = patched_rerank
    _rerank_patched_classes.add(cls)
