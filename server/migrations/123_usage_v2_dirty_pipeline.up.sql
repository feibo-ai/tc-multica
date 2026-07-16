-- Convergent projection pipeline for canonical usage v2.
--
-- Every event/resolution/claim mutation refreshes one derived contribution and
-- enqueues both its old and new rollup keys. The worker recomputes complete
-- keys from contributions (replacement, never additive deltas), so retries,
-- crashes and overlapping runs converge to the same hourly rows.

CREATE OR REPLACE FUNCTION usage_v2_utc_hour(ts TIMESTAMPTZ)
RETURNS TIMESTAMPTZ
LANGUAGE sql
IMMUTABLE
AS $$
    SELECT (date_trunc('hour', ts AT TIME ZONE 'UTC')) AT TIME ZONE 'UTC';
$$;

CREATE OR REPLACE FUNCTION usage_v2_enqueue_current_contribution(
    p_generation_id UUID,
    p_event_key TEXT
)
RETURNS VOID
LANGUAGE plpgsql
AS $$
BEGIN
    INSERT INTO usage_v2_hourly_dirty (
        bucket_hour, scope_id, workspace_id, runtime_id,
        source_instance_id, generation_id, provider, source_kind,
        owner_id_snapshot, agent_id_snapshot, project_id_snapshot,
        model, accounting_confidence
    )
    SELECT
        c.bucket_hour, c.scope_id, c.workspace_id, c.runtime_id,
        c.source_instance_id, c.generation_id, c.provider, c.source_kind,
        c.owner_id_snapshot, c.agent_id_snapshot, c.project_id_snapshot,
        c.model, c.accounting_confidence
      FROM usage_event_contribution c
      JOIN usage_accounting_scope sc ON sc.id = c.scope_id
     WHERE c.generation_id = p_generation_id
       AND c.event_key = p_event_key
    ON CONFLICT ON CONSTRAINT uq_usage_v2_hourly_dirty DO UPDATE
        SET enqueued_at = GREATEST(usage_v2_hourly_dirty.enqueued_at, EXCLUDED.enqueued_at);
END;
$$;

-- Refreshes the current contribution for one event. Callers do not decide
-- task-vs-ambient locally: the server-owned resolution and active claim do.
CREATE OR REPLACE FUNCTION usage_v2_refresh_event_contribution(
    p_generation_id UUID,
    p_event_key TEXT
)
RETURNS VOID
LANGUAGE plpgsql
AS $$
DECLARE
    v_pruning BOOLEAN := COALESCE(current_setting('multica.usage_v2_pruning', true), '') = 'on';
BEGIN
    IF NOT v_pruning THEN
        PERFORM usage_v2_enqueue_current_contribution(p_generation_id, p_event_key);
    END IF;

    DELETE FROM usage_event_contribution
     WHERE generation_id = p_generation_id
       AND event_key = p_event_key;

    -- Raw-retention pruning intentionally leaves the 400-day hourly
    -- projections intact. During that operation contribution rows are deleted
    -- without being re-created or marking their rollup keys dirty.
    IF v_pruning THEN
        RETURN;
    END IF;

    INSERT INTO usage_event_contribution (
        generation_id, event_key, resolution_seq,
        scope_id, source_instance_id, bucket_hour,
        workspace_id, runtime_id, provider, source_kind,
        owner_id_snapshot, agent_id_snapshot, project_id_snapshot, task_id,
        model, accounting_confidence,
        input_uncached_tokens, cache_read_tokens, cache_write_tokens,
        output_tokens, reasoning_tokens
    )
    SELECT
        e.generation_id,
        e.event_key,
        r.resolution_seq,
        sc.id,
        si.id,
        usage_v2_utc_hour(e.event_at),
        sc.workspace_id,
        sc.runtime_id,
        e.provider,
        r.attribution_kind,
        CASE WHEN r.attribution_kind = 'task' THEN cl.owner_id_snapshot ELSE e.owner_id_snapshot END,
        CASE WHEN r.attribution_kind = 'task' THEN cl.agent_id_snapshot ELSE NULL END,
        CASE WHEN r.attribution_kind = 'task' THEN cl.project_id_snapshot ELSE NULL END,
        CASE WHEN r.attribution_kind = 'task' THEN cl.task_id ELSE NULL END,
        e.model_raw,
        CASE WHEN cl.evidence_kind = 'terminal_snapshot' THEN 'synthetic' ELSE 'exact' END,
        e.input_uncached_tokens,
        e.cache_read_tokens,
        e.cache_write_tokens,
        e.output_tokens,
        e.reasoning_tokens
      FROM usage_event e
      JOIN usage_event_resolution r
        ON r.generation_id = e.generation_id
       AND r.event_key = e.event_key
      JOIN usage_generation g
        ON g.id = e.generation_id
       AND g.status = 'active'
      JOIN usage_source_instance si
        ON si.id = g.source_instance_id
       AND si.status = 'active'
      JOIN usage_accounting_scope sc
        ON sc.id = si.scope_id
      LEFT JOIN usage_event_claim cl
        ON cl.generation_id = e.generation_id
       AND cl.event_key = e.event_key
       AND cl.status = 'active'
     WHERE e.generation_id = p_generation_id
       AND e.event_key = p_event_key
       AND e.source_state = 'countable'
       AND r.effective_state = 'countable'
       AND e.provider = sc.provider
       AND (
            (r.attribution_kind = 'ambient' AND cl.generation_id IS NULL)
            OR
            (
                r.attribution_kind = 'task'
                AND cl.generation_id IS NOT NULL
                AND r.active_claim_task_id = cl.task_id
                AND cl.agent_id_snapshot IS NOT NULL
            )
       );

    PERFORM usage_v2_enqueue_current_contribution(p_generation_id, p_event_key);
