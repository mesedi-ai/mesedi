"""Secret redaction before a report is fingerprinted and signed.

From version 0.11.0 the SDK removes secrets from a report before it is
chained, so the secret never leaves this process and the report's
fingerprint (and signature) covers exactly what Mesedi stores. Until
then the backend removed them on arrival, after the fingerprint was
taken, so a redacted report's content no longer matched its fingerprint
and the evidence checker could not tell redaction from a forgery (the
outside review's round 4, finding N2).

The rules, the fields scanned and the results are the backend's own:
spec/dlp_redaction_test_vectors.json holds all three, and the backend, this
SDK and the TypeScript SDK each fail their tests if they differ from
it. The backend still scans every report as a second pass (with the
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

# The fields scanned for each event type.
FIELDS: Dict[str, Tuple[str, ...]] = {
    'llm_call': ('system_prompt', 'user_message', 'response_text', 'exception_message'),
    'tool_call': ('arguments', 'return_value', 'error', 'exception_message'),
    'mcp_call': ('arguments', 'return_value', 'error'),
    'validator_result': ('reason', 'message'),
    'exception': ('message',),
}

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


def redact_payload(event_type: Any, payload: Any) -> Any:
    """The payload with secrets removed from the scanned fields of its
    event type. A string field is scanned as it is; any other value as
    its JSON text, replaced by the redacted text only when something was
    found, as the backend does. The payload is copied, never changed in
    place; a payload with nothing to remove is returned as it is."""
    fields = FIELDS.get(str(event_type))
    if not fields or not isinstance(payload, dict):
        return payload
    changed: Dict[str, Any] = {}
    for key in fields:
        if key not in payload:
            continue
        value = payload[key]
        if isinstance(value, str):
            text = value
        else:
            try:
                text = json.dumps(value, separators=(",", ":"), ensure_ascii=False, sort_keys=True)
            except (TypeError, ValueError):
                continue
        redacted, rule_ids = redact_text(text)
        if rule_ids:
            changed[key] = redacted
    if not changed:
        return payload
    out = dict(payload)
    out.update(changed)
    return out
