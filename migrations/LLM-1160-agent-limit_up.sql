-- Limit on the agents a normal account creates (LLM-1160). The code falls
-- back to 10 when the key is missing, so this only makes the value visible
-- and tunable. ON CONFLICT keeps this a no-op on a fresh install, where
-- seed.sql already inserted the key.
BEGIN;

INSERT INTO config (key, value, description) VALUES
    ('agents_per_account', '10', 'Agents a normal account can create in the dashboard. Each agent has its own storage limit, so this also bounds the storage of an account. Superadmins have no limit. Agents above a lowered limit stay. A whole number from 1 to 100000; anything else uses 10.')
ON CONFLICT (key) DO NOTHING;

COMMIT;
