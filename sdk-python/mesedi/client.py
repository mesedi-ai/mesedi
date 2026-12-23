"""
MesediClient, HTTP client + event shipper for the Mesedi backend.

The client owns two things:

  1. An ``httpx.Client`` for the underlying HTTP connection (with the
     bearer token and schema-version header pre-configured).
  2. An ``EventShipper`` background thread that buffers and dispatches
     executions and events asynchronously.

Two API tiers are exposed:

  - **Async (default for @wrap):** ``submit_*()`` methods enqueue work
    on the shipper and return immediately. The shipper handles batching,
    retries, and graceful shutdown. Mesedi outages NEVER block the
    caller.
  - **Sync (advanced):** ``create_execution()`` / ``update_execution()``
    / ``send_events()`` make the HTTP call inline and return the
    parsed response body. Use these only when you need the backend's
    response (e.g., to inspect the ``accepted`` / ``rejected`` count
    from /events) or when running in a context where the shipper is
    impractical (CLI tools, scripts).

Authentication: bearer token (``mesedi_sk_...``). Wire-format version
is fixed at "1" today; future breaking changes bump SCHEMA_VERSION and
the backend tightens enforcement.
"""

from __future__ import annotations

import os
from typing import Any, Dict, List, Optional

import httpx

from mesedi._chain import ReportSigner

from mesedi._shipper import (
    DEFAULT_MAX_REQUEST_BYTES,
    RUN_END_NO_WAIT_HEADERS,
    EventShipper,
    encode_event_batches,
    note_checks_not_finished,
    update_execution_description,
)
from mesedi._truncate import DEFAULT_MAX_PAYLOAD_BYTES
from mesedi.events import Event, Execution, is_run_end

DEFAULT_BASE_URL = "https://api.mesedi.ai"
class _DefaultTimeout(float):
    """The default timeout, 10 seconds. A float like any timeout, but
    recognisable, so the SDK can tell it from one the caller chose: with
    the default, an upload waits longer by its size (see
    upload_wait_seconds in _shipper.py); a timeout the caller passes is
    used exactly as given."""


DEFAULT_TIMEOUT = _DefaultTimeout(10.0)
# How long the process waits at exit for undelivered telemetry. Bounded
# so a Mesedi outage never holds the host program open; configurable so
# a caller who prefers delivery to a fast exit can wait longer.
DEFAULT_SHUTDOWN_TIMEOUT = 5.0
SCHEMA_VERSION = "1"

# Module-level singleton client. Populated by mesedi.configure() and
# consumed by the @wrap decorator. Most callers need exactly one client
# per process, Mesedi is meant to observe agent code, not to be
# instantiated per-call.
_default_client: Optional["MesediClient"] = None


