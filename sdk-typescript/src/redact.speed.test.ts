/**
 * The fast search finds what the plain search finds, in time that grows
 * with the text's length (batch 12 timing check: 64 KB of "sk-" took one
 * second here, four in Python and 34 in the backend).
 */
import { describe, expect, it } from "vitest";

import { leadRun, redactText, scanInternals, tailRun } from "./redact.js";

const { COMPILED, touchesLeft, touchesRight, inNumberOrId, wholeKey, scan, release, TAIL, LEAD } = scanInternals;

type Hit = [number, number, string];

function plainScan(text: string): Hit[] {
  let covered: Uint8Array | null = null;
  let hits: Hit[] = [];
  for (let round = 0; round < 8; round++) {
    hits = [];
    const held: Parameters<typeof release>[1] = [];
    for (const [id, rx, guard, keep, skip, need] of COMPILED) {
      rx.lastIndex = 0;
      let last = -1;
      for (let m = rx.exec(text); m !== null; m = rx.exec(text)) {
        const s = m.index;
        const e = s + m[0].length;
        // Every search starts one character after the last start, with no
        // limit on how far back a same-rule key may start.
        rx.lastIndex = s + 1;
        const prev = last >= 0 ? hits[last]! : null;
        const afterKey = prev !== null && prev[0] < s && s <= prev[1];
        const left = guard && !afterKey && touchesLeft(text, s, covered, null);
        const right = guard && touchesRight(text, e, covered, null);
        const guarded = (left || right) && !(keep && keep.test(m[0]));
        if (guarded && !(prev !== null && s < prev[1] && e <= prev[1])) held.push([s, e, id, left, right, skip, need]);
        if (
          guarded ||
          (skip && inNumberOrId(text, s, e, covered)) ||
          (need && !need.test(m[0])) ||
          (prev !== null && s < prev[1] && e <= prev[1])
        ) {
          continue;
        }
        if (prev !== null && s < prev[1]) {
          if (!wholeKey(id, need, text, prev[0], s)) {
            prev[1] = e;
            continue;
          }
          prev[1] = s;
        }
        hits.push([s, e, id]);
        last = hits.length - 1;
      }
    }
    const next = new Uint8Array(text.length);
    for (const [s, e] of hits) next.fill(1, s, e);
    for (const [s, e] of release(text, held, covered, null)) next.fill(1, s, e);
    const prev: Uint8Array = covered ?? new Uint8Array(text.length);
    if (next.every((v, j) => v === prev[j])) break;
    covered = next;
  }
  if (hits.length === 0) return [];
  hits.sort((a, b) => (a[0] !== b[0] ? a[0] - b[0] : b[1] - a[1]));
  const merged: Hit[] = [hits[0]!];
  for (const h of hits.slice(1)) {
    const last = merged[merged.length - 1]!;
    if (h[0] < last[1]) {
      if (h[1] > last[1]) {
        last[1] = h[1];
        last[2] = h[2];
      }
      continue;
    }
    merged.push([...h]);
  }
  return merged;
}

const PARTS = ["sk-", "sk-ant-", "api03-", "admin01-", "proj-", "hf_", "api_org_", "x", "a", "B", "1", "7", "-", "_",
  ".", " ", "\n", "AKIA", "aaaaaaaaaa", "AbCdEfGhIj", "0123456789", "\u00e9", "ghp_", "gho_", "eyJ", "eyJhbGci"];

const HAND = [
    "eyJ.eyJaaaaaaaaaa.aaaaaaaaaa.aaaaaaaaaa",
    "eyJaa eyJaaaaaaaaaa.aaaaaaaaaa.aaaaaaaaaa",
    "eyJaaaaaaaaaa.bbbbbbbbbbeyJaaaaaaaaaa.aaaaaaaaaa.aaaaaaaaaa",
    "xsk-ant-zzsk-ant-api03-aaaaaaaaaaaaaaaaaaaa",
    "sk-aaaaaaaaaaaaaaaaaaaaaaaa sk-aaaaaaaaaaaaaaaaaaaa1",
    "sk-sk-sk-aaaaaaaaaaaaaaaaaaaaaaaa.sk-aaaaaaaaaaaaaaaaaaaa1",
    "xhf_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-hf_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
];

