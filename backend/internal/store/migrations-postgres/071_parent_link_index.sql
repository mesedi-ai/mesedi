-- Migration 071: an index for walking run trees down.
--
-- A run tree is read by following parent links from a run to its
-- children. With no index on the parent link, each step read every run
-- of the project, so a deep tree in a large project took seconds and the
-- check at every run's end grew with the project. A hash index has no
-- size limit on the value, so no saved parent link can stop it being
-- built.

CREATE INDEX IF NOT EXISTS idx_executions_parent_link ON executions USING hash (parent_execution_id);