END;
$$;

CREATE OR REPLACE FUNCTION usage_v2_event_before_delete()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF COALESCE(current_setting('multica.usage_v2_pruning', true), '') <> 'on' THEN
        PERFORM usage_v2_enqueue_current_contribution(OLD.generation_id, OLD.event_key);
    END IF;
    RETURN OLD;
END;
$$;

CREATE TRIGGER trg_usage_v2_event_before_delete
BEFORE DELETE ON usage_event
FOR EACH ROW EXECUTE FUNCTION usage_v2_event_before_delete();

CREATE OR REPLACE FUNCTION usage_v2_event_refresh_after_write()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    PERFORM usage_v2_refresh_event_contribution(NEW.generation_id, NEW.event_key);
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_usage_v2_event_refresh_after_write
AFTER INSERT OR UPDATE ON usage_event
FOR EACH ROW EXECUTE FUNCTION usage_v2_event_refresh_after_write();

CREATE OR REPLACE FUNCTION usage_v2_resolution_refresh_after_change()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    v_generation_id UUID := CASE WHEN TG_OP = 'DELETE' THEN OLD.generation_id ELSE NEW.generation_id END;
    v_event_key TEXT := CASE WHEN TG_OP = 'DELETE' THEN OLD.event_key ELSE NEW.event_key END;
BEGIN
    PERFORM usage_v2_refresh_event_contribution(v_generation_id, v_event_key);
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_usage_v2_resolution_refresh_after_change
AFTER INSERT OR UPDATE OR DELETE ON usage_event_resolution
FOR EACH ROW EXECUTE FUNCTION usage_v2_resolution_refresh_after_change();

CREATE OR REPLACE FUNCTION usage_v2_claim_refresh_after_change()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    v_generation_id UUID := CASE WHEN TG_OP = 'DELETE' THEN OLD.generation_id ELSE NEW.generation_id END;
    v_event_key TEXT := CASE WHEN TG_OP = 'DELETE' THEN OLD.event_key ELSE NEW.event_key END;
BEGIN
    PERFORM usage_v2_refresh_event_contribution(v_generation_id, v_event_key);
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_usage_v2_claim_refresh_after_change
AFTER INSERT OR UPDATE OR DELETE ON usage_event_claim
FOR EACH ROW EXECUTE FUNCTION usage_v2_claim_refresh_after_change();

