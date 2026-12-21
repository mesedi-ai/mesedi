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
-- SQLite cannot change a primary key in place, so each table is rebuilt
-- with every column, rule and index it had, inside one transaction (a
-- failure part way leaves it unchanged), with link checks off while the
-- old tables are dropped, as migration 070 does. The added project
-- columns are added first and filled, so running this file again over
-- tables it already rebuilt keeps every row.

PRAGMA foreign_keys = OFF;

BEGIN;

ALTER TABLE events ADD COLUMN project_id TEXT;

UPDATE events
   SET project_id = COALESCE(
       (SELECT x.project_id FROM executions x WHERE x.execution_id = events.execution_id), '')
 WHERE project_id IS NULL;

ALTER TABLE execution_failure_groups ADD COLUMN project_id TEXT;

UPDATE execution_failure_groups
   SET project_id = COALESCE(
       (SELECT x.project_id FROM executions x WHERE x.execution_id = execution_failure_groups.execution_id),
       (SELECT g.project_id FROM failure_groups g WHERE g.group_id = execution_failure_groups.group_id),
       '')
 WHERE project_id IS NULL;

DROP VIEW IF EXISTS tool_events;

-- Runs.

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
    api_key_id          TEXT,
    sealed_at           TIMESTAMP,
    sent_sha256         TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (project_id, execution_id)
);

INSERT INTO executions_rebuilt (
    execution_id, project_id, parent_execution_id, status, started_at,
    ended_at, duration_ms, total_tokens_in, total_tokens_out,
    estimated_cost_usd, input_summary, output_summary, crash_signature,
    sdk_version, sdk_language, created_at, failure_group_id, tenant_id,
    paused_at, total_paused_ms, pause_count, api_key_id, sealed_at,
    sent_sha256
)
SELECT
    execution_id, project_id, parent_execution_id, status, started_at,
    ended_at, duration_ms, total_tokens_in, total_tokens_out,
    estimated_cost_usd, input_summary, output_summary, crash_signature,
    sdk_version, sdk_language, created_at, failure_group_id, tenant_id,
    paused_at, total_paused_ms, pause_count, api_key_id, sealed_at,
    sent_sha256
FROM executions;

DROP TABLE executions;

ALTER TABLE executions_rebuilt RENAME TO executions;

CREATE INDEX idx_executions_api_key_started
    ON executions (api_key_id, started_at DESC)
    WHERE api_key_id IS NOT NULL;

CREATE INDEX idx_executions_failure_group
    ON executions (failure_group_id)
    WHERE failure_group_id IS NOT NULL;

CREATE INDEX idx_executions_parent_link ON executions (project_id, parent_execution_id);

CREATE INDEX idx_executions_paused_at
    ON executions (paused_at)
    WHERE paused_at IS NOT NULL;

CREATE INDEX idx_executions_project_started ON executions(project_id, started_at DESC);

CREATE INDEX idx_executions_project_tenant
    ON executions (project_id, tenant_id)
    WHERE tenant_id IS NOT NULL;

CREATE INDEX idx_executions_sealed_at
    ON executions(sealed_at, project_id);

CREATE INDEX idx_executions_status ON executions(status);

CREATE INDEX idx_executions_unsealed
    ON executions(ended_at) WHERE sealed_at IS NULL;

-- Events.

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
    after_digest INTEGER NOT NULL DEFAULT 0,
    sent_sha256  TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (project_id, event_id),
    FOREIGN KEY (project_id, execution_id) REFERENCES executions(project_id, execution_id) ON DELETE CASCADE
);

INSERT INTO events_rebuilt (
    event_id, project_id, execution_id, event_type, sequence, timestamp,
    duration_ms, payload, created_at, after_digest, sent_sha256
)
SELECT
    event_id, project_id, execution_id, event_type, sequence, timestamp,
    duration_ms, payload, created_at, after_digest, sent_sha256
FROM events;

DROP TABLE events;

ALTER TABLE events_rebuilt RENAME TO events;

CREATE INDEX idx_events_execution_sequence ON events(project_id, execution_id, sequence);

CREATE INDEX idx_events_type_time ON events(event_type, timestamp);

-- Classifications of runs.

CREATE TABLE execution_failure_groups_rebuilt (
    project_id    TEXT NOT NULL,
    execution_id  TEXT NOT NULL,
    group_id      TEXT NOT NULL,
    is_primary    INTEGER NOT NULL DEFAULT 0,
    classified_at TEXT NOT NULL,
    PRIMARY KEY (project_id, execution_id, group_id),
    FOREIGN KEY (project_id, execution_id) REFERENCES executions(project_id, execution_id) ON DELETE CASCADE,
    FOREIGN KEY (group_id) REFERENCES failure_groups(group_id) ON DELETE CASCADE
);

INSERT INTO execution_failure_groups_rebuilt (
    project_id, execution_id, group_id, is_primary, classified_at
)
SELECT project_id, execution_id, group_id, is_primary, classified_at
FROM execution_failure_groups;

