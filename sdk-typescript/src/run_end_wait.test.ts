/**
 * The wait at the end of a run.
 * Twin of sdk-python/tests/test_run_end_wait.py.
 *
 * The server answers a run end (the PATCH /executions/{id} with a final
 * status) after its checks of the run finish, and the SDK waits for
 * that answer. The rules, the same in both SDKs:
 *
 *   - by default nothing changes: the SDK waits, and sends no Prefer
 *     header;
 *   - with `waitForChecks: false` the SDK sends `Prefer: respond-async`
 *     on run ends, and on nothing else, so the server answers as soon
 *     as the run is saved;
 *   - when every attempt at a run end was sent and went unanswered for
 *     the whole wait, the warning says so, and does not say the send
 *     failed: the run may already be saved and still being checked.
 *     Until 0.17.0 that case read "failed after 4 attempts" while the
 *     server had answered 200 each time, too late to be heard;
 *   - an answer with `checks_finished` and one without (an older
 *     server) are both accepted;
 *   - when a run end the SDK waited for is answered with
 *     `"checks_finished": false`, one console.info line says the run
 *     was saved and its checks had not finished. Nothing is said for
 *     true, for an answer without the key, or when the wait is off.
 */

import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import type { AddressInfo } from "node:net";

import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";

import { MesediClient, checksNotFinishedIn, configure, getClient, type ConfigureOptions } from "./client.js";
import { isRunEnd, Status, type Event, type Execution } from "./events.js";
import { pauseForHuman, resumeForAgent } from "./observe.js";
import { wrap } from "./wrap.js";

const RUN = "exec-wait-test";
const KEY = "mesedi_sk_run_end_wait_test";

interface Seen {
  method: string;
  path: string;
  /** The Prefer header, or null when the request had none. */
  prefer: string | null;
  status?: unknown;
}

interface Backend {
  url: string;
  seen: Seen[];
  close: () => Promise<void>;
}

/**
 * A local backend. `answer` decides what each request gets; returning
 * nothing leaves the request unanswered, which is how a server still
 * busy with its checks looks to the SDK.
 */
async function backend(
  answer: (req: Seen, res: ServerResponse) => void = (_req, res) => {
    res.writeHead(200, { "Content-Type": "application/json" });
    res.end('{"ok":true}');
  },
): Promise<Backend> {
  const seen: Seen[] = [];
  const srv: Server = createServer((req: IncomingMessage, res: ServerResponse) => {
    let raw = "";
    req.on("data", (c) => (raw += c));
    req.on("end", () => {
      let status: unknown;
      try { status = (JSON.parse(raw) as { status?: unknown }).status; } catch { /* a batch, or not JSON */ }
      const prefer = req.headers["prefer"];
      const entry: Seen = {
        method: req.method ?? "",
        path: req.url ?? "",
        prefer: typeof prefer === "string" ? prefer : null,
        status,
      };
      seen.push(entry);
      answer(entry, res);
    });
  });
  await new Promise<void>((r) => srv.listen(0, "127.0.0.1", r));
  return {
    url: `http://127.0.0.1:${(srv.address() as AddressInfo).port}`,
    seen,
    close: async () => {
      srv.closeAllConnections();
      await new Promise<void>((r) => srv.close(() => r()));
    },
  };
}

function ended(status: Status = Status.COMPLETED): Execution {
  return {
    execution_id: RUN,
    status,
    started_at: "2026-12-22T00:00:00Z",
    ended_at: "2026-12-22T00:00:01Z",
    duration_ms: 5,
    sdk_language: "typescript",
    sdk_version: "test",
  };
}

function event(): Event {
  return {
    event_id: `${RUN}-e1`,
    execution_id: RUN,
    event_type: "llm_call",
    sequence: 1,
    timestamp: "2026-12-22T00:00:00Z",
    payload: { note: "run end wait fixture" },
  } as Event;
}

function prefers(b: Backend, method: string, pathStart: string): Array<string | null> {
  return b.seen.filter((r) => r.method === method && r.path.startsWith(pathStart)).map((r) => r.prefer);
}

/** The text of every console.warn so far. */
function warnings(): string[] {
  return warn.mock.calls.map((call: unknown[]) => String(call[0]));
}

let warn: ReturnType<typeof vi.spyOn>;
let info: ReturnType<typeof vi.spyOn>;
const open: Array<() => Promise<void>> = [];
const savedEnv = process.env["MESEDI_WAIT_FOR_CHECKS"];

