/**
 * SSE halt-stream reader, sub-slice 21e (TS port of 21b.2).
 *
 * When `wrap()` is entered with a `budget` configured, the wrap layer
 * spawns a HaltStreamReader that opens an HTTP stream against
 * `GET /executions/{id}/halt-stream` (the SSE endpoint shipped in
 * sub-slice 21b.1). When the backend pushes an `event: halt` frame,
 * the reader parses the reason and calls `tracker.signalRemoteHalt(reason)`.
 * The next halt-safe boundary check inside the wrapped agent then
 * throws `MesediHalt` with `trigger='remote_signal'`.
 *
 * Implementation notes vs the Python version:
 *
 *   - **No thread.** JavaScript is single-threaded; the reader is
 *     just an async function returning a Promise that we kick off
 *     without awaiting. The fetch's underlying I/O runs on Node's
 *     libuv pool, same effective concurrency as a Python daemon
 *     thread.
 *
 *   - **AbortController for stop().** We can't "interrupt" an async
 *     iteration the way Python's `_stop` event lets us bail out of
 *     `iter_lines()`. Instead the controller's signal is wired into
 *     fetch; calling `.stop()` aborts the underlying HTTP connection,
 *     the response stream throws on its next read, and the reader
 *     exits via the catch block.
 *
 *   - **Native fetch + ReadableStream.** Node 18+ ships fetch in
 *     stdlib. We pull bytes off `response.body.getReader()` and split
 *     them into SSE lines (LineBuffer). The SSE spec uses `\n` or
 *     `\r\n` or `\r` as line separators; all three end a line.
 *
 *   - **Fail-open posture.** A subscription that fails (connect
 *     error, non-200 response, parse error) never throws into the
 *     wrapped agent, which continues running on whatever local budget
 *     it has.
 *
 *   - **Connected means the stop stream itself answered.** The
 *     reader counts itself connected when the answer is 200, says it
 *     is an event stream (`Content-Type: text/event-stream`), and its
 *     first line is the comment every backend writes once the stream
 *     is registered (`: subscribed execution=...`). A 200 that is
 *     anything else, such as a proxy's sign-in page, is a failed
 *     attempt like any other: the reader waits and tries again, and
 *     never says it is connected.
 *
 *   - **Reconnects while the run is going.** When the stream closes,
 *     errors, or brings no complete line for 45 seconds (the backend
 *     sends a `: keepalive` comment every 15, so that is three missed
 *     in a row), the reader connects again, waiting a little longer
 *     after each failure up to a cap. The 45 seconds are counted from
 *     the last complete line, so bytes that never end a line do not
 *     hold the stream open, and a line that passes 1 MiB without
 *     ending is given up at once and its bytes are let go. Until
 *     0.17.0 the reader gave up for good at the first failure and said
 *     so only on the console's debug channel, so a stop pressed
 *     afterwards never reached the agent and nothing told the
 *     developer. An answer that trying again cannot change (400, 401,
 *     403, 404) ends the reader.
 *
 *   - **A planned end is not a loss.** The backend ends every stream
 *     after one hour and says so first with a `stream-end` event. The
 *     reader then connects again at once and says so only in a detail
 *     line, written only with the debug setting on. If that connection
 *     fails, it is a loss like any other. A stream that closes without
 *     the event (also every stream of a backend from before the event)
 *     is a loss.
 *
 *   - **A stream that was connected comes straight back.** A stream
 *     that was connected for at least 5 seconds and then closed or
 *     went silent is connected again at once, with no wait, so behind
 *     a proxy that cuts idle connections the reader is connected
 *     nearly all the time. The growing wait is for attempts that fail
 *     to connect, and for streams that end within 5 seconds of
 *     connecting, so nothing can make the reader connect in a tight
 *     loop.
 *
 *   - **One warning per run.** The first time the connection is lost
 *     or refused, one `console.warn` says what becomes of a stop sent
 *     while the listener is not connected: a server that keeps stops
 *     sends it when the listener connects again, and a server that
 *     does not keep them never sends it.
 *     Later changes (connected again, lost again) go to
 *     `console.info`. Every failed attempt is a detail line, written
 *     only with the debug setting on. After the warning, a stream that
 *     was connected for at least 5 seconds and is connected again at
 *     once is a detail line too; if that reconnect fails, the loss
 *     goes to `console.info` as before.
 *
 *   - **Detail lines need the debug setting.** What the reader does
 *     attempt by attempt (a failed attempt, a reconnect at once, the
 *     planned end of a stream, a stream given up at a limit) is
 *     written only when the debug setting is on (`debug: true` in
 *     `configure()`, or `MESEDI_DEBUG=1`), and then through
 *     `console.info`. With the setting off, the default, none of it
 *     is written. One function, `_detail`, decides. The warning, the
 *     lines about a connection lost again, connected again or
 *     refused, and the line for a stop whose data could not be read
 *     are written whatever the setting.
 *
 *   - **Never holds the process open after the run.** `stop()` aborts
 *     the open request and cancels the wait between attempts, and the
 *     timers are unref'd as well.
 *
 *   - **One-shot semantics.** After dispatching a halt event, the
 *     reader exits. The backend closes the SSE connection at the
 *     same moment, both sides agree halt is one signal per
 *     subscription.
 *
 * No public API surface: customers don't construct HaltStreamReader.
 * It's used only by wrap.ts.
 */

