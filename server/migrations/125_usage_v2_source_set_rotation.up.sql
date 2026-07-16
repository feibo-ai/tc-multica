-- Scheduled source-set rotation and historical selection preservation.

ALTER TABLE usage_source_instance
    DROP CONSTRAINT usage_source_instance_status_check,
    ADD CONSTRAINT usage_source_instance_status_check
        CHECK (status IN ('staged', 'active', 'revoked')),
    DROP CONSTRAINT ck_usage_source_instance_revocation,
    ADD CONSTRAINT ck_usage_source_instance_revocation
        CHECK (
            (status IN ('staged', 'active') AND revoked_at IS NULL)
            OR (status = 'revoked' AND revoked_at IS NOT NULL)
        );

ALTER TABLE usage_generation
    DROP CONSTRAINT usage_generation_status_check,
    ADD CONSTRAINT usage_generation_status_check
        CHECK (status IN ('staged', 'active', 'revoked')),
    DROP CONSTRAINT ck_usage_generation_revocation,
    ADD CONSTRAINT ck_usage_generation_revocation
        CHECK (
            (status IN ('staged', 'active') AND revoked_at IS NULL)
            OR (status = 'revoked' AND revoked_at IS NOT NULL)
        );

ALTER TABLE usage_accounting_generation
    DROP CONSTRAINT usage_accounting_generation_status_check,
    ADD CONSTRAINT usage_accounting_generation_status_check
        CHECK (status IN ('draft', 'scheduled', 'active', 'retired', 'revoked'));

ALTER TABLE usage_accounting_selection
    ADD COLUMN source_set_hash TEXT;

UPDATE usage_accounting_selection selection
   SET source_set_hash = COALESCE(
       (
           SELECT generation.source_set_hash
             FROM usage_accounting_generation generation
            WHERE generation.id = selection.accounting_generation_id
       ),
       (
           SELECT scope.source_set_hash
             FROM usage_accounting_scope scope
            WHERE scope.id = selection.scope_id
       )
   );

ALTER TABLE usage_accounting_selection
    ALTER COLUMN source_set_hash SET NOT NULL,
    ADD CONSTRAINT ck_usage_accounting_selection_source_set_hash
        CHECK (source_set_hash ~ '^[0-9a-f]{64}$');

