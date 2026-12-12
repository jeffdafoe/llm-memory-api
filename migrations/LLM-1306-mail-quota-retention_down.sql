-- Reverts LLM-1306. With the keys gone the mail purge fails its config read
-- and logs an error each run, and sends fall back to the default quota, so
-- revert the code first.
BEGIN;

DELETE FROM config WHERE key IN (
    'mail_daily_send_limit',
    'mail_daily_send_bytes',
    'mail_retention_days',
    'mail_unread_retention_days'
);

DROP INDEX IF EXISTS idx_mail_from_actor_sent;
DROP INDEX IF EXISTS idx_mail_sent_at;
DROP INDEX IF EXISTS idx_mail_in_reply_to;

ALTER TABLE mail DROP CONSTRAINT mail_in_reply_to_fkey;
ALTER TABLE mail ADD CONSTRAINT mail_in_reply_to_fkey
    FOREIGN KEY (in_reply_to) REFERENCES mail(id);

COMMIT;
