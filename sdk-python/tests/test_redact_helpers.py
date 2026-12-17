"""Unit tests for the redactor's helper steps.

The shared vectors in test_redaction_vectors.py check what redact_text
returns; these check each step on its own, so a broken step names
itself instead of showing up as one vector among hundreds.
"""

from mesedi import _redact as r

GHP = "ghp_" + "a" * 36
GHO = "gho_" + "A1b2C3d4E5" * 4


def test_top_level_bar_ignores_bars_in_groups_classes_and_escapes():
    assert r._top_level_bar("a|b")
    assert not r._top_level_bar("(a|b)")
    assert not r._top_level_bar("[a|b]")
    assert not r._top_level_bar("a\\|b")


def test_character_classes():
    assert r._ascii_alnum("a") and r._ascii_alnum("Z") and r._ascii_alnum("0")
    assert not r._ascii_alnum("_") and not r._ascii_alnum("\u00e9")
    assert r._is_digit("7") and not r._is_digit("a")
    assert r._is_letter("q") and r._is_letter("Q") and not r._is_letter("1")
    assert r._is_tag_letter(chr(0xE0041))
    assert not r._is_tag_letter(chr(0xE0001))  # the language tag mirrors nothing
    assert r._combining_mark("\u0301") and not r._combining_mark("a")


def test_free_joined_and_no_gap_within():
    assert r._free(None, 3)
    assert r._free([False, True], 0) and not r._free([False, True], 1)
    assert r._joined(None, 1)
    assert r._joined([False, False], 1) and not r._joined([False, True], 1)
    gaps = [False, False, True, False]
    assert not r._no_gap_within(gaps, 0, 3)  # the gap at 2 lies inside
    assert r._no_gap_within(gaps, 2, 3)  # nothing strictly between 2 and 3
    assert r._no_gap_within(None, 0, 3)


def test_touches_word():
    end = 1 + len(GHO)
    assert r._touches_word("a" + GHO, 1, end)
    assert not r._touches_word(" " + GHO + " ", 1, end)
    # A letter inside another secret does not count.
    assert not r._touches_word("a" + GHO, 1, end, [True] + [False] * len(GHO))
    # Nor does one with an invisible character dropped between.
    assert not r._touches_word("a" + GHO, 1, end, None, [False, True] + [False] * len(GHO))


def test_decimal_before_and_after():
    assert r._decimal_before("0.4111", 2, None, None)
    assert not r._decimal_before("v0.4111", 3, None, None)  # a letter before the number
    assert not r._decimal_before("1.2.4111", 4, None, None)  # a version, not a decimal
    assert r._decimal_after("4111.5 ", 4, None, None)
    assert not r._decimal_after("4111.5x", 4, None, None)
    assert r._decimal_after("4111.5e3", 4, None, None)
    assert not r._decimal_after("4111.5.6", 4, None, None)


def test_run_end():
    runs = ([2, 10], [5, 14])
    assert r._run_end(runs, 4) == 5  # character 3 is in the run 2 to 5
    assert r._run_end(runs, 6) == 6  # character 5 is in no run
    assert r._run_end(runs, 12) == 14


def test_scan_once_and_merge():
    hits, held = r._scan_once("key " + GHP + " end", None, {})
    assert hits == [[4, 44, "github_personal_token"]] and held == []
    merged = r._merge([[0, 5, "a"], [3, 9, "b"], [10, 12, "c"], [10, 12, "d"]])
    assert merged == [[0, 9, "b"], [10, 12, "c"]]  # overlap to the longer; a tie keeps the first
    assert r._merge([]) == []


def test_release_frees_two_different_secrets_glued_together():
    # Each match is held for touching the other; the excused check lets a
    # side touch a held match of another rule, so both are released.
    text = "ssn 123-45-6789sk-proj-" + "A1" * 20 + " end"
    hits, held = r._scan_once(text, None, {})
    assert {h[2] for h in held} == {"ssn_us", "openai_api_key"}
    assert sorted(r._release(text, held, None, None)) == sorted(held)
    # Two keys of one rule glued together are not released.
    assert r._release(text, [h for h in held if h[2] == "ssn_us"] * 2, None, None) == []


def test_code_readers():
    assert r._valid_cp(0x41) and not r._valid_cp(0xD800) and not r._valid_cp(0x110000)
    assert r._hex_value("x41", 1, 2) == 0x41 and r._hex_value("x4", 1, 2) is None
    assert r._backslash_escape("\\x41", 0) == ("A", 4)
    assert r._backslash_escape("\\u0041", 0) == ("A", 6)
    assert r._backslash_escape("\\_", 0) == ("_", 2)
    assert r._backslash_escape("\\q", 0) == (None, 0)
    assert r._percent_code("%41", 0) == ("A", 3)
    assert r._percent_code("%E2%80%8B", 0) == ("\u200b", 9)
    assert r._percent_code("%ZZ", 0) == (None, 0)
    assert r._percent_code("%C0", 0) == (None, 0)


def test_decode_pass_and_decode_with():
    # Codes read, with each character's source index plus the end.
    assert r._decode_pass("a%41b", None, True) == ("aAb", [0, 1, 4, 5], [False] * 4)
    # Without codes only invisible characters drop, leaving a gap.
    assert r._decode_pass("a\u200bb", None, False) == ("ab", [0, 2, 3], [False, True, False])
    # Two layers: %2541 is %41, then A.
    assert r._decode_with("a%2541b", False) == ("aAb", [0, 1, 6, 7], [False] * 4, False)


def test_redact_once():
    assert r._redact_once("x " + GHP) == ("x [REDACTED:github_personal_token]", ["github_personal_token"])


def test_clean_keys_and_json_keys():
    names, changed = r._clean_keys({GHP: 1, "ok": 2})
    assert changed and names == {"ok": "ok", GHP: "[REDACTED:github_personal_token]"}
    assert r._clean_keys({"ok": 1}) == ({"ok": "ok"}, False)
    assert [r._json_key(k) for k in (1, True, False, None, 1.5, "s")] == ["1", "true", "false", "null", "1.5", "s"]
    assert r._json_key((1,)) is None
    assert r._string_keys({1: {True: [{None: 2}]}}) == {"1": {"true": [{"null": 2}]}}
