"""Secret redaction before a report is fingerprinted and signed.

From version 0.11.0 the SDK removes secrets from a report before it is
chained, so the report's fingerprint (and signature) covers exactly what
Mesedi stores. Until then the backend removed them on arrival, after the
fingerprint was taken, so a redacted report's content no longer matched
its fingerprint and the evidence checker could not tell redaction from a
forgery (the outside review's round 4, finding N2).

From version 0.12.0 every value of every report is scanned: every string,
every object key and every number, at any depth, and then each top-level
field's JSON text, for a secret that spans several values. Until then
only a fixed list of fields per report kind was scanned, so a secret in
any other field (a tool's result_summary, a memory write, a checkpoint)
was signed and stored in clear (the outside review's round 5, N13).

The rules and the results are the backend's own:
spec/dlp_redaction_test_vectors.json holds both, and the backend, this
SDK and the TypeScript SDK each fail their tests if they differ from it.
The backend still scans every report as a second pass (with the
project's custom patterns too), and it raises the same data_leakage
alert for each [REDACTED:rule] mark this module leaves.
"""

from __future__ import annotations

import json
import re
from typing import Any, Dict, List, Tuple

# (rule id, pattern, severity), in the order the backend lists them. On
# an exact tie (an Anthropic key, which the OpenAI rule also matches)
# the rule listed first names the match.
RULES: Tuple[Tuple[str, str, str], ...] = (
    ('anthropic_api_key', 'sk-ant-(?:api03-)?[A-Za-z0-9_-]{20,}\\b', 'critical'),
    ('aws_access_key', 'AKIA[0-9A-Z]{16}\\b', 'critical'),
    ('aws_temporary_token', 'ASIA[0-9A-Z]{16}\\b', 'critical'),
    ('credit_card_pan', '\\b(?:4\\d{3}|5[1-5]\\d{2}|3[47]\\d{2}|6011)[ -]?\\d{4}[ -]?\\d{4}[ -]?\\d{4}\\b', 'high'),
    ('gcp_service_account_json', '"type"\\s*:\\s*"service_account"', 'critical'),
    ('gemini_api_key', 'AIza[A-Za-z0-9_-]{35}\\b', 'critical'),
    ('github_personal_token', '(?:ghp_[A-Za-z0-9]{36}|github_pat_[A-Za-z0-9_]{82})\\b', 'critical'),
    ('github_oauth_token', '(?:gho|ghu|ghs|ghr)_[A-Za-z0-9]{36}\\b', 'critical'),
    ('huggingface_token', '(?:hf_|api_org_)[A-Za-z0-9]{30,}\\b', 'critical'),
    ('jwt', 'eyJ[A-Za-z0-9_-]{8,}\\.[A-Za-z0-9_-]{8,}\\.[A-Za-z0-9_-]{8,}\\b', 'critical'),
    ('openai_api_key', '\\bsk-(?:proj-)?[A-Za-z0-9_-]{20,}\\b', 'critical'),
    ('private_key_pem', '-----BEGIN (?:RSA |DSA |EC |OPENSSH |PGP |ENCRYPTED )?PRIVATE KEY-----', 'critical'),
    ('slack_token', 'xox[baprs]-[A-Za-z0-9-]{10,}\\b', 'critical'),
    ('ssn_us', '\\b\\d{3}-\\d{2}-\\d{4}\\b', 'high'),
    ('stripe_live_publishable_key', 'pk_live_[0-9a-zA-Z]{24,}\\b', 'critical'),
    ('stripe_live_restricted_key', 'rk_live_[0-9a-zA-Z]{24,}\\b', 'critical'),
    ('stripe_live_secret_key', 'sk_live_[0-9a-zA-Z]{24,}\\b', 'critical'),
)

# re.ASCII: Go's regexp, which the backend uses, treats \b, \d and \s
# as ASCII; Python's default would also match non-ASCII digits and
# letters and disagree with the backend.
_COMPILED = tuple((rule_id, re.compile(pattern, re.ASCII)) for rule_id, pattern, _ in RULES)


