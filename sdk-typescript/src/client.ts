/**
 * MesediClient, HTTP client + async event shipper for Node.
 *
 * Zero runtime dependencies: uses Node's `http`/`https` for the
 * shipper (see _transport.ts for why not fetch), `AsyncLocalStorage`
 * for async context (in wrap()/tool()), and
 * `node:zlib` for opt-in gzip compression of request bodies above 1
 * KB. Below the threshold requests ship uncompressed exactly as
 * v0.2.0 did. No background threads (Node doesn't have them in the
 * Python sense); instead a `setInterval` timer drains the queue
 * periodically, and a `process.once("beforeExit")` handler flushes any
 * remaining items at shutdown, waiting at most `shutdownTimeoutMs`.
 *
 * Why gzip (and why the Python SDK uses zstd): JavaScript zstd
 * encoders are heavy (WASM, ~750 KB, async init) and would break
 * this SDK's tiny-install posture. Node ships gzip synchronously in
 * its standard library, so gzip lets us compress with no new
 * dependency and zero install-size cost. The backend accepts both
 * encodings through the same middleware path.
 *
 * Auth: bearer token (`mesedi_sk_...`). Wire-format version pinned
 * at "1" today; future breaking changes bump SCHEMA_VERSION and the
 * backend tightens enforcement.
 *
 * Fail-open: every observation HTTP call wraps its promise in a
 * try/catch, backend errors are logged via console.warn (configurable
 * via a logger injection in a future polish slice) but NEVER bubble
 * back to the wrapped agent code. Compression also fails open: if
 * the encoder throws, the body ships uncompressed instead.
 */

import { redactPayload } from "./redact.js";
import { NoAnswerError, sendUnref } from "./_transport.js";
import { ReportChainer, type ReportSigner } from "./chain.js";
import { maybeCompress } from "./compress.js";
import { DEFAULT_MAX_PAYLOAD_BYTES, maybeTruncate } from "./truncate.js";
import {
  Event,
  Execution,
  eventToWire,
  executionEndPayload,
  executionStartPayload,
  isRunEnd,
} from "./events.js";

export const DEFAULT_BASE_URL = "https://api.mesedi.ai";
export const DEFAULT_TIMEOUT_MS = 10_000;

/**
 * How long to wait for the server's answer to an upload, by its size.
 * The server checks every byte of an upload for secrets and planted
 * instructions before it answers, and a large upload of prompt text
 * takes about 3 seconds per MB on a fast machine (an 8 MB upload took
 * about 25 seconds). Until 0.16.2 the SDK waited a flat 10 seconds,
 * gave up on such an upload, sent it again the same way and dropped it
 * after four tries. The wait is now 10 seconds plus 8 seconds per MB
 * sent with the default timeout, measured before compression (what the
 * server checks), about 74 seconds for 8 MB. A `timeoutMs` passed to
 * configure() is used exactly as given.
 */
export const UPLOAD_WAIT_BASE_MS = 10_000;
export const UPLOAD_WAIT_MS_PER_MB = 8_000;

export function uploadWaitMs(nBytes: number): number {
  return UPLOAD_WAIT_BASE_MS + (UPLOAD_WAIT_MS_PER_MB * nBytes) / (1024 * 1024);
}
/**
 * How long the process waits at exit for undelivered telemetry. Bounded
 * so a Mesedi outage never holds the host program open; configurable so
 * a caller who prefers delivery to a fast exit can wait longer.
 */
export const DEFAULT_SHUTDOWN_TIMEOUT_MS = 5_000;
export const SCHEMA_VERSION = "1";
/**
 * The largest request body the backend accepts by default, measured
 * after decompression. A project can change its own limit with the
 * requests.body_limit_mb setting; set maxRequestBytes to match a lower
 * one. Event uploads are split to stay under it.
 */
export const DEFAULT_MAX_REQUEST_BYTES = 8 * 1024 * 1024;

/**
 * The server answers a run end after its checks of the run finish. A
 * run end sent with this header is answered as soon as the run is
 * saved, and the checks finish on the server afterwards. Sent only
 * when the client was configured with `waitForChecks: false`, and only
 * on a run end. A server from before the header ignores it and answers
 * after its checks, as it always did.
 */
export const RUN_END_NO_WAIT_HEADERS: Readonly<Record<string, string>> = { Prefer: "respond-async" };

