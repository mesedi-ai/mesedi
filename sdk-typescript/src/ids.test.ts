import { readdirSync, readFileSync } from "node:fs";
import { join } from "node:path";
import { describe, expect, it } from "vitest";
import { ID_RANDOM_BYTES, newEventId, newExecutionId } from "./context.js";

// Ids are unique across every project a server holds, so they carry 16
// random bytes; a 12-character id clashes at about 16 million events.
describe("event and run ids", () => {
  it("are 32 random hex characters after their prefix", () => {
    expect(ID_RANDOM_BYTES).toBe(16);
    expect(newEventId()).toMatch(/^evt-[0-9a-f]{32}$/);
    expect(newExecutionId()).toMatch(/^exec-[0-9a-f]{32}$/);
    const seen = new Set(Array.from({ length: 1000 }, () => newEventId()));
    expect(seen.size).toBe(1000);
  });

  it("are made in one place only", () => {
    const short = /randomUUID\(\)[^;]*slice\(0,\s*12\)/;
    for (const name of readdirSync(__dirname)) {
      if (!name.endsWith(".ts") || name.endsWith(".test.ts")) continue;
      expect(short.test(readFileSync(join(__dirname, name), "utf8")), name).toBe(false);
    }
  });
});