CREATE TABLE usage_source_set_rotation (
    id                                UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    scope_id                          UUID        NOT NULL,
    expected_source_set_hash          TEXT        NOT NULL,
    next_source_set_hash              TEXT        NOT NULL,
    previous_accounting_generation_id UUID        NOT NULL,
    next_accounting_generation_id     UUID        NOT NULL,
    effective_from                    TIMESTAMPTZ NOT NULL,
    status                            TEXT        NOT NULL DEFAULT 'scheduled'
                                                CHECK (status IN ('scheduled', 'applied')),
    reason                            TEXT        NOT NULL CHECK (btrim(reason) <> ''),
    created_by                        UUID,
    created_at                        TIMESTAMPTZ NOT NULL DEFAULT now(),
    applied_at                        TIMESTAMPTZ,
    CONSTRAINT fk_usage_source_set_rotation_scope
        FOREIGN KEY (scope_id) REFERENCES usage_accounting_scope(id) ON DELETE CASCADE,
    CONSTRAINT fk_usage_source_set_rotation_previous_generation
        FOREIGN KEY (previous_accounting_generation_id)
        REFERENCES usage_accounting_generation(id) ON DELETE RESTRICT,
    CONSTRAINT fk_usage_source_set_rotation_next_generation
        FOREIGN KEY (next_accounting_generation_id)
        REFERENCES usage_accounting_generation(id) ON DELETE RESTRICT,
    CONSTRAINT ck_usage_source_set_rotation_expected_hash
        CHECK (expected_source_set_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_usage_source_set_rotation_next_hash
        CHECK (next_source_set_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_usage_source_set_rotation_changes_hash
        CHECK (expected_source_set_hash <> next_source_set_hash),
    CONSTRAINT ck_usage_source_set_rotation_utc_hour
        CHECK (usage_v2_utc_hour(effective_from) = effective_from),
    CONSTRAINT ck_usage_source_set_rotation_applied
        CHECK (
            (status = 'scheduled' AND applied_at IS NULL)
            OR (status = 'applied' AND applied_at IS NOT NULL)
        )
);

CREATE UNIQUE INDEX uq_usage_source_set_rotation_scheduled_scope
    ON usage_source_set_rotation (scope_id)
    WHERE status = 'scheduled';

CREATE INDEX idx_usage_source_set_rotation_due
    ON usage_source_set_rotation (effective_from)
    WHERE status = 'scheduled';

CREATE OR REPLACE FUNCTION usage_v2_guard_accounting_generation_state()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.status <> 'draft' THEN
            RAISE EXCEPTION 'accounting generation must be created as draft and sealed after members are added';
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.status <> 'draft'
       AND (
            NEW.scope_id IS DISTINCT FROM OLD.scope_id
            OR NEW.source_set_hash IS DISTINCT FROM OLD.source_set_hash
       ) THEN
        RAISE EXCEPTION 'sealed accounting generation identity is immutable';
    END IF;
    IF OLD.status IN ('retired', 'revoked') AND NEW.status <> OLD.status THEN
        RAISE EXCEPTION 'retired or revoked accounting generation cannot be reactivated';
    END IF;
    IF OLD.status = 'active' AND NEW.status NOT IN ('active', 'retired', 'revoked') THEN
        RAISE EXCEPTION 'active accounting generation cannot return to a pre-active state';
    END IF;
    IF OLD.status = 'scheduled' AND NEW.status NOT IN ('scheduled', 'active', 'revoked') THEN
        RAISE EXCEPTION 'scheduled accounting generation can only activate or revoke';
    END IF;
    IF OLD.status = 'draft' AND NEW.status = 'scheduled' THEN
        IF NOT EXISTS (
            SELECT 1
              FROM usage_accounting_generation_member member
             WHERE member.accounting_generation_id = NEW.id
        ) OR EXISTS (
            SELECT 1
              FROM usage_accounting_generation_member member
              JOIN usage_source_instance source ON source.id = member.source_instance_id
              JOIN usage_generation generation
                ON generation.id = member.source_generation_id
               AND generation.source_instance_id = member.source_instance_id
             WHERE member.accounting_generation_id = NEW.id
               AND (
                    source.status NOT IN ('active', 'staged')
                    OR generation.status NOT IN ('active', 'staged')
               )
        ) THEN
            RAISE EXCEPTION 'scheduled accounting generation has invalid members';
        END IF;
    END IF;
    IF (OLD.status = 'draft' AND NEW.status = 'active')
       OR (OLD.status = 'scheduled' AND NEW.status = 'active') THEN
        IF NOT EXISTS (
            SELECT 1
              FROM usage_accounting_scope scope
             WHERE scope.id = NEW.scope_id
               AND scope.source_set_hash = NEW.source_set_hash
               AND EXISTS (
                    SELECT 1 FROM usage_source_instance source
                     WHERE source.scope_id = NEW.scope_id AND source.status = 'active'
               )
               AND NOT EXISTS (
                    SELECT 1
                      FROM usage_source_instance source
                      LEFT JOIN usage_accounting_generation_member member
                        ON member.accounting_generation_id = NEW.id
                       AND member.source_instance_id = source.id
                      LEFT JOIN usage_generation generation
                        ON generation.id = member.source_generation_id
                       AND generation.source_instance_id = source.id
                     WHERE source.scope_id = NEW.scope_id
                       AND source.status = 'active'
                       AND (
                            member.source_generation_id IS NULL
                            OR generation.status IS DISTINCT FROM 'active'
                       )
               )
               AND NOT EXISTS (
                    SELECT 1
                      FROM usage_accounting_generation_member member
                      JOIN usage_source_instance source ON source.id = member.source_instance_id
                      JOIN usage_generation generation
                        ON generation.id = member.source_generation_id
                       AND generation.source_instance_id = member.source_instance_id
                     WHERE member.accounting_generation_id = NEW.id
                       AND (
                            source.status <> 'active'
                            OR generation.status <> 'active'
                       )
               )
        ) THEN
            RAISE EXCEPTION 'accounting generation must contain one active generation for every active source';
        END IF;
    END IF;
    NEW.updated_at := now();
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION usage_v2_guard_selection_history()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    v_next_utc_hour TIMESTAMPTZ :=
        (date_trunc('hour', now() AT TIME ZONE 'UTC') + INTERVAL '1 hour') AT TIME ZONE 'UTC';
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF NOT EXISTS (SELECT 1 FROM usage_accounting_scope WHERE id = OLD.scope_id) THEN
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
       OR NEW.source_set_hash IS DISTINCT FROM OLD.source_set_hash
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
    SELECT * INTO v_scope FROM usage_accounting_scope WHERE id = p_scope_id FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'usage accounting scope not found';
    END IF;
    SELECT * INTO v_row FROM usage_accounting_selection
     WHERE scope_id = p_scope_id AND upper_inf(selection_window) FOR UPDATE;
    IF FOUND THEN
        RETURN v_row;
    END IF;
    IF EXISTS (SELECT 1 FROM usage_accounting_selection WHERE scope_id = p_scope_id) THEN
        RAISE EXCEPTION 'usage accounting scope has history but no open selection tail';
    END IF;
    PERFORM set_config('multica.usage_v2_selection_write', 'on', true);
    INSERT INTO usage_accounting_selection (
        scope_id, selection_window, selection_mode, source_set_hash, reason
    ) VALUES (
        p_scope_id,
        tstzrange(TIMESTAMPTZ '1970-01-01 00:00:00+00', NULL, '[)'),
        'legacy_selected', v_scope.source_set_hash, p_reason
    ) RETURNING * INTO v_row;
    PERFORM set_config('multica.usage_v2_selection_write', 'off', true);
    RETURN v_row;
END;
$$;

CREATE OR REPLACE FUNCTION schedule_usage_source_set_selection(
    p_scope_id UUID,
    p_effective_from TIMESTAMPTZ,
    p_next_source_set_hash TEXT,
    p_next_accounting_generation_id UUID,
    p_reason TEXT,
    p_created_by UUID DEFAULT NULL
)
RETURNS usage_accounting_selection
LANGUAGE plpgsql
AS $$
DECLARE
    v_open usage_accounting_selection;
    v_new usage_accounting_selection;
    v_next_utc_hour TIMESTAMPTZ :=
        (date_trunc('hour', now() AT TIME ZONE 'UTC') + INTERVAL '1 hour') AT TIME ZONE 'UTC';
    v_next_mode TEXT;
    v_next_generation UUID;
BEGIN
    IF usage_v2_utc_hour(p_effective_from) <> p_effective_from
       OR p_effective_from < v_next_utc_hour THEN
        RAISE EXCEPTION 'source-set rotation must start on a future UTC hour';
    END IF;
    IF btrim(COALESCE(p_reason, '')) = '' THEN
        RAISE EXCEPTION 'source-set rotation reason is required';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM usage_source_set_rotation rotation
         WHERE rotation.scope_id = p_scope_id
           AND rotation.next_source_set_hash = p_next_source_set_hash
           AND rotation.next_accounting_generation_id = p_next_accounting_generation_id
           AND rotation.effective_from = p_effective_from
           AND rotation.status = 'scheduled'
    ) THEN
        RAISE EXCEPTION 'matching scheduled source-set rotation not found';
    END IF;
    SELECT * INTO v_open FROM usage_accounting_selection
     WHERE scope_id = p_scope_id AND upper_inf(selection_window) FOR UPDATE;
    IF NOT FOUND OR p_effective_from <= lower(v_open.selection_window) THEN
        RAISE EXCEPTION 'usage selection boundary must advance';
    END IF;
    v_next_mode := v_open.selection_mode;
    v_next_generation := CASE WHEN v_open.selection_mode = 'v2'
        THEN p_next_accounting_generation_id ELSE NULL END;
    PERFORM set_config('multica.usage_v2_selection_write', 'on', true);
    UPDATE usage_accounting_selection
       SET selection_window = tstzrange(lower(v_open.selection_window), p_effective_from, '[)')
     WHERE id = v_open.id;
    INSERT INTO usage_accounting_selection (
        scope_id, selection_window, selection_mode, accounting_generation_id,
        source_set_hash, reason, created_by
    ) VALUES (
        p_scope_id, tstzrange(p_effective_from, NULL, '[)'), v_next_mode,
        v_next_generation, p_next_source_set_hash, p_reason, p_created_by
    ) RETURNING * INTO v_new;
    PERFORM set_config('multica.usage_v2_selection_write', 'off', true);
    RETURN v_new;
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
    v_source_set_hash TEXT;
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
    SELECT * INTO v_scope FROM usage_accounting_scope WHERE id = p_scope_id FOR UPDATE;
    IF NOT FOUND OR v_scope.handover_at IS NULL THEN
        RAISE EXCEPTION 'usage scope has no immutable handover';
    END IF;
    IF p_effective_from < v_scope.handover_at THEN
        RAISE EXCEPTION 'usage selection cannot precede handover';
    END IF;
    v_source_set_hash := v_scope.source_set_hash;
    IF p_selection_mode = 'v2' THEN
        SELECT generation.source_set_hash INTO v_source_set_hash
          FROM usage_accounting_generation generation
         WHERE generation.id = p_accounting_generation_id
           AND generation.scope_id = p_scope_id
           AND generation.status = 'active'
           AND generation.source_set_hash = v_scope.source_set_hash
           AND EXISTS (
               SELECT 1 FROM usage_source_instance source
                WHERE source.scope_id = p_scope_id AND source.status = 'active'
           )
           AND NOT EXISTS (
               SELECT 1
                 FROM usage_source_instance source
                 LEFT JOIN usage_accounting_generation_member member
                   ON member.accounting_generation_id = generation.id
                  AND member.source_instance_id = source.id
                 LEFT JOIN usage_generation source_generation
                   ON source_generation.id = member.source_generation_id
                  AND source_generation.source_instance_id = source.id
                WHERE source.scope_id = p_scope_id
                  AND source.status = 'active'
                  AND (
                       member.source_generation_id IS NULL
                       OR source_generation.status IS DISTINCT FROM 'active'
                  )
           )
           AND NOT EXISTS (
               SELECT 1
                 FROM usage_accounting_generation_member member
                 JOIN usage_source_instance source ON source.id = member.source_instance_id
                 JOIN usage_generation source_generation
                   ON source_generation.id = member.source_generation_id
                  AND source_generation.source_instance_id = member.source_instance_id
                WHERE member.accounting_generation_id = generation.id
                  AND (
                       source.status <> 'active'
                       OR source_generation.status <> 'active'
                  )
           );
        IF NOT FOUND THEN
            RAISE EXCEPTION 'accounting generation is incomplete, stale, or does not belong to scope';
        END IF;
    END IF;
    PERFORM initialize_usage_accounting_selection(p_scope_id);
    SELECT * INTO v_open FROM usage_accounting_selection
     WHERE scope_id = p_scope_id AND upper_inf(selection_window) FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'usage accounting scope has no open selection tail';
    END IF;
    IF p_effective_from <= lower(v_open.selection_window) THEN
        RAISE EXCEPTION 'usage selection boundary must advance';
    END IF;
    IF v_open.selection_mode = p_selection_mode
       AND v_open.accounting_generation_id IS NOT DISTINCT FROM p_accounting_generation_id
       AND v_open.source_set_hash = v_source_set_hash THEN
        RAISE EXCEPTION 'usage selection cannot append a no-op interval';
    END IF;
    PERFORM set_config('multica.usage_v2_selection_write', 'on', true);
    UPDATE usage_accounting_selection
       SET selection_window = tstzrange(lower(v_open.selection_window), p_effective_from, '[)')
     WHERE id = v_open.id;
    INSERT INTO usage_accounting_selection (
        scope_id, selection_window, selection_mode, accounting_generation_id,
        source_set_hash, reason, created_by
    ) VALUES (
        p_scope_id, tstzrange(p_effective_from, NULL, '[)'), p_selection_mode,
        p_accounting_generation_id, v_source_set_hash, p_reason, p_created_by
    ) RETURNING * INTO v_new;
    PERFORM set_config('multica.usage_v2_selection_write', 'off', true);
    RETURN v_new;
END;
$$;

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
            contribution.bucket_hour, contribution.scope_id,
            contribution.workspace_id, contribution.runtime_id,
            contribution.source_instance_id, contribution.generation_id,
            contribution.provider, contribution.source_kind,
            contribution.owner_id_snapshot, contribution.agent_id_snapshot,
            contribution.project_id_snapshot, contribution.model,
            contribution.accounting_confidence
          FROM usage_event_contribution contribution
         WHERE contribution.generation_id = NEW.id
           AND NOT EXISTS (
               SELECT 1
                 FROM usage_accounting_selection selection
                 JOIN usage_accounting_scope scope ON scope.id = selection.scope_id
                 JOIN usage_accounting_generation generation
                   ON generation.scope_id = selection.scope_id
                  AND generation.source_set_hash = selection.source_set_hash
                 JOIN usage_accounting_generation_member member
                   ON member.accounting_generation_id = generation.id
                  AND member.source_generation_id = contribution.generation_id
                WHERE selection.scope_id = contribution.scope_id
                  AND selection.selection_window @> contribution.bucket_hour
                  AND NOT upper_inf(selection.selection_window)
                  AND (
                       (selection.selection_mode = 'v2'
                        AND selection.accounting_generation_id = generation.id)
                       OR selection.selection_mode = 'legacy_compat'
                       OR (
                           selection.selection_mode = 'legacy_selected'
                           AND scope.handover_at IS NOT NULL
                           AND contribution.bucket_hour >= scope.handover_at
                       )
                  )
           )
        ON CONFLICT ON CONSTRAINT uq_usage_v2_hourly_dirty DO UPDATE
            SET enqueued_at = GREATEST(usage_v2_hourly_dirty.enqueued_at, EXCLUDED.enqueued_at);
        DELETE FROM usage_event_contribution WHERE generation_id = NEW.id;
    END IF;
    RETURN NEW;
END;
$$;
