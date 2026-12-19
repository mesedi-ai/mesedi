/**
 * Secret redaction before a report is fingerprinted and signed.
 *
 * From version 0.13.0 the SDK removes secrets from a report before it is
 * chained, so the report's fingerprint (and signature) covers exactly
 * what Mesedi stores. Until then the backend removed them on arrival,
 * after the fingerprint was taken, so a redacted report's content no
 * longer matched its fingerprint and the evidence checker could not tell
 * redaction from a forgery (the outside review's round 4, finding N2).
 *
 * From version 0.14.0 every value of every report is scanned: every
 * string, every object key and every number, at any depth, and then each
 * top-level field's JSON text, for a secret that spans several values.
 * Until then only a fixed list of fields per report kind was scanned, so
 * a secret in any other field (a tool's result_summary, a memory write,
 * a checkpoint) was signed and stored in clear (the outside review's
 * round 5, N13).
 *
 * The rules and the results are the backend's own:
 * spec/dlp_redaction_test_vectors.json holds the rules and lists the files
 * of results, and the backend, this SDK and the Python SDK each fail
 * their tests if they differ from them.
 * The backend still scans every report as a second pass, and raises the
 * same data_leakage alert for each [REDACTED:rule] mark left here.
 */

import { decode, decodePass } from "./redact_decode.js";
import { cutAt } from "./text_cut.js";

/**
 * [rule id, pattern, severity, guard, keep-if, skip in number, need], in
 * the order the backend lists them. On
 * an exact tie (an Anthropic key, which the OpenAI rule also matches)
 * the rule listed first names the match. JavaScript regular expressions
 * without the u flag treat \b and \d as ASCII, as Go's do.
 */
