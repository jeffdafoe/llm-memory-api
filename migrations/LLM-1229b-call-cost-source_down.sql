-- Reverts LLM-1229b's migration.
BEGIN;

SET LOCAL lock_timeout = '5s';

ALTER TABLE virtual_agent_calls DROP COLUMN IF EXISTS cost_source;

COMMIT;