class MesediClient:
    """HTTP client + background shipper for the Mesedi backend.

    Thread-safety: the underlying httpx.Client is thread-safe for
    concurrent use, and the shipper's queue is thread-safe by design,
    so a single MesediClient can be safely shared across threads.
    """

    def __init__(
        self,
        api_key: str,
        base_url: str = DEFAULT_BASE_URL,
        timeout: float = DEFAULT_TIMEOUT,
        flush_interval_ms: int = 250,
        batch_size: int = 100,
        max_queue: int = 10_000,
        max_payload_bytes: int = DEFAULT_MAX_PAYLOAD_BYTES,
        shutdown_timeout: float = DEFAULT_SHUTDOWN_TIMEOUT,
        addresses_never_contain_passwords: bool = False,
        report_signer: Optional[ReportSigner] = None,
        max_request_bytes: int = DEFAULT_MAX_REQUEST_BYTES,
        wait_for_checks: bool = True,
    ):
        if not api_key:
            raise ValueError("api_key is required")
        if not api_key.startswith("mesedi_sk_"):
            # Match the backend's auth-middleware check, fail loudly on
            # the SDK side rather than letting the backend return 401 on
            # every call.
            raise ValueError(
                "api_key must start with 'mesedi_sk_' "
                "(received an obviously-malformed key)"
            )

        self.api_key = api_key
        self.base_url = base_url.rstrip("/")
        self._max_request_bytes = max_request_bytes
        # Whether a run end waits for the server's checks of the run
        # before it is answered (see configure()).
        self.wait_for_checks = wait_for_checks
        # Egress addresses: see egress._normalize_egress_destination.
        self.addresses_never_contain_passwords = addresses_never_contain_passwords
        self._http = httpx.Client(
            base_url=self.base_url,
            headers={
                "Authorization": f"Bearer {api_key}",
                "Content-Type": "application/json",
                "X-Mesedi-Schema-Version": SCHEMA_VERSION,
            },
            timeout=timeout,
        )
        self._shipper = EventShipper(
            http=self._http,
            flush_interval_ms=flush_interval_ms,
            batch_size=batch_size,
            max_queue=max_queue,
            max_payload_bytes=max_payload_bytes,
            shutdown_timeout=shutdown_timeout,
            endpoint=self.base_url,
            report_signer=report_signer,
            max_request_bytes=max_request_bytes,
            upload_wait_by_size=isinstance(timeout, _DefaultTimeout),
            wait_for_checks=wait_for_checks,
        )

    # ── context-manager sugar ─────────────────────────────────────────

    def __enter__(self) -> "MesediClient":
        return self

    def __exit__(self, *exc: Any) -> None:
        self.close()

    def close(self) -> None:
        """Shut down the shipper and close the underlying HTTP client.

        Safe to call multiple times. The shipper drains its queue for
        up to ``shutdown_timeout`` seconds; any items not yet sent by
        then are lost, and one warning says how many.
        """
        self._shipper.shutdown()
        self._http.close()

    def flush(self, timeout: float = 5.0) -> bool:
        """Block until everything submitted so far has been sent.

        Returns True if drained within ``timeout``, False otherwise.
        Primarily useful in tests and end-of-script synchronization;
        production code should rely on the atexit-registered shutdown.

        Draining is not delivery: a refused submission drains too. Call
        ``stats()`` afterwards when it matters whether the record
        actually arrived.
        """
        return self._shipper.flush(timeout=timeout)

    def stats(self):
        """What happened to everything this client submitted so far.

        Returns a ``TelemetryStats`` with ``delivered``, ``rejected``,
        ``retries_exhausted``, ``dropped_queue_full``, plus ``lost`` and
        ``complete`` conveniences. Exists because this SDK is fail-open
        by design: agents keep working when telemetry fails, which is
        right, and sessions were concluding "everything ok" over a
        record that never arrived, which is not. flush() then stats()
        answers both questions honestly.
        """
        return self._shipper.stats()

    # ── async submit (used by @wrap; default path) ────────────────────

    def submit_execution_start(self, execution: Execution) -> None:
        """Enqueue POST /executions for asynchronous dispatch."""
        self._shipper.submit_execution_start(execution)

    def submit_execution_end(self, execution: Execution) -> None:
        """Enqueue PATCH /executions/{id} for asynchronous dispatch."""
        self._shipper.submit_execution_end(execution)

    def submit_event(self, event: Event) -> None:
        """Enqueue a single Event for batched asynchronous dispatch."""
        self._shipper.submit_event(event)

    # ── sync (advanced) ───────────────────────────────────────────────

    def create_execution(self, execution: Execution) -> Dict[str, Any]:
        """POST /executions synchronously. Returns parsed JSON response.

        Bypasses the shipper. Useful for one-off scripts or when you
        need the backend's response (e.g., to inspect ``ok``). Production
        agent code should prefer ``submit_execution_start()``.
        """
        r = self._http.post("/executions", json=execution.start_payload())
        r.raise_for_status()
        return r.json()  # type: ignore[no-any-return]

    def update_execution(self, execution: Execution) -> Dict[str, Any]:
        """PATCH /executions/{id} synchronously. Returns parsed JSON.

        For a run end, the answer of a server that knows
        ``wait_for_checks`` carries ``checks_finished``: True when its
        checks of the run are done, False when they are not (they could
        not finish, or the answer was asked for as soon as the run was
        saved, with ``wait_for_checks=False``). An older server leaves
        the key out. When a run end that waited is answered False, one
        info line on the ``mesedi.shipper`` logger says so as well.
        """
        r = self._http.patch(
            f"/executions/{execution.execution_id}",
            json=execution.end_payload(),
            headers=(
                RUN_END_NO_WAIT_HEADERS
                if is_run_end(execution.status) and not self.wait_for_checks
                else None
            ),
        )
        r.raise_for_status()
        if is_run_end(execution.status) and self.wait_for_checks:
            note_checks_not_finished(r, update_execution_description(execution.execution_id))
        return r.json()  # type: ignore[no-any-return]

    def send_events(self, events: List[Event]) -> Dict[str, Any]:
        """POST /events synchronously as a JSON array. Empty list is a no-op.

        A list over the request limit (``max_request_bytes``, 8 MB by
        default) is sent as several uploads, in order, and their replies
        are added together. If one fails, the error is raised and the
        uploads before it have already been delivered.
        """
        if not events:
            return {"ok": True, "accepted": 0, "rejected": 0}
        total: Dict[str, Any] = {"ok": True, "accepted": 0, "rejected": 0}
        refused: List[Any] = []
        for _, body in encode_event_batches([e.to_dict() for e in events], self._max_request_bytes):
            r = self._http.post("/events", content=body)
            r.raise_for_status()
            part = r.json()
            total["ok"] = total["ok"] and part.get("ok", True) is not False
            total["accepted"] += int(part.get("accepted", 0))
            total["rejected"] += int(part.get("rejected", 0))
            refused.extend(part.get("refused") or [])
        if refused:
            total["refused"] = refused
        return total


