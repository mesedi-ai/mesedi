/**
 * The stop listener keeps its connection for as long as the run goes.
 * Twin of sdk-python/tests/test_halt_stream_reconnect.py and
 * sdk-python/tests/test_halt_stream_limits_and_end.py.
 *
 * A wrapped run with a budget listens on GET /executions/{id}/halt-stream
 * for a stop sent for it. Until 0.17.0 the listener ended
 * for good the first time that connection closed, failed or was
 * refused, and said so only through console.debug: behind any proxy
 * that drops idle connections, a stop pressed afterwards did nothing
 * and nothing told the developer. The rules now, the same in both SDKs:
 *
 *   - a stream that closes, errors or stays silent (45 seconds by
 *     default) is connected again, for as long as the run is going;
 *   - an answer that trying again cannot change (400, 401, 403, 404)
 *     ends the listener;
 *   - one warning per run, the first time the connection is lost or
 *     refused;
 *   - a stop that arrives after a reconnect halts the run as before;
 *   - a stream the server ends on purpose, saying so first with a
 *     stream-end event (it does at the stream's lifetime cap of one
 *     hour), is not a loss: it is connected again at once and nothing
 *     is said unless the debug setting is on (halt_stream_debug.test.ts);
 *   - the listener ends with the run and never holds the process open;
 *   - the listener is connected only when the answer is the stop stream
 *     itself: status 200, an event stream, and the first line every
 *     server writes once the stream is registered. A 200 that is
 *     anything else is a failed attempt like any other;
 *   - the silence limit counts from the last complete line, so bytes
 *     that never end a line do not hold a stream open, and a line that
 *     passes the size limit is given up at once;
 *   - a stream that was connected for a while (5 seconds by default)
 *     and then closed or went silent is connected again at once, so
 *     behind a proxy that cuts idle connections the listener is
 *     connected nearly all the time; the growing wait is for attempts
 *     that fail to connect and for streams that end sooner.
 *
 * Each case runs against a small local server that plays one scripted
 * part per connection. The cases about the process exiting run a real
 * child Node process against the BUILT package in dist/; CI builds
 * before it tests, locally run `npm run build` first.
 */

import { spawn } from "node:child_process";
import { existsSync } from "node:fs";
import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import type { AddressInfo } from "node:net";
import { fileURLToPath } from "node:url";

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { configure, getClient } from "./client.js";
import {
  HaltStreamReader,
  LineBuffer,
  NO_RETRY_STATUSES,
  isEventStream,
  type HaltStreamReaderOptions,
} from "./halt_stream.js";
import { checkpoint } from "./observe.js";
import { wrap } from "./wrap.js";

const RUN = "exec_stoplistener";
const HALT = 'event: halt\ndata: {"reason": "stopped from the dashboard"}\n\n';
// What the server sends before it closes a stream at its lifetime cap.
const STREAM_END = 'event: stream-end\ndata: {"reason":"max_lifetime"}\n\n';
// What a proxy that wants a sign-in answers in place of the stream.
const PAGE = "<html><body>Please sign in to the proxy</body></html>";
// How much the flood and the long stop send; the tests that use them
// set the reader's size limit to SMALL_LIMIT.
const SMALL_LIMIT = 4096;
const FLOOD_BYTES = 64 * 1024;
const DIST_READER = fileURLToPath(new URL("../dist/halt_stream.js", import.meta.url));

/**
 * What one connection to the halt stream does:
 *   "close"      answer 200, send the first line, end the stream
 *   "drop"       answer 200, send the first line, cut the connection
 *   "silent"     answer 200, send the first line, then nothing
 *   "keepalive"  answer 200, then a keepalive comment every 50 ms
 *   "hold"       like "silent", and send a halt when release() is called
 *   "halt"       answer 200, send the first line, then a halt
 *   "announce"   answer 200, send the first line, wait announceAfterMs,
 *                send the stream-end event, end the stream
 *   "announce-now"  like "announce", without the wait
 *   "page"       answer 200 with a web page, end
 *   "other-stream"  answer 200 as an event stream whose first line is
 *                not the stop stream's, then keepalives
 *   "drip"       answer 200, send the first line, then one byte every
 *                20 ms and never a line end
 *   "drip-from-start"  like "drip", without the first line
 *   "flood"      answer 200, send the first line, then FLOOD_BYTES
 *                with no line end, then nothing
 *   "long-stop"  answer 200, send the first line, then a halt whose
 *                reason is FLOOD_BYTES long
 *   "cut-after"  answer 200, send the first line, cut the connection
 *                after cutAfterMs, as a proxy with an idle limit does
 *   "earlier"    what a server from before the stream-end event sends:
 *                its headers and the first line, and a halt when
 *                release() is called
 *   a number     answer with that status and close
 */
type Part =
  | "close" | "drop" | "silent" | "keepalive" | "hold" | "halt" | "announce" | "announce-now"
  | "page" | "other-stream" | "drip" | "drip-from-start" | "flood" | "long-stop" | "earlier" | "cut-after"
  | number;

