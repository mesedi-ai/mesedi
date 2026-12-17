"""
OpenAI embeddings, images and audio: the patchers for every OpenAI call
that is not a chat or responses call.

Moved out of openai_integration.py on 17 December 2026 so each file
stays under the 1,000-line limit. The TypeScript SDK keeps the same
pieces in src/openai_non_chat.ts. openai_integration imports every name
here back, so nothing that imported them from there changes.
"""

from __future__ import annotations

import time
import uuid
from typing import Any, Dict, Type

from mesedi._context import current_execution_context
from mesedi.errors import (
    classify_openai_exception,
    extract_http_status,
    extract_retry_after,
)
from mesedi.observe import _maybe_emit_throttling_event
from mesedi.events import Event, EventType, utcnow_rfc3339
from mesedi.openai_helpers import (
    _MAX_USER_MSG,
    _PROVIDER,
    _build_failure_event,
    _patched_classes,
    _truncate,
    logger,
)


def _get_client() -> Any:
    """The SDK client, looked up through openai_integration at call time.

    This code moved here from openai_integration.py on 17 December 2026. Reading the
    client through that module keeps a test that swaps
    openai_integration.get_client reaching this code too, as it did before.
    """
    from mesedi import openai_integration

    return openai_integration.get_client()


## ── non-chat surfaces (embeddings) ─────────────────────────────


def _extract_embeddings_input(input_field: Any) -> str:
    """OpenAI embeddings ``input`` is a str | list[str] | list[int] |
    list[list[int]]. Stringify for the user_message field so the DLP
    scanner + provider_incident clustering still work; truncated
    downstream by _MAX_USER_MSG."""
    if isinstance(input_field, str):
        return input_field
    if isinstance(input_field, list):
        # list[str]: join; list[int] (token IDs): show first few + count.
        if input_field and isinstance(input_field[0], str):
            return "\n".join(str(x) for x in input_field)
        return f"<{len(input_field)} token-id input(s)>"
    return repr(input_field)


def _extract_embeddings_response_tokens(response: Any) -> int:
    """Pull prompt_tokens from an OpenAI CreateEmbeddingResponse.
    Embeddings have NO output tokens: return only the input count."""
    try:
        usage = getattr(response, "usage", None)
        if usage is not None:
            return int(getattr(usage, "prompt_tokens", 0) or 0)
    except Exception as exc:
        logger.debug("mesedi: openai embeddings usage extraction failed: %s", exc)
    return 0


def _patch_embeddings(cls: Type[Any]) -> None:
    """Wrap cls.create to emit surface='embeddings' llm_call events.
    Mirrors _patch_chat_completions but extracts the embeddings-shaped
    request + response. Auto-emits infrastructure_event on throttling-
    class exceptions."""
    if cls in _patched_classes:
        return

    # hasattr guard (failure-group-resolve-context wave triage):
    # safely no-op when the class does not expose .create, test
    # fakes / customer subclasses that don't use this surface
    # shouldn't crash instrument_openai. Same posture as the Cohere
    # stream patchers.
    original_create = getattr(cls, "create", None)
    if original_create is None:
        return

    def patched_create(self: Any, *args: Any, **kwargs: Any) -> Any:
        ctx = current_execution_context()
        if ctx is None:
            return original_create(self, *args, **kwargs)
        ctx.check_budget()

        client = _get_client()
        sequence = ctx.next_sequence()
        event_id = f"evt-{uuid.uuid4().hex[:12]}"
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.increment_steps()

        model = kwargs.get("model", "unknown")
        user_message = _extract_embeddings_input(kwargs.get("input", ""))

        start = time.perf_counter()
        try:
            response = original_create(self, *args, **kwargs)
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
                error_class=classify_openai_exception(exc),
                http_status=extract_http_status(exc),
                retry_after_seconds=extract_retry_after(exc),
                endpoint="/v1/embeddings",
            )
            raise

        duration_ms = int((time.perf_counter() - start) * 1000)
        input_tokens = _extract_embeddings_response_tokens(response)
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.add_tokens(
                tokens_in=input_tokens, tokens_out=0,
            )
        client.submit_event(Event(
            event_id=event_id,
            execution_id=ctx.execution_id,
            event_type=EventType.LLM_CALL,
            sequence=sequence,
            timestamp=utcnow_rfc3339(),
            duration_ms=duration_ms,
            payload={
                "provider": _PROVIDER,
                "surface": "embeddings",
                "model": model,
                "user_message": _truncate(user_message, _MAX_USER_MSG),
                "response_text": "<embedding vectors>",
                "status": "ok",
                "input_tokens": input_tokens,
                "output_tokens": 0,
            },
        ))
        return response

    patched_create.__name__ = getattr(original_create, "__name__", "create")
    patched_create.__doc__ = getattr(original_create, "__doc__", None)
    cls.create = patched_create  # type: ignore[assignment]  # the patch replaces a method on the provider's class
    _patched_classes.add(cls)