const CONNECT_TIMEOUT_MS = 5000;

/**
 * The backend sends a `: keepalive` comment every 15 seconds. A stream
 * that has brought no complete line for three of them is treated as
 * dead: a proxy that dropped the connection without telling either
 * side looks exactly like this. The time is counted from the last
 * complete line, not from the last byte, so a stream that sends bytes
 * and never ends a line is given up after the same wait.
 */
export const SILENCE_MS = 45_000;

/**
 * What makes an answer the stop stream. Every backend sends both, the
 * header with its 200 and the line as soon as the stream is registered
 * to receive stops, so the line's arrival is what makes "a stop sent
 * from now on reaches this run" true.
 */
export const EVENT_STREAM_TYPE = "text/event-stream";
export const SUBSCRIBED_PREFIX = ": subscribed";

/**
 * The most bytes of one line the reader holds while the line has not
 * ended, and the most data one event may carry. A stream that passes
 * either is given up as lost and the bytes are let go. The backend's
 * own lines are a few dozen bytes; only the reason of a stop can be
 * long, and a stop whose reason is longer than this still stops the
 * run, with the reason left out.
 */
export const MAX_LINE_BYTES = 1024 * 1024;

/**
 * The wait before connecting again after an attempt that failed to
 * connect: this long after the first failure, doubling after each
 * further one, never more than the cap. Each wait is shortened by a
 * random part of up to half, so the runs of one process (or of many,
 * after a backend restart) do not all reconnect in the same instant.
 */
export const RECONNECT_FIRST_MS = 1_000;
export const RECONNECT_MAX_MS = 30_000;

/**
 * A stream that was connected for at least this long and then closed
 * or went silent is connected again at once, with no wait, and the
 * wait starts over from the first. That is what a proxy with an idle
 * limit does to a healthy stream, as often as every few seconds, and a
 * stop sent during a wait would be missed. A stream that ended sooner
 * is followed by the growing wait above, so something that accepts
 * each connection and closes it straight away cannot make the reader
 * connect in a tight loop: at the worst there is one connection every
 * 5 seconds.
 */
export const RECONNECT_AT_ONCE_AFTER_MS = 5_000;

/**
 * The event the backend sends before it closes a stream on purpose, at
 * the stream's lifetime cap of one hour. A stream that ends after it
 * was not lost: the reader connects again at once and warns nobody.
 */
export const STREAM_END_EVENT = "stream-end";

/**
 * Answers that trying again cannot change, so the reader ends rather
 * than asking forever: 400 (the backend refuses this SDK's schema
 * version), 401 (the key is not accepted), 403 (the key may not listen
 * for halts), 404 (no halt stream at this address: a wrong baseUrl, or
 * a backend from before the stream existed). The backend does not
 * answer 404 for a run it has not seen yet; it accepts the stream and
 * waits. Every other answer (408, 429, 5xx) may pass, and is retried.
 */
export const NO_RETRY_STATUSES: ReadonlySet<number> = new Set([400, 401, 403, 404]);

/** The reason a stop is passed on with when its own could not be kept or read. */
const GENERIC_REASON = "remote halt";