def configure(
    api_key: Optional[str] = None,
    base_url: Optional[str] = None,
    timeout: float = DEFAULT_TIMEOUT,
    flush_interval_ms: int = 250,
    batch_size: int = 100,
    shutdown_timeout: float = DEFAULT_SHUTDOWN_TIMEOUT,
    addresses_never_contain_passwords: Optional[bool] = None,
    report_signer: Optional[ReportSigner] = None,
    max_request_bytes: int = DEFAULT_MAX_REQUEST_BYTES,
    wait_for_checks: Optional[bool] = None,
) -> MesediClient:
    """Configure the module-level default client.

    Environment-variable fallbacks:
      - api_key  ← MESEDI_API_KEY
      - base_url ← MESEDI_BASE_URL (defaults to ``https://api.mesedi.ai``)

    Calling configure() again replaces the previous default client; the
    previous client's shipper is shut down (with flush) before
    replacement.

    ``timeout`` is how many seconds each request waits for the server
    (default 10). With the default, an event upload waits 10 seconds plus
    8 seconds per MB of the upload before compression, because the
    server checks every byte for secrets and planted instructions before
    it answers; a timeout you pass is used exactly as given.

    ``shutdown_timeout`` is how many seconds the process waits at exit
    for telemetry not yet delivered (default 5). Telemetry never holds
    your program open longer than that; anything still undelivered is
    reported in one warning naming the count and the backend.

    ``addresses_never_contain_passwords`` (default False, or
    MESEDI_ADDRESSES_NEVER_CONTAIN_PASSWORDS=1): an egress address with
    a host, an all-digit port and a later '@' ("host:8080/a@b") cannot
    be told apart from one carrying a numeric password, so it is
    recorded as "unreadable". Set this only if your addresses never
    carry passwords, and the host and port are recorded instead.

    Every report is chained to the one sent before it in the same run,
    so the backend can tell when one was removed, changed or slipped in
    after sending. ``report_signer`` (optional) also signs each report:
    a callable taking the report's 32-byte fingerprint and returning
    ``(key_id, ed25519_signature)``, for example
    ``mesedi.ed25519_signer(key_id, private_key)``. Use it only
    in a reporting process the agent cannot reach, and register the
    public key in the dashboard. A run with one signed report is a
    signed run: the backend refuses unsigned reports for it.

    ``max_request_bytes`` (default 8 MB) is the largest event upload;
    a larger batch is sent as several, in order. Match it to a project
    that lowered its ``requests.body_limit_mb`` setting.

    ``wait_for_checks`` (default True, or MESEDI_WAIT_FOR_CHECKS=0 to
    turn it off): the server answers the end of a run after its checks
    of that run, and the SDK waits for that answer. The answer says
    whether the checks finished (``"checks_finished"``); when it says
    they did not, the SDK logs one info line, the server goes on with
    the checks afterwards, and the run's detail shows its checks as
    not finished until they are done. On a very long run the checks
    can take longer than ``timeout``. Pass False and the SDK asks for
    the answer as soon as the run is saved; the server goes on with
    the checks after that answer. Needs a server that knows the
    request (it sends ``Prefer: respond-async`` on run ends only); an
    older server answers after its checks, as before.
    """
    global _default_client

    if api_key is None:
        api_key = os.environ.get("MESEDI_API_KEY")
    if not api_key:
        raise RuntimeError(
            "Mesedi API key not provided. Pass api_key=... to "
            "mesedi.configure() or set MESEDI_API_KEY in the environment."
        )

    if base_url is None:
        base_url = os.environ.get("MESEDI_BASE_URL", DEFAULT_BASE_URL)

    # Cleanly close any previous default client before replacing it.
    if _default_client is not None:
        try:
            _default_client.close()
        except Exception:
            pass

    if addresses_never_contain_passwords is None:
        addresses_never_contain_passwords = (
            os.environ.get("MESEDI_ADDRESSES_NEVER_CONTAIN_PASSWORDS", "").strip().lower()
            in ("1", "true", "yes")
        )

    if wait_for_checks is None:
        wait_for_checks = (
            os.environ.get("MESEDI_WAIT_FOR_CHECKS", "").strip().lower()
            not in ("0", "false", "no")
        )

    _default_client = MesediClient(
        api_key=api_key,
        base_url=base_url,
        timeout=timeout,
        flush_interval_ms=flush_interval_ms,
        batch_size=batch_size,
        shutdown_timeout=shutdown_timeout,
        addresses_never_contain_passwords=addresses_never_contain_passwords,
        report_signer=report_signer,
        max_request_bytes=max_request_bytes,
        wait_for_checks=wait_for_checks,
    )
    return _default_client


def get_client() -> MesediClient:
    """Return the module-level default client.

    If not yet configured, tries to auto-configure from MESEDI_API_KEY in
    the environment. Raises RuntimeError if no api_key is available.
    """
    if _default_client is None:
        env_key = os.environ.get("MESEDI_API_KEY")
        if env_key:
            return configure()
        raise RuntimeError(
            "Mesedi is not configured. Call mesedi.configure(api_key=...) "
            "or set MESEDI_API_KEY in the environment before using @mesedi.wrap."
        )
    return _default_client


def flush(timeout: float = 5.0) -> bool:
    """Module-level helper: flush the default client.

    Convenience wrapper for ``mesedi.get_client().flush(timeout)``. Useful
    when you want a one-liner at the end of a script to ensure all
    observations have landed before exit. Draining is not delivery; pair
    with ``mesedi.stats()`` when that distinction matters.
    """
    return get_client().flush(timeout=timeout)


def stats():
    """Module-level helper: delivery accounting for the default client.

    Convenience wrapper for ``mesedi.get_client().stats()``. The
    end-of-script pair is:

        mesedi.flush(timeout=5.0)
        assert mesedi.stats().complete, "telemetry did not fully arrive"
    """
    return get_client().stats()