DROP TABLE execution_failure_groups;

ALTER TABLE execution_failure_groups_rebuilt RENAME TO execution_failure_groups;

CREATE INDEX idx_execution_failure_groups_execution
    ON execution_failure_groups (project_id, execution_id);

CREATE INDEX idx_execution_failure_groups_group
    ON execution_failure_groups (group_id);

-- Anchored run digests.

CREATE TABLE execution_digests_rebuilt (
    execution_id    TEXT    NOT NULL,
    project_id      TEXT    NOT NULL,
    checkpoint_seq  INTEGER NOT NULL REFERENCES checkpoints(seq),
    position        INTEGER NOT NULL,
    root            TEXT    NOT NULL,
    leaf_count      INTEGER NOT NULL,
    algorithm       TEXT    NOT NULL,
    created_at      TIMESTAMP NOT NULL,
    PRIMARY KEY (project_id, execution_id)
);

INSERT INTO execution_digests_rebuilt (
    execution_id, project_id, checkpoint_seq, position, root, leaf_count,
    algorithm, created_at
)
SELECT execution_id, project_id, checkpoint_seq, position, root, leaf_count,
       algorithm, created_at
FROM execution_digests;

DROP TABLE execution_digests;

ALTER TABLE execution_digests_rebuilt RENAME TO execution_digests;

CREATE UNIQUE INDEX idx_execution_digests_fold
    ON execution_digests(project_id, checkpoint_seq, position);

-- Report chain.

CREATE TABLE report_chain_rebuilt (
    event_id        TEXT NOT NULL,
    execution_id    TEXT NOT NULL,
    project_id      TEXT NOT NULL,
    prev_hash       TEXT NOT NULL,
    hash            TEXT NOT NULL,
    payload_sha256  TEXT NOT NULL,
    key_id          TEXT NOT NULL DEFAULT '',
    signature       TEXT NOT NULL DEFAULT '',
    recorded_at     TEXT NOT NULL,
    PRIMARY KEY (project_id, event_id)
);

INSERT INTO report_chain_rebuilt (
    event_id, execution_id, project_id, prev_hash, hash, payload_sha256,
    key_id, signature, recorded_at
)
SELECT event_id, execution_id, project_id, prev_hash, hash, payload_sha256,
       key_id, signature, recorded_at
FROM report_chain;

DROP TABLE report_chain;

ALTER TABLE report_chain_rebuilt RENAME TO report_chain;

CREATE INDEX idx_report_chain_execution
    ON report_chain(project_id, execution_id);

CREATE TABLE report_chain_status_rebuilt (
    execution_id  TEXT NOT NULL,
    project_id    TEXT NOT NULL,
    status        TEXT NOT NULL,
    detail        TEXT NOT NULL DEFAULT '',
    end_hash      TEXT NOT NULL DEFAULT '',
    end_key_id    TEXT NOT NULL DEFAULT '',
    end_signature TEXT NOT NULL DEFAULT '',
    checked_at    TEXT NOT NULL,
    PRIMARY KEY (project_id, execution_id)
);

INSERT INTO report_chain_status_rebuilt (
    execution_id, project_id, status, detail, end_hash, end_key_id,
    end_signature, checked_at
)
SELECT execution_id, project_id, status, detail, end_hash, end_key_id,
       end_signature, checked_at
FROM report_chain_status;

DROP TABLE report_chain_status;

ALTER TABLE report_chain_status_rebuilt RENAME TO report_chain_status;

-- Every tool call, ordinary or MCP (migration 065), now with its project.

CREATE VIEW tool_events AS
SELECT project_id, execution_id, event_type, sequence, timestamp, payload
  FROM events
 WHERE event_type = 'tool_call'
UNION ALL
SELECT project_id, execution_id, event_type, sequence, timestamp,
       json_object(
         'tool_name', COALESCE(json_extract(payload, '$.server_name'), '') || '/' ||
                      COALESCE(json_extract(payload, '$.method'), ''),
         'status', CASE
                     WHEN COALESCE(json_extract(payload, '$.error'), '') <> ''
                       OR COALESCE(json_extract(payload, '$.error_class'), '') <> ''
                     THEN 'failed' ELSE 'ok' END,
         'exception_type', json_extract(payload, '$.error_class'),
         'exception_message', json_extract(payload, '$.error'),
         'arguments', payload -> '$.arguments',
         'return_value', payload -> '$.return_value',
         'input_schema_hash', json_extract(payload, '$.input_schema_hash'),
         'tool_description', json_extract(payload, '$.tool_description'),
         'server_name', json_extract(payload, '$.server_name'),
         'method', json_extract(payload, '$.method'),
         'server_url', json_extract(payload, '$.server_url'),
         'latency_ms', json_extract(payload, '$.latency_ms'),
         'effects', payload -> '$.effects'
       ) AS payload
  FROM events
 WHERE event_type = 'mcp_call';

COMMIT;

PRAGMA foreign_keys = ON;