export interface HaltStreamReaderOptions {
  executionId: string;
  baseUrl: string;
  apiKey: string;
  onHalt: (reason: string) => void;
  schemaVersion?: string;
  /** Silence after which the stream is connected again. Default SILENCE_MS. */
  silenceMs?: number;
  /** The wait after the first failure. Default RECONNECT_FIRST_MS. */
  reconnectFirstMs?: number;
  /** The longest wait between attempts. Default RECONNECT_MAX_MS. */
  reconnectMaxMs?: number;
  /**
   * How long a stream must have been connected for its end to be
   * followed by a reconnect at once. Default RECONNECT_AT_ONCE_AFTER_MS.
   */
  reconnectAtOnceAfterMs?: number;
  /** The most bytes of one unfinished line held. Default MAX_LINE_BYTES. */
  maxLineBytes?: number;
  /**
   * Write the reader's detail lines, through `console.info`. Default
   * false: none of them is written. wrap() passes the client's `debug`
   * setting here.
   */
  debug?: boolean;
}

/** What one connection attempt came to. */
type Outcome =
  | { kind: "halted" } // a halt arrived and was passed on
  | { kind: "stopped" } // stop() was called
  | { kind: "lost"; why: string } // closed, failed or silent: connect again
  | { kind: "planned" } // the backend said it was closing: connect again
  | { kind: "refused"; why: string }; // an answer trying again cannot change

/** A few words for a log line: the error's message, or the value as text. */
function describe(err: unknown): string {
  if (err instanceof Error) return err.message || err.name;
  return String(err);
}

/**
 * True when a Content-Type header names an event stream, whatever
 * parameters (a charset, say) follow the type.
 */
export function isEventStream(contentType: string | null): boolean {
  const type = (contentType ?? "").split(";", 1)[0] ?? "";
  return type.trim().toLowerCase() === EVENT_STREAM_TYPE;
}

const LF = 0x0a;
const CR = 0x0d;

/**
 * Turns the stream's bytes into lines. A line ends with LF, CRLF or
 * CR, as the event-stream format allows. Of a line that has not ended
 * yet, at most `limit` bytes are held; one more sets `tooLong` and
 * lets the held bytes go.
 */
export class LineBuffer {
  private held: Uint8Array[] = [];
  private heldBytes = 0;
  // The last chunk ended with CR, which ended a line; an LF that opens
  // the next chunk belongs to that same line end.
  private afterCr = false;
  /**
   * A line passed the limit without ending. The stream is of no more
   * use to the reader once this is set.
   */
  tooLong = false;

  constructor(private readonly limit: number) {}

  /** How many bytes of a line that has not ended are held. */
  get pending(): number {
    return this.heldBytes;
  }

  clear(): void {
    this.held = [];
    this.heldBytes = 0;
  }

  /**
   * Take the next bytes of the stream and return the lines they
   * complete, without their line ends. The lines completed before a
   * line that passes the limit are still returned.
   */
  feed(received: Uint8Array): string[] {
    let start = this.afterCr && received[0] === LF ? 1 : 0;
    if (received.length - start === 0) return [];
    this.afterCr = received[received.length - 1] === CR;
    const out: string[] = [];
    for (let i = start; i < received.length; i++) {
      const byte = received[i];
      if (byte !== LF && byte !== CR) continue;
      out.push(this.endLine(received.subarray(start, i)));
      if (byte === CR && received[i + 1] === LF) i++;
      start = i + 1;
    }
    if (start < received.length) {
      // A copy: the chunk's own memory may be used again by the stream.
      const rest = received.slice(start);
      this.held.push(rest);
      this.heldBytes += rest.length;
    }
    if (this.heldBytes > this.limit) {
      this.clear();
      this.tooLong = true;
    }
    return out;
  }

  /** The held bytes and `last` as one line of text; nothing stays held. */
  private endLine(last: Uint8Array): string {
    const line = new Uint8Array(this.heldBytes + last.length);
    let at = 0;
    for (const part of this.held) {
      line.set(part, at);
      at += part.length;
    }
    line.set(last, at);
    this.clear();
    return new TextDecoder("utf-8").decode(line);
  }
}

/**
 * Let a timer run without it keeping the process alive. Node timers
 * have unref(); where setTimeout returns a number there is nothing to
 * do.
 */
function unrefTimer(timer: ReturnType<typeof setTimeout>): void {
  (timer as { unref?: () => void }).unref?.();
}