/**
 * Encode events as JSON array bodies of at most maxRequestBytes each,
 * in their original order. Each body is byte for byte what
 * JSON.stringify gives for that slice of the list. An event too large
 * for any body is sent alone, so the backend's refusal names it rather
 * than the SDK dropping it unseen. maxRequestBytes of 0 or less sends
 * one body. Mirrors the Python SDK's encode_event_batches.
 */
export function encodeEventBatches(
  items: readonly unknown[],
  maxRequestBytes: number,
): Array<{ count: number; body: Uint8Array }> {
  const enc = new TextEncoder();
  const out: Array<{ count: number; body: Uint8Array }> = [];
  let current: Uint8Array[] = [];
  let size = 2; // the brackets
  const close = (): void => {
    const body = new Uint8Array(size);
    let at = 0;
    body[at++] = 0x5b; // [
    current.forEach((part, i) => {
      if (i > 0) body[at++] = 0x2c; // ,
      body.set(part, at);
      at += part.length;
    });
    body[at] = 0x5d; // ]
    out.push({ count: current.length, body });
  };
  for (const item of items) {
    const part = enc.encode(JSON.stringify(item));
    let grow = part.length + (current.length > 0 ? 1 : 0); // a comma after the first
    if (current.length > 0 && maxRequestBytes > 0 && size + grow > maxRequestBytes) {
      close();
      current = [];
      size = 2;
      grow = part.length;
    }
    current.push(part);
    size += grow;
  }
  if (current.length > 0) close();
  return out;
}

/**
 * A snapshot of what happened to everything a client submitted.
 * Mirrors the Python SDK's TelemetryStats. Units are HTTP submissions,
 * not individual events; a rejected batch of 7 events counts once.
 */
export interface TelemetryStats {
  /** Submissions the backend accepted. */
  delivered: number;
  /** Refused with a 4xx; never retried. */
  rejected: number;
  /** Gave up after transient failures. */
  retriesExhausted: number;
  /** Never left this process (queue full at submit time). */
  droppedQueueFull: number;
  /** Everything that did not reach the backend, for any reason. */
  lost: number;
  /**
   * Reports Mesedi refused one by one inside an accepted submission (a
   * signature by a revoked key, for example), counted as reports, from
   * version 0.13.0 and a backend that names them.
   */
  refusedReports: number;
  /** True when nothing submitted so far has been lost or refused. */
  complete: boolean;
}