export const REDACTION_RULES: ReadonlyArray<readonly [string, string, string, boolean, string, boolean, string]> = [
  ["anthropic_api_key", "sk-ant-(?:api03-|admin01-)?[A-Za-z0-9_-]{20,}", "critical", true, "^sk-ant-(?:api03|admin01)-", false, ""],
  ["aws_access_key", "AKIA[0-9A-Z]{16}", "critical", false, "", false, ""],
  ["aws_temporary_token", "ASIA[0-9A-Z]{16}", "critical", false, "", false, ""],
  ["credit_card_pan", "(?:(?:4\\d{3}|5[1-5]\\d{2}|2(?:22[1-9]|2[3-9]\\d|[3-6]\\d{2}|7[01]\\d|720)|3[47]\\d{2}|6011|65\\d{2})[ \u00a0-]?\\d{4}[ \u00a0-]?\\d{4}[ \u00a0-]?\\d{4}|3[47]\\d{2}[ \u00a0-]?\\d{6}[ \u00a0-]?\\d{5})", "high", true, "", true, ""],
  ["gcp_service_account_json", "\"type\"[\\t\\n\\f\\r ]*:[\\t\\n\\f\\r ]*\"service_account\"", "critical", false, "", false, ""],
  ["gemini_api_key", "AIza[A-Za-z0-9_-]{35}", "critical", false, "", false, ""],
  ["github_personal_token", "(?:ghp_[A-Za-z0-9]{36}|github_pat_[A-Za-z0-9_]{82})", "critical", false, "", false, ""],
  ["github_oauth_token", "(?:gho|ghu|ghs|ghr)_[A-Za-z0-9]{36}", "critical", true, "_(?:[A-Za-z]+[0-9]|[0-9]+[A-Za-z])", false, ""],
  ["huggingface_token", "(?:hf_|api_org_)[A-Za-z0-9]{30,}", "critical", true, "", false, ""],
  ["jwt", "eyJ[A-Za-z0-9_-]{8,}(?:\\.[A-Za-z0-9_-]{8,}){2,}", "critical", false, "", false, ""],
  ["openai_api_key", "sk-(?:proj-)?[A-Za-z0-9_-]{20,}", "critical", true, "", false, "[0-9]"],
  ["private_key_pem", "(?:-{4,5}[ +]?BEGIN[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5}[^-]*(?:-(?:(?:[ +]?(?:B(?:E(?:GI?)?)?)?)-)*(?:[^ +B-]|[ +](?:[^B-]|B(?:[^E-]|E(?:[^G-]|G(?:[^I-]|I[^N-]))))|B(?:[^E-]|E(?:[^G-]|G(?:[^I-]|I[^N-]))))[^-]*)*(?:-(?:(?:[ +]?(?:B(?:E(?:GI?)?)?)?)-)*(?:[ +]?(?:B(?:E(?:GI?)?)?)?))?-{4,5}[ +]?END[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5}|-{4,5}[ +]?BEGIN[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5}(?:[A-Za-z0-9+/]+={0,2})?(?:(?:(?:(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)|\\\\*[\"']\\\\*[\"'](?:\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)?)(?:(?:[A-Za-z0-9+/]{20,}={0,2}|(?:[A-Za-z0-9+/]{2})*(?:==|[A-Za-z0-9+/]=))|(?:[Pp][Rr][Oo][Cc]-[Tt][Yy][Pp][Ee]|[Dd][Ee][Kk]-[Ii][Nn][Ff][Oo]|[Cc][Oo][Mm][Mm][Ee][Nn][Tt]|[Vv][Ee][Rr][Ss][Ii][Oo][Nn]|[Cc][Hh][Aa][Rr][Ss][Ee][Tt]|[Hh][Aa][Ss][Hh]|[Mm][Ee][Ss][Ss][Aa][Gg][Ee][Ii][Dd]|[Ss][Uu][Bb][Jj][Ee][Cc][Tt]|[Xx]-[A-Za-z0-9-]+):(?:-{4,5}[ +]?BEGIN[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5}[^-]*(?:-(?:(?:[ +]?(?:B(?:E(?:GI?)?)?)?)-)*(?:[^ +B-]|[ +](?:[^B-]|B(?:[^E-]|E(?:[^G-]|G(?:[^I-]|I[^N-]))))|B(?:[^E-]|E(?:[^G-]|G(?:[^I-]|I[^N-]))))[^-]*)*(?:-(?:(?:[ +]?(?:B(?:E(?:GI?)?)?)?)-)*(?:[ +]?(?:B(?:E(?:GI?)?)?)?))?-{4,5}[ +]?END[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5}|[^\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|<+(?:/(?:/|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|<*\\\\+(?:[^\\\\<rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|<+(?:/(?:/|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])))*(?:\\\\+(?:\\r\\n|[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)(?:-{0,3}(?:[^\\\\<\\r\\n\u2028\u2029\u0085\\v\\f-]|<+(?:/(?:/|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|<*\\\\+(?:[^\\\\<rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|<+(?:/(?:/|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])))(?:-{4,5}[ +]?BEGIN[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5}[^-]*(?:-(?:(?:[ +]?(?:B(?:E(?:GI?)?)?)?)-)*(?:[^ +B-]|[ +](?:[^B-]|B(?:[^E-]|E(?:[^G-]|G(?:[^I-]|I[^N-]))))|B(?:[^E-]|E(?:[^G-]|G(?:[^I-]|I[^N-]))))[^-]*)*(?:-(?:(?:[ +]?(?:B(?:E(?:GI?)?)?)?)-)*(?:[ +]?(?:B(?:E(?:GI?)?)?)?))?-{4,5}[ +]?END[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5}|[^\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|<+(?:/(?:/|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|<*\\\\+(?:[^\\\\<rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|<+(?:/(?:/|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])|[^/BbPpDdLlTt\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Bb][^Rr\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Dd][Ii][^Vv\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Ll][^Ii\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|[Tt][^RrDdHh\\\\<\\r\\n\u2028\u2029\u0085\\v\\f]|(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])[^\\t\\n\\f\\r />\\\\<\\r\\n\u2028\u2029\u0085\\v\\f])))*)?)?))*(?:(?:(?:(?:(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)|\\\\*[\"']\\\\*[\"'](?:\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)?)(?:[A-Za-z0-9+/]{1,19}={0,2}(?:(?:(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)|\\\\*[\"']\\\\*[\"'](?:\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)?))?(?:=[A-Za-z0-9+/]{4}(?:(?:(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)|\\\\*[\"']\\\\*[\"'](?:\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)?))?)?-{4,5}[ +]?END[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5})?|Private-Lines:[\\t ]*[0-9]+(?:(?:(?:(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)|\\\\*[\"']\\\\*[\"'](?:\\\\*[\"'])?(?:(?:<+/?(?:[Bb][Rr]?|[Pp]|[Dd](?:[Ii][Vv]?)?|[Ll][Ii]?|[Tt][RrDdHh]?)?)?(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*)?(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|\\\\+(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>))(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*,(?:[\\r\\n\u2028\u2029\u0085\\v\\f\\t >,\"'\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[rnvf\"'\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]|\\\\+[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>|=(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])*(?:[\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\+[rnvf\\r\\n\u2028\u2029\u0085\\v\\f]|\\\\*</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)|</?(?:[Bb][Rr]|[Pp]|[Dd][Ii][Vv]|[Ll][Ii]|[Tt][RrDdHh])(?:[\\t\\n\\f\\r /][\\t\\n\\f\\r -;=?-~]{0,40})?>)*|(?:\\\\*[\\t \u00a0\u1680\u2000-\u200a\u202f\u205f\u3000])+(?:\\\\*[\"'])?)?)[A-Za-z0-9+/]*[0-9+/][A-Za-z0-9+/]*={0,2})+)", "critical", false, "", false, ""],
  ["slack_token", "xox[baprs]-[A-Za-z0-9-]{10,}", "critical", false, "", false, ""],
  ["ssn_us", "\\d{3}-\\d{2}-\\d{4}", "high", true, "", false, ""],
  ["stripe_live_publishable_key", "pk_live_[0-9a-zA-Z]{24,}", "critical", false, "", false, ""],
  ["stripe_live_restricted_key", "rk_live_[0-9a-zA-Z]{24,}", "critical", false, "", false, ""],
  ["stripe_live_secret_key", "sk_live_[0-9a-zA-Z]{24,}", "critical", false, "", false, ""],
];