export class HaltStreamReader {
  private readonly executionId: string;
  private readonly baseUrl: string;
  private readonly apiKey: string;
  private readonly onHalt: (reason: string) => void;
  private readonly schemaVersion: string;
  private readonly silenceMs: number;
  private readonly reconnectFirstMs: number;
  private readonly reconnectMaxMs: number;
  private readonly maxLineBytes: number;
  private readonly reconnectAtOnceAfterMs: number;
  private readonly debug: boolean;
  // When the stream of the attempt in progress was connected; null
  // while it is not.
  private connectedSince: number | null = null;
  // The request of the attempt in progress, so stop() can abort it. A
  // new one per attempt: an aborted controller cannot be used again.
  private controller: AbortController | null = null;
  // Ends the wait between two attempts early; set only during it.
  private wake: (() => void) | null = null;
  // What has been said about the connection so far, so that a run gets
  // one warning and not one per attempt.
  private warned = false;
  private lost = false;
  private started = false;
  private stopped = false;

  constructor(opts: HaltStreamReaderOptions) {
    this.executionId = opts.executionId;
    // Strip trailing slashes from the base URL without using a regex
    // with a quantifier (alert , js/polynomial-redos). The old
    // .replace(/\/+$/, "") form was flagged because a pathological
    // input like "/".repeat(N) drives O(N) backtracking on some JS
    // engines; the explicit loop is linear AND avoids the regex
    // engine entirely.
    let normalizedBaseUrl = opts.baseUrl;
    while (normalizedBaseUrl.endsWith("/")) {
      normalizedBaseUrl = normalizedBaseUrl.slice(0, -1);
    }
    this.baseUrl = normalizedBaseUrl;
    this.apiKey = opts.apiKey;
    this.onHalt = opts.onHalt;
    this.schemaVersion = opts.schemaVersion ?? "1";
    this.silenceMs = opts.silenceMs ?? SILENCE_MS;
    this.reconnectFirstMs = opts.reconnectFirstMs ?? RECONNECT_FIRST_MS;
    this.reconnectMaxMs = opts.reconnectMaxMs ?? RECONNECT_MAX_MS;
    this.maxLineBytes = opts.maxLineBytes ?? MAX_LINE_BYTES;
    this.reconnectAtOnceAfterMs = opts.reconnectAtOnceAfterMs ?? RECONNECT_AT_ONCE_AFTER_MS;
    this.debug = opts.debug ?? false;
  }

  /**
   * Kick off the async read loop. Idempotent, second call is a no-op.
   * Does NOT await, the wrap layer fires this and continues.
   */
  start(): void {
    if (this.started) return;
    this.started = true;
    // Intentionally not awaited; the Promise runs in the background.
    // Catch is inside _run() so we never produce an unhandled rejection.
    void this._run();
  }

  /**
   * Signal the reader to stop: abort any in-flight fetch and end a
   * wait between attempts, so nothing of the reader outlives the run.
   * Safe to call multiple times.
   */
  stop(): void {
    if (this.stopped) return;
    this.stopped = true;
    try {
      this.controller?.abort();
    } catch {
      // ignore, abort can throw on some Node versions if already aborted
    }
    this.wake?.();
  }

  /**
   * Keep one stream open for as long as the run is going: connect,
   * read until the stream ends, wait, connect again. Never rejects.
   */
  private async _run(): Promise<void> {
    let wait = this.reconnectFirstMs;
    while (!this.stopped) {
      const began = Date.now();
      this.connectedSince = null;
      let outcome: Outcome;
      try {
        outcome = await this._connectOnce();
      } catch (err) {
        this._detail(
          "[mesedi.halt_stream] the attempt ended with an error nothing else caught (fail-open)",
          { executionId: this.executionId, error: String(err) },
        );
        outcome = { kind: "lost", why: describe(err) };
      }
      if (this.stopped || outcome.kind === "halted" || outcome.kind === "stopped") return;
      if (outcome.kind === "refused") {
        this._noteRefused(outcome.why);
        return;
      }
      const held = Date.now() - began;
      if (outcome.kind === "planned") {
        if (held >= this.reconnectFirstMs) {
          // Routine: the backend closed the stream at its lifetime
          // cap and said so. Nothing was lost, so no warning and no
          // wait.
          wait = this.reconnectFirstMs;
          continue;
        }
        // A stream that announced its end within moments of opening.
        // The backend does not do that; whatever did is answered at
        // the pace of any other reconnect, still without a warning,
        // so it cannot make the reader connect in a tight loop.
      } else {
        const connectedFor = this.connectedSince === null ? 0 : Date.now() - this.connectedSince;
        if (this.connectedSince !== null && connectedFor >= this.reconnectAtOnceAfterMs) {
          // The stream was really connected for a while and then
          // closed or went silent, as behind a proxy with an idle
          // limit. Connect again at once: a stop sent during a wait
          // would be missed.
          wait = this.reconnectFirstMs;
          if (this.warned) {
            // The run has had its warning. A stream that is cut again
            // and again and comes straight back is told in a detail
            // line only, not twice through console.info every few
            // seconds for hours.
            this._detail(
              "[mesedi.halt_stream] stream ended after it was connected, connecting again at once",
              { executionId: this.executionId, why: outcome.why, connectedMs: connectedFor },
            );
          } else {
            this._noteLost(outcome.why);
          }
          continue;
        }
        this._noteLost(outcome.why);
      }
      const pause = wait * (0.5 + Math.random() / 2);
      wait = Math.min(wait * 2, this.reconnectMaxMs);
      await this._pause(pause);
    }
  }

