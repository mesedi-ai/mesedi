-- Migration 076: who made each tool pin, and who confirmed it.
--
-- A pin is the approved contract of a tool: while one exists, the
-- first-seen check and the history checks for that half of the contract
-- are skipped, because the pin is taken as the choice of whoever runs
-- the project. A first pin can be made with a write or admin API key,
-- and an agent may hold such a key. So a project, or the operator for
-- the whole server, can require that a pin made with a key be confirmed
-- by a signed-in person before it silences those checks (off unless
-- switched on).
--
-- That needs the pin to carry who made it and whether a person has
-- confirmed it:
--
--   made_by_kind   person (a signed-in person) or api_key; empty for a
--                  pin made before this migration, whose maker was not
--                  recorded. Under the requirement an empty maker
--                  counts as a key.
--   made_by_id     the person, or the id of the key (never the key).
--   confirmed_at   when a signed-in person confirmed the pin; empty
--                  while nobody has.
--   confirmed_by   that person.
--
-- All four describe the pinned hash they were recorded for: replacing a
-- pin with a different hash records the new maker and clears the
-- confirmation. Nothing here changes what a pin does while the
-- requirement is off.

ALTER TABLE tool_contract_pins ADD COLUMN IF NOT EXISTS made_by_kind TEXT NOT NULL DEFAULT '';
ALTER TABLE tool_contract_pins ADD COLUMN IF NOT EXISTS made_by_id TEXT NOT NULL DEFAULT '';
ALTER TABLE tool_contract_pins ADD COLUMN IF NOT EXISTS confirmed_at TEXT NOT NULL DEFAULT '';
ALTER TABLE tool_contract_pins ADD COLUMN IF NOT EXISTS confirmed_by TEXT NOT NULL DEFAULT '';