interface StopStreamServer {
  url: string;
  /** Connections to the halt stream so far. */
  connections: () => number;
  /** Connections to the halt stream that are open now. */
  open: () => number;
  connectedAt: number[];
  /** When each stream-end event was sent. */
  announcedAt: number[];
  /** When each "cut-after" connection was cut. */
  cutAt: number[];
  /** Every other request: method, path, parsed JSON body. */
  others: Array<{ method: string; path: string; body: Record<string, unknown> }>;
  /** Press stop: every "hold" connection now sends its halt. */
  release: () => void;
  close: () => Promise<void>;
}

/** Each halt-stream connection plays the next part of the script; the last part repeats. */
async function stopStreamServer(script: Part[], announceAfterMs = 100, cutAfterMs = 300): Promise<StopStreamServer> {
  const cutAt: number[] = [];
  let connections = 0;
  let open = 0;
  let released = false;
  const connectedAt: number[] = [];
  const announcedAt: number[] = [];
  const timeouts: NodeJS.Timeout[] = [];
  const announce = (res: ServerResponse): void => {
    announcedAt.push(Date.now());
    res.end(STREAM_END);
  };
  const others: StopStreamServer["others"] = [];
  const holding: ServerResponse[] = [];
  const intervals: NodeJS.Timeout[] = [];

  const srv: Server = createServer((req: IncomingMessage, res: ServerResponse) => {
    if (!(req.url ?? "").endsWith("/halt-stream")) {
      let raw = "";
      req.on("data", (c) => (raw += c));
      req.on("end", () => {
        let body: Record<string, unknown> = {};
        try { body = JSON.parse(raw) as Record<string, unknown>; } catch { /* not JSON */ }
        others.push({ method: req.method ?? "", path: req.url ?? "", body });
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end('{"ok":true}');
      });
      return;
    }
    const part = script[Math.min(connections, script.length - 1)]!;
    connections++;
    open++;
    res.on("close", () => open--);
    connectedAt.push(Date.now());
    if (typeof part === "number") {
      res.writeHead(part, { "Content-Length": "0", Connection: "close" });
      res.end();
      return;
    }
    if (part === "page") {
      res.writeHead(200, { "Content-Type": "text/html", "Content-Length": String(PAGE.length), Connection: "close" });
      res.end(PAGE);
      return;
    }
    if (part === "earlier") {
      // The headers a server from before the stream-end event writes;
      // Node, like that server, sends the stream in chunks.
      res.writeHead(200, {
        "Cache-Control": "no-cache, no-transform",
        Connection: "keep-alive",
        "Content-Type": "text/event-stream",
        "X-Accel-Buffering": "no",
      });
      res.write(`: subscribed execution=${RUN}\n\n`);
      if (released) res.end(HALT);
      else holding.push(res);
      return;
    }
    res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
    if (part === "other-stream") {
      res.write("data: hello\n\n");
      intervals.push(setInterval(() => res.write(": keepalive\n\n"), 50));
      return;
    }
    if (part === "drip-from-start") {
      intervals.push(setInterval(() => res.write("x"), 20));
      return;
    }
    res.write(`: subscribed execution=${RUN}\n\n`);
    if (part === "cut-after") {
      timeouts.push(setTimeout(() => {
        cutAt.push(Date.now());
        res.socket?.destroy();
      }, cutAfterMs));
    } else if (part === "drip") {
      intervals.push(setInterval(() => res.write("x"), 20));
    } else if (part === "flood") {
      res.write("x".repeat(FLOOD_BYTES));
    } else if (part === "long-stop") {
      res.end(`event: halt\ndata: {"reason": "${"x".repeat(FLOOD_BYTES)}"}\n\n`);
    } else if (part === "close") {
      res.end();
    } else if (part === "drop") {
      setTimeout(() => res.socket?.destroy(), 20);
    } else if (part === "keepalive") {
      intervals.push(setInterval(() => res.write(": keepalive\n\n"), 50));
    } else if (part === "hold") {
      if (released) res.end(HALT);
      else holding.push(res);
    } else if (part === "halt") {
      res.end(HALT);
    } else if (part === "announce") {
      timeouts.push(setTimeout(() => announce(res), announceAfterMs));
    } else if (part === "announce-now") {
      announce(res);
    }
    // "silent": nothing more.
  });
  await new Promise<void>((r) => srv.listen(0, "127.0.0.1", r));
  return {
    url: `http://127.0.0.1:${(srv.address() as AddressInfo).port}`,
    connections: () => connections,
    open: () => open,
    connectedAt,
    announcedAt,
    cutAt,
    others,
    release: () => {
      released = true;
      for (const res of holding.splice(0)) res.end(HALT);
    },
    close: async () => {
      for (const i of intervals) clearInterval(i);
      for (const t of timeouts) clearTimeout(t);
      srv.closeAllConnections();
      await new Promise<void>((r) => srv.close(() => r()));
    },
  };
}

function readerFor(server: StopStreamServer, opts: Partial<HaltStreamReaderOptions> = {}): HaltStreamReader {
  return new HaltStreamReader({
    executionId: RUN,
    baseUrl: server.url,
    apiKey: "mesedi_sk_stop_listener_test",
    onHalt: () => undefined,
    reconnectFirstMs: 20,
    reconnectMaxMs: 50,
    ...opts,
  });
}

const sleep = (ms: number): Promise<void> => new Promise((r) => setTimeout(r, ms));

async function waitUntil(condition: () => boolean, ms = 5000): Promise<boolean> {
  const deadline = Date.now() + ms;
  while (Date.now() < deadline) {
    if (condition()) return true;
    await sleep(10);
  }
  return condition();
}

