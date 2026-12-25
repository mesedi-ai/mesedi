-- Migration 080: keep a stop on the run it was asked of.
--
-- A stop for a running agent (POST /executions/{id}/halt, or a
-- spending ceiling set to halt) was handed only to the stop streams
-- open at that moment on the server process that took it. When the
-- agent's listener was between connections, had not connected yet, or
-- was connected to another server process, the stop was gone: nothing
-- recorded it, and no listener that connected later could be told.
--
--   * stop_requested_at  when a stop was first asked of the run while
--                        it was still going. NULL when none was. A
--                        later stop for the same run leaves it as it
--                        is, so it says how long the run has been
--                        under a stop.
--   * stop_reason        the reason of the latest stop asked, cleaned
--                        of secrets and cut to its length limit before
--                        it is saved.
--   * stop_delivered_at  when the server first wrote the stop to a
--                        listener's connection, on any server process.
--                        NULL while no listener has taken it, and for
--                        good when the run ended first.
--
-- A stop waits for delivery exactly while the run has one and has no
-- final status. Nothing here is cleared when the run ends: the row
-- keeps when the stop was asked and when, if ever, it was delivered.
--
-- Every stream reads its own run's row by the run's id, which the
-- table's primary key (project_id, execution_id) already serves, so
-- no index is added.
--
-- No row needs a value now: no stop asked before this migration was
-- kept anywhere, which is what NULL says.

ALTER TABLE executions ADD COLUMN IF NOT EXISTS stop_requested_at TIMESTAMPTZ;
ALTER TABLE executions ADD COLUMN IF NOT EXISTS stop_reason TEXT;
ALTER TABLE executions ADD COLUMN IF NOT EXISTS stop_delivered_at TIMESTAMPTZ;
