-- Reverts the mail edit cap. Revert the code first: it reads and writes
-- edit_count on every edit.
BEGIN;

ALTER TABLE mail DROP COLUMN IF EXISTS edit_count;

COMMIT;
