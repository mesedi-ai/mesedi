"""
Background event shipper, async, ordered, retry-on-transient-failure.

The shipper owns a single daemon thread that pulls items from a thread-
safe queue and dispatches them to the Mesedi backend. Items come in
three flavors:

  - ``create_execution``: POST /executions
  - ``update_execution``: PATCH /executions/{id}
  - ``event``:            buffered and POSTed as a JSON array when the
                          batch fills or a flush interval elapses

**Ordering guarantee.** Items are processed in FIFO order. To preserve
the invariant that PATCH /executions/{id} never arrives before its
corresponding POST /executions (which would 404 on the backend), any
events pending in the batch are flushed whenever a non-event item is
about to be dispatched. This means a worst-case "fire 100 events then
a PATCH" produces 2 HTTP calls (one batched events, one PATCH); a
best-case "fire 100 events" produces 1 HTTP call.

**Retry.** Transient failures (network errors, 5xx, 408) retry up to 3 times
with exponential backoff (0.1s, 0.5s, 2.0s). Permanent failures (4xx)
drop the item with a warning log, retrying a malformed request never
helps.

**Shutdown.** ``atexit`` registers a shutdown handler that flushes the
queue with a timeout (default 5s). Daemon thread would otherwise die
with the interpreter if the shutdown handler doesn't run (e.g., kill -9,
unhandled crash before atexit can fire), at that point unflushed events
are lost. In normal operation, queue-to-flush latency is single-digit
milliseconds, so the loss window is small.

**Backpressure.** The queue is bounded (default 10,000 items). When
full, new submissions silently drop with a periodic warning log. Better
to drop a few events than to leak unbounded memory on a backend outage.
"""

from __future__ import annotations

import atexit
import json
import logging
import queue
import threading
import time
from dataclasses import dataclass
from typing import Any, Dict, List, Optional, Tuple, Union

import httpx

from mesedi._compress import maybe_compress
from mesedi._chain import ReportChainer, ReportSigner
from mesedi._redact import redact_payload
from mesedi._truncate import DEFAULT_MAX_PAYLOAD_BYTES, maybe_truncate
from mesedi.events import Event, Execution, is_run_end


# The longest a 429's Retry-After is honoured, per attempt.
_MAX_RETRY_AFTER_SECONDS = 30.0

# The largest request body the backend accepts by default, measured
# after decompression. A project can change its own limit with the
# requests.body_limit_mb setting; set max_request_bytes to match a
# lower one. Event uploads are split to stay under it.
DEFAULT_MAX_REQUEST_BYTES = 8 * 1024 * 1024

# How long to wait for the server's answer to an upload, by its size.
# The server checks every byte of an upload for secrets and planted
# instructions before it answers, and a large upload of prompt text
# takes about 3 seconds per MB on a fast machine (an 8 MB upload took
# about 25 seconds). Until 0.14.2 the SDK waited a flat 10 seconds, gave
# up on such an upload, sent it again the same way and dropped it after
# four tries. With the default timeout the wait is now 10 seconds plus 8
# seconds per MB sent, measured before compression (what the server
# checks), about 74 seconds for 8 MB. A timeout passed to
# mesedi.configure() is used exactly as given.
UPLOAD_WAIT_BASE_SECONDS = 10.0
UPLOAD_WAIT_SECONDS_PER_MB = 8.0

# The header that tells the server how many seconds a send waits for
# its answer (see the server's scan_lane_wait.go).
WAIT_HEADER = "X-Mesedi-Wait-Seconds"

# The server answers a run end after its checks of the run finish. A
# run end sent with this header is answered as soon as the run is
# saved, and the checks finish on the server afterwards. Sent only
# when the client was configured with wait_for_checks=False, and only
# on a run end. A server from before the header ignores it and answers
# after its checks, as it always did.
RUN_END_NO_WAIT_HEADERS = {"Prefer": "respond-async"}


def upload_wait_seconds(n_bytes: int) -> float:
    """Seconds to wait for the answer to an upload of n_bytes."""
    return UPLOAD_WAIT_BASE_SECONDS + UPLOAD_WAIT_SECONDS_PER_MB * n_bytes / (1024 * 1024)


