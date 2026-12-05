-- OpenRouter host ranking (LLM-1229). The code falls back to these values when
-- a key is missing, so this only makes them visible and tunable on the admin
-- Config page. ON CONFLICT keeps this a no-op on a fresh install, where
-- seed.sql already inserted the keys.
BEGIN;

INSERT INTO config (key, value, description) VALUES
    ('provider_rank_alert_mail', 'true', 'OpenRouter host ranking (LLM-1229): when an agent''s head host is moved down for failing, mail every superadmin (''*:*'' holder) from system. At most one mail a day per model and host. true or false.'),
    ('provider_rank_auto', 'true', 'OpenRouter host ranking (LLM-1229) master switch. When true, an agent whose configuration.provider has "auto_rank": true gets its order reranked per call (failing hosts last, cheapest healthy host first). When false, every agent sends its configured order as written. true or false.'),
    ('provider_rank_endpoint_refresh_seconds', '300', 'OpenRouter host ranking: seconds between reads of OpenRouter''s endpoint list for a model in use. A host it lists as down, or no longer lists, is moved down.'),
    ('provider_rank_fail_threshold', '3', 'OpenRouter host ranking: the head host is moved down when this many of its last provider_rank_fail_window calls were served by another host (it failed and OpenRouter fell back).'),
    ('provider_rank_fail_window', '5', 'OpenRouter host ranking: how many of the head host''s recent calls the failure count looks at.'),
    ('provider_rank_min_samples', '15', 'OpenRouter host ranking: billed calls a host needs before its cost per token is trusted for the head choice.'),
    ('provider_rank_price_gain_percent', '15', 'OpenRouter host ranking: a host must cost at least this much less per token than the head to take the head on price (also the bar for starting a trial).'),
    ('provider_rank_price_hold_hours', '6', 'OpenRouter host ranking: minimum hours between two head changes made for price. Each change costs the new head a cold prompt cache.'),
    ('provider_rank_recovery_max_hours', '24', 'OpenRouter host ranking: the longest wait before a moved-down host may return.'),
    ('provider_rank_recovery_minutes', '15', 'OpenRouter host ranking: minutes a moved-down host waits before it may return (and OpenRouter must list it as up). The wait doubles each time it fails again within a day, up to provider_rank_recovery_max_hours.'),
    ('provider_rank_sample_window', '200', 'OpenRouter host ranking: how many recent billed calls per host the cost per token is measured over (calls older than 7 days are dropped).'),
    ('provider_rank_trial_calls', '20', 'OpenRouter host ranking: calls in a row sent first to an unmeasured host whose catalog price could beat the head, to measure its real cost. 0 = no trials.'),
    ('provider_rank_trial_retry_hours', '24', 'OpenRouter host ranking: hours before the same host may get another trial.'),
    ('provider_rank_trial_warmup_calls', '5', 'OpenRouter host ranking: the first calls of a trial warm the host''s prompt cache and are left out of its cost.')
ON CONFLICT (key) DO NOTHING;

COMMIT;
