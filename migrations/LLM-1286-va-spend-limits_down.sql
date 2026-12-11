-- Reverts LLM-1286's config keys.
BEGIN;

DELETE FROM config WHERE key IN (
    'virtual_agent_max_in_flight',
    'dream_daily_budget',
    'dream_max_log_chars',
    'dream_max_people_per_chunk',
    'note_enrichment_daily_quota'
);

COMMIT;
