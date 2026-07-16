-- Append-only accounting selection for v1 -> v2 cutover and rollback.
--
-- The inner legacy_selected rule uses one immutable handover hour U:
--   hour < U  => real v1 task/ambient rollups
--   hour >= U => server-derived legacy_compat (only when coverage is complete)
-- The outer UTC half-open intervals select legacy_selected, a concrete v2
-- generation, or legacy_compat rollback. A GiST exclusion constraint makes it
-- impossible for one scope/hour to select two outer generations.

CREATE EXTENSION IF NOT EXISTS btree_gist;

CREATE TABLE usage_accounting_selection (
    id                  UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    scope_id            UUID        NOT NULL,
    selection_window    TSTZRANGE   NOT NULL,
    selection_mode      TEXT        NOT NULL
                                    CHECK (selection_mode IN ('legacy_selected', 'v2', 'legacy_compat')),
    accounting_generation_id UUID,
    reason              TEXT        NOT NULL DEFAULT '',
    created_by          UUID,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT fk_usage_accounting_selection_scope
        FOREIGN KEY (scope_id) REFERENCES usage_accounting_scope(id) ON DELETE CASCADE,
    CONSTRAINT fk_usage_accounting_selection_generation
        FOREIGN KEY (accounting_generation_id) REFERENCES usage_accounting_generation(id) ON DELETE RESTRICT,
    CONSTRAINT ck_usage_accounting_selection_mode_generation
        CHECK (
            (selection_mode = 'v2' AND accounting_generation_id IS NOT NULL)
            OR
            (selection_mode IN ('legacy_selected', 'legacy_compat') AND accounting_generation_id IS NULL)
        ),
    CONSTRAINT ck_usage_accounting_selection_nonempty
        CHECK (NOT isempty(selection_window)),
    CONSTRAINT ck_usage_accounting_selection_bounds
        CHECK (
            lower_inc(selection_window)
            AND NOT upper_inc(selection_window)
            AND NOT lower_inf(selection_window)
            AND lower(selection_window) >= TIMESTAMPTZ '1970-01-01 00:00:00+00'
        ),
    CONSTRAINT ck_usage_accounting_selection_utc_hours
        CHECK (
            usage_v2_utc_hour(lower(selection_window)) = lower(selection_window)
            AND (
                upper_inf(selection_window)
                OR usage_v2_utc_hour(upper(selection_window)) = upper(selection_window)
            )
        ),
    CONSTRAINT usage_accounting_selection_no_overlap
        EXCLUDE USING gist (
            scope_id WITH =,
            selection_window WITH &&
        )
);

CREATE INDEX idx_usage_accounting_selection_scope_lower
    ON usage_accounting_selection (scope_id, lower(selection_window));

-- Historical intervals cannot be deleted or rewritten. The only permitted
-- UPDATE closes the current open tail once, preserving its lower bound, mode,
-- generation and audit metadata. append_usage_accounting_selection performs
-- that close and inserts the next future tail in one transaction.
CREATE OR REPLACE FUNCTION usage_v2_guard_selection_history()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    v_next_utc_hour TIMESTAMPTZ :=
        (date_trunc('hour', now() AT TIME ZONE 'UTC') + INTERVAL '1 hour') AT TIME ZONE 'UTC';
BEGIN
    IF TG_OP = 'DELETE' THEN
        -- Preserve append-only history for direct deletes, but do not block
        -- the declared ON DELETE CASCADE when its owning scope is removed.
        -- PostgreSQL has already made the parent row invisible to this
        -- statement by the time the FK cascade reaches this trigger.
        IF NOT EXISTS (
            SELECT 1 FROM usage_accounting_scope WHERE id = OLD.scope_id
        ) THEN
            RETURN OLD;
        END IF;
        RAISE EXCEPTION 'usage accounting selection history is append-only';
    END IF;

    IF COALESCE(current_setting('multica.usage_v2_selection_write', true), '') <> 'on' THEN
        RAISE EXCEPTION 'usage accounting selection writes must use initialize/append functions';
    END IF;

    IF TG_OP = 'INSERT' THEN
        RETURN NEW;
    END IF;

    IF NEW.id IS DISTINCT FROM OLD.id
       OR NEW.scope_id IS DISTINCT FROM OLD.scope_id
       OR lower(NEW.selection_window) IS DISTINCT FROM lower(OLD.selection_window)
       OR NEW.selection_mode IS DISTINCT FROM OLD.selection_mode
       OR NEW.accounting_generation_id IS DISTINCT FROM OLD.accounting_generation_id
       OR NEW.reason IS DISTINCT FROM OLD.reason
       OR NEW.created_by IS DISTINCT FROM OLD.created_by
       OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'closed usage accounting selection history is immutable';
    END IF;

    IF NOT upper_inf(OLD.selection_window)
       OR upper_inf(NEW.selection_window)
       OR upper(NEW.selection_window) < v_next_utc_hour THEN
        RAISE EXCEPTION 'only the future open usage selection tail may be closed';
    END IF;

    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_usage_v2_selection_history_guard
