-- LLM-1271: a moved-down OpenRouter host is now only a line in the server log,
-- never a mail, so the switch for the mail has nothing left to switch.
BEGIN;

DELETE FROM config WHERE key = 'provider_rank_alert_mail';

COMMIT;
