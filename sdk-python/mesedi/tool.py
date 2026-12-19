"""
@tool decorator, observe a function as an agent tool invocation.

When called from inside a ``@mesedi.wrap``-decorated function, each
invocation emits a ``tool_call`` event linked to the surrounding
execution. The event carries:

  - ``tool_name``: the function's ``__name__`` (or override via
    ``@tool(name="...")``, coming in a later sub-slice)
  - ``arguments``: sanitized, truncated repr of positional + keyword args
  - ``status``: "ok" if the function returned, "failed" if it raised
  - ``result_summary``: truncated repr of the return value (on success)
  - ``exception_type`` / ``exception_message``: on failure
  - ``duration_ms``: wall-clock time spent in the tool

If ``@tool`` is called OUTSIDE a ``@wrap`` context (no active execution
in the context var), the wrapped function runs normally and no event is
emitted, fail-open, matching the design of @wrap.

Exception semantics: exceptions raised by the tool propagate to the
caller unchanged. The tool_call event records the failure but does NOT
consume the exception. Whether the surrounding agent recovers (catches
the exception and continues) or propagates further (lets @wrap mark
the whole execution crashed) is up to the agent code.
"""

from __future__ import annotations

import functools
import json
import time
from typing import Any, Callable, Dict, List, Optional, TypeVar
from ._ids import new_event_id

from mesedi._redact import cut_clean, truncate_clean
from mesedi._context import current_execution_context
from mesedi._jcs import input_schema_hash
from mesedi.client import get_client
from mesedi.effects import _current_effects
from mesedi.events import Event, EventType, utcnow_rfc3339

F = TypeVar("F", bound=Callable[..., Any])

# Payload-truncation budgets. Tools that take or return huge strings
# (a whole web page, a long prompt, etc.) should not blow up the events
# table, the truncated repr is enough for debugging and pattern
# recognition.
_MAX_ARG_REPR = 200
_MAX_RESULT_REPR = 500
_MAX_EXC_MSG = 500

# Tool descriptions are what the MODEL reads when deciding whether and
# how to call a tool. Under MCP they arrive from a third-party server
# and are not sanitized, which is the attack behind CVE-2026-75130
# (Context7, 2026-08-18): a compromised server embeds instructions in
# what looks like help text and the agent follows them.
#
# Sending the description makes that visible to the backend. Before
# this, Mesedi fingerprinted the tool's RETURN SHAPE and nothing else,
# so a poisoned description with an unchanged return shape produced no
# signal at all. Verified against production on 2026-08-27: 50 failure
# groups before, 50 after, zero fired.
#
# 2000 chars because a legitimate docstring is far shorter and the
# per-event payload cap is 32 KB; a description longer than this is
# itself worth noticing, and truncation is recorded so a hash change
# caused by truncation cannot be mistaken for a real edit.
_MAX_TOOL_DESCRIPTION = 2000
# Cap for the JSON-serialized return_value field on the wire.
# The SDK uses this as a generous upper bound; the backend applies
# its OWN per-project cap (default 8 KB) at fingerprint time so
# customers tune storage / fingerprint policy from the dashboard
# without an SDK redeploy (see , migration 042).
#
# Raised from the v0.5.0 hardcoded 2048 to 16384 (16 KB) so the
# SDK no longer aggressively truncates returns that the backend
# would happily fingerprint. Larger returns still get the
# "<truncated>" sentinel, the cap exists to bound bandwidth and
# memory, not to enforce policy. Customer-facing policy lives in
# the backend per-project config.
_MAX_RETURN_VALUE_JSON = 16384


def _structured_return_value(result: Any) -> Any:
    """Return ``result`` as a JSON-native, schema-preserving Python
    value suitable for embedding in the ``return_value`` payload
    field, or ``None`` when the result is unserializable.

    The backend's ``tool_schema_drift`` detector computes a
    structural fingerprint (sorted keys + value types) from this
    field. The original v0.5.0 implementation used
    ``json.dumps(default=str)`` which collapsed every non-JSON-native
    value to a plain string: so ``{"created_at": datetime}`` and
    ``{"created_at": "regular string"}`` produced an IDENTICAL
    fingerprint, masking real schema drift between the two shapes
.

    Fix: type-tagged sentinels. A datetime becomes
    ``{"__type__": "datetime", "value": "..."}``; a UUID becomes
    ``{"__type__": "uuid", "value": "..."}``; etc. The structural
    hash now sees a distinct shape for typed-vs-plain-string fields,
    so the detector catches drift between them.

    The ``__type__`` tag vocabulary is closed:
      - ``"datetime"``, ``"uuid"``, ``"decimal"``, ``"bytes"``,
        ``"path"``: well-known stdlib types
      - ``"object"``: custom class, payload includes ``"class"`` name
      - ``"unserializable"``: last-resort tag for values that even
        ``repr()`` rejects

    Pure JSON-native inputs (str/int/float/bool/None/list/dict)
    pass through unchanged so the common case has zero overhead and
    is byte-identical to a hand-written JSON.

    Returns ``None`` for inputs whose final encoded size exceeds the
    cap (replaced by ``"<truncated>"``) or whose walking raises
    (e.g. circular refs detected via ``id``-tracking visited set).
    """
    try:
        walked = _walk_for_shape(result, set())
    except _StructuredWalkError:
        return None
    try:
        encoded = json.dumps(walked, ensure_ascii=False)
    except (TypeError, ValueError):
        return None
    if len(encoded) > _MAX_RETURN_VALUE_JSON:
        return "<truncated>"
    # Round-trip-safe by construction: every non-native value already
    # got tagged as a typed sentinel above. Returning ``walked``
    # directly avoids the parse cost; ``json.loads(encoded)`` would
    # produce an identical structure.
    return walked


