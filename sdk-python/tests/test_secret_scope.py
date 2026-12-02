"""Secrets are removed from every field the SDK writes (outside review
round 5, finding N13, 1 December 2026).

The reviewer's case: a tool returning a GitHub token and an Anthropic key
was stored with return_value redacted and result_summary, the repr the
SDK writes beside it, holding both keys in clear. These tests drive the
real @tool decorator and the real shipper.
"""

from __future__ import annotations

import json
import re
import sys
from typing import Any, List

import httpx
import pytest

import mesedi
from mesedi import _redact
from mesedi._shipper import EventShipper
from mesedi.events import Event

wrap_mod = sys.modules["mesedi.wrap"]
tool_mod = sys.modules["mesedi.tool"]

GITHUB = "gh" + "p_" + "a" * 36
ANTHROPIC = "sk-" + "ant-" + "api03-" + "A" * 95


def _no_rule_matches(text: str) -> List[str]:
    return [rule_id for rule_id, rx in _redact._COMPILED if rx.search(text)]


class _Capture:
    def __init__(self) -> None:
        self.events: List[Any] = []
        self.base_url = ""
        self.api_key = ""

    def submit_execution_start(self, _e: Any) -> None:
        return

    def submit_execution_end(self, _e: Any) -> None:
        return

    def submit_event(self, event: Any) -> None:
        self.events.append(event)


@pytest.fixture()
def cap(monkeypatch: pytest.MonkeyPatch) -> _Capture:
    c = _Capture()
    monkeypatch.setattr(wrap_mod, "get_client", lambda *a, **k: c)
    monkeypatch.setattr(tool_mod, "get_client", lambda *a, **k: c)
    return c


def test_the_reviewers_tool_answer_leaves_no_secret_in_any_field(cap: _Capture) -> None:
    @mesedi.tool
    def fetch_config() -> Any:
        return {"db": "ok", "token": GITHUB, "note": "anthropic key is " + ANTHROPIC}

    @mesedi.wrap
    def agent() -> None:
        fetch_config()

    agent()
    call = [e for e in cap.events if e.event_type == "tool_call"][-1]
    # What the shipper and chain will send: the same cleaning the chain
    # applies before signing.
    sent = _redact.redact_payload(call.event_type, call.payload)
    text = json.dumps(sent)
    assert _no_rule_matches(text) == [], text
    assert "[REDACTED:github_personal_token]" in sent["result_summary"]


def test_a_summary_cut_through_a_secret_keeps_no_piece_of_it(cap: _Capture) -> None:
    """The repr is cut at 500 characters. A cut through the key would
    leave a piece too short for its rule, so the summary is cleaned
    before it is cut."""
    pad = "x" * 470

    @mesedi.tool
    def leaky() -> Any:
        return pad + " " + ANTHROPIC

    @mesedi.wrap
    def agent() -> None:
        leaky()

    agent()
    call = [e for e in cap.events if e.event_type == "tool_call"][-1]
    summary = call.payload["result_summary"]
    assert "AAAAAAAA" not in summary and "sk-ant" not in summary, summary
    assert len(summary) <= 500


def test_the_size_cap_cuts_after_secrets_are_removed() -> None:
    """The shipper's payload cap shortens the longest field. It runs on
    the cleaned payload, so it cannot cut a secret into an unmatched
    piece."""
    bodies: List[bytes] = []

    def ok(request: httpx.Request) -> httpx.Response:
        body = request.content
        if request.headers.get("content-encoding") == "zstd":
            import zstandard

            body = zstandard.ZstdDecompressor().decompressobj().decompress(body)
        bodies.append(body)
        return httpx.Response(200, json={"ok": True})

    http = httpx.Client(transport=httpx.MockTransport(ok), base_url="http://fake")
    shipper = EventShipper(http, flush_interval_ms=10, max_retries=1, max_payload_bytes=1024)
    # Placed so the cap's cut, without cleaning first, would leave
    # "sk-ant-api03-" and nine letters: too short for the rule.
    big = "y" * 686 + " " + ANTHROPIC + " " + "z" * 2000
    shipper.submit_event(Event(event_id="e1", execution_id="x1", event_type="memory_operation",
                               sequence=1, payload={"value": big}))
    assert shipper.flush(timeout=5.0)
    shipper.shutdown(timeout=5.0)
    sent = b"".join(bodies).decode()
    assert "AAAAAAAA" not in sent and "sk-ant" not in sent
    assert re.search(r"REDACTED:anthropic_api_key|mesedi:truncated", sent)