function clientFor(b: Backend, opts: ConfigureOptions = {}): MesediClient {
  const client = new MesediClient({ apiKey: KEY, baseUrl: b.url, flushIntervalMs: 10, ...opts });
  open.push(() => client.shutdown(200));
  return client;
}

// Every client adds one "beforeExit" listener to the process, and this
// file makes one client per case.
const savedMaxListeners = process.getMaxListeners();
beforeAll(() => {
  process.setMaxListeners(100);
});
afterAll(() => {
  process.setMaxListeners(savedMaxListeners);
});

beforeEach(() => {
  delete process.env["MESEDI_WAIT_FOR_CHECKS"];
  warn = vi.spyOn(console, "warn").mockImplementation(() => {});
  info = vi.spyOn(console, "info").mockImplementation(() => {});
});

afterEach(async () => {
  while (open.length) await open.pop()!();
  vi.restoreAllMocks();
  if (savedEnv === undefined) delete process.env["MESEDI_WAIT_FOR_CHECKS"];
  else process.env["MESEDI_WAIT_FOR_CHECKS"] = savedEnv;
});

async function sendOneRun(client: MesediClient, status: Status = Status.COMPLETED): Promise<void> {
  client.submitExecutionStart({ ...ended(), status: Status.STARTED });
  client.submitEvent(event());
  client.submitExecutionEnd(ended(status));
  expect(await client.flush(5000)).toBe(true);
}

describe("the header that asks for an early answer", () => {
  it("is never sent by default", async () => {
    const b = await backend();
    open.push(b.close);
    const client = clientFor(b);
    expect(client.waitForChecks).toBe(true);
    await sendOneRun(client);
    expect(b.seen).toHaveLength(3);
    expect(b.seen.map((r) => r.prefer)).toEqual([null, null, null]);
  });

  it("with the wait off, is sent on the run end and on nothing else", async () => {
    const b = await backend();
    open.push(b.close);
    const client = clientFor(b, { waitForChecks: false });
    await sendOneRun(client);
    expect(prefers(b, "POST", "/executions")).toEqual([null]);
    expect(prefers(b, "POST", "/events")).toEqual([null]);
    expect(prefers(b, "PATCH", "/executions/")).toEqual(["respond-async"]);
  });

  for (const status of [Status.COMPLETED, Status.CRASHED, Status.HALTED, Status.TIMEOUT, Status.VALIDATION_FAILED]) {
    it(`is sent for every status that ends a run (${status})`, async () => {
      expect(isRunEnd(status)).toBe(true);
      const b = await backend();
      open.push(b.close);
      const client = clientFor(b, { waitForChecks: false });
      client.submitExecutionEnd(ended(status));
      expect(await client.flush(5000)).toBe(true);
      expect(prefers(b, "PATCH", "/executions/")).toEqual(["respond-async"]);
    });
  }

  for (const status of ["started", "awaiting_human"]) {
    it(`is not sent on an update that does not end the run (${status})`, async () => {
      expect(isRunEnd(status)).toBe(false);
      const b = await backend();
      open.push(b.close);
      const client = clientFor(b, { waitForChecks: false });
      client.submitExecutionEnd(ended(status as Status));
      expect(await client.flush(5000)).toBe(true);
      expect(prefers(b, "PATCH", "/executions/")).toEqual([null]);
    });
  }

  it("is not sent when a wrapped run pauses for a person and resumes", async () => {
    // A whole wrapped run with the wait off: of its three updates only
    // the last, the run end, carries the header.
    const b = await backend();
    open.push(b.close);
    configure({ apiKey: KEY, baseUrl: b.url, flushIntervalMs: 10, waitForChecks: false });
    open.push(() => getClient().shutdown(200));
    const agent = wrap(async () => {
      await pauseForHuman();
      await resumeForAgent();
      return "done";
    });
    expect(await agent()).toBe("done");
    expect(await getClient().flush(5000)).toBe(true);
    const updates = b.seen.filter((r) => r.method === "PATCH");
    expect(updates.map((r) => r.status)).toEqual(["awaiting_human", "started", "completed"]);
    expect(updates.map((r) => r.prefer)).toEqual([null, null, "respond-async"]);
    expect(b.seen.filter((r) => r.method === "POST").every((r) => r.prefer === null)).toBe(true);
  });
});

