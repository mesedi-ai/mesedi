/**
 * Sending again after a busy answer that ends the connection.
 * Twin of sdk-python/tests/test_busy_answer_new_connection.py.
 *
 * When the server is short of memory it stops a request, answers 429
 * with `Retry-After` and `Connection: close`, and closes that
 * connection. The SDK then sends the same request again, and it has to
 * go out on a new connection and be delivered there. The rule is the
 * same in both SDKs.
 *
 * The backend here is a real socket that speaks as the server does:
 * the busy answer states its length and says the connection ends, the
 * backend says it will send no more, reads on until the SDK closes its
 * side, and closes. Every later connection is answered 200. So the
 * tests see which connection each request arrived on.
 */

import { createServer, type AddressInfo, type Server, type Socket } from "node:net";
import { gunzipSync } from "node:zlib";

import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";

import { MesediClient } from "./client.js";
import { Status, type Event, type Execution } from "./events.js";

const RUN = "exec-busy-answer-test";
const KEY = "mesedi_sk_busy_answer_test";
const BUSY_BODY = Buffer.from(
  JSON.stringify({
    error:
      "the server is holding as much in memory for requests as its budget allows " +
      "(MESEDI_UPLOAD_MEMORY_MB); try again in 10 seconds",
    ok: false,
  }) + "\n",
);

interface Seen {
  connection: number;
  method: string;
  path: string;
  busy: boolean;
  encoding: string | undefined;
  length: number;
  /** The whole body, for a request that was answered 200. */
  body?: Buffer;
  /** How much of the body had arrived when the busy answer was sent. */
  bodyReadBeforeAnswer?: number;
}

interface Connection {
  requests: number;
  /** "client closed after the busy answer" is the SDK closing its side after the backend said it would send no more. */
  ended: string;
}

interface Backend {
  url: string;
  requests: Seen[];
  /** In the order the connections were opened. */
  connections: Connection[];
  close: () => Promise<void>;
}

/**
 * Answers the first `busy` requests the way the server answers a
 * request it has stopped, and every other request 200. `early` makes
 * it give the busy answer as soon as it has read that many bytes of
 * the request's body, before the rest has arrived, as the server does
 * when it stops a request whose body is still coming in. `over` makes
 * it stop only a request whose body is larger than that many bytes;
 * smaller ones are answered 200.
 */
async function backend(opts: { busy?: number; early?: number; over?: number } = {}): Promise<Backend> {
  let busyLeft = opts.busy ?? 1;
  const requests: Seen[] = [];
  const connections: Connection[] = [];
  const sockets = new Set<Socket>();

  const srv: Server = createServer({ allowHalfOpen: true }, (socket: Socket) => {
    const conn: Connection = { requests: 0, ended: "open" };
    const index = connections.push(conn) - 1;
    sockets.add(socket);
    let buf: Buffer = Buffer.alloc(0);
    // The request being read, once its head has arrived.
    let current: (Seen & { want: number }) | null = null;
    // True once the busy answer is out: everything after it is thrown away.
    let finished = false;

    const step = (): void => {
      while (!finished) {
        if (current === null) {
          const headEnd = buf.indexOf("\r\n\r\n");
          if (headEnd < 0) return;
          const lines = buf.subarray(0, headEnd).toString("latin1").split("\r\n");
          buf = buf.subarray(headEnd + 4);
          const [method = "", path = ""] = (lines[0] ?? "").split(" ");
          const headers = new Map<string, string>();
          for (const line of lines.slice(1)) {
            const colon = line.indexOf(":");
            headers.set(line.slice(0, colon).trim().toLowerCase(), line.slice(colon + 1).trim());
          }
          const length = Number(headers.get("content-length") ?? "0");
          const busy = busyLeft > 0 && length > (opts.over ?? -1);
          if (busy) busyLeft--;
          conn.requests++;
          current = {
            connection: index,
            method,
            path,
            busy,
            encoding: headers.get("content-encoding"),
            length,
            want: busy && opts.early !== undefined ? Math.min(length, opts.early) : length,
          };
        }
        if (buf.byteLength < current.want) return;
        const { want: _want, ...entry } = current;
        if (!current.busy) {
          entry.body = buf.subarray(0, current.length);
          buf = buf.subarray(current.length);
          requests.push(entry);
          current = null;
          socket.write(
            'HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 11\r\n\r\n{"ok":true}',
          );
          continue;
        }
        entry.bodyReadBeforeAnswer = buf.byteLength;
        requests.push(entry);
        finished = true;
        // The whole answer, then "nothing more will be sent". What the
        // SDK still sends is read and thrown away until it closes its
        // side.
        socket.end(
          Buffer.concat([
            Buffer.from(
              "HTTP/1.1 429 Too Many Requests\r\nConnection: close\r\nContent-Type: application/json\r\n" +
                `Retry-After: 1\r\nContent-Length: ${BUSY_BODY.byteLength}\r\n\r\n`,
            ),
            BUSY_BODY,
          ]),
        );
      }
    };

    socket.on("data", (chunk: Buffer) => {
      if (finished) return;
      buf = Buffer.concat([buf, chunk]);
      step();
    });
    socket.on("end", () => {
      if (conn.ended === "open") {
        conn.ended = finished
          ? "client closed after the busy answer"
          : current === null
            ? "client closed"
            : "client closed mid-request";
      }
      socket.end();
    });
    socket.on("error", (err: Error) => {
      if (conn.ended === "open") conn.ended = `error: ${err.message}`;
    });
    socket.on("close", () => sockets.delete(socket));
  });

  await new Promise<void>((r) => srv.listen(0, "127.0.0.1", r));
  return {
    url: `http://127.0.0.1:${(srv.address() as AddressInfo).port}`,
    requests,
    connections,
    close: async () => {
      for (const s of sockets) s.destroy();
      await new Promise<void>((r) => srv.close(() => r()));
    },
  };
}

