-- Migration 073: run ids and event ids are unique within a project.
--
-- Until this migration a run id (executions.execution_id) and an event
-- id (events.event_id) had to be unique across the whole server. So one
-- project could learn whether an id was used in another project, and
-- could take a guessable id first so another project's run start or
-- event was refused. Each id is now unique within its project: a run is
-- keyed by (project_id, execution_id) and an event by (project_id,
-- event_id), and every table keyed by a run or event id is keyed the same
-- way (owner decision, 20 December 2026). No id value changes, so every
-- digest, signed report and anchored proof still checks.
--
-- Events did not record their project; it is copied from each event's
-- run. A link from a classification to its run, and from an event to its
-- run, now names the project too.
--
-- The whole change is one statement, so Postgres applies all of it or
-- none of it. Keys and links are found by what they cover, not by name,
-- so a database whose constraints were named differently is changed the
-- same way, and running it again leaves the same tables.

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

  ALTER TABLE execution_failure_groups ADD COLUMN IF NOT EXISTS project_id TEXT;
  UPDATE execution_failure_groups m
     SET project_id = x.project_id
    FROM executions x
   WHERE m.project_id IS NULL
     AND x.execution_id = m.execution_id;
  UPDATE execution_failure_groups m
     SET project_id = g.project_id
    FROM failure_groups g
   WHERE m.project_id IS NULL
     AND g.group_id = m.group_id;
  UPDATE execution_failure_groups SET project_id = '' WHERE project_id IS NULL;
  ALTER TABLE execution_failure_groups ALTER COLUMN project_id SET NOT NULL;

  -- Every link to a run, then every key being replaced.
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
       AND conrelid IN ('executions'::regclass, 'events'::regclass,
                        'execution_failure_groups'::regclass, 'execution_digests'::regclass,
                        'report_chain'::regclass, 'report_chain_status'::regclass)
  LOOP
    EXECUTE format('ALTER TABLE %s DROP CONSTRAINT %I', c.tbl, c.conname);
  END LOOP;

  ALTER TABLE executions ADD PRIMARY KEY (project_id, execution_id);
  ALTER TABLE events ADD PRIMARY KEY (project_id, event_id);
  ALTER TABLE events ADD CONSTRAINT events_execution_fkey
    FOREIGN KEY (project_id, execution_id) REFERENCES executions(project_id, execution_id) ON DELETE CASCADE;
  ALTER TABLE execution_failure_groups ADD PRIMARY KEY (project_id, execution_id, group_id);
  ALTER TABLE execution_failure_groups ADD CONSTRAINT execution_failure_groups_execution_fkey
    FOREIGN KEY (project_id, execution_id) REFERENCES executions(project_id, execution_id) ON DELETE CASCADE;
  ALTER TABLE execution_digests ADD PRIMARY KEY (project_id, execution_id);
  ALTER TABLE report_chain ADD PRIMARY KEY (project_id, event_id);
  ALTER TABLE report_chain_status ADD PRIMARY KEY (project_id, execution_id);

  DROP INDEX IF EXISTS idx_events_execution_sequence;
  CREATE INDEX idx_events_execution_sequence ON events(project_id, execution_id, sequence);
  DROP INDEX IF EXISTS idx_execution_failure_groups_execution;
  CREATE INDEX idx_execution_failure_groups_execution ON execution_failure_groups (project_id, execution_id);
  DROP INDEX IF EXISTS idx_report_chain_execution;
  CREATE INDEX idx_report_chain_execution ON report_chain(project_id, execution_id);
END
$do$;

-- Every event as reports read it (migration 072), now with its project.
-- A view's columns can only be added at its end.

CREATE OR REPLACE VIEW readable_events AS
SELECT event_id, execution_id, event_type, sequence, timestamp,
       duration_ms, payload, created_at, after_digest, sent_sha256, project_id
  FROM events
 WHERE payload IS NULL OR readable_jsonb(payload) IS NOT NULL;

CREATE OR REPLACE VIEW tool_events AS
SELECT execution_id, event_type, sequence, timestamp, payload, project_id
  FROM readable_events
 WHERE event_type = 'tool_call'
UNION ALL
SELECT execution_id, event_type, sequence, timestamp,
       jsonb_build_object(
         'tool_name', COALESCE(readable_jsonb(payload)->>'server_name', '') || '/' ||
                      COALESCE(readable_jsonb(payload)->>'method', ''),
         'status', CASE
                     WHEN COALESCE(readable_jsonb(payload)->>'error', '') <> ''
                       OR COALESCE(readable_jsonb(payload)->>'error_class', '') <> ''
                     THEN 'failed' ELSE 'ok' END,
         'exception_type', readable_jsonb(payload)->>'error_class',
         'exception_message', readable_jsonb(payload)->>'error',
         'arguments', readable_jsonb(payload)->'arguments',
         'return_value', readable_jsonb(payload)->'return_value',
         'input_schema_hash', readable_jsonb(payload)->>'input_schema_hash',
         'tool_description', readable_jsonb(payload)->>'tool_description',
         'server_name', readable_jsonb(payload)->>'server_name',
         'method', readable_jsonb(payload)->>'method',
         'server_url', readable_jsonb(payload)->>'server_url',
         'latency_ms', readable_jsonb(payload)->'latency_ms',
         'effects', readable_jsonb(payload)->'effects'
       )::text AS payload,
       project_id
  FROM readable_events
 WHERE event_type = 'mcp_call';