-- Revoking a generation removes its live contributions but preserves already
-- published hourly rows until their dirty keys are replacement-recomputed.
CREATE OR REPLACE FUNCTION usage_v2_generation_revoke_contributions()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF OLD.status = 'active' AND NEW.status = 'revoked' THEN
        INSERT INTO usage_v2_hourly_dirty (
            bucket_hour, scope_id, workspace_id, runtime_id,
            source_instance_id, generation_id, provider, source_kind,
            owner_id_snapshot, agent_id_snapshot, project_id_snapshot,
            model, accounting_confidence
        )
        SELECT
            c.bucket_hour, c.scope_id, c.workspace_id, c.runtime_id,
            c.source_instance_id, c.generation_id, c.provider, c.source_kind,
            c.owner_id_snapshot, c.agent_id_snapshot, c.project_id_snapshot,
            c.model, c.accounting_confidence
          FROM usage_event_contribution c
          JOIN usage_accounting_scope sc ON sc.id = c.scope_id
         WHERE c.generation_id = NEW.id
        ON CONFLICT ON CONSTRAINT uq_usage_v2_hourly_dirty DO UPDATE
            SET enqueued_at = GREATEST(usage_v2_hourly_dirty.enqueued_at, EXCLUDED.enqueued_at);

        DELETE FROM usage_event_contribution WHERE generation_id = NEW.id;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_usage_v2_generation_revoke_contributions
AFTER UPDATE OF status ON usage_generation
FOR EACH ROW EXECUTE FUNCTION usage_v2_generation_revoke_contributions();

-- Recompute up to p_limit dirty v2 keys and the corresponding compatibility
-- keys. The selected dirty IDs are locked with SKIP LOCKED so an external
-- scheduler and the in-process worker can overlap safely.
CREATE OR REPLACE FUNCTION rollup_usage_v2_dirty_window(
    p_to TIMESTAMPTZ,
    p_limit INTEGER DEFAULT 5000
)
RETURNS BIGINT
LANGUAGE plpgsql
AS $$
DECLARE
    v_dirty_ids UUID[];
    v_v2_rows BIGINT := 0;
    v_compat_rows BIGINT := 0;