/** Configuration accepted by `configure()`. */
export interface ConfigureOptions {
  /**
   * Bearer token (`mesedi_sk_...`). If omitted, the module reads
   * `MESEDI_API_KEY` from `process.env`.
   */
  apiKey?: string;
  /**
   * Backend URL. Defaults to `MESEDI_BASE_URL` env var, then to
   * "https://api.mesedi.ai" (production). Override to localhost for local dev.
   */
  baseUrl?: string;
  /**
   * Per-request timeout in milliseconds. Default 10s; with the default,
   * an event upload waits 10s plus 8s per MB of the upload before
   * compression, because the server checks every byte for secrets and
   * planted instructions before it answers. A value you pass is used
   * exactly as given.
   */
  timeoutMs?: number;
  /**
   * How long the process waits at exit for telemetry not yet delivered,
   * in milliseconds. Default 5s. Telemetry never holds your program
   * open longer than this; anything still undelivered is reported in
   * one console.warn naming the count and the backend.
   */
  shutdownTimeoutMs?: number;
  /** How often the shipper drains the queue. Default 250ms. */
  flushIntervalMs?: number;
  /** Max items per /events POST batch. Default 100. */
  batchSize?: number;
  /**
   * The largest event upload in bytes, measured before compression as
   * the backend measures it after decompression. A batch over it is
   * sent as several uploads, in order. Default 8 MB, the backend's
   * default limit; match it to a project that lowered its
   * requests.body_limit_mb setting. 0 (or negative) sends one upload.
   */
  maxRequestBytes?: number;
  /** Max queue depth before drop-on-full kicks in. Default 10_000. */
  maxQueue?: number;
  /**
   * Per-event payload cap in bytes. Events whose serialized
   * payload exceeds this size have their longest string fields
   * smart-truncated to fit, with marker fields stamped so downstream
   * readers know what happened. Default 32 KB; pass 0 (or negative)
   * to disable truncation entirely.
   */
  maxPayloadBytes?: number;
  /**
   * Egress addresses (round 3, finding M2): an address with a host, an
   * all-digit port and a later "@" ("host:8080/a@b") cannot be told
   * apart from one carrying a numeric password, so it is recorded as
   * "unreadable". Set true only if your addresses never carry
   * passwords, and the host and port are recorded instead. Defaults to
   * `MESEDI_ADDRESSES_NEVER_CONTAIN_PASSWORDS` ("1" or "true"), else
   * false.
   */
  addressesNeverContainPasswords?: boolean;
  /**
   * Every report is chained to the one sent before it in the same run,
   * so the backend can tell when one was removed, changed or slipped
   * in after sending. `reportSigner` (optional) also signs each report
   * (see chain.ts and `ed25519Signer`). Use it only in a reporting
   * process the agent cannot reach, and register the public key in
   * the dashboard. A run with one signed report is a signed run: the
   * backend refuses unsigned reports for it.
   */
  reportSigner?: ReportSigner;
  /**
   * The server answers the end of a run after its checks of that run,
   * and the SDK waits for that answer. The answer says whether the
   * checks finished (`"checks_finished"`); when it says they did not,
   * the SDK prints one `console.info` line, the server goes on with
   * the checks afterwards, and the run's detail shows its checks as
   * not finished until they are done. On a very long run the checks
   * can take longer than `timeoutMs`. Set false and the SDK asks for
   * the answer as soon as the run is saved; the server goes on with
   * the checks after that answer. Needs a server that knows the
   * request (it sends `Prefer: respond-async` on run ends only); an
   * older server answers after its checks, as before.
   * Defaults to true, or to false when `MESEDI_WAIT_FOR_CHECKS` is
   * "0", "false" or "no".
   */
  waitForChecks?: boolean;
  /**
   * Write the stop listener's detail lines: one for every failed
   * attempt to connect, for every reconnect at once, for the planned
   * end of a stream and for a stream given up at a limit. They are
   * written through `console.info`, and only when this is true. The
   * setting governs those lines and nothing else: the listener's
   * warning and its lines about a connection lost again, connected
   * again or refused are written whatever it says.
   * Defaults to false, or to true when `MESEDI_DEBUG` is "1", "true"
   * or "yes".
   */
  debug?: boolean;
}

/**
 * Internal envelope flowing through the shipper queue. Mirrors the
 * Python SDK's `_Item` dataclass.
 */
type ShipItem =
  | { kind: "create_execution"; body: Execution }
  | { kind: "update_execution"; body: Execution }
  | { kind: "event"; body: Event }
  | { kind: "barrier"; body: () => void };

// The longest a 429's Retry-After is honoured, per attempt. The wait is
// in the background shipper, never on the agent's own calls.
const MAX_RETRY_AFTER_MS = 30_000;

export class MesediClient {
  readonly apiKey: string;
  readonly baseUrl: string;
  readonly timeoutMs: number;
  /** True when the caller kept the default timeout: uploads then wait by size (uploadWaitMs). */
  private readonly uploadWaitBySize: boolean;
  readonly shutdownTimeoutMs: number;
  readonly addressesNeverContainPasswords: boolean;
  /** Whether a run end waits for the server's checks of the run before it is answered. */
  readonly waitForChecks: boolean;
  /** Whether the stop listener writes its detail lines. */
  readonly debug: boolean;
  private readonly chainer: ReportChainer;
  private readonly flushIntervalMs: number;
  private readonly batchSize: number;
  private readonly maxRequestBytes: number;
  private readonly maxQueue: number;
  private readonly maxPayloadBytes: number;

  private queue: ShipItem[] = [];
  private pendingEvents: Event[] = [];
  private lastFlush: number = Date.now();

  // Delivery accounting, mirroring the Python SDK's TelemetryStats.
  // Until 2026-09-08 only queue-full drops were counted; a permanent
  // 4xx rejection and a retry-exhausted send were each logged once and
  // then counted nowhere, so no caller could learn telemetry was lost.
  // flush() answers "did the queue drain", which is true even when
  // every submission was refused. Units are HTTP submissions, not
  // events: a rejected batch of 7 counts once.
  private droppedCount = 0;
  private deliveredCount = 0;
  private rejectedCount = 0;
  private exhaustedCount = 0;
  private refusedReports = 0;
  private stopped = false;
  private timer: NodeJS.Timeout | null = null;
  private inflight: Promise<void> = Promise.resolve();
  // Items of the send in progress, so an exit can count what it leaves
  // behind; and the controllers that let shutdown() cut sends short.
  private inflightItems = 0;
  private abandoned = false;
  private readonly controllers = new Set<AbortController>();