describe("the option and its environment variable", () => {
  const cases: Array<[string | undefined, boolean | undefined, boolean]> = [
    [undefined, undefined, true],
    ["0", undefined, false],
    ["false", undefined, false],
    ["No", undefined, false],
    ["1", undefined, true],
    ["", undefined, true],
    ["0", true, true],
    [undefined, false, false],
    ["1", false, false],
  ];
  for (const [env, option, expected] of cases) {
    it(`MESEDI_WAIT_FOR_CHECKS=${JSON.stringify(env)}, waitForChecks: ${String(option)} gives ${String(expected)}`, () => {
      if (env !== undefined) process.env["MESEDI_WAIT_FOR_CHECKS"] = env;
      const client = new MesediClient({
        apiKey: KEY,
        baseUrl: "http://127.0.0.1:9",
        ...(option === undefined ? {} : { waitForChecks: option }),
      });
      open.push(() => client.shutdown(50));
      expect(client.waitForChecks).toBe(expected);
    });
  }
});

describe("the message when the wait runs out", () => {
  /** A backend that takes every request and never answers it. */
  const neverAnswers = (): Promise<Backend> => backend(() => undefined);

  it("does not call an unanswered run end failed", async () => {
    const b = await neverAnswers();
    open.push(b.close);
    const client = clientFor(b, { timeoutMs: 100 });
    client.submitExecutionEnd(ended());
    expect(await client.flush(10_000)).toBe(true);
    expect(b.seen).toHaveLength(4);
    expect(warnings()).toEqual([
      `mesedi: update_execution ${RUN}: the run end was sent, and the server had not answered within the wait ` +
        `(4 attempts of 0.1s each). The run may already be saved and still being checked. ` +
        `To not wait for the checks, pass waitForChecks: false to configure().`,
    ]);
    expect(warnings()[0]).not.toContain("failed");
    // The SDK could not confirm the delivery, so stats() still counts it.
    expect(client.stats().retriesExhausted).toBe(1);
  }, 20_000);

  it("does not offer the option when the wait is already off", async () => {
    const b = await neverAnswers();
    open.push(b.close);
    const client = clientFor(b, { timeoutMs: 100, waitForChecks: false });
    client.submitExecutionEnd(ended());
    expect(await client.flush(10_000)).toBe(true);
    const said = warnings();
    expect(said).toHaveLength(1);
    expect(said[0]).toContain("the run end was sent, and the server had not answered within the wait");
    expect(said[0]).toContain("waitForChecks is already off");
    expect(said[0]).not.toContain("pass waitForChecks: false");
    expect(said[0]).not.toContain("failed");
  }, 20_000);

  it("keeps today's message for a server error", async () => {
    const b = await backend((_req, res) => {
      res.writeHead(503);
      res.end();
    });
    open.push(b.close);
    const client = clientFor(b, { timeoutMs: 100 });
    client.submitExecutionEnd(ended());
    expect(await client.flush(10_000)).toBe(true);
    expect(warnings()).toEqual([`mesedi: update_execution ${RUN} failed after 4 attempts: HTTP 503`]);
  }, 20_000);

  it("keeps today's message when one attempt timed out and the others were refused", async () => {
    let n = 0;
    const b = await backend((_req, res) => {
      if (n++ === 0) return; // the first attempt is never answered
      res.writeHead(503);
      res.end();
    });
    open.push(b.close);
    const client = clientFor(b, { timeoutMs: 100 });
    client.submitExecutionEnd(ended());
    expect(await client.flush(10_000)).toBe(true);
    expect(warnings()).toEqual([`mesedi: update_execution ${RUN} failed after 4 attempts: HTTP 503`]);
  }, 20_000);

  it("keeps today's message when the connection is refused", async () => {
    const b = await backend();
    await b.close(); // nothing listens at that address any more
    const client = clientFor(b, { timeoutMs: 100 });
    client.submitExecutionEnd(ended());
    expect(await client.flush(10_000)).toBe(true);
    const said = warnings();
    expect(said).toHaveLength(1);
    expect(said[0]).toContain(`mesedi: update_execution ${RUN} failed after 4 attempts: `);
    expect(said[0]).toContain("ECONNREFUSED");
  }, 20_000);

  it("keeps today's message for a refused run end", async () => {
    const b = await backend((_req, res) => {
      res.writeHead(404);
      res.end("execution not found");
    });
    open.push(b.close);
    const client = clientFor(b);
    client.submitExecutionEnd(ended());
    expect(await client.flush(5000)).toBe(true);
    expect(warnings()).toEqual([`mesedi: update_execution ${RUN} rejected with 404: execution not found`]);
  });

  it("keeps today's message for an unanswered send that is not a run end", async () => {
    // The new wording is for run ends only: an event upload and an
    // update that does not end the run still say failed.
    const b = await neverAnswers();
    open.push(b.close);
    const client = clientFor(b, { timeoutMs: 100 });
    client.submitEvent(event());
    client.submitExecutionEnd(ended("awaiting_human" as Status));
    expect(await client.flush(15_000)).toBe(true);
    expect(warnings()).toEqual([
      "mesedi: send_events batch of 1 failed after 4 attempts: Error: no response within 100 ms",
      `mesedi: update_execution ${RUN} failed after 4 attempts: Error: no response within 100 ms`,
    ]);
  }, 30_000);
});