BEGIN
    IF p_limit <= 0 THEN
        RETURN 0;
    END IF;

    SELECT array_agg(q.id)
      INTO v_dirty_ids
      FROM (
            SELECT d.id
              FROM usage_v2_hourly_dirty d
             WHERE d.enqueued_at < p_to
             ORDER BY d.enqueued_at, d.id
             LIMIT p_limit
             FOR UPDATE SKIP LOCKED
      ) q;

    IF v_dirty_ids IS NULL OR cardinality(v_dirty_ids) = 0 THEN
        RETURN 0;
    END IF;

    WITH
    dirty_keys AS (
        SELECT d.*
          FROM usage_v2_hourly_dirty d
         WHERE d.id = ANY(v_dirty_ids)
    ),
    recomputed AS (
        SELECT
            dk.bucket_hour, dk.scope_id, dk.workspace_id, dk.runtime_id,
            dk.source_instance_id, dk.generation_id, dk.provider, dk.source_kind,
            dk.owner_id_snapshot, dk.agent_id_snapshot, dk.project_id_snapshot,
            dk.model, dk.accounting_confidence,
            SUM(c.input_uncached_tokens)::bigint AS input_uncached_tokens,
            SUM(c.cache_read_tokens)::bigint AS cache_read_tokens,
            SUM(c.cache_write_tokens)::bigint AS cache_write_tokens,
            SUM(c.output_tokens)::bigint AS output_tokens,
            SUM(c.reasoning_tokens)::bigint AS reasoning_tokens,
            COUNT(*)::bigint AS event_count,
            COUNT(DISTINCT c.task_id) FILTER (WHERE c.task_id IS NOT NULL)::bigint AS task_count
          FROM dirty_keys dk
          JOIN usage_event_contribution c
            ON c.bucket_hour = dk.bucket_hour
           AND c.scope_id = dk.scope_id
           AND c.source_instance_id = dk.source_instance_id
           AND c.generation_id = dk.generation_id
           AND c.provider = dk.provider
           AND c.source_kind = dk.source_kind
           AND c.owner_id_snapshot IS NOT DISTINCT FROM dk.owner_id_snapshot
           AND c.agent_id_snapshot IS NOT DISTINCT FROM dk.agent_id_snapshot
           AND c.project_id_snapshot IS NOT DISTINCT FROM dk.project_id_snapshot
           AND c.model = dk.model
           AND c.accounting_confidence = dk.accounting_confidence
         GROUP BY
            dk.bucket_hour, dk.scope_id, dk.workspace_id, dk.runtime_id,
            dk.source_instance_id, dk.generation_id, dk.provider, dk.source_kind,
            dk.owner_id_snapshot, dk.agent_id_snapshot, dk.project_id_snapshot,
            dk.model, dk.accounting_confidence
    ),
    upserted AS (
        INSERT INTO usage_v2_hourly AS h (
            bucket_hour, scope_id, workspace_id, runtime_id,
            source_instance_id, generation_id, provider, source_kind,
            owner_id_snapshot, agent_id_snapshot, project_id_snapshot,
            model, accounting_confidence,
            input_uncached_tokens, cache_read_tokens, cache_write_tokens,
            output_tokens, reasoning_tokens, event_count, task_count
        )
        SELECT
            bucket_hour, scope_id, workspace_id, runtime_id,
            source_instance_id, generation_id, provider, source_kind,
            owner_id_snapshot, agent_id_snapshot, project_id_snapshot,
            model, accounting_confidence,
            input_uncached_tokens, cache_read_tokens, cache_write_tokens,
            output_tokens, reasoning_tokens, event_count, task_count
          FROM recomputed
        ON CONFLICT ON CONSTRAINT uq_usage_v2_hourly DO UPDATE
            SET input_uncached_tokens = EXCLUDED.input_uncached_tokens,
                cache_read_tokens = EXCLUDED.cache_read_tokens,
                cache_write_tokens = EXCLUDED.cache_write_tokens,
                output_tokens = EXCLUDED.output_tokens,
                reasoning_tokens = EXCLUDED.reasoning_tokens,
                event_count = EXCLUDED.event_count,
                task_count = EXCLUDED.task_count,
                updated_at = now()
        RETURNING 1
    ),
    deleted_empty AS (
        DELETE FROM usage_v2_hourly h
         USING dirty_keys dk
         WHERE h.bucket_hour = dk.bucket_hour
           AND h.scope_id = dk.scope_id
           AND h.source_instance_id = dk.source_instance_id
           AND h.generation_id = dk.generation_id
           AND h.provider = dk.provider
           AND h.source_kind = dk.source_kind
           AND h.owner_id_snapshot IS NOT DISTINCT FROM dk.owner_id_snapshot
           AND h.agent_id_snapshot IS NOT DISTINCT FROM dk.agent_id_snapshot
           AND h.project_id_snapshot IS NOT DISTINCT FROM dk.project_id_snapshot
           AND h.model = dk.model
           AND h.accounting_confidence = dk.accounting_confidence
           AND NOT EXISTS (
                SELECT 1 FROM recomputed r
                 WHERE r.bucket_hour = dk.bucket_hour
                   AND r.scope_id = dk.scope_id
                   AND r.source_instance_id = dk.source_instance_id
                   AND r.generation_id = dk.generation_id
                   AND r.provider = dk.provider
                   AND r.source_kind = dk.source_kind
                   AND r.owner_id_snapshot IS NOT DISTINCT FROM dk.owner_id_snapshot
                   AND r.agent_id_snapshot IS NOT DISTINCT FROM dk.agent_id_snapshot
                   AND r.project_id_snapshot IS NOT DISTINCT FROM dk.project_id_snapshot
                   AND r.model = dk.model
                   AND r.accounting_confidence = dk.accounting_confidence
           )
        RETURNING 1
    )
    SELECT (SELECT COUNT(*) FROM upserted) + (SELECT COUNT(*) FROM deleted_empty)
      INTO v_v2_rows;

    WITH
    compat_dirty AS (
        SELECT DISTINCT
            d.bucket_hour, d.scope_id, d.workspace_id, d.runtime_id,
            d.provider, d.source_kind, d.owner_id_snapshot,
            d.agent_id_snapshot, d.project_id_snapshot,
            d.model, d.accounting_confidence
          FROM usage_v2_hourly_dirty d
         WHERE d.id = ANY(v_dirty_ids)
    ),
    recomputed AS (
        SELECT
            dk.bucket_hour, dk.scope_id, dk.workspace_id, dk.runtime_id,
            dk.provider, dk.source_kind, dk.owner_id_snapshot,
            dk.agent_id_snapshot, dk.project_id_snapshot,
            dk.model, dk.accounting_confidence,
            SUM(c.input_uncached_tokens)::bigint AS input_uncached_tokens,
            SUM(c.cache_read_tokens)::bigint AS cache_read_tokens,
            SUM(c.cache_write_tokens)::bigint AS cache_write_tokens,
            SUM(c.output_tokens)::bigint AS output_tokens,
            SUM(c.reasoning_tokens)::bigint AS reasoning_tokens,
            COUNT(*)::bigint AS event_count,
            COUNT(DISTINCT c.task_id) FILTER (WHERE c.task_id IS NOT NULL)::bigint AS task_count
          FROM compat_dirty dk
          JOIN usage_event_contribution c
            ON c.bucket_hour = dk.bucket_hour
           AND c.scope_id = dk.scope_id
           AND c.provider = dk.provider
           AND c.source_kind = dk.source_kind
           AND c.owner_id_snapshot IS NOT DISTINCT FROM dk.owner_id_snapshot
           AND c.agent_id_snapshot IS NOT DISTINCT FROM dk.agent_id_snapshot
           AND c.project_id_snapshot IS NOT DISTINCT FROM dk.project_id_snapshot
           AND c.model = dk.model
           AND c.accounting_confidence = dk.accounting_confidence
         GROUP BY
            dk.bucket_hour, dk.scope_id, dk.workspace_id, dk.runtime_id,
            dk.provider, dk.source_kind, dk.owner_id_snapshot,
            dk.agent_id_snapshot, dk.project_id_snapshot,
            dk.model, dk.accounting_confidence
    ),
    upserted AS (
        INSERT INTO usage_legacy_compat_hourly AS h (
            bucket_hour, scope_id, workspace_id, runtime_id,
            provider, source_kind, owner_id_snapshot, agent_id_snapshot,
            project_id_snapshot, model, accounting_confidence, compat_version,
            input_uncached_tokens, cache_read_tokens, cache_write_tokens,
            output_tokens, reasoning_tokens, event_count, task_count
        )
        SELECT
            bucket_hour, scope_id, workspace_id, runtime_id,
            provider, source_kind, owner_id_snapshot, agent_id_snapshot,
            project_id_snapshot, model, accounting_confidence, 1,
            input_uncached_tokens, cache_read_tokens, cache_write_tokens,
            output_tokens, reasoning_tokens, event_count, task_count
          FROM recomputed
        ON CONFLICT ON CONSTRAINT uq_usage_legacy_compat_hourly DO UPDATE
            SET input_uncached_tokens = EXCLUDED.input_uncached_tokens,
                cache_read_tokens = EXCLUDED.cache_read_tokens,
                cache_write_tokens = EXCLUDED.cache_write_tokens,
                output_tokens = EXCLUDED.output_tokens,
                reasoning_tokens = EXCLUDED.reasoning_tokens,
                event_count = EXCLUDED.event_count,
                task_count = EXCLUDED.task_count,
                updated_at = now()
        RETURNING 1
    ),
    deleted_empty AS (
        DELETE FROM usage_legacy_compat_hourly h
         USING compat_dirty dk
         WHERE h.bucket_hour = dk.bucket_hour
           AND h.scope_id = dk.scope_id
           AND h.provider = dk.provider
           AND h.source_kind = dk.source_kind
           AND h.owner_id_snapshot IS NOT DISTINCT FROM dk.owner_id_snapshot
           AND h.agent_id_snapshot IS NOT DISTINCT FROM dk.agent_id_snapshot
           AND h.project_id_snapshot IS NOT DISTINCT FROM dk.project_id_snapshot
           AND h.model = dk.model
           AND h.accounting_confidence = dk.accounting_confidence
           AND h.compat_version = 1
           AND NOT EXISTS (
                SELECT 1 FROM recomputed r
                 WHERE r.bucket_hour = dk.bucket_hour
                   AND r.scope_id = dk.scope_id
                   AND r.provider = dk.provider
                   AND r.source_kind = dk.source_kind
                   AND r.owner_id_snapshot IS NOT DISTINCT FROM dk.owner_id_snapshot
                   AND r.agent_id_snapshot IS NOT DISTINCT FROM dk.agent_id_snapshot
                   AND r.project_id_snapshot IS NOT DISTINCT FROM dk.project_id_snapshot
                   AND r.model = dk.model
                   AND r.accounting_confidence = dk.accounting_confidence
           )
        RETURNING 1
    )
    SELECT (SELECT COUNT(*) FROM upserted) + (SELECT COUNT(*) FROM deleted_empty)
      INTO v_compat_rows;

    -- Re-evaluate coverage for every dirty scope/hour. Complete requires every
    -- active source's active generation to report a healthy watermark beyond
    -- the bucket's exclusive upper bound.
    WITH dirty_hours AS (
        SELECT DISTINCT d.scope_id, d.bucket_hour
          FROM usage_v2_hourly_dirty d
         WHERE d.id = ANY(v_dirty_ids)
    ),
    coverage AS (
        SELECT
            dh.scope_id,
            dh.bucket_hour,
            sc.source_set_hash,
            COUNT(si.id)::bigint AS source_count,
            COUNT(c.generation_id)::bigint AS coverage_count,
            MIN(c.closed_through) AS coverage_watermark,
            BOOL_OR(c.health_state = 'error') AS has_error,
            BOOL_AND(c.health_state = 'healthy') AS all_healthy
          FROM dirty_hours dh
          JOIN usage_accounting_scope sc ON sc.id = dh.scope_id
          LEFT JOIN usage_source_instance si
            ON si.scope_id = dh.scope_id AND si.status = 'active'
          LEFT JOIN usage_generation g
            ON g.source_instance_id = si.id AND g.status = 'active'
          LEFT JOIN usage_source_coverage c
            ON c.generation_id = g.id
         GROUP BY dh.scope_id, dh.bucket_hour, sc.source_set_hash
    )
    INSERT INTO usage_legacy_compat_coverage AS dst (
        scope_id, bucket_hour, source_set_hash,
        coverage_state, coverage_watermark, compat_version
    )
    SELECT
        scope_id,
        bucket_hour,
        source_set_hash,
        CASE
            WHEN source_count = 0 THEN 'unconfigured'
            WHEN COALESCE(has_error, false) THEN 'error'
            WHEN source_set_hash IS NOT NULL
             AND coverage_count = source_count
             AND COALESCE(all_healthy, false)
             AND coverage_watermark >= bucket_hour + INTERVAL '1 hour'
                THEN 'complete'
            ELSE 'partial'
        END,
        coverage_watermark,
        1
      FROM coverage
    ON CONFLICT (scope_id, bucket_hour) DO UPDATE
        SET source_set_hash = EXCLUDED.source_set_hash,
            coverage_state = EXCLUDED.coverage_state,
            coverage_watermark = EXCLUDED.coverage_watermark,
            compat_version = EXCLUDED.compat_version,
            updated_at = now();

    DELETE FROM usage_v2_hourly_dirty WHERE id = ANY(v_dirty_ids);
    RETURN v_v2_rows + v_compat_rows;