BEFORE INSERT OR UPDATE OR DELETE ON usage_accounting_selection
FOR EACH ROW EXECUTE FUNCTION usage_v2_guard_selection_history();

CREATE OR REPLACE FUNCTION initialize_usage_accounting_selection(
    p_scope_id UUID,
    p_reason TEXT DEFAULT 'v2 handshake'
)
RETURNS usage_accounting_selection
LANGUAGE plpgsql
AS $$
DECLARE
    v_scope usage_accounting_scope;
    v_row usage_accounting_selection;
BEGIN
    SELECT * INTO v_scope
      FROM usage_accounting_scope
     WHERE id = p_scope_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'usage accounting scope not found';
    END IF;

    SELECT * INTO v_row
      FROM usage_accounting_selection
     WHERE scope_id = p_scope_id
       AND upper_inf(selection_window)
     FOR UPDATE;
    IF FOUND THEN
        RETURN v_row;
    END IF;

    IF EXISTS (SELECT 1 FROM usage_accounting_selection WHERE scope_id = p_scope_id) THEN
        RAISE EXCEPTION 'usage accounting scope has history but no open selection tail';
    END IF;

    PERFORM set_config('multica.usage_v2_selection_write', 'on', true);
    INSERT INTO usage_accounting_selection (
        scope_id, selection_window, selection_mode, reason
    ) VALUES (
        p_scope_id,
        tstzrange(
            TIMESTAMPTZ '1970-01-01 00:00:00+00',
            NULL,
            '[)'
        ),
        'legacy_selected',
        p_reason
    )
    RETURNING * INTO v_row;
    PERFORM set_config('multica.usage_v2_selection_write', 'off', true);

    RETURN v_row;
END;
$$;

CREATE OR REPLACE FUNCTION append_usage_accounting_selection(
    p_scope_id UUID,
    p_effective_from TIMESTAMPTZ,
    p_selection_mode TEXT,
    p_accounting_generation_id UUID,
    p_reason TEXT,
    p_created_by UUID DEFAULT NULL
)
RETURNS usage_accounting_selection
LANGUAGE plpgsql
AS $$
DECLARE
    v_scope usage_accounting_scope;
    v_open usage_accounting_selection;
    v_new usage_accounting_selection;
    v_next_utc_hour TIMESTAMPTZ :=
        (date_trunc('hour', now() AT TIME ZONE 'UTC') + INTERVAL '1 hour') AT TIME ZONE 'UTC';