def encode_event_batches(dicts: List[Any], max_request_bytes: int) -> List[Tuple[int, bytes]]:
    """Encode events as JSON array bodies of at most max_request_bytes
    each, in their original order, as (event count, body) pairs.

    Each body is byte for byte what json.dumps of that slice of the list
    gives with compact separators. An event too large for any body is
    sent alone, so the backend's refusal names it rather than the SDK
    dropping it unseen. max_request_bytes of 0 or less sends one body.
    """
    parts = [json.dumps(d, separators=(",", ":")).encode("utf-8") for d in dicts]
    out: List[Tuple[int, bytes]] = []
    current: List[bytes] = []
    size = 2  # the brackets
    for part in parts:
        grow = len(part) + (1 if current else 0)  # a comma after the first
        if current and max_request_bytes > 0 and size + grow > max_request_bytes:
            out.append((len(current), b"[" + b",".join(current) + b"]"))
            current, size, grow = [], 2, len(part)
        current.append(part)
        size += grow
    if current:
        out.append((len(current), b"[" + b",".join(current) + b"]"))
    return out


def _refusals(r: Any) -> list:
    """The reports Mesedi refused inside an accepted submission, as the
    backend names them (``refused``: event_id and reason each). Empty for
    a reply without them, including every backend before batch 9."""
    try:
        body = r.json()
    except Exception:
        return []
    refused = body.get("refused") if isinstance(body, dict) else None
    return [x for x in refused if isinstance(x, dict)] if isinstance(refused, list) else []


# What log lines call the request that updates a run. The run's id
# follows it.
_UPDATE_EXECUTION = "update_execution"


def update_execution_description(execution_id: str) -> str:
    """The words a log line uses for the update of one run: the
    request's name, then the run's id. The background send and the
    synchronous call both take them from here, so their log lines
    read alike."""
    return f"{_UPDATE_EXECUTION} {execution_id}"


def note_checks_not_finished(r: Any, description: str) -> None:
    """Say, once and at info level, that the run a waited run end
    saved has not been checked to the end yet.

    Called with the server's answer to a run end the SDK waited for.
    Logs only when that answer says ``"checks_finished": false``: the
    server's checks had not finished when it answered, and it goes on
    with them afterwards. Nothing is logged for ``true``, for an answer
    without the key (a server from before it) or for one that is not
    JSON."""
    try:
        body = r.json()
    except Exception:
        return
    if isinstance(body, dict) and body.get("checks_finished") is False:
        logger.info(
            "mesedi: %s: the run was saved, and the server's checks of it had not "
            "finished when the server answered. The server goes on with them "
            "afterwards; until they finish, the run's detail shows its checks as "
            "not finished.",
            description,
        )


def _retry_after_seconds(r: Any) -> float:
    """The Retry-After header in seconds, 0 when absent or unreadable."""
    try:
        return max(0.0, float(r.headers.get("Retry-After", "0")))
    except (TypeError, ValueError):
        return 0.0


@dataclass(frozen=True)
class TelemetryStats:
    """A snapshot of what happened to everything this client submitted.

    ``flush()`` answers "did the outgoing queue drain", and that answer
    is True even when every submission was refused: this SDK is
    deliberately fail-open, so a rejected batch is logged once and the
    agent carries on. That is the right behaviour for the agent and the
    wrong thing to mistake for delivery. Read this after flushing when
    it matters whether the record actually arrived.

    Units are HTTP submissions, not individual events. A rejected batch
    of 7 events counts once here; the log line it produced says how many
    events it carried. The one exception is ``refused_reports``: reports
    inside an accepted submission that Mesedi refused one by one (a
    signature by a revoked key, for example), counted as reports, from
    version 0.11.0 and a backend that names them.
    """

    delivered: int          # submissions the backend accepted
    rejected: int           # refused with a 4xx; never retried
    retries_exhausted: int  # gave up after transient failures
    dropped_queue_full: int # never left this process
    refused_reports: int = 0  # reports Mesedi refused inside accepted submissions

    @property
    def lost(self) -> int:
        """Submissions that did not reach the backend, for any reason."""
        return self.rejected + self.retries_exhausted + self.dropped_queue_full

    @property
    def complete(self) -> bool:
        """True when nothing submitted so far has been lost or refused."""
        return self.lost == 0 and self.refused_reports == 0

logger = logging.getLogger("mesedi.shipper")


@dataclass
class _Item:
    """Internal envelope flowing through the shipper queue.

    The ``body`` field type depends on ``kind``:
      - ``create_execution`` / ``update_execution`` → Execution
      - ``event`` → Event
      - ``barrier`` → threading.Event (signaled when the shipper has
        drained everything queued before this item; used by flush())
    """

    kind: str
    body: Any  # Execution | Event | threading.Event


