-- Migration 022: run ids and event ids are unique within a project.
--
-- Until this migration a run id (executions.execution_id) and an event
-- id (events.event_id) had to be unique across the whole server. So a
-- second project starting a run under an id another project had used
-- was refused with a server error, and one project could learn whether
-- an id was used in another. Each id is now unique within its project:
-- a run is keyed by (project_id, execution_id) and an event by
-- (project_id, event_id), as in the hosted edition. No id value
-- changes.
--
-- Events did not record their project; it is copied from each event's
-- run, and an event's link to its run now names the project too. The
-- link from a run to its parent run is kept as sent, with no rule that
-- the parent exists: a rule over a run id alone would let one project's
-- run block another project's clean-up.
--
-- SQLite cannot change a primary key in place, so each table is rebuilt
-- with every column and index it had, inside one transaction (a failure
-- part way leaves it unchanged), with link checks off while the old
-- tables are dropped.

PRAGMA foreign_keys = OFF;

BEGIN;

ALTER TABLE events ADD COLUMN project_id TEXT;

UPDATE events
   SET project_id = COALESCE(
       (SELECT x.project_id FROM executions x WHERE x.execution_id = events.execution_id), '')
 WHERE project_id IS NULL;

CREATE TABLE executions_rebuilt (
    execution_id        TEXT NOT NULL,
    project_id          TEXT NOT NULL REFERENCES projects(project_id) ON DELETE CASCADE,
    parent_execution_id TEXT,
    status              TEXT NOT NULL,
    started_at          TIMESTAMP NOT NULL,
    ended_at            TIMESTAMP,
    duration_ms         INTEGER,
    total_tokens_in     INTEGER,
    total_tokens_out    INTEGER,
    estimated_cost_usd  REAL,
    input_summary       TEXT,
    output_summary      TEXT,
    crash_signature     TEXT,
    sdk_version         TEXT,
    sdk_language        TEXT,
    created_at          TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    failure_group_id    TEXT,
    tenant_id           TEXT,
    paused_at           TIMESTAMP,
    total_paused_ms     INTEGER NOT NULL DEFAULT 0,
    pause_count         INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (project_id, execution_id)
);

INSERT INTO executions_rebuilt (
    execution_id, project_id, parent_execution_id, status, started_at,
    ended_at, duration_ms, total_tokens_in, total_tokens_out,
    estimated_cost_usd, input_summary, output_summary, crash_signature,
    sdk_version, sdk_language, created_at, failure_group_id, tenant_id,
    paused_at, total_paused_ms, pause_count
)
SELECT
    execution_id, project_id, parent_execution_id, status, started_at,
    ended_at, duration_ms, total_tokens_in, total_tokens_out,
    estimated_cost_usd, input_summary, output_summary, crash_signature,
    sdk_version, sdk_language, created_at, failure_group_id, tenant_id,
    paused_at, total_paused_ms, pause_count
FROM executions;

DROP TABLE executions;

ALTER TABLE executions_rebuilt RENAME TO executions;

CREATE INDEX idx_executions_project_started ON executions(project_id, started_at DESC);
CREATE INDEX idx_executions_status ON executions(status);
CREATE INDEX idx_executions_failure_group ON executions (failure_group_id) WHERE failure_group_id IS NOT NULL;
CREATE INDEX idx_executions_project_tenant ON executions (project_id, tenant_id) WHERE tenant_id IS NOT NULL;
CREATE INDEX idx_executions_paused_at ON executions (paused_at) WHERE paused_at IS NOT NULL;
CREATE INDEX idx_executions_parent ON executions (project_id, parent_execution_id) WHERE parent_execution_id IS NOT NULL;

CREATE TABLE events_rebuilt (
    event_id     TEXT NOT NULL,
    project_id   TEXT NOT NULL,
    execution_id TEXT NOT NULL,
    event_type   TEXT NOT NULL,
    sequence     INTEGER NOT NULL,
    timestamp    TIMESTAMP NOT NULL,
    duration_ms  INTEGER,
    payload      TEXT,
    created_at   TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (project_id, event_id),
    FOREIGN KEY (project_id, execution_id) REFERENCES executions(project_id, execution_id) ON DELETE CASCADE
);

INSERT INTO events_rebuilt (
    event_id, project_id, execution_id, event_type, sequence, timestamp,
    duration_ms, payload, created_at
)
SELECT
    event_id, project_id, execution_id, event_type, sequence, timestamp,
    duration_ms, payload, created_at
FROM events;

DROP TABLE events;

ALTER TABLE events_rebuilt RENAME TO events;

CREATE INDEX idx_events_execution_sequence ON events(project_id, execution_id, sequence);
CREATE INDEX idx_events_type_time ON events(event_type, timestamp);

INSERT OR IGNORE INTO schema_migrations (version) VALUES (22);

COMMIT;

PRAGMA foreign_keys = ON;
