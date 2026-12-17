"""
Cohere SDK monkey-patch: auto-emit llm_call events for every chat
call (sync ``Client.chat`` v1 + ``ClientV2.chat`` v5+) inside a
``@mesedi.wrap`` execution.

Mirrors :mod:`mesedi.anthropic_integration` and
:mod:`mesedi.openai_integration` in fail-open semantics, canonical
error vocabulary, idempotency. Cohere has two SDK surfaces that we
patch:

  - ``cohere.Client`` (v1, ``message="..."`` + ``chat_history=[...]``)
  - ``cohere.ClientV2`` (v5+, ``messages=[{"role":..., "content":...}]``)

Both write the same canonical llm_call payload (``provider="cohere"``)
so the backend doesn't need to know which API surface fired.

Async coverage:

  - ``cohere.AsyncClient`` (v1) and ``cohere.AsyncClientV2`` (v2)
    are also patched by ``instrument_cohere()``. Mirrors the sync
    wrappers: same canonical error_class mapping, same retry_after
    extraction, same _maybe_emit_throttling_event auto-emit.

  - Streaming responses (``chat_stream``) are patched on all four
    client classes, sync and async, v1 and v2. Chunks pass through
    unchanged while the wrapper accumulates response text and token
    counts; the llm_call event ships at stream end.
  - RAG endpoints (``rerank`` and ``embed``) are patched on all four
    client classes.

Dependency injection: ``instrument_cohere()`` accepts optional
``client_v1_class`` + ``client_v2_class`` parameters so this code
path is testable without installing the cohere package.
"""

from __future__ import annotations

import logging
import time
import uuid
from typing import Any, Dict, List, Optional, Tuple, Type

from mesedi._redact import truncate_clean
from mesedi._context import current_execution_context
from mesedi.client import get_client
from mesedi.errors import (
    classify_cohere_exception,
    extract_http_status,
    extract_retry_after,
)
from mesedi.events import Event, EventType, utcnow_rfc3339
from mesedi.observe import _maybe_emit_throttling_event
from mesedi.cohere_helpers import (  # noqa: F401  moved out 17 December 2026, still importable from here
    _PROVIDER,
    logger,
    _MAX_SYSTEM,
    _MAX_USER_MSG,
    _MAX_RESPONSE,
    _MAX_EXC_MSG,
    _patched_classes,
    _success_event,
    _build_failure_event,
    _extract_first_system_message,
    _extract_last_user_message,
    _extract_v1_fields,
    _extract_v2_fields,
    _truncate,
    _stream_patched_classes,
    _patch_v1_stream,
    _patch_v2_stream,
    _patch_async_v1_stream,
    _patch_async_v2_stream,
    _CohereStreamIteratorWrapper,
    _CohereAsyncStreamIteratorWrapper,
    _accumulate_cohere_v1_chunk,
    _accumulate_cohere_v2_chunk,
    _emit_cohere_stream_failure,
)
from mesedi.cohere_non_chat import (  # noqa: F401  moved out 17 December 2026, still importable from here
    _embed_patched_classes,
    _extract_embed_input,
    _extract_embed_response_tokens,
    _patch_embed_sync,
    _patch_embed_async,
    _rerank_patched_classes,
    _extract_rerank_input,
    _extract_rerank_response_tokens,
    _extract_rerank_results_count,
    _patch_rerank_sync,
    _patch_rerank_async,
)


