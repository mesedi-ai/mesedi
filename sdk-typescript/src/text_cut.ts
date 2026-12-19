/**
 * Cutting text without splitting a character.
 *
 * A JavaScript string counts UTF-16 units, and a character outside the
 * basic plane (an emoji, for one) takes two. Cutting between the two
 * leaves half a character, which JSON sends as an unpaired surrogate
 * escape; a Mesedi server on Postgres cannot read that back and refuses
 * the event. Every cut of text bound for Mesedi goes through cutAt.
 */

/** The first at most max UTF-16 units of text, never half a character. */
export function cutAt(text: string, max: number): string {
  if (max <= 0) return "";
  if (text.length <= max) return text;
  const last = text.charCodeAt(max - 1);
  const end = last >= 0xd800 && last <= 0xdbff ? max - 1 : max;
  return text.slice(0, end);
}
