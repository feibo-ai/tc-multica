-- Canonical recorded-usage v2 schema.
--
-- This migration is deliberately additive: the existing task_usage and
-- ambient_usage pipelines remain the production read/write path until an
-- accounting selection explicitly cuts a scope over in migration 124.
--
-- Privacy boundary: these tables accept only random identifiers, keyed-HMAC
-- event keys, hashes, normalized counters and state. There is no path, prompt,
-- response, tool I/O, cwd, credential or arbitrary payload column.

CREATE TABLE usage_accounting_scope (
    id                 UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id       UUID        NOT NULL,
    runtime_id         UUID        NOT NULL,
    provider           TEXT        NOT NULL CHECK (btrim(provider) <> ''),
    source_set_hash    TEXT,
    handover_at        TIMESTAMPTZ,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT fk_usage_accounting_scope_workspace
        FOREIGN KEY (workspace_id) REFERENCES workspace(id) ON DELETE CASCADE,
    CONSTRAINT uq_usage_accounting_scope
        UNIQUE (workspace_id, runtime_id),
    CONSTRAINT ck_usage_accounting_scope_source_set_hash
        CHECK (source_set_hash IS NULL OR source_set_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_usage_accounting_scope_handover_utc_hour
        CHECK (
            handover_at IS NULL
            OR (handover_at AT TIME ZONE 'UTC') =
               date_trunc('hour', handover_at AT TIME ZONE 'UTC')
        )
);

-- runtime_id intentionally has no FK. Runtime GC is allowed to remove an
-- agent_runtime row without rewriting or deleting historical usage.
CREATE INDEX idx_usage_accounting_scope_runtime
    ON usage_accounting_scope (runtime_id, provider);

CREATE TABLE usage_source_instance (
    id                  UUID        PRIMARY KEY,
    scope_id            UUID        NOT NULL,
    source_kind         TEXT        NOT NULL CHECK (btrim(source_kind) <> ''),
    status              TEXT        NOT NULL DEFAULT 'active'
                                    CHECK (status IN ('active', 'revoked')),
    first_seen_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_seen_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    revoked_at          TIMESTAMPTZ,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT fk_usage_source_instance_scope
        FOREIGN KEY (scope_id) REFERENCES usage_accounting_scope(id) ON DELETE CASCADE,
    CONSTRAINT ck_usage_source_instance_revocation
        CHECK (
            (status = 'active'  AND revoked_at IS NULL)
            OR
            (status = 'revoked' AND revoked_at IS NOT NULL)
        )
);

CREATE INDEX idx_usage_source_instance_scope_status
    ON usage_source_instance (scope_id, status);

CREATE TABLE usage_generation (
    id                      UUID        PRIMARY KEY,
    source_instance_id      UUID        NOT NULL,
    parser_version          TEXT        NOT NULL CHECK (btrim(parser_version) <> ''),
    taxonomy_version        TEXT        NOT NULL CHECK (btrim(taxonomy_version) <> ''),
    status                  TEXT        NOT NULL DEFAULT 'active'
                                        CHECK (status IN ('active', 'revoked')),
    coverage_start_at       TIMESTAMPTZ,
    oldest_correctable_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    revoked_at              TIMESTAMPTZ,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT fk_usage_generation_source
        FOREIGN KEY (source_instance_id) REFERENCES usage_source_instance(id) ON DELETE CASCADE,
    CONSTRAINT uq_usage_generation_id_source
        UNIQUE (id, source_instance_id),
    CONSTRAINT ck_usage_generation_revocation
        CHECK (
            (status = 'active'  AND revoked_at IS NULL)
            OR
            (status = 'revoked' AND revoked_at IS NOT NULL)
        ),
    CONSTRAINT ck_usage_generation_correctable_after_coverage
        CHECK (
            coverage_start_at IS NULL
            OR oldest_correctable_at >= coverage_start_at
        )
);

CREATE INDEX idx_usage_generation_source_status
    ON usage_generation (source_instance_id, status);
CREATE UNIQUE INDEX uq_usage_generation_one_active_source
    ON usage_generation (source_instance_id)
    WHERE status = 'active';

-- Source generations are per local root. Cutover, however, is scope-wide: a
-- provider can have multiple roots and every active root must be selected
-- together. This scope-level generation groups exactly one source generation
-- per source and is what the append-only selection references.
CREATE TABLE usage_accounting_generation (
    id                UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    scope_id          UUID        NOT NULL,
    source_set_hash   TEXT        NOT NULL,
    status            TEXT        NOT NULL DEFAULT 'draft'
                                  CHECK (status IN ('draft', 'active', 'retired', 'revoked')),
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT fk_usage_accounting_generation_scope
        FOREIGN KEY (scope_id) REFERENCES usage_accounting_scope(id) ON DELETE CASCADE,
    CONSTRAINT uq_usage_accounting_generation_id_scope
        UNIQUE (id, scope_id),
    CONSTRAINT ck_usage_accounting_generation_source_set_hash
        CHECK (source_set_hash ~ '^[0-9a-f]{64}$')
);

CREATE INDEX idx_usage_accounting_generation_scope_status
    ON usage_accounting_generation (scope_id, status, created_at DESC);

CREATE TABLE usage_accounting_generation_member (
    accounting_generation_id UUID        NOT NULL,
    source_instance_id       UUID        NOT NULL,
    source_generation_id     UUID        NOT NULL,
    created_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT pk_usage_accounting_generation_member
        PRIMARY KEY (accounting_generation_id, source_instance_id),
    CONSTRAINT fk_usage_accounting_generation_member_generation
        FOREIGN KEY (accounting_generation_id)
        REFERENCES usage_accounting_generation(id) ON DELETE CASCADE,
    CONSTRAINT fk_usage_accounting_generation_member_source_generation
        FOREIGN KEY (source_generation_id, source_instance_id)
        REFERENCES usage_generation(id, source_instance_id) ON DELETE RESTRICT
);

CREATE UNIQUE INDEX uq_usage_accounting_generation_member_source_generation
    ON usage_accounting_generation_member (accounting_generation_id, source_generation_id);

CREATE OR REPLACE FUNCTION usage_v2_guard_accounting_generation_member()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    v_accounting_generation_id UUID := CASE
        WHEN TG_OP = 'DELETE' THEN OLD.accounting_generation_id
        ELSE NEW.accounting_generation_id
    END;
    v_accounting_scope UUID;
    v_accounting_status TEXT;
    v_source_scope UUID;
BEGIN
    SELECT scope_id, status INTO v_accounting_scope, v_accounting_status
      FROM usage_accounting_generation
     WHERE id = v_accounting_generation_id;
    -- ON DELETE CASCADE removes the parent accounting generation first from
    -- the deleting statement's visible set. Permit that internal child-row
    -- cleanup while still rejecting a direct DELETE against a sealed member.
    IF TG_OP = 'DELETE' AND v_accounting_status IS NULL THEN
        RETURN OLD;
    END IF;
    IF v_accounting_status IS DISTINCT FROM 'draft' THEN
        RAISE EXCEPTION 'sealed accounting generation members are immutable';
    END IF;
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    SELECT si.scope_id INTO v_source_scope
      FROM usage_source_instance si
     WHERE si.id = NEW.source_instance_id;
    IF v_accounting_scope IS NULL
       OR v_source_scope IS NULL
       OR v_accounting_scope IS DISTINCT FROM v_source_scope THEN
        RAISE EXCEPTION 'source generation does not belong to accounting generation scope';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_usage_v2_accounting_generation_member_guard
BEFORE INSERT OR UPDATE OR DELETE ON usage_accounting_generation_member
FOR EACH ROW EXECUTE FUNCTION usage_v2_guard_accounting_generation_member();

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
        RAISE EXCEPTION 'active accounting generation cannot return to draft';
    END IF;
    IF OLD.status = 'draft' AND NEW.status = 'active' THEN
        IF NOT EXISTS (
            SELECT 1
              FROM usage_accounting_scope scope
             WHERE scope.id = NEW.scope_id
               AND scope.source_set_hash IS NOT NULL
               AND scope.source_set_hash = NEW.source_set_hash
               AND EXISTS (
                    SELECT 1 FROM usage_source_instance source
                     WHERE source.scope_id = NEW.scope_id
                       AND source.status = 'active'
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
                      JOIN usage_source_instance source
                        ON source.id = member.source_instance_id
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

CREATE TRIGGER trg_usage_v2_accounting_generation_state_guard
BEFORE INSERT OR UPDATE ON usage_accounting_generation
FOR EACH ROW EXECUTE FUNCTION usage_v2_guard_accounting_generation_state();

-- This anti-resurrection ledger deliberately has no workspace/source FK and
-- therefore survives workspace cascade deletion. A replay naming a revoked
-- generation can still be answered with terminal 410 after its raw rows are
-- gone. The application writes this row before revoking/deleting a scope.
CREATE TABLE usage_generation_revocation (
    generation_id   UUID        PRIMARY KEY,
    workspace_id    UUID        NOT NULL,
    runtime_id      UUID        NOT NULL,
    provider        TEXT        NOT NULL CHECK (btrim(provider) <> ''),
    revoked_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    reason          TEXT        NOT NULL CHECK (btrim(reason) <> ''),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_usage_generation_revocation_workspace
    ON usage_generation_revocation (workspace_id, revoked_at DESC);

CREATE TABLE usage_event (
    generation_id              UUID        NOT NULL,
    event_key                  TEXT        NOT NULL,
    source_revision            BIGINT      NOT NULL CHECK (source_revision > 0),
    payload_hash               TEXT        NOT NULL,
    source_state               TEXT        NOT NULL
                                            CHECK (source_state IN ('pending', 'countable', 'conflict', 'tombstoned')),
    event_at                   TIMESTAMPTZ NOT NULL,
    provider                   TEXT        NOT NULL CHECK (btrim(provider) <> ''),
    model_raw                  TEXT        NOT NULL CHECK (btrim(model_raw) <> ''),
    parser_version             TEXT        NOT NULL CHECK (btrim(parser_version) <> ''),
    taxonomy_version           TEXT        NOT NULL CHECK (btrim(taxonomy_version) <> ''),
    input_uncached_tokens      BIGINT      NOT NULL DEFAULT 0 CHECK (input_uncached_tokens >= 0),
    cache_read_tokens          BIGINT      NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
    cache_write_tokens         BIGINT      NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
    output_tokens              BIGINT      NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    reasoning_tokens           BIGINT      NOT NULL DEFAULT 0 CHECK (reasoning_tokens >= 0),
    reason_code                TEXT        NOT NULL DEFAULT '',
    evidence_hash              TEXT,
    owner_id_snapshot          UUID,
    resolves_conflict_hashes   TEXT[]      NOT NULL DEFAULT '{}',
    ingested_at                TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at                 TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT pk_usage_event PRIMARY KEY (generation_id, event_key),
    CONSTRAINT fk_usage_event_generation
        FOREIGN KEY (generation_id) REFERENCES usage_generation(id) ON DELETE CASCADE,
    CONSTRAINT ck_usage_event_key
        CHECK (event_key ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_usage_event_payload_hash
        CHECK (payload_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_usage_event_evidence_hash
        CHECK (evidence_hash IS NULL OR evidence_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_usage_event_reasoning_subset
        CHECK (reasoning_tokens <= output_tokens),
    CONSTRAINT ck_usage_event_tombstone_zero
        CHECK (
            source_state <> 'tombstoned'
            OR (
                input_uncached_tokens = 0
                AND cache_read_tokens = 0
                AND cache_write_tokens = 0
                AND output_tokens = 0
                AND reasoning_tokens = 0
            )
        )
);

CREATE INDEX idx_usage_event_event_at
    ON usage_event (event_at);
CREATE INDEX idx_usage_event_ingested_at
    ON usage_event (ingested_at);

-- Compact anti-resurrection fact for terminal event tombstones. Raw event
-- payloads can age out after 90 days, but this key survives for the lifetime
-- of the generation; deleting and reinserting usage_event cannot revive it.
CREATE TABLE usage_event_tombstone (
    generation_id            UUID        NOT NULL,
    event_key                TEXT        NOT NULL,
    terminal_source_revision BIGINT      NOT NULL CHECK (terminal_source_revision > 0),
    terminal_payload_hash    TEXT        NOT NULL,
    tombstoned_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT pk_usage_event_tombstone PRIMARY KEY (generation_id, event_key),
    CONSTRAINT fk_usage_event_tombstone_generation
        FOREIGN KEY (generation_id) REFERENCES usage_generation(id) ON DELETE CASCADE,
    CONSTRAINT ck_usage_event_tombstone_key
        CHECK (event_key ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_usage_event_tombstone_payload_hash
        CHECK (terminal_payload_hash ~ '^[0-9a-f]{64}$')
);

-- Resolution is server-owned and intentionally separate from producer
-- source_revision. It may exist before usage_event because a claim can arrive
-- first. There is therefore a generation FK, but no event FK.
CREATE TABLE usage_event_resolution (
    generation_id          UUID        NOT NULL,
    event_key              TEXT        NOT NULL,
    resolution_seq         BIGINT      NOT NULL DEFAULT 0 CHECK (resolution_seq >= 0),
    effective_state        TEXT        NOT NULL DEFAULT 'pending'
                                        CHECK (effective_state IN ('pending', 'countable', 'conflict', 'tombstoned')),
    attribution_kind       TEXT        NOT NULL DEFAULT 'pending'
                                        CHECK (attribution_kind IN ('pending', 'ambient', 'task')),
    payload_conflict       BOOLEAN     NOT NULL DEFAULT false,
    claim_conflict         BOOLEAN     NOT NULL DEFAULT false,
    pending_attribution    BOOLEAN     NOT NULL DEFAULT true,
    active_claim_task_id   UUID,
    reason_code            TEXT        NOT NULL DEFAULT '',
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT pk_usage_event_resolution PRIMARY KEY (generation_id, event_key),
    CONSTRAINT fk_usage_event_resolution_generation
        FOREIGN KEY (generation_id) REFERENCES usage_generation(id) ON DELETE CASCADE,
    CONSTRAINT ck_usage_event_resolution_key
        CHECK (event_key ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_usage_event_resolution_countable
        CHECK (
            effective_state <> 'countable'
            OR (
                NOT payload_conflict
                AND NOT claim_conflict
                AND NOT pending_attribution
                AND attribution_kind IN ('ambient', 'task')
            )
        ),
    CONSTRAINT ck_usage_event_resolution_countable_claim
        CHECK (
            effective_state <> 'countable'
            OR (attribution_kind = 'ambient' AND active_claim_task_id IS NULL)
            OR (attribution_kind = 'task' AND active_claim_task_id IS NOT NULL)
        )
);

CREATE INDEX idx_usage_event_resolution_state
    ON usage_event_resolution (effective_state, updated_at);

-- Normalized task-start capture evidence. The daemon keeps the provider
-- baseline itself; the server receives only its keyed hash and the mutually
-- exclusive collection mode. Claims are accepted only when they match this
-- immutable capture, which prevents transcript and terminal-snapshot usage
-- from both claiming the same task.
CREATE TABLE usage_task_capture (
    task_id                 UUID        NOT NULL,
    source_instance_id      UUID        NOT NULL,
    generation_id           UUID        NOT NULL,
    provider                TEXT        NOT NULL CHECK (btrim(provider) <> ''),
    mode                    TEXT        NOT NULL
                                         CHECK (mode IN ('transcript', 'terminal_snapshot')),
    started_at              TIMESTAMPTZ NOT NULL,
    baseline_hash           TEXT        NOT NULL,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (task_id, generation_id),
    CONSTRAINT fk_usage_task_capture_generation
        FOREIGN KEY (generation_id, source_instance_id)
        REFERENCES usage_generation(id, source_instance_id) ON DELETE CASCADE,
    CONSTRAINT ck_usage_task_capture_baseline_hash
        CHECK (baseline_hash ~ '^[0-9a-f]{64}$')
);

CREATE INDEX idx_usage_task_capture_generation
    ON usage_task_capture (generation_id, started_at);

-- Same-revision/different-hash candidates are retained as normalized fields,
-- never arbitrary JSON, so the conflict audit cannot become a content-smuggle
-- channel. The canonical usage_event row remains untouched.
CREATE TABLE usage_event_revision_conflict (
    id                          UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    generation_id               UUID        NOT NULL,
    event_key                   TEXT        NOT NULL,
    source_revision             BIGINT      NOT NULL CHECK (source_revision > 0),
    canonical_payload_hash      TEXT        NOT NULL,
    candidate_payload_hash      TEXT        NOT NULL,
    candidate_source_state      TEXT        NOT NULL
                                             CHECK (candidate_source_state IN ('pending', 'countable', 'conflict', 'tombstoned')),
    candidate_event_at          TIMESTAMPTZ NOT NULL,
    candidate_model_raw         TEXT        NOT NULL CHECK (btrim(candidate_model_raw) <> ''),
    candidate_parser_version    TEXT        NOT NULL CHECK (btrim(candidate_parser_version) <> ''),
    candidate_taxonomy_version  TEXT        NOT NULL CHECK (btrim(candidate_taxonomy_version) <> ''),
    candidate_input_uncached    BIGINT      NOT NULL CHECK (candidate_input_uncached >= 0),
    candidate_cache_read        BIGINT      NOT NULL CHECK (candidate_cache_read >= 0),
    candidate_cache_write       BIGINT      NOT NULL CHECK (candidate_cache_write >= 0),
    candidate_output            BIGINT      NOT NULL CHECK (candidate_output >= 0),
    candidate_reasoning         BIGINT      NOT NULL CHECK (candidate_reasoning >= 0),
    detected_at                 TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at                 TIMESTAMPTZ,
    CONSTRAINT fk_usage_event_revision_conflict_generation
        FOREIGN KEY (generation_id) REFERENCES usage_generation(id) ON DELETE CASCADE,
    CONSTRAINT uq_usage_event_revision_conflict
        UNIQUE (generation_id, event_key, source_revision, candidate_payload_hash),
    CONSTRAINT ck_usage_event_revision_conflict_key
        CHECK (event_key ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_usage_event_revision_conflict_hashes
        CHECK (
            canonical_payload_hash ~ '^[0-9a-f]{64}$'
            AND candidate_payload_hash ~ '^[0-9a-f]{64}$'
            AND canonical_payload_hash <> candidate_payload_hash
        ),
    CONSTRAINT ck_usage_event_revision_conflict_reasoning
        CHECK (candidate_reasoning <= candidate_output)
);

CREATE INDEX idx_usage_event_revision_conflict_open
    ON usage_event_revision_conflict (generation_id, event_key)
    WHERE resolved_at IS NULL;

-- One canonical claim per event. Claims can precede events, so this table also
-- keys only to generation. Attribution dimensions are server snapshots and
-- intentionally have no FK: task/agent/runtime GC must not rewrite history.
CREATE TABLE usage_event_claim (
    generation_id          UUID        NOT NULL,
    event_key              TEXT        NOT NULL,
    claim_revision         BIGINT      NOT NULL CHECK (claim_revision > 0),
    task_id                UUID        NOT NULL,
    status                 TEXT        NOT NULL
                                        CHECK (status IN ('pending', 'active', 'released')),
    evidence_kind          TEXT        NOT NULL
                                        CHECK (evidence_kind IN ('claude', 'codex', 'terminal_snapshot')),
    evidence_hash          TEXT        NOT NULL,
    baseline_present       BOOLEAN     NOT NULL,
    unique_thread_pin      BOOLEAN     NOT NULL,
    after_baseline         BOOLEAN     NOT NULL,
    lineage_valid          BOOLEAN     NOT NULL DEFAULT true,
    owner_id_snapshot      UUID,
    agent_id_snapshot      UUID,
    project_id_snapshot    UUID,
    created_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT pk_usage_event_claim PRIMARY KEY (generation_id, event_key),
    CONSTRAINT fk_usage_event_claim_generation
        FOREIGN KEY (generation_id) REFERENCES usage_generation(id) ON DELETE CASCADE,
    CONSTRAINT ck_usage_event_claim_key
        CHECK (event_key ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_usage_event_claim_evidence_hash
        CHECK (evidence_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_usage_event_claim_active_evidence
        CHECK (
            status <> 'active'
            OR (
                baseline_present
                AND unique_thread_pin
                AND after_baseline
                AND lineage_valid
            )
        )
);

CREATE INDEX idx_usage_event_claim_task
    ON usage_event_claim (task_id, status);

CREATE TABLE usage_event_claim_conflict (
    id                      UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    generation_id           UUID        NOT NULL,
    event_key               TEXT        NOT NULL,
    canonical_task_id       UUID        NOT NULL,
    candidate_task_id       UUID        NOT NULL,
    candidate_claim_revision BIGINT     NOT NULL CHECK (candidate_claim_revision > 0),
    candidate_evidence_hash TEXT        NOT NULL,
    detected_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at             TIMESTAMPTZ,
    CONSTRAINT fk_usage_event_claim_conflict_generation
        FOREIGN KEY (generation_id) REFERENCES usage_generation(id) ON DELETE CASCADE,
    CONSTRAINT uq_usage_event_claim_conflict
        UNIQUE (generation_id, event_key, candidate_task_id, candidate_claim_revision),
    CONSTRAINT ck_usage_event_claim_conflict_key
        CHECK (event_key ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_usage_event_claim_conflict_hash
        CHECK (candidate_evidence_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_usage_event_claim_conflict_tasks
        CHECK (canonical_task_id <> candidate_task_id)
);

CREATE INDEX idx_usage_event_claim_conflict_open
    ON usage_event_claim_conflict (generation_id, event_key)
    WHERE resolved_at IS NULL;

CREATE TABLE usage_claim_transfer_audit (
    id                        UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    generation_id             UUID        NOT NULL,
    event_key                 TEXT        NOT NULL,
    old_task_id               UUID        NOT NULL,
    new_task_id               UUID        NOT NULL,
    expected_claim_revision   BIGINT      NOT NULL CHECK (expected_claim_revision > 0),
    expected_resolution_seq   BIGINT      NOT NULL CHECK (expected_resolution_seq >= 0),
    resulting_claim_revision  BIGINT      NOT NULL CHECK (resulting_claim_revision > expected_claim_revision),
    resulting_resolution_seq  BIGINT      NOT NULL CHECK (resulting_resolution_seq > expected_resolution_seq),
    reason                    TEXT        NOT NULL CHECK (btrim(reason) <> ''),
    transferred_by            UUID,
    transferred_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT fk_usage_claim_transfer_audit_generation
        FOREIGN KEY (generation_id) REFERENCES usage_generation(id) ON DELETE CASCADE,
    CONSTRAINT ck_usage_claim_transfer_audit_key
        CHECK (event_key ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_usage_claim_transfer_audit_tasks
        CHECK (old_task_id <> new_task_id)
);

CREATE INDEX idx_usage_claim_transfer_audit_event
    ON usage_claim_transfer_audit (generation_id, event_key, transferred_at DESC);

-- A scope's handover is written once, on a future UTC hour. Later migration
-- 124 uses it as the immutable internal v1/legacy_compat boundary.
CREATE OR REPLACE FUNCTION usage_v2_guard_handover()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    v_next_utc_hour TIMESTAMPTZ :=
        (date_trunc('hour', now() AT TIME ZONE 'UTC') + INTERVAL '1 hour') AT TIME ZONE 'UTC';
BEGIN
    IF TG_OP = 'UPDATE'
       AND OLD.handover_at IS NOT NULL
       AND NEW.handover_at IS DISTINCT FROM OLD.handover_at THEN
        RAISE EXCEPTION 'usage handover_at is immutable once set';
    END IF;

    IF NEW.handover_at IS NOT NULL
       AND (TG_OP = 'INSERT' OR OLD.handover_at IS NULL)
       AND NEW.handover_at < v_next_utc_hour THEN
        RAISE EXCEPTION 'usage handover_at must be a future UTC hour';
    END IF;

    IF NEW.handover_at IS NOT NULL AND NEW.source_set_hash IS NULL THEN
        RAISE EXCEPTION 'usage handover requires a complete source_set_hash';
    END IF;

    NEW.updated_at := now();
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_usage_v2_scope_handover_guard
BEFORE INSERT OR UPDATE OF handover_at, source_set_hash ON usage_accounting_scope
FOR EACH ROW EXECUTE FUNCTION usage_v2_guard_handover();

CREATE OR REPLACE FUNCTION usage_v2_guard_generation_state()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF OLD.status = 'revoked' AND NEW.status <> 'revoked' THEN
        RAISE EXCEPTION 'revoked usage generation cannot be reactivated';
    END IF;
    NEW.updated_at := now();
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_usage_v2_generation_state_guard
BEFORE UPDATE ON usage_generation
FOR EACH ROW EXECUTE FUNCTION usage_v2_guard_generation_state();

CREATE OR REPLACE FUNCTION usage_v2_guard_source_state()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF OLD.status = 'revoked' AND NEW.status <> 'revoked' THEN
        RAISE EXCEPTION 'revoked usage source cannot be reactivated';
    END IF;
    NEW.updated_at := now();
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_usage_v2_source_state_guard
BEFORE UPDATE ON usage_source_instance
FOR EACH ROW EXECUTE FUNCTION usage_v2_guard_source_state();

CREATE OR REPLACE FUNCTION usage_v2_guard_event_revision()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF EXISTS (
            SELECT 1 FROM usage_event_tombstone tombstone
             WHERE tombstone.generation_id = NEW.generation_id
               AND tombstone.event_key = NEW.event_key
        ) THEN
            RAISE EXCEPTION 'tombstoned usage event cannot be reinserted within its generation';
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.source_state = 'tombstoned' THEN
        RAISE EXCEPTION 'tombstoned usage event cannot be changed within its generation';
    END IF;
    IF NEW.source_revision <= OLD.source_revision THEN
        RAISE EXCEPTION 'usage source_revision must increase';
    END IF;

    IF OLD.source_state = 'pending'
       AND NEW.source_state NOT IN ('countable', 'conflict', 'tombstoned') THEN
        RAISE EXCEPTION 'invalid usage source_state transition: % -> %', OLD.source_state, NEW.source_state;
    ELSIF OLD.source_state = 'countable'
       AND NEW.source_state NOT IN ('countable', 'conflict', 'tombstoned') THEN
        RAISE EXCEPTION 'invalid usage source_state transition: % -> %', OLD.source_state, NEW.source_state;
    ELSIF OLD.source_state = 'conflict'
       AND NEW.source_state NOT IN ('countable', 'tombstoned') THEN
        RAISE EXCEPTION 'invalid usage source_state transition: % -> %', OLD.source_state, NEW.source_state;
    END IF;

    NEW.updated_at := now();
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_usage_v2_event_revision_guard
BEFORE INSERT OR UPDATE ON usage_event
FOR EACH ROW EXECUTE FUNCTION usage_v2_guard_event_revision();

CREATE OR REPLACE FUNCTION usage_v2_record_event_tombstone()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.source_state = 'tombstoned' THEN
        INSERT INTO usage_event_tombstone (
            generation_id, event_key, terminal_source_revision,
            terminal_payload_hash, tombstoned_at
        ) VALUES (
            NEW.generation_id, NEW.event_key, NEW.source_revision,
            NEW.payload_hash, now()
        )
        ON CONFLICT (generation_id, event_key) DO NOTHING;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_usage_v2_event_tombstone_record
AFTER INSERT OR UPDATE OF source_state ON usage_event
FOR EACH ROW EXECUTE FUNCTION usage_v2_record_event_tombstone();

CREATE OR REPLACE FUNCTION usage_v2_guard_resolution_seq()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF OLD.effective_state = 'tombstoned'
       AND NEW.effective_state <> 'tombstoned' THEN
        RAISE EXCEPTION 'tombstoned usage resolution cannot be reactivated';
    END IF;
    IF NEW.resolution_seq <> OLD.resolution_seq + 1 THEN
        RAISE EXCEPTION 'usage resolution_seq must advance by exactly one';
    END IF;
    NEW.updated_at := now();
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_usage_v2_resolution_seq_guard
BEFORE UPDATE ON usage_event_resolution
FOR EACH ROW EXECUTE FUNCTION usage_v2_guard_resolution_seq();

CREATE OR REPLACE FUNCTION usage_v2_guard_claim_revision()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.claim_revision <= OLD.claim_revision THEN
        RAISE EXCEPTION 'usage claim_revision must increase';
    END IF;
    NEW.updated_at := now();
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_usage_v2_claim_revision_guard
BEFORE UPDATE ON usage_event_claim
FOR EACH ROW EXECUTE FUNCTION usage_v2_guard_claim_revision();

-- All indexes above target tables created empty in this same migration.
-- CREATE INDEX CONCURRENTLY would add complexity and cannot share this
-- multi-statement atomic migration; there is no existing hot table to block.
