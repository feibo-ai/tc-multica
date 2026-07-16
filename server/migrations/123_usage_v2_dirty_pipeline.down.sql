DROP TRIGGER IF EXISTS trg_usage_v2_generation_revoke_contributions ON usage_generation;
DROP FUNCTION IF EXISTS usage_v2_generation_revoke_contributions();
DROP TRIGGER IF EXISTS trg_usage_v2_claim_refresh_after_change ON usage_event_claim;
DROP FUNCTION IF EXISTS usage_v2_claim_refresh_after_change();
DROP TRIGGER IF EXISTS trg_usage_v2_resolution_refresh_after_change ON usage_event_resolution;
DROP FUNCTION IF EXISTS usage_v2_resolution_refresh_after_change();
DROP TRIGGER IF EXISTS trg_usage_v2_event_refresh_after_write ON usage_event;
DROP FUNCTION IF EXISTS usage_v2_event_refresh_after_write();
DROP TRIGGER IF EXISTS trg_usage_v2_event_before_delete ON usage_event;
DROP FUNCTION IF EXISTS usage_v2_event_before_delete();

DROP FUNCTION IF EXISTS prune_usage_v2_data(INTERVAL, INTERVAL);
DROP FUNCTION IF EXISTS rollup_usage_v2_dirty();
DROP FUNCTION IF EXISTS refresh_usage_legacy_compat_coverage(UUID, TIMESTAMPTZ, TIMESTAMPTZ);
DROP FUNCTION IF EXISTS rollup_usage_v2_dirty_window(TIMESTAMPTZ, INTEGER);
DROP FUNCTION IF EXISTS usage_v2_refresh_event_contribution(UUID, TEXT);
DROP FUNCTION IF EXISTS usage_v2_enqueue_current_contribution(UUID, TEXT);
DROP FUNCTION IF EXISTS usage_v2_utc_hour(TIMESTAMPTZ);