END;
$$;

-- Coverage can advance across zero-usage hours, which never become dirty from
-- an event. The coverage handler calls this bounded range function after it
-- records a source watermark so healthy-zero buckets are publishable.
CREATE OR REPLACE FUNCTION refresh_usage_legacy_compat_coverage(
    p_scope_id UUID,
    p_from TIMESTAMPTZ,
    p_to TIMESTAMPTZ
)
RETURNS BIGINT
LANGUAGE plpgsql
AS $$
DECLARE
    v_rows BIGINT := 0;
BEGIN
    IF p_from >= p_to
       OR usage_v2_utc_hour(p_from) <> p_from
       OR usage_v2_utc_hour(p_to) <> p_to THEN
        RAISE EXCEPTION 'compat coverage range must be non-empty UTC hours';
    END IF;

    WITH hours AS (
        SELECT gs AS bucket_hour
          FROM generate_series(p_from, p_to - INTERVAL '1 hour', INTERVAL '1 hour') gs
    ),
    coverage AS (
        SELECT
            h.bucket_hour,
            sc.id AS scope_id,
            sc.source_set_hash,
            COUNT(si.id)::bigint AS source_count,
            COUNT(c.generation_id)::bigint AS coverage_count,
            MIN(c.closed_through) AS coverage_watermark,
            BOOL_OR(c.health_state = 'error') AS has_error,
            BOOL_AND(c.health_state = 'healthy') AS all_healthy
          FROM hours h
          JOIN usage_accounting_scope sc ON sc.id = p_scope_id
          LEFT JOIN usage_source_instance si
            ON si.scope_id = sc.id AND si.status = 'active'
          LEFT JOIN usage_generation g
            ON g.source_instance_id = si.id AND g.status = 'active'
          LEFT JOIN usage_source_coverage c
            ON c.generation_id = g.id
         GROUP BY h.bucket_hour, sc.id, sc.source_set_hash
    )
    INSERT INTO usage_legacy_compat_coverage AS dst (
        scope_id, bucket_hour, source_set_hash,
        coverage_state, coverage_watermark, compat_version
    )
    SELECT
        scope_id,
        bucket_hour,
        source_set_hash,
        CASE
            WHEN source_count = 0 THEN 'unconfigured'
            WHEN COALESCE(has_error, false) THEN 'error'
            WHEN source_set_hash IS NOT NULL
             AND coverage_count = source_count
             AND COALESCE(all_healthy, false)
             AND coverage_watermark >= bucket_hour + INTERVAL '1 hour'
                THEN 'complete'
            ELSE 'partial'
        END,
        coverage_watermark,
        1
      FROM coverage
    ON CONFLICT (scope_id, bucket_hour) DO UPDATE
        SET source_set_hash = EXCLUDED.source_set_hash,
            coverage_state = EXCLUDED.coverage_state,
            coverage_watermark = EXCLUDED.coverage_watermark,
            compat_version = EXCLUDED.compat_version,
            updated_at = now();

    GET DIAGNOSTICS v_rows = ROW_COUNT;
    RETURN v_rows;
