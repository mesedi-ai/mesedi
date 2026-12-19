-- 072: nothing to do on SQLite, which reads every saved event's content.
--
-- On Postgres this migration adds the function every report reads event
-- content through, so content Postgres cannot read as JSON is skipped
-- instead of failing the report. The file exists so both databases keep
-- the same migration numbers.
SELECT 1;