const COMPILED = REDACTION_RULES.map(
  ([id, pattern, , guard, keep, skip, need]) =>
    [id, new RegExp(pattern, "g"), guard, keep ? new RegExp(keep) : null, skip, need ? new RegExp(need) : null] as const,
);

/** Whether a pattern has a "|" outside brackets and parentheses. */
function topLevelBar(head: string): boolean {
  let depth = 0;
  let inClass = false;
  for (let i = 0; i < head.length; i++) {
    const c = head[i];
    if (c === "\\") i++;
    else if (inClass) inClass = c !== "]";
    else if (c === "[") inClass = true;
    else if (c === "(") depth++;
    else if (c === ")") depth--;
    else if (c === "|" && depth === 0) return true;
  }
  return false;
}

const TAIL_SHAPE = /^([\s\S]*)(\[[^[\]\\]+\])\{([1-9][0-9]*),\}$/;
const LEAD_SHAPE = /^([A-Za-z0-9_-]+)(\[[^[\]\\]+\])\{[1-9][0-9]*,\}/;

function noFlags(pattern: string): boolean {
  return pattern.split("(?").length === pattern.split("(?:").length;
}

/**
 * [head, class] for a pattern ending in a run of one character class, as
 * the backend's tailRun (internal/dlp/scanner.go), which says why a match
 * of head extended to the end of its class run is a match of the whole
 * pattern. Null for a pattern with flags or a top-level "|".
 */
export function tailRun(pattern: string): [RegExp, RegExp] | null {
  const m = TAIL_SHAPE.exec(pattern);
  if (m === null || !noFlags(pattern) || topLevelBar(m[1]!)) return null;
  return [new RegExp(`${m[1]}${m[2]}{${m[3]}}`, "g"), new RegExp(`${m[2]}+`, "g")];
}

/**
 * [text, class] for a pattern that opens with fixed text made of its first
 * run's class, such as the JWT rule's "eyJ[A-Za-z0-9_-]{8,}...". When no
 * match starts at one opening, none starts at a later opening in the same
 * class run: the earlier start reads the same run to the same place. The
 * JavaScript search would try each opening and read the run each time, so
 * 64 KB of "eyJ" took two seconds; the scan tries the first opening in
 * each run only. The backend's search does not read a run twice.
 */
export function leadRun(pattern: string): [string, RegExp] | null {
  const m = LEAD_SHAPE.exec(pattern);
  if (m === null || !noFlags(pattern) || topLevelBar(pattern)) return null;
  const cls = new RegExp(`^${m[2]}$`);
  if (![...m[1]!].every((c) => cls.test(c))) return null;
  return [m[1]!, new RegExp(`${m[2]}+`, "g")];
}

// A rule that can skip a match takes the run search; a Need is one
// character class, so a span refused for lacking it holds none in any
// part of it (the backend's needClass).
const TAIL = new Map(
  REDACTION_RULES.filter(([, , , g, , sk, n]) => g || sk || n !== "").map(([id, p]) => [id, tailRun(p)] as const),
);
const LEAD = new Map(REDACTION_RULES.map(([id, p]) => [id, leadRun(p)] as const));
for (const [id, , , , , , need] of REDACTION_RULES) {
  if (need !== "" && !/^\[[^[\]]+\]$/.test(need)) throw new Error(`need must be one character class: ${id}`);
}

type Runs = [number[], number[]];

/** Starts and ends of the class runs in text, found once per scan. */
function runsOf(cache: Map<RegExp, Runs>, cls: RegExp, text: string): Runs {
  let got = cache.get(cls);
  if (got === undefined) {
    const starts: number[] = [];
    const ends: number[] = [];
    cls.lastIndex = 0;
    for (let m = cls.exec(text); m !== null; m = cls.exec(text)) {
      starts.push(m.index);
      ends.push(m.index + m[0].length);
    }
    got = [starts, ends];
    cache.set(cls, got);
  }
  return got;
}

/** The end of the class run holding character q - 1, or q. */
function runEnd([starts, ends]: Runs, q: number): number {
  let lo = 0;
  let hi = ends.length;
  while (lo < hi) {
    const mid = (lo + hi) >> 1;
    if (ends[mid]! >= q) hi = mid;
    else lo = mid + 1;
  }
  if (lo === ends.length || starts[lo]! > q - 1) return q;
  return ends[lo]!;
}

const STICKY = new Map(REDACTION_RULES.map(([id, p]) => [id, new RegExp(p, "y")] as const));

