/**
 * The stop listener's detail lines and the debug setting.
 *
 * What the listener does attempt by attempt (a failed attempt, a
 * reconnect at once, the planned end of a stream, a stream given up at
 * a limit) is a detail line. The rules:
 *
 *   - with the debug setting off, the default, no detail line is
 *     written by any console method;
 *   - with it on, each is written through console.info, text and
 *     fields as the listener gives them;
 *   - the setting is `debug: true` in configure(), or MESEDI_DEBUG set
 *     to "1", "true" or "yes"; a value given in code wins over the
 *     environment, and wrap() hands the setting to the listener;
 *   - a stop whose data could not be read still stops the run, and one
 *     console.info line says so whatever the setting;
 *   - the run's one warning and the lines about a connection lost
 *     again, connected again or refused are written whatever the
 *     setting.
 *
 * The listener's other rules are in halt_stream.test.ts. The Python
 * SDK has no such setting: it logs the same lines at debug level on
 * the logger "mesedi.halt_stream".
 */

import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import type { AddressInfo } from "node:net";

import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";

import { MesediClient, configure, getClient } from "./client.js";
import { HaltStreamReader, type HaltStreamReaderOptions } from "./halt_stream.js";
import { wrap } from "./wrap.js";

const RUN = "exec_stoplistener_detail";
const KEY = "mesedi_sk_stop_listener_test";
const STREAM_END = 'event: stream-end\ndata: {"reason":"max_lifetime"}\n\n';
// How long a "cut-after" stream lives, and after how long the readers
// of those cases count a stream as having been connected.
const CUT_AFTER_MS = 200;
const CONNECTED_AFTER_MS = 100;
// What the long stop sends; its reader's size limit is SMALL_LIMIT.
const SMALL_LIMIT = 4096;
const LONG_REASON_BYTES = 64 * 1024;

// Every detail line begins with this. Two lines that are printed
// whatever the setting begin with it too: the one for a stop whose
// data could not be read, and the warning for a stop callback that
// throws.
const DETAIL = "[mesedi.halt_stream]";
const REJECTED = `${DETAIL} subscription rejected by backend`;
const AT_ONCE = `${DETAIL} stream ended after it was connected, connecting again at once`;
const PLANNED = `${DETAIL} stream ended by the backend as planned, connecting again`;
const TOO_LONG = `${DETAIL} stop carried a reason too long to keep, passing the stop on without it`;
const NOT_JSON = `${DETAIL} data was not JSON, using generic reason`;
const AGAIN = `mesedi: the stop listener for run ${RUN} is connected again; a stop sent from now on reaches this run.`;
const LOST_AGAIN = `mesedi: the stop listener for run ${RUN} lost its connection again (the server closed the stream); reconnecting.`;

/**
 * What one connection to the halt stream does:
 *   "close"      answer 200, send the first line, end the stream
 *   "silent"     answer 200, send the first line, then nothing
 *   "cut-after"  answer 200, send the first line, cut the connection
 *                after CUT_AFTER_MS, as a proxy with an idle limit does
 *   "announce"   answer 200, send the first line, wait 100 ms, send the
 *                stream-end event, end the stream
 *   "bad-stop"   answer 200, send the first line, then a halt whose
 *                data is not JSON
 *   "long-stop"  answer 200, send the first line, then a halt whose
 *                reason is LONG_REASON_BYTES long
 *   a number     answer with that status and close
 */
type Part = "close" | "silent" | "cut-after" | "announce" | "bad-stop" | "long-stop" | number;

interface StopStreamServer {
  url: string;
  /** Connections to the halt stream so far. */
  connections: () => number;
  close: () => Promise<void>;
}