  /** Wait between two attempts; stop() ends the wait at once. */
  private _pause(ms: number): Promise<void> {
    return new Promise<void>((resolve) => {
      const done = (): void => {
        clearTimeout(timer);
        this.wake = null;
        resolve();
      };
      const timer = setTimeout(() => done(), ms);
      unrefTimer(timer);
      this.wake = done;
    });
  }

  /**
   * Open the stream once and read it until a halt arrives, the backend
   * says it is closing the stream, or the stream ends. Resolves with
   * what happened and, for a stream that was lost or refused, why in a
   * few words.
   */
  private async _connectOnce(): Promise<Outcome> {
    const url = `${this.baseUrl}/executions/${encodeURIComponent(this.executionId)}/halt-stream`;
    // Plain Record rather than DOM-lib HeadersInit so the type
    // resolves under Node typings without pulling in the DOM lib.
    // fetch() accepts a plain string-keyed object for headers.
    const headers: Record<string, string> = {
      Authorization: `Bearer ${this.apiKey}`,
      "X-Mesedi-Schema-Version": this.schemaVersion,
      Accept: "text/event-stream",
    };

    const controller = new AbortController();
    this.controller = controller;
    // Set when this attempt, not stop(), aborted the request.
    let connectTimedOut = false;
    let silent = false;
    let silenceTimer: ReturnType<typeof setTimeout> | undefined;
    const lines = new LineBuffer(this.maxLineBytes);
    // Why a stream that brought no complete line in time was given up:
    // it sent nothing at all, or bytes that never ended a line.
    const silentWhy = (): string =>
      lines.pending > 0
        ? `no complete line received for ${this.silenceMs / 1000} seconds`
        : `nothing received for ${this.silenceMs / 1000} seconds`;

    try {
      // Connect-timeout is a separate signal so it doesn't kill the
      // long-lived read after connect succeeds. AbortSignal.timeout()
      // is Node 17.3+ / native; AbortSignal.any() is Node 20+, we
      // compose them manually for broader compatibility (Node 18 LTS).
      const connectTimeout = setTimeout(() => {
        connectTimedOut = true;
        controller.abort();
      }, CONNECT_TIMEOUT_MS);
      let resp: Response;
      try {
        resp = await fetch(url, { headers, signal: controller.signal });
      } catch (err) {
        if (this.stopped) return { kind: "stopped" };
        // Connect failed (network error, DNS, timeout). Fail-open.
        this._detail(
          "[mesedi.halt_stream] connect failed (fail-open)",
          { executionId: this.executionId, error: String(err) },
        );
        return {
          kind: "lost",
          why: connectTimedOut ? `no answer within ${CONNECT_TIMEOUT_MS / 1000} seconds` : describe(err),
        };
      } finally {
        clearTimeout(connectTimeout);
      }

      if (resp.status !== 200) {
        this._detail(
          "[mesedi.halt_stream] subscription rejected by backend",
          { executionId: this.executionId, status: resp.status },
        );
        // Let go of the body so the connection can close cleanly.
        try { await resp.body?.cancel(); } catch { /* ignore */ }
        const why = `HTTP ${resp.status}`;
        return NO_RETRY_STATUSES.has(resp.status) ? { kind: "refused", why } : { kind: "lost", why };
      }
      if (!resp.body) {
        this._detail(
          "[mesedi.halt_stream] response has no body",
          { executionId: this.executionId },
        );
        return { kind: "lost", why: "the answer had no body" };
      }
      // A 200 that does not say it is an event stream is something
      // else answering at this address (a proxy's sign-in page, say),
      // not the stop stream.
      const contentType = resp.headers.get("content-type");
      if (!isEventStream(contentType)) {
        this._detail(
          "[mesedi.halt_stream] answer was not an event stream",
          { executionId: this.executionId, contentType: (contentType ?? "").slice(0, 100) },
        );
        try { await resp.body.cancel(); } catch { /* ignore */ }
        return { kind: "lost", why: "the answer was not the stop stream" };
      }
      if (this.stopped) return { kind: "stopped" };

      const reader = resp.body.getReader();
      let connected = false;
      let currentEvent = "message";
      let dataLines: string[] = [];
      let dataSize = 0;

      // Silence detection. fetch has no read timeout of its own that
      // can be set here, so a timer is started when the stream opens
      // and again at every complete line, not at every chunk: bytes
      // that never end a line do not keep it from firing. When it
      // fires, the request is aborted and the pending read ends.
      // Cancelling the reader as well covers a fetch whose body read
      // does not end on abort.
      const watchSilence = (): void => {
        clearTimeout(silenceTimer);
        silenceTimer = setTimeout(() => {
          silent = true;
          controller.abort();
          reader.cancel().catch(() => undefined);
        }, this.silenceMs);
        unrefTimer(silenceTimer);
      };

      try {
        watchSilence();
        while (true) {
          const { value, done } = await reader.read();
          if (done) break;
          if (this.stopped) break;

          for (const line of lines.feed(value)) {
            if (this.stopped) break;
            // A complete line: the stream is alive.
            watchSilence();
            if (!connected) {
              // The first line tells the stop stream from any other
              // event stream, and says the backend has registered
              // this one.
              if (!line.startsWith(SUBSCRIBED_PREFIX)) {
                this._detail(
                  "[mesedi.halt_stream] answer did not begin as the stop stream does",
                  { executionId: this.executionId },
                );
                return { kind: "lost", why: "the answer was not the stop stream" };
              }
              connected = true;
              this.connectedSince = Date.now();
              this._noteConnected();
              continue;
            }
            if (line === "") {
              // Blank line dispatches the accumulated event.
              if (currentEvent === "halt" && dataLines.length > 0) {
                this._dispatchHalt(dataLines.join("\n"));
                return { kind: "halted" }; // one-shot, done
              }
              if (currentEvent === STREAM_END_EVENT) {
                this._detail(
                  "[mesedi.halt_stream] stream ended by the backend as planned, connecting again",
                  { executionId: this.executionId },
                );
                return { kind: "planned" };
              }
              currentEvent = "message";
              dataLines = [];
              dataSize = 0;
              continue;
            }
            if (line.startsWith(":")) {
              // Comment frame (`: keepalive`), ignore.
              continue;
            }
            if (line.startsWith("event:")) {
              currentEvent = line.slice("event:".length).trim() || "message";
            } else if (line.startsWith("data:")) {
              let chunk = line.slice("data:".length);
              if (chunk.startsWith(" ")) chunk = chunk.slice(1);
              // Counted in characters, which are never more than the
              // bytes they arrived as.
              dataSize += chunk.length;
              if (dataSize > this.maxLineBytes) return this._tooMuch(currentEvent);
              dataLines.push(chunk);
            }
          }
          // Checked after the lines that came before the long one, so
          // a stop whose reason is the long line is known to be a stop.
          if (lines.tooLong && !this.stopped) return this._tooMuch(currentEvent);
        }
      } catch (err) {
        if (this.stopped) return { kind: "stopped" };
        // A connection that a proxy or the network closed ends the
        // read with an error. That is an ordinary end of a stream.
        this._detail(
          "[mesedi.halt_stream] the read of the stream ended with an error (fail-open)",
          { executionId: this.executionId, error: String(err) },
        );
        return { kind: "lost", why: silent ? silentWhy() : describe(err) };
      } finally {
        try { reader.releaseLock(); } catch { /* ignore */ }
      }
      if (this.stopped) return { kind: "stopped" };
      if (silent) {
        return { kind: "lost", why: silentWhy() };
      }
      this._detail(
        "[mesedi.halt_stream] stream closed by the backend",
        { executionId: this.executionId },
      );
      return { kind: "lost", why: "the server closed the stream" };
    } finally {
      // Whatever happened, this attempt leaves no timer and no open
      // request behind. Aborting a request that already ended does
      // nothing.
      clearTimeout(silenceTimer);
      lines.clear();
      try { controller.abort(); } catch { /* ignore */ }
      if (this.controller === controller) this.controller = null;
    }
  }

