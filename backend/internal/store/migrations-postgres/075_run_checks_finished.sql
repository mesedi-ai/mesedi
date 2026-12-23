-- Migration 075: record when a run's end-of-run checks finished.
--
-- When a run ends, Mesedi saves its final status and then runs every
-- check on the whole run (drift, crashes, loops, tool failures, data
-- leakage and the rest). Until now nothing recorded whether those
-- checks ran to the end. When the caller hung up, the request was
-- stopped, the server restarted or the database failed part way, the
-- run stayed saved as ended, with whatever findings the checks had
-- reached, and a missing finding looked the same as a clean run.
--
--   * checks_finished_at   when the whole set of checks last ran to
--                          the end with no database error. NULL for a
--                          run that has not ended, and for an ended
--                          run whose checks have not finished.
--   * checks_attempted_at  when the checks were last started, by the
--                          request that ended the run or by the
--                          background pass. The pass leaves a run
--                          alone while this is recent, so two server
--                          processes do not check one run at once.
--   * checks_attempts      how many times the background pass has
--                          started the checks since the run's end was
--                          last saved. The pass stops at its limit.
--   * checks_input         what the run's end sent that the checks
--                          read and the run's own columns do not hold
--                          (the crash type, the declared end of its
--                          report chain, the cost and duration as
--                          sent), as JSON. Kept so the pass checks
--                          the run exactly as its own request would
--                          have. Cleared when the checks finish.
--
-- Runs that ended before this migration: nobody can know now whether
-- their checks finished, because nothing recorded it. They are marked
-- as finished at the run's own end time (its start time when no end
-- time was saved), so the background pass does not run every old
-- run's checks again and raise alerts for runs long past. A missing
-- finding on a run that ended before this version stays missing.
--
-- A run awaits its checks exactly while it holds a checks_input: the
-- save of a run's end sets it and clears checks_finished_at, and the
-- finished mark sets that and clears it. The index holds only those
-- runs, a handful at any time, so the background pass and the count on
-- the detector status route never read the whole table.

ALTER TABLE executions ADD COLUMN IF NOT EXISTS checks_finished_at TIMESTAMPTZ;
ALTER TABLE executions ADD COLUMN IF NOT EXISTS checks_attempted_at TIMESTAMPTZ;
ALTER TABLE executions ADD COLUMN IF NOT EXISTS checks_attempts INTEGER NOT NULL DEFAULT 0;
ALTER TABLE executions ADD COLUMN IF NOT EXISTS checks_input TEXT;

UPDATE executions
   SET checks_finished_at = COALESCE(ended_at, started_at)
 WHERE status IN ('completed', 'crashed', 'halted', 'timeout', 'validation_failed');

CREATE INDEX IF NOT EXISTS idx_executions_checks_unfinished
    ON executions (project_id, execution_id)
    WHERE checks_input IS NOT NULL;