/** The text of every call to a console spy. */
function said(spy: ReturnType<typeof vi.spyOn>): string[] {
  return spy.mock.calls.map((call: unknown[]) => String(call[0]));
}

let server: StopStreamServer | undefined;
let reader: HaltStreamReader | undefined;
let warn: ReturnType<typeof vi.spyOn>;
let info: ReturnType<typeof vi.spyOn>;
let debug: ReturnType<typeof vi.spyOn>;

beforeEach(() => {
  warn = vi.spyOn(console, "warn").mockImplementation(() => {});
  info = vi.spyOn(console, "info").mockImplementation(() => {});
  debug = vi.spyOn(console, "debug").mockImplementation(() => {});
});

afterEach(async () => {
  reader?.stop();
  reader = undefined;
  await server?.close();
  server = undefined;
  vi.restoreAllMocks();
});

describe("the stop listener reconnects", () => {
  it("after the server ends the stream", async () => {
    server = await stopStreamServer(["close", "silent"]);
    reader = readerFor(server);
    reader.start();
    expect(await waitUntil(() => server!.connections() >= 2), "never connected again").toBe(true);
  });

  it("after the connection is cut", async () => {
    server = await stopStreamServer(["drop", "silent"]);
    reader = readerFor(server);
    reader.start();
    expect(await waitUntil(() => server!.connections() >= 2), "never connected again").toBe(true);
  });

  it("after the stream stays silent for the silence limit", async () => {
    // The first connection is answered and then sends nothing. After
    // the silence limit (45 seconds by default, 300 ms here) the
    // listener gives it up and connects again.
    server = await stopStreamServer(["silent", "silent"]);
    reader = readerFor(server, { silenceMs: 300 });
    reader.start();
    expect(await waitUntil(() => server!.connections() >= 2), "a silent stream was never connected again").toBe(true);
    expect(server.connectedAt[1]! - server.connectedAt[0]!).toBeGreaterThanOrEqual(290);
  });

  it("and leaves alone a stream that keeps sending keepalives", async () => {
    server = await stopStreamServer(["keepalive"]);
    reader = readerFor(server, { silenceMs: 300 });
    reader.start();
    expect(await waitUntil(() => server!.connections() >= 1)).toBe(true);
    await sleep(1000);
    expect(server.connections()).toBe(1);
  });

  it("when the answer is one that may pass (503, 429)", async () => {
    server = await stopStreamServer([503, 429, "hold"]);
    const reasons: string[] = [];
    reader = readerFor(server, { onHalt: (reason) => reasons.push(reason) });
    reader.start();
    expect(await waitUntil(() => server!.connections() >= 3)).toBe(true);
    server.release();
    expect(await waitUntil(() => reasons.length === 1)).toBe(true);
  });
});

describe("the listener is connected only when the stop stream itself answers", () => {
  it.each(["page", "other-stream"] as const)(
    "takes a 200 answer that is not the stop stream (%s) as a failed attempt",
    async (part) => {
      // Something other than the stop stream answers 200 at the
      // stream's address: a proxy's sign-in page, or an event stream
      // that does not begin as the stop stream does. Each answer is a
      // failed attempt: the run gets its one warning, the next attempt
      // waits as after any failure (here 100 to 200 ms), and the
      // listener never says it is connected.
      server = await stopStreamServer([part]);
      reader = readerFor(server, { reconnectFirstMs: 200, reconnectMaxMs: 200 });
      reader.start();
      await sleep(1000);
      const connections = server.connections();
      reader.stop();
      expect(connections).toBeGreaterThanOrEqual(2);
      expect(connections).toBeLessThanOrEqual(12);
      const warnings = said(warn);
      expect(warnings).toHaveLength(1);
      expect(warnings[0]).toContain("is not connected to");
      expect(warnings[0]).toContain("(the answer was not the stop stream)");
      expect(warnings[0]).toContain(
        "A stop sent while the listener is not connected reaches this run only once the listener is " +
          "connected again, and only from a server that keeps stops; a server that does not keep them never sends it.",
      );
      expect(said(info), "the listener said it was connected").toEqual([]);
    },
  );

  it("says it is connected again only when the stop stream answers", async () => {
    // Two sign-in pages, then the stop stream. The line that a stop
    // now reaches the run is logged once, for the stream, and a stop
    // given then reaches the listener.
    server = await stopStreamServer(["page", "page", "hold"]);
    const reasons: string[] = [];
    reader = readerFor(server, { onHalt: (reason) => reasons.push(reason) });
    reader.start();
    expect(await waitUntil(() => server!.connections() >= 3)).toBe(true);
    expect(await waitUntil(() => said(info).length >= 1)).toBe(true);
    server.release();
    expect(await waitUntil(() => reasons.length === 1)).toBe(true);
    expect(reasons).toEqual(["stopped from the dashboard"]);
    expect(said(warn)).toHaveLength(1);
    expect(said(info)).toEqual([
      `mesedi: the stop listener for run ${RUN} is connected again; a stop sent from now on reaches this run.`,
    ]);
  });

  it("counts a server from before the stream-end event as connected", async () => {
    // The rule asks only for what every server has always sent: 200,
    // the event-stream content type, and the subscribed comment as the
    // first line. Against the answer of an earlier server the listener
    // connects, says so after a loss, and receives a stop.
    server = await stopStreamServer([503, "earlier"]);
    const reasons: string[] = [];
    reader = readerFor(server, { onHalt: (reason) => reasons.push(reason) });
    reader.start();
    expect(await waitUntil(() => said(info).length >= 1), "never connected").toBe(true);
    await sleep(300);
    expect(server.connections(), "an earlier server's stream was not held").toBe(2);
    server.release();
    expect(await waitUntil(() => reasons.length === 1)).toBe(true);
    expect(reasons).toEqual(["stopped from the dashboard"]);
    expect(said(info)).toEqual([
      `mesedi: the stop listener for run ${RUN} is connected again; a stop sent from now on reaches this run.`,
    ]);
  });

  it.each([
    ["text/event-stream", true],
    ["text/event-stream; charset=utf-8", true],
    ["Text/Event-Stream", true],
    ["text/html", false],
    ["application/json", false],
    ["text/event-stream-like", false],
    ["", false],
    [null, false],
  ] as const)("takes only the event-stream content type as the stream (%s)", (contentType, isStream) => {
    expect(isEventStream(contentType)).toBe(isStream);
  });
});