  constructor(opts: ConfigureOptions) {
    const apiKey = opts.apiKey ?? process.env["MESEDI_API_KEY"];
    if (!apiKey) {
      throw new Error(
        "Mesedi API key not provided. Pass { apiKey: '...' } or set MESEDI_API_KEY in the environment.",
      );
    }
    if (!apiKey.startsWith("mesedi_sk_")) {
      // Mirror the backend's auth-middleware check, fail loudly on
      // the SDK side rather than letting the backend return 401 on
      // every call.
      throw new Error(
        "api_key must start with 'mesedi_sk_' (received an obviously-malformed key)",
      );
    }
    this.apiKey = apiKey;
    this.baseUrl = (opts.baseUrl ?? process.env["MESEDI_BASE_URL"] ?? DEFAULT_BASE_URL).replace(/\/$/, "");
    this.timeoutMs = opts.timeoutMs ?? DEFAULT_TIMEOUT_MS;
    this.uploadWaitBySize = opts.timeoutMs === undefined;
    this.shutdownTimeoutMs = opts.shutdownTimeoutMs ?? DEFAULT_SHUTDOWN_TIMEOUT_MS;
    this.flushIntervalMs = opts.flushIntervalMs ?? 250;
    this.batchSize = opts.batchSize ?? 100;
    this.maxRequestBytes = opts.maxRequestBytes ?? DEFAULT_MAX_REQUEST_BYTES;
    this.maxQueue = opts.maxQueue ?? 10_000;
    this.maxPayloadBytes = opts.maxPayloadBytes ?? DEFAULT_MAX_PAYLOAD_BYTES;
    const envNoPasswords = (process.env["MESEDI_ADDRESSES_NEVER_CONTAIN_PASSWORDS"] ?? "").trim().toLowerCase();
    this.addressesNeverContainPasswords =
      opts.addressesNeverContainPasswords ?? ["1", "true", "yes"].includes(envNoPasswords);
    const envWaitForChecks = (process.env["MESEDI_WAIT_FOR_CHECKS"] ?? "").trim().toLowerCase();
    this.waitForChecks = opts.waitForChecks ?? !["0", "false", "no"].includes(envWaitForChecks);
    const envDebug = (process.env["MESEDI_DEBUG"] ?? "").trim().toLowerCase();
    this.debug = opts.debug ?? ["1", "true", "yes"].includes(envDebug);
    this.chainer = new ReportChainer(opts.reportSigner);

    // Start the periodic flush timer. unref() so it doesn't keep the
    // event loop alive on its own, the process can exit when the
    // user's code is done, and our atexit handler drains anything left.
    this.timer = setInterval(() => this.tick(), this.flushIntervalMs);
    this.timer.unref();

    // Atexit-equivalent: drain on graceful shutdown.
    process.once("beforeExit", () => this.shutdown());
  }

  // ── producer-side API ────────────────────────────────────────────

  submitExecutionStart(execution: Execution): void {
    this.enqueue({ kind: "create_execution", body: execution });
  }

  submitExecutionEnd(execution: Execution): void {
    this.enqueue({ kind: "update_execution", body: execution });
  }

  submitEvent(event: Event): void {
    // Apply the per-event payload cap BEFORE the event enters
    // the queue. Truncating here keeps the queue's memory footprint
    // bounded even when a customer accidentally captures a multi-MB
    // blob; downstream retries reuse the already-trimmed payload
    // instead of re-running truncation on every attempt.
    if (this.maxPayloadBytes > 0) {
      // Secrets out first: a cut could leave part of a secret too short
      // for its rule to match (outside review round 5, N13).
      event.payload = maybeTruncate(redactPayload(event.event_type, event.payload), this.maxPayloadBytes);
    }
    this.enqueue({ kind: "event", body: event });
  }

