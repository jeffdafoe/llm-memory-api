-- Reverts LLM-1436's config key.
BEGIN;

DELETE FROM config WHERE key = 'virtual_agent_owner_max_in_flight';

COMMIT;
