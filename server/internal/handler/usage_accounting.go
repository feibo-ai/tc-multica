package handler

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const recordedUsageSchemaVersion = 2

// The collector normally reports once per minute. Five missed reports are
// enough to stop presenting an old closed-hour snapshot as currently healthy,
// while leaving room for ordinary scheduling and network jitter.
const recordedUsageHealthFreshnessTTL = 5 * time.Minute

type RecordedUsageRow struct {
	Date                 string `json:"date"`
	RuntimeID            string `json:"runtime_id"`
	OwnerID              string `json:"owner_id"`
	AgentID              string `json:"agent_id"`
	Provider             string `json:"provider"`
	SourceKind           string `json:"source_kind"`
	Model                string `json:"model"`
	AccountingGeneration string `json:"accounting_generation"`
	Confidence           string `json:"confidence"`
	Coverage             string `json:"coverage"`
	InputTokens          int64  `json:"input_tokens"`
	CacheReadTokens      int64  `json:"cache_read_tokens"`
	CacheWriteTokens     int64  `json:"cache_write_tokens"`
	OutputTokens         int64  `json:"output_tokens"`
	ReasoningTokens      int64  `json:"reasoning_tokens"`
	EventCount           int64  `json:"event_count"`
	TaskCount            int64  `json:"task_count"`
}

type RecordedUsageHealth struct {
	State             string     `json:"state"`
	CoverageWatermark *time.Time `json:"coverage_watermark,omitempty"`
	UpdatedAt         *time.Time `json:"updated_at,omitempty"`
}

type RecordedUsageQuota struct {
	Status string `json:"status"`
	Reason string `json:"reason"`
}

type RecordedUsageResponse struct {
	SchemaVersion int                 `json:"schema_version"`
	Rows          []RecordedUsageRow  `json:"rows"`
	Health        RecordedUsageHealth `json:"health"`
	Quota         RecordedUsageQuota  `json:"quota"`
}

// GetRuntimeRecordedUsage exposes the selected recorded-usage projection and
// its independent accounting health. It does not switch production reads; the
// append-only selection view decides whether each hour is legacy, compat, or
// v2 while this endpoint remains safe for shadow diagnostics.
func (h *Handler) GetRuntimeRecordedUsage(w http.ResponseWriter, r *http.Request) {
	runtimeID := chi.URLParam(r, "runtimeId")
	runtimeUUID, ok := parseUUIDOrBadRequest(w, runtimeID, "runtime_id")
	if !ok {
		return
	}
	runtime, err := h.Queries.GetAgentRuntime(r.Context(), runtimeUUID)
	if err != nil {
		writeError(w, http.StatusNotFound, "runtime not found")
		return
	}
	if _, ok := h.requireWorkspaceMember(w, r, uuidToString(runtime.WorkspaceID), "runtime not found"); !ok {
		return
	}
	tz := h.resolveViewingTZ(r)
	since := parseSinceParamInTZ(r, 90, tz)
	response, err := h.listRecordedUsage(r.Context(), uuidToString(runtime.WorkspaceID), runtimeID, tz, since)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list recorded usage")
		return
	}
	writeJSON(w, http.StatusOK, response)
}