def _patch_async_embeddings(cls: Type[Any]) -> None:
    """Async twin of _patch_embeddings: AsyncEmbeddings.create."""
    if cls in _patched_classes:
        return

    # hasattr guard (failure-group-resolve-context wave triage):
    # safely no-op when the class does not expose .create, test
    # fakes / customer subclasses that don't use this surface
    # shouldn't crash instrument_openai. Same posture as the Cohere
    # stream patchers.
    original_create = getattr(cls, "create", None)
    if original_create is None:
        return

    async def patched_create(self: Any, *args: Any, **kwargs: Any) -> Any:
        ctx = current_execution_context()
        if ctx is None:
            return await original_create(self, *args, **kwargs)
        ctx.check_budget()

        client = _get_client()
        sequence = ctx.next_sequence()
        event_id = f"evt-{uuid.uuid4().hex[:12]}"
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.increment_steps()

        model = kwargs.get("model", "unknown")
        user_message = _extract_embeddings_input(kwargs.get("input", ""))

        start = time.perf_counter()
        try:
            response = await original_create(self, *args, **kwargs)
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
                error_class=classify_openai_exception(exc),
                http_status=extract_http_status(exc),
                retry_after_seconds=extract_retry_after(exc),
                endpoint="/v1/embeddings",
            )
            raise

        duration_ms = int((time.perf_counter() - start) * 1000)
        input_tokens = _extract_embeddings_response_tokens(response)
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.add_tokens(
                tokens_in=input_tokens, tokens_out=0,
            )
        client.submit_event(Event(
            event_id=event_id,
            execution_id=ctx.execution_id,
            event_type=EventType.LLM_CALL,
            sequence=sequence,
            timestamp=utcnow_rfc3339(),
            duration_ms=duration_ms,
            payload={
                "provider": _PROVIDER,
                "surface": "embeddings",
                "model": model,
                "user_message": _truncate(user_message, _MAX_USER_MSG),
                "response_text": "<embedding vectors>",
                "status": "ok",
                "input_tokens": input_tokens,
                "output_tokens": 0,
            },
        ))
        return response

    patched_create.__name__ = getattr(original_create, "__name__", "create")
    patched_create.__doc__ = getattr(original_create, "__doc__", None)
    cls.create = patched_create  # type: ignore[assignment]  # the patch replaces a method on the provider's class
    _patched_classes.add(cls)


## ── sub-ship 2, image + audio surfaces ────────────────────────