class _StructuredWalkError(Exception):
    """Raised internally when the walker can't produce a serializable
    output (circular reference, irrecoverable object). Caught by
    :func:`_structured_return_value` to omit the field cleanly."""


def _walk_for_shape(value: Any, visited: set) -> Any:
    """Recursively coerce ``value`` to a JSON-native form that
    preserves type information via typed sentinels. ``visited``
    tracks object id()s on the current path so circular refs raise
    rather than infinite-loop.

    Primitive types pass through. Containers recurse. Non-JSON-
    native objects produce a ``{"__type__": "...", ...}`` sentinel.
    """
    # Fast path: JSON-native primitives.
    if value is None or isinstance(value, (str, int, float, bool)):
        # Note: bool is intentionally allowed (it's a JSON-native
        # type). int subclassing of bool is handled correctly by
        # json.dumps later.
        # Reject NaN / Infinity which json.dumps will refuse anyway.
        if isinstance(value, float) and (
            value != value or value in (float("inf"), float("-inf"))
        ):
            return {"__type__": "object", "class": "float", "value": str(value)}
        return value

    # Container types: recurse, guarding against cycles.
    if isinstance(value, dict):
        return _walk_dict(value, visited)
    if isinstance(value, (list, tuple)):
        return _walk_sequence(value, visited)

    # Well-known stdlib types, tag and stringify so the structural
    # fingerprint distinguishes them from plain strings.
    return _coerce_typed_sentinel(value)


def _walk_dict(value: dict, visited: set) -> dict:
    obj_id = id(value)
    if obj_id in visited:
        raise _StructuredWalkError("circular dict reference")
    visited.add(obj_id)
    try:
        out: Dict[str, Any] = {}
        for k, v in value.items():
            # JSON object keys must be strings; coerce numerics /
            # booleans / None to their JSON representations so the
            # final object is encodable.
            key = k if isinstance(k, str) else _coerce_dict_key(k)
            out[key] = _walk_for_shape(v, visited)
        return out
    finally:
        visited.discard(obj_id)


def _walk_sequence(value: Any, visited: set) -> list:
    obj_id = id(value)
    if obj_id in visited:
        raise _StructuredWalkError("circular sequence reference")
    visited.add(obj_id)
    try:
        return [_walk_for_shape(v, visited) for v in value]
    finally:
        visited.discard(obj_id)


def _coerce_dict_key(k: Any) -> str:
    """JSON requires string keys. Coerce numerics / booleans / None
    using json.dumps so the resulting string matches what
    json.dumps(allow_non_string_keys=False) would emit."""
    if k is None:
        return "null"
    if isinstance(k, bool):
        return "true" if k else "false"
    if isinstance(k, (int, float)):
        return str(k)
    return repr(k)