/** Each halt-stream connection plays the next part of the script; the last part repeats. */
async function stopStreamServer(script: Part[]): Promise<StopStreamServer> {
  let connections = 0;
  const timeouts: NodeJS.Timeout[] = [];
  const srv: Server = createServer((req: IncomingMessage, res: ServerResponse) => {
    if (!(req.url ?? "").endsWith("/halt-stream")) {
      // The start, the events and the end of a wrapped run.
      req.resume();
      req.on("end", () => {
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end('{"ok":true}');
      });
      return;
    }
    const part = script[Math.min(connections, script.length - 1)]!;
    connections++;
    if (typeof part === "number") {
      res.writeHead(part, { "Content-Length": "0", Connection: "close" });
      res.end();
      return;
    }
    res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
    res.write(`: subscribed execution=${RUN}\n\n`);
    if (part === "close") {
      res.end();
    } else if (part === "cut-after") {
      timeouts.push(setTimeout(() => res.socket?.destroy(), CUT_AFTER_MS));
    } else if (part === "announce") {
      timeouts.push(setTimeout(() => res.end(STREAM_END), 100));
    } else if (part === "bad-stop") {
      res.end("event: halt\ndata: not json\n\n");
    } else if (part === "long-stop") {
      res.end(`event: halt\ndata: {"reason": "${"x".repeat(LONG_REASON_BYTES)}"}\n\n`);
    }
    // "silent": nothing more.
  });
  await new Promise<void>((r) => srv.listen(0, "127.0.0.1", r));
  return {
    url: `http://127.0.0.1:${(srv.address() as AddressInfo).port}`,
    connections: () => connections,
    close: async () => {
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
    apiKey: KEY,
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

type Spy = ReturnType<typeof vi.spyOn>;

/** The text of every call to a console spy. */
function said(spy: Spy): string[] {
  return spy.mock.calls.map((call: unknown[]) => String(call[0]));
}

/** The detail lines among the calls to a console spy. */
function details(spy: Spy): string[] {
  return said(spy).filter((line) => line.startsWith(DETAIL));
}

/** Every other line among the calls to a console spy. */
function others(spy: Spy): string[] {
  return said(spy).filter((line) => !line.startsWith(DETAIL));
}

/** The fields the first call with this text was given. */
function fieldsOf(spy: Spy, text: string): unknown {
  return spy.mock.calls.find((call: unknown[]) => call[0] === text)?.[1];
}

let server: StopStreamServer | undefined;
let reader: HaltStreamReader | undefined;
let warn: Spy;
let info: Spy;
let debug: Spy;
let log: Spy;
let error: Spy;
const savedEnv = process.env["MESEDI_DEBUG"];

// Every client adds one "beforeExit" listener to the process, and the
// cases about the setting make one client each.
const savedMaxListeners = process.getMaxListeners();
beforeAll(() => {
  process.setMaxListeners(100);
});
afterAll(() => {
  process.setMaxListeners(savedMaxListeners);
});

beforeEach(() => {
  delete process.env["MESEDI_DEBUG"];
  warn = vi.spyOn(console, "warn").mockImplementation(() => {});
  info = vi.spyOn(console, "info").mockImplementation(() => {});
  debug = vi.spyOn(console, "debug").mockImplementation(() => {});
  log = vi.spyOn(console, "log").mockImplementation(() => {});
  error = vi.spyOn(console, "error").mockImplementation(() => {});
});

afterEach(async () => {
  reader?.stop();
  reader = undefined;
  await server?.close();
  server = undefined;
  vi.restoreAllMocks();
  if (savedEnv === undefined) delete process.env["MESEDI_DEBUG"];
  else process.env["MESEDI_DEBUG"] = savedEnv;
});

/** No console method other than warn and info was used at all. */
function expectNothingElsewhere(): void {
  expect(said(debug)).toEqual([]);
  expect(said(log)).toEqual([]);
  expect(said(error)).toEqual([]);
}

/** A failed attempt: the server refuses for now, then the stream opens. */
async function failedAttempt(on: boolean): Promise<void> {
  server = await stopStreamServer([503, "silent"]);
  reader = readerFor(server, { debug: on });
  reader.start();
  expect(await waitUntil(() => said(info).includes(AGAIN)), "never connected").toBe(true);
  await sleep(50);
}

/** A reconnect at once: a proxy cuts every stream a while after it connected. */
async function reconnectsAtOnce(on: boolean): Promise<void> {
  server = await stopStreamServer(["cut-after"]);
  reader = readerFor(server, { debug: on, reconnectAtOnceAfterMs: CONNECTED_AFTER_MS });
  reader.start();
  expect(await waitUntil(() => server!.connections() >= 4), `${server.connections()} connections`).toBe(true);
  reader.stop();
}

/** The planned end: the server says it is ending the stream, then ends it. */
async function plannedEnd(on: boolean): Promise<void> {
  server = await stopStreamServer(["announce", "silent"]);
  reader = readerFor(server, { debug: on });
  reader.start();
  expect(await waitUntil(() => server!.connections() >= 2), "never connected again").toBe(true);
  await sleep(50);
}

describe("with the debug setting off", () => {
  it("writes no detail line for a failed attempt", async () => {
    await failedAttempt(false);
    expect(said(warn)).toHaveLength(1);
    expect(said(warn)[0]).toContain("(HTTP 503)");
    expect(said(info)).toEqual([AGAIN]);
    expect(details(warn)).toEqual([]);
    expectNothingElsewhere();
  });

  it("writes no detail line for a reconnect at once", async () => {
    await reconnectsAtOnce(false);
    expect(said(warn)).toHaveLength(1);
    expect(said(info)).toEqual([AGAIN]);
    expect(details(warn)).toEqual([]);
    expectNothingElsewhere();
  });

  it("writes nothing at all for the planned end of a stream", async () => {
    await plannedEnd(false);
    expect(said(warn)).toEqual([]);
    expect(said(info)).toEqual([]);
    expectNothingElsewhere();
  });

  it("is what a reader gets when it is told nothing about the setting", async () => {
    server = await stopStreamServer([503, "silent"]);
    reader = readerFor(server);
    reader.start();
    expect(await waitUntil(() => said(info).includes(AGAIN)), "never connected").toBe(true);
    expect(said(info)).toEqual([AGAIN]);
    expectNothingElsewhere();
  });
});

describe("with the debug setting on", () => {
  it("writes the detail line of a failed attempt through console.info", async () => {
    await failedAttempt(true);
    expect(details(info)).toEqual([REJECTED]);
    expect(fieldsOf(info, REJECTED)).toEqual({ executionId: RUN, status: 503 });
    expect(others(info)).toEqual([AGAIN]);
    expect(said(warn)).toHaveLength(1);
    expectNothingElsewhere();
  });

  it("writes the detail line of a reconnect at once through console.info", async () => {
    await reconnectsAtOnce(true);
    // The first cut is the run's warning. Each later one is this line.
    expect(details(info).filter((line) => line === AT_ONCE).length).toBeGreaterThanOrEqual(2);
    const fields = fieldsOf(info, AT_ONCE) as { executionId: string; why: string; connectedMs: number };
    expect(fields.executionId).toBe(RUN);
    expect(fields.why).not.toBe("");
    expect(fields.connectedMs).toBeGreaterThanOrEqual(CONNECTED_AFTER_MS);
    expect(details(info).filter((line) => line.includes("crash"))).toEqual([]);
    expect(others(info)).toEqual([AGAIN]);
    expect(said(warn)).toHaveLength(1);
    expectNothingElsewhere();
  });

  it("writes the detail line of the planned end through console.info", async () => {
    await plannedEnd(true);
    expect(said(info)).toEqual([PLANNED]);
    expect(fieldsOf(info, PLANNED)).toEqual({ executionId: RUN });
    expect(said(warn)).toEqual([]);
    expectNothingElsewhere();
  });

  it("writes one detail line for a stop whose reason was too long to keep", async () => {
    server = await stopStreamServer(["long-stop"]);
    const reasons: string[] = [];
    reader = readerFor(server, { debug: true, maxLineBytes: SMALL_LIMIT, onHalt: (reason) => reasons.push(reason) });
    reader.start();
    expect(await waitUntil(() => reasons.length === 1), "the stop was lost").toBe(true);
    await sleep(50);
    expect(reasons).toEqual(["remote halt"]);
    expect(said(info)).toEqual([TOO_LONG]);
    expect(said(warn)).toEqual([]);
    expectNothingElsewhere();
  });
});

describe("the setting and its environment variable", () => {
  const cases: Array<[string | undefined, boolean | undefined, boolean]> = [
    [undefined, undefined, false],
    ["1", undefined, true],
    ["true", undefined, true],
    ["Yes", undefined, true],
    [" TRUE ", undefined, true],
    ["0", undefined, false],
    ["false", undefined, false],
    ["no", undefined, false],
    ["", undefined, false],
    ["on", undefined, false],
    ["1", false, false],
    ["0", true, true],
    [undefined, true, true],
  ];
  for (const [env, option, expected] of cases) {
    it(`MESEDI_DEBUG=${JSON.stringify(env)}, debug: ${String(option)} gives ${String(expected)}`, async () => {
      if (env !== undefined) process.env["MESEDI_DEBUG"] = env;
      const client = new MesediClient({
        apiKey: KEY,
        baseUrl: "http://127.0.0.1:9",
        ...(option === undefined ? {} : { debug: option }),
      });
      try {
        expect(client.debug).toBe(expected);
      } finally {
        await client.shutdown(50);
      }
    });
  }

  const wrapped: Array<[string, string | undefined, boolean | undefined, string[]]> = [
    ["switched on by the environment", "1", undefined, [REJECTED]],
    ["switched on in configure()", undefined, true, [REJECTED]],
    ["left off", undefined, undefined, []],
    ["switched off in configure() over the environment", "1", false, []],
  ];
  for (const [name, env, option, expected] of wrapped) {
    it(`reaches the listener of a wrapped run when ${name}`, async () => {
      server = await stopStreamServer([503, "silent"]);
      const srv = server;
      if (env !== undefined) process.env["MESEDI_DEBUG"] = env;
      configure({
        apiKey: KEY,
        baseUrl: srv.url,
        flushIntervalMs: 20,
        ...(option === undefined ? {} : { debug: option }),
      });
      const agent = wrap({ budget: { maxWallClockSeconds: 30 } }, async () => {
        await waitUntil(() => srv.connections() >= 2);
        await sleep(50);
        return "done";
      });
      try {
        expect(await agent()).toBe("done");
        expect(srv.connections()).toBe(2);
        expect(details(info)).toEqual(expected);
        expect(said(warn)).toHaveLength(1);
        expectNothingElsewhere();
      } finally {
        await getClient().shutdown();
      }
    }, 20_000);
  }
});

describe("whatever the debug setting", () => {
  for (const on of [false, true]) {
    const setting = on ? "on" : "off";

    it(`a stop whose data could not be read stops the run and is told through console.info (setting ${setting})`, async () => {
      server = await stopStreamServer(["bad-stop"]);
      const reasons: string[] = [];
      reader = readerFor(server, { debug: on, onHalt: (reason) => reasons.push(reason) });
      reader.start();
      expect(await waitUntil(() => reasons.length === 1), "the stop was lost").toBe(true);
      await sleep(50);
      expect(reasons).toEqual(["remote halt"]);
      expect(info.mock.calls).toEqual([[NOT_JSON, { executionId: RUN, raw: "not json" }]]);
      expect(said(warn)).toEqual([]);
      expectNothingElsewhere();
    });

    it(`the warning and the lines for lost again and connected again are written (setting ${setting})`, async () => {
      // Refused for now, then a stream that ends at once, then one
      // that stays: the warning, connected again, lost again,
      // connected again.
      server = await stopStreamServer([503, "close", "silent"]);
      reader = readerFor(server, { debug: on });
      reader.start();
      expect(await waitUntil(() => others(info).length >= 3), others(info).join(" | ")).toBe(true);
      await sleep(50);
      expect(said(warn)).toHaveLength(1);
      expect(said(warn)[0]).toContain(`mesedi: the stop listener for run ${RUN} is not connected to ${server.url} (HTTP 503).`);
      expect(others(info)).toEqual([AGAIN, LOST_AGAIN, AGAIN]);
      expectNothingElsewhere();
    });

    it(`the line for a refused listener is written (setting ${setting})`, async () => {
      server = await stopStreamServer([401]);
      reader = readerFor(server, { debug: on });
      reader.start();
      expect(await waitUntil(() => said(warn).length >= 1), "no warning").toBe(true);
      await sleep(100);
      expect(said(warn)).toHaveLength(1);
      expect(said(warn)[0]).toContain(`was refused by ${server.url} (HTTP 401) and has ended`);
      expect(others(info)).toEqual([]);
      expect(server.connections()).toBe(1);
      expectNothingElsewhere();
    });
  }
});