function unpacked(r: Seen): unknown {
  const raw = r.body ?? Buffer.alloc(0);
  return JSON.parse((r.encoding === "gzip" ? gunzipSync(raw) : raw).toString("utf8"));
}

function ended(): Execution {
  return {
    execution_id: RUN,
    status: Status.COMPLETED,
    started_at: "2026-12-23T00:00:00Z",
    ended_at: "2026-12-23T00:00:01Z",
    duration_ms: 5,
    sdk_language: "typescript",
    sdk_version: "test",
  };
}

function event(n = 1, pad = ""): Event {
  return {
    event_id: `${RUN}-e${n}`,
    execution_id: RUN,
    event_type: "llm_call",
    sequence: n,
    timestamp: "2026-12-23T00:00:00Z",
    payload: { note: "busy answer fixture", pad },
  } as Event;
}

/**
 * The request was answered busy on one connection and delivered on
 * another; the first carried nothing else and the SDK closed it.
 */
function sentAgainOnANewConnection(b: Backend, method: string, path: string): Seen {
  const sent = b.requests.filter((r) => r.method === method && r.path === path);
  expect(sent.map((r) => r.busy)).toEqual([true, false]);
  const [stopped, delivered] = sent as [Seen, Seen];
  expect(delivered.connection).not.toBe(stopped.connection);
  expect(b.connections[stopped.connection]).toEqual({
    requests: 1,
    ended: "client closed after the busy answer",
  });
  return delivered;
}

/** Letters and digits that do not compress away, the same on every run. */
function noise(length: number, seed: number): string {
  const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789";
  let state = seed >>> 0;
  let out = "";
  for (let i = 0; i < length; i++) {
    state = (Math.imul(state, 1664525) + 1013904223) >>> 0;
    out += letters[(state >>> 16) % letters.length];
  }
  return out;
}

let warn: ReturnType<typeof vi.spyOn>;
const open: Array<() => Promise<void>> = [];

function clientFor(b: Backend): MesediClient {
  const client = new MesediClient({ apiKey: KEY, baseUrl: b.url, flushIntervalMs: 10 });
  open.push(() => client.shutdown(200));
  return client;
}

// Every client adds one "beforeExit" listener to the process.
const savedMaxListeners = process.getMaxListeners();
beforeAll(() => {
  process.setMaxListeners(100);
});
afterAll(() => {
  process.setMaxListeners(savedMaxListeners);
});

beforeEach(() => {
  warn = vi.spyOn(console, "warn").mockImplementation(() => {});
});

afterEach(async () => {
  while (open.length) await open.pop()!();
  vi.restoreAllMocks();
});

describe("a busy answer that ends its connection", () => {
  it("has an event upload sent again on a new connection", async () => {
    const b = await backend();
    open.push(b.close);
    const client = clientFor(b);
    client.submitEvent(event());
    expect(await client.flush(20_000)).toBe(true);

    const delivered = sentAgainOnANewConnection(b, "POST", "/events");
    expect((unpacked(delivered) as Event[]).map((e) => e.event_id)).toEqual([`${RUN}-e1`]);
    const stats = client.stats();
    expect([stats.delivered, stats.rejected, stats.retriesExhausted]).toEqual([1, 0, 0]);
    expect(warn.mock.calls).toEqual([]);
  }, 30_000);

  it("has a run end sent again on a new connection", async () => {
    const b = await backend();
    open.push(b.close);
    const client = clientFor(b);
    client.submitExecutionEnd(ended());
    expect(await client.flush(20_000)).toBe(true);

    const delivered = sentAgainOnANewConnection(b, "PATCH", `/executions/${RUN}`);
    expect((unpacked(delivered) as Execution).status).toBe("completed");
    const stats = client.stats();
    expect([stats.delivered, stats.rejected, stats.retriesExhausted]).toEqual([1, 0, 0]);
    expect(warn.mock.calls).toEqual([]);
  }, 30_000);

  it("has an upload that was answered before its body had arrived sent again whole", async () => {
    // The server can stop an upload while its body is still coming in.
    // The busy answer is then on the wire before the SDK has finished
    // sending; the SDK still reads it, and sends the whole upload again
    // on a new connection.
    const b = await backend({ early: 16 << 10, over: 256 << 10 });
    open.push(b.close);
    const client = clientFor(b);
    // 100 events of 24 KB that do not compress away, about 2 MB on
    // the wire when they go out as one upload. Each is under the 32 KB
    // an event's payload may be before the SDK cuts it. The backend
    // stops the first upload over 256 KB.
    const ids: string[] = [];
    for (let n = 1; n <= 100; n++) {
      const e = event(n, noise(24_000, n));
      ids.push(e.event_id);
      client.submitEvent(e);
    }
    expect(await client.flush(30_000)).toBe(true);

    const sent = b.requests.filter((r) => r.path === "/events");
    const stopped = sent.filter((r) => r.busy);
    expect(stopped).toHaveLength(1);
    const first = stopped[0]!;
    expect(first.bodyReadBeforeAnswer).toBeLessThan(first.length);
    expect(b.connections[first.connection]).toEqual({
      requests: 1,
      ended: "client closed after the busy answer",
    });
    const delivered = sent.filter((r) => !r.busy);
    expect(delivered.flatMap((r) => (unpacked(r) as Event[]).map((e) => e.event_id)).sort()).toEqual(ids.sort());
    expect(delivered.every((r) => r.connection !== first.connection)).toBe(true);
    const stats = client.stats();
    expect([stats.rejected, stats.retriesExhausted]).toEqual([0, 0]);
    expect(warn.mock.calls).toEqual([]);
  }, 60_000);
});
