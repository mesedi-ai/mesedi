"""The fast search finds what the plain search finds, in time that grows
with the text's length (batch 12 timing check: 64 KB of "sk-" took four
seconds here and 34 in the backend)."""

import random
import time

from mesedi import _redact as r


def _plain_scan(text):
    covered = None
    hits = []
    for _round in range(8):
        hits = []
        held = []
        for rule_id, rx in r._COMPILED:
            guard, keep, skip, need = r._GUARD[rule_id]
            pos = 0
            last = -1
            while pos <= len(text):
                m = rx.search(text, pos)
                if m is None:
                    break
                s, e = m.start(), m.end()
                # Every search starts one character after the last start,
                # with no limit on how far back a same-rule key may start.
                pos = s + 1
                after_key = last >= 0 and hits[last][0] < s <= hits[last][1]
                left = guard and not after_key and r._touches_left(text, s, covered, None)
                right = guard and r._touches_right(text, e, covered, None)
                guarded = (left or right) and not (keep and keep.search(m.group()))
                if guarded and not (last >= 0 and s < hits[last][1] and e <= hits[last][1]):
                    held.append((s, e, rule_id, bool(left), bool(right)))
                if (
                    guarded
                    or (skip and r._in_number_or_id(text, s, e, covered))
                    or (need and not need.search(m.group()))
                    or (last >= 0 and s < hits[last][1] and e <= hits[last][1])
                ):
                    continue
                if last >= 0 and s < hits[last][1]:
                    if not r._whole_key(rule_id, rx, text, hits[last][0], s):
                        hits[last][1] = e
                        continue
                    hits[last][1] = s
                hits.append([s, e, rule_id])
                last = len(hits) - 1
        nxt = [False] * len(text)
        for s, e, _r in hits:
            for j in range(s, e):
                nxt[j] = True
        for s, e, _r, _l, _rt in r._release(text, held, covered, None):
            for j in range(s, e):
                nxt[j] = True
        if nxt == (covered if covered is not None else [False] * len(text)):
            break
        covered = nxt
    if not hits:
        return []
    hits = sorted(hits, key=lambda h: (h[0], -h[1]))
    merged = [list(hits[0])]
    for s, e, rule_id in hits[1:]:
        last = merged[-1]
        if s < last[1]:
            if e > last[1]:
                last[1], last[2] = e, rule_id
            continue
        merged.append([s, e, rule_id])
    return merged


PARTS = ["sk-", "sk-ant-", "api03-", "admin01-", "proj-", "hf_", "api_org_", "x", "a", "B", "1", "7", "-", "_",
         ".", " ", "\n", "AKIA", "aaaaaaaaaa", "AbCdEfGhIj", "0123456789", "é", "ghp_", "gho_", "eyJ", "eyJhbGci"]

HAND = [
    "eyJ.eyJaaaaaaaaaa.aaaaaaaaaa.aaaaaaaaaa",
    "eyJaa eyJaaaaaaaaaa.aaaaaaaaaa.aaaaaaaaaa",
    "eyJaaaaaaaaaa.bbbbbbbbbbeyJaaaaaaaaaa.aaaaaaaaaa.aaaaaaaaaa",
    "xsk-ant-zzsk-ant-api03-aaaaaaaaaaaaaaaaaaaa",
    "sk-aaaaaaaaaaaaaaaaaaaaaaaa sk-aaaaaaaaaaaaaaaaaaaa1",
    "sk-sk-sk-aaaaaaaaaaaaaaaaaaaaaaaa.sk-aaaaaaaaaaaaaaaaaaaa1",
    "xhf_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-hf_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
]


def test_the_fast_search_finds_what_the_plain_search_finds():
    assert sum(1 for t in r._TAIL.values() if t) >= 3
    assert r._LEAD["jwt"] is not None
    for text in HAND:
        assert r._scan(text) == _plain_scan(text), text
    rnd = random.Random(12)
    for _ in range(20000):
        text = "".join(rnd.choice(PARTS) for _ in range(rnd.randint(1, 40)))
        assert r._scan(text) == _plain_scan(text), text


def test_only_a_true_tail_run_takes_the_fast_search():
    cases = {
        r"sk-(?:proj-)?[A-Za-z0-9_-]{20,}": True,
        r"(?:hf_|api_org_)[A-Za-z0-9]{30,}": True,
        r"a|b[A-Z]{3,}": False,
        r"(?i)ab[A-Z]{3,}": False,
        r"ab[A-Z]{0,}": False,
        r"ab[A-Z]{3}": False,
        r"ab[A-Z]{3,9}": False,
        r"[a|b]x[A-Z]{3,}": True,
        r"(a|b)x[A-Z]{3,}": True,
        r"a\|b[A-Z]{3,}": True,
    }
    for p, want in cases.items():
        assert (r._tail_run(p) is not None) == want, p
    assert r._lead_run(r"eyJ[A-Za-z0-9_-]{8,}\.x") is not None
    assert r._lead_run(r"pk_live_[0-9a-zA-Z]{24,}") is None  # "_" is not in the run
    assert r._lead_run(r"eyJ[A-Za-z0-9_-]{8,}|x") is None


def test_hostile_text_is_scanned_in_linear_time():
    for f in ["sk-", "sk-ant-", "xsk-", "xsk-ant-", "ask-1", "ask-ant-1", "hf_", "xhf_a", "api_org_",
              "4111111111111111.", "0.4111111111111111 ", "123-45-", "4111 1111 1111 1111123-45-6789", "xgho_", "eyJ", "xeyJ", "eyJa.", "4", "1sk-", "\\u{", "&#", "%E2%80"]:
        # Linear time grows eight times from 64 KB to 512 KB; square time
        # sixty-four times. The ratio catches a slow growth a fixed limit
        # would let through.
        # A busy machine slows one try, so a slow try is measured again,
        # up to three tries; square time is slow on every try.
        for _ in range(3):
            took = []
            for n in (65536, 524288):
                # The last letter makes a glued chain of the whole text fall
                # match by match (sixth attack pass: square time).
                text = (f * (n // len(f) + 1))[:n - 1] + "Z"
                t0 = time.time()
                r.redact_text(text)
                took.append(time.time() - t0)
            if took[1] < 8 and not (took[1] > 0.05 and took[1] > 20 * took[0]):
                break
        assert took[1] < 8 and not (took[1] > 0.05 and took[1] > 20 * took[0]), (f, took)


def test_a_long_run_after_a_private_key_begin_line_is_scanned_in_linear_time():
    # A private key's BEGIN line followed by a long run of one piece of a
    # separator: a separator that can split such a run more than one way
    # takes square time (batch 12 attack review, tenth pass).
    for piece in ["\\", "\\\\", "\\\n", "\\\n\\\t", "\\ ", "\\t", "\n", " ", "\t", "\"", "\"\"", "'", ",", "=", "A", "<br>", "</p>", "\u00A0", "\u00A0\n", "\\\u00A0", "&nbsp;", "\r\n", "\\\t", "\\\u3000", "\\<br>", "=\n", "\\\"a", "Comment: x\\\n", "Comment: \"a\\\n", "Comment: \\"]:
        for _ in range(3):
            took = []
            for n in (4096, 32768):
                text = "-----BEGIN RSA PRIVATE KEY-----" + (piece * (n // len(piece) + 1))[:n] + "Z"
                t0 = time.time()
                r.redact_text(text)
                took.append(time.time() - t0)
            if not (took[1] > 0.05 and took[1] > 20 * took[0]):
                break
        assert not (took[1] > 0.05 and took[1] > 20 * took[0]), (piece, took)
