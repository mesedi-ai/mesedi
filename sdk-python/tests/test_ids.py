"""Event and run ids are 32 random hex characters, made in one place.

Ids must be unique across every project a Mesedi server holds; a
12-character id clashes at about 16 million events across all customers.
"""

from __future__ import annotations

import pathlib
import re

from mesedi._ids import ID_RANDOM_BYTES, new_event_id, new_execution_id


def test_ids_are_32_random_hex_characters() -> None:
    assert ID_RANDOM_BYTES == 16
    assert re.fullmatch(r"evt-[0-9a-f]{32}", new_event_id())
    assert re.fullmatch(r"exec-[0-9a-f]{32}", new_execution_id())
    assert len({new_event_id() for _ in range(1000)}) == 1000


def test_no_module_makes_a_short_event_or_run_id() -> None:
    root = pathlib.Path(__file__).resolve().parent.parent / "mesedi"
    short = re.compile(r'f"(evt|exec)-\{uuid\.uuid4\(\)\.hex\[:\d+\]\}"')
    offenders = [str(p) for p in root.rglob("*.py") if short.search(p.read_text())]
    assert offenders == []
