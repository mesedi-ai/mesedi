-- Migration 071: an index for walking run trees down.
--
-- A run tree is read by following parent links from a run to its
-- children. With no index on the parent link, each step read every run
-- of the project, so a deep tree in a large project grew slow and the
-- check at every run's end grew with the project.

CREATE INDEX IF NOT EXISTS idx_executions_parent_link ON executions (project_id, parent_execution_id);
