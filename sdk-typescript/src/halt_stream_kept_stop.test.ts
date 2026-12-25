/**
 * A stop the server kept for a run stops the run when the listener
 * connects. Twin of sdk-python/tests/test_halt_stream_kept_stop.py.
 *
 * A server that keeps stops saves a stop on the run and sends it to
 * every stream that connects for that run while the run is going,
 * right after the stream's first line. So the stop can be the first
 * thing a listener hears: on its first connection, when the stop was
 * sent before the listener had connected, and on a later connection,
 * when the stop was sent while the listener was between two
 * connections.
 *
 * The server here plays both ways the two writes can arrive: the first
 * line and the stop in two writes ("halt"), and both in one write
 * ("stop-at-once").
 */

import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import type { AddressInfo } from "node:net";

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { configure, getClient } from "./client.js";
import { HaltStreamReader } from "./halt_stream.js";
import { checkpoint } from "./observe.js";
import { wrap } from "./wrap.js";

const RUN = "exec_stoplistener_kept";
const KEY = "mesedi_sk_stop_listener_test";
const HALT = 'event: halt\ndata: {"reason": "stopped from the dashboard"}\n\n';
const STREAM_END = 'event: stream-end\ndata: {"reason":"max_lifetime"}\n\n';
const PAGE = "<html><body>Please sign in to the proxy</body></html>";

/**
 * What one connection to the halt stream does:
 *   "halt"          answer 200, send the first line, then a halt in a
 *                   second write
 *   "stop-at-once"  answer 200 with the first line and a halt in one
 *                   write
 *   "close"         answer 200, send the first line, end the stream
 *   "announce-now"  answer 200, send the first line and the stream-end
 *                   event, end the stream
 *   "page"          answer 200 with a web page, end
 *   "silent"        answer 200, send the first line, then nothing
 *   a number        answer with that status and close
 */
type Part = "halt" | "stop-at-once" | "close" | "announce-now" | "page" | "silent" | number;

/** The two ways a kept stop can arrive after the stream's first line. */
const AT_ONCE: Part[] = ["halt", "stop-at-once"];
/**
 * What can come before the connection that brings the kept stop: the
 * stream is closed, the stream is ended on purpose at its lifetime
 * cap, the server refuses for now, or something else answers in its
 * place.
 */
const BEFORE: Part[] = ["close", "announce-now", 503, "page"];

interface KeptStopServer {
  url: string;
  /** Connections to the halt stream so far. */
  connections: () => number;
  /** Every other request: method and parsed JSON body. */
  others: Array<{ method: string; body: Record<string, unknown> }>;
  close: () => Promise<void>;
}