BEGIN
    IF p_selection_mode NOT IN ('legacy_selected', 'v2', 'legacy_compat') THEN
        RAISE EXCEPTION 'invalid usage selection mode';
    END IF;
    IF (p_selection_mode = 'v2') <> (p_accounting_generation_id IS NOT NULL) THEN
        RAISE EXCEPTION 'v2 selection requires exactly one scope accounting generation';
    END IF;
    IF btrim(COALESCE(p_reason, '')) = '' THEN
        RAISE EXCEPTION 'usage selection reason is required';
    END IF;
    IF usage_v2_utc_hour(p_effective_from) <> p_effective_from
       OR p_effective_from < v_next_utc_hour THEN
        RAISE EXCEPTION 'usage selection must start on a future UTC hour';
    END IF;

    SELECT * INTO v_scope
      FROM usage_accounting_scope
     WHERE id = p_scope_id
     FOR UPDATE;
    IF NOT FOUND OR v_scope.handover_at IS NULL THEN
        RAISE EXCEPTION 'usage scope has no immutable handover';
    END IF;
    IF p_effective_from < v_scope.handover_at THEN
        RAISE EXCEPTION 'usage selection cannot precede handover';
    END IF;

    IF p_selection_mode = 'v2' AND NOT EXISTS (
        SELECT 1
          FROM usage_accounting_generation ag
          JOIN usage_accounting_scope ag_scope ON ag_scope.id = ag.scope_id
         WHERE ag.id = p_accounting_generation_id
           AND ag.scope_id = p_scope_id
           AND ag.status = 'active'
           AND ag_scope.source_set_hash IS NOT NULL
           AND ag.source_set_hash = ag_scope.source_set_hash
           AND EXISTS (
                SELECT 1 FROM usage_source_instance active_source
                 WHERE active_source.scope_id = p_scope_id
                   AND active_source.status = 'active'
           )
           AND NOT EXISTS (
                SELECT 1
                  FROM usage_source_instance active_source
                  LEFT JOIN usage_accounting_generation_member member
                    ON member.accounting_generation_id = ag.id
                   AND member.source_instance_id = active_source.id
                  LEFT JOIN usage_generation source_generation
                    ON source_generation.id = member.source_generation_id
                   AND source_generation.source_instance_id = active_source.id
                 WHERE active_source.scope_id = p_scope_id
                   AND active_source.status = 'active'
                   AND (
                        member.source_generation_id IS NULL
                        OR source_generation.status IS DISTINCT FROM 'active'
                   )
           )
           AND NOT EXISTS (
                SELECT 1
                  FROM usage_accounting_generation_member member
                  JOIN usage_source_instance member_source
                    ON member_source.id = member.source_instance_id
                  JOIN usage_generation source_generation
                    ON source_generation.id = member.source_generation_id
                   AND source_generation.source_instance_id = member.source_instance_id
                 WHERE member.accounting_generation_id = ag.id
                   AND (
                        member_source.status <> 'active'
                        OR source_generation.status <> 'active'
                   )
           )
    ) THEN
        RAISE EXCEPTION 'accounting generation is incomplete, stale, or does not belong to scope';
    END IF;

    PERFORM initialize_usage_accounting_selection(p_scope_id);

    SELECT * INTO v_open
      FROM usage_accounting_selection
     WHERE scope_id = p_scope_id
       AND upper_inf(selection_window)
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'usage accounting scope has no open selection tail';
    END IF;
    IF p_effective_from <= lower(v_open.selection_window) THEN
        RAISE EXCEPTION 'usage selection boundary must advance';
    END IF;
    IF v_open.selection_mode = p_selection_mode
       AND v_open.accounting_generation_id IS NOT DISTINCT FROM p_accounting_generation_id THEN
        RAISE EXCEPTION 'usage selection cannot append a no-op interval';
    END IF;

    PERFORM set_config('multica.usage_v2_selection_write', 'on', true);
    UPDATE usage_accounting_selection
       SET selection_window = tstzrange(
            lower(v_open.selection_window), p_effective_from, '[)'
       )
     WHERE id = v_open.id;

    INSERT INTO usage_accounting_selection (
        scope_id, selection_window, selection_mode,
        accounting_generation_id, reason, created_by
    ) VALUES (
        p_scope_id,
        tstzrange(p_effective_from, NULL, '[)'),
        p_selection_mode,
        p_accounting_generation_id,
        p_reason,
        p_created_by
    )
    RETURNING * INTO v_new;
    PERFORM set_config('multica.usage_v2_selection_write', 'off', true);

    RETURN v_new;
END;
$$;

