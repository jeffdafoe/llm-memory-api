-- Reverts LLM-1161's migration.
BEGIN;

DELETE FROM config WHERE key = 'name_checks_per_account_per_day';

COMMIT;