describe("the fast search (batch 12 timing check)", () => {
  it("finds what the plain search finds", () => {
    expect([...TAIL.values()].filter((t) => t !== null).length).toBeGreaterThanOrEqual(3);
    expect(LEAD.get("jwt")).not.toBeNull();
    for (const text of HAND) expect(scan(text), text).toEqual(plainScan(text));
    // mulberry32: a small seeded generator whose low bits do not cycle.
    let seed = 12;
    const rnd = (n: number): number => {
      seed = (seed + 0x6d2b79f5) | 0;
      let t = Math.imul(seed ^ (seed >>> 15), 1 | seed);
      t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
      return ((t ^ (t >>> 14)) >>> 0) % n;
    };
    for (let k = 0; k < 20000; k++) {
      let text = "";
      for (let j = rnd(40); j >= 0; j--) text += PARTS[rnd(PARTS.length)];
      expect(scan(text), text).toEqual(plainScan(text));
    }
  });

  it("is taken only by a true tail run", () => {
    const cases: Record<string, boolean> = {
      "sk-(?:proj-)?[A-Za-z0-9_-]{20,}": true,
      "(?:hf_|api_org_)[A-Za-z0-9]{30,}": true,
      "a|b[A-Z]{3,}": false,
      "(?i)ab[A-Z]{3,}": false,
      "ab[A-Z]{0,}": false,
      "ab[A-Z]{3}": false,
      "ab[A-Z]{3,9}": false,
      "[a|b]x[A-Z]{3,}": true,
      "(a|b)x[A-Z]{3,}": true,
      "a\\|b[A-Z]{3,}": true,
    };
    for (const [p, want] of Object.entries(cases)) expect(tailRun(p) !== null, p).toBe(want);
    expect(leadRun("eyJ[A-Za-z0-9_-]{8,}\\.x")).not.toBeNull();
    expect(leadRun("pk_live_[0-9a-zA-Z]{24,}")).toBeNull();
    expect(leadRun("eyJ[A-Za-z0-9_-]{8,}|x")).toBeNull();
  });

  it("scans hostile text in linear time", { timeout: 120000 }, () => {
    for (const f of ["sk-", "sk-ant-", "xsk-", "xsk-ant-", "ask-1", "ask-ant-1", "hf_", "xhf_a", "api_org_",
      "4111111111111111.", "0.4111111111111111 ", "123-45-", "4111 1111 1111 1111123-45-6789", "xgho_", "eyJ", "xeyJ", "eyJa.", "4", "1sk-", "\\u{", "&#", "%E2%80"]) {
      // Linear time grows eight times from 64 KB to 512 KB; square time
      // sixty-four times. The ratio catches a slow growth a fixed limit
      // would let through.
      // A busy machine slows one try, so a slow try is measured again, up
      // to three tries; square time is slow on every try.
      let took: number[] = [];
      for (let attempt = 0; attempt < 3; attempt++) {
        took = [];
        for (const n of [65536, 524288]) {
          // The last letter makes a glued chain of the whole text fall
          // match by match (sixth attack pass: square time).
          const text = f.repeat(Math.ceil(n / f.length) + 1).slice(0, n - 1) + "Z";
          const t0 = performance.now();
          redactText(text);
          took.push(performance.now() - t0);
        }
        if (took[1]! < 3000 && !(took[1]! > 50 && took[1]! > 20 * took[0]!)) break;
      }
      expect(took[1]!, f).toBeLessThan(3000);
      expect(took[1]! > 50 && took[1]! > 20 * took[0]!, `${f}: ${took}`).toBe(false);
    }
  });

  // A private key's BEGIN line followed by a long run of one piece of a
  // separator: a separator that can split such a run more than one way
  // takes square time (batch 12 attack review, tenth pass).
  it("scans a long run after a private key's BEGIN line in linear time", { timeout: 120000 }, () => {
    for (const piece of ["\\", "\\\\", "\\\n", "\\\n\\\t", "\\ ", "\\t", "\n", " ", "\t", "\"", "\"\"", "'", ",", "=", "A", "<br>", "</p>", "\u00a0", "\u00a0\n", "\\\u00a0", "&nbsp;", "\r\n", "\\\t", "\\\u3000", "\\<br>", "=\n", "\\\"a", "Comment: x\\\n", "Comment: \"a\\\n", "Comment: \\"]) {
      let took: number[] = [];
      for (let attempt = 0; attempt < 3; attempt++) {
        took = [];
        for (const n of [4096, 32768]) {
          const text = "-----BEGIN RSA PRIVATE KEY-----" + piece.repeat(Math.ceil(n / piece.length)).slice(0, n) + "Z";
          const t0 = performance.now();
          redactText(text);
          took.push(performance.now() - t0);
        }
        if (!(took[1]! > 50 && took[1]! > 20 * took[0]!)) break;
      }
      expect(took[1]! > 50 && took[1]! > 20 * took[0]!, `${JSON.stringify(piece)}: ${took}`).toBe(false);
    }
  });

  // Many megabytes after a private key's BEGIN line can run V8's regexp
  // engine out of stack; the search then removes to the end of the text
  // instead of throwing into the caller (batch 12 attack review, fifteenth
  // pass). Ordinary text after a BEGIN line no longer reaches that point.
  it("never throws on many megabytes after a private key's BEGIN line", { timeout: 300000 }, () => {
    const mb = 1024 * 1024;
    const prose = "log -----BEGIN RSA PRIVATE KEY----- was printed. " + "INFO request served in 12 ms path=/api/v1/items\n".repeat(196000);
    expect(redactText(prose).text).toBe("log [REDACTED:private_key_pem] was printed. " + "INFO request served in 12 ms path=/api/v1/items\n".repeat(196000));
    const hostile = "pre -----BEGIN RSA PRIVATE KEY-----" + "-x".repeat(8 * mb) + "-----END RSA PRIVATE KEY-----\nAFTER";
    expect(redactText(hostile).text).toBe("pre [REDACTED:private_key_pem]");
  });
});
