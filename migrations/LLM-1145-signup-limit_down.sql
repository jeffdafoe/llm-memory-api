-- Reverts LLM-1145's migration.
BEGIN;

DELETE FROM config WHERE key = 'signups_per_address_per_day';

COMMIT;