def _scan(text: str) -> List[List[Any]]:
    """Merged matches in text as [start, end, rule id]. Overlapping
    matches keep the longer; an exact tie keeps the rule listed first."""
    hits = []
    for rule_id, rx in _COMPILED:
        for m in rx.finditer(text):
            hits.append((m.start(), m.end(), rule_id))
    if not hits:
        return []
    # sorted() is stable, so rule order survives an exact tie.
    hits = sorted(hits, key=lambda h: (h[0], -h[1]))
    merged = [list(hits[0])]
    for start, end, rule_id in hits[1:]:
        last = merged[-1]
        if start < last[1]:
            if end > last[1]:
                last[1], last[2] = end, rule_id
            continue
        merged.append([start, end, rule_id])
    return merged


def _apply(text: str, merged: List[List[Any]]) -> str:
    out, cursor = [], 0
    for start, end, rule_id in merged:
        if start < cursor:
            continue
        out.append(text[cursor:start])
        out.append("[REDACTED:" + rule_id + "]")
        cursor = end
    out.append(text[cursor:])
    return "".join(out)


# Decoding for the secret scan (outside review round 6, N22). A key
# written with an invisible character inside it, "%5F" for its
# underscore, or "&#103;" for a letter is one step from usable, so text
# is also scanned as decoded, and the matching span of the original is
# removed. The list is fixed and identical in the backend
# (internal/dlp/decode.go) and the TypeScript SDK; there is no Unicode
# letter folding, whose tables differ between runtimes.
_IGNORABLE_RANGES = (
    (0x00AD, 0x00AD), (0x034F, 0x034F), (0x061C, 0x061C), (0x180E, 0x180E),
    (0x200B, 0x200F), (0x202A, 0x202E), (0x2060, 0x2064), (0x2066, 0x2069),
    (0xFEFF, 0xFEFF),
)
_NAMED_REFS = {
    "amp": "&", "lt": "<", "gt": ">", "quot": '"', "apos": "'",
    "lowbar": "_", "UnderBar": "_", "period": ".", "colon": ":",
    "equals": "=", "sol": "/", "num": "#", "percnt": "%", "plus": "+",
}
_HEX = "0123456789abcdefABCDEF"


def _ignorable(ch: str) -> bool:
    cp = ord(ch)
    return any(lo <= cp <= hi for lo, hi in _IGNORABLE_RANGES)


def _char_ref(text: str, i: int) -> Tuple[Any, int]:
    """The character "&#N;", "&#xH;" or "&name;" at text[i] stands for,
    and its length; (None, 0) when there is none."""
    end = text.find(";", i, i + 11)
    if end < i + 2:
        return None, 0
    body = text[i + 1:end]
    if body[0] != "#":
        return _NAMED_REFS.get(body), (end + 1 - i if body in _NAMED_REFS else 0)
    digits, base = body[1:], 10
    if digits[:1] in ("x", "X"):
        digits, base = digits[1:], 16
    if not digits or (base == 10 and len(digits) > 7) or (base == 16 and len(digits) > 6):
        return None, 0
    allowed = _HEX if base == 16 else "0123456789"
    if any(c not in allowed for c in digits):
        return None, 0
    cp = int(digits, base)
    if cp == 0 or cp > 0x10FFFF or 0xD800 <= cp <= 0xDFFF:
        return None, 0
    return chr(cp), end + 1 - i


def _decode(text: str) -> Tuple[str, List[int]]:
    """The decoded text and, for each of its characters, the index in
    text where the character it came from starts, plus len(text)."""
    out: List[str] = []
    idx: List[int] = []

    def emit(ch: str, at: int) -> None:
        if not _ignorable(ch):
            out.append(ch)
            idx.append(at)

    i = 0
    while i < len(text):
        ch = text[i]
        if ch == "&":
            dec, n = _char_ref(text, i)
            if dec is not None:
                emit(dec, i)
                i += n
                continue
        elif ch == "%" and i + 2 < len(text) and text[i + 1] in _HEX and text[i + 2] in _HEX:
            v = int(text[i + 1:i + 3], 16)
            if v <= 0x7F:
                emit(chr(v), i)
                i += 3
                continue
        emit(ch, i)
        i += 1
    idx.append(len(text))
    return "".join(out), idx


