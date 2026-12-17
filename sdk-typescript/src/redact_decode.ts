/*
 * Decoding for the secret scan (outside review round 6, N22). A key written
 * with an invisible character inside it, "%5F" for its underscore, or
 * "&#103;" for a letter is one step from usable, so text is also scanned as
 * decoded, and the matching span of the original is removed. The list is
 * fixed and identical in the backend (internal/dlp/decode.go) and the
 * Python SDK; there is no Unicode letter folding, whose tables differ
 * between runtimes.
 */
// The same fixed list as the backend's dlp.Ignorable (both scans use it).
const IGNORABLE_RANGES: ReadonlyArray<readonly [number, number]> = [
  [0x00ad, 0x00ad], [0x034f, 0x034f], [0x061c, 0x061c], [0x115f, 0x1160],
  [0x17b4, 0x17b5], [0x180b, 0x180f], [0x200b, 0x200f], [0x202a, 0x202e],
  [0x2060, 0x206f], [0x3164, 0x3164], [0xfe00, 0xfe0f], [0xfeff, 0xfeff],
  [0xffa0, 0xffa0], [0xfff0, 0xfff8], [0x1bca0, 0x1bca3], [0x1d173, 0x1d17a],
  [0xe0000, 0xe0fff],
];
const NAMED_REFS: Readonly<Record<string, string>> = {
  amp: "&", lt: "<", gt: ">", quot: '"', apos: "'",
  lowbar: "_", UnderBar: "_", period: ".", colon: ":",
  equals: "=", sol: "/", num: "#", percnt: "%", plus: "+",
  shy: "\u00ad", zwnj: "\u200c", zwj: "\u200d", lrm: "\u200e", rlm: "\u200f",
  nbsp: "\u00a0", hyphen: "\u2010",
};

function ignorable(cp: number): boolean {
  return IGNORABLE_RANGES.some(([lo, hi]) => cp >= lo && cp <= hi);
}

/**
 * The blocks of combining marks, which the secret scan drops as it drops
 * invisible characters, as the backend's combiningMark.
 */
const COMBINING_RANGES: ReadonlyArray<readonly [number, number]> = [
  [0x0300, 0x036f], [0x1ab0, 0x1aff], [0x1dc0, 0x1dff], [0x20d0, 0x20ff], [0xfe20, 0xfe2f],
];

function combiningMark(cp: number): boolean {
  return COMBINING_RANGES.some(([lo, hi]) => cp >= lo && cp <= hi);
}

/** The names on NAMED_REFS that HTML also reads with no closing ";", as the backend's legacyRefs. */
const LEGACY_REFS = ["amp", "lt", "gt", "quot", "nbsp", "shy"] as const;

/**
 * The character a reference at text[i] stands for, and its length. "&#N"
 * or "&#xH" is any number of leading zeros, then at most 7 decimal or 6
 * hex digits for a valid code point, with the ";" after it read when there
 * is one ("&#95A" is "_" then "A"); "&name;" is a name on NAMED_REFS, and
 * one of LEGACY_REFS is read with no ";" too, as the backend does
 * (internal/dlp/decode.go charRef).
 */
function charRef(text: string, i: number): [string, number] | null {
  if (text[i + 1] === "#") {
    let j = i + 2;
    let allowed = /[0-9]/;
    let limit = 7;
    let base = 10;
    if (text[j] === "x" || text[j] === "X") {
      j = i + 3;
      allowed = /[0-9a-fA-F]/;
      limit = 6;
      base = 16;
    }
    let k = j;
    while (k < text.length && text[k] === "0") k++;
    const sig = k;
    while (k < text.length && allowed.test(text[k]!)) k++;
    if (k === j || k - sig > limit) return null;
    const cp = k > sig ? parseInt(text.slice(sig, k), base) : 0;
    if (!validCp(cp)) return null;
    if (text[k] === ";") k++;
    return [String.fromCodePoint(cp), k - i];
  }
  let k = i + 1;
  while (k < text.length && k - i <= 10 && /[A-Za-z]/.test(text[k]!)) k++;
  const name = text.slice(i + 1, k);
  if (text[k] === ";" && Object.prototype.hasOwnProperty.call(NAMED_REFS, name)) return [NAMED_REFS[name]!, k + 1 - i];
  for (const legacy of LEGACY_REFS) {
    if (text.startsWith(legacy, i + 1)) return [NAMED_REFS[legacy]!, 1 + legacy.length];
  }
  return null;
}

