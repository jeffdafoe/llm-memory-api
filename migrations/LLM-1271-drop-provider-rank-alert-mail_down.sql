-- Reverts LLM-1271's migration: puts back the row LLM-1229 added.
BEGIN;

INSERT INTO config (key, value, description) VALUES
    ('provider_rank_alert_mail', 'true', 'OpenRouter host ranking (LLM-1229): when an agent''s head host is moved down for failing, mail every superadmin (''*:*'' holder) from system. At most one mail a day per model and host. true or false.')
ON CONFLICT (key) DO NOTHING;

COMMIT;