def _make_non_chat_sync_patcher(
    *,
    surface: str,
    endpoint: str,
    extract_user_message: Any,
    extract_input_tokens: Any,
    response_text: str,
) -> Any:
    """Build a sync patcher for any non-chat OpenAI surface that
    follows the standard create()-returns-response shape. Each
    per-surface call site supplies the surface tag, the
    infrastructure_event endpoint string, request/response token
    extractors, and a constant response-text sentinel (image / audio
    responses are binary or URL blobs we don't store verbatim).
    """
    def _patcher(cls: Type[Any]) -> None:
        if cls in _patched_classes:
            return
        # hasattr guard; see module-level patchers for rationale.
        original_create = getattr(cls, "create", None)
        if original_create is None:
            return

        def patched_create(self: Any, *args: Any, **kwargs: Any) -> Any:
            ctx = current_execution_context()
            if ctx is None:
                return original_create(self, *args, **kwargs)
            ctx.check_budget()

            client = _get_client()
            sequence = ctx.next_sequence()
            event_id = f"evt-{uuid.uuid4().hex[:12]}"
            if ctx.budget_tracker is not None:
                ctx.budget_tracker.increment_steps()

            model = kwargs.get("model", "unknown")
            user_message = extract_user_message(kwargs)

            start = time.perf_counter()
            try:
                response = original_create(self, *args, **kwargs)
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
                    surface=surface,
                ))
                _maybe_emit_throttling_event(
                    provider=_PROVIDER,
                    error_class=classify_openai_exception(exc),
                    http_status=extract_http_status(exc),
                    retry_after_seconds=extract_retry_after(exc),
                    endpoint=endpoint,
                )
                raise

            duration_ms = int((time.perf_counter() - start) * 1000)
            input_tokens = extract_input_tokens(response)
            if ctx.budget_tracker is not None:
                ctx.budget_tracker.add_tokens(tokens_in=input_tokens, tokens_out=0)
            client.submit_event(Event(
                event_id=event_id,
                execution_id=ctx.execution_id,
                event_type=EventType.LLM_CALL,
                sequence=sequence,
                timestamp=utcnow_rfc3339(),
                duration_ms=duration_ms,
                payload={
                    "provider": _PROVIDER,
                    "surface": surface,
                    "model": model,
                    "user_message": _truncate(user_message, _MAX_USER_MSG),
                    "response_text": response_text,
                    "status": "ok",
                    "input_tokens": input_tokens,
                    "output_tokens": 0,
                },
            ))
            return response

        patched_create.__name__ = getattr(original_create, "__name__", "create")
        patched_create.__doc__ = getattr(original_create, "__doc__", None)
        cls.create = patched_create
        _patched_classes.add(cls)

    return _patcher


def _make_non_chat_async_patcher(
    *,
    surface: str,
    endpoint: str,
    extract_user_message: Any,
    extract_input_tokens: Any,
    response_text: str,
) -> Any:
    """Async twin of _make_non_chat_sync_patcher."""
    def _patcher(cls: Type[Any]) -> None:
        if cls in _patched_classes:
            return
        # hasattr guard; see module-level patchers for rationale.
        original_create = getattr(cls, "create", None)
        if original_create is None:
            return

        async def patched_create(self: Any, *args: Any, **kwargs: Any) -> Any:
            ctx = current_execution_context()
            if ctx is None:
                return await original_create(self, *args, **kwargs)
            ctx.check_budget()

            client = _get_client()
            sequence = ctx.next_sequence()
            event_id = f"evt-{uuid.uuid4().hex[:12]}"
            if ctx.budget_tracker is not None:
                ctx.budget_tracker.increment_steps()

            model = kwargs.get("model", "unknown")
            user_message = extract_user_message(kwargs)

            start = time.perf_counter()
            try:
                response = await original_create(self, *args, **kwargs)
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
                    surface=surface,
                ))
                _maybe_emit_throttling_event(
                    provider=_PROVIDER,
                    error_class=classify_openai_exception(exc),
                    http_status=extract_http_status(exc),
                    retry_after_seconds=extract_retry_after(exc),
                    endpoint=endpoint,
                )
                raise

            duration_ms = int((time.perf_counter() - start) * 1000)
            input_tokens = extract_input_tokens(response)
            if ctx.budget_tracker is not None:
                ctx.budget_tracker.add_tokens(tokens_in=input_tokens, tokens_out=0)
            client.submit_event(Event(
                event_id=event_id,
                execution_id=ctx.execution_id,
                event_type=EventType.LLM_CALL,
                sequence=sequence,
                timestamp=utcnow_rfc3339(),
                duration_ms=duration_ms,
                payload={
                    "provider": _PROVIDER,
                    "surface": surface,
                    "model": model,
                    "user_message": _truncate(user_message, _MAX_USER_MSG),
                    "response_text": response_text,
                    "status": "ok",
                    "input_tokens": input_tokens,
                    "output_tokens": 0,
                },
            ))
            return response

        patched_create.__name__ = getattr(original_create, "__name__", "create")
        patched_create.__doc__ = getattr(original_create, "__doc__", None)
        cls.create = patched_create
        _patched_classes.add(cls)

    return _patcher