  /**
   * What happened to everything this client submitted so far.
   *
   * flush() answers "did the queue drain", and that is true even when
   * every submission was refused: this SDK is fail-open by design, so
   * a rejected batch is logged once and the agent carries on. Right
   * for the agent, wrong to mistake for delivery. Read this after
   * flushing when it matters whether the record actually arrived:
   *
   *     await mesedi.flush();
   *     if (!mesedi.stats().complete) { ...the record is incomplete }
   */
  /**
   * Count and warn about reports Mesedi refused in an accepted
   * submission. Until 0.13.0 a 200 reply with refused reports was
   * counted as delivered and nothing was said, so after a signing key
   * was revoked every report vanished in silence (the outside review's
   * round 4b). One warning per submission: the count and the first
   * reason, which is what the process sending reports can act on.
   */
  private noteRefusedReports(body: string, description: string): void {
    const refused = refusalsIn(body);
    if (refused.length === 0) return;
    this.refusedReports += refused.length;
    const first = refused[0]!;
    console.warn(
      `mesedi: ${description}: Mesedi refused ${refused.length} report(s); first ${first.event_id ?? "?"}: ${first.reason ?? "no reason given"}`,
    );
  }

  /**
   * Say, once and through console.info, that the run a waited run end
   * saved has not been checked to the end yet. Called with the
   * server's answer to a run end the SDK waited for; prints only when
   * that answer says `"checks_finished": false`.
   */
  private noteChecksNotFinished(body: string, description: string): void {
    if (!checksNotFinishedIn(body)) return;
    console.info(
      `mesedi: ${description}: the run was saved, and the server's checks of it had not finished when the server answered. ` +
        `The server goes on with them afterwards; until they finish, the run's detail shows its checks as not finished.`,
    );
  }

  stats(): TelemetryStats {
    const lost =
      this.rejectedCount + this.exhaustedCount + this.droppedCount;
    return {
      delivered: this.deliveredCount,
      rejected: this.rejectedCount,
      retriesExhausted: this.exhaustedCount,
      droppedQueueFull: this.droppedCount,
      lost,
      refusedReports: this.refusedReports,
      complete: lost === 0 && this.refusedReports === 0,
    };
  }

  /**
   * Block-style: returns a promise that resolves when everything
   * submitted SO FAR has been sent. Doesn't wait for items submitted
   * after this call. Useful in tests and end-of-script sync.
   */
  flush(timeoutMs = 5_000): Promise<boolean> {
    return new Promise<boolean>((resolve) => {
      const timer = setTimeout(() => resolve(false), timeoutMs);
      this.enqueue({
        kind: "barrier",
        body: () => {
          clearTimeout(timer);
          resolve(true);
        },
      });
    });
  }

  /**
   * Stop the shipper. Drains the queue for at most `timeoutMs`
   * (default: the configured `shutdownTimeoutMs`, 5s). Items not sent
   * by then are lost, and one console.warn says how many and where
   * they were going. Until 2026-11-15 a backend that accepted
   * connections but never answered held a one-second script open for
   * 86 seconds (the outside review of 2026-11-15).
   */
  async shutdown(timeoutMs = this.shutdownTimeoutMs): Promise<void> {
    if (this.stopped) return;
    this.stopped = true;
    if (this.timer) {
      clearInterval(this.timer);
      this.timer = null;
    }
    let deadlineHit = false;
    let deadlineTimer: NodeJS.Timeout | undefined;
    // Deliberately not unref'd: this timer is what keeps the process
    // alive while it waits, and it is the only thing that does, so the
    // wait can never exceed timeoutMs.
    const deadline = new Promise<void>((resolve) => {
      deadlineTimer = setTimeout(() => {
        deadlineHit = true;
        resolve();
      }, timeoutMs);
    });
    const drain = this.inflight.then(() => this.drainAll(timeoutMs));
    await Promise.race([drain, deadline]);
    clearTimeout(deadlineTimer);
    if (!deadlineHit) return;
    const left = this.undelivered();
    this.abandoned = true;
    for (const c of this.controllers) c.abort();
    if (left > 0) {
      console.warn(
        `mesedi: ${left} item(s) were not delivered to ${this.baseUrl} before exit: ` +
          `the backend did not answer within ${(timeoutMs / 1000).toFixed(1)}s. ` +
          `Pass a larger shutdownTimeoutMs to configure() to wait longer.`,
      );
    }
  }

