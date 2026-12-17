"""
OpenAI SDK monkey-patch: auto-emit llm_call events for every
``Completions.create`` and ``Responses.create`` call inside a
``@mesedi.wrap`` execution.

Activation is **opt-in**: call ``mesedi.instrument_openai()`` once at
process startup. Mirrors ``mesedi.instrument_anthropic()``: same
fail-open semantics, same canonical error vocabulary, same idempotency
guarantee.

What gets captured per call:

  - ``provider`` = ``"openai"`` (stable, lowercase identifier; used
    by the backend's provider_incident detector to cluster cross-
    tenant signals by (provider, error_class))
  - ``model`` (e.g. "gpt-4o", "gpt-4o-mini", "o1-preview")
  - ``system_prompt``, the FIRST ``role="system"`` message content,
    truncated to 1000 chars (OpenAI puts system messages inside the
    ``messages`` array, unlike Anthropic's separate ``system=``
    parameter)
  - ``user_message``, the LAST ``role="user"`` message content,
    truncated to 1000 chars
  - ``response_text``, ``choices[0].message.content`` for chat
    completions OR ``output_text`` for the Responses API, truncated
    to 1000 chars
  - ``input_tokens`` / ``output_tokens``, from ``response.usage``: 
    OpenAI names these ``prompt_tokens`` / ``completion_tokens``;
    we translate to the canonical names the backend expects
  - ``duration_ms``, wall-clock time of the API call
  - ``status``, "ok" if the call returned, "failed" if it raised
  - ``exception_type`` / ``exception_message``, on failure
  - ``error_class``, canonical 8-class vocabulary (see
    :mod:`mesedi.errors`): classify_openai_exception handles the
    OpenAI quirk that RateLimitError covers BOTH true rate-limiting
    AND insufficient_quota; the body is probed to distinguish them
  - ``http_status``, on failure when the exception exposes it
  - ``retry_after_seconds``, on failure when the Retry-After header
    or exception attribute is present

What this module patches:

  - ``openai.resources.chat.completions.Completions.create``: 
    the dominant chat-completions surface
  - ``openai.resources.responses.Responses.create``: the newer
    Responses API surface (added in openai>=1.40)

  - The async twins of both surfaces on ``AsyncOpenAI``
  - ``Embeddings.create``, sync and async
  - Image generation, and audio: speech (TTS), transcriptions
    (Whisper STT) and translations, each sync and async
  - Streaming (``stream=True``) on the chat and responses surfaces.
    A chunk-aggregating iterator wrapper passes every chunk through
    to the caller unchanged while accumulating response text and
    token counts; the llm_call event ships at stream end rather than
    buffering the whole response in memory.

Patching is idempotent per class object.

Dependency injection: ``instrument_openai()`` accepts optional
``completions_class`` + ``responses_class`` parameters so this code
path is testable without installing the actual ``openai`` package.
Production callers leave both as ``None`` and let the function auto-
locate the real classes.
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
    classify_openai_exception,
    extract_http_status,
    extract_retry_after,
)
from mesedi.observe import _maybe_emit_throttling_event
from mesedi.events import Event, EventType, utcnow_rfc3339
from mesedi.openai_helpers import (  # noqa: F401  moved out 17 December 2026, still importable from here
    _PROVIDER,
    logger,
    _MAX_SYSTEM,
    _MAX_USER_MSG,
    _MAX_RESPONSE,
    _MAX_EXC_MSG,
    _patched_classes,
    _build_failure_event,
    _extract_first_system_message,
    _extract_last_user_message,
    _extract_responses_input,
    _extract_chat_response_fields,
    _extract_responses_response_fields,
    _truncate,
    _OpenAIStreamIteratorWrapper,
    _OpenAIAsyncStreamIteratorWrapper,
    _accumulate_chat_chunk,
    _accumulate_responses_chunk,
)
from mesedi.openai_non_chat import (  # noqa: F401  moved out 17 December 2026, still importable from here
    _extract_embeddings_input,
    _extract_embeddings_response_tokens,
    _patch_embeddings,
    _patch_async_embeddings,
    _make_non_chat_sync_patcher,
    _make_non_chat_async_patcher,
    _extract_image_prompt,
    _extract_audio_input_file,
    _extract_audio_speech_input,
    _no_tokens,
    _extract_audio_response_tokens,
    _patch_openai_images_sync,
    _patch_openai_audio_transcriptions_sync,
    _patch_openai_audio_translations_sync,
    _patch_openai_audio_speech_sync,
    _patch_openai_images_async,
    _patch_openai_audio_transcriptions_async,
    _patch_openai_audio_translations_async,
    _patch_openai_audio_speech_async,
)


def instrument_openai(
    completions_class: Optional[Type[Any]] = None,
    responses_class: Optional[Type[Any]] = None,
    async_completions_class: Optional[Type[Any]] = None,
    async_responses_class: Optional[Type[Any]] = None,
    embeddings_class: Optional[Type[Any]] = None,
    async_embeddings_class: Optional[Type[Any]] = None,
    images_class: Optional[Type[Any]] = None,
    async_images_class: Optional[Type[Any]] = None,
    audio_transcriptions_class: Optional[Type[Any]] = None,
    async_audio_transcriptions_class: Optional[Type[Any]] = None,
    audio_translations_class: Optional[Type[Any]] = None,
    async_audio_translations_class: Optional[Type[Any]] = None,
    audio_speech_class: Optional[Type[Any]] = None,
    async_audio_speech_class: Optional[Type[Any]] = None,
) -> bool:
    """Patch the OpenAI SDK's chat-completions and Responses APIs to
    emit llm_call events. Patches both sync + async surfaces (
    closes the async coverage gap that previously left AsyncOpenAI
    customers invisible to provider_incident).

    Args:
        completions_class: Sync class whose ``create`` method handles
            chat completions. Default: ``openai.resources.chat.completions.Completions``.
        responses_class: Sync class whose ``create`` method handles
            the Responses API. Default: ``openai.resources.responses.Responses``.
            Requires openai>=1.40; older installations skip silently.
        async_completions_class: Async class whose ``create`` method
            handles chat completions. Default:
            ``openai.resources.chat.completions.AsyncCompletions``.
        async_responses_class: Async class whose ``create`` method
            handles the Responses API. Default:
            ``openai.resources.responses.AsyncResponses``.

    Returns:
        True if at least one of the classes was successfully patched
        (or was a no-op because already patched). False if NONE
        could be located AND the openai package is not importable.
    """
    patched_any = False

    if completions_class is None:
        try:
            from openai.resources.chat.completions import (
                Completions as _Completions,
            )
            completions_class = _Completions
        except ImportError:
            logger.warning(
                "mesedi: openai package not importable; "
                "instrument_openai() chat.completions patch is a no-op. "
                "Install with `pip install openai` to enable."
            )

    if completions_class is not None:
        _patch_chat_completions(completions_class)
        patched_any = True

    if responses_class is None:
        try:
            from openai.resources.responses import Responses as _Responses
            responses_class = _Responses
        except ImportError:
            # Responses API requires openai>=1.40. Older installations
            # just don't get this surface patched, which is correct
            # (there's nothing to patch).
            logger.debug(
                "mesedi: openai.resources.responses not importable; "
                "skipping Responses API patch (requires openai>=1.40)."
            )

    if responses_class is not None:
        _patch_responses(responses_class)
        patched_any = True

    # : async-aware patching. Mirrors the sync patchers but
    # targets the AsyncXxx classes and wraps with `async def`.
    if async_completions_class is None:
        try:
            from openai.resources.chat.completions import (
                AsyncCompletions as _AsyncCompletions,
            )
            async_completions_class = _AsyncCompletions
        except ImportError:
            logger.info(
                "mesedi: openai AsyncCompletions not importable; "
                "async chat.completions instrumentation skipped."
            )

    if async_completions_class is not None:
        _patch_async_chat_completions(async_completions_class)
        patched_any = True

    if async_responses_class is None:
        try:
            from openai.resources.responses import AsyncResponses as _AsyncResponses
            async_responses_class = _AsyncResponses
        except ImportError:
            logger.debug(
                "mesedi: openai AsyncResponses not importable; "
                "skipping async Responses API patch."
            )

    if async_responses_class is not None:
        _patch_async_responses(async_responses_class)
        patched_any = True

    # : embeddings surface, non-chat but provider_incident-
    # relevant. Sync + async classes auto-located.
    if embeddings_class is None:
        try:
            from openai.resources.embeddings import Embeddings as _Embeddings
            embeddings_class = _Embeddings
        except ImportError:
            logger.debug(
                "mesedi: openai.resources.embeddings not importable; "
                "skipping embeddings patch."
            )

    if embeddings_class is not None:
        _patch_embeddings(embeddings_class)
        patched_any = True

    if async_embeddings_class is None:
        try:
            from openai.resources.embeddings import (
                AsyncEmbeddings as _AsyncEmbeddings,
            )
            async_embeddings_class = _AsyncEmbeddings
        except ImportError:
            logger.debug(
                "mesedi: openai AsyncEmbeddings not importable; "
                "skipping async embeddings patch."
            )

    if async_embeddings_class is not None:
        _patch_async_embeddings(async_embeddings_class)
        patched_any = True

    # sub-ship 2: image + audio surfaces. Each one is fail-open
    # on auto-locate, older openai versions that don't ship a given
    # endpoint just don't get that surface patched.
    if images_class is None:
        try:
            from openai.resources.images import Images as _Images
            images_class = _Images
        except ImportError:
            logger.debug("mesedi: openai Images not importable; skipping image patch.")
    if images_class is not None:
        _patch_openai_images_sync(images_class)
        patched_any = True

    if async_images_class is None:
        try:
            from openai.resources.images import AsyncImages as _AsyncImages
            async_images_class = _AsyncImages
        except ImportError:
            logger.debug("mesedi: openai AsyncImages not importable; skipping.")
    if async_images_class is not None:
        _patch_openai_images_async(async_images_class)
        patched_any = True

    if audio_transcriptions_class is None:
        try:
            from openai.resources.audio.transcriptions import (
                Transcriptions as _Transcriptions,
            )
            audio_transcriptions_class = _Transcriptions
        except ImportError:
            logger.debug("mesedi: openai Transcriptions not importable; skipping.")
    if audio_transcriptions_class is not None:
        _patch_openai_audio_transcriptions_sync(audio_transcriptions_class)
        patched_any = True

    if async_audio_transcriptions_class is None:
        try:
            from openai.resources.audio.transcriptions import (
                AsyncTranscriptions as _AsyncTranscriptions,
            )
            async_audio_transcriptions_class = _AsyncTranscriptions
        except ImportError:
            logger.debug("mesedi: openai AsyncTranscriptions not importable; skipping.")
    if async_audio_transcriptions_class is not None:
        _patch_openai_audio_transcriptions_async(async_audio_transcriptions_class)
        patched_any = True

    if audio_translations_class is None:
        try:
            from openai.resources.audio.translations import (
                Translations as _Translations,
            )
            audio_translations_class = _Translations
        except ImportError:
            logger.debug("mesedi: openai Translations not importable; skipping.")
    if audio_translations_class is not None:
        _patch_openai_audio_translations_sync(audio_translations_class)
        patched_any = True

    if async_audio_translations_class is None:
        try:
            from openai.resources.audio.translations import (
                AsyncTranslations as _AsyncTranslations,
            )
            async_audio_translations_class = _AsyncTranslations
        except ImportError:
            logger.debug("mesedi: openai AsyncTranslations not importable; skipping.")
    if async_audio_translations_class is not None:
        _patch_openai_audio_translations_async(async_audio_translations_class)
        patched_any = True

    if audio_speech_class is None:
        try:
            from openai.resources.audio.speech import Speech as _Speech
            audio_speech_class = _Speech
        except ImportError:
            logger.debug("mesedi: openai Speech not importable; skipping.")
    if audio_speech_class is not None:
        _patch_openai_audio_speech_sync(audio_speech_class)
        patched_any = True

    if async_audio_speech_class is None:
        try:
            from openai.resources.audio.speech import AsyncSpeech as _AsyncSpeech
            async_audio_speech_class = _AsyncSpeech
        except ImportError:
            logger.debug("mesedi: openai AsyncSpeech not importable; skipping.")
    if async_audio_speech_class is not None:
        _patch_openai_audio_speech_async(async_audio_speech_class)
        patched_any = True

    return patched_any


def _patch_chat_completions(cls: Type[Any]) -> None:
    """Wrap cls.create to emit chat-completions llm_call events."""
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
            response = original_create(self, *args, **kwargs)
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
            # exceptions so infrastructure_throttled isn't
            # silently inactive for the default customer.
            _maybe_emit_throttling_event(
                provider=_PROVIDER,
                error_class=classify_openai_exception(exc),
                http_status=extract_http_status(exc),
                retry_after_seconds=extract_retry_after(exc),
                endpoint="/v1/chat/completions",
            )
            raise

        # : stream=True → response is a Stream iterator, not a
        # completed ChatCompletion. Wrap so chunks pass through to the
        # customer while we aggregate response_text + tokens for the
        # final emission.
        if kwargs.get("stream") is True:
            return _OpenAIStreamIteratorWrapper(
                inner=response,
                ctx=ctx,
                client=client,
                event_id=event_id,
                sequence=sequence,
                model=model,
                system_text=system_text,
                user_message=user_message,
                start=start,
                endpoint="/v1/chat/completions",
                accumulate_chunk=_accumulate_chat_chunk,
            )

        duration_ms = int((time.perf_counter() - start) * 1000)
        response_text, input_tokens, output_tokens = (
            _extract_chat_response_fields(response)
        )
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.add_tokens(
                tokens_in=input_tokens, tokens_out=output_tokens,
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
                "surface": "chat",
                "model": model,
                "system_prompt": _truncate(system_text, _MAX_SYSTEM),
                "user_message": _truncate(user_message, _MAX_USER_MSG),
                "response_text": _truncate(response_text, _MAX_RESPONSE),
                "status": "ok",
                "input_tokens": input_tokens,
                "output_tokens": output_tokens,
            },
        ))
        return response

    patched_create.__name__ = getattr(original_create, "__name__", "create")
    patched_create.__doc__ = getattr(original_create, "__doc__", None)
    cls.create = patched_create  # type: ignore[assignment]
    _patched_classes.add(cls)


def _patch_responses(cls: Type[Any]) -> None:
    """Wrap cls.create to emit Responses-API llm_call events.

    Responses API has a different request/response shape than chat
    completions:

      request: input=str OR input=[{"role":..., "content":...}, ...]
      response: response.output_text (string), response.usage.input_tokens,
                response.usage.output_tokens
    """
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

        client = get_client()
        sequence = ctx.next_sequence()
        event_id = f"evt-{uuid.uuid4().hex[:12]}"
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.increment_steps()

        model = kwargs.get("model", "unknown")
        instructions = kwargs.get("instructions", "") or ""
        input_field = kwargs.get("input", "")
        user_message, system_from_input = _extract_responses_input(input_field)
        # `instructions` is the Responses API equivalent of system
        # prompt; if both are present, the explicit `instructions`
        # parameter wins because it's the canonical system slot.
        system_text = instructions or system_from_input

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
                system_text=system_text,
                user_message=user_message,
                exc=exc,
            ))
            # Auto-emit infrastructure_event on throttling-class
            # exceptions; same rationale as the chat
            # completions path above.
            _maybe_emit_throttling_event(
                provider=_PROVIDER,
                error_class=classify_openai_exception(exc),
                http_status=extract_http_status(exc),
                retry_after_seconds=extract_retry_after(exc),
                endpoint="/v1/responses",
            )
            raise

        # : stream=True → wrap iterator for chunk aggregation.
        if kwargs.get("stream") is True:
            return _OpenAIStreamIteratorWrapper(
                inner=response,
                ctx=ctx,
                client=client,
                event_id=event_id,
                sequence=sequence,
                model=model,
                system_text=system_text,
                user_message=user_message,
                start=start,
                endpoint="/v1/responses",
                accumulate_chunk=_accumulate_responses_chunk,
            )

        duration_ms = int((time.perf_counter() - start) * 1000)
        response_text, input_tokens, output_tokens = (
            _extract_responses_response_fields(response)
        )
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.add_tokens(
                tokens_in=input_tokens, tokens_out=output_tokens,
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
                "surface": "chat",
                "model": model,
                "system_prompt": _truncate(system_text, _MAX_SYSTEM),
                "user_message": _truncate(user_message, _MAX_USER_MSG),
                "response_text": _truncate(response_text, _MAX_RESPONSE),
                "status": "ok",
                "input_tokens": input_tokens,
                "output_tokens": output_tokens,
            },
        ))
        return response

    patched_create.__name__ = getattr(original_create, "__name__", "create")
    patched_create.__doc__ = getattr(original_create, "__doc__", None)
    cls.create = patched_create  # type: ignore[assignment]
    _patched_classes.add(cls)


def _patch_async_chat_completions(cls: Type[Any]) -> None:
    """Wrap cls.create (async) to emit chat-completions llm_call events.
    Mirrors _patch_chat_completions; only differences are `async def`
    + `await` on the underlying call. Same failure path, same throttling
    auto-emit, same canonical error classification."""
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
            response = await original_create(self, *args, **kwargs)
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
                error_class=classify_openai_exception(exc),
                http_status=extract_http_status(exc),
                retry_after_seconds=extract_retry_after(exc),
                endpoint="/v1/chat/completions",
            )
            raise

        # : stream=True → wrap async iterator for chunk aggregation.
        if kwargs.get("stream") is True:
            return _OpenAIAsyncStreamIteratorWrapper(
                inner=response,
                ctx=ctx,
                client=client,
                event_id=event_id,
                sequence=sequence,
                model=model,
                system_text=system_text,
                user_message=user_message,
                start=start,
                endpoint="/v1/chat/completions",
                accumulate_chunk=_accumulate_chat_chunk,
            )

        duration_ms = int((time.perf_counter() - start) * 1000)
        response_text, input_tokens, output_tokens = (
            _extract_chat_response_fields(response)
        )
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.add_tokens(
                tokens_in=input_tokens, tokens_out=output_tokens,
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
                "surface": "chat",
                "model": model,
                "system_prompt": _truncate(system_text, _MAX_SYSTEM),
                "user_message": _truncate(user_message, _MAX_USER_MSG),
                "response_text": _truncate(response_text, _MAX_RESPONSE),
                "status": "ok",
                "input_tokens": input_tokens,
                "output_tokens": output_tokens,
            },
        ))
        return response

    patched_create.__name__ = getattr(original_create, "__name__", "create")
    patched_create.__doc__ = getattr(original_create, "__doc__", None)
    cls.create = patched_create  # type: ignore[assignment]
    _patched_classes.add(cls)


def _patch_async_responses(cls: Type[Any]) -> None:
    """Async twin of _patch_responses for the OpenAI Responses API."""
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

        client = get_client()
        sequence = ctx.next_sequence()
        event_id = f"evt-{uuid.uuid4().hex[:12]}"
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.increment_steps()

        model = kwargs.get("model", "unknown")
        instructions = kwargs.get("instructions", "") or ""
        input_field = kwargs.get("input", "")
        user_message, system_from_input = _extract_responses_input(input_field)
        system_text = instructions or system_from_input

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
                system_text=system_text,
                user_message=user_message,
                exc=exc,
            ))
            _maybe_emit_throttling_event(
                provider=_PROVIDER,
                error_class=classify_openai_exception(exc),
                http_status=extract_http_status(exc),
                retry_after_seconds=extract_retry_after(exc),
                endpoint="/v1/responses",
            )
            raise

        # : stream=True → wrap async iterator for chunk aggregation.
        if kwargs.get("stream") is True:
            return _OpenAIAsyncStreamIteratorWrapper(
                inner=response,
                ctx=ctx,
                client=client,
                event_id=event_id,
                sequence=sequence,
                model=model,
                system_text=system_text,
                user_message=user_message,
                start=start,
                endpoint="/v1/responses",
                accumulate_chunk=_accumulate_responses_chunk,
            )

        duration_ms = int((time.perf_counter() - start) * 1000)
        response_text, input_tokens, output_tokens = (
            _extract_responses_response_fields(response)
        )
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.add_tokens(
                tokens_in=input_tokens, tokens_out=output_tokens,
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
                "surface": "chat",
                "model": model,
                "system_prompt": _truncate(system_text, _MAX_SYSTEM),
                "user_message": _truncate(user_message, _MAX_USER_MSG),
                "response_text": _truncate(response_text, _MAX_RESPONSE),
                "status": "ok",
                "input_tokens": input_tokens,
                "output_tokens": output_tokens,
            },
        ))
        return response

    patched_create.__name__ = getattr(original_create, "__name__", "create")
    patched_create.__doc__ = getattr(original_create, "__doc__", None)
    cls.create = patched_create  # type: ignore[assignment]
    _patched_classes.add(cls)