END;
$$;

CREATE OR REPLACE FUNCTION rollup_usage_v2_dirty()
RETURNS BIGINT
LANGUAGE plpgsql
AS $$
DECLARE
    v_lock_ok BOOLEAN;
    v_rows BIGINT := 0;
BEGIN
    SELECT pg_try_advisory_lock(4248) INTO v_lock_ok;
    IF NOT v_lock_ok THEN
        RETURN 0;
    END IF;

    BEGIN
        UPDATE usage_v2_rollup_state
           SET last_run_started_at = now(), last_error = NULL
         WHERE id = 1;

        -- Dirty rows are the durable replacement queue. Never age them out:
        -- a backlog older than an arbitrary retention window is still owed a
        -- recomputation and is deleted only after that key converges.
        v_rows := rollup_usage_v2_dirty_window(now(), 5000);

        UPDATE usage_v2_rollup_state
           SET last_run_finished_at = now(), last_run_rows = v_rows
         WHERE id = 1;

        PERFORM pg_advisory_unlock(4248);
        RETURN v_rows;
    EXCEPTION WHEN OTHERS THEN
        UPDATE usage_v2_rollup_state
           SET last_run_finished_at = now(), last_error = SQLERRM
         WHERE id = 1;
        PERFORM pg_advisory_unlock(4248);
        RAISE;
    END;