  /**
   * Items submitted but not yet delivered, rejected or given up on:
   * still queued, waiting in the events batch, or in the send in
   * progress. Barriers are not items.
   */
  private undelivered(): number {
    return (
      this.queue.filter((i) => i.kind !== "barrier").length +
      this.pendingEvents.length +
      this.inflightItems
    );
  }

  // ── internals ────────────────────────────────────────────────────

  private enqueue(item: ShipItem): void {
    if (this.stopped) {
      // Even after shutdown is invoked, the user's main code might
      // continue running for a short tick. Best-effort: drop silently
      // rather than throw, we're already past the contractual
      // observation window.
      return;
    }
    if (this.queue.length >= this.maxQueue) {
      this.droppedCount++;
      if (this.droppedCount === 1 || this.droppedCount % 100 === 0) {
        console.warn(
          `mesedi: shipper queue full, dropped ${this.droppedCount} items so far`,
        );
      }
      return;
    }
    this.queue.push(item);
  }

  /**
   * Single tick of the shipper loop, called by setInterval. Drains
   * the queue, dispatches non-event items, and flushes the pending-
   * events batch if it's full OR the flush interval has elapsed.
   */
  private async tick(): Promise<void> {
    if (this.queue.length === 0 && this.pendingEvents.length === 0) return;
    // Chain onto the previous tick's promise so we serialize HTTP
    // calls, preserves ordering (POST /executions before PATCH for
    // the same execution).
    this.inflight = this.inflight.then(() => this.processOnce());
    await this.inflight;
  }

  private async processOnce(): Promise<void> {
    while (this.queue.length > 0) {
      const item = this.queue.shift()!;
      if (item.kind === "event") {
        // Report chaining, in send order (chain.ts).
        await this.chainer.chain(item.body);
        this.pendingEvents.push(item.body);
        if (this.pendingEvents.length >= this.batchSize) {
          await this.flushPendingEvents();
        }
      } else {
        // Non-event item, flush pending events first so the PATCH
        // doesn't arrive before its preceding /events POST.
        if (this.pendingEvents.length > 0) {
          await this.flushPendingEvents();
        }
        if (item.kind === "create_execution") {
          await this.sendCreateExecution(item.body);
        } else if (item.kind === "update_execution") {
          // The run's declared end, so a run whose last reports go
          // missing is caught; every earlier event of the run has
          // already been chained, in send order.
          const end = await this.chainer.end(item.body.execution_id);
          if (end) item.body.report_chain_end = end;
          await this.sendUpdateExecution(item.body);
        } else if (item.kind === "barrier") {
          item.body();
        }
      }
    }
    // Time-based flush: if events have been waiting > flush interval,
    // send them even if the batch isn't full.
    if (
      this.pendingEvents.length > 0 &&
      Date.now() - this.lastFlush >= this.flushIntervalMs
    ) {
      await this.flushPendingEvents();
    }
  }

  private async flushPendingEvents(): Promise<void> {
    if (this.pendingEvents.length === 0) return;
    const batch = this.pendingEvents.map(eventToWire);
    this.pendingEvents = [];
    this.lastFlush = Date.now();
    // Split by size so a batch never passes the backend's request
    // limit; each upload is counted on its own in stats(), as every
    // submission is. In flight counts every event not yet resolved.
    let remaining = batch.length;
    try {
      for (const { count, body } of encodeEventBatches(batch, this.maxRequestBytes)) {
        this.inflightItems = remaining;
        await this.sendWithRetry("POST", "/events", null, `send_events batch of ${count}`, body);
        remaining -= count;
      }
    } finally {
      this.inflightItems = 0;
    }
  }

  private async sendCreateExecution(e: Execution): Promise<void> {
    this.inflightItems = 1;
    try {
      await this.sendWithRetry(
        "POST",
        "/executions",
        executionStartPayload(e),
        `create_execution ${e.execution_id}`,
      );
    } finally {
      this.inflightItems = 0;
    }
  }

  private async sendUpdateExecution(e: Execution): Promise<void> {
    this.inflightItems = 1;
    const runEnd = isRunEnd(e.status);
    try {
      await this.sendWithRetry(
        "PATCH",
        `/executions/${e.execution_id}`,
        executionEndPayload(e),
        `update_execution ${e.execution_id}`,
        undefined,
        { runEnd, moreHeaders: runEnd && !this.waitForChecks ? RUN_END_NO_WAIT_HEADERS : undefined },
      );
    } finally {
      this.inflightItems = 0;
    }
  }

