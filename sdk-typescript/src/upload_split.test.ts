/**
 * Event uploads are split to stay under the backend's request limit.
 *
 * Twin of sdk-python/tests/test_upload_split.py. The backend refuses a
 * request body over 8 MB by default, measured after decompression, and
 * a project can change that with its requests.body_limit_mb setting.
 * The SDK splits a batch by size so any batch size keeps arriving in
 * full, in order. A local server on 127.0.0.1 stands in for the backend.
 */

import { createServer, type Server } from "node:http";
import type { AddressInfo } from "node:net";
import { gunzipSync } from "node:zlib";

import { afterEach, describe, expect, it } from "vitest";

import { DEFAULT_MAX_REQUEST_BYTES, MesediClient, encodeEventBatches } from "./client.js";
import type { Event } from "./events.js";

function ev(n: number, pad = 150): Event {
  return {
    event_id: `run-e${n}`,
    execution_id: "run",
    event_type: "tool_call",
    sequence: n,
    timestamp: "2026-12-17T00:00:00Z",
    payload: { tool_name: "t", n, pad: "x".repeat(pad) },
  } as Event;
}

const text = (b: Uint8Array): string => new TextDecoder().decode(b);

let server: Server | null = null;

afterEach(async () => {
  if (server) {
    server.closeAllConnections();
    await new Promise<void>((r) => server!.close(() => r()));
    server = null;
  }
});

describe("encodeEventBatches", () => {
  it("defaults to the backend's limit", () => {
    expect(DEFAULT_MAX_REQUEST_BYTES).toBe(8 * 1024 * 1024);
  });

  it("gives each slice exactly what JSON.stringify gives", () => {
    const items = Array.from({ length: 40 }, (_, n) => ev(n));
    const uploads = encodeEventBatches(items, 1000);
    expect(uploads.length).toBeGreaterThan(1);
    let start = 0;
    for (const { count, body } of uploads) {
      expect(body.length).toBeLessThanOrEqual(1000);
      expect(text(body)).toBe(JSON.stringify(items.slice(start, start + count)));
      start += count;
    }
    expect(start).toBe(items.length);
  });

  it("does not split a body exactly at the limit, and splits one a byte under", () => {
    const items = Array.from({ length: 5 }, (_, n) => ev(n));
    const whole = new TextEncoder().encode(JSON.stringify(items)).length;
    expect(encodeEventBatches(items, whole).map((u) => u.count)).toEqual([5]);
    expect(encodeEventBatches(items, whole - 1).length).toBe(2);
  });

  it("counts bytes, not characters", () => {
    const items = [ev(1, 0), { ...ev(2, 0), payload: { s: "é".repeat(100) } }];
    const whole = new TextEncoder().encode(JSON.stringify(items)).length;
    expect(encodeEventBatches(items, whole).length).toBe(1);
    expect(encodeEventBatches(items, whole - 1).length).toBe(2);
  });

  it("sends one body when the limit is 0", () => {
    expect(encodeEventBatches(Array.from({ length: 30 }, (_, n) => ev(n)), 0).length).toBe(1);
  });

  it("sends an event larger than the limit alone", () => {
    const items = [ev(1), ev(2, 5000), ev(3)];
    expect(encodeEventBatches(items, 1000).map((u) => u.count)).toEqual([1, 1, 1]);
  });
});

describe("the shipper", () => {
  it("splits a batch under maxRequestBytes and keeps its order", async () => {
    const sizes: number[] = [];
    const sent: Array<{ event_id: string }> = [];
    server = createServer((req, res) => {
      const chunks: Buffer[] = [];
      req.on("data", (c: Buffer) => chunks.push(c));
      req.on("end", () => {
        let body = Buffer.concat(chunks);
        if (req.headers["content-encoding"] === "gzip") body = gunzipSync(body);
        if (req.url === "/events") {
          sizes.push(body.length);
          sent.push(...(JSON.parse(body.toString("utf8")) as Array<{ event_id: string }>));
        }
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end("{}");
      });
    });
    await new Promise<void>((r) => server!.listen(0, "127.0.0.1", r));
    const c = new MesediClient({
      apiKey: "mesedi_sk_split_test",
      baseUrl: `http://127.0.0.1:${(server!.address() as AddressInfo).port}`,
      flushIntervalMs: 10,
      batchSize: 50,
      maxRequestBytes: 2000,
      timeoutMs: 2000,
    });
    for (let n = 1; n <= 50; n++) c.submitEvent(ev(n));
    expect(await c.flush(5000)).toBe(true);
    expect(sent.map((e) => e.event_id)).toEqual(Array.from({ length: 50 }, (_, i) => `run-e${i + 1}`));
    expect(sizes.length).toBeGreaterThan(1);
    expect(Math.max(...sizes)).toBeLessThanOrEqual(2000);
    const st = c.stats();
    expect(st.delivered).toBe(sizes.length);
    expect(st.lost).toBe(0);
  });
});