END;
$$;

-- Retention is layered: raw/correctable data is kept for 90 days by default,
-- while published hourly/compat rows remain for 400 days. Raw pruning uses a
-- transaction-local flag so delete triggers do not retract the longer-lived
-- rollups. generation.oldest_correctable_at advances monotonically.
CREATE OR REPLACE FUNCTION prune_usage_v2_data(
    p_raw_retention INTERVAL DEFAULT INTERVAL '90 days',
    p_rollup_retention INTERVAL DEFAULT INTERVAL '400 days'
)
RETURNS TABLE (raw_rows BIGINT, rollup_rows BIGINT)
LANGUAGE plpgsql
AS $$
DECLARE
    v_raw_cutoff TIMESTAMPTZ := now() - p_raw_retention;
    v_rollup_cutoff TIMESTAMPTZ := now() - p_rollup_retention;
    v_count BIGINT := 0;
    v_total_raw BIGINT := 0;
    v_total_rollup BIGINT := 0;
BEGIN
    IF p_raw_retention <= INTERVAL '0' OR p_rollup_retention < p_raw_retention THEN
        RAISE EXCEPTION 'invalid usage retention intervals';
    END IF;

    PERFORM set_config('multica.usage_v2_pruning', 'on', true);

    DELETE FROM usage_event_revision_conflict WHERE detected_at < v_raw_cutoff;
    GET DIAGNOSTICS v_count = ROW_COUNT;
    v_total_raw := v_total_raw + v_count;

    DELETE FROM usage_event_claim_conflict WHERE detected_at < v_raw_cutoff;
    GET DIAGNOSTICS v_count = ROW_COUNT;
    v_total_raw := v_total_raw + v_count;

    DELETE FROM usage_claim_transfer_audit WHERE transferred_at < v_raw_cutoff;
    GET DIAGNOSTICS v_count = ROW_COUNT;
    v_total_raw := v_total_raw + v_count;

    DELETE FROM usage_event_claim cl
     WHERE cl.updated_at < v_raw_cutoff
       AND (
            EXISTS (
                SELECT 1 FROM usage_event e
                 WHERE e.generation_id = cl.generation_id
                   AND e.event_key = cl.event_key
                   AND e.event_at < v_raw_cutoff
                   AND e.updated_at < v_raw_cutoff
            )
            OR NOT EXISTS (
                SELECT 1 FROM usage_event e
                 WHERE e.generation_id = cl.generation_id
                   AND e.event_key = cl.event_key
            )
       );
    GET DIAGNOSTICS v_count = ROW_COUNT;
    v_total_raw := v_total_raw + v_count;

    DELETE FROM usage_event_resolution r
     WHERE r.updated_at < v_raw_cutoff
       AND EXISTS (
            SELECT 1 FROM usage_event e
             WHERE e.generation_id = r.generation_id
               AND e.event_key = r.event_key
               AND e.event_at < v_raw_cutoff
               AND e.updated_at < v_raw_cutoff
       );
    GET DIAGNOSTICS v_count = ROW_COUNT;
    v_total_raw := v_total_raw + v_count;

    DELETE FROM usage_event
     WHERE event_at < v_raw_cutoff
       AND updated_at < v_raw_cutoff;
    GET DIAGNOSTICS v_count = ROW_COUNT;
    v_total_raw := v_total_raw + v_count;

    -- Claim-before-event orphans also obey raw retention.
    DELETE FROM usage_event_resolution r
     WHERE r.updated_at < v_raw_cutoff
       AND NOT EXISTS (
            SELECT 1 FROM usage_event e
             WHERE e.generation_id = r.generation_id
               AND e.event_key = r.event_key
       );
    GET DIAGNOSTICS v_count = ROW_COUNT;
    v_total_raw := v_total_raw + v_count;

    PERFORM set_config('multica.usage_v2_pruning', 'off', true);

    UPDATE usage_generation
       SET oldest_correctable_at = GREATEST(oldest_correctable_at, v_raw_cutoff),
           updated_at = now()
     WHERE oldest_correctable_at < v_raw_cutoff;

    DELETE FROM usage_v2_hourly WHERE bucket_hour < usage_v2_utc_hour(v_rollup_cutoff);
    GET DIAGNOSTICS v_count = ROW_COUNT;
    v_total_rollup := v_total_rollup + v_count;

    DELETE FROM usage_legacy_compat_hourly WHERE bucket_hour < usage_v2_utc_hour(v_rollup_cutoff);
    GET DIAGNOSTICS v_count = ROW_COUNT;
    v_total_rollup := v_total_rollup + v_count;

    DELETE FROM usage_legacy_compat_coverage WHERE bucket_hour < usage_v2_utc_hour(v_rollup_cutoff);
    GET DIAGNOSTICS v_count = ROW_COUNT;
    v_total_rollup := v_total_rollup + v_count;

    raw_rows := v_total_raw;
    rollup_rows := v_total_rollup;
    RETURN NEXT;
END;
$$;