def _extract_image_prompt(kwargs: Dict[str, Any]) -> str:
    prompt = kwargs.get("prompt", "")
    return prompt if isinstance(prompt, str) else repr(prompt)


def _extract_audio_input_file(kwargs: Dict[str, Any]) -> str:
    """Audio.transcriptions/translations take ``file=<bytes|path>``;
    record a sentinel so payload size stays bounded."""
    f = kwargs.get("file")
    if isinstance(f, str):
        return f"<audio input: {f}>"
    return "<audio input>"


def _extract_audio_speech_input(kwargs: Dict[str, Any]) -> str:
    """Audio.speech takes the text to read in ``input=``."""
    inp = kwargs.get("input", "")
    return inp if isinstance(inp, str) else repr(inp)


def _no_tokens(_response: Any) -> int:
    return 0


def _extract_audio_response_tokens(response: Any) -> int:
    """Newer OpenAI transcription models (gpt-4o-transcribe) return
    usage info; older Whisper does not. Defensive extraction."""
    try:
        usage = getattr(response, "usage", None)
        if usage is not None:
            return int(getattr(usage, "input_tokens", 0) or 0)
    except Exception as exc:
        logger.debug("mesedi: openai audio usage extraction failed: %s", exc)
    return 0


_patch_openai_images_sync = _make_non_chat_sync_patcher(
    surface="image",
    endpoint="/v1/images/generations",
    extract_user_message=_extract_image_prompt,
    extract_input_tokens=_no_tokens,
    response_text="<image output>",
)

_patch_openai_audio_transcriptions_sync = _make_non_chat_sync_patcher(
    surface="audio_stt",
    endpoint="/v1/audio/transcriptions",
    extract_user_message=_extract_audio_input_file,
    extract_input_tokens=_extract_audio_response_tokens,
    response_text="<audio transcription>",
)

_patch_openai_audio_translations_sync = _make_non_chat_sync_patcher(
    surface="audio_stt",
    endpoint="/v1/audio/translations",
    extract_user_message=_extract_audio_input_file,
    extract_input_tokens=_extract_audio_response_tokens,
    response_text="<audio translation>",
)

_patch_openai_audio_speech_sync = _make_non_chat_sync_patcher(
    surface="audio_tts",
    endpoint="/v1/audio/speech",
    extract_user_message=_extract_audio_speech_input,
    extract_input_tokens=_no_tokens,
    response_text="<audio output>",
)

_patch_openai_images_async = _make_non_chat_async_patcher(
    surface="image",
    endpoint="/v1/images/generations",
    extract_user_message=_extract_image_prompt,
    extract_input_tokens=_no_tokens,
    response_text="<image output>",
)

_patch_openai_audio_transcriptions_async = _make_non_chat_async_patcher(
    surface="audio_stt",
    endpoint="/v1/audio/transcriptions",
    extract_user_message=_extract_audio_input_file,
    extract_input_tokens=_extract_audio_response_tokens,
    response_text="<audio transcription>",
)

_patch_openai_audio_translations_async = _make_non_chat_async_patcher(
    surface="audio_stt",
    endpoint="/v1/audio/translations",
    extract_user_message=_extract_audio_input_file,
    extract_input_tokens=_extract_audio_response_tokens,
    response_text="<audio translation>",
)

_patch_openai_audio_speech_async = _make_non_chat_async_patcher(
    surface="audio_tts",
    endpoint="/v1/audio/speech",
    extract_user_message=_extract_audio_speech_input,
    extract_input_tokens=_no_tokens,
    response_text="<audio output>",
)