  /**
   * A line, or the data of one event, passed the size limit. The
   * stream is given up as lost. One case is not a loss: the data
   * belongs to a stop (`event: halt` came before it), so the stop is
   * passed on without its reason, since a stop must stop the run
   * whatever its reason weighs.
   */
  private _tooMuch(currentEvent: string): Outcome {
    if (currentEvent === "halt") {
      this._detail(
        "[mesedi.halt_stream] stop carried a reason too long to keep, passing the stop on without it",
        { executionId: this.executionId },
      );
      this._passOn(GENERIC_REASON);
      return { kind: "halted" };
    }
    this._detail(
      "[mesedi.halt_stream] stream sent more than the reader holds without ending a line or an event",
      { executionId: this.executionId },
    );
    return { kind: "lost", why: `the stream sent more than ${this.maxLineBytes} bytes without ending a line` };
  }

  // ── What the developer is told ──────────────────────────────────

  /**
   * Write one detail line: what the reader does attempt by attempt,
   * which matters only to someone looking into the connection. Written
   * through console.info when the debug setting is on, and not at all
   * when it is off. Every detail line of the reader comes through
   * here, so this is the one place that decides.
   */
  private _detail(message: string, fields: Record<string, unknown>): void {
    if (!this.debug) return;
    console.info(message, fields);
  }

