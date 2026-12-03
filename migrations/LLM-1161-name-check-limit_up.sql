-- Daily limit on the agent names an account has reviewed (LLM-1161). The code
-- falls back to 30 when the key is missing, so this only makes the value
-- visible and tunable. ON CONFLICT keeps this a no-op on a fresh install, where
-- seed.sql already inserted the key.
BEGIN;

INSERT INTO config (key, value, description) VALUES
    ('name_checks_per_account_per_day', '30', 'Names of new agents a normal account can have reviewed in 24 hours in the dashboard. Each review is a model call, also when it refuses the name. Superadmins have no limit. A whole number from 1 to 100000; anything else uses 30.')
ON CONFLICT (key) DO NOTHING;

COMMIT;
