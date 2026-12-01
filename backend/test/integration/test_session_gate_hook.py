"""The live-server suite's coverage gate runs from conftest.pytest_sessionstart.

pytest calls a session hook only when its name and signature are exactly
right; a rename or a changed signature would switch the gate off with no
error. This test fails instead.
"""

from __future__ import annotations

import inspect

import conftest


def test_pytest_sessionstart_is_a_pytest_session_hook():
    hook = getattr(conftest, "pytest_sessionstart", None)
    assert callable(hook), "conftest.pytest_sessionstart is missing; the coverage gate would never run"
    assert list(inspect.signature(hook).parameters) == ["session"]