describe("the answer to a run end", () => {
  const answers: Array<[string, boolean, string, Record<string, string>]> = [
    ["an older server", true, '{"ok":true}', {}],
    ["an older server, wait off", false, '{"ok":true}', {}],
    ["checks finished", true, '{"ok":true,"checks_finished":true}', {}],
    ["checks could not finish", true, '{"ok":true,"checks_finished":false}', {}],
    ["answered before the checks", false, '{"ok":true,"checks_finished":false}', { "Preference-Applied": "respond-async" }],
    ["not JSON at all", true, "ok", {}],
  ];
  for (const [name, waitForChecks, body, headers] of answers) {
    it(`is accepted: ${name}`, async () => {
      const b = await backend((_req, res) => {
        res.writeHead(200, { "Content-Type": "application/json", ...headers });
        res.end(body);
      });
      open.push(b.close);
      const client = clientFor(b, { waitForChecks });
      await sendOneRun(client);
      const stats = client.stats();
      expect(stats.delivered).toBe(3);
      expect(stats.complete).toBe(true);
      expect(warnings()).toEqual([]);
    });
  }
});

describe("the line when the checks had not finished", () => {
  const NOT_FINISHED =
    `mesedi: update_execution ${RUN}: the run was saved, and the server's checks of it had not finished when the server answered. ` +
    `The server goes on with them afterwards; until they finish, the run's detail shows its checks as not finished.`;

  /** The text of every console.info so far. */
  const infos = (): string[] => info.mock.calls.map((call: unknown[]) => String(call[0]));

  const answering = (body: string, headers: Record<string, string> = {}): Promise<Backend> =>
    backend((_req, res) => {
      res.writeHead(200, { "Content-Type": "application/json", ...headers });
      res.end(body);
    });

  it("is printed once for a waited run end answered checks_finished false", async () => {
    const b = await answering('{"ok":true,"checks_finished":false}');
    open.push(b.close);
    await sendOneRun(clientFor(b));
    // The run start and the event upload got the same answer; only the
    // run end speaks.
    expect(infos()).toEqual([NOT_FINISHED]);
    expect(warnings()).toEqual([]);
  });

  const silent: Array<[string, boolean, string, Record<string, string>]> = [
    ["the checks finished", true, '{"ok":true,"checks_finished":true}', {}],
    ["the answer has no such key (an older server)", true, '{"ok":true}', {}],
    ["the wait is off", false, '{"ok":true,"checks_finished":false}', { "Preference-Applied": "respond-async" }],
    ["the answer is not JSON", true, "ok", {}],
  ];
  for (const [name, waitForChecks, body, headers] of silent) {
    it(`is not printed when ${name}`, async () => {
      const b = await answering(body, headers);
      open.push(b.close);
      await sendOneRun(clientFor(b, { waitForChecks }));
      expect(b.seen.filter((r) => r.method === "PATCH")).toHaveLength(1);
      expect(infos()).toEqual([]);
      expect(warnings()).toEqual([]);
    });
  }

  it("is not printed for an update that does not end the run", async () => {
    // Only a run end is checked. Whatever the answer to another update
    // carries, the line is not for it.
    const b = await answering('{"ok":true,"checks_finished":false}');
    open.push(b.close);
    const client = clientFor(b);
    client.submitExecutionEnd(ended("awaiting_human" as Status));
    expect(await client.flush(5000)).toBe(true);
    expect(b.seen).toHaveLength(1);
    expect(infos()).toEqual([]);
  });

  it("is decided by the JSON value false under the key and by nothing else", () => {
    // checksNotFinishedIn, given one answer body after another.
    expect(checksNotFinishedIn('{"ok":true,"checks_finished":false}')).toBe(true);
    expect(checksNotFinishedIn('{"checks_finished":false}')).toBe(true);
    const quiet = [
      '{"ok":true,"checks_finished":true}',
      '{"ok":true}',
      '{"ok":true,"checks_finished":null}',
      '{"ok":true,"checks_finished":0}',
      '{"ok":true,"checks_finished":"false"}',
      '[{"checks_finished":false}]',
      "null",
      "false",
      "ok",
      "",
    ];
    for (const body of quiet) {
      expect(checksNotFinishedIn(body), body).toBe(false);
    }
  });
});