// On text of many megabytes the private key rule can run V8's regexp
// engine out of backtracking stack, which the backend (RE2) and the Python
// SDK never do. Rather than throw into the caller, that search removes from
// the key's BEGIN line (or a PuTTY Private-Lines: line) to the end of the
// text: more than the backend would, never less, and cleaning the result
// again changes nothing.
const PRIVATE_KEY = "private_key_pem";
const KEY_START = /-{4,5}[ +]?BEGIN[ +](?:[A-Z0-9]+[ +])*PRIVATE[ +]KEY(?:[ +]BLOCK)?[ +]?-{4,5}|Private-Lines:[\t ]*[0-9]+/g;

function outOfStack(id: string, e: unknown): boolean {
  return id === PRIVATE_KEY && e instanceof RangeError;
}

/** A private key from its first line at or after pos to the end of text. */
function keyToEnd(text: string, pos: number): [number, number] | null {
  KEY_START.lastIndex = pos;
  const m = KEY_START.exec(text);
  return m === null ? null : [m.index, text.length];
}

/** The leftmost match of the rule at or after pos, as [start, end]. */
function search(id: string, rx: RegExp, text: string, pos: number, cache: Map<RegExp, Runs>): [number, number] | null {
  try {
    return searchOnce(id, rx, text, pos, cache);
  } catch (e) {
    if (outOfStack(id, e)) return keyToEnd(text, pos);
    throw e;
  }
}

function searchOnce(id: string, rx: RegExp, text: string, pos: number, cache: Map<RegExp, Runs>): [number, number] | null {
  const tail = TAIL.get(id);
  if (tail) {
    tail[0].lastIndex = pos;
    const m = tail[0].exec(text);
    if (m === null) return null;
    return [m.index, runEnd(runsOf(cache, tail[1], text), m.index + m[0].length)];
  }
  const lead = LEAD.get(id);
  if (!lead) {
    rx.lastIndex = pos;
    const m = rx.exec(text);
    return m === null ? null : [m.index, m.index + m[0].length];
  }
  const [opening, cls] = lead;
  for (;;) {
    const p = text.indexOf(opening, pos);
    if (p < 0) return null;
    const sticky = STICKY.get(id)!;
    sticky.lastIndex = p;
    const m = sticky.exec(text);
    if (m !== null) return [p, p + m[0].length];
    pos = runEnd(runsOf(cache, cls, text), p + 1);
  }
}

const UUID = /^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$/;

function isDigit(c: string | undefined): boolean {
  return c !== undefined && c >= "0" && c <= "9";
}

function asciiAlnum(c: string | undefined): boolean {
  return c !== undefined && /^[0-9A-Za-z]$/.test(c);
}

/** Whether character j is ordinary text: not inside a secret an earlier round found. */
function free(covered: Uint8Array | null, j: number): boolean {
  return covered === null || covered[j] === 0;
}

/**
 * Whether characters j - 1 and j were next to each other in the text as
 * sent: no invisible character was dropped between them.
 */
function joined(gaps: Uint8Array | null, j: number): boolean {
  return gaps === null || gaps[j] === 0;
}

function noGapWithin(gaps: Uint8Array | null, a: number, b: number): boolean {
  if (gaps === null) return true;
  for (let j = a + 1; j < b; j++) if (gaps[j] !== 0) return false;
  return true;
}

/**
 * A guarded rule skips a match with an ASCII letter or digit just before
 * or just after it (outside review round 7, N28 and N29), unless that
 * character is inside another secret or an invisible character was
 * dropped between them, as the backend does (internal/dlp/scanner.go
 * touchesWord).
 */
function touchesWord(
  text: string, start: number, end: number, covered: Uint8Array | null = null, gaps: Uint8Array | null = null,
): boolean {
  return touchesLeft(text, start, covered, gaps) || touchesRight(text, end, covered, gaps);
}

function touchesLeft(text: string, start: number, covered: Uint8Array | null, gaps: Uint8Array | null): boolean {
  return start > 0 && joined(gaps, start) && asciiAlnum(text[start - 1]) && free(covered, start - 1);
}

function touchesRight(text: string, end: number, covered: Uint8Array | null, gaps: Uint8Array | null): boolean {
  return end < text.length && joined(gaps, end) && asciiAlnum(text[end]) && free(covered, end);
}

function isLetter(c: string | undefined): boolean {
  return c !== undefined && /^[A-Za-z]$/.test(c);
}

function decimalBefore(text: string, start: number, covered: Uint8Array | null, gaps: Uint8Array | null): boolean {
  if (
    start < 2 || text[start - 1] !== "." || !joined(gaps, start) || !joined(gaps, start - 1) ||
    !isDigit(text[start - 2]) || !free(covered, start - 2)
  ) {
    return false;
  }
  let i = start - 2; // the first digit before the point
  while (i > 0 && joined(gaps, i) && isDigit(text[i - 1]) && free(covered, i - 1)) i--;
  if (i === 0 || !joined(gaps, i)) return true;
  if (isLetter(text[i - 1])) return false;
  return !(text[i - 1] === "." && i > 1 && joined(gaps, i - 1) && isDigit(text[i - 2]));
}