/** Each halt-stream connection plays the next part of the script; the last part repeats. */
async function keptStopServer(script: Part[]): Promise<KeptStopServer> {
  let connections = 0;
  const others: KeptStopServer["others"] = [];
  const srv: Server = createServer((req: IncomingMessage, res: ServerResponse) => {
    if (!(req.url ?? "").endsWith("/halt-stream")) {
      let raw = "";
      req.on("data", (c) => (raw += c));
      req.on("end", () => {
        let body: Record<string, unknown> = {};
        try { body = JSON.parse(raw) as Record<string, unknown>; } catch { /* not JSON */ }
        others.push({ method: req.method ?? "", body });
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end('{"ok":true}');
      });
      return;
    }
    // The server's first line names the run the stream is for.
    const run = (req.url ?? "").split("/").at(-2) ?? "";
    const first = `: subscribed execution=${run}\n\n`;
    const part = script[Math.min(connections, script.length - 1)]!;
    connections++;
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
    res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
    if (part === "stop-at-once") {
      res.end(first + HALT);
      return;
    }
    res.write(first);
    if (part === "halt") res.end(HALT);
    else if (part === "close") res.end();
    else if (part === "announce-now") res.end(STREAM_END);
    // "silent": nothing more.
  });
  await new Promise<void>((r) => srv.listen(0, "127.0.0.1", r));
  return {
    url: `http://127.0.0.1:${(srv.address() as AddressInfo).port}`,
    connections: () => connections,
    others,
    close: async () => {
      srv.closeAllConnections();
      await new Promise<void>((r) => srv.close(() => r()));
    },
  };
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

let server: KeptStopServer | undefined;
let reader: HaltStreamReader | undefined;
let warn: ReturnType<typeof vi.spyOn>;
let info: ReturnType<typeof vi.spyOn>;

beforeEach(() => {
  warn = vi.spyOn(console, "warn").mockImplementation(() => {});
  info = vi.spyOn(console, "info").mockImplementation(() => {});
});

afterEach(async () => {
  reader?.stop();
  reader = undefined;
  await server?.close();
  server = undefined;
  vi.restoreAllMocks();
});

/** A listener for RUN that records each stop it is handed. */
function listen(srv: KeptStopServer, reasons: string[]): HaltStreamReader {
  return new HaltStreamReader({
    executionId: RUN,
    baseUrl: srv.url,
    apiKey: KEY,
    onHalt: (reason) => reasons.push(reason),
    reconnectFirstMs: 20,
    reconnectMaxMs: 50,
  });
}

describe("a stop the server kept for the run", () => {
  it.each(AT_ONCE)("reaches the listener on its first connection (%s)", async (part) => {
    // The stop was sent before the listener connected. It arrives
    // right after the first line of the first stream: the listener
    // hands it on once, does not connect again, and says nothing,
    // because nothing was lost.
    server = await keptStopServer([part, "silent"]);
    const reasons: string[] = [];
    reader = listen(server, reasons);
    reader.start();
    expect(await waitUntil(() => reasons.length > 0), "the kept stop never reached the listener").toBe(true);
    await sleep(200);
    expect(reasons).toEqual(["stopped from the dashboard"]);
    expect(server.connections()).toBe(1);
    expect(said(warn)).toEqual([]);
    expect(said(info)).toEqual([]);
  });

  describe.each(BEFORE)("on the connection after %s", (before) => {
    it.each(AT_ONCE)("reaches the listener (%s)", async (part) => {
      // The stop was sent while the listener was between connections.
      // The connection that follows brings it right after its first
      // line: the listener hands it on once and is done.
      server = await keptStopServer([before, part, "silent"]);
      const reasons: string[] = [];
      reader = listen(server, reasons);
      reader.start();
      expect(await waitUntil(() => reasons.length > 0), "the kept stop never reached the listener").toBe(true);
      await sleep(200);
      expect(reasons).toEqual(["stopped from the dashboard"]);
      expect(server.connections()).toBe(2);
      // A planned end is not a loss, so it brings no warning; each of
      // the others is the run's one warning, and its words are true of
      // what happened next: the stop reached the run once the listener
      // was connected again.
      const warnings = said(warn);
      if (before === "announce-now") {
        expect(warnings).toEqual([]);
      } else {
        expect(warnings).toHaveLength(1);
        expect(warnings[0]).toContain(`the stop listener for run ${RUN} is not connected to`);
        expect(warnings[0]).toContain("reaches this run only once the listener is connected again");
      }
    });
  });

  // End to end through wrap(): the stop is the first thing the run's
  // listener hears, on its first connection (nothing before it) or on
  // the connection after a loss, and the run ends as halted by a
  // remote signal.
  const beforeARun: Array<{ what: string; before: Part[] }> = [
    { what: "nothing", before: [] },
    { what: "a closed stream", before: ["close"] },
    { what: "a planned end", before: ["announce-now"] },
    { what: "a 503", before: [503] },
  ];
  describe.each(beforeARun)("with $what before it", ({ before }) => {
    it.each(AT_ONCE)("halts a wrapped run (%s)", async (part) => {
      server = await keptStopServer([...before, part, "silent"]);
      const srv = server;
      configure({ apiKey: KEY, baseUrl: srv.url, flushIntervalMs: 20 });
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
        expect(srv.connections()).toBe(before.length + 1);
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
});