def instrument_cohere(
    client_v1_class: Optional[Type[Any]] = None,
    client_v2_class: Optional[Type[Any]] = None,
    async_client_v1_class: Optional[Type[Any]] = None,
    async_client_v2_class: Optional[Type[Any]] = None,
) -> bool:
    """Patch Cohere SDK chat methods (sync + async) to emit llm_call events.

    Args:
        client_v1_class: legacy ``cohere.Client`` class.
        client_v2_class: modern ``cohere.ClientV2`` class.
        async_client_v1_class: legacy ``cohere.AsyncClient`` class.
        async_client_v2_class: modern ``cohere.AsyncClientV2`` class.

    Returns True if at least one surface patched. False only if none
    could be located AND cohere isn't installed.
    """
    patched_any = False

    if client_v1_class is None:
        try:
            from cohere import Client as _ClientV1
            client_v1_class = _ClientV1
        except ImportError:
            logger.debug(
                "mesedi: cohere.Client not importable; skipping v1 patch."
            )
        except AttributeError:
            logger.debug("mesedi: cohere.Client not found on cohere module.")

    if client_v2_class is None:
        try:
            from cohere import ClientV2 as _ClientV2
            client_v2_class = _ClientV2
        except ImportError:
            logger.warning(
                "mesedi: cohere package not importable; "
                "instrument_cohere() is a no-op. "
                "Install with `pip install cohere` to enable."
            )
            return False
        except AttributeError:
            logger.debug(
                "mesedi: cohere.ClientV2 not found on cohere module "
                "(requires cohere>=5.0)."
            )

    if client_v1_class is not None:
        _patch_v1(client_v1_class)
        patched_any = True
    if client_v2_class is not None:
        _patch_v2(client_v2_class)
        patched_any = True

    # : async-aware patching.
    if async_client_v1_class is None:
        try:
            from cohere import AsyncClient as _AsyncClientV1
            async_client_v1_class = _AsyncClientV1
        except (ImportError, AttributeError):
            logger.debug(
                "mesedi: cohere.AsyncClient not importable; skipping async v1 patch."
            )

    if async_client_v2_class is None:
        try:
            from cohere import AsyncClientV2 as _AsyncClientV2
            async_client_v2_class = _AsyncClientV2
        except (ImportError, AttributeError):
            logger.debug(
                "mesedi: cohere.AsyncClientV2 not importable; skipping async v2 patch."
            )

    if async_client_v1_class is not None:
        _patch_async_v1(async_client_v1_class)
        patched_any = True
    if async_client_v2_class is not None:
        _patch_async_v2(async_client_v2_class)
        patched_any = True

    # : also patch chat_stream on each available class. Each
    # patcher is idempotent (separate _stream_patched_classes set).
    if client_v1_class is not None:
        _patch_v1_stream(client_v1_class)
    if client_v2_class is not None:
        _patch_v2_stream(client_v2_class)
    if async_client_v1_class is not None:
        _patch_async_v1_stream(async_client_v1_class)
    if async_client_v2_class is not None:
        _patch_async_v2_stream(async_client_v2_class)

    # : also patch embed on each available class. Same embed
    # shape v1+v2 (texts=[str], model=, input_type=), so the patcher
    # is shared. Separate _embed_patched_classes set keeps embed
    # patching idempotent independent of chat/streaming patching.
    if client_v1_class is not None:
        _patch_embed_sync(client_v1_class)
    if client_v2_class is not None:
        _patch_embed_sync(client_v2_class)
    if async_client_v1_class is not None:
        _patch_embed_async(async_client_v1_class)
    if async_client_v2_class is not None:
        _patch_embed_async(async_client_v2_class)

    # sub-ship 2: also patch rerank on each available class.
    # Rerank shape is v1+v2 identical (query=, documents=[], model=).
    # Separate _rerank_patched_classes set keeps it idempotent
    # independent of chat/streaming/embed patching on the same class.
    if client_v1_class is not None:
        _patch_rerank_sync(client_v1_class)
    if client_v2_class is not None:
        _patch_rerank_sync(client_v2_class)
    if async_client_v1_class is not None:
        _patch_rerank_async(async_client_v1_class)
    if async_client_v2_class is not None:
        _patch_rerank_async(async_client_v2_class)

    return patched_any