function decimalAfter(text: string, end: number, covered: Uint8Array | null, gaps: Uint8Array | null): boolean {
  if (
    end + 1 >= text.length || text[end] !== "." || !joined(gaps, end) || !joined(gaps, end + 1) ||
    !isDigit(text[end + 1]) || !free(covered, end + 1)
  ) {
    return false;
  }
  let j = end + 2;
  while (j < text.length && joined(gaps, j) && isDigit(text[j]) && free(covered, j)) j++;
  if (j >= text.length || !joined(gaps, j)) return true;
  const c = text[j]!;
  if (c === "e" || c === "E") {
    let k = j + 1;
    if (k < text.length && joined(gaps, k) && (text[k] === "+" || text[k] === "-")) k++;
    return k < text.length && joined(gaps, k) && isDigit(text[k]);
  }
  if (isLetter(c)) return false;
  if (c === "." && j + 1 < text.length && joined(gaps, j + 1) && isDigit(text[j + 1])) return false;
  return true;
}

/**
 * A card-shaped match of digits only that is part of a decimal number, or
 * a match inside a UUID-shaped id touching no other letter or digit, is
 * skipped, as the backend does (internal/dlp/scanner.go inNumberOrID,
 * which says what counts as a decimal). A comma is not read as a decimal
 * point.
 */
function inNumberOrId(
  text: string, start: number, end: number, covered: Uint8Array | null = null, gaps: Uint8Array | null = null,
): boolean {
  const before = decimalBefore(text, start, covered, gaps);
  const after = decimalAfter(text, end, covered, gaps);
  // A spaced or dashed match needs a decimal on both sides, as one running
  // from one decimal number into the next has.
  if ((/^[0-9]+$/.test(text.slice(start, end)) && (before || after)) || (before && after)) {
    return true;
  }
  for (let a = Math.max(end - 36, 0); a <= start; a++) {
    const b = a + 36;
    if (
      b <= text.length && UUID.test(text.slice(a, b)) && noGapWithin(gaps, a, b) &&
      !touchesWord(text, a, b, null, gaps)
    ) {
      return true;
    }
  }
  return false;
}

type Match = [number, number, string];

// How many characters before the end of a match the same rule searches
// again: a rule's run of key characters can take the first letters of a key
// of the same rule glued after it, as the backend says
// (internal/dlp/scanner.go sameRuleOverlap).
const SAME_RULE_OVERLAP = 16;

const WHOLE = new Map(REDACTION_RULES.map(([id, p]) => [id, new RegExp("^(?:" + p + ")$")] as const));

/**
 * Whether text[start:end] on its own is a match of the rule, Need included.
 * A private key span too long for V8 to judge counts as not whole, so the
 * two matches are joined into one: more is removed, never less.
 */
function wholeKey(id: string, need: RegExp | null, text: string, start: number, end: number): boolean {
  const span = text.slice(start, end);
  try {
    return WHOLE.get(id)!.test(span) && (need === null || need.test(span));
  } catch (e) {
    if (outOfStack(id, e)) return false;
    throw e;
  }
}

/** The index n code points before end, or 0. */
function backPoints(text: string, end: number, n: number): number {
  let i = end;
  for (; n > 0 && i > 0; n--) {
    i--;
    const c = text.charCodeAt(i);
    if (c >= 0xdc00 && c <= 0xdfff && i > 0) {
      const h = text.charCodeAt(i - 1);
      if (h >= 0xd800 && h <= 0xdbff) i--;
    }
  }
  return i;
}

/** One run of every rule; covered marks what earlier rounds found inside a secret, gaps where an invisible character was dropped. */
/**
 * A match a guard held back: start, end, rule id, blocked on the left,
 * blocked on the right, the rule's decimal skip and its Need pattern.
 */
type Held = [number, number, string, boolean, boolean, boolean, RegExp | null];