describe("a stream that was connected comes straight back", () => {
  const AGAIN = `mesedi: the stop listener for run ${RUN} is connected again; a stop sent from now on reaches this run.`;

  it("connects again at once after a stream is cut, however often", async () => {
    // A proxy with an idle limit cuts every stream a while after it
    // connected (300 ms here; the stream counts as having been
    // connected after 200). Each time the listener connects again at
    // once, with no wait and no growing wait: across seven cuts no gap
    // is longer than 250 ms, where the wait after a failed attempt
    // would be 500 ms to 8 seconds. The run gets its one warning and
    // one line that it is connected again; the later cuts are detail
    // lines, which the debug setting (off here) would have to ask for.
    server = await stopStreamServer(["cut-after"], 100, 300);
    reader = readerFor(server, { reconnectFirstMs: 1000, reconnectMaxMs: 8000, reconnectAtOnceAfterMs: 200 });
    reader.start();
    expect(
      await waitUntil(() => server!.connections() >= 8, 8000),
      `${server.connections()} connections in 8 seconds: the wait grew after each cut`,
    ).toBe(true);
    reader.stop();
    const gaps = Array.from({ length: 7 }, (_, i) => server!.connectedAt[i + 1]! - server!.cutAt[i]!);
    expect(Math.max(...gaps), `gaps between a cut and the next connection: ${gaps.join(", ")} ms`).toBeLessThan(250);
    expect(said(warn)).toHaveLength(1);
    expect(said(info)).toEqual([AGAIN]);
    expect(said(debug)).toEqual([]);
  }, 12_000);

  it("does not connect in a tight loop to a stream that ends as soon as it connects", async () => {
    // Something accepts every connection, sends the first line and
    // closes. No stream lasts the 5 seconds that earn a reconnect at
    // once, so each is followed by the wait after a failure (here 100
    // to 200 ms), not by as many connections as the machine can make.
    server = await stopStreamServer(["close"]);
    reader = readerFor(server, { reconnectFirstMs: 200, reconnectMaxMs: 200 });
    reader.start();
    await sleep(1000);
    const connections = server.connections();
    reader.stop();
    expect(connections).toBeGreaterThanOrEqual(2);
    expect(connections).toBeLessThanOrEqual(12);
    expect(said(warn)).toHaveLength(1);
  });

  it("tells a reconnect at once that fails as a loss", async () => {
    // Two cuts, then the server refuses for now (503), then a stream.
    // The first cut is the run's warning and the stream after it the
    // line that it is connected again. The second cut comes straight
    // back and is not told. The 503 is a real loss: it goes to
    // console.info, and so does the connection after it.
    server = await stopStreamServer(["cut-after", "cut-after", 503, "silent"], 100, 300);
    reader = readerFor(server, { reconnectAtOnceAfterMs: 200 });
    reader.start();
    expect(await waitUntil(() => said(info).length >= 3, 8000), said(info).join(" | ")).toBe(true);
    await sleep(100);
    expect(said(warn)).toHaveLength(1);
    expect(said(info)).toEqual([
      AGAIN,
      `mesedi: the stop listener for run ${RUN} lost its connection again (HTTP 503); reconnecting.`,
      AGAIN,
    ]);
  });
});

