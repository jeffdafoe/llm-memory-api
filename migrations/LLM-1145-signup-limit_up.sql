-- Daily signup limit per client address (LLM-1145). The code falls back to 5
-- when the key is missing, so this only makes the value visible and tunable.
-- ON CONFLICT keeps this a no-op on a fresh install, where seed.sql already
-- inserted the key.
BEGIN;

INSERT INTO config (key, value, description) VALUES
    ('signups_per_address_per_day', '5', 'Accounts one client address can create in 24 hours through signup, and, counted apart, access requests it can send. An IPv6 /64 counts as one address. Failed signups do not count, but six times this many of them also stop the address. A whole number from 1 to 100000; anything else uses 5.')
ON CONFLICT (key) DO NOTHING;

COMMIT;