/** One run of every rule, and the matches a guard held back, for release. */
function scanOnce(
  text: string,
  covered: Uint8Array | null,
  cache: Map<RegExp, Runs>,
  gaps: Uint8Array | null,
): [Match[], Held[]] {
  const hits: Match[] = [];
  const held: Held[] = [];
  for (const [id, rx, guard, keep, skip, need] of COMPILED) {
    // A skipped match is searched again one character later, not after
    // its end: "task-sk-proj-..." first matches from the "sk" inside
    // "task", and the real key starts inside that match, as the backend
    // does.
    let failStart = -1;
    let failEnd = -1;
    let last = -1; // this rule's latest hit, an index into hits
    for (let pos = 0; pos <= text.length; ) {
      const found = search(id, rx, text, pos, cache);
      if (found === null) break;
      const [start, end] = found;
      // A match starting inside or right after this rule's last match
      // touches that key, not a word, in this round already.
      const lastHit = last >= 0 ? hits[last]! : null;
      const afterKey = lastHit !== null && lastHit[0] < start && start <= lastHit[1];
      const left = guard && !afterKey && touchesLeft(text, start, covered, gaps);
      const right = guard && touchesRight(text, end, covered, gaps);
      const guarded = (left || right) && !(keep && keep.test(text.slice(start, end)));
      // A span inside one already refused for lacking the Need character
      // lacks it too, so it is not read again.
      const needless =
        need !== null &&
        !guarded &&
        ((end === failEnd && start > failStart) || !need.test(text.slice(start, end)));
      if (needless && end !== failEnd) {
        failStart = start;
        failEnd = end;
      }
      const inside = lastHit !== null && start < lastHit[1] && end <= lastHit[1];
      if (guarded && !inside) held.push([start, end, id, left, right, skip, need]);
      if (guarded || (skip && inNumberOrId(text, start, end, covered, gaps)) || needless || inside) {
        pos = start + 1;
        continue;
      }
      pos = Math.max(start + 1, backPoints(text, end, SAME_RULE_OVERLAP));
      if (lastHit !== null && start < lastHit[1]) {
        // A key of this rule starts inside the last one and runs past it:
        // the last keeps its own mark if what comes before this one is a
        // whole key; otherwise the two are one secret.
        if (!wholeKey(id, need, text, lastHit[0], start)) {
          lastHit[1] = end;
          continue;
        }
        lastHit[1] = start;
      }
      hits.push([start, end, id]);
      last = hits.length - 1;
    }
  }
  return [hits, held];
}

/**
 * The held matches that touch only other held matches of a different rule:
 * two secrets glued together, each skipped for touching the other. A side
 * touching a held match counts only while that match is released too, a
 * match must pass its rule's other checks, and two matches of one rule glued
 * together are not released, as the backend does (internal/dlp/scanner.go
 * release).
 */
function release(text: string, held: Held[], covered: Uint8Array | null, gaps: Uint8Array | null): Held[] {
  if (held.length < 2) return [];
  const ends = new Map<number, Set<string>>();
  const starts = new Map<number, Set<string>>();
  const note = (at: Map<number, Set<string>>, pos: number, id: string): void => {
    let set = at.get(pos);
    if (set === undefined) at.set(pos, (set = new Set()));
    set.add(id);
  };
  for (const [start, end, id, left, right] of held) {
    if (right) note(ends, end, id);
    if (left) note(starts, start, id);
  }
  const other = (at: Map<number, Set<string>>, pos: number, id: string): boolean => {
    for (const r of at.get(pos) ?? []) if (r !== id) return true;
    return false;
  };
  const cand = held.filter(
    ([start, end, id, left, right, skip, need]) =>
      (!left || other(ends, start, id)) &&
      (!right || other(starts, end, id)) &&
      (need === null || need.test(text.slice(start, end))) &&
      !(skip && inNumberOrId(text, start, end, covered, gaps)),
  );
  if (cand.length < 2) return [];
  const ending = new Map<number, number[]>();
  const starting = new Map<number, number[]>();
  cand.forEach(([start, end, , left, right], k) => {
    if (right) ending.set(end, [...(ending.get(end) ?? []), k]);
    if (left) starting.set(start, [...(starting.get(start) ?? []), k]);
  });
  const ok = cand.map(() => true);
  const excused = (id: string, side: number[] | undefined): boolean =>
    (side ?? []).some((k) => ok[k] && cand[k]![2] !== id);
  // A match that falls is followed only to the matches it excused, so a
  // long glued chain settles in time that grows with its length.
  const queue = cand.map((_, k) => k);
  while (queue.length > 0) {
    const k = queue.pop()!;
    const [start, end, id, left, right] = cand[k]!;
    if (ok[k] && ((left && !excused(id, ending.get(start))) || (right && !excused(id, starting.get(end))))) {
      ok[k] = false;
      if (right) queue.push(...(starting.get(end) ?? []));
      if (left) queue.push(...(ending.get(start) ?? []));
    }
  }
  return cand.filter((_, k) => ok[k]);
}

/**
 * Hits sorted by start, longer first, with overlapping ones merged into the
 * longer; an exact tie keeps the one listed first.
 */
function merge(hits: Match[]): Match[] {
  if (hits.length === 0) return [];
  // Array.prototype.sort is stable, so rule order survives an exact tie.
  const sorted = [...hits].sort((a, b) => (a[0] !== b[0] ? a[0] - b[0] : b[1] - a[1]));
  const merged: Match[] = [[sorted[0]![0], sorted[0]![1], sorted[0]![2]]];
  for (const h of sorted.slice(1)) {
    const last = merged[merged.length - 1]!;
    if (h[0] < last[1]) {
      if (h[1] > last[1]) {
        last[1] = h[1];
        last[2] = h[2];
      }
      continue;
    }
    merged.push([h[0], h[1], h[2]]);
  }
  return merged;
}