describe("the silence limit counts complete lines", () => {
  it.each(["drip", "drip-from-start"] as const)(
    "does not let bytes that never end a line (%s) hold the stream open",
    async (part) => {
      // The stream sends a byte every 20 ms and never a line end. No
      // complete line arrives, so after the silence limit (300 ms
      // here) the listener gives the stream up and connects again.
      server = await stopStreamServer([part, "silent"]);
      reader = readerFor(server, { silenceMs: 300 });
      reader.start();
      expect(
        await waitUntil(() => server!.connections() >= 2, 3000),
        "a stream that never ended a line was held open",
      ).toBe(true);
      const waited = server.connectedAt[1]! - server.connectedAt[0]!;
      expect(waited).toBeGreaterThanOrEqual(290);
      expect(waited).toBeLessThan(1500);
      const warnings = said(warn);
      expect(warnings).toHaveLength(1);
      expect(warnings[0]).toContain("(no complete line received for 0.3 seconds)");
    },
  );

  it("gives up at once a line that passes the size limit", async () => {
    // The stream sends 64 KiB with no line end and then goes quiet.
    // With the limit at 4 KiB the listener gives the stream up as soon
    // as the line passes it, long before the silence limit of 45
    // seconds.
    server = await stopStreamServer(["flood", "silent"]);
    reader = readerFor(server, { maxLineBytes: SMALL_LIMIT });
    reader.start();
    expect(
      await waitUntil(() => server!.connections() >= 2, 3000),
      "a line longer than the limit was held",
    ).toBe(true);
    const warnings = said(warn);
    expect(warnings).toHaveLength(1);
    expect(warnings[0]).toContain(`(the stream sent more than ${SMALL_LIMIT} bytes without ending a line)`);
  });

  it("still stops the run on a stop whose reason passes the size limit", async () => {
    // A stop must stop the run whatever its reason weighs. A halt
    // whose reason is longer than the limit is passed on without the
    // reason, and nothing is logged as lost.
    server = await stopStreamServer(["long-stop"]);
    const reasons: string[] = [];
    reader = readerFor(server, { maxLineBytes: SMALL_LIMIT, onHalt: (reason) => reasons.push(reason) });
    reader.start();
    expect(await waitUntil(() => reasons.length === 1), "the stop was lost").toBe(true);
    await sleep(100);
    expect(reasons).toEqual(["remote halt"]);
    expect(server.connections()).toBe(1);
    expect(said(warn)).toEqual([]);
    expect(said(info)).toEqual([]);
  });

  const bytes = (text: string): Uint8Array => new TextEncoder().encode(text);

  it("ends a line at LF, CRLF or CR wherever the chunks fall", () => {
    const lines = new LineBuffer(64);
    const got: string[] = [];
    const eAcute = new Uint8Array([0xc3, 0xa9]);
    for (const received of [
      bytes(": sub"), bytes("scribed\n\nevent: ha"), bytes("lt\r"), bytes("\ndata: {}\r\n\r"),
      bytes("\n: keep\ralive\n"), eAcute.subarray(0, 1), new Uint8Array([0xa9, 0x0a]),
    ]) {
      got.push(...lines.feed(received));
    }
    expect(got).toEqual([": subscribed", "", "event: halt", "data: {}", "", ": keep", "alive", "\u00e9"]);
    expect(lines.pending).toBe(0);
  });

  it("holds at most the limit of one line and then lets go", () => {
    const lines = new LineBuffer(8);
    expect(lines.feed(bytes("12345678"))).toEqual([]);
    expect(lines.pending).toBe(8);
    expect(lines.tooLong).toBe(false);
    // The lines that end before the long one are still handed over.
    expect(lines.feed(bytes("\nevent: halt\n" + "x".repeat(9)))).toEqual(["12345678", "event: halt"]);
    expect(lines.tooLong).toBe(true);
    expect(lines.pending).toBe(0);
  });

  it("does not take a long chunk of short lines for a long line", () => {
    const lines = new LineBuffer(8);
    expect(lines.feed(bytes("ab\n".repeat(100)))).toEqual(Array(100).fill("ab"));
    expect(lines.tooLong).toBe(false);
  });
});

describe("a stop that arrives after a reconnect", () => {
  it("reaches the listener, once", async () => {
    server = await stopStreamServer(["close", "hold"]);
    const reasons: string[] = [];
    reader = readerFor(server, { onHalt: (reason) => reasons.push(reason) });
    reader.start();
    expect(await waitUntil(() => server!.connections() >= 2)).toBe(true);
    expect(reasons).toEqual([]);
    server.release();
    expect(await waitUntil(() => reasons.length > 0)).toBe(true);
    expect(reasons).toEqual(["stopped from the dashboard"]);
    // One halt per run: the listener is done and does not connect again.
    await sleep(200);
    expect(server.connections()).toBe(2);
  });

  it("halts a wrapped run exactly as a stop on a first connection does", async () => {
    server = await stopStreamServer(["close", "hold"]);
    const srv = server;
    configure({ apiKey: "mesedi_sk_stop_listener_test", baseUrl: srv.url, flushIntervalMs: 20 });
    let steps = 0;
    const agent = wrap({ budget: { maxWallClockSeconds: 30 } }, async () => {
      for (let step = 0; step < 1000; step++) {
        steps++;
        if (srv.connections() >= 2) srv.release();
        checkpoint("step");
        await sleep(10);
      }
      return "ran to the end";
    });
    try {
      expect(await agent(), "the run was not halted").toBeUndefined();
      expect(steps).toBeLessThan(1000);
      await getClient().flush(5000);
      const ends = srv.others.filter((r) => r.method === "PATCH");
      expect(ends).toHaveLength(1);
      expect(ends[0]!.body["status"]).toBe("halted");
      expect(ends[0]!.body["crash_signature"]).toBe("halt:remote_signal");
    } finally {
      await getClient().shutdown();
    }
  }, 20_000);
});

