-- Chat send quota (LLM-1313). Before this, any signed-in agent could send
-- chat without limit, and agent chat is never purged: at the nginx request
-- limit, full-size messages could add on the order of 100 GB a day.
--  - chat_daily_send_limit / chat_daily_send_bytes: what one agent may send
--    through REST /v1/chat/send and MCP chat_send in any 24 hours. The count
--    is message rows (a tool_call_results send writes one row per result);
--    the bytes are message + tool_calls + tool_call_id. Not checked:
--    salem-engine outside discussions (PurgeSimChat purges that chat), the
--    virtual agents' replies and the system's notices. Their rows still
--    count toward a later client send by the same agent.
-- The numbers come from prod chat up to 2026-12-13: the busiest client
-- sender wrote 61 messages and 873 KB in one 24 hours.
-- ON CONFLICT keeps the inserts a no-op on a fresh install, where seed.sql
-- already inserted the keys.
BEGIN;

INSERT INTO config (key, value, description) VALUES
    ('chat_daily_send_limit', '500', 'Max chat messages one agent may send in any 24 hours through chat send (REST and MCP); more is refused with 429 (LLM-1313). A tool_call_results send counts one message per result. Not checked: salem-engine outside discussions (its chat is purged after sim_chat_retention_days), virtual agents'' replies and system notices; their rows still count toward a later client send by the same agent. 0 = no limit; anything not a whole number uses 500.'),
    ('chat_daily_send_bytes', '16777216', 'Max bytes (message + tool_calls + tool_call_id) one agent may send in chat in any 24 hours through chat send (REST and MCP); more is refused with 429 (LLM-1313). Not checked: salem-engine outside discussions (its chat is purged after sim_chat_retention_days), virtual agents'' replies and system notices; their rows still count toward a later client send by the same agent. 0 = no limit; anything not a whole number uses 16777216 (16 MiB).')
ON CONFLICT (key) DO NOTHING;

-- The quota sums one sender's chat of the last 24 hours on every client
-- send. idx_cmt_from_actor (from_actor_id alone) would read every row the
-- sender ever wrote.
CREATE INDEX IF NOT EXISTS idx_cmt_from_actor_sent ON chat_message_texts (from_actor_id, sent_at);

COMMIT;
