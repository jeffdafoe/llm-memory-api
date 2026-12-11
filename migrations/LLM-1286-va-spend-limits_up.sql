-- Spend limits for virtual-agent, dream and enrichment calls (LLM-1286).
--  - virtual_agent_max_in_flight: provider calls one agent may run at once.
--    The cost limit sums usage recorded after each call, so calls running
--    together all see the same total; the cap bounds that overshoot. An
--    agent's configuration JSON may override it with max_in_flight.
--  - dream_daily_budget: one daily dollar budget for every dream-job call
--    (dream, soul, people, learnings contexts, all agents). Empty = none.
--  - dream_max_log_chars / dream_max_people_per_chunk: per-day caps on the
--    log sent to the dream writers and on the people-writer calls.
--  - note_enrichment_daily_quota: enrichment calls per namespace per day.
BEGIN;

INSERT INTO config (key, value, description) VALUES
    ('virtual_agent_max_in_flight', '4', 'Max provider calls one virtual agent may run at once (LLM-1286). An agent''s configuration JSON may override it with max_in_flight.'),
    ('dream_daily_budget', '5.00', 'Daily (UTC) dollar budget shared by every dream-job call: the dream, soul, people and learnings writers across all agents, and /sim/soul (LLM-1286). Calls stop once today''s spend reaches it. Empty for no budget.'),
    ('dream_max_log_chars', '200000', 'Max characters of one day''s filtered log sent to the dream writers; the rest is cut at a line break (LLM-1286). 0 for no cap.'),
    ('dream_max_people_per_chunk', '20', 'Max people-writer calls per agent-day; the people with the most ledger lines and speech are kept (LLM-1286). 0 for no cap.'),
    ('note_enrichment_daily_quota', '200', 'Max note enrichment calls per namespace per UTC day (LLM-1286). 0 for no quota.')
ON CONFLICT (key) DO NOTHING;

COMMIT;
