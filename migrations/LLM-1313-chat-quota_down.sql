-- Reverts LLM-1313. With the keys gone, chat sends fall back to the default
-- quota, so revert the code first to remove the quota.
BEGIN;

DELETE FROM config WHERE key IN (
    'chat_daily_send_limit',
    'chat_daily_send_bytes'
);

DROP INDEX IF EXISTS idx_cmt_from_actor_sent;

COMMIT;
