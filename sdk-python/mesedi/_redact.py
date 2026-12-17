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
spec/dlp_redaction_test_vectors.json holds the rules and lists the files
of results, and the backend, this SDK and the TypeScript SDK each fail
their tests if they differ from them.
The backend still scans every report as a second pass (with the
project's custom patterns too), and it raises the same data_leakage
alert for each [REDACTED:rule] mark this module leaves.
"""

from __future__ import annotations

import json
import re
from bisect import bisect_left
from typing import Any, Dict, List, Optional, Tuple

# (rule id, pattern, severity, guard, keep-if, skip in number, need), in
# the order the backend lists them. On an exact tie (an Anthropic key,
# which the OpenAI rule also matches) the rule listed first names the
# match.
RULES: Tuple[Tuple[str, str, str, bool, str, bool, str], ...] = (
    ('anthropic_api_key', 'sk-ant-(?:api03-|admin01-)?[A-Za-z0-9_-]{20,}', 'critical', True, '^sk-ant-(?:api03|admin01)-', False, ''),
    ('aws_access_key', 'AKIA[0-9A-Z]{16}', 'critical', False, '', False, ''),
    ('aws_temporary_token', 'ASIA[0-9A-Z]{16}', 'critical', False, '', False, ''),
    ('credit_card_pan', '(?:(?:4\\d{3}|5[1-5]\\d{2}|2(?:22[1-9]|2[3-9]\\d|[3-6]\\d{2}|7[01]\\d|720)|3[47]\\d{2}|6011|65\\d{2})[ \xa0-]?\\d{4}[ \xa0-]?\\d{4}[ \xa0-]?\\d{4}|3[47]\\d{2}[ \xa0-]?\\d{6}[ \xa0-]?\\d{5})', 'high', True, '', True, ''),
    ('gcp_service_account_json', '"type"[\\t\\n\\f\\r ]*:[\\t\\n\\f\\r ]*"service_account"', 'critical', False, '', False, ''),
    ('gemini_api_key', 'AIza[A-Za-z0-9_-]{35}', 'critical', False, '', False, ''),
    ('github_personal_token', '(?:ghp_[A-Za-z0-9]{36}|github_pat_[A-Za-z0-9_]{82})', 'critical', False, '', False, ''),
    ('github_oauth_token', '(?:gho|ghu|ghs|ghr)_[A-Za-z0-9]{36}', 'critical', True, '_(?:[A-Za-z]+[0-9]|[0-9]+[A-Za-z])', False, ''),
    ('huggingface_token', '(?:hf_|api_org_)[A-Za-z0-9]{30,}', 'critical', True, '', False, ''),
    ('jwt', 'eyJ[A-Za-z0-9_-]{8,}(?:\\.[A-Za-z0-9_-]{8,}){2,}', 'critical', False, '', False, ''),
    ('openai_api_key', 'sk-(?:proj-)?[A-Za-z0-9_-]{20,}', 'critical', True, '', False, '[0-9]'),
    ('private_key_pem', "(?:-{4,5}[ +]?BEGIN[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5}[^-]*(?:-(?:(?:[ +]?(?:B(?:E(?:GI?)?)?)?)-)*(?:[^ +B-]|[ +](?:[^B-]|B(?:[^E-]|E(?:[^G-]|G(?:[^I-]|I[^N-]))))|B(?:[^E-]|E(?:[^G-]|G(?:[^I-]|I[^N-]))))[^-]*)*(?:-(?:(?:[ +]?(?:B(?:E(?:GI?)?)?)?)-)*(?:[ +]?(?:B(?:E(?:GI?)?)?)?))?-{4,5}[ +]?END[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5}|-{4,5}[ +]?BEGIN[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5}(?:[A-Za-z0-9+/]+={0,2})?(?:(?:(?:(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)|\\\\*[\"']\\\\*[\"'](?:\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)?)(?:(?:[A-Za-z0-9+/]{20,}={0,2}|(?:[A-Za-z0-9+/]{2})*(?:==|[A-Za-z0-9+/]=))|(?:[Pp][Rr][Oo][Cc]-[Tt][Yy][Pp][Ee]|[Dd][Ee][Kk]-[Ii][Nn][Ff][Oo]|[Cc][Oo][Mm][Mm][Ee][Nn][Tt]|[Vv][Ee][Rr][Ss][Ii][Oo][Nn]|[Cc][Hh][Aa][Rr][Ss][Ee][Tt]|[Hh][Aa][Ss][Hh]|[Mm][Ee][Ss][Ss][Aa][Gg][Ee][Ii][Dd]|[Ss][Uu][Bb][Jj][Ee][Cc][Tt]|[Xx]-[A-Za-z0-9-]+):(?:-{4,5}[ +]?BEGIN[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5}[^-]*(?:-(?:(?:[ +]?(?:B(?:E(?:GI?)?)?)?)-)*(?:[^ +B-]|[ +](?:[^B-]|B(?:[^E-]|E(?:[^G-]|G(?:[^I-]|I[^N-]))))|B(?:[^E-]|E(?:[^G-]|G(?:[^I-]|I[^N-]))))[^-]*)*(?:-(?:(?:[ +]?(?:B(?:E(?:GI?)?)?)?)-)*(?:[ +]?(?:B(?:E(?:GI?)?)?)?))?-{4,5}[ +]?END[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5}|[^\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|<+(?:/(?:/|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|<*\\\\+(?:[^\\\\<rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|<+(?:/(?:/|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])))*(?:\\\\+(?:\\r\\n|[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)(?:-{0,3}(?:[^\\\\<\\r\\n\u2028\u2029\u0085\\v\\f-]|<+(?:/(?:/|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|<*\\\\+(?:[^\\\\<rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|<+(?:/(?:/|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])))(?:-{4,5}[ +]?BEGIN[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5}[^-]*(?:-(?:(?:[ +]?(?:B(?:E(?:GI?)?)?)?)-)*(?:[^ +B-]|[ +](?:[^B-]|B(?:[^E-]|E(?:[^G-]|G(?:[^I-]|I[^N-]))))|B(?:[^E-]|E(?:[^G-]|G(?:[^I-]|I[^N-]))))[^-]*)*(?:-(?:(?:[ +]?(?:B(?:E(?:GI?)?)?)?)-)*(?:[ +]?(?:B(?:E(?:GI?)?)?)?))?-{4,5}[ +]?END[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5}|[^\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|<+(?:/(?:/|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|<*\\\\+(?:[^\\\\<rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|<+(?:/(?:/|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])))*)?)?))*(?:(?:(?:(?:(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)|\\\\*[\"']\\\\*[\"'](?:\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)?)(?:[A-Za-z0-9+/]{1,19}={0,2}(?:(?:(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)|\\\\*[\"']\\\\*[\"'](?:\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)?))?(?:=[A-Za-z0-9+/]{4}(?:(?:(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)|\\\\*[\"']\\\\*[\"'](?:\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)?))?)?-{4,5}[ +]?END[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5})?|Private-Lines:[\\t ]*[0-9]+(?:(?:(?:(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)|\\\\*[\"']\\\\*[\"'](?:\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)?)[A-Za-z0-9+/]*[0-9+/][A-Za-z0-9+/]*={0,2})+)", 'critical', False, '', False, ''),
    ('slack_token', 'xox[baprs]-[A-Za-z0-9-]{10,}', 'critical', False, '', False, ''),
    ('ssn_us', '\\d{3}-\\d{2}-\\d{4}', 'high', True, '', False, ''),
    ('stripe_live_publishable_key', 'pk_live_[0-9a-zA-Z]{24,}', 'critical', False, '', False, ''),
    ('stripe_live_restricted_key', 'rk_live_[0-9a-zA-Z]{24,}', 'critical', False, '', False, ''),
    ('stripe_live_secret_key', 'sk_live_[0-9a-zA-Z]{24,}', 'critical', False, '', False, ''),
)

# re.ASCII: Go's regexp, which the backend uses, treats \b, \d and \s
# as ASCII; Python's default would also match non-ASCII digits and
# letters and disagree with the backend.
_COMPILED = tuple((rule_id, re.compile(pattern, re.ASCII)) for rule_id, pattern, _sev, _g, _k, _s, _n in RULES)
# Per rule: (guard, keep-if pattern or None, skip in number, need pattern
# or None); see _touches_word and _in_number_or_id.
_GUARD = {
    rule_id: (guard, re.compile(keep, re.ASCII) if keep else None, skip, re.compile(need, re.ASCII) if need else None)
    for rule_id, _p, _sev, guard, keep, skip, need in RULES
}
_UUID = re.compile(r"[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}", re.ASCII)


def _top_level_bar(head: str) -> bool:
    depth, in_class, i = 0, False, 0
    while i < len(head):
        c = head[i]
        if c == "\\":
            i += 1
        elif in_class:
            in_class = c != "]"
        elif c == "[":
            in_class = True
        elif c == "(":
            depth += 1
        elif c == ")":
            depth -= 1
        elif c == "|" and depth == 0:
            return True
        i += 1
    return False


_TAIL_SHAPE = re.compile(r"^(.*)(\[[^\[\]\\]+\])\{([1-9][0-9]*),\}$", re.S)
_LEAD_SHAPE = re.compile(r"^([A-Za-z0-9_-]+)(\[[^\[\]\\]+\])\{[1-9][0-9]*,\}", re.S)


def _tail_run(pattern: str) -> Optional[Tuple[Any, Any]]:
    """(head, class) for a pattern ending in a run of one character class,
    as the backend's tailRun (internal/dlp/scanner.go), which says why a
    match of head extended to the end of its class run is a match of the
    whole pattern. None for a pattern with flags or a top-level "|"."""
    m = _TAIL_SHAPE.match(pattern)
    if not m or pattern.count("(?") != pattern.count("(?:") or _top_level_bar(m.group(1)):
        return None
    return (
        re.compile(m.group(1) + m.group(2) + "{" + m.group(3) + "}", re.ASCII),
        re.compile(m.group(2) + "+", re.ASCII),
    )


def _lead_run(pattern: str) -> Optional[Tuple[str, Any]]:
    """(text, class) for a pattern that opens with fixed text made of its
    first run's class, such as the JWT rule's "eyJ[A-Za-z0-9_-]{8,}...".
    When no match starts at one opening, none starts at a later opening
    in the same class run: the earlier start reads the same run to the
    same place. Python's search would try each opening and read the run
    each time, so 64 KB of "eyJ" took two seconds; the scan tries the
    first opening in each run only. The backend's search does not read a
    run twice and needs no such step."""
    m = _LEAD_SHAPE.match(pattern)
    if not m or pattern.count("(?") != pattern.count("(?:") or _top_level_bar(pattern):
        return None
    cls = re.compile(m.group(2), re.ASCII)
    if not all(cls.fullmatch(c) for c in m.group(1)):
        return None
    return m.group(1), re.compile(m.group(2) + "+", re.ASCII)


# A rule that can skip a match takes the run search; a Need is one
# character class, so a span refused for lacking it holds none in any
# part of it (the backend's needClass).
_TAIL = {rule_id: _tail_run(p) for rule_id, p, _sev, g, _k, sk, n in RULES if g or sk or n}
_LEAD = {rule_id: _lead_run(p) for rule_id, p, _sev, _g, _k, _s, _n in RULES}
# A keep-if that opens with "^" is matched at the span's start in place;
# none reads past the span's ends (no lookbehind, no \b).
_KEEP_AT = {rule_id: re.compile(k[1:], re.ASCII) for rule_id, _p, _sev, _g, k, _s, _n in RULES if k.startswith("^")}
for _rule in RULES:
    if _rule[6] and not re.fullmatch(r"\[[^\[\]]+\]", _rule[6]):
        raise ValueError("need must be one character class: " + _rule[0])
    if "(?<" in _rule[4] or "\\b" in _rule[4]:
        raise ValueError("keep-if must not read past the span: " + _rule[0])


def _ascii_alnum(ch: str) -> bool:
    return ("0" <= ch <= "9") or ("A" <= ch <= "Z") or ("a" <= ch <= "z")


def _free(covered: Optional[List[bool]], j: int) -> bool:
    """Whether character j is ordinary text: not inside a secret an earlier
    round found."""
    return covered is None or not covered[j]


def _joined(gaps: Optional[List[bool]], j: int) -> bool:
    """Whether characters j - 1 and j were next to each other in the text
    as sent: no invisible character was dropped between them."""
    return gaps is None or not gaps[j]


def _no_gap_within(gaps: Optional[List[bool]], a: int, b: int) -> bool:
    return gaps is None or not any(gaps[a + 1 : b])


def _touches_word(
    text: str, start: int, end: int, covered: Optional[List[bool]] = None, gaps: Optional[List[bool]] = None
) -> bool:
    """A guarded rule skips a match with an ASCII letter or digit just
    before or just after it (outside review round 7, N28 and N29), unless
    that character is inside another secret or an invisible character was
    dropped between them, as the backend does (internal/dlp/scanner.go
    touchesWord)."""
    return _touches_left(text, start, covered, gaps) or _touches_right(text, end, covered, gaps)


def _touches_left(text: str, start: int, covered: Optional[List[bool]], gaps: Optional[List[bool]]) -> bool:
    return start > 0 and _joined(gaps, start) and _ascii_alnum(text[start - 1]) and _free(covered, start - 1)


def _touches_right(text: str, end: int, covered: Optional[List[bool]], gaps: Optional[List[bool]]) -> bool:
    return end < len(text) and _joined(gaps, end) and _ascii_alnum(text[end]) and _free(covered, end)


def _is_digit(ch: str) -> bool:
    return "0" <= ch <= "9"


def _is_letter(ch: str) -> bool:
    return ("A" <= ch <= "Z") or ("a" <= ch <= "z")


def _decimal_before(text: str, start: int, covered: Optional[List[bool]], gaps: Optional[List[bool]]) -> bool:
    if (
        start < 2
        or text[start - 1] != "."
        or not _joined(gaps, start)
        or not _joined(gaps, start - 1)
        or not _is_digit(text[start - 2])
        or not _free(covered, start - 2)
    ):
        return False
    i = start - 2  # the first digit before the point
    while i > 0 and _joined(gaps, i) and _is_digit(text[i - 1]) and _free(covered, i - 1):
        i -= 1
    if i == 0 or not _joined(gaps, i):
        return True
    if _is_letter(text[i - 1]):
        return False
    return not (text[i - 1] == "." and i > 1 and _joined(gaps, i - 1) and _is_digit(text[i - 2]))


def _decimal_after(text: str, end: int, covered: Optional[List[bool]], gaps: Optional[List[bool]]) -> bool:
    if (
        end + 1 >= len(text)
        or text[end] != "."
        or not _joined(gaps, end)
        or not _joined(gaps, end + 1)
        or not _is_digit(text[end + 1])
        or not _free(covered, end + 1)
    ):
        return False
    j = end + 2
    while j < len(text) and _joined(gaps, j) and _is_digit(text[j]) and _free(covered, j):
        j += 1
    if j >= len(text) or not _joined(gaps, j):
        return True
    c = text[j]
    if c in "eE":
        k = j + 1
        if k < len(text) and _joined(gaps, k) and text[k] in "+-":
            k += 1
        return k < len(text) and _joined(gaps, k) and _is_digit(text[k])
    if _is_letter(c):
        return False
    if c == "." and j + 1 < len(text) and _joined(gaps, j + 1) and _is_digit(text[j + 1]):
        return False
    return True


def _in_number_or_id(
    text: str, start: int, end: int, covered: Optional[List[bool]] = None, gaps: Optional[List[bool]] = None
) -> bool:
    """A card-shaped match of digits only that is part of a decimal number,
    or a match inside a UUID-shaped id touching no other letter or digit,
    is skipped, as the backend does (internal/dlp/scanner.go inNumberOrID,
    which says what counts as a decimal). A comma is not read as a
    decimal point."""
    match = text[start:end]
    before = _decimal_before(text, start, covered, gaps)
    after = _decimal_after(text, end, covered, gaps)
    # A spaced or dashed match needs a decimal on both sides, as one running
    # from one decimal number into the next has.
    if (match and all(_is_digit(c) for c in match) and (before or after)) or (before and after):
        return True
    for a in range(max(end - 36, 0), start + 1):
        b = a + 36
        if (
            b <= len(text)
            and _UUID.fullmatch(text, a, b)
            and _no_gap_within(gaps, a, b)
            and not _touches_word(text, a, b, None, gaps)
        ):
            return True
    return False


def _runs(cache: Dict[Any, Tuple[List[int], List[int]]], cls: Any, text: str) -> Tuple[List[int], List[int]]:
    """Starts and ends of the class runs in text, found once per scan."""
    got = cache.get(cls)
    if got is None:
        starts, ends = [], []
        for m in cls.finditer(text):
            starts.append(m.start())
            ends.append(m.end())
        got = cache[cls] = (starts, ends)
    return got


def _run_end(runs: Tuple[List[int], List[int]], q: int) -> int:
    """The end of the class run holding character q - 1, or q."""
    starts, ends = runs
    k = bisect_left(ends, q)
    if k == len(ends) or starts[k] > q - 1:
        return q
    return ends[k]


def _search(rule_id: str, rx: Any, text: str, pos: int, cache: Dict[Any, Any]) -> Optional[Tuple[int, int]]:
    """The leftmost match of the rule at or after pos, as (start, end)."""
    tail = _TAIL.get(rule_id)
    if tail is not None:
        m = tail[0].search(text, pos)
        if m is None:
            return None
        return m.start(), _run_end(_runs(cache, tail[1], text), m.end())
    lead = _LEAD.get(rule_id)
    if lead is None:
        m = rx.search(text, pos)
        return None if m is None else (m.start(), m.end())
    opening, cls = lead
    while True:
        p = text.find(opening, pos)
        if p < 0:
            return None
        m = rx.match(text, p)
        if m is not None:
            return m.start(), m.end()
        pos = _run_end(_runs(cache, cls, text), p + 1)


def _keeps(rule_id: str, keep: Any, text: str, start: int, end: int) -> bool:
    """keep found in text[start:end], read in place: a copy of each span
    would cost the length of the run again for every start in it."""
    at = _KEEP_AT.get(rule_id)
    if at is not None:
        return at.match(text, start, end) is not None
    return keep.search(text, start, end) is not None


# How many characters before the end of a match the same rule searches
# again: a rule's run of key characters can take the first letters of a key
# of the same rule glued after it, as the backend says
# (internal/dlp/scanner.go sameRuleOverlap).
_SAME_RULE_OVERLAP = 16


def _whole_key(rule_id: str, rx: Any, text: str, start: int, end: int) -> bool:
    """Whether text[start:end] on its own is a match of the rule, Need
    included."""
    need = _GUARD[rule_id][3]
    return rx.fullmatch(text, start, end) is not None and (not need or need.search(text, start, end) is not None)


def _scan_once(
    text: str, covered: Optional[List[bool]], cache: Dict[Any, Any], gaps: Optional[List[bool]] = None
) -> Tuple[List[List[Any]], List[Tuple[int, int, str, bool, bool]]]:
    """One run of every rule, and the matches a guard held back as
    (start, end, rule id, blocked left, blocked right), for _release."""
    hits: List[List[Any]] = []
    held: List[Tuple[int, int, str, bool, bool]] = []
    for rule_id, rx in _COMPILED:
        guard, keep, skip, need = _GUARD[rule_id]
        # A skipped match is searched again one character later, not
        # after its end: "task-sk-proj-..." first matches from the "sk"
        # inside "task", and the real key starts inside that match, as
        # the backend does.
        pos = 0
        fail_start, fail_end = -1, -1
        last = -1  # this rule's latest hit, an index into hits
        while pos <= len(text):
            found = _search(rule_id, rx, text, pos, cache)
            if found is None:
                break
            start, end = found
            # A match starting inside or right after this rule's last match
            # touches that key, not a word, in this round already.
            after_key = last >= 0 and hits[last][0] < start <= hits[last][1]
            left = guard and not after_key and _touches_left(text, start, covered, gaps)
            right = guard and _touches_right(text, end, covered, gaps)
            guarded = (left or right) and not (keep and _keeps(rule_id, keep, text, start, end))
            # A span inside one already refused for lacking the Need
            # character lacks it too, so it is not read again.
            needless = bool(need) and not guarded and (
                (end == fail_end and start > fail_start) or need.search(text, start, end) is None
            )
            if needless and end != fail_end:
                fail_start, fail_end = start, end
            inside = last >= 0 and start < hits[last][1] and end <= hits[last][1]
            if guarded and not inside:
                held.append((start, end, rule_id, bool(left), bool(right)))
            if guarded or (skip and _in_number_or_id(text, start, end, covered, gaps)) or needless or inside:
                pos = start + 1
                continue
            pos = max(start + 1, end - _SAME_RULE_OVERLAP)
            if last >= 0 and start < hits[last][1]:
                # A key of this rule starts inside the last one and runs
                # past it: the last keeps its own mark if what comes before
                # this one is a whole key; otherwise the two are one secret.
                prev = hits[last]
                if not _whole_key(rule_id, rx, text, prev[0], start):
                    prev[1] = end
                    continue
                prev[1] = start
            hits.append([start, end, rule_id])
            last = len(hits) - 1
    return hits, held


def _release(
    text: str,
    held: List[Tuple[int, int, str, bool, bool]],
    covered: Optional[List[bool]],
    gaps: Optional[List[bool]],
) -> List[Tuple[int, int, str, bool, bool]]:
    """The held matches that touch only other held matches of a different
    rule: two secrets glued together, each skipped for touching the other.
    A side touching a held match counts only while that match is released
    too, a match must pass its rule's other checks, and two matches of one
    rule glued together are not released, as the backend does
    (internal/dlp/scanner.go release)."""
    if len(held) < 2:
        return []
    ends: Dict[int, set] = {}
    starts: Dict[int, set] = {}
    for start, end, rule_id, left, right in held:
        if right:
            ends.setdefault(end, set()).add(rule_id)
        if left:
            starts.setdefault(start, set()).add(rule_id)

    def other(at: Dict[int, set], pos: int, rule_id: str) -> bool:
        return any(r != rule_id for r in at.get(pos, ()))

    cand = []
    for h in held:
        start, end, rule_id, left, right = h
        _g, _k, skip, need = _GUARD[rule_id]
        if (
            (not left or other(ends, start, rule_id))
            and (not right or other(starts, end, rule_id))
            and (not need or need.search(text, start, end) is not None)
            and not (skip and _in_number_or_id(text, start, end, covered, gaps))
        ):
            cand.append(h)
    if len(cand) < 2:
        return []
    ending: Dict[int, List[int]] = {}
    starting: Dict[int, List[int]] = {}
    for k, (start, end, _r, left, right) in enumerate(cand):
        if right:
            ending.setdefault(end, []).append(k)
        if left:
            starting.setdefault(start, []).append(k)
    ok = [True] * len(cand)

    def excused(rule_id: str, side: List[int]) -> bool:
        return any(ok[k] and cand[k][2] != rule_id for k in side)

    # A match that falls is followed only to the matches it excused, so a
    # long glued chain settles in time that grows with its length.
    queue = list(range(len(cand)))
    while queue:
        k = queue.pop()
        start, end, rule_id, left, right = cand[k]
        if ok[k] and (
            (left and not excused(rule_id, ending.get(start, [])))
            or (right and not excused(rule_id, starting.get(end, [])))
        ):
            ok[k] = False
            if right:
                queue.extend(starting.get(end, []))
            if left:
                queue.extend(ending.get(start, []))
    return [h for k, h in enumerate(cand) if ok[k]]


def _merge(hits: List[List[Any]]) -> List[List[Any]]:
    """Hits sorted by start, longer first, with overlapping ones merged
    into the longer; an exact tie keeps the one listed first."""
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


def _scan(text: str, gaps: Optional[List[bool]] = None) -> List[List[Any]]:
    """Merged matches in text as [start, end, rule id]. Overlapping
    matches keep the longer; an exact tie keeps the rule listed first."""
    # Characters inside another secret are not ordinary text for a guard
    # or a decimal skip, so the rules run again with what the last round
    # found marked as covered, until no new character is found, as the
    # backend does (internal/dlp/scanner.go Scan).
    covered: Optional[List[bool]] = None
    hits: List[List[Any]] = []
    cache: Dict[Any, Any] = {}
    for _round in range(8):
        hits, held = _scan_once(text, covered, cache, gaps)
        nxt = [False] * len(text)
        for start, end, _r in hits:
            for j in range(start, end):
                nxt[j] = True
        # Two guarded secrets of different rules glued together each touch
        # the other; released, the next round reads them as covered.
        for start, end, _r, _l, _rt in _release(text, held, covered, gaps):
            for j in range(start, end):
                nxt[j] = True
        if nxt == (covered if covered is not None else [False] * len(text)):
            break
        covered = nxt
    return _merge(hits)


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
# The same fixed list as the backend's dlp.Ignorable (both scans use it).
_IGNORABLE_RANGES = (
    (0x00AD, 0x00AD), (0x034F, 0x034F), (0x061C, 0x061C), (0x115F, 0x1160),
    (0x17B4, 0x17B5), (0x180B, 0x180F), (0x200B, 0x200F), (0x202A, 0x202E),
    (0x2060, 0x206F), (0x3164, 0x3164), (0xFE00, 0xFE0F), (0xFEFF, 0xFEFF),
    (0xFFA0, 0xFFA0), (0xFFF0, 0xFFF8), (0x1BCA0, 0x1BCA3), (0x1D173, 0x1D17A), (0xE0000, 0xE0FFF),
)
_NAMED_REFS = {
    "amp": "&", "lt": "<", "gt": ">", "quot": '"', "apos": "'",
    "lowbar": "_", "UnderBar": "_", "period": ".", "colon": ":",
    "equals": "=", "sol": "/", "num": "#", "percnt": "%", "plus": "+",
    "shy": "\u00ad", "zwnj": "\u200c", "zwj": "\u200d", "lrm": "\u200e", "rlm": "\u200f",
    "nbsp": "\u00a0", "hyphen": "\u2010",
}
_HEX = "0123456789abcdefABCDEF"


# The same ranges as a set: a range search for every character of a long
# text was most of the time redact_text took.
_IGNORABLE_SET = frozenset(cp for lo, hi in _IGNORABLE_RANGES for cp in range(lo, hi + 1))


def _ignorable(ch: str) -> bool:
    return ord(ch) in _IGNORABLE_SET


# The blocks of combining marks, which the secret scan drops as it drops
# invisible characters, as the backend's combiningMark.
_COMBINING_RANGES = ((0x0300, 0x036F), (0x1AB0, 0x1AFF), (0x1DC0, 0x1DFF), (0x20D0, 0x20FF), (0xFE20, 0xFE2F))


_COMBINING_SET = frozenset(cp for lo, hi in _COMBINING_RANGES for cp in range(lo, hi + 1))


def _combining_mark(ch: str) -> bool:
    return ord(ch) in _COMBINING_SET


# The names on _NAMED_REFS that HTML also reads with no closing ";"
# ("&nbspx" is a no-break space and "x"), as the backend's legacyRefs.
_LEGACY_REFS = ("amp", "lt", "gt", "quot", "nbsp", "shy")


def _char_ref(text: str, i: int) -> Tuple[Any, int]:
    """The character a reference at text[i] stands for, and its length;
    (None, 0) when there is none. "&#N" or "&#xH" is any number of leading
    zeros, then at most 7 decimal or 6 hex digits for a valid code point,
    with the ";" after it read when there is one ("&#95A" is "_" then
    "A"); "&name;" is a name on _NAMED_REFS, and one of _LEGACY_REFS is
    read with no ";" too, as the backend does (internal/dlp/decode.go
    charRef)."""
    if text[i + 1:i + 2] == "#":
        j, allowed, limit, base = i + 2, "0123456789", 7, 10
        if text[j:j + 1] in ("x", "X"):
            j, allowed, limit, base = i + 3, _HEX, 6, 16
        k = j
        while k < len(text) and text[k] == "0":
            k += 1
        sig = k
        while k < len(text) and text[k] in allowed:
            k += 1
        if k == j or k - sig > limit:
            return None, 0
        cp = int(text[sig:k], base) if k > sig else 0
        if not _valid_cp(cp):
            return None, 0
        if text[k:k + 1] == ";":
            k += 1
        return chr(cp), k - i
    k = i + 1
    while k < len(text) and k - i <= 10 and ("a" <= text[k] <= "z" or "A" <= text[k] <= "Z"):
        k += 1
    if text[k:k + 1] == ";" and text[i + 1:k] in _NAMED_REFS:
        return _NAMED_REFS[text[i + 1:k]], k + 1 - i
    for name in _LEGACY_REFS:
        if text.startswith(name, i + 1):
            return _NAMED_REFS[name], 1 + len(name)
    return None, 0


def _valid_cp(cp: int) -> bool:
    return 0 < cp <= 0x10FFFF and not 0xD800 <= cp <= 0xDFFF


def _hex_value(text: str, at: int, n: int) -> Any:
    digits = text[at:at + n]
    if len(digits) != n or any(c not in _HEX for c in digits):
        return None
    return int(digits, 16)


# "\n", "\t", "\r", "\b" and "\f" read as the control characters they
# stand for: a typed "\n" before a key is a line break in double-encoded
# JSON, not the letter n touching the key (the backend's controlEscapes).
_CONTROL_ESCAPES = {"n": "\n", "t": "\t", "r": "\r", "b": "\b", "f": "\f", "v": "\v"}


def _backslash_escape(text: str, i: int) -> Tuple[Any, int]:
    """A backslash before "_", "-" or "/"; \\n, \\t, \\r, \\b, \\f or \\v;
    \\xHH; \\uHHHH, a surrogate pair of them, or \\u{H...}; \\UHHHHHHHH;
    or a three-digit octal escape, as the backend reads them
    (internal/dlp/decode.go backslashEscape)."""
    c = text[i + 1:i + 2]
    if c in ("_", "-", "/"):
        return c, 2
    if c and c in _CONTROL_ESCAPES:
        return _CONTROL_ESCAPES[c], 2
    if c in ("x", "U"):
        n = 2 if c == "x" else 8
        cp = _hex_value(text, i + 2, n)
        return (chr(cp), 2 + n) if cp is not None and _valid_cp(cp) else (None, 0)
    if c == "u" and text[i + 2:i + 3] == "{":
        end = text.find("}", i, i + 10)
        if end < i + 4:
            return None, 0
        cp = _hex_value(text, i + 3, end - i - 3)
        return (chr(cp), end + 1 - i) if cp is not None and _valid_cp(cp) else (None, 0)
    if c == "u":
        hi = _hex_value(text, i + 2, 4)
        if hi is None:
            return None, 0
        if 0xD800 <= hi <= 0xDBFF and text[i + 6:i + 8] == "\\u":
            lo = _hex_value(text, i + 8, 4)
            if lo is not None and 0xDC00 <= lo <= 0xDFFF:
                return chr(0x10000 + ((hi - 0xD800) << 10) + (lo - 0xDC00)), 12
        return (chr(hi), 6) if _valid_cp(hi) else (None, 0)
    if c in ("0", "1", "2", "3"):
        rest = text[i + 2:i + 4]
        if len(rest) == 2 and all(d in "01234567" for d in rest):
            cp = int(c + rest, 8)
            return (chr(cp), 4) if _valid_cp(cp) else (None, 0)
    return None, 0


def _percent_code(text: str, i: int) -> Tuple[Any, int]:
    """%HH for a plain character, or the %HH codes of one character in
    UTF-8 ("%E2%80%8B", a zero-width space), as the backend reads them
    (internal/dlp/decode.go percentCode)."""
    v = _hex_value(text, i + 1, 2)
    if v is None:
        return None, 0
    if v <= 0x7F:
        return chr(v), 3
    need = 1 if 0xC2 <= v <= 0xDF else 2 if 0xE0 <= v <= 0xEF else 3 if 0xF0 <= v <= 0xF4 else 0
    if not need:
        return None, 0
    data = bytearray([v])
    for k in range(1, need + 1):
        if text[i + 3 * k:i + 3 * k + 1] != "%":
            return None, 0
        b = _hex_value(text, i + 3 * k + 1, 2)
        if b is None:
            return None, 0
        data.append(b)
    try:
        ch = data.decode("utf-8")
    except UnicodeDecodeError:
        return None, 0
    return (ch, 3 * (need + 1)) if len(ch) == 1 and _valid_cp(ord(ch)) else (None, 0)


def _is_tag_letter(ch: str) -> bool:
    """A tag character that mirrors a printable ASCII character; the
    language tag and the cancel tag are not, as the backend's isTagLetter."""
    return 0xE0020 <= ord(ch) <= 0xE007E


def _decode(text: str) -> Tuple[str, List[int], List[bool]]:
    cur, pos, gaps, _saw = _decode_with(text, False)
    return cur, pos, gaps


def _decode_with(
    text: str, reveal: bool, first: Optional[Tuple[str, List[int], List[bool]]] = None
) -> Tuple[str, List[int], List[bool], bool]:
    """The invisible characters dropped, then _decode_pass repeated until
    nothing changes, at most three times: the decoded text; for each of its
    characters, the index in text where the character it came from starts,
    plus len(text); and the gaps, each character with an invisible
    character dropped just before it, plus one for the end. The first pass,
    which only drops, is not one of the three, as the backend does
    (internal/dlp/decode.go decodeForSecrets). With reveal, text hidden in
    tag characters is read as the letters it mirrors instead of dropped,
    a tag letter written as a code too; the last value says whether any tag
    letter was met."""
    saw = [False]
    # first, when given, is the first pass already run, with no tag letter
    # in it or with them read as reveal says.
    cur, pos, gaps = first if first is not None else _decode_pass(text, None, False, reveal, saw)
    for _ in range(3):
        nxt, idx, nxt_gaps = _decode_pass(cur, gaps, True, reveal, saw)
        if nxt == cur:
            break
        cur, pos, gaps = nxt, [pos[j] for j in idx], nxt_gaps
    return cur, pos, gaps, saw[0]


def _decode_pass(
    text: str,
    in_gaps: Optional[List[bool]],
    codes: bool,
    reveal: bool = False,
    saw: Optional[List[bool]] = None,
) -> Tuple[str, List[int], List[bool]]:
    """One pass of the decoding (only dropping invisible characters when
    codes is false), with each result character's source index in text,
    plus len(text), and the gaps carried through."""
    out: List[str] = []
    idx: List[int] = []
    gaps: List[bool] = []
    dropped = False
    # Whether the last kept character was a tag letter read as the letter
    # it mirrors: each boundary between hidden and visible text is a gap,
    # as the backend does.
    last_revealed = False

    def emit(ch: str, at: int) -> None:
        nonlocal dropped, last_revealed
        gap = dropped or (in_gaps is not None and in_gaps[at])
        revealed = False
        if _is_tag_letter(ch):
            if saw is not None:
                saw[0] = True
            if reveal:
                ch = chr(ord(ch) - 0xE0000)
                revealed = True
        if _ignorable(ch) or _combining_mark(ch):
            dropped = True
            return
        gap = gap or (bool(out) and revealed != last_revealed)
        dropped, last_revealed = False, revealed
        out.append(ch)
        idx.append(at)
        gaps.append(gap)

    i = 0
    while i < len(text):
        ch = text[i]
        if not codes:
            pass
        elif ch == "&":
            dec, n = _char_ref(text, i)
            if dec is not None:
                emit(dec, i)
                i += n
                continue
        elif ch == "\\":
            dec, n = _backslash_escape(text, i)
            if dec is not None:
                emit(dec, i)
                i += n
                continue
        elif ch == "%":
            dec, n = _percent_code(text, i)
            if dec is not None:
                emit(dec, i)
                i += n
                continue
        emit(ch, i)
        i += 1
    idx.append(len(text))
    gaps.append(dropped or (in_gaps is not None and in_gaps[len(text)]))
    return "".join(out), idx, gaps


def redact_text(text: str) -> Tuple[str, List[str]]:
    """Replace each secret in text with [REDACTED:<rule id>]. Returns the
    new text and the rule ids, in order: the matches in the text as sent,
    then those found only once it is decoded (see _decode). The whole is
    repeated on its own result until nothing more is found, at most
    _REDACT_ROUNDS times, as the backend does (internal/dlp/decode.go
    ScanAndRedactDecoded): a match skipped for touching a letter of a key
    seen only once decoded is found once that key is replaced, so text
    redacted once is not changed by redacting it again."""
    redacted, ids = _redact_once(text)
    rounds = 1
    while ids and rounds < _REDACT_ROUNDS:
        nxt, more = _redact_once(redacted)
        if not more:
            break
        redacted, ids = nxt, ids + more
        rounds += 1
    return redacted, ids


_REDACT_ROUNDS = 8


def _redact_once(text: str) -> Tuple[str, List[str]]:
    """One round of redact_text: the text as sent and its decoded form are
    both scanned, a match in the decoded form stands for the span of the
    text it was decoded from, and where the two overlap the longer span is
    removed, as the backend does (internal/dlp/decode.go
    redactDecodedOnce)."""
    merged = _scan(text)
    # The text with invisible characters dropped and nothing decoded, then
    # fully decoded: decoding can take a key's first characters into a code
    # before it ("\rk_live_..."), and with an invisible character also
    # inside the key only the first reading finds it, as the backend does.
    saw = [False]
    dropped = _decode_pass(text, None, False, False, saw)
    decoded, idx, gaps, saw_coded = _decode_with(text, False, dropped)
    readings = [dropped, (decoded, idx, gaps)]
    if saw[0] or saw_coded:
        # Text hidden in tag letters, read as the letters it mirrors.
        rdropped = _decode_pass(text, None, False, True)
        revealed, ridx, rgaps, _saw = _decode_with(text, True, rdropped)
        readings += [rdropped, (revealed, ridx, rgaps)]
    extra = []
    seen = {text}
    for read, ridx, rgaps in readings:
        if read in seen:
            continue
        seen.add(read)
        extra += [[ridx[s], ridx[e], r] for s, e, r in _scan(read, rgaps)]
    if extra:
        merged = _merge(merged + extra)
    redacted = _apply(text, merged) if merged else text
    return redacted, [h[2] for h in merged]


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
        names, changed = _clean_keys(value)
        out: Dict[Any, Any] = {}
        for k, v in value.items():
            nv, c = _clean(v)
            changed = changed or c
            out[names[k]] = nv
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


def _clean_keys(obj: Dict[Any, Any]) -> Tuple[Dict[Any, Any], bool]:
    """The cleaned name for each key of obj, and whether any changed. A
    key that held a secret becomes its mark; when two keys clean to the
    same name, the later ones in sorted order of their names as sent get
    "#2", "#3" and so on, so no value is dropped (outside review round 7,
    N33). Keys that hold no secret keep their names. The backend
    (internal/api/dlp_payload_cleaner.go cleanKeys) and the TypeScript
    SDK assign names the same way."""
    names: Dict[Any, Any] = {}
    used = set()
    changed_keys = []
    for k in obj:
        text = _json_key(k)
        if text is not None:
            nk, ids = redact_text(text)
            if ids:
                changed_keys.append((text, k, nk))
                continue
        names[k] = k
        used.add(text if text is not None else k)
    for _text, k, nk in sorted(changed_keys, key=lambda kv: kv[0]):
        name, n = nk, 2
        while name in used:
            name, n = "%s#%d" % (nk, n), n + 1
        names[k] = name
        used.add(name)
    return names, bool(changed_keys)


def _json_key(key: Any) -> Any:
    """A dict key as json.dumps writes it, which is what the backend
    receives and scans, or None for a key json.dumps refuses. A number
    key was left unscanned until 0.14.0, so the backend rewrote a report
    the SDK had signed (batch 12 attack review)."""
    if isinstance(key, str):
        return key
    if key is True:
        return "true"
    if key is False:
        return "false"
    if key is None:
        return "null"
    if isinstance(key, (int, float)):
        return json.dumps(key)
    return None


def _string_keys(value: Any) -> Any:
    """value with every dict key written as its JSON text, so keys of
    mixed types sort the way the backend sorts them."""
    if isinstance(value, dict):
        return {(_json_key(k) if _json_key(k) is not None else k): _string_keys(v) for k, v in value.items()}
    if isinstance(value, (list, tuple)):
        return [_string_keys(v) for v in value]
    return value


def _json_text(value: Any) -> Any:
    """The JSON text the backend scans for a structured value, or None
    when the value has no JSON form."""
    try:
        return json.dumps(_string_keys(value), separators=(",", ":"), ensure_ascii=False, sort_keys=True)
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
    names, changed = _clean_keys(payload)
    out: Dict[Any, Any] = {}
    for k, v in payload.items():
        nv, c = _clean_field(v)
        changed = changed or c
        out[names[k]] = nv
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
