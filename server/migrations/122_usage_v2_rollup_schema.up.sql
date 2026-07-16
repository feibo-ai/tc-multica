-- Derived storage for canonical usage v2.
--
-- usage_event remains the only token fact. contribution/hourly/compat rows
-- are replaceable projections and are rebuilt by migration 123's dirty
-- pipeline. Keeping v2 in fresh tables makes shadow deploys independent from
-- the current task_usage_hourly / ambient_usage_hourly production reads.

CREATE TABLE usage_event_contribution (
    generation_id          UUID        NOT NULL,
    event_key              TEXT        NOT NULL,
    resolution_seq         BIGINT      NOT NULL CHECK (resolution_seq >= 0),
    scope_id               UUID        NOT NULL,
    source_instance_id     UUID        NOT NULL,
    bucket_hour            TIMESTAMPTZ NOT NULL,
    workspace_id           UUID        NOT NULL,
    runtime_id             UUID        NOT NULL,
    provider               TEXT        NOT NULL CHECK (btrim(provider) <> ''),
    source_kind            TEXT        NOT NULL CHECK (source_kind IN ('ambient', 'task')),
    owner_id_snapshot      UUID,
    agent_id_snapshot      UUID,
    project_id_snapshot    UUID,
    task_id                UUID,
    model                  TEXT        NOT NULL CHECK (btrim(model) <> ''),
    accounting_confidence  TEXT        NOT NULL DEFAULT 'exact'
                                        CHECK (accounting_confidence IN ('exact', 'synthetic')),
    input_uncached_tokens  BIGINT      NOT NULL DEFAULT 0 CHECK (input_uncached_tokens >= 0),
    cache_read_tokens      BIGINT      NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
    cache_write_tokens     BIGINT      NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
    output_tokens          BIGINT      NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    reasoning_tokens       BIGINT      NOT NULL DEFAULT 0 CHECK (reasoning_tokens >= 0),
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT pk_usage_event_contribution PRIMARY KEY (generation_id, event_key),
    CONSTRAINT fk_usage_event_contribution_event
        FOREIGN KEY (generation_id, event_key)
        REFERENCES usage_event(generation_id, event_key) ON DELETE CASCADE,
    CONSTRAINT ck_usage_event_contribution_key
        CHECK (event_key ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_usage_event_contribution_utc_hour
        CHECK (
            (bucket_hour AT TIME ZONE 'UTC') =
            date_trunc('hour', bucket_hour AT TIME ZONE 'UTC')
        ),
    CONSTRAINT ck_usage_event_contribution_reasoning
        CHECK (reasoning_tokens <= output_tokens),
    CONSTRAINT ck_usage_event_contribution_attribution
        CHECK (
            (
                source_kind = 'ambient'
                AND task_id IS NULL
                AND agent_id_snapshot IS NULL
                AND project_id_snapshot IS NULL
            )
            OR
            (source_kind = 'task' AND task_id IS NOT NULL AND agent_id_snapshot IS NOT NULL)
        )
);

CREATE INDEX idx_usage_event_contribution_bucket
    ON usage_event_contribution (scope_id, bucket_hour, provider, model);
CREATE INDEX idx_usage_event_contribution_task
    ON usage_event_contribution (task_id)
    WHERE task_id IS NOT NULL;

-- Canonical v2 hourly projection. Source/generation remain in the key so the
-- shadow comparator can prove coverage per source/provider/model/day and an
-- outer accounting selection can pick exactly one generation.
CREATE TABLE usage_v2_hourly (
    bucket_hour            TIMESTAMPTZ NOT NULL,
    scope_id               UUID        NOT NULL,
    workspace_id           UUID        NOT NULL,
    runtime_id             UUID        NOT NULL,
    source_instance_id     UUID        NOT NULL,
    generation_id          UUID        NOT NULL,
    provider               TEXT        NOT NULL,
    source_kind            TEXT        NOT NULL CHECK (source_kind IN ('ambient', 'task')),
    owner_id_snapshot      UUID,
    agent_id_snapshot      UUID,
    project_id_snapshot    UUID,
    model                  TEXT        NOT NULL,
    accounting_confidence  TEXT        NOT NULL CHECK (accounting_confidence IN ('exact', 'synthetic')),
    input_uncached_tokens  BIGINT      NOT NULL DEFAULT 0 CHECK (input_uncached_tokens >= 0),
    cache_read_tokens      BIGINT      NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
    cache_write_tokens     BIGINT      NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
    output_tokens          BIGINT      NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    reasoning_tokens       BIGINT      NOT NULL DEFAULT 0 CHECK (reasoning_tokens >= 0),
    event_count            BIGINT      NOT NULL DEFAULT 0 CHECK (event_count >= 0),
    task_count             BIGINT      NOT NULL DEFAULT 0 CHECK (task_count >= 0),
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT fk_usage_v2_hourly_scope
        FOREIGN KEY (scope_id) REFERENCES usage_accounting_scope(id) ON DELETE CASCADE,
    CONSTRAINT fk_usage_v2_hourly_source
        FOREIGN KEY (source_instance_id) REFERENCES usage_source_instance(id) ON DELETE CASCADE,
    CONSTRAINT fk_usage_v2_hourly_generation
        FOREIGN KEY (generation_id) REFERENCES usage_generation(id) ON DELETE CASCADE,
    CONSTRAINT uq_usage_v2_hourly
        UNIQUE NULLS NOT DISTINCT (
            bucket_hour, scope_id, source_instance_id, generation_id,
            source_kind, owner_id_snapshot, agent_id_snapshot,
            project_id_snapshot, provider, model, accounting_confidence
        ),
    CONSTRAINT ck_usage_v2_hourly_utc_hour
        CHECK (
            (bucket_hour AT TIME ZONE 'UTC') =
            date_trunc('hour', bucket_hour AT TIME ZONE 'UTC')
        ),
    CONSTRAINT ck_usage_v2_hourly_reasoning
        CHECK (reasoning_tokens <= output_tokens)
);

CREATE INDEX idx_usage_v2_hourly_workspace_time
    ON usage_v2_hourly (workspace_id, bucket_hour DESC);
CREATE INDEX idx_usage_v2_hourly_runtime_time
    ON usage_v2_hourly (runtime_id, bucket_hour DESC);
CREATE INDEX idx_usage_v2_hourly_scope_generation_time
    ON usage_v2_hourly (scope_id, generation_id, bucket_hour DESC);
CREATE INDEX idx_usage_v2_hourly_owner_time
    ON usage_v2_hourly (workspace_id, owner_id_snapshot, bucket_hour DESC);
CREATE INDEX idx_usage_v2_hourly_agent_time
    ON usage_v2_hourly (workspace_id, agent_id_snapshot, bucket_hour DESC)
    WHERE agent_id_snapshot IS NOT NULL;

-- Dirty rows retain both old and new full rollup keys. This is what lets a
-- revision that changes event_at/model, or a claim transfer that changes task
-- dimensions, shrink the old bucket as well as grow the new one.
CREATE TABLE usage_v2_hourly_dirty (
    id                     UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    bucket_hour            TIMESTAMPTZ NOT NULL,
    scope_id               UUID        NOT NULL,
    workspace_id           UUID        NOT NULL,
    runtime_id             UUID        NOT NULL,
    source_instance_id     UUID        NOT NULL,
    generation_id          UUID        NOT NULL,
    provider               TEXT        NOT NULL,
    source_kind            TEXT        NOT NULL CHECK (source_kind IN ('ambient', 'task')),
    owner_id_snapshot      UUID,
    agent_id_snapshot      UUID,
    project_id_snapshot    UUID,
    model                  TEXT        NOT NULL,
    accounting_confidence  TEXT        NOT NULL CHECK (accounting_confidence IN ('exact', 'synthetic')),
    enqueued_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT fk_usage_v2_hourly_dirty_scope
        FOREIGN KEY (scope_id) REFERENCES usage_accounting_scope(id) ON DELETE CASCADE,
    CONSTRAINT uq_usage_v2_hourly_dirty
        UNIQUE NULLS NOT DISTINCT (
            bucket_hour, scope_id, source_instance_id, generation_id,
            source_kind, owner_id_snapshot, agent_id_snapshot,
            project_id_snapshot, provider, model, accounting_confidence
        )
);

CREATE INDEX idx_usage_v2_hourly_dirty_enqueued
    ON usage_v2_hourly_dirty (enqueued_at);

-- Server-side legacy-compatible projection. It deliberately drops
-- source_instance/generation from the key and re-aggregates the same canonical
-- contributions into the old task/ambient dimensions. It is not a second
-- upload or token fact.
CREATE TABLE usage_legacy_compat_hourly (
    bucket_hour            TIMESTAMPTZ NOT NULL,
    scope_id               UUID        NOT NULL,
    workspace_id           UUID        NOT NULL,
    runtime_id             UUID        NOT NULL,
    provider               TEXT        NOT NULL,
    source_kind            TEXT        NOT NULL CHECK (source_kind IN ('ambient', 'task')),
    owner_id_snapshot      UUID,
    agent_id_snapshot      UUID,
    project_id_snapshot    UUID,
    model                  TEXT        NOT NULL,
    accounting_confidence  TEXT        NOT NULL CHECK (accounting_confidence IN ('exact', 'synthetic')),
    compat_version         SMALLINT    NOT NULL DEFAULT 1 CHECK (compat_version > 0),
    input_uncached_tokens  BIGINT      NOT NULL DEFAULT 0 CHECK (input_uncached_tokens >= 0),
    cache_read_tokens      BIGINT      NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
    cache_write_tokens     BIGINT      NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
    output_tokens          BIGINT      NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    reasoning_tokens       BIGINT      NOT NULL DEFAULT 0 CHECK (reasoning_tokens >= 0),
    event_count            BIGINT      NOT NULL DEFAULT 0 CHECK (event_count >= 0),
    task_count             BIGINT      NOT NULL DEFAULT 0 CHECK (task_count >= 0),
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT fk_usage_legacy_compat_hourly_scope
        FOREIGN KEY (scope_id) REFERENCES usage_accounting_scope(id) ON DELETE CASCADE,
    CONSTRAINT uq_usage_legacy_compat_hourly
        UNIQUE NULLS NOT DISTINCT (
            bucket_hour, scope_id, source_kind, owner_id_snapshot,
            agent_id_snapshot, project_id_snapshot, provider, model,
            accounting_confidence, compat_version
        ),
    CONSTRAINT ck_usage_legacy_compat_hourly_utc_hour
        CHECK (
            (bucket_hour AT TIME ZONE 'UTC') =
            date_trunc('hour', bucket_hour AT TIME ZONE 'UTC')
        ),
    CONSTRAINT ck_usage_legacy_compat_hourly_reasoning
        CHECK (reasoning_tokens <= output_tokens)
);

CREATE INDEX idx_usage_legacy_compat_workspace_time
    ON usage_legacy_compat_hourly (workspace_id, bucket_hour DESC);
CREATE INDEX idx_usage_legacy_compat_runtime_time
    ON usage_legacy_compat_hourly (runtime_id, bucket_hour DESC);
CREATE INDEX idx_usage_legacy_compat_scope_time
    ON usage_legacy_compat_hourly (scope_id, bucket_hour DESC);

-- closed_through is an exclusive UTC-hour watermark: every bucket whose upper
-- bound is <= closed_through is locally closed for this source/generation.
CREATE TABLE usage_source_coverage (
    generation_id          UUID        PRIMARY KEY,
    source_instance_id     UUID        NOT NULL,
    coverage_start_at      TIMESTAMPTZ,
    closed_through         TIMESTAMPTZ,
    health_state           TEXT        NOT NULL DEFAULT 'unconfigured'
                                        CHECK (health_state IN ('healthy', 'stale', 'partial', 'unconfigured', 'error')),
    reason_code            TEXT        NOT NULL DEFAULT '',
    last_observed_at       TIMESTAMPTZ,
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT fk_usage_source_coverage_generation
        FOREIGN KEY (generation_id, source_instance_id)
        REFERENCES usage_generation(id, source_instance_id) ON DELETE CASCADE,
    CONSTRAINT ck_usage_source_coverage_start_utc_hour
        CHECK (
            coverage_start_at IS NULL
            OR (coverage_start_at AT TIME ZONE 'UTC') =
               date_trunc('hour', coverage_start_at AT TIME ZONE 'UTC')
        ),
    CONSTRAINT ck_usage_source_coverage_closed_utc_hour
        CHECK (
            closed_through IS NULL
            OR (closed_through AT TIME ZONE 'UTC') =
               date_trunc('hour', closed_through AT TIME ZONE 'UTC')
        ),
    CONSTRAINT ck_usage_source_coverage_window
        CHECK (
            coverage_start_at IS NULL
            OR closed_through IS NULL
            OR coverage_start_at <= closed_through
        )
);

CREATE INDEX idx_usage_source_coverage_source
    ON usage_source_coverage (source_instance_id, closed_through);

CREATE TABLE usage_legacy_compat_coverage (
    scope_id            UUID        NOT NULL,
    bucket_hour         TIMESTAMPTZ NOT NULL,
    source_set_hash     TEXT,
    coverage_state      TEXT        NOT NULL
                                    CHECK (coverage_state IN ('complete', 'partial', 'error', 'unconfigured')),
    coverage_watermark  TIMESTAMPTZ,
    compat_version      SMALLINT    NOT NULL DEFAULT 1 CHECK (compat_version > 0),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT pk_usage_legacy_compat_coverage PRIMARY KEY (scope_id, bucket_hour),
    CONSTRAINT fk_usage_legacy_compat_coverage_scope
        FOREIGN KEY (scope_id) REFERENCES usage_accounting_scope(id) ON DELETE CASCADE,
    CONSTRAINT ck_usage_legacy_compat_coverage_hash
        CHECK (source_set_hash IS NULL OR source_set_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_usage_legacy_compat_coverage_utc_hour
        CHECK (
            (bucket_hour AT TIME ZONE 'UTC') =
            date_trunc('hour', bucket_hour AT TIME ZONE 'UTC')
        ),
    CONSTRAINT ck_usage_legacy_compat_coverage_watermark_utc_hour
        CHECK (
            coverage_watermark IS NULL
            OR (coverage_watermark AT TIME ZONE 'UTC') =
               date_trunc('hour', coverage_watermark AT TIME ZONE 'UTC')
        ),
    CONSTRAINT ck_usage_legacy_compat_coverage_complete
        CHECK (coverage_state <> 'complete' OR coverage_watermark >= bucket_hour + INTERVAL '1 hour')
);

CREATE INDEX idx_usage_legacy_compat_coverage_state
    ON usage_legacy_compat_coverage (scope_id, coverage_state, bucket_hour DESC);

CREATE TABLE usage_v2_rollup_state (
    id                    SMALLINT    PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    last_run_started_at   TIMESTAMPTZ,
    last_run_finished_at  TIMESTAMPTZ,
    last_run_rows         BIGINT      NOT NULL DEFAULT 0,
    last_error            TEXT
);
INSERT INTO usage_v2_rollup_state (id) VALUES (1) ON CONFLICT DO NOTHING;

-- All indexes above target tables created empty in this same migration.
-- Building them normally is both faster and safer than CONCURRENTLY here;
-- CONCURRENTLY is reserved for later indexes on populated hot tables.