// GetDashboardRecordedUsage returns the same selected facts with owner and
// agent dimensions intact, so Users, Agents, and trend views share one explicit
// provider/source/model contract instead of inferring a provider from a model.
func (h *Handler) GetDashboardRecordedUsage(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	if _, ok := h.workspaceMember(w, r, workspaceID); !ok {
		return
	}
	tz := h.resolveViewingTZ(r)
	since := parseSinceParamInTZ(r, 90, tz)
	response, err := h.listRecordedUsage(r.Context(), workspaceID, "", tz, since)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list recorded usage")
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (h *Handler) listRecordedUsage(
	ctx context.Context,
	workspaceID string,
	runtimeID string,
	tz string,
	since pgtype.Timestamptz,
) (RecordedUsageResponse, error) {
	response := RecordedUsageResponse{
		SchemaVersion: recordedUsageSchemaVersion,
		Rows:          []RecordedUsageRow{},
		Health:        RecordedUsageHealth{State: "unconfigured"},
		Quota: RecordedUsageQuota{
			Status: "not_enabled",
			Reason: "provider quota tracking is planned separately from recorded usage",
		},
	}
	rows, err := h.DB.Query(ctx, `
		SELECT
			((selected.bucket_hour AT TIME ZONE $3)::date)::text,
			selected.runtime_id::text,
			COALESCE(selected.owner_id::text, ''),
			COALESCE(selected.agent_id::text, ''),
			selected.provider,
			selected.source_kind,
			selected.model,
			selected.accounting_generation,
			selected.confidence,
			selected.coverage,
			SUM(selected.input_uncached_tokens)::bigint,
			SUM(selected.cache_read_tokens)::bigint,
			SUM(selected.cache_write_tokens)::bigint,
			SUM(selected.output_tokens)::bigint,
			SUM(selected.reasoning_tokens)::bigint,
			SUM(selected.event_count)::bigint,
			SUM(selected.task_count)::bigint
		  FROM usage_selected_hourly selected
		 WHERE selected.workspace_id = $1
		   AND ($2 = '' OR selected.runtime_id::text = $2)
		   AND selected.bucket_hour >= $4
		 GROUP BY 1, 2, 3, 4, 5, 6, 7, 8, 9, 10
		 ORDER BY 1, 2, 5, 6, 7, 8`, workspaceID, runtimeID, tz, since.Time)
	if err != nil {
		return response, err
	}
	defer rows.Close()
	for rows.Next() {
		var row RecordedUsageRow
		if err := rows.Scan(
			&row.Date, &row.RuntimeID, &row.OwnerID, &row.AgentID, &row.Provider,
			&row.SourceKind, &row.Model, &row.AccountingGeneration, &row.Confidence,
			&row.Coverage, &row.InputTokens, &row.CacheReadTokens, &row.CacheWriteTokens,
			&row.OutputTokens, &row.ReasoningTokens, &row.EventCount, &row.TaskCount,
		); err != nil {
			return response, err
		}
		response.Rows = append(response.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return response, err
	}
	health, err := h.recordedUsageHealth(ctx, workspaceID, runtimeID, since.Time, len(response.Rows) == 0)
	if err != nil {
		return response, err
	}
	response.Health = health
	return response, nil
}

func (h *Handler) recordedUsageHealth(
	ctx context.Context,
	workspaceID string,
	runtimeID string,
	since time.Time,
	zeroUsage bool,
) (RecordedUsageHealth, error) {
	return h.recordedUsageHealthAt(ctx, workspaceID, runtimeID, since, zeroUsage, time.Now().UTC())
}

func (h *Handler) recordedUsageHealthAt(
	ctx context.Context,
	workspaceID string,
	runtimeID string,
	since time.Time,
	zeroUsage bool,
	now time.Time,
) (RecordedUsageHealth, error) {
	var configured bool
	if err := h.DB.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			  FROM usage_accounting_scope scope
			  JOIN usage_accounting_selection selection ON selection.scope_id = scope.id
			 WHERE scope.workspace_id = $1
			   AND ($2 = '' OR scope.runtime_id::text = $2)
		)`, workspaceID, runtimeID).Scan(&configured); err != nil {
		return RecordedUsageHealth{}, err
	}
	if !configured {
		return RecordedUsageHealth{State: "unconfigured"}, nil
	}
	var state string
	var watermark, updatedAt pgtype.Timestamptz
	err := h.DB.QueryRow(ctx, `
		SELECT
			COALESCE(CASE MIN(
				CASE health.coverage_state
					WHEN 'error' THEN 1
					WHEN 'partial' THEN 2
					WHEN 'stale' THEN 3
					WHEN 'unconfigured' THEN 4
					WHEN 'healthy' THEN 5
					ELSE 4
				END
			)
				WHEN 1 THEN 'error'
				WHEN 2 THEN 'partial'
				WHEN 3 THEN 'stale'
				WHEN 5 THEN 'healthy'
				ELSE 'unconfigured'
			END, 'unconfigured'),
			MIN(health.coverage_watermark),
			MAX(health.updated_at)
		  FROM usage_selected_hourly_health health
		  JOIN usage_accounting_scope scope ON scope.id = health.scope_id
		 WHERE scope.workspace_id = $1
		   AND ($2 = '' OR scope.runtime_id::text = $2)
		   AND health.bucket_hour >= date_trunc('hour', $3::timestamptz)`, workspaceID, runtimeID, since,
	).Scan(&state, &watermark, &updatedAt)
	if err != nil {
		return RecordedUsageHealth{}, err
	}
	// The hourly view is historical by design, so a row that was once healthy
	// remains healthy after its daemon stops. Overlay the active source-set
	// heartbeat and exclusive closed-through watermark at read time. Passing the
	// clock as a SQL parameter keeps the decision deterministic in tests and
	// consistent across every source in a dashboard request.
	if state == "healthy" {
		var stale bool
		closedThrough := now.UTC().Truncate(time.Hour)
		freshAfter := now.UTC().Add(-recordedUsageHealthFreshnessTTL)
		if err := h.DB.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				  FROM usage_accounting_scope scope
				  JOIN usage_accounting_generation generation
				    ON generation.scope_id = scope.id
				   AND generation.source_set_hash = scope.source_set_hash
				   AND generation.status = 'active'
				  JOIN usage_accounting_generation_member member
				    ON member.accounting_generation_id = generation.id
				  LEFT JOIN usage_source_coverage coverage
				    ON coverage.generation_id = member.source_generation_id
				   AND coverage.source_instance_id = member.source_instance_id
				 WHERE scope.workspace_id = $1
				   AND ($2 = '' OR scope.runtime_id::text = $2)
				   AND scope.handover_at < $3
				   AND (
					coverage.generation_id IS NULL
					OR coverage.closed_through IS NULL
					OR coverage.closed_through < $3
					OR coverage.last_observed_at IS NULL
					OR coverage.last_observed_at < $4
					OR coverage.updated_at < $4
				   )
			)`, workspaceID, runtimeID, closedThrough, freshAfter,
		).Scan(&stale); err != nil {
			return RecordedUsageHealth{}, err
		}
		if stale {
			state = "stale"
		}
	}
	if state == "healthy" && zeroUsage {
		state = "healthy_zero"
	}
	health := RecordedUsageHealth{State: state}
	if watermark.Valid {
		value := watermark.Time.UTC()
		health.CoverageWatermark = &value
	}
	if updatedAt.Valid {
		value := updatedAt.Time.UTC()
		health.UpdatedAt = &value
	}
	return health, nil
}