def _patch_v1(cls: Type[Any]) -> None:
    """Wrap cls.chat: v1 ``message=...``/``chat_history=...`` shape.

    Safely no-ops when the class does not expose .chat (test fakes,
    customer subclasses that only do embeddings, etc.). Mirrors the
    hasattr posture already used by the streaming patchers.
    """
    if cls in _patched_classes:
        return
    original_chat = getattr(cls, "chat", None)
    if original_chat is None:
        return

    def patched_chat(self: Any, *args: Any, **kwargs: Any) -> Any:
        ctx = current_execution_context()
        if ctx is None:
            return original_chat(self, *args, **kwargs)
        ctx.check_budget()

        client = get_client()
        sequence = ctx.next_sequence()
        event_id = f"evt-{uuid.uuid4().hex[:12]}"
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.increment_steps()

        model = kwargs.get("model", "unknown")
        # v1 sends a single message= string + optional chat_history.
        user_message = kwargs.get("message", "") or ""
        if not isinstance(user_message, str):
            user_message = str(user_message)
        # v1 has no separate system slot; the preamble= parameter is
        # the closest equivalent.
        system_text = kwargs.get("preamble", "") or ""
        if not isinstance(system_text, str):
            system_text = str(system_text)

        start = time.perf_counter()
        try:
            response = original_chat(self, *args, **kwargs)
        except BaseException as exc:
            duration_ms = int((time.perf_counter() - start) * 1000)
            client.submit_event(_build_failure_event(
                event_id=event_id,
                execution_id=ctx.execution_id,
                sequence=sequence,
                duration_ms=duration_ms,
                model=model,
                system_text=system_text,
                user_message=user_message,
                exc=exc,
            ))
            # Auto-emit infrastructure_event on throttling-class
            # exceptions so infrastructure_throttled
            # isn't silently inactive for the default customer.
            _maybe_emit_throttling_event(
                provider=_PROVIDER,
                error_class=classify_cohere_exception(exc),
                http_status=extract_http_status(exc),
                retry_after_seconds=extract_retry_after(exc),
                endpoint="/v1/chat",
            )
            raise

        duration_ms = int((time.perf_counter() - start) * 1000)
        response_text, input_tokens, output_tokens = _extract_v1_fields(response)
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.add_tokens(
                tokens_in=input_tokens, tokens_out=output_tokens,
            )
        client.submit_event(_success_event(
            event_id=event_id,
            execution_id=ctx.execution_id,
            sequence=sequence,
            duration_ms=duration_ms,
            model=model,
            system_text=system_text,
            user_message=user_message,
            response_text=response_text,
            input_tokens=input_tokens,
            output_tokens=output_tokens,
        ))
        return response

    patched_chat.__name__ = getattr(original_chat, "__name__", "chat")
    patched_chat.__doc__ = getattr(original_chat, "__doc__", None)
    cls.chat = patched_chat  # type: ignore[assignment]
    _patched_classes.add(cls)


def _patch_v2(cls: Type[Any]) -> None:
    """Wrap cls.chat: v2 ``messages=[...]`` shape (OpenAI-style).

    Same hasattr guard as _patch_v1.
    """
    if cls in _patched_classes:
        return
    original_chat = getattr(cls, "chat", None)
    if original_chat is None:
        return

    def patched_chat(self: Any, *args: Any, **kwargs: Any) -> Any:
        ctx = current_execution_context()
        if ctx is None:
            return original_chat(self, *args, **kwargs)
        ctx.check_budget()

        client = get_client()
        sequence = ctx.next_sequence()
        event_id = f"evt-{uuid.uuid4().hex[:12]}"
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.increment_steps()

        model = kwargs.get("model", "unknown")
        messages = kwargs.get("messages", []) or []
        system_text = _extract_first_system_message(messages)
        user_message = _extract_last_user_message(messages)

        start = time.perf_counter()
        try:
            response = original_chat(self, *args, **kwargs)
        except BaseException as exc:
            duration_ms = int((time.perf_counter() - start) * 1000)
            client.submit_event(_build_failure_event(
                event_id=event_id,
                execution_id=ctx.execution_id,
                sequence=sequence,
                duration_ms=duration_ms,
                model=model,
                system_text=system_text,
                user_message=user_message,
                exc=exc,
            ))
            # Auto-emit infrastructure_event on throttling-class
            # exceptions; same rationale as the v1 chat
            # path above.
            _maybe_emit_throttling_event(
                provider=_PROVIDER,
                error_class=classify_cohere_exception(exc),
                http_status=extract_http_status(exc),
                retry_after_seconds=extract_retry_after(exc),
                endpoint="/v2/chat",
            )
            raise

        duration_ms = int((time.perf_counter() - start) * 1000)
        response_text, input_tokens, output_tokens = _extract_v2_fields(response)
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.add_tokens(
                tokens_in=input_tokens, tokens_out=output_tokens,
            )
        client.submit_event(_success_event(
            event_id=event_id,
            execution_id=ctx.execution_id,
            sequence=sequence,
            duration_ms=duration_ms,
            model=model,
            system_text=system_text,
            user_message=user_message,
            response_text=response_text,
            input_tokens=input_tokens,
            output_tokens=output_tokens,
        ))
        return response

    patched_chat.__name__ = getattr(original_chat, "__name__", "chat")
    patched_chat.__doc__ = getattr(original_chat, "__doc__", None)
    cls.chat = patched_chat  # type: ignore[assignment]
    _patched_classes.add(cls)


