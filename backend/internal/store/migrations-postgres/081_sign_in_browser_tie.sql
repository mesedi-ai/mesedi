-- Migration 081: tie a sign-in to the browser that began it.
--
-- The last step of a sign-in is the browser's visit to the API with a
-- one-time code (migration 074). Until now a valid code signed in
-- whichever browser presented it, so another web page could send a
-- signed-in person's browser there with a code made for a different
-- account, and the person was moved into that account without a word.
-- An emailed sign-in link had the same weakness: it signed in whoever
-- opened it, with nothing naming the account.
--
-- Now the browser that begins a sign-in asks the API for a tie first.
-- The API keeps a secret in a cookie for its own address and gives the
-- dashboard page a value derived from it; that value travels with the
-- sign-in (to the emailed link's row, to the row of a paused two-step
-- sign-in, to the one-time code), and each row keeps only its SHA-256.
-- At the last step the API signs in at once only a browser whose
-- cookie gives the same value. Any other browser is shown a page that
-- names the account and must press continue.
--
--   browser_tie_hash      the SHA-256 of the tie of the browser that
--                         began the sign-in; empty when there is none
--                         (a dashboard from before this migration),
--                         and then every browser is asked.
--   awaits_confirmation   true once a browser that is not tied to the
--                         sign-in arrived with the code. The row is
--                         then no longer the code: its code_hash is
--                         replaced by the hash of a value only that
--                         browser's cookie holds, and it can be used
--                         only by the page's continue, for 10 minutes.
--                         The code itself stays single use.

ALTER TABLE session_handoff_codes ADD COLUMN IF NOT EXISTS browser_tie_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE session_handoff_codes ADD COLUMN IF NOT EXISTS awaits_confirmation BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE pending_2fa_tokens ADD COLUMN IF NOT EXISTS browser_tie_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE magic_link_tokens ADD COLUMN IF NOT EXISTS browser_tie_hash TEXT NOT NULL DEFAULT '';