describe("a stream the server ends on purpose", () => {
  it("is connected again at once, and nothing is said", async () => {
    // The server says it is ending the stream, then ends it. The
    // listener connects again without the wait that follows a loss
    // (here one second at least), with no warning and no info line.
    server = await stopStreamServer(["announce", "keepalive"], 2050);
    reader = readerFor(server, { reconnectFirstMs: 2000, reconnectMaxMs: 2000 });
    reader.start();
    expect(await waitUntil(() => server!.connections() >= 2), "never connected again").toBe(true);
    await sleep(200);
    const waited = server.connectedAt[1]! - server.announcedAt[0]!;
    expect(waited, `reconnected ${waited} ms after the announced end, not at once`).toBeLessThan(500);
    expect(said(warn)).toEqual([]);
    expect(said(info)).toEqual([]);
    expect(said(debug)).toEqual([]);
  });

  it.each([
    { then: 401, text: "was refused by", connections: 2 },
    { then: 503, text: "is not connected to", connections: 3 },
  ])("gives the one warning when the connection after it fails (HTTP $then)", async ({ then, text, connections }) => {
    // The planned end itself says nothing. The connection after it is
    // refused (401) or fails for now (503): that is a loss like any
    // other, and the run gets its one warning.
    server = await stopStreamServer(["announce", then, "silent"]);
    reader = readerFor(server);
    reader.start();
    expect(await waitUntil(() => warn.mock.calls.length >= 1), "no warning").toBe(true);
    await sleep(300); // many times the reconnect wait
    const warnings = said(warn);
    expect(warnings).toHaveLength(1);
    expect(warnings[0]).toContain(text);
    expect(warnings[0]).toContain(`HTTP ${then}`);
    expect(server.connections()).toBe(connections);
    expect(said(info).filter((m) => m.includes("is connected again"))).toHaveLength(then === 401 ? 0 : 1);
  });

  it("still warns when the same close comes without the announcement", async () => {
    server = await stopStreamServer(["close", "silent"]);
    reader = readerFor(server);
    reader.start();
    expect(await waitUntil(() => server!.connections() >= 2)).toBe(true);
    await sleep(100);
    const warnings = said(warn);
    expect(warnings).toHaveLength(1);
    expect(warnings[0]).toContain("is not connected to");
    expect(warnings[0]).toContain("(the server closed the stream)");
  });

  it("passes on a stop that is the first thing on the next stream, and says nothing else", async () => {
    server = await stopStreamServer(["announce", "halt"]);
    const reasons: string[] = [];
    reader = readerFor(server, { onHalt: (reason) => reasons.push(reason) });
    reader.start();
    expect(await waitUntil(() => reasons.length > 0)).toBe(true);
    expect(reasons).toEqual(["stopped from the dashboard"]);
    await sleep(200);
    expect(server.connections()).toBe(2);
    expect(said(warn)).toEqual([]);
    expect(said(info)).toEqual([]);
  });

  it("halts a wrapped run with a stop that follows it", async () => {
    server = await stopStreamServer(["announce", "halt"]);
    const srv = server;
    configure({ apiKey: "mesedi_sk_stop_listener_test", baseUrl: srv.url, flushIntervalMs: 20 });
    let steps = 0;
    const agent = wrap({ budget: { maxWallClockSeconds: 30 } }, async () => {
      for (let step = 0; step < 1000; step++) {
        steps++;
        checkpoint("step");
        await sleep(10);
      }
      return "ran to the end";
    });
    try {
      expect(await agent(), "the run was not halted").toBeUndefined();
      expect(steps).toBeLessThan(1000);
      expect(srv.connections()).toBe(2);
      await getClient().flush(5000);
      const ends = srv.others.filter((r) => r.method === "PATCH");
      expect(ends).toHaveLength(1);
      expect(ends[0]!.body["status"]).toBe("halted");
      expect(ends[0]!.body["crash_signature"]).toBe("halt:remote_signal");
      expect(said(warn)).toEqual([]);
    } finally {
      await getClient().shutdown();
    }
  }, 20_000);

  it("is treated as before when the server is from before the announcement", async () => {
    // An older server closes its stream at the cap without a word. The
    // listener warns once, connects again, says it is connected again,
    // and a stop given then reaches it.
    server = await stopStreamServer(["close", "hold"]);
    const reasons: string[] = [];
    reader = readerFor(server, { onHalt: (reason) => reasons.push(reason) });
    reader.start();
    expect(await waitUntil(() => server!.connections() >= 2 && info.mock.calls.length >= 1)).toBe(true);
    server.release();
    expect(await waitUntil(() => reasons.length > 0)).toBe(true);
    expect(reasons).toEqual(["stopped from the dashboard"]);
    expect(said(warn)).toHaveLength(1);
    expect(said(info)).toEqual([
      `mesedi: the stop listener for run ${RUN} is connected again; a stop sent from now on reaches this run.`,
    ]);
  });

  it("is not connected in a tight loop when it is announced the moment a stream opens", async () => {
    // The server announces a planned end only on a stream that has
    // been open for an hour. Something that answers every connection
    // with the event straight away is connected again at the pace of
    // any other reconnect (here 100 to 200 ms apart), still without a
    // warning, and not as fast as the machine can.
    server = await stopStreamServer(["announce-now"]);
    reader = readerFor(server, { reconnectFirstMs: 200, reconnectMaxMs: 200 });
    reader.start();
    await sleep(1000);
    const connections = server.connections();
    expect(connections).toBeGreaterThanOrEqual(2);
    expect(connections, `${connections} connections in one second`).toBeLessThanOrEqual(12);
    expect(said(warn)).toEqual([]);
    expect(said(info)).toEqual([]);
  });
});

