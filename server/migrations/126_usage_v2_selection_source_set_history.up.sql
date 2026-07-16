-- Read historical compatibility and v2 rows against the immutable source-set hash
-- stored on each append-only selection interval, not the scope's current hash.

CREATE OR REPLACE VIEW usage_selected_hourly AS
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
   AND cov.source_set_hash = sel.source_set_hash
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
        AND accounting_generation.source_set_hash = sel.source_set_hash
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
CREATE OR REPLACE VIEW usage_selected_hourly_health AS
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
                    OR selected_generation.source_set_hash IS DISTINCT FROM sel.source_set_hash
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
        WHEN cov.source_set_hash IS DISTINCT FROM sel.source_set_hash THEN 'partial'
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