-- Unified selected-hourly read surface. Existing handlers do not switch to
-- this view in this migration; it is safe to deploy in shadow first.
CREATE VIEW usage_selected_hourly AS
-- Real v1 task usage: selected for unconfigured scopes, or for legacy_selected
-- before the immutable handover U.
SELECT
    h.bucket_hour,
    h.workspace_id,
    h.runtime_id,
    s.id AS scope_id,
    NULL::UUID AS source_instance_id,
    NULL::UUID AS generation_id,
    COALESCE(s.provider, rt.provider, h.provider) AS provider,
    'task'::TEXT AS source_kind,
    rt.owner_id AS owner_id,
    h.agent_id,
    h.project_id,
    h.model,
    'legacy_v1'::TEXT AS accounting_generation,
    'legacy_unverified'::TEXT AS confidence,
    'legacy_unverified'::TEXT AS coverage,
    h.input_tokens AS input_uncached_tokens,
    h.cache_read_tokens,
    h.cache_write_tokens,
    h.output_tokens,
    0::BIGINT AS reasoning_tokens,
    h.event_count,
    h.task_count
  FROM task_usage_hourly h
  LEFT JOIN agent_runtime rt ON rt.id = h.runtime_id
  LEFT JOIN usage_accounting_scope s
    ON s.workspace_id = h.workspace_id
   AND s.runtime_id = h.runtime_id
  LEFT JOIN usage_accounting_selection sel
    ON sel.scope_id = s.id
   AND sel.selection_window @> h.bucket_hour
 WHERE s.id IS NULL
    OR sel.id IS NULL
    OR (
        sel.selection_mode = 'legacy_selected'
        AND (s.handover_at IS NULL OR h.bucket_hour < s.handover_at)
    )

UNION ALL

-- Real v1 ambient usage under the same inner boundary.
SELECT
    h.bucket_hour,
    h.workspace_id,
    h.runtime_id,
    s.id AS scope_id,
    NULL::UUID AS source_instance_id,
    NULL::UUID AS generation_id,
    COALESCE(s.provider, rt.provider, h.provider) AS provider,
    'ambient'::TEXT AS source_kind,
    rt.owner_id AS owner_id,
    NULL::UUID AS agent_id,
    NULL::UUID AS project_id,
    h.model,
    'legacy_v1'::TEXT AS accounting_generation,
    'legacy_unverified'::TEXT AS confidence,
    'legacy_unverified'::TEXT AS coverage,
    h.input_tokens AS input_uncached_tokens,
    h.cache_read_tokens,
    h.cache_write_tokens,
    h.output_tokens,
    0::BIGINT AS reasoning_tokens,
    h.event_count,
    0::BIGINT AS task_count
  FROM ambient_usage_hourly h
  LEFT JOIN agent_runtime rt ON rt.id = h.runtime_id
  LEFT JOIN usage_accounting_scope s
    ON s.workspace_id = h.workspace_id
   AND s.runtime_id = h.runtime_id
  LEFT JOIN usage_accounting_selection sel
    ON sel.scope_id = s.id
   AND sel.selection_window @> h.bucket_hour
 WHERE s.id IS NULL
    OR sel.id IS NULL
    OR (
        sel.selection_mode = 'legacy_selected'
        AND (s.handover_at IS NULL OR h.bucket_hour < s.handover_at)
    )

UNION ALL

-- Server-derived compatibility after U, or during an explicit rollback.
-- Incomplete coverage emits no token row; the health view below exposes the
-- partial state, and this query never falls back to a late v1 row.
SELECT
    h.bucket_hour,
    h.workspace_id,
    h.runtime_id,
    h.scope_id,
    NULL::UUID AS source_instance_id,
    NULL::UUID AS generation_id,
    h.provider,
    h.source_kind,
    h.owner_id_snapshot AS owner_id,
    h.agent_id_snapshot AS agent_id,
    h.project_id_snapshot AS project_id,
    h.model,
    'legacy_compat'::TEXT AS accounting_generation,
    h.accounting_confidence AS confidence,
    cov.coverage_state AS coverage,
    h.input_uncached_tokens,
    h.cache_read_tokens,
    h.cache_write_tokens,
    h.output_tokens,
    h.reasoning_tokens,
    h.event_count,
    h.task_count
  FROM usage_legacy_compat_hourly h
  JOIN usage_accounting_scope s ON s.id = h.scope_id
  JOIN usage_accounting_selection sel
    ON sel.scope_id = h.scope_id
   AND sel.selection_window @> h.bucket_hour
  JOIN usage_legacy_compat_coverage cov
    ON cov.scope_id = h.scope_id
   AND cov.bucket_hour = h.bucket_hour
   AND cov.compat_version = h.compat_version
   AND cov.coverage_state = 'complete'
   AND cov.source_set_hash = s.source_set_hash
 WHERE sel.selection_mode = 'legacy_compat'
    OR (
        sel.selection_mode = 'legacy_selected'
        AND s.handover_at IS NOT NULL
        AND h.bucket_hour >= s.handover_at
    )