describe("an answer that trying again cannot change", () => {
  it("is 400, 401, 403 or 404", () => {
    expect([...NO_RETRY_STATUSES].sort()).toEqual([400, 401, 403, 404]);
  });

  for (const status of [400, 401, 403, 404]) {
    it(`ends the listener without a retry loop (HTTP ${status})`, async () => {
      server = await stopStreamServer([status]);
      reader = readerFor(server);
      reader.start();
      expect(await waitUntil(() => warn.mock.calls.length >= 1)).toBe(true);
      await sleep(300); // many times the reconnect wait
      expect(server.connections(), `HTTP ${status} was retried`).toBe(1);
      const warnings = said(warn);
      expect(warnings).toHaveLength(1);
      expect(warnings[0]).toContain(`HTTP ${status}`);
      expect(warnings[0]).toContain("A stop sent for this run will not reach it");
    });
  }
});

describe("what the developer is told", () => {
  it("is exactly one warning per run, however often the stream is lost", async () => {
    // Lost, refused for now, connected again, lost again: one warning
    // for the run, in plain words. The rest goes to console.info.
    server = await stopStreamServer(["close", 503, 503, "drop", "close", "silent"]);
    reader = readerFor(server);
    reader.start();
    expect(await waitUntil(() => server!.connections() >= 6)).toBe(true);
    await sleep(100);
    const warnings = said(warn);
    expect(warnings).toHaveLength(1);
    expect(warnings[0]).toContain(RUN);
    expect(warnings[0]).toContain(
      "A stop sent while the listener is not connected reaches this run only once",
    );
    const infos = said(info);
    expect(infos.filter((m) => m.includes("is connected again")).length).toBeGreaterThanOrEqual(2);
    expect(infos.filter((m) => m.includes("lost its connection again")).length).toBeGreaterThanOrEqual(2);
  });

  it.each(["lost", "refused"] as const)(
    "is nothing when an attempt ends as %s while the run is ending",
    async (kind) => {
      // stop() can arrive while an attempt is ending as lost or
      // refused. The run is over by then: no warning, no further attempt.
      reader = new HaltStreamReader({
        executionId: RUN,
        baseUrl: "http://127.0.0.1:9",
        apiKey: "mesedi_sk_stop_listener_test",
        onHalt: () => undefined,
        reconnectFirstMs: 10,
        reconnectMaxMs: 10,
      });
      const r = reader;
      let attempts = 0;
      const inner = r as unknown as {
        _connectOnce(): Promise<{ kind: string; why: string }>;
        _run(): Promise<void>;
      };
      inner._connectOnce = async () => {
        attempts++;
        if (attempts === 1) r.stop();
        return { kind, why: kind === "lost" ? "HTTP 503" : "HTTP 401" };
      };
      await inner._run();
      expect(attempts).toBe(1);
      expect(said(warn)).toEqual([]);
      expect(said(info)).toEqual([]);
    },
  );

  it("is nothing when the stream never fails", async () => {
    server = await stopStreamServer(["keepalive"]);
    reader = readerFor(server);
    reader.start();
    expect(await waitUntil(() => server!.connections() >= 1)).toBe(true);
    await sleep(300);
    reader.stop();
    await sleep(50);
    expect(said(warn)).toEqual([]);
    expect(said(info)).toEqual([]);
  });
});