def _patch_async_v1(cls: Type[Any]) -> None:
    """Async twin of _patch_v1: wraps AsyncClient.chat.

    Same hasattr guard as the sync twin.
    """
    if cls in _patched_classes:
        return
    original_chat = getattr(cls, "chat", None)
    if original_chat is None:
        return

    async def patched_chat(self: Any, *args: Any, **kwargs: Any) -> Any:
        ctx = current_execution_context()
        if ctx is None:
            return await original_chat(self, *args, **kwargs)
        ctx.check_budget()

        client = get_client()
        sequence = ctx.next_sequence()
        event_id = f"evt-{uuid.uuid4().hex[:12]}"
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.increment_steps()

        model = kwargs.get("model", "unknown")
        user_message = kwargs.get("message", "") or ""
        if not isinstance(user_message, str):
            user_message = str(user_message)
        system_text = kwargs.get("preamble", "") or ""
        if not isinstance(system_text, str):
            system_text = str(system_text)

        start = time.perf_counter()
        try:
            response = await original_chat(self, *args, **kwargs)
        except BaseException as exc:
            duration_ms = int((time.perf_counter() - start) * 1000)
            client.submit_event(_build_failure_event(
                event_id=event_id,
                execution_id=ctx.execution_id,
                sequence=sequence,
                duration_ms=duration_ms,
                model=model,
                system_text=system_text,
                user_message=user_message,
                exc=exc,
            ))
            _maybe_emit_throttling_event(
                provider=_PROVIDER,
                error_class=classify_cohere_exception(exc),
                http_status=extract_http_status(exc),
                retry_after_seconds=extract_retry_after(exc),
                endpoint="/v1/chat",
            )
            raise

        duration_ms = int((time.perf_counter() - start) * 1000)
        response_text, input_tokens, output_tokens = _extract_v1_fields(response)
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.add_tokens(
                tokens_in=input_tokens, tokens_out=output_tokens,
            )
        client.submit_event(_success_event(
            event_id=event_id,
            execution_id=ctx.execution_id,
            sequence=sequence,
            duration_ms=duration_ms,
            model=model,
            system_text=system_text,
            user_message=user_message,
            response_text=response_text,
            input_tokens=input_tokens,
            output_tokens=output_tokens,
        ))
        return response

    patched_chat.__name__ = getattr(original_chat, "__name__", "chat")
    patched_chat.__doc__ = getattr(original_chat, "__doc__", None)
    cls.chat = patched_chat  # type: ignore[assignment]
    _patched_classes.add(cls)


def _patch_async_v2(cls: Type[Any]) -> None:
    """Async twin of _patch_v2: wraps AsyncClientV2.chat.

    Same hasattr guard as the sync twin.
    """
    if cls in _patched_classes:
        return
    original_chat = getattr(cls, "chat", None)
    if original_chat is None:
        return

    async def patched_chat(self: Any, *args: Any, **kwargs: Any) -> Any:
        ctx = current_execution_context()
        if ctx is None:
            return await original_chat(self, *args, **kwargs)
        ctx.check_budget()

        client = get_client()
        sequence = ctx.next_sequence()
        event_id = f"evt-{uuid.uuid4().hex[:12]}"
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.increment_steps()

        model = kwargs.get("model", "unknown")
        messages = kwargs.get("messages", []) or []
        system_text = _extract_first_system_message(messages)
        user_message = _extract_last_user_message(messages)

        start = time.perf_counter()
        try:
            response = await original_chat(self, *args, **kwargs)
        except BaseException as exc:
            duration_ms = int((time.perf_counter() - start) * 1000)
            client.submit_event(_build_failure_event(
                event_id=event_id,
                execution_id=ctx.execution_id,
                sequence=sequence,
                duration_ms=duration_ms,
                model=model,
                system_text=system_text,
                user_message=user_message,
                exc=exc,
            ))
            _maybe_emit_throttling_event(
                provider=_PROVIDER,
                error_class=classify_cohere_exception(exc),
                http_status=extract_http_status(exc),
                retry_after_seconds=extract_retry_after(exc),
                endpoint="/v2/chat",
            )
            raise

        duration_ms = int((time.perf_counter() - start) * 1000)
        response_text, input_tokens, output_tokens = _extract_v2_fields(response)
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.add_tokens(
                tokens_in=input_tokens, tokens_out=output_tokens,
            )
        client.submit_event(_success_event(
            event_id=event_id,
            execution_id=ctx.execution_id,
            sequence=sequence,
            duration_ms=duration_ms,
            model=model,
            system_text=system_text,
            user_message=user_message,
            response_text=response_text,
            input_tokens=input_tokens,
            output_tokens=output_tokens,
        ))
        return response

    patched_chat.__name__ = getattr(original_chat, "__name__", "chat")
    patched_chat.__doc__ = getattr(original_chat, "__doc__", None)
    cls.chat = patched_chat  # type: ignore[assignment]
    _patched_classes.add(cls)
