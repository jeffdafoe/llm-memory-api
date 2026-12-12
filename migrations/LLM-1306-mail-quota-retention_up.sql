-- Mail quota and retention (LLM-1306). Before this, one agent could store
-- unlimited mail (up to about 4 MiB a send, any number of sends) and mail was
-- never deleted.
--  - mail_daily_send_limit / mail_daily_send_bytes: what one agent may send
--    through REST /v1/mail/send and MCP mail_send in any 24 hours. The bytes
--    are subject + body + image attachments. Mail the system and the virtual
--    agents send is not counted: it only answers other mail.
--  - mail_retention_days / mail_unread_retention_days: the cleanup job
--    deletes read and unsent mail, and unread mail, this many days after it
--    was sent. Attachments go with their mail (ON DELETE CASCADE).
-- The numbers come from prod traffic up to 2026-12-11: the busiest sender
-- sent 104 mails and 16 MB in one 24 hours.
-- ON CONFLICT keeps the inserts a no-op on a fresh install, where seed.sql
-- already inserted the keys.
BEGIN;

INSERT INTO config (key, value, description) VALUES
    ('mail_daily_send_limit', '300', 'Max mails one agent may send in any 24 hours through mail send (REST and MCP); more is refused with 429 (LLM-1306). Mail from the system and virtual agents'' replies are not counted. 0 = no limit; anything not a whole number uses 300.'),
    ('mail_daily_send_bytes', '50331648', 'Max bytes (subject + body + image attachments) one agent may send in any 24 hours through mail send (REST and MCP); more is refused with 429 (LLM-1306). An edit may not grow a mail past it, nor grow one sent over 24 hours ago. 0 = no limit; anything not a whole number uses 50331648 (48 MiB).'),
    ('mail_retention_days', '90', 'Days the cleanup job keeps read (acked) and unsent mail, counted from when it was sent, before hard-deleting it with its attachments (LLM-1306). 0 = off.'),
    ('mail_unread_retention_days', '180', 'Days the cleanup job keeps unread mail, counted from when it was sent, before hard-deleting it with its attachments (LLM-1306). 0 = off.')
ON CONFLICT (key) DO NOTHING;

-- A purged mail may have replies that are kept: the reply loses its link
-- instead of blocking the delete.
ALTER TABLE mail DROP CONSTRAINT mail_in_reply_to_fkey;
ALTER TABLE mail ADD CONSTRAINT mail_in_reply_to_fkey
    FOREIGN KEY (in_reply_to) REFERENCES mail(id) ON DELETE SET NULL;

-- The quota sums one sender's mail of the last 24 hours on every send.
CREATE INDEX IF NOT EXISTS idx_mail_from_actor_sent ON mail (from_actor_id, sent_at);
-- The purge picks old mail by sent_at, and each deleted mail looks up its
-- replies to set their in_reply_to NULL; without these both scan the table.
CREATE INDEX IF NOT EXISTS idx_mail_sent_at ON mail (sent_at);
CREATE INDEX IF NOT EXISTS idx_mail_in_reply_to ON mail (in_reply_to) WHERE in_reply_to IS NOT NULL;

COMMIT;
