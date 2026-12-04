"""Runs the shared redaction spec (spec/dlp_redaction_test_vectors.json).

The backend runs the same file in backend/internal/dlp/spec_vectors_test.go
and backend/internal/api/dlp_ingest_test.go, and the TypeScript SDK in
src/redact.test.ts. From 0.11.0 this SDK removes secrets before it
fingerprints and signs a report, so all three must redact identically.
"""

from __future__ import annotations

import json
import re
from pathlib import Path

from mesedi import _redact
from mesedi._chain import ReportChainer, fingerprint, payload_bytes
from mesedi.events import Event

SPEC = json.loads((Path(__file__).resolve().parents[2] / "spec" / "dlp_redaction_test_vectors.json").read_text())


def test_the_rules_are_the_backends():
    assert [(r["id"], r["pattern"], r["severity"]) for r in SPEC["rules"]] == list(_redact.RULES)


def test_every_vector_redacts_as_the_backend_does():
    for v in SPEC["vectors"]:
        # Stored in pieces so no file holds a whole key-shaped string.
        text, want = "".join(v["text_parts"]), "".join(v["redacted_parts"])
        redacted, ids = _redact.redact_text(text)
        assert (redacted, ids) == (want, v["rule_ids"]), v["name"]


def test_every_payload_vector_redacts_as_the_backend_does():
    """Every value of every report kind (outside review round 5, N13)."""
    assert len(SPEC["payload_vectors"]) >= 10
    for v in SPEC["payload_vectors"]:
        payload = json.loads("".join(v["payload_parts"]))
        want = json.loads("".join(v["redacted_parts"]))
        got = _redact.redact_payload(v["event_type"], payload)
        assert got == want, v["name"]
        marks = sorted(re.findall(r"\[REDACTED:([a-z_]+)\]", json.dumps(got)))
        assert marks == v["rule_ids"], v["name"]


def test_the_callers_payload_is_never_changed_in_place():
    deep = {"state": {"a": [{"k": "AKIA" + "ABCDEFGHIJKLMNOP"}]}}
    out = _redact.redact_payload("checkpoint", deep)
    assert out["state"]["a"][0]["k"] == "[REDACTED:aws_access_key]"
    assert deep["state"]["a"][0]["k"] == "AKIA" + "ABCDEFGHIJKLMNOP"


def test_a_clean_payload_is_returned_as_it_is():
    clean = {"tool_name": "fetch", "arguments": {"url": "https://example.com"}, "n": 4}
    assert _redact.redact_payload("tool_call", clean) is clean
    assert _redact.redact_payload("llm_call", "not a dict") == "not a dict"


def test_a_tuple_stays_a_tuple():
    out = _redact.redact_payload("checkpoint", {"t": ("x", "AKIA" + "ABCDEFGHIJKLMNOP")})
    assert out["t"] == ("x", "[REDACTED:aws_access_key]")


def test_a_secret_spread_over_values_is_found_in_the_fields_text():
    """A cloud service-account file's type field spans a key and a
    value; only the field's JSON text shows it, so the field becomes its
    redacted text, as the backend stores it."""
    value = {"type": "service_" + "account", "project_id": "p1"}
    assert _redact._json_text(value) == '{"project_id":"p1",' + '"type"' + ':"service_account"}'
    cleaned, changed = _redact._clean_field(value)
    assert changed and cleaned == '{"project_id":"p1",[REDACTED:gcp_service_account_json]}'
    assert _redact._json_text(object()) is None
    assert _redact._clean_field({"x": object()})[1] is False


def test_cutting_text_removes_secrets_first():
    """A cut through a secret would leave a piece too short for its rule
    to match; the piece would then be stored (round 5, N13)."""
    key = "sk-" + "ant-" + "api03-" + "A" * 40
    text = "x" * 10 + " " + key + " " + "y" * 100
    for cut in (_redact.truncate_clean(text, 30), _redact.cut_clean(text, 30)):
        assert "AAAA" not in cut and "sk-ant" not in cut, cut
    assert _redact.truncate_clean(text, 30).endswith("...")
    assert len(_redact.truncate_clean(text, 30)) <= 30
    assert len(_redact.cut_clean(text, 30)) <= 30
    assert _redact.truncate_clean("short", 30) == "short"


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


def test_the_decoding_helpers_follow_the_shared_list():
    """The fixed decoding list the backend (internal/dlp/decode.go) and the
    TypeScript SDK use too (outside review round 6, N22)."""
    assert _redact._ignorable("​") and _redact._ignorable("­")
    assert not _redact._ignorable("a") and not _redact._ignorable(" ")
    assert _redact._char_ref("&#103;x", 0) == ("g", 6)
    assert _redact._char_ref("&#x5F;", 0) == ("_", 6)
    assert _redact._char_ref("&lowbar;", 0) == ("_", 8)
    assert _redact._char_ref("&nosuch;", 0) == (None, 0)
    assert _redact._char_ref("&#xD800;", 0) == (None, 0)
    decoded, idx = _redact._decode("a​b%5Fc&#100;")
    assert decoded == "ab_cd"
    assert idx == [0, 2, 3, 6, 7, 13]
