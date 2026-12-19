-- Migration 068: a fingerprint of each event exactly as it was sent.
--
-- An SDK sends an upload again when it never heard the answer. The
-- server recognises such a resend by this fingerprint, the SHA-256 of
-- the event as received, before any check or secret removal runs: an
-- event already saved with the same fingerprint is answered as saved
-- and skipped, and one saved with a different fingerprint refuses the
-- whole upload (owner decision, 18 December 2026). It is the same kind
-- of value report_chain.payload_sha256 already keeps for chained
-- reports (migration 067). Events saved before this migration keep the
-- empty default; the finding events the server writes itself hold
-- 'written-by-mesedi', so an event a client sends under a finding's id
-- is refused as changed.

ALTER TABLE events ADD COLUMN IF NOT EXISTS sent_sha256 TEXT NOT NULL DEFAULT '';
