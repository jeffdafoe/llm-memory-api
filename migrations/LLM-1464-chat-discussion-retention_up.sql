-- Retention for direct chat and closed discussions (LLM-1464). Neither was
-- ever deleted, except with an account. The nightly cleanup job reads three
-- new keys:
--  - chat_retention_days / chat_unread_retention_days: direct chat between
--    agents, counted from when it was sent. Salem chat keeps its own key,
--    sim_chat_retention_days.
--  - discussion_retention_days: concluded, cancelled and timed out
--    discussions, counted from when they closed, with everything in them.
--
-- An existing database gets all three at 0, off: the first run deletes months
-- of rows at once, for good, so the operator looks at what it would delete
-- and then turns each one on in the dashboard. seed.sql starts a new install,
-- which has nothing to lose, at 90, 180 and 90 days, the values meant for
-- both. ON CONFLICT keeps this a no-op there.
BEGIN;

INSERT INTO config (key, value, description) VALUES
    ('chat_retention_days', '0', 'Days the cleanup job keeps read direct chat (between agents, outside discussions, not salem chat), counted from when it was sent, before hard-deleting it (LLM-1464). A message to several agents is read when each of them has acked or deleted it. 0 = off.'),
    ('chat_unread_retention_days', '0', 'Days the cleanup job keeps unread direct chat (between agents, outside discussions, not salem chat), counted from when it was sent, before hard-deleting it (LLM-1464). 0 = off.'),
    ('discussion_retention_days', '0', 'Days the cleanup job keeps a concluded, cancelled or timed out discussion after it closed, before hard-deleting it with its messages, participants and votes (LLM-1464). A waiting or active discussion is never deleted. 0 = off.')
ON CONFLICT (key) DO NOTHING;

COMMIT;