  /**
   * The stream was lost or refused for now. The first time in a run
   * this is the run's one warning; a loss after a reconnect goes to
   * console.info, and each failed attempt in between is a detail line
   * only (in _connectOnce).
   */
  private _noteLost(why: string): void {
    if (!this.warned) {
      this.warned = true;
      console.warn(
        `mesedi: the stop listener for run ${this.executionId} is not connected to ${this.baseUrl} (${why}). ` +
          `A stop sent while the listener is not connected reaches this run only once the listener is ` +
          `connected again, and only from a server that keeps stops; a server that does not keep them ` +
          `never sends it. ` +
          `The SDK keeps trying to reconnect while the run is going.`,
      );
    } else if (!this.lost) {
      console.info(
        `mesedi: the stop listener for run ${this.executionId} lost its connection again (${why}); reconnecting.`,
      );
    }
    this.lost = true;
  }

  /**
   * The stop stream is open and its first line has arrived. Says so
   * only after a loss was reported.
   */
  private _noteConnected(): void {
    if (!this.lost) return;
    this.lost = false;
    console.info(
      `mesedi: the stop listener for run ${this.executionId} is connected again; ` +
        `a stop sent from now on reaches this run.`,
    );
  }

  /**
   * The backend gave an answer that trying again cannot change, so the
   * reader is ending. The run's one warning if none was given yet, a
   * console.info line otherwise.
   */
  private _noteRefused(why: string): void {
    const say = this.warned ? console.info : console.warn;
    this.warned = true;
    this.lost = true;
    say(
      `mesedi: the stop listener for run ${this.executionId} was refused by ${this.baseUrl} (${why}) and has ended, ` +
        `because trying again cannot change that answer. A stop sent for this run will not reach it. ` +
        `Check the API key and the baseUrl.`,
    );
  }

  /**
   * Read the reason out of a stop's data and pass the stop on. Data
   * that cannot be read still stops the run, with the generic reason,
   * and one console.info line says so whatever the debug setting: the
   * stop the person sent arrives without the reason they gave.
   */
  private _dispatchHalt(rawData: string): void {
    let reason = GENERIC_REASON;
    try {
      const data = JSON.parse(rawData);
      if (data && typeof data === "object" && typeof data.reason === "string") {
        reason = data.reason;
      }
    } catch {
      console.info(
        "[mesedi.halt_stream] data was not JSON, using generic reason",
        { executionId: this.executionId, raw: rawData.slice(0, 200) },
      );
    }
    this._passOn(reason);
  }

  /** Hand a stop to the run. What the callback throws goes no further. */
  private _passOn(reason: string): void {
    try {
      this.onHalt(reason);
    } catch (err) {
      console.warn(
        "[mesedi.halt_stream] onHalt callback threw, halt may not have fired",
        { executionId: this.executionId, error: String(err) },
      );
    }
  }
}