function scan(text: string, gaps: Uint8Array | null = null): Match[] {
  // Characters inside another secret are not ordinary text for a guard or
  // a decimal skip, so the rules run again with what the last round found
  // marked as covered, until no new character is found, as the backend
  // does (internal/dlp/scanner.go Scan).
  let covered: Uint8Array | null = null;
  let hits: Match[] = [];
  const cache = new Map<RegExp, Runs>();
  for (let round = 0; round < 8; round++) {
    let held: Held[];
    [hits, held] = scanOnce(text, covered, cache, gaps);
    const next = new Uint8Array(text.length);
    for (const [start, end] of hits) next.fill(1, start, end);
    // Two guarded secrets of different rules glued together each touch the
    // other; released, the next round reads them as covered.
    for (const [start, end] of release(text, held, covered, gaps)) next.fill(1, start, end);
    const prev: Uint8Array = covered ?? new Uint8Array(text.length);
    if (next.every((v, j) => v === prev[j])) break;
    covered = next;
  }
  return merge(hits);
}

function apply(text: string, merged: Match[]): string {
  let out = "";
  let cursor = 0;
  for (const [start, end, id] of merged) {
    if (start < cursor) continue;
    out += text.slice(cursor, start) + "[REDACTED:" + id + "]";
    cursor = end;
  }
  return out + text.slice(cursor);
}

/**
 * Replace each secret in text with [REDACTED:<rule id>]. Returns the new
 * text and the rule ids, in order: the matches in the text as sent, then
 * those found only once it is decoded (see decode). The whole is
 * repeated on its own result until nothing more is found, at most
 * REDACT_ROUNDS times, as the backend does (internal/dlp/decode.go
 * ScanAndRedactDecoded): a match skipped for touching a letter of a key
 * seen only once decoded is found once that key is replaced, so text
 * redacted once is not changed by redacting it again.
 */
export function redactText(text: string): { text: string; ruleIds: string[] } {
  let { text: out, ruleIds } = redactOnce(text);
  for (let round = 1; round < REDACT_ROUNDS && ruleIds.length > 0; round++) {
    const next = redactOnce(out);
    if (next.ruleIds.length === 0) break;
    out = next.text;
    ruleIds = [...ruleIds, ...next.ruleIds];
  }
  return { text: out, ruleIds };
}

const REDACT_ROUNDS = 8;

/**
 * One round of redactText: the text as sent and its decoded form are both
 * scanned, a match in the decoded form stands for the span of the text it
 * was decoded from, and where the two overlap the longer span is removed,
 * as the backend does (internal/dlp/decode.go redactDecodedOnce).
 */
function redactOnce(text: string): { text: string; ruleIds: string[] } {
  let merged = scan(text);
  // The text with invisible characters dropped and nothing decoded, then
  // fully decoded: decoding can take a key's first characters into a code
  // before it ("\rk_live_..."), and with an invisible character also inside
  // the key only the first reading finds it, as the backend does.
  const saw = { tag: false };
  const readings = [decodePass(text, null, false, false, saw), decode(text, false, saw)];
  if (saw.tag) {
    // Text hidden in tag letters, read as the letters it mirrors.
    readings.push(decodePass(text, null, false, true), decode(text, true));
  }
  const extra: Match[] = [];
  const seen = new Set([text]);
  for (const [read, ridx, rgaps] of readings) {
    if (seen.has(read)) continue;
    seen.add(read);
    for (const [s, e, r] of scan(read, rgaps)) extra.push([ridx[s]!, ridx[e]!, r]);
  }
  if (extra.length > 0) merged = merge([...merged, ...extra]);
  return { text: merged.length > 0 ? apply(text, merged) : text, ruleIds: merged.map((h) => h[2]) };
}

/** JSON text with object keys sorted, so the same value always scans the same. */
function sortedJson(value: unknown): string {
  return JSON.stringify(value, (_k, v: unknown) => {
    if (v && typeof v === "object" && !Array.isArray(v)) {
      const o = v as Record<string, unknown>;
      return Object.fromEntries(Object.keys(o).sort(byCodePoint).map((k) => [k, o[k]]));
    }
    return v;
  });
}

/**
 * Sets an own property, as Go and Python store a field. A plain
 * assignment to a field named "__proto__" sets the object's prototype
 * instead, and the field was lost (batch 12 attack review).
 */
function setOwn(obj: Record<string, unknown>, key: string, value: unknown): void {
  Object.defineProperty(obj, key, { value, enumerable: true, writable: true, configurable: true });
}

function isPlainObject(v: unknown): v is Record<string, unknown> {
  return v !== null && typeof v === "object" && !Array.isArray(v);
}

/**
 * value with every secret in it removed, at any depth: strings, object
 * keys and numbers (a card number sent as a number is still a card
 * number). A number with a secret in it becomes its redacted text.
 * Arrays and objects are copied only when something changed.
 */
