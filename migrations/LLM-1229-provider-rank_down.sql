-- Reverts LLM-1229's migration.
BEGIN;

DELETE FROM config WHERE key IN (
    'provider_rank_alert_mail',
    'provider_rank_auto',
    'provider_rank_endpoint_refresh_seconds',
    'provider_rank_fail_threshold',
    'provider_rank_fail_window',
    'provider_rank_min_samples',
    'provider_rank_price_gain_percent',
    'provider_rank_price_hold_hours',
    'provider_rank_recovery_max_hours',
    'provider_rank_recovery_minutes',
    'provider_rank_sample_window',
    'provider_rank_trial_calls',
    'provider_rank_trial_retry_hours',
    'provider_rank_trial_warmup_calls'
);

COMMIT;