  /**
   * One HTTP call with up to 3 retries on transient failure
   * (network errors, 5xx, 408 for a body sent too slowly, and 429).
   * Other 4xx responses drop with a warning: the request is malformed
   * and retrying won't help.
   *
   * `runEnd` marks the message that ends a run. When every attempt at
   * one was sent and then went unanswered for the whole wait, the
   * warning says that, and not that the send failed: the server
   * answers a run end only after its checks of the run, so on a very
   * long run it may have saved the run and still be checking it.
   * And when a run end the SDK waited for is answered with
   * `"checks_finished": false`, one console.info line says so
   * (noteChecksNotFinished). `moreHeaders` are added to the request.
   */
  private async sendWithRetry(
    method: string,
    path: string,
    body: unknown,
    description: string,
    encoded?: Uint8Array,
    opts: { runEnd?: boolean; moreHeaders?: Readonly<Record<string, string>> | undefined } = {},
  ): Promise<void> {
    // Serialize once, outside the retry loop, so retries do not
    // repeat the JSON.stringify or compression cost. A caller that has
    // already encoded the body passes it in.
    const rawBody = encoded ?? new TextEncoder().encode(JSON.stringify(body));
    const { body: finalBody, extraHeaders } = maybeCompress(rawBody);

    const backoffs = [100, 500, 2000];
    const waitMs = this.requestTimeoutMs(rawBody.byteLength);
    let lastErr: unknown = null;
    // Attempts that were sent and then got no answer within the wait.
    let unanswered = 0;
    for (let attempt = 0; attempt <= backoffs.length; attempt++) {
      // After shutdown gave up waiting, stop: its warning already
      // counted this send among the undelivered.
      if (this.abandoned) return;
      const controller = new AbortController();
      this.controllers.add(controller);
      try {
        const resp = await sendUnref(this.baseUrl + path, {
          method,
          headers: {
            Authorization: `Bearer ${this.apiKey}`,
            "Content-Type": "application/json",
            "X-Mesedi-Schema-Version": SCHEMA_VERSION,
            // How long this send waits for its answer, so an upload
            // queued behind the project's earlier uploads is answered
            // "busy, try again" (429, retried below) rather than checked
            // after this send has given up.
            "X-Mesedi-Wait-Seconds": String(waitMs / 1000),
            ...extraHeaders,
            ...(opts.moreHeaders ?? {}),
          },
          body: finalBody,
          timeoutMs: waitMs,
          signal: controller.signal,
        });
        if (resp.status < 400) {
          this.deliveredCount++;
          this.noteRefusedReports(resp.text, description);
          if (opts.runEnd && this.waitForChecks) this.noteChecksNotFinished(resp.text, description);
          return; // success
        }
        if (resp.status === 429) {
          // Rate limited: temporary, not a rejection. Until 0.12.0 a 429
          // was dropped as permanent, losing the batch and, with report
          // chaining, breaking the run's chain. Wait as the server asks,
          // capped, and retry within the same budget.
          lastErr = `HTTP 429`;
          if (attempt < backoffs.length) {
            const waitMs = Math.min((resp.retryAfterSeconds ?? 0) * 1000, MAX_RETRY_AFTER_MS);
            if (waitMs > (backoffs[attempt] ?? 0)) {
              await new Promise<void>((r) => setTimeout(r, waitMs - (backoffs[attempt] ?? 0)).unref());
            }
          }
          continue;
        }
        if (resp.status === 408) {
          // The body arrived slower than the server's upload speed
          // floor. Temporary, like a network error: the next attempt
          // may be faster. Until 0.16.2 it was dropped as permanent.
          lastErr = `HTTP 408`;
        } else if (resp.status >= 400 && resp.status < 500) {
          // Permanent failure, retrying won't help.
          this.rejectedCount++;
          console.warn(
            `mesedi: ${description} rejected with ${resp.status}: ${resp.text.slice(0, 200)}`,
          );
          return;
        }
        lastErr = `HTTP ${resp.status}`;
      } catch (err) {
        if (err instanceof NoAnswerError && err.sent) unanswered++;
        lastErr = err;
      } finally {
        this.controllers.delete(controller);
      }
      if (this.abandoned) return;
      if (attempt < backoffs.length) {
        // unref'd, like the socket: a retry pause never holds the
        // process open on its own.
        await new Promise<void>((r) => setTimeout(r, backoffs[attempt]).unref());
      }
    }
    this.exhaustedCount++;
    const attempts = backoffs.length + 1;
    if (opts.runEnd && unanswered === attempts) {
      // Not a failed send. Until 0.17.0 this case was reported as
      // "failed after 4 attempts: no response" even when the server
      // had saved the run and answered each attempt, too late to be
      // heard.
      console.warn(
        `mesedi: ${description}: the run end was sent, and the server had not answered within the wait ` +
          `(${attempts} attempts of ${waitMs / 1000}s each). The run may already be saved and still being checked. ` +
          (this.waitForChecks
            ? `To not wait for the checks, pass waitForChecks: false to configure().`
            : `waitForChecks is already off; a server from before that option answers only after its checks.`),
      );
      return;
    }
    console.warn(
      `mesedi: ${description} failed after ${attempts} attempts: ${String(lastErr)}`,
    );
  }