function validCp(cp: number): boolean {
  return cp > 0 && cp <= 0x10ffff && !(cp >= 0xd800 && cp <= 0xdfff);
}

function hexValue(text: string, at: number, n: number): number | null {
  const digits = text.slice(at, at + n);
  return digits.length === n && /^[0-9a-fA-F]+$/.test(digits) ? parseInt(digits, 16) : null;
}

/**
 * A backslash before "_", "-" or "/"; \xHH; \uHHHH, a surrogate pair of them,
 * or \u{H...}; \UHHHHHHHH; or a three-digit octal escape, as the backend
 * reads them (internal/dlp/decode.go backslashEscape).
 */
// "\n", "\t", "\r", "\b" and "\f" read as the control characters they
// stand for: a typed "\n" before a key is a line break in double-encoded
// JSON, not the letter n touching the key (the backend's controlEscapes).
const CONTROL_ESCAPES: Record<string, string> = { n: "\n", t: "\t", r: "\r", b: "\b", f: "\f", v: "\v" };

function backslashEscape(text: string, i: number): [string, number] | null {
  const c = text[i + 1];
  if (c === "_" || c === "-" || c === "/") return [c, 2];
  if (c !== undefined && Object.prototype.hasOwnProperty.call(CONTROL_ESCAPES, c)) return [CONTROL_ESCAPES[c]!, 2];
  if (c === "x" || c === "U") {
    const n = c === "x" ? 2 : 8;
    const cp = hexValue(text, i + 2, n);
    return cp !== null && validCp(cp) ? [String.fromCodePoint(cp), 2 + n] : null;
  }
  if (c === "u" && text[i + 2] === "{") {
    // The "}" is looked for in the next ten characters only, as the backend.
    const rel = text.slice(i, i + 10).indexOf("}");
    if (rel < 4 || rel > 9) return null;
    const end = i + rel;
    const cp = hexValue(text, i + 3, end - i - 3);
    return cp !== null && validCp(cp) ? [String.fromCodePoint(cp), end + 1 - i] : null;
  }
  if (c === "u") {
    const hi = hexValue(text, i + 2, 4);
    if (hi === null) return null;
    if (hi >= 0xd800 && hi <= 0xdbff && text.slice(i + 6, i + 8) === "\\u") {
      const lo = hexValue(text, i + 8, 4);
      if (lo !== null && lo >= 0xdc00 && lo <= 0xdfff) {
        return [String.fromCodePoint(0x10000 + ((hi - 0xd800) << 10) + (lo - 0xdc00)), 12];
      }
    }
    return validCp(hi) ? [String.fromCodePoint(hi), 6] : null;
  }
  if (c !== undefined && c >= "0" && c <= "3") {
    const rest = text.slice(i + 2, i + 4);
    if (/^[0-7]{2}$/.test(rest)) {
      const cp = parseInt(c + rest, 8);
      return validCp(cp) ? [String.fromCodePoint(cp), 4] : null;
    }
  }
  return null;
}

// ignoreBOM: a byte order mark written as "%EF%BB%BF" is a character to
// decode and drop like any invisible one, not a header to strip, as the
// backend reads it (batch 12 attack review, third pass).
const UTF8 = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true });

/**
 * %HH for a plain character, or the %HH codes of one character in UTF-8
 * ("%E2%80%8B", a zero-width space), as the backend reads them
 * (internal/dlp/decode.go percentCode).
 */
