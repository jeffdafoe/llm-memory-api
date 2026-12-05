-- Where each call's cost came from (LLM-1229): 'billed' when the provider
-- reported it (OpenRouter's usage.cost), 'catalog-estimate' when memory-api
-- priced the tokens from the catalog. The OpenRouter host ranker reads back
-- only billed rows after a restart. NULL for other providers and older rows.
-- The ALTER takes an ACCESS EXCLUSIVE lock; if it cannot get it within the
-- lock_timeout the migration fails whole, and the next deploy applies it
-- again.
BEGIN;

SET LOCAL lock_timeout = '5s';

ALTER TABLE virtual_agent_calls ADD COLUMN IF NOT EXISTS cost_source text;

COMMENT ON COLUMN virtual_agent_calls.cost_source IS 'Where cost came from: billed (reported by the provider) or catalog-estimate. Set for OpenRouter calls only; NULL for other providers and pre-LLM-1229 rows.';

COMMIT;
