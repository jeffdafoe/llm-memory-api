-- One account's share of the model call slots (LLM-1436). Every model call of
-- the server takes one of 32 slots, and one account's agents could hold them
-- all, so everyone else's calls waited.
BEGIN;

INSERT INTO config (key, value, description) VALUES
    ('virtual_agent_owner_max_in_flight', '8', 'Max provider calls the virtual agents of one account may run at once, together (LLM-1436). Also the most that one agent''s own max_in_flight may be. Agents created by the system actor or by a superadmin have no such limit.')
ON CONFLICT (key) DO NOTHING;

COMMIT;