  /**
   * How long one send waits for its answer. With the default timeout,
   * as long as the server may take to check an upload of this size; a
   * timeoutMs the caller chose is used exactly as given.
   */
  private requestTimeoutMs(bodyBytes: number): number {
    return this.uploadWaitBySize ? Math.max(this.timeoutMs, uploadWaitMs(bodyBytes)) : this.timeoutMs;
  }

  /**
   * Drain everything currently queued with a deadline. Called from
   * shutdown(). Returns once queue is empty or timeout elapses.
   */
  private async drainAll(timeoutMs: number): Promise<void> {
    const deadline = Date.now() + timeoutMs;
    while (
      (this.queue.length > 0 || this.pendingEvents.length > 0) &&
      Date.now() < deadline
    ) {
      // Through the same serialized chain as tick(), so a shutdown
      // drain never runs beside a timer tick: two loops taking from
      // one queue at once would send, and chain, events out of order.
      this.inflight = this.inflight.then(() => this.processOnce());
      await this.inflight;
    }
  }
}

// ── module-level singleton (mirrors Python's mesedi.configure) ──────

let _defaultClient: MesediClient | null = null;

export function configure(opts: ConfigureOptions = {}): MesediClient {
  if (_defaultClient) {
    // shutdown previous client cleanly before replacing
    _defaultClient.shutdown().catch(() => undefined);
  }
  _defaultClient = new MesediClient(opts);
  return _defaultClient;
}

export function getClient(): MesediClient {
  if (_defaultClient) return _defaultClient;
  // Auto-configure from env if MESEDI_API_KEY is set.
  if (process.env["MESEDI_API_KEY"]) {
    return configure();
  }
  throw new Error(
    "Mesedi is not configured. Call configure({ apiKey: '...' }) or set MESEDI_API_KEY before using wrap()/tool().",
  );
}

export async function flush(timeoutMs = 5_000): Promise<boolean> {
  return getClient().flush(timeoutMs);
}

/**
 * Module-level helper: delivery accounting for the default client.
 * The end-of-script pair is flush() then stats().complete.
 */
export function stats(): TelemetryStats {
  return getClient().stats();
}

/**
 * The reports Mesedi refused inside an accepted submission, as the
 * backend names them. Empty for a reply without them, including every
 * backend before batch 9, and for a body that is not JSON.
 */
export function refusalsIn(body: string): Array<{ event_id?: string; reason?: string }> {
  try {
    const parsed: unknown = JSON.parse(body);
    if (!parsed || typeof parsed !== "object") return [];
    const refused = (parsed as { refused?: unknown }).refused;
    if (!Array.isArray(refused)) return [];
    return refused.filter((x): x is { event_id?: string; reason?: string } => !!x && typeof x === "object");
  } catch {
    return [];
  }
}

/**
 * True when the answer to a run end says, in so many words, that the
 * server's checks of the run had not finished (`"checks_finished":
 * false`). False for `true`, for an answer without the key (a server
 * from before it) and for a body that is not JSON.
 */
export function checksNotFinishedIn(body: string): boolean {
  try {
    const parsed: unknown = JSON.parse(body);
    if (!parsed || typeof parsed !== "object") return false;
    return (parsed as { checks_finished?: unknown }).checks_finished === false;
  } catch {
    return false;
  }
}
