"""Event and run ids.

Ids must be unique within a project (a Mesedi server keeps each
project's ids apart since 20 December 2026), so they are 32 random hex
characters (16 bytes from the operating system's secure source): a
chance clash, or a guessed id, is practically impossible at any scale.
Until 0.14.2 they were 12 characters (48 bits), where a clash becomes
likely at about 16 million events (owner decision, 18 December 2026).
"""

from __future__ import annotations

import secrets

ID_RANDOM_BYTES = 16


def new_event_id() -> str:
    """A fresh event id: ``evt-`` and 32 random hex characters."""
    return "evt-" + secrets.token_hex(ID_RANDOM_BYTES)


def new_execution_id() -> str:
    """A fresh run id: ``exec-`` and 32 random hex characters."""
    return "exec-" + secrets.token_hex(ID_RANDOM_BYTES)