describe("the listener ends with the run", () => {
  it("does not connect again after stop() while connected", async () => {
    server = await stopStreamServer(["keepalive"]);
    reader = readerFor(server);
    reader.start();
    expect(await waitUntil(() => server!.connections() >= 1)).toBe(true);
    await sleep(100);
    reader.stop();
    await sleep(300);
    expect(server.connections()).toBe(1);
    expect(said(warn)).toEqual([]);
  });

  it("does not connect again after stop() between attempts", async () => {
    server = await stopStreamServer([503]);
    reader = readerFor(server, { reconnectFirstMs: 200, reconnectMaxMs: 200 });
    reader.start();
    expect(await waitUntil(() => server!.connections() >= 1)).toBe(true);
    await sleep(30); // the listener is now in its wait
    reader.stop();
    await sleep(500);
    expect(server.connections()).toBe(1);
  });

  /**
   * Run the listener's loop directly, so the case can see the moment
   * it ends, and record every timer set and cleared meanwhile. The
   * listener's own timers are told apart by delays nothing else uses.
   */
  async function loopWithTimersWatched(
    part: Part,
    opts: Partial<HaltStreamReaderOptions>,
    isOurs: (delayMs: number) => boolean,
  ): Promise<{ ended: boolean; ours: unknown[]; cleared: unknown[] }> {
    const setSpy = vi.spyOn(globalThis, "setTimeout");
    const clearSpy = vi.spyOn(globalThis, "clearTimeout");
    const ours = (): unknown[] =>
      setSpy.mock.calls
        .map((call, i) => ({ delay: call[1] as number, handle: setSpy.mock.results[i]?.value as unknown }))
        .filter((t) => isOurs(t.delay))
        .map((t) => t.handle);
    server = await stopStreamServer([part]);
    reader = readerFor(server, opts);
    const loop = (reader as unknown as { _run(): Promise<void> })._run();
    expect(await waitUntil(() => server!.connections() >= 1 && ours().length >= 1)).toBe(true);
    await sleep(50);
    reader.stop();
    const ended = await Promise.race([loop.then(() => true), sleep(1000).then(() => false)]);
    return { ended, ours: ours(), cleared: clearSpy.mock.calls.map((call) => call[0] as unknown) };
  }

  it("ends its wait between attempts at once on stop(), and leaves no timer", async () => {
    // The wait would last over an hour; stop() must end it now.
    const { ended, ours, cleared } = await loopWithTimersWatched(
      503,
      { reconnectFirstMs: 7_777_000, reconnectMaxMs: 7_777_000 },
      (delay) => delay >= 3_888_500 && delay <= 7_777_000,
    );
    expect(ended, "the listener sat out its wait after stop()").toBe(true);
    expect(ours).toHaveLength(1);
    for (const timer of ours) expect(cleared).toContain(timer);
  });

  it("ends its read of an open stream at once on stop(), and leaves no timer", async () => {
    const { ended, ours, cleared } = await loopWithTimersWatched(
      "silent",
      { silenceMs: 9_999_000 },
      (delay) => delay === 9_999_000,
    );
    expect(ended, "the listener kept reading after stop()").toBe(true);
    // One timer when the stream opened and one more per chunk received.
    expect(ours.length).toBeGreaterThanOrEqual(1);
    for (const timer of ours) expect(cleared).toContain(timer);
  });

  it("ends the listener of a wrapped run when the run ends", async () => {
    // The stream stays open and silent, so only stop() can end it
    // before the silence limit of 45 seconds.
    server = await stopStreamServer(["silent"]);
    const srv = server;
    configure({ apiKey: "mesedi_sk_stop_listener_test", baseUrl: srv.url, flushIntervalMs: 20 });
    let openDuringRun = 0;
    const agent = wrap({ budget: { maxWallClockSeconds: 30 } }, async () => {
      await waitUntil(() => srv.open() === 1);
      openDuringRun = srv.open();
      return "done";
    });
    try {
      expect(await agent()).toBe("done");
      expect(openDuringRun, "the run never had its listener connected").toBe(1);
      expect(await waitUntil(() => srv.open() === 0, 2000), "the listener outlived its run").toBe(true);
      expect(srv.connections()).toBe(1);
    } finally {
      await getClient().shutdown();
    }
  }, 20_000);

  it("needs the built package for the process cases", () => {
    expect(existsSync(DIST_READER), `${DIST_READER} missing: run npm run build`).toBe(true);
  });

  /**
   * A child process that starts one listener and then has nothing else
   * to do. It must exit by itself: a timer or request the listener left
   * behind would hold it open until the test kills it.
   */
  async function runChild(url: string, opts: string, thenStop: boolean): Promise<{ out: string; seconds: number; killed: boolean }> {
    const script = `
      import { HaltStreamReader } from ${JSON.stringify(DIST_READER)};
      console.warn = () => {};
      const reader = new HaltStreamReader({
        executionId: "exec_child", baseUrl: ${JSON.stringify(url)},
        apiKey: "mesedi_sk_stop_listener_test", onHalt: () => {}, ${opts}
      });
      reader.start();
      await new Promise((r) => setTimeout(r, 400));
      ${thenStop ? "reader.stop();" : ""}
      console.log("main finished");
    `;
    const started = Date.now();
    return new Promise((resolve, reject) => {
      const child = spawn(process.execPath, ["--input-type=module", "-e", script]);
      let out = "";
      let killed = false;
      child.stdout.on("data", (d) => (out += d));
      child.stderr.on("data", (d) => (out += d));
      const kill = setTimeout(() => {
        killed = true;
        child.kill("SIGKILL");
      }, 8000);
      child.on("error", reject);
      child.on("close", () => {
        clearTimeout(kill);
        resolve({ out, seconds: (Date.now() - started) / 1000, killed });
      });
    });
  }

  it("lets the process exit after stop() during a long wait between attempts", async () => {
    server = await stopStreamServer([503]);
    const { out, seconds, killed } = await runChild(server.url, "reconnectFirstMs: 60000, reconnectMaxMs: 60000", true);
    expect(out).toContain("main finished");
    expect(killed, `the process was still open after ${seconds.toFixed(1)}s`).toBe(false);
    expect(seconds).toBeLessThan(5);
    expect(server.connections()).toBe(1);
  }, 20_000);

  it("lets the process exit after stop() while the stream is open", async () => {
    // A silent stream: nothing arrives that could end the read by
    // itself, so only stop() can let go of the connection.
    server = await stopStreamServer(["silent"]);
    const { out, seconds, killed } = await runChild(server.url, "", true);
    expect(out).toContain("main finished");
    expect(killed, `the process was still open after ${seconds.toFixed(1)}s`).toBe(false);
    expect(seconds).toBeLessThan(5);
  }, 20_000);

  it("never holds the process open on its wait between attempts, even without stop()", async () => {
    server = await stopStreamServer([503]);
    const { out, seconds, killed } = await runChild(server.url, "reconnectFirstMs: 60000, reconnectMaxMs: 60000", false);
    expect(out).toContain("main finished");
    expect(killed, `the process was still open after ${seconds.toFixed(1)}s`).toBe(false);
    expect(seconds).toBeLessThan(5);
  }, 20_000);
});