UNION ALL

-- Concrete scope-level accounting generation selected by the outer interval.
-- Its member set contains exactly one source generation for every active root,
-- so a multi-root provider cannot silently cut over only one source.
SELECT
    h.bucket_hour,
    h.workspace_id,
    h.runtime_id,
    h.scope_id,
    h.source_instance_id,
    h.generation_id,
    h.provider,
    h.source_kind,
    h.owner_id_snapshot AS owner_id,
    h.agent_id_snapshot AS agent_id,
    h.project_id_snapshot AS project_id,
    h.model,
    sel.accounting_generation_id::TEXT AS accounting_generation,
    h.accounting_confidence AS confidence,
    COALESCE(c.health_state, 'unconfigured') AS coverage,
    h.input_uncached_tokens,
    h.cache_read_tokens,
    h.cache_write_tokens,
    h.output_tokens,
    h.reasoning_tokens,
    h.event_count,
    h.task_count
  FROM usage_v2_hourly h
  JOIN usage_accounting_selection sel
    ON sel.scope_id = h.scope_id
   AND sel.selection_window @> h.bucket_hour
   AND sel.selection_mode = 'v2'
  JOIN usage_accounting_generation accounting_generation
    ON accounting_generation.id = sel.accounting_generation_id
   AND accounting_generation.scope_id = h.scope_id
  JOIN usage_accounting_scope current_scope
    ON current_scope.id = h.scope_id
  JOIN usage_accounting_generation_member member
    ON member.accounting_generation_id = sel.accounting_generation_id
   AND member.source_instance_id = h.source_instance_id
   AND member.source_generation_id = h.generation_id
  JOIN usage_generation source_generation
    ON source_generation.id = member.source_generation_id
   AND source_generation.source_instance_id = member.source_instance_id
  JOIN usage_source_instance source_instance
    ON source_instance.id = member.source_instance_id
  LEFT JOIN usage_source_coverage c
    ON c.generation_id = h.generation_id
 WHERE NOT upper_inf(sel.selection_window)
    OR (
        accounting_generation.status = 'active'
        AND accounting_generation.source_set_hash = current_scope.source_set_hash
        AND NOT EXISTS (
            SELECT 1
              FROM usage_source_instance active_source
              LEFT JOIN usage_accounting_generation_member active_member
                ON active_member.accounting_generation_id = accounting_generation.id
               AND active_member.source_instance_id = active_source.id
              LEFT JOIN usage_generation active_generation
                ON active_generation.id = active_member.source_generation_id
               AND active_generation.source_instance_id = active_source.id
             WHERE active_source.scope_id = current_scope.id
               AND active_source.status = 'active'
               AND (
                    active_member.source_generation_id IS NULL
                    OR active_generation.status IS DISTINCT FROM 'active'
               )
        )
        AND NOT EXISTS (
            SELECT 1
              FROM usage_accounting_generation_member selected_member
              JOIN usage_source_instance selected_source
                ON selected_source.id = selected_member.source_instance_id
              JOIN usage_generation selected_generation
                ON selected_generation.id = selected_member.source_generation_id
               AND selected_generation.source_instance_id = selected_member.source_instance_id
             WHERE selected_member.accounting_generation_id = accounting_generation.id
               AND (
                    selected_source.status <> 'active'
                    OR selected_generation.status <> 'active'
               )
        )
    );