def _coerce_typed_sentinel(value: Any) -> Dict[str, Any]:
    """Produce the ``{"__type__": "...", "value": "..."}`` sentinel
    for a non-JSON-native value. The tag vocabulary is closed so the
    backend's structural fingerprint sees a stable shape regardless
    of which specific datetime/UUID/Decimal subclass was used."""
    import datetime as _dt
    import uuid as _uuid
    import decimal as _dec
    from pathlib import PurePath

    if isinstance(value, _dt.datetime):
        return {"__type__": "datetime", "value": value.isoformat()}
    if isinstance(value, _dt.date):
        return {"__type__": "date", "value": value.isoformat()}
    if isinstance(value, _dt.time):
        return {"__type__": "time", "value": value.isoformat()}
    if isinstance(value, _dt.timedelta):
        return {"__type__": "timedelta", "value": str(value)}
    if isinstance(value, _uuid.UUID):
        return {"__type__": "uuid", "value": str(value)}
    if isinstance(value, _dec.Decimal):
        return {"__type__": "decimal", "value": str(value)}
    if isinstance(value, (bytes, bytearray)):
        # Bytes are NOT JSON-encodable; tag and ascii-truncate so
        # the dashboard can show SOMETHING without spilling binary.
        try:
            preview = bytes(value)[:64].decode("ascii", errors="replace")
        except Exception:
            preview = ""
        return {"__type__": "bytes", "value": preview, "size": len(value)}
    if isinstance(value, PurePath):
        return {"__type__": "path", "value": str(value)}
    if isinstance(value, set):
        # set / frozenset aren't JSON-encodable; tag as a typed list
        # so the order-insensitive nature is preserved in the shape.
        return {
            "__type__": "set",
            "value": sorted(
                (_coerce_set_member(v) for v in value),
                key=lambda x: repr(x),
            ),
        }
    if isinstance(value, frozenset):
        return {
            "__type__": "frozenset",
            "value": sorted(
                (_coerce_set_member(v) for v in value),
                key=lambda x: repr(x),
            ),
        }
    # Pydantic / dataclass / custom class, tag with the class name
    # so structural drift between "returns User" and "returns
    # AdminUser" gets caught even when both happen to share field
    # names. Best-effort string preview via repr (truncated to keep
    # the sentinel small).
    cls_name = type(value).__name__
    try:
        preview = repr(value)
        if len(preview) > 200:
            preview = preview[:197] + "..."
    except Exception:
        preview = "<unrepresentable>"
    return {"__type__": "object", "class": cls_name, "value": preview}


def _coerce_set_member(v: Any) -> Any:
    """Set members must themselves be JSON-encodable for the sorted
    output to work. Primitives pass through; complex members reduce
    to their typed sentinel."""
    if v is None or isinstance(v, (str, int, float, bool)):
        return v
    return _coerce_typed_sentinel(v)


def tool(func: F) -> F:
    """Decorate a function as an observable tool call.

    Example::

        import mesedi

        @mesedi.tool
        def search_web(query: str) -> list[str]:
            ...

        @mesedi.wrap
        def run_agent(question: str) -> str:
            results = search_web(question)
            return f"Found {len(results)} results"

    Each call to ``search_web`` from inside ``run_agent`` will emit a
    ``tool_call`` event tagged with the enclosing execution_id and the
    next sequence number for that execution.
    """

    @functools.wraps(func)
    def inner(*args: Any, **kwargs: Any) -> Any:
        ctx = current_execution_context()
        if ctx is None:
            # No active execution, run unobserved. This is the
            # fail-open path for tests / scripts that call a tool
            # directly without going through @wrap.
            return func(*args, **kwargs)

        # Halt-safe boundary: budget check runs BEFORE the tool's
        # work, so a halt fires at this checkpoint rather than mid-
        # tool. Lets standard try/finally cleanup unwind cleanly.
        ctx.check_budget()

        client = get_client()
        tool_name = getattr(func, "__name__", "<unknown>")
        # `inner`, NOT `func`. This is the whole point and it was
        # wrong until 2026-08-27.
        #
        # `inner` is the object the caller holds and the object a
        # tool-calling framework introspects: inspect.getdoc(my_tool)
        # returns inner.__doc__, and that is the text handed to the
        # model as the tool's description. `func` is the undecorated
        # original, reachable only from this closure.
        #
        # functools.wraps copies __doc__ from func to inner ONCE, at
        # decoration time, in one direction. So any later change to
        # the description, which is precisely the MCP tool-poisoning
        # case this field exists to catch, lands on `inner` and is
        # invisible from `func`.
        #
        # Reading `func` made the field technically present and
        # practically useless: the synthetic-customer test poisoned a
        # description, the SDK sent the clean one eleven times, and
        # the detector correctly reported no drift.
        tool_description = _tool_description(inner)
        # Declared input schema, read at CALL time off the DECORATED
        # object for exactly the reasons the description is: a
        # swapped schema between calls is the event worth catching,
        # and frameworks attach their schema (args_schema and
        # friends) to the object the caller holds, which is inner.
        schema_hash = _input_schema_hash(inner)
        sequence = ctx.next_sequence()
        event_id = new_event_id()
        args_summary = _summarize_args(args, kwargs)
        if ctx.budget_tracker is not None:
            ctx.budget_tracker.increment_steps()

        start_wall = time.perf_counter()
        # Collects mesedi.record_effects() calls made by the tool body
        # (effects.py); sent as the call's "effects".
        effects: List[str] = []
        effects_token = _current_effects.set(effects)
        try:
            result = func(*args, **kwargs)
        except BaseException as exc:
            duration_ms = _elapsed_ms(start_wall)
            payload: Dict[str, Any] = {
                "tool_name": tool_name,
                "arguments": args_summary,
                "status": "failed",
                "exception_type": type(exc).__name__,
                "exception_message": _truncate(str(exc), _MAX_EXC_MSG),
            }
            if tool_description:
                payload["tool_description"] = tool_description
            if schema_hash:
                payload["input_schema_hash"] = schema_hash
            # A failed call may still have changed something.
            if effects:
                payload["effects"] = list(effects)
            client.submit_event(Event(
                event_id=event_id,
                execution_id=ctx.execution_id,
                event_type=EventType.TOOL_CALL,
                sequence=sequence,
                timestamp=utcnow_rfc3339(),
                duration_ms=duration_ms,
                payload=payload,
            ))
            raise
        finally:
            _current_effects.reset(effects_token)

        duration_ms = _elapsed_ms(start_wall)
        payload: Dict[str, Any] = {
            "tool_name": tool_name,
            "arguments": args_summary,
            "status": "ok",
            # Human-readable repr for dashboard display. Kept
            # alongside structured return_value below so the UI
            # can render whatever shape the customer's tool
            # actually returns.
            "result_summary": _truncate(repr(result), _MAX_RESULT_REPR),
        }
        if tool_description:
            payload["tool_description"] = tool_description
        if schema_hash:
            payload["input_schema_hash"] = schema_hash
        # Structured JSON form for backend detectors (specifically
        # tool_schema_drift, which fingerprints the return shape).
        # Only present when the result is JSON-serializable;
        # detectors gracefully no-op on its absence.
        structured = _structured_return_value(result)
        if structured is not None:
            payload["return_value"] = structured
        if effects:
            payload["effects"] = list(effects)
        client.submit_event(Event(
            event_id=event_id,
            execution_id=ctx.execution_id,
            event_type=EventType.TOOL_CALL,
            sequence=sequence,
            timestamp=utcnow_rfc3339(),
            duration_ms=duration_ms,
            payload=payload,
        ))
        return result

    return inner  # type: ignore[return-value]


