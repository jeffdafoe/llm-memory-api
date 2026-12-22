-- Reverts LLM-1464. With the keys gone the two purges fail their config read
-- and log an error each run, so revert the code first. Rows a purge deleted
-- do not come back.
BEGIN;

DELETE FROM config WHERE key IN (
    'chat_retention_days',
    'chat_unread_retention_days',
    'discussion_retention_days'
);

COMMIT;
