-- Reverts LLM-1030's migration.
BEGIN;

DELETE FROM config WHERE key = 'embedding_timeout_seconds';

COMMIT;