def redact_text(text: str) -> Tuple[str, List[str]]:
    """Replace each secret in text with [REDACTED:<rule id>]. Returns the
    new text and the rule ids, in order: the matches in the text as sent,
    then those found only once it is decoded (see _decode)."""
    merged = _scan(text)
    redacted = _apply(text, merged) if merged else text
    ids = [h[2] for h in merged]
    decoded, idx = _decode(redacted)
    if decoded != redacted:
        found = _scan(decoded)
        if found:
            mapped = [[idx[s], idx[e], r] for s, e, r in found]
            redacted = _apply(redacted, mapped)
            ids += [h[2] for h in mapped]
    return redacted, ids


def _clean(value: Any) -> Tuple[Any, bool]:
    """value with every secret in it removed, at any depth: strings,
    object keys and numbers (a card number sent as a number is still a
    card number). A number with a secret in it becomes its redacted
    text. Lists, tuples and dicts are copied only when something
    changed; any other value is returned as it is."""
    if isinstance(value, str):
        redacted, ids = redact_text(value)
        return redacted, bool(ids)
    if isinstance(value, bool) or value is None:
        return value, False
    if isinstance(value, (int, float)):
        redacted, ids = redact_text(json.dumps(value))
        return (redacted, True) if ids else (value, False)
    if isinstance(value, dict):
        out: Dict[Any, Any] = {}
        changed = False
        for k, v in value.items():
            nk = k
            if isinstance(k, str):
                nk, key_ids = redact_text(k)
                changed = changed or bool(key_ids)
            nv, c = _clean(v)
            changed = changed or c
            out[nk] = nv
        return (out, True) if changed else (value, False)
    if isinstance(value, (list, tuple)):
        items = []
        changed = False
        for v in value:
            nv, c = _clean(v)
            changed = changed or c
            items.append(nv)
        if not changed:
            return value, False
        return (tuple(items) if isinstance(value, tuple) else items), True
    return value, False


def _json_text(value: Any) -> Any:
    """The JSON text the backend scans for a structured value, or None
    when the value has no JSON form."""
    try:
        return json.dumps(value, separators=(",", ":"), ensure_ascii=False, sort_keys=True)
    except (TypeError, ValueError):
        return None


def _clean_field(value: Any) -> Tuple[Any, bool]:
    """One top-level field: every value in it, then, for a structured
    field, its JSON text, which catches a secret that spans several
    values (the type field of a cloud service-account file). A field
    with a secret left in its text becomes its redacted text, as before
    0.12.0."""
    value, changed = _clean(value)
    if isinstance(value, (dict, list, tuple)):
        text = _json_text(value)
        if text is not None:
            redacted, ids = redact_text(text)
            if ids:
                return redacted, True
    return value, changed


def redact_payload(event_type: Any, payload: Any) -> Any:
    """The payload with every secret removed from every value, for every
    report kind. event_type is kept for callers; every kind is scanned
    the same way. The payload is copied, never changed in place; a
    payload with nothing to remove is returned as it is."""
    del event_type
    if not isinstance(payload, dict):
        cleaned, changed = _clean_field(payload)
        return cleaned if changed else payload
    out: Dict[Any, Any] = {}
    changed = False
    for k, v in payload.items():
        nk = k
        if isinstance(k, str):
            nk, key_ids = redact_text(k)
            changed = changed or bool(key_ids)
        nv, c = _clean_field(v)
        changed = changed or c
        out[nk] = nv
    return out if changed else payload


def truncate_clean(text: str, max_len: int) -> str:
    """text cut to max_len characters with a "..." marker, secrets
    removed first: cutting first could leave part of a secret too short
    for its rule to match, and so stored."""
    if len(text) <= max_len:
        return text
    text, _ = redact_text(text)
    if len(text) <= max_len:
        return text
    return text[: max_len - 3] + "..."


def cut_clean(text: str, max_len: int) -> str:
    """text cut to its first max_len characters, secrets removed first,
    for the same reason as truncate_clean."""
    if len(text) <= max_len:
        return text
    text, _ = redact_text(text)
    return text[:max_len]
