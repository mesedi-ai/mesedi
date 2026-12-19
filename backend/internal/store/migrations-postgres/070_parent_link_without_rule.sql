-- Migration 070: a run's parent link no longer has to name a saved run.
--
-- A run can name the run it was started inside (parent_execution_id).
-- Until this migration the database insisted that parent existed
-- anywhere on the server. So one project could link a run to another
-- project's run and block that project's clean-up and account deletion,
-- and a missing parent was a server error that paged the operator; inside one project an old parent
-- with a young child stopped the whole clean-up. The link is now kept
-- exactly as sent with no rule; every read shows run trees within the
-- run's own project only, so a link to another project's run or to a run
-- that never arrived shows no parent, and links that loop show each run
-- once (owner decision, 18 December 2026).

ALTER TABLE executions DROP CONSTRAINT IF EXISTS executions_parent_execution_id_fkey;