function percentCode(text: string, i: number): [string, number] | null {
  const v = hexValue(text, i + 1, 2);
  if (v === null) return null;
  if (v <= 0x7f) return [String.fromCharCode(v), 3];
  const need = v >= 0xc2 && v <= 0xdf ? 1 : v >= 0xe0 && v <= 0xef ? 2 : v >= 0xf0 && v <= 0xf4 ? 3 : 0;
  if (need === 0) return null;
  const bytes = [v];
  for (let k = 1; k <= need; k++) {
    if (text[i + 3 * k] !== "%") return null;
    const b = hexValue(text, i + 3 * k + 1, 2);
    if (b === null) return null;
    bytes.push(b);
  }
  let ch: string;
  try {
    ch = UTF8.decode(new Uint8Array(bytes));
  } catch {
    return null;
  }
  const cp = ch.codePointAt(0)!;
  return Array.from(ch).length === 1 && validCp(cp) ? [ch, 3 * (need + 1)] : null;
}

/**
 * The invisible characters dropped, then decodePass repeated until nothing
 * changes, at most three times: the decoded text; for each of its code
 * units, the index in text where the character it came from starts, plus
 * text.length; and the gaps, 1 on the first code unit of each character
 * with an invisible character dropped just before it, plus one for the
 * end. The first pass, which only drops, is not one of the three, as the
 * backend does (internal/dlp/decode.go decodeForSecrets). With reveal, text
 * hidden in tag characters is read as the letters it mirrors instead of
 * dropped, a tag letter written as a code too; saw.tag is set if any tag
 * letter was met.
 */
export function decode(text: string, reveal = false, saw: { tag: boolean } | null = null): [string, number[], Uint8Array] {
  let [cur, pos, gaps] = decodePass(text, null, false, reveal, saw);
  for (let round = 0; round < 3; round++) {
    const [next, idx, nextGaps] = decodePass(cur, gaps, true, reveal, saw);
    if (next === cur) break;
    pos = idx.map((j) => pos[j]!);
    cur = next;
    gaps = nextGaps;
  }
  return [cur, pos, gaps];
}

/** A tag character that mirrors a printable ASCII character, as the backend's isTagLetter. */
function isTagLetter(cp: number): boolean {
  return cp >= 0xe0020 && cp <= 0xe007e;
}

/**
 * One pass of the decoding (only dropping invisible characters when codes
 * is false), with each result code unit's source index in text, plus
 * text.length, and the gaps carried through.
 */
export function decodePass(
  text: string, inGaps: Uint8Array | null, codes: boolean, reveal = false, saw: { tag: boolean } | null = null,
): [string, number[], Uint8Array] {
  let out = "";
  const idx: number[] = [];
  const gaps: number[] = [];
  let dropped = false;
  // Whether the last kept character was a tag letter read as the letter it
  // mirrors: each boundary between hidden and visible text is a gap, as the
  // backend does.
  let lastRevealed = false;
  const emit = (ch: string, at: number): void => {
    let gap = dropped || (inGaps !== null && inGaps[at] !== 0);
    const cp = ch.codePointAt(0)!;
    let revealed = false;
    if (isTagLetter(cp)) {
      if (saw !== null) saw.tag = true;
      if (reveal) {
        ch = String.fromCodePoint(cp - 0xe0000);
        revealed = true;
      }
    }
    if (ignorable(ch.codePointAt(0)!) || combiningMark(ch.codePointAt(0)!)) {
      dropped = true;
      return;
    }
    gap = gap || (out.length > 0 && revealed !== lastRevealed);
    dropped = false;
    lastRevealed = revealed;
    out += ch;
    for (let k = 0; k < ch.length; k++) {
      idx.push(at);
      gaps.push(k === 0 && gap ? 1 : 0);
    }
  };
  let i = 0;
  while (i < text.length) {
    const cp = text.codePointAt(i)!;
    const ch = String.fromCodePoint(cp);
    const dec = !codes
      ? null
      : ch === "&"
        ? charRef(text, i)
        : ch === "\\"
          ? backslashEscape(text, i)
          : ch === "%"
            ? percentCode(text, i)
            : null;
    if (dec) {
      emit(dec[0], i);
      i += dec[1];
      continue;
    }
    emit(ch, i);
    i += ch.length;
  }
  idx.push(text.length);
  gaps.push(dropped || (inGaps !== null && inGaps[text.length] !== 0) ? 1 : 0);
  return [out, idx, Uint8Array.from(gaps)];
}
