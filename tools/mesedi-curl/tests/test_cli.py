# CLI argument parsing + body resolution tests.
#
# Network-side behavior is covered by tests in test_mesedi_client.py;
# this file only exercises argparse + body decoding logic.

import io
import sys
from pathlib import Path

import pytest

from mesedi_curl import cli


def test_version_flag(capsys):
    rc = cli.main(["--version"])
    captured = capsys.readouterr()
    assert "mesedi-curl" in captured.out
    assert rc == 0


def test_help_when_no_url(capsys):
    """Without a URL, we should print help and exit 2 (matches curl's
    behavior of exit 2 on usage error)."""
    rc = cli.main([])
    assert rc == 2


def test_parse_headers_drops_malformed():
    headers = cli._parse_headers(
        ["Authorization: Bearer abc", "no-colon-here", "X-Custom: yes"]
    )
    assert headers["Authorization"] == "Bearer abc"
    assert headers["X-Custom"] == "yes"
    assert "no-colon-here" not in headers


def test_parse_headers_strips_whitespace():
    headers = cli._parse_headers(["  Content-Type :  application/json  "])
    assert headers["Content-Type"] == "application/json"


def test_parse_headers_keeps_last_duplicate():
    """curl semantics: last header wins."""
    headers = cli._parse_headers(["X-Foo: a", "X-Foo: b"])
    assert headers["X-Foo"] == "b"


def test_has_header_ci():
    assert cli._has_header_ci({"Content-Type": "x"}, "content-type") is True
    assert cli._has_header_ci({"Content-Type": "x"}, "X-Other") is False


def test_resolve_body_with_data_raw():
    args = cli._build_parser().parse_args(
        ["--data-raw", "@notafile", "https://example.com"]
    )
    body = cli._resolve_body(args)
    assert body == b"@notafile"


def test_resolve_body_with_inline_data():
    args = cli._build_parser().parse_args(
        ["-d", '{"hello":"world"}', "https://example.com"]
    )
    body = cli._resolve_body(args)
    assert body == b'{"hello":"world"}'


def test_resolve_body_with_file_reference(tmp_path):
    f = tmp_path / "body.json"
    f.write_bytes(b'{"from":"file"}')
    args = cli._build_parser().parse_args(["-d", f"@{f}", "https://example.com"])
    body = cli._resolve_body(args)
    assert body == b'{"from":"file"}'


def test_resolve_body_with_stdin(monkeypatch):
    monkeypatch.setattr(sys, "stdin", _make_stdin(b'{"from":"stdin"}'))
    args = cli._build_parser().parse_args(["-d", "@-", "https://example.com"])
    body = cli._resolve_body(args)
    assert body == b'{"from":"stdin"}'


def test_resolve_body_no_data_returns_none():
    args = cli._build_parser().parse_args(["https://example.com"])
    body = cli._resolve_body(args)
    assert body is None


def _make_stdin(content: bytes):
    """Create a fake sys.stdin whose .buffer.read() returns content."""

    class _Buf:
        def __init__(self, c):
            self._c = c

        def read(self):
            return self._c

    class _Stdin:
        def __init__(self, c):
            self.buffer = _Buf(c)

    return _Stdin(content)


def test_a_failed_call_signs_with_its_kind_and_code_not_its_text():
    """The error text quotes the request address, which can carry an API
    key; the run's crash signature is the failure kind and curl's exit
    code, and the text goes to the output summary, which Mesedi cleans on
    arrival (outside review round 7, N26)."""
    from mesedi_curl.mesedi_client import CapturedCall, MesediConfig, _build_execution_body

    key = "AIza" + "B" * 35
    call = CapturedCall(execution_id="exec-1", started_at=1.0, ended_at=2.0)
    call.error = f"connection_error: Max retries exceeded with url: /v1beta/models/x:generateContent?key={key}"
    call.error_kind, call.curl_code = "connection_error", 7
    body = _build_execution_body(MesediConfig(api_key="k"), call)
    assert body["crash_signature"] == "connection_error:7"
    assert key not in body["crash_signature"]
    assert body["output_summary"].startswith("connection_error:")


def test_text_is_cut_at_a_space_so_no_part_of_a_key_is_sent():
    """A key that crosses the length limit is dropped whole: half a key
    matches no rule, so Mesedi could not remove it (batch 12 attack
    review)."""
    from mesedi_curl.mesedi_client import CapturedCall, MesediConfig, _build_execution_body
    from mesedi_curl.providers import cut_at_space

    key = "AIza" + "B" * 35
    call = CapturedCall(execution_id="exec-1", started_at=1.0, ended_at=2.0)
    call.error = "connection_error: " + "x " * 228 + "url: /v1beta/m:gen?key=" + key + " tail"
    call.error_kind, call.curl_code = "connection_error", 7
    body = _build_execution_body(MesediConfig(api_key="k"), call)
    assert len(body["output_summary"]) <= 512
    assert "AIza" not in body["output_summary"] and "BBBB" not in body["output_summary"]
    assert cut_at_space("short text", 512) == "short text"
    assert cut_at_space("one two three", 7) == "one two"
    assert cut_at_space("one two three", 8) == "one two"
    assert cut_at_space("x" * 600, 512) == ""


def test_ids_cannot_look_like_a_card_number():
    """Run and event ids use the SDKs' prefix-and-hex form, never a dashed
    UUID, whose digit groups can take a card number's shape."""
    import re
    from mesedi_curl.mesedi_client import CapturedCall

    for _ in range(200):
        call = CapturedCall()
        assert re.fullmatch(r"exec-[0-9a-f]{32}", call.execution_id)
        assert re.fullmatch(r"evt-[0-9a-f]{32}", call.event_id)


def test_the_readme_says_what_a_call_records():
    """The README lists what a run and its event carry and what is never
    sent. A field added or taken away must change that text too."""
    from mesedi_curl.mesedi_client import (
        CapturedCall,
        MesediConfig,
        _build_event_body,
        _build_execution_body,
    )

    config = MesediConfig(api_key="k")
    call = CapturedCall(
        method="DELETE",
        url="https://api.example.com/v1/only-in-the-address",
        status_code=404,
        provider="openai",
        model="a-model",
        user_prompt_preview="p " * 2000,
        response_preview="r " * 2000,
        ended_at=1.0,
    )
    run = _build_execution_body(config, call)
    event = _build_event_body(call)
    assert set(run) == {
        "execution_id", "status", "started_at", "ended_at", "duration_ms",
        "total_tokens_in", "total_tokens_out", "sdk_language", "sdk_version",
        "input_summary", "output_summary",
    }
    assert set(event["payload"]) == {
        "provider", "model", "user_message", "response", "input_tokens",
        "output_tokens", "latency_ms", "finish_reason",
    }
    # Mesedi's checks for injected prompts, repeated prompts and topic
    # drift read this field and no other.
    assert event["payload"]["user_message"] == call.user_prompt_preview
    assert len(run["input_summary"]) <= 512 and len(run["output_summary"]) <= 512
    sent = repr(run) + repr(event)
    for never in ("DELETE", "only-in-the-address", "404"):
        assert never not in sent

    from mesedi_curl.providers import PREVIEW_CHARS

    readme = (Path(__file__).resolve().parents[1] / "README.md").read_text()
    text = " ".join(readme.split())
    assert "at most 512 characters each" in text
    assert f"at most {PREVIEW_CHARS:,} characters each" in text
    assert "The method, the headers, the rest of the request body and an HTTP status under 500 are not sent" in text
    assert "full request body" not in text
