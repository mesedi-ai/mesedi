"""Runs the shared redaction spec (spec/dlp_redaction_test_vectors.json).

The backend runs the same file in backend/internal/dlp/spec_vectors_test.go
and backend/internal/api/dlp_ingest_test.go, and the TypeScript SDK in
src/redact.test.ts. From 0.11.0 this SDK removes secrets before it
fingerprints and signs a report, so all three must redact identically.
"""

from __future__ import annotations

import json
from pathlib import Path

from mesedi import _redact
from mesedi._chain import ReportChainer, fingerprint, payload_bytes
from mesedi.events import Event

SPEC = json.loads((Path(__file__).resolve().parents[2] / "spec" / "dlp_redaction_test_vectors.json").read_text())


def test_the_rules_are_the_backends():
    assert [(r["id"], r["pattern"], r["severity"]) for r in SPEC["rules"]] == list(_redact.RULES)


def test_the_fields_are_the_backends():
    assert {k: tuple(v) for k, v in SPEC["fields"].items()} == _redact.FIELDS


def test_every_vector_redacts_as_the_backend_does():
    for v in SPEC["vectors"]:
        # Stored in pieces so no file holds a whole key-shaped string.
        text, want = "".join(v["text_parts"]), "".join(v["redacted_parts"])
        redacted, ids = _redact.redact_text(text)
        assert (redacted, ids) == (want, v["rule_ids"]), v["name"]


def test_a_structured_field_becomes_its_redacted_text_only_when_needed():
    clean = {"tool_name": "fetch", "arguments": {"url": "https://example.com"}}
    assert _redact.redact_payload("tool_call", clean) is clean
    dirty = {"tool_name": "fetch", "arguments": {"key": "AKIA" + "ABCDEFGHIJKLMNOP", "n": 1}}
    out = _redact.redact_payload("tool_call", dirty)
    assert out["arguments"] == '{"key":"[REDACTED:aws_access_key]","n":1}'
    assert out["tool_name"] == "fetch"
    assert dirty["arguments"]["key"] == "AKIA" + "ABCDEFGHIJKLMNOP", "the caller's payload was changed in place"


def test_unscanned_types_and_fields_pass_through():
    p = {"note": "AKIA" + "ABCDEFGHIJKLMNOP"}
    assert _redact.redact_payload("tool_call", p) is p
    assert _redact.redact_payload("checkpoint", {"user_message": "AKIA" + "ABCDEFGHIJKLMNOP"})["user_message"] == "AKIA" + "ABCDEFGHIJKLMNOP"
    assert _redact.redact_payload("llm_call", "not a dict") == "not a dict"


def test_the_fingerprint_covers_the_redacted_payload():
    """The point of redacting first: what is signed is what is stored."""
    e = Event(event_id="e1", execution_id="x1", event_type="llm_call", sequence=1,
              payload={"user_message": "my key is " + "sk_" + "live_" + "abcdefghijklmnopqrstuvwx"})
    signed = []
    chainer = ReportChainer(lambda fp: (signed.append(fp) or ("k1", b"s" * 64)))
    chainer.chain(e)
    assert e.payload == {"user_message": "my key is [REDACTED:stripe_live_secret_key]"}
    want = fingerprint(event_id="e1", execution_id="x1", event_type="llm_call", sequence=1,
                       timestamp=e.timestamp, duration_ms=e.duration_ms,
                       payload=payload_bytes(e.payload), chain_prev=e.chain_prev)
    assert signed == [bytes.fromhex(want)]