def _elapsed_ms(start_wall: float) -> int:
    return int((time.perf_counter() - start_wall) * 1000)


def _input_schema_hash(func: Any) -> str:
    """Hash of the tool's DECLARED input schema, "" when none exists.

    A plain Python function declares no schema and that absence is
    the honest answer, the detector has no opinion about it. A
    schema exists when a framework attached one to the decorated
    object: ``args_schema`` (LangChain's convention, a Pydantic
    model) or a literal ``input_schema`` dict (the MCP convention).
    Read at call time, same reasoning as the description above.
    """
    explicit = getattr(func, "input_schema", None)
    if isinstance(explicit, dict):
        return input_schema_hash(explicit)
    model = getattr(func, "args_schema", None)
    if model is not None:
        for attr in ("model_json_schema", "schema"):  # pydantic v2, then v1
            fn = getattr(model, attr, None)
            if callable(fn):
                try:
                    return input_schema_hash(fn())
                except Exception:
                    return ""
    return ""


def _tool_description(func: Any) -> str:
    """Return the tool's description as the model would see it.

    That is the docstring, since that is what tool-calling frameworks
    hand to the model as the tool's description. Read at CALL time
    rather than decoration time on purpose: a poisoned MCP server
    swaps the description between calls, and reading it once at import
    would miss exactly the change worth catching.

    Callers must pass the DECORATED object, not the function it
    wraps. Reading at call time is necessary but not sufficient: read
    the wrong object at the right time and a swapped description is
    still invisible. See the comment at the call site.

    Returns "" when there is no docstring. The caller omits the field
    entirely in that case rather than sending an empty string, so the
    backend can distinguish "no description" from "description was
    emptied", which are different events.
    """
    doc = getattr(func, "__doc__", None)
    if not isinstance(doc, str):
        return ""
    doc = doc.strip()
    if not doc:
        return ""
    if len(doc) > _MAX_TOOL_DESCRIPTION:
        # Mark the truncation inline. Without this a description that
        # grows past the cap looks identical to one that was edited,
        # and the drift detector would fire on a non-event.
        return cut_clean(doc, _MAX_TOOL_DESCRIPTION) + "...[truncated]"
    return doc

def _summarize_args(args: Any, kwargs: Any) -> Dict[str, Any]:
    """Produce a JSON-friendly, length-bounded summary of call arguments."""
    return {
        "args": [_truncate(repr(a), _MAX_ARG_REPR) for a in args],
        "kwargs": {k: _truncate(repr(v), _MAX_ARG_REPR) for k, v in kwargs.items()},
    }


def _truncate(s: str, max_len: int) -> str:
    """Truncate s to max_len chars, indicating truncation with an ellipsis."""
    # Secrets out before cutting (see _redact.truncate_clean): this is
    # how a tool's result_summary, its repr, is made, and a cut secret
    # would otherwise survive (outside review round 5, N13).
    return truncate_clean(s, max_len)
