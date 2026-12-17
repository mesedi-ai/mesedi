/**
 * The decoding step on its own, matching the Python SDK's helper tests
 * (sdk-python/tests/test_redact_helpers.py): a broken step names itself
 * instead of showing up as one shared vector among hundreds.
 */
import { describe, expect, it } from "vitest";

import { decode, decodePass } from "./redact_decode.js";

describe("decodePass", () => {
  it("reads codes, giving each character's source index plus the end", () => {
    const [out, idx, gaps] = decodePass("a%41b", null, true);
    expect(out).toBe("aAb");
    expect(idx).toEqual([0, 1, 4, 5]);
    expect(Array.from(gaps)).toEqual([0, 0, 0, 0]);
  });

  it("without codes only drops invisible characters, leaving a gap", () => {
    const [out, idx, gaps] = decodePass("a\u200bb", null, false);
    expect(out).toBe("ab");
    expect(idx).toEqual([0, 2, 3]);
    expect(Array.from(gaps)).toEqual([0, 1, 0]);
  });
});

describe("decode", () => {
  it("reads two layers of codes", () => {
    const [out, pos, gaps] = decode("a%2541b");
    expect(out).toBe("aAb");
    expect(pos).toEqual([0, 1, 6, 7]);
    expect(Array.from(gaps)).toEqual([0, 0, 0, 0]);
  });
});