class EventShipper:
    """Background async shipper for backend events and executions.

    One shipper per MesediClient. Owns one daemon thread. Thread-safe
    for concurrent ``submit_*()`` calls from any number of producer
    threads.
    """

    def __init__(
        self,
        http: httpx.Client,
        flush_interval_ms: int = 250,
        batch_size: int = 100,
        max_queue: int = 10_000,
        max_retries: int = 3,
        max_payload_bytes: int = DEFAULT_MAX_PAYLOAD_BYTES,
        shutdown_timeout: float = 5.0,
        endpoint: str = "",
        max_request_bytes: int = DEFAULT_MAX_REQUEST_BYTES,
        report_signer: Optional[ReportSigner] = None,
        upload_wait_by_size: bool = False,
        wait_for_checks: bool = True,
    ):
        self._http = http
        # False when the caller asked not to wait for the server's
        # checks at the end of a run (see RUN_END_NO_WAIT_HEADERS).
        self._wait_for_checks = wait_for_checks
        # True when the caller kept the default timeout: then an upload
        # waits for its answer by its size (upload_wait_seconds). A
        # timeout the caller chose is used exactly as given.
        self._upload_wait_by_size = upload_wait_by_size
        # Report chaining (and signing, when a signer is configured),
        # applied in this shipper's worker thread as each event leaves
        # the queue, in send order. See _chain.py.
        self._chainer = ReportChainer(report_signer)
        # How long shutdown() waits for undelivered items at exit, and
        # where they were going, so the exit warning can say both.
        self._shutdown_timeout = shutdown_timeout
        self._endpoint = endpoint
        # Items taken off the queue but not yet resolved: the events
        # batch being built, and the items of the send in progress.
        # Read by shutdown() to count what an exit leaves behind.
        self._pending_events: List[Event] = []
        self._inflight = 0
        self._flush_interval = flush_interval_ms / 1000.0
        self._batch_size = batch_size
        self._max_queue = max_queue
        self._max_retries = max_retries
        # per-event payload cap. Zero or negative disables
        # truncation entirely; positive caps the serialized byte
        # count of each event's payload field before it joins the
        # queue. Applied at submit_event time so the queue stays
        # bounded even when a customer submits a multi-MB event.
        self._max_payload_bytes = max_payload_bytes
        # The largest event upload, measured before compression as the
        # backend measures it after decompression. A batch over it is
        # sent as several uploads, in order. Zero or negative: one.
        self._max_request_bytes = max_request_bytes

        self._queue: "queue.Queue[_Item]" = queue.Queue(maxsize=max_queue)
        self._stop = threading.Event()

        # Delivery accounting. Until 2026-09-08 only queue-full drops
        # were counted; a permanent 4xx rejection and a retry-exhausted
        # send were each logged once and then counted nowhere, so no
        # caller could learn that telemetry was lost. flush() answers
        # "did the queue drain", which is true even when every single
        # submission was refused, and a session whose whole record
        # bounced off a 401 reported clean. These counters exist so
        # stats() can answer the question flush() does not.
        #
        # Units are HTTP submissions, not events: a rejected batch of
        # 7 events counts once. Counted from the single shipper thread
        # except _dropped_count, which producer threads bump; that has
        # always been a bare int and stays one, consistent with it.
        self._dropped_count = 0    # queue full at submit time
        self._delivered_count = 0  # 2xx/3xx responses
        self._rejected_count = 0   # permanent 4xx, never retried
        self._exhausted_count = 0  # gave up after max_retries
        self._refused_reports = 0  # reports refused inside accepted batches

        self._thread = threading.Thread(
            target=self._run,
            name="mesedi-shipper",
            daemon=True,
        )
        self._thread.start()
        atexit.register(self.shutdown)

    def _note_refused_reports(self, r: Any, description: str) -> None:
        """Count and warn about reports Mesedi refused in an accepted
        submission. Until 0.11.0 a reply of 200 with rejected reports was
        counted as delivered and nothing was said, so after a signing key
        was revoked every report vanished in silence (the outside review's
        round 4b). One warning per submission: the count and the first
        reason, which is what the process sending reports can act on."""
        refused = _refusals(r)
        if not refused:
            return
        self._refused_reports += len(refused)
        first = refused[0]
        logger.warning(
            "mesedi: %s: Mesedi refused %d report(s); first %s: %s",
            description,
            len(refused),
            first.get("event_id", "?"),
            first.get("reason", "no reason given"),
        )

    # ── producer-side API ────────────────────────────────────────────

    def submit_execution_start(self, execution: Execution) -> None:
        self._submit(_Item(kind="create_execution", body=execution))

    def submit_execution_end(self, execution: Execution) -> None:
        self._submit(_Item(kind="update_execution", body=execution))

    def submit_event(self, event: Event) -> None:
        # Apply the per-event payload cap BEFORE the event
        # enters the queue. Truncating here keeps the queue's memory
        # footprint bounded even when a customer accidentally
        # captures a multi-MB blob; downstream retries reuse the
        # already-trimmed payload instead of re-running truncation
        # on every attempt.
        if self._max_payload_bytes > 0:
            # Secrets out first: a cut could leave part of a secret too
            # short for its rule to match (outside review round 5, N13).
            event.payload = maybe_truncate(
                redact_payload(event.event_type, event.payload), self._max_payload_bytes
            )
        self._submit(_Item(kind="event", body=event))

    def _submit(self, item: _Item) -> None:
        try:
            self._queue.put_nowait(item)
        except queue.Full:
            self._dropped_count += 1
            # Log only the first drop and every 100th drop afterward, to
            # avoid log-spam under sustained pressure.
            if self._dropped_count == 1 or self._dropped_count % 100 == 0:
                logger.warning(
                    "mesedi: shipper queue full, dropped %d items so far",
                    self._dropped_count,
                )

    def stats(self) -> TelemetryStats:
        """Snapshot of delivery accounting. See TelemetryStats."""
        return TelemetryStats(
            delivered=self._delivered_count,
            rejected=self._rejected_count,
            retries_exhausted=self._exhausted_count,
            dropped_queue_full=self._dropped_count,
            refused_reports=self._refused_reports,
        )

    def flush(self, timeout: float = 5.0) -> bool:
        """Block until the shipper has drained everything queued so far.

        Inserts a barrier item; returns True if the barrier was reached
        within ``timeout`` seconds, False otherwise. Useful in tests and
        before-exit synchronization where you want to ensure events have
        actually landed at the backend before the caller proceeds.
        """
        signal = threading.Event()
        try:
            self._queue.put_nowait(_Item(kind="barrier", body=signal))
        except queue.Full:
            return False
        return signal.wait(timeout=timeout)

    # ── shutdown ──────────────────────────────────────────────────────

    def shutdown(self, timeout: Optional[float] = None) -> None:
        """Stop the worker thread; flush remaining items with timeout.

        ``timeout`` defaults to the ``shutdown_timeout`` the client was
        configured with (5 seconds unless changed). Safe to call
        multiple times. Registered with ``atexit`` at construction
        time, so an explicit call is normally unnecessary, but explicit
        ``client.close()`` will trigger this immediately rather than
        waiting for interpreter shutdown.

        If items are still undelivered when the wait ends, one warning
        says how many and where they were going. Until 2026-11-15 an
        exit against a backend that accepted connections but never
        answered lost everything without a word (outside review
        the outside review of 2026-11-15).
        """
        if self._stop.is_set():
            return
        self._stop.set()
        wait = self._shutdown_timeout if timeout is None else timeout
        # The worker may be blocked on queue.get() with a timeout up to
        # flush_interval, or mid-retry on a slow backend; join() waits
        # at most ``wait`` and the daemon thread dies with the process.
        self._thread.join(timeout=wait)
        if self._thread.is_alive():
            left = self.undelivered()
            if left:
                logger.warning(
                    "mesedi: %d item(s) were not delivered to %s before exit: "
                    "the backend did not answer within %.1fs. Pass a larger "
                    "shutdown_timeout to mesedi.configure() to wait longer.",
                    left,
                    self._endpoint or "the Mesedi backend",
                    wait,
                )

    def undelivered(self) -> int:
        """Items submitted but not yet delivered, rejected or given up on:
        still queued, waiting in the events batch, or in the send in
        progress. Barriers are not items."""
        with self._queue.mutex:
            queued = sum(1 for i in self._queue.queue if i.kind != "barrier")
        return queued + len(self._pending_events) + self._inflight

    # ── worker thread ─────────────────────────────────────────────────

    def _run(self) -> None:
        """Main loop: drain queue, batch events, dispatch."""
        last_flush = time.monotonic()

        while True:
            # Termination condition: stop flag is set AND queue is empty.
            # We do NOT stop the instant stop_set is true, we keep
            # draining whatever is already queued, so an explicit
            # shutdown() doesn't drop in-flight work.
            if self._stop.is_set() and self._queue.empty():
                break

            timeout = max(
                0.0,
                self._flush_interval - (time.monotonic() - last_flush),
            )
            try:
                item = self._queue.get(timeout=timeout)
            except queue.Empty:
                # Time-based flush window elapsed; flush any pending events.
                if self._pending_events:
                    batch, self._pending_events = self._pending_events, []
                    self._send_events(batch)
                last_flush = time.monotonic()
                continue

            if item.kind == "event":
                assert isinstance(item.body, Event)
                self._chainer.chain(item.body)
                self._pending_events.append(item.body)
                if len(self._pending_events) >= self._batch_size:
                    batch, self._pending_events = self._pending_events, []
                    self._send_events(batch)
                    last_flush = time.monotonic()
            elif item.kind == "barrier":
                # Flush any pending events FIRST so the barrier represents
                # "everything submitted before me is done".
                if self._pending_events:
                    batch, self._pending_events = self._pending_events, []
                    self._send_events(batch)
                    last_flush = time.monotonic()
                assert isinstance(item.body, threading.Event)
                item.body.set()
            else:
                # Non-event item, flush pending events FIRST to preserve
                # ordering (a PATCH must not arrive before its preceding
                # events for the same execution).
                if self._pending_events:
                    batch, self._pending_events = self._pending_events, []
                    self._send_events(batch)
                    last_flush = time.monotonic()

                assert isinstance(item.body, Execution)
                if item.kind == "create_execution":
                    self._send_create_execution(item.body)
                elif item.kind == "update_execution":
                    # The run's declared end, so a run whose last reports
                    # go missing is caught; every earlier event of the
                    # run has already been chained, in send order.
                    item.body.report_chain_end = self._chainer.end(item.body.execution_id)
                    self._send_update_execution(item.body)
                else:
                    logger.warning("mesedi: unknown item kind %r", item.kind)

        # Final flush on shutdown.
        if self._pending_events:
            batch, self._pending_events = self._pending_events, []
            self._send_events(batch)

    # ── dispatchers with retry ────────────────────────────────────────

    def _send_create_execution(self, execution: Execution) -> None:
        self._inflight = 1
        self._send_with_retry(
            method="POST",
            url="/executions",
            json_body=execution.start_payload(),
            description=f"create_execution {execution.execution_id}",
        )
        self._inflight = 0

    def _send_update_execution(self, execution: Execution) -> None:
        self._inflight = 1
        run_end = is_run_end(execution.status)
        self._send_with_retry(
            method="PATCH",
            url=f"/executions/{execution.execution_id}",
            json_body=execution.end_payload(),
            description=update_execution_description(execution.execution_id),
            run_end=run_end,
            more_headers=(
                RUN_END_NO_WAIT_HEADERS if run_end and not self._wait_for_checks else None
            ),
        )
        self._inflight = 0

    def _send_events(self, events: List[Event]) -> None:
        # Split by size so a batch never passes the backend's request
        # limit; each upload is counted on its own in stats(), as every
        # submission is. In-flight counts every event not yet resolved.
        uploads = encode_event_batches([e.to_dict() for e in events], self._max_request_bytes)
        remaining = len(events)
        for count, body in uploads:
            self._inflight = remaining
            self._send_with_retry(
                method="POST",
                url="/events",
                json_body=None,
                description=f"send_events batch of {count}",
                serialized=body,
            )
            remaining -= count
        self._inflight = 0

    def _send_with_retry(
        self,
        method: str,
        url: str,
        json_body: Any,
        description: str,
        serialized: Optional[bytes] = None,
        run_end: bool = False,
        more_headers: Optional[Dict[str, str]] = None,
    ) -> None:
        """Issue one HTTP call with up-to-3 retries on transient failure.

        Serializes the JSON body manually so we can opportunistically
        compress it with zstd before handing it to httpx. Bodies below
        the compression threshold ship uncompressed; bodies at or above
        carry a ``Content-Encoding: zstd`` header the backend
        middleware decompresses transparently. Backend without that
        middleware (pre-v0.3.0 backends) would reject compressed
        bodies, so this SDK release pairs with the matching backend.

        Returns silently on success or on permanent failure (4xx); logs
        a warning on permanent failure or exhausted retries.

        ``run_end`` marks the message that ends a run. When every
        attempt at one was sent and then went unanswered for the whole
        wait, the warning says that, and not that the send failed: the
        server answers a run end only after its checks of the run, so
        on a very long run it may have saved the run and still be
        checking it. And when a run end the SDK waited for is answered
        with ``"checks_finished": false``, one info line says so
        (note_checks_not_finished). ``more_headers`` are added to the
        request.
        """
        # JSON-serialize once, outside the retry loop, so retries do not
        # repeat the compression cost.
        # A caller that has already encoded the body passes it in.
        if serialized is None:
            serialized = json.dumps(json_body, separators=(",", ":")).encode("utf-8")
        body, extra_headers = maybe_compress(serialized)
        headers = {"Content-Type": "application/json", **extra_headers, **(more_headers or {})}

        # With the default timeout, wait for the answer as long as the
        # server may take to check this upload. A timeout the caller
        # chose is left exactly as it is.
        timeout: Any = httpx.USE_CLIENT_DEFAULT
        configured = self._http.timeout
        wait = configured.read
        if self._upload_wait_by_size:
            wait = max(configured.read or 0.0, upload_wait_seconds(len(serialized)))
            timeout = httpx.Timeout(
                connect=configured.connect,
                read=wait,
                write=configured.write,
                pool=configured.pool,
            )
        # Tell the server how long this send waits for its answer, so
        # an upload queued behind the project's earlier uploads is
        # answered "busy, try again" (429, retried below) rather than
        # checked after this send has given up. No timeout, no header.
        if wait:
            headers[WAIT_HEADER] = f"{wait:g}"
        answer_wait = wait

        backoffs = [0.1, 0.5, 2.0]
        last_err: Any = None
        # Attempts that were sent and then got no answer within the wait.
        unanswered = 0
        for attempt in range(self._max_retries + 1):
            try:
                r = self._http.request(method, url, content=body, headers=headers, timeout=timeout)
                if r.status_code < 400:
                    self._delivered_count += 1
                    self._note_refused_reports(r, description)
                    if run_end and self._wait_for_checks:
                        note_checks_not_finished(r, description)
                    return  # success
                if r.status_code == 429:
                    # Rate limited: temporary, not a rejection. Until
                    # 0.10.0 a 429 was dropped as permanent, losing the
                    # batch and, with report chaining, breaking the run's
                    # chain. Wait as the server asks, capped, and retry
                    # within the same budget. This runs in the shipper
                    # thread, never on the agent's own calls.
                    last_err = "HTTP 429"
                    if attempt < self._max_retries:
                        wait = min(_retry_after_seconds(r), _MAX_RETRY_AFTER_SECONDS)
                        if wait > backoffs[attempt]:
                            time.sleep(wait - backoffs[attempt])
                elif r.status_code == 408:
                    # The body arrived slower than the server's upload
                    # speed floor. Temporary, like a network error: the
                    # next attempt may be faster. Until 0.14.2 it was
                    # dropped as a permanent rejection.
                    last_err = "HTTP 408"
                elif 400 <= r.status_code < 500:
                    # Permanent failure: retrying won't help.
                    self._rejected_count += 1
                    logger.warning(
                        "mesedi: %s rejected with %d: %s",
                        description,
                        r.status_code,
                        r.text[:200],
                    )
                    return
                # 5xx, transient, retry.
                last_err = f"HTTP {r.status_code}"
            except httpx.ReadTimeout as exc:
                # The request went out and no answer came within the wait.
                unanswered += 1
                last_err = exc
            except Exception as exc:
                last_err = exc

            if attempt < self._max_retries:
                time.sleep(backoffs[attempt])

        self._exhausted_count += 1
        attempts = self._max_retries + 1
        if run_end and unanswered == attempts:
            # Not a failed send. Until 0.15.0 this case was reported as
            # "failed after 4 attempts: timed out" even when the server
            # had saved the run and answered each attempt, too late to
            # be heard.
            logger.warning(
                "mesedi: %s: the run end was sent, and the server had not answered "
                "within the wait (%d attempts of %gs each). The run may already be "
                "saved and still being checked. %s",
                description,
                attempts,
                answer_wait or 0.0,
                (
                    "To not wait for the checks, pass wait_for_checks=False to "
                    "mesedi.configure()."
                    if self._wait_for_checks
                    else "wait_for_checks is already off; a server from before that "
                    "option answers only after its checks."
                ),
            )
            return
        logger.warning(
            "mesedi: %s failed after %d attempts: %s",
            description,
            attempts,
            last_err,
        )