-- Coverage/selection diagnostics include zero-usage hours, so clients can
-- distinguish healthy-zero from partial/unconfigured instead of guessing from
-- the absence of token rows.
CREATE VIEW usage_selected_hourly_health AS
SELECT
    cov.scope_id,
    cov.bucket_hour,
    sel.selection_mode,
    sel.accounting_generation_id,
    CASE
        WHEN sel.selection_mode = 'legacy_selected'
         AND (s.handover_at IS NULL OR cov.bucket_hour < s.handover_at)
            THEN 'legacy_unverified'
        WHEN sel.selection_mode = 'v2' THEN
            CASE
                WHEN selected_health.member_count = 0 THEN 'unconfigured'
                -- An open tail is only healthy while it still covers exactly
                -- the scope's current active source set. This mirrors the
                -- fail-closed guard in usage_selected_hourly, so diagnostics
                -- can never say healthy while the token view emits no rows.
                WHEN upper_inf(sel.selection_window)
                 AND (
                    selected_generation.status IS DISTINCT FROM 'active'
                    OR selected_generation.source_set_hash IS DISTINCT FROM s.source_set_hash
                    OR EXISTS (
                        SELECT 1
                          FROM usage_source_instance active_source
                          LEFT JOIN usage_accounting_generation_member active_member
                            ON active_member.accounting_generation_id = sel.accounting_generation_id
                           AND active_member.source_instance_id = active_source.id
                          LEFT JOIN usage_generation active_generation
                            ON active_generation.id = active_member.source_generation_id
                           AND active_generation.source_instance_id = active_source.id
                         WHERE active_source.scope_id = s.id
                           AND active_source.status = 'active'
                           AND (
                                active_member.source_generation_id IS NULL
                                OR active_generation.status IS DISTINCT FROM 'active'
                           )
                    )
                    OR EXISTS (
                        SELECT 1
                          FROM usage_accounting_generation_member selected_member
                          JOIN usage_source_instance selected_source
                            ON selected_source.id = selected_member.source_instance_id
                          JOIN usage_generation member_generation
                            ON member_generation.id = selected_member.source_generation_id
                           AND member_generation.source_instance_id = selected_member.source_instance_id
                         WHERE selected_member.accounting_generation_id = sel.accounting_generation_id
                           AND (
                                selected_source.status <> 'active'
                                OR member_generation.status <> 'active'
                           )
                    )
                 ) THEN 'partial'
                WHEN COALESCE(selected_health.has_error, false) THEN 'error'
                WHEN COALESCE(selected_health.has_stale, false) THEN 'stale'
                WHEN selected_health.coverage_count = selected_health.member_count
                 AND COALESCE(selected_health.all_healthy, false)
                 AND selected_health.coverage_watermark >= cov.bucket_hour + INTERVAL '1 hour'
                    THEN 'healthy'
                ELSE 'partial'
            END
        WHEN cov.source_set_hash IS DISTINCT FROM s.source_set_hash THEN 'partial'
        WHEN cov.coverage_state = 'complete' THEN 'healthy'
        ELSE cov.coverage_state
    END AS coverage_state,
    CASE
        WHEN sel.selection_mode = 'v2' THEN selected_health.coverage_watermark
        ELSE cov.coverage_watermark
    END AS coverage_watermark,
    CASE WHEN sel.selection_mode = 'v2' THEN NULL ELSE cov.compat_version END AS compat_version,
    CASE
        WHEN sel.selection_mode = 'v2' THEN COALESCE(selected_health.updated_at, cov.updated_at)
        ELSE cov.updated_at
    END AS updated_at
  FROM usage_legacy_compat_coverage cov
  JOIN usage_accounting_scope s ON s.id = cov.scope_id
  JOIN usage_accounting_selection sel
    ON sel.scope_id = cov.scope_id
   AND sel.selection_window @> cov.bucket_hour
  LEFT JOIN usage_accounting_generation selected_generation
    ON selected_generation.id = sel.accounting_generation_id
   AND selected_generation.scope_id = cov.scope_id
  LEFT JOIN LATERAL (
        SELECT
            COUNT(member.source_instance_id)::BIGINT AS member_count,
            COUNT(source_coverage.generation_id)::BIGINT AS coverage_count,
            MIN(source_coverage.closed_through) AS coverage_watermark,
            BOOL_OR(source_coverage.health_state = 'error') AS has_error,
            BOOL_OR(source_coverage.health_state = 'stale') AS has_stale,
            BOOL_AND(source_coverage.health_state = 'healthy') AS all_healthy,
            MAX(source_coverage.updated_at) AS updated_at
          FROM usage_accounting_generation_member member
          LEFT JOIN usage_source_coverage source_coverage
            ON source_coverage.generation_id = member.source_generation_id
           AND source_coverage.source_instance_id = member.source_instance_id
         WHERE member.accounting_generation_id = sel.accounting_generation_id
  ) selected_health ON sel.selection_mode = 'v2';

-- The selection index is built on a new empty table, so CONCURRENTLY would
-- provide no availability benefit and would prevent this multi-statement
-- migration from remaining atomic. btree_gist is intentionally not dropped by
-- the down migration because extensions can be shared by unrelated schemas.