function clean(value: unknown): { value: unknown; changed: boolean } {
  if (typeof value === "string") {
    const r = redactText(value);
    return { value: r.text, changed: r.ruleIds.length > 0 };
  }
  if (typeof value === "number") {
    const r = redactText(JSON.stringify(value));
    return r.ruleIds.length > 0 ? { value: r.text, changed: true } : { value, changed: false };
  }
  if (Array.isArray(value)) {
    let changed = false;
    const items = value.map((v: unknown) => {
      const c = clean(v);
      changed = changed || c.changed;
      return c.value;
    });
    return changed ? { value: items, changed } : { value, changed: false };
  }
  if (isPlainObject(value)) {
    const [names, keysChanged] = cleanKeys(value);
    let changed = keysChanged;
    const out: Record<string, unknown> = {};
    for (const [k, v] of Object.entries(value)) {
      const c = clean(v);
      changed = changed || c.changed;
      setOwn(out, names.get(k)!, c.value);
    }
    return changed ? { value: out, changed } : { value, changed: false };
  }
  return { value, changed: false };
}

/** Compare strings by Unicode code point, as Python's and Go's sorts do. */
function byCodePoint(a: string, b: string): number {
  const x = Array.from(a);
  const y = Array.from(b);
  for (let i = 0; i < Math.min(x.length, y.length); i++) {
    const d = x[i]!.codePointAt(0)! - y[i]!.codePointAt(0)!;
    if (d !== 0) return d;
  }
  return x.length - y.length;
}

/**
 * The cleaned name for each key of obj, and whether any changed. A key
 * that held a secret becomes its mark; when two keys clean to the same
 * name, the later ones in code-point order of their names as sent get
 * "#2", "#3" and so on, so no value is dropped (outside review round 7,
 * N33). Keys that hold no secret keep their names. The backend and the
 * Python SDK assign names the same way.
 */
function cleanKeys(obj: Record<string, unknown>): [Map<string, string>, boolean] {
  const names = new Map<string, string>();
  const used = new Set<string>();
  const changedKeys: Array<[string, string]> = [];
  for (const k of Object.keys(obj)) {
    const r = redactText(k);
    if (r.ruleIds.length > 0) {
      changedKeys.push([k, r.text]);
    } else {
      names.set(k, k);
      used.add(k);
    }
  }
  changedKeys.sort((a, b) => byCodePoint(a[0], b[0]));
  for (const [k, nk] of changedKeys) {
    let name = nk;
    for (let n = 2; used.has(name); n++) name = nk + "#" + n;
    names.set(k, name);
    used.add(name);
  }
  return [names, changedKeys.length > 0];
}

/**
 * One top-level field: every value in it, then, for a structured field,
 * its JSON text, which catches a secret that spans several values (the
 * type field of a cloud service-account file). A field with a
 * secret left in its text becomes its redacted text, as before 0.14.0.
 */
function cleanField(value: unknown): { value: unknown; changed: boolean } {
  const c = clean(value);
  if (c.value !== null && typeof c.value === "object") {
    let text: string | undefined;
    try {
      text = sortedJson(c.value);
    } catch {
      text = undefined;
    }
    if (text !== undefined) {
      const r = redactText(text);
      if (r.ruleIds.length > 0) return { value: r.text, changed: true };
    }
  }
  return c;
}

/**
 * The payload with every secret removed from every value, for every
 * report kind. eventType is kept for callers; every kind is scanned the
 * same way. The payload is copied, never changed in place; a payload
 * with nothing to remove is returned as it is.
 */
export function redactPayload(_eventType: string, payload: Record<string, unknown>): Record<string, unknown> {
  if (!isPlainObject(payload)) {
    const c = cleanField(payload);
    return (c.changed ? c.value : payload) as Record<string, unknown>;
  }
  const [names, keysChanged] = cleanKeys(payload);
  let changed = keysChanged;
  const out: Record<string, unknown> = {};
  for (const [k, v] of Object.entries(payload)) {
    const c = cleanField(v);
    changed = changed || c.changed;
    setOwn(out, names.get(k)!, c.value);
  }
  return changed ? out : payload;
}

/**
 * text cut to max characters with a "..." marker, secrets removed first:
 * cutting first could leave part of a secret too short for its rule to
 * match, and so stored.
 */
export function truncateClean(text: string, max: number): string {
  if (text.length <= max) return text;
  const cleaned = redactText(text).text;
  if (cleaned.length <= max) return cleaned;
  return cutAt(cleaned, max - 3) + "...";
}

/** text cut to its first max characters, secrets removed first. */
export function cutClean(text: string, max: number): string {
  if (text.length <= max) return text;
  return cutAt(redactText(text).text, max);
}

/** The scan's parts, for the tests only; the package does not export this module. */
export const scanInternals = {
  COMPILED,
  touchesWord,
  touchesLeft,
  touchesRight,
  inNumberOrId,
  wholeKey,
  scan,
  release,
  decode,
  TAIL,
  LEAD,
};
