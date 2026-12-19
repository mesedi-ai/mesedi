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
--
-- SQLite cannot drop such a rule in place, so the runs table is rebuilt
-- with every column, rule and index it had, inside one transaction (a
-- failure part way leaves it unchanged). Two other tables point at the
-- runs table, so checks on those links are off while the old table is
-- dropped; otherwise dropping it would delete their rows.

PRAGMA foreign_keys = OFF;

BEGIN;

CREATE TABLE executions_rebuilt (
    execution_id        TEXT PRIMARY KEY,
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
    sent_sha256         TEXT NOT NULL DEFAULT ''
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

COMMIT;

PRAGMA foreign_keys = ON;
