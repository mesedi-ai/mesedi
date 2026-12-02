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
    ('anthropic_api_key', '\\bsk-ant-(?:api03-)?[A-Za-z0-9_-]{20,}\\b', 'critical'),
    ('aws_access_key', '\\bAKIA[0-9A-Z]{16}\\b', 'critical'),
    ('aws_temporary_token', '\\bASIA[0-9A-Z]{16}\\b', 'critical'),
    ('credit_card_pan', '\\b(?:4\\d{3}|5[1-5]\\d{2}|3[47]\\d{2}|6011)[ -]?\\d{4}[ -]?\\d{4}[ -]?\\d{4}\\b', 'high'),
    ('gcp_service_account_json', '"type"\\s*:\\s*"service_account"', 'critical'),
    ('gemini_api_key', '\\bAIza[A-Za-z0-9_-]{35}\\b', 'critical'),
    ('github_personal_token', '\\b(?:ghp_[A-Za-z0-9]{36}|github_pat_[A-Za-z0-9_]{82})\\b', 'critical'),
    ('github_oauth_token', '\\b(?:gho|ghu|ghs|ghr)_[A-Za-z0-9]{36}\\b', 'critical'),
    ('jwt', '\\beyJ[A-Za-z0-9_-]{8,}\\.[A-Za-z0-9_-]{8,}\\.[A-Za-z0-9_-]{8,}\\b', 'critical'),
    ('openai_api_key', '\\bsk-(?:proj-)?[A-Za-z0-9_-]{20,}\\b', 'critical'),
    ('private_key_pem', '-----BEGIN (?:RSA |DSA |EC |OPENSSH |PGP |ENCRYPTED )?PRIVATE KEY-----', 'critical'),
    ('slack_token', '\\bxox[baprs]-[A-Za-z0-9-]{10,}\\b', 'critical'),
    ('ssn_us', '\\b\\d{3}-\\d{2}-\\d{4}\\b', 'high'),
    ('stripe_live_publishable_key', '\\bpk_live_[0-9a-zA-Z]{24,}\\b', 'critical'),
    ('stripe_live_restricted_key', '\\brk_live_[0-9a-zA-Z]{24,}\\b', 'critical'),
    ('stripe_live_secret_key', '\\bsk_live_[0-9a-zA-Z]{24,}\\b', 'critical'),
)

# re.ASCII: Go's regexp, which the backend uses, treats \b, \d and \s
# as ASCII; Python's default would also match non-ASCII digits and
# letters and disagree with the backend.
_COMPILED = tuple((rule_id, re.compile(pattern, re.ASCII)) for rule_id, pattern, _ in RULES)


def redact_text(text: str) -> Tuple[str, List[str]]:
    """Replace each secret in text with [REDACTED:<rule id>]. Returns the
    new text and the rule ids, in order. Overlapping matches keep the
    longer; an exact tie keeps the rule listed first."""
    hits = []
    for rule_id, rx in _COMPILED:
        for m in rx.finditer(text):
            hits.append((m.start(), m.end(), rule_id))
    if not hits:
        return text, []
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
    out, cursor = [], 0
    for start, end, rule_id in merged:
        out.append(text[cursor:start])
        out.append("[REDACTED:" + rule_id + "]")
        cursor = end
    out.append(text[cursor:])
    return "".join(out), [h[2] for h in merged]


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
