"""Runs the shared redaction spec (spec/dlp_redaction_test_vectors.json and
the case files it lists).

The backend runs the same file in backend/internal/dlp/spec_vectors_test.go
and backend/internal/api/dlp_ingest_test.go, and the TypeScript SDK in
src/redact.test.ts. From 0.11.0 this SDK removes secrets before it
fingerprints and signs a report, so all three must redact identically.
"""

from __future__ import annotations

import json
import random
import re
from pathlib import Path

from mesedi import _redact
from mesedi._chain import ReportChainer, fingerprint, payload_bytes
from mesedi.events import Event

SPEC_DIR = Path(__file__).resolve().parents[2] / "spec"
SPEC = json.loads((SPEC_DIR / "dlp_redaction_test_vectors.json").read_text())
# The text cases sit in the files vector_files lists, grouped by kind of
# secret; vector_count is their total (see the test below).
SPEC["vectors"] = [v for name in SPEC["vector_files"] for v in json.loads((SPEC_DIR / name).read_text())["vectors"]]


def test_every_shared_case_file_is_listed_and_counted():
    """A case file that goes missing, is added without being listed, or
    loses or gains a case fails here, so the three implementations cannot
    be tested against different sets of cases without anyone noticing."""
    assert len(SPEC["vectors"]) == SPEC["vector_count"]
    on_disk = sorted(p.relative_to(SPEC_DIR).as_posix() for p in (SPEC_DIR / "dlp_redaction_vectors").glob("*.json"))
    assert on_disk == sorted(SPEC["vector_files"])
    names = [v["name"] for v in SPEC["vectors"]]
    assert len(names) == len(set(names))


def test_the_rules_are_the_backends():
    assert [(r["id"], r["pattern"], r["severity"], r["guard"], r["keep_if"], r["skip_in_number"], r["need"]) for r in SPEC["rules"]] == list(_redact.RULES)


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
    assert _redact._ignorable("\u200b") and _redact._ignorable("­")
    assert not _redact._ignorable("a") and not _redact._ignorable(" ")
    assert _redact._char_ref("&#103;x", 0) == ("g", 6)
    assert _redact._char_ref("&#x5F;", 0) == ("_", 6)
    assert _redact._char_ref("&lowbar;", 0) == ("_", 8)
    assert _redact._char_ref("&nosuch;", 0) == (None, 0)
    assert _redact._char_ref("&#xD800;", 0) == (None, 0)
    decoded, idx, gaps = _redact._decode("a\u200bb%5Fc&#100;")
    assert decoded == "ab_cd"
    assert idx == [0, 2, 3, 6, 7, 13]
    # The invisible character's place is kept: the scan reads it as a boundary.
    assert gaps == [False, True, False, False, False, False]


def test_ordinary_text_is_never_touched():
    """The shared false-alarm set: ordinary text no rule may match
    (outside review round 7, N29)."""
    assert len(SPEC["ordinary_texts"]) >= 15
    for text in SPEC["ordinary_texts"]:
        assert _redact.redact_text(text) == (text, []), text


def test_number_keys_are_scanned_as_json_writes_them():
    """json.dumps writes a number key as text, and the backend scans that
    text, so the SDK scans it too and never sends a key the backend would
    rewrite after signing (batch 12 attack review)."""
    card = "".join(["4111", "1111", "1111", "1111"])
    assert _redact.redact_payload("x", {int(card): "v"}) == {"[REDACTED:credit_card_pan]": "v"}
    mixed = {"a": {int(card): 1, "k": [1, 2]}}
    assert _redact.redact_payload("x", mixed) == {"a": {"[REDACTED:credit_card_pan]": 1, "k": [1, 2]}}
    clean = {"a": {1: 1, True: 2, None: 3, "k": "ok"}}
    assert _redact.redact_payload("x", clean) is clean
    # A secret spanning a key and its value is found in the field's JSON
    # text even when a number key sits beside it.
    spanning = {"a": {1: "x", "type": "service_account"}}
    assert _redact.redact_payload("x", spanning) == {"a": '{"1":"x",[REDACTED:gcp_service_account_json]}'}


# Texts where removing one secret changes what sits beside another: a match
# skipped because it touched a letter or digit is found once its neighbour,
# often hidden behind an invisible character or a code, has become a mark
# (batch 12 third attack pass). The backend uses the same pieces in
# spec_vectors_test.go and the TypeScript SDK in redact.test.ts.
REDACT_TWICE_PARTS = ["123-45-" + "6789", "4111" + "111111111111", "AKIA\u200b" + "ABCDEFGHIJKLMNOP",
                      "AKIA&#173;" + "ABCDEFGHIJKLMNOP", "AKIA" + "ABCDEFGHIJKLMNOP",
                      "ghp\u200b_" + "abcdefghijklmnopqrstuvwxyz0123456789",
                      "ghp_" + "abcdefghijklmnopqrstuvwxyz0123456789", "sk-proj-" + "abcdefghijk%6Cmnopqrstuvwx1",
                      "hf_" + "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdef1", "\u200b", "&#173;", "&shy", "&#65;", "%41", "\\063",
                      "\\u0041", "x", " ", "9", ".", "-", "_"]


def test_redacting_twice_changes_nothing():
    texts = list(SPEC["ordinary_texts"]) + ["".join(v["text_parts"]) for v in SPEC["vectors"]]
    rnd = random.Random(7)
    texts += ["".join(rnd.choice(REDACT_TWICE_PARTS) for _ in range(rnd.randint(1, 13))) for _ in range(20000)]
    for text in texts:
        once, _ = _redact.redact_text(text)
        assert _redact.redact_text(once) == (once, []), text


def test_cleaning_a_cleaned_report_changes_nothing():
    for v in SPEC["payload_vectors"]:
        once = json.loads("".join(v["redacted_parts"]))
        assert _redact.redact_payload(v["event_type"], once) == once, v["name"]


def test_a_key_glued_to_copies_of_itself_is_removed_in_full():
    # The same rule searches again from a few characters before the end of
    # each match, which reaches back past the start of the next key, as the
    # backend checks (TestEveryKeyStartFitsTheOverlapSearch). Social
    # security and card numbers glued to a copy read as one longer number,
    # which is left alone.
    sample = {}
    for v in SPEC["vectors"]:
        text = "".join(v["text_parts"])
        for start, end, rule_id in _redact._scan(text):
            key = text[start:end]
            if rule_id not in sample and _redact._scan(key) == [[0, len(key), rule_id]]:
                sample[rule_id] = key
    for rule in SPEC["rules"]:
        assert rule["id"] in sample, rule["id"]
        if rule["id"] in ("ssn_us", "credit_card_pan"):
            continue
        for n in (2, 3, 4):
            out, _ = _redact.redact_text(sample[rule["id"]] * n)
            assert re.sub(r"\[REDACTED:[a-z_]+\]", "", out) == "", (rule["id"], n, out)
