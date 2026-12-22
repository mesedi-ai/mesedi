-- Migration 022: run ids and event ids are unique within a project.
-- See migrations/022_ids_unique_per_project.sql for the reasons. Postgres
-- changes the keys in place; the whole change is one statement, so a
-- failure part way leaves the tables unchanged. No id value changes.

DO $do$
DECLARE
  c record;
BEGIN
  ALTER TABLE events ADD COLUMN IF NOT EXISTS project_id TEXT;
  UPDATE events e
     SET project_id = x.project_id
    FROM executions x
   WHERE e.project_id IS NULL
     AND x.execution_id = e.execution_id;
  UPDATE events SET project_id = '' WHERE project_id IS NULL;
  ALTER TABLE events ALTER COLUMN project_id SET NOT NULL;
  -- Every link to a run (the parent rule included), then every key
  -- being replaced.
  FOR c IN
    SELECT conrelid::regclass AS tbl, conname
      FROM pg_constraint
     WHERE contype = 'f' AND confrelid = 'executions'::regclass
  LOOP
    EXECUTE format('ALTER TABLE %s DROP CONSTRAINT %I', c.tbl, c.conname);
  END LOOP;
  FOR c IN
    SELECT conrelid::regclass AS tbl, conname
      FROM pg_constraint
     WHERE contype = 'p'
       AND conrelid IN ('executions'::regclass, 'events'::regclass)
  LOOP
    EXECUTE format('ALTER TABLE %s DROP CONSTRAINT %I', c.tbl, c.conname);
  END LOOP;
  ALTER TABLE executions ADD PRIMARY KEY (project_id, execution_id);
  ALTER TABLE events ADD PRIMARY KEY (project_id, event_id);
  ALTER TABLE events ADD CONSTRAINT events_execution_fkey
    FOREIGN KEY (project_id, execution_id) REFERENCES executions(project_id, execution_id) ON DELETE CASCADE;
  DROP INDEX IF EXISTS idx_events_execution_sequence;
  CREATE INDEX idx_events_execution_sequence ON events(project_id, execution_id, sequence);
  CREATE INDEX IF NOT EXISTS idx_executions_parent ON executions (project_id, parent_execution_id)
    WHERE parent_execution_id IS NOT NULL;
END
$do$;

INSERT INTO schema_migrations (version) VALUES (22) ON CONFLICT (version) DO NOTHING;
