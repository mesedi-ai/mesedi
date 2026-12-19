-- Migration 069: a fingerprint of each run's start exactly as it was sent.
--
-- An SDK sends a run's start again when it never heard the answer. Until
-- this migration the repeat broke the runs table's unique id, the server
-- answered 500 and paged the operator, and the SDK tried three more
-- times. Now a start sent again identically is answered as started and
-- counted once; a changed one is refused with 409 and alerts the operator
-- under MESEDI_CHANGED_EVENT_PAGE_MINUTES; an id another project uses is
-- refused (owner decision, 18 December 2026, "same rules as events").
-- Runs started before this migration keep the empty default and are
-- compared on the fields only a start sets.

ALTER TABLE executions ADD COLUMN IF NOT EXISTS sent_sha256 TEXT NOT NULL DEFAULT '';
