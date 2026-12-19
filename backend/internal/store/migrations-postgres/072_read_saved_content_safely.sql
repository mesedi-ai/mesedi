-- 072: reports read event content through readable_jsonb.
--
-- Event content is saved as text, exactly as it is digested into the
-- evidence chain, and is never rewritten afterwards. Some text Postgres
-- keeps but cannot read as JSON: an escaped NUL character, half of a
-- character pair, a number beyond its range. Servers before this release
-- saved such content, and a server still running that release during an
-- upgrade can save more. One such event used to fail every report that
-- read its table as JSON, for every project (owner decision 2026-12-19:
-- never rewrite a saved record; reports skip what cannot be read).
--
-- readable_jsonb returns the content as JSON, or NULL when Postgres
-- cannot read it, which every report already treats as an event with no
-- content. From Postgres 16 it asks Postgres itself (pg_input_is_valid);
-- before that it catches the error, which is slower. The two differ in
-- one case no server can save: content nested some 20,000 deep fails
-- the first form outright (the decoder refuses anything past 10,000).
-- It is written in PL/pgSQL on purpose: a plain SQL function is merged
-- into the query, and the planner then reads a constant's content before
-- the check runs and fails (measured on Postgres 17).
DO $do$
BEGIN
  IF current_setting('server_version_num')::int >= 160000 THEN
    EXECUTE $f$
      CREATE OR REPLACE FUNCTION readable_jsonb(content text) RETURNS jsonb
      LANGUAGE plpgsql STABLE PARALLEL SAFE
      AS $b$
      BEGIN
        IF pg_input_is_valid(content, 'jsonb') THEN
          RETURN content::jsonb;
        END IF;
        RETURN NULL;
      END
      $b$
    $f$;
  ELSE
    EXECUTE $f$
      CREATE OR REPLACE FUNCTION readable_jsonb(content text) RETURNS jsonb
      LANGUAGE plpgsql STABLE
      AS $b$
      BEGIN
        RETURN content::jsonb;
      EXCEPTION WHEN OTHERS THEN
        RETURN NULL;
      END
      $b$
    $f$;
  END IF;
END
$do$;

-- The events reports read: every event except one whose content
-- Postgres cannot read. An event saved with no content at all is kept,
-- as before.
CREATE OR REPLACE VIEW readable_events AS
SELECT event_id, execution_id, event_type, sequence, timestamp,
       duration_ms, payload, created_at, after_digest, sent_sha256
  FROM events
 WHERE payload IS NULL OR readable_jsonb(payload) IS NOT NULL;

-- The one view of every tool call (065), over the events reports can
-- read, so an unreadable call is skipped and never shown as a tool
-- with no name.
CREATE OR REPLACE VIEW tool_events AS
SELECT execution_id, event_type, sequence, timestamp, payload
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
       )::text AS payload
  FROM readable_events
 WHERE event_type = 'mcp_call';
