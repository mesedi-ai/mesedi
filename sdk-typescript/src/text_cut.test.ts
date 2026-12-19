import { describe, expect, it } from "vitest";
import { cutAt } from "./text_cut.js";
import { truncateClean, cutClean } from "./redact.js";

// A cut never leaves half a character, which a Mesedi server on Postgres
// refuses as an unpaired surrogate.
const unpaired = (s: string) => /[\ud800-\udbff](?![\udc00-\udfff])|(?<![\ud800-\udbff])[\udc00-\udfff]/.test(s);

describe("cutAt", () => {
  it("keeps whole characters at every cut", () => {
    const text = "ab😀cd😀😀e";
    for (let n = 0; n <= text.length + 1; n++) {
      const got = cutAt(text, n);
      expect(unpaired(got)).toBe(false);
      expect(got.length).toBeLessThanOrEqual(Math.max(n, 0));
      expect(text.startsWith(got)).toBe(true);
    }
  });
  it("cuts at max when no character is split", () => {
    expect(cutAt("abcdef", 3)).toBe("abc");
    expect(cutAt("ab😀", 3)).toBe("ab");
    expect(cutAt("ab😀", 4)).toBe("ab😀");
  });
  it("is used by the cleaning cuts", () => {
    const text = "x".repeat(999) + "😀" + "y".repeat(10);
    expect(unpaired(cutClean(text, 1000))).toBe(false);
    expect(unpaired(truncateClean(text, 1003))).toBe(false);
  });
});
