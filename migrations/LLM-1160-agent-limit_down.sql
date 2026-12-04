-- Reverts LLM-1160's migration.
BEGIN;

DELETE FROM config WHERE key = 'agents_per_account';

COMMIT;
