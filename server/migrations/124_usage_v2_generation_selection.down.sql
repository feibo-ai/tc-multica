DROP VIEW IF EXISTS usage_selected_hourly_health;
DROP VIEW IF EXISTS usage_selected_hourly;

DROP FUNCTION IF EXISTS append_usage_accounting_selection(UUID, TIMESTAMPTZ, TEXT, UUID, TEXT, UUID);
DROP FUNCTION IF EXISTS initialize_usage_accounting_selection(UUID, TEXT);
DROP TRIGGER IF EXISTS trg_usage_v2_selection_history_guard ON usage_accounting_selection;
DROP FUNCTION IF EXISTS usage_v2_guard_selection_history();

DROP TABLE IF EXISTS usage_accounting_selection;

-- Do not DROP EXTENSION btree_gist here: it may predate this feature or be
-- used by another schema. Removing our table releases every object we own.
