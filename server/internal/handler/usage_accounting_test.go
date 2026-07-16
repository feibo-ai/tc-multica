package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/usageingest"
)

func TestRuntimeRecordedUsageReturnsExplicitDimensionsAndQuotaNamespace(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	runtimeID := createUsageV2Runtime(t, ctx, "codex")
	bucket := time.Now().UTC().Add(-time.Hour).Truncate(time.Hour)
	if _, err := testPool.Exec(ctx, `
		INSERT INTO ambient_usage_hourly (
			bucket_hour, workspace_id, runtime_id, provider, model,
			input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, event_count
		) VALUES ($1, $2, $3, 'codex', 'gpt-5.4', 11, 7, 3, 0, 1)`,
		bucket, testWorkspaceID, runtimeID,
	); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(ctx, `DELETE FROM ambient_usage_hourly WHERE runtime_id = $1`, runtimeID) })

	req := withURLParam(newRequest(http.MethodGet, "/api/runtimes/"+runtimeID+"/usage/recorded?days=7&tz=UTC", nil), "runtimeId", runtimeID)
	response := httptest.NewRecorder()
	testHandler.GetRuntimeRecordedUsage(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var payload RecordedUsageResponse
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.SchemaVersion != 2 || len(payload.Rows) != 1 {
		t.Fatalf("recorded usage response=%+v", payload)
	}
	row := payload.Rows[0]
	if row.RuntimeID != runtimeID || row.Provider != "codex" || row.SourceKind != "ambient" || row.Model != "gpt-5.4" {
		t.Fatalf("explicit dimensions missing: %+v", row)
	}
	if row.AccountingGeneration != "legacy_v1" || row.Confidence != "legacy_unverified" || row.Coverage != "legacy_unverified" {
		t.Fatalf("legacy accounting metadata missing: %+v", row)
	}
	if row.InputTokens != 11 || row.CacheReadTokens != 3 || row.OutputTokens != 7 || row.ReasoningTokens != 0 {
		t.Fatalf("token buckets=%+v", row)
	}
	if payload.Health.State != "unconfigured" {
		t.Fatalf("health=%+v", payload.Health)
	}
	if payload.Quota.Status != "not_enabled" || payload.Quota.Reason == "" {
		t.Fatalf("quota namespace=%+v", payload.Quota)
	}
}

func TestRuntimeRecordedUsageRejectsMalformedRuntimeID(t *testing.T) {
	req := withURLParam(newRequest(http.MethodGet, "/api/runtimes/not-a-uuid/usage/recorded", nil), "runtimeId", "not-a-uuid")
	response := httptest.NewRecorder()
	testHandler.GetRuntimeRecordedUsage(response, req)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestDashboardRecordedUsageQueriesAllWorkspaceRuntimes(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	runtimeID := createUsageV2Runtime(t, ctx, "claude")
	bucket := time.Now().UTC().Add(-time.Hour).Truncate(time.Hour)
	if _, err := testPool.Exec(ctx, `
		INSERT INTO ambient_usage_hourly (
			bucket_hour, workspace_id, runtime_id, provider, model,
			input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, event_count
		) VALUES ($1, $2, $3, 'claude', 'claude-sonnet-4-6', 13, 5, 2, 1, 1)`,
		bucket, testWorkspaceID, runtimeID,
	); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(ctx, `DELETE FROM ambient_usage_hourly WHERE runtime_id = $1`, runtimeID) })

	req := newRequest(http.MethodGet, "/api/dashboard/usage/recorded?days=7&tz=UTC", nil)
	response := httptest.NewRecorder()
	testHandler.GetDashboardRecordedUsage(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var payload RecordedUsageResponse
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Rows) != 1 || payload.Rows[0].RuntimeID != runtimeID || payload.Rows[0].Provider != "claude" {
		t.Fatalf("dashboard recorded usage=%+v", payload)
	}
}

func TestRuntimeRecordedUsageConfiguredWithoutCoverageIsUnconfigured(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	runtimeID := createUsageV2Runtime(t, ctx, "claude")
	registerUsageV2TestSource(t, runtimeID, usageV2TestRegistration())
	req := withURLParam(newRequest(http.MethodGet, "/api/runtimes/"+runtimeID+"/usage/recorded?days=7&tz=UTC", nil), "runtimeId", runtimeID)
	response := httptest.NewRecorder()
	testHandler.GetRuntimeRecordedUsage(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var payload RecordedUsageResponse
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Health.State != "unconfigured" {
		t.Fatalf("health=%+v", payload.Health)
	}
}

func TestRecordedUsageHealthExpiresHeartbeatAndRequiresLatestClosedHour(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	runtimeID := createUsageV2Runtime(t, ctx, "claude")
	currentHour := time.Now().UTC().Truncate(time.Hour)
	requestedHandover := currentHour.Add(2 * time.Hour)
	registration := usageV2TestRegistration()
	registration.RequestedHandoverAt = &requestedHandover
	registerUsageV2TestSource(t, runtimeID, registration)
	handover := requestedHandover
	closedThrough := handover.Add(2 * time.Hour)
	observedAt := closedThrough.Add(10 * time.Minute)
	coverage := usageingest.CoverageRequest{
		Registration: registration, CoverageStartAt: &handover,
		ClosedThrough: &closedThrough, HealthState: "healthy", LastObservedAt: &observedAt,
		FromHour: handover, ToHour: closedThrough,
	}
	w := callUsageV2Handler(t, runtimeID, "/usage-v2/coverage", coverage, testHandler.ReportUsageV2Coverage)
	if w.Code != http.StatusOK {
		t.Fatalf("coverage status=%d body=%s", w.Code, w.Body.String())
	}
	if _, err := testPool.Exec(ctx, `
		UPDATE usage_source_coverage
		   SET last_observed_at = $2, updated_at = $2
		 WHERE generation_id = $1`, registration.GenerationID, observedAt,
	); err != nil {
		t.Fatal(err)
	}

	assertState := func(now time.Time, want string) {
		t.Helper()
		health, err := testHandler.recordedUsageHealthAt(ctx, testWorkspaceID, runtimeID, handover, true, now)
		if err != nil {
			t.Fatal(err)
		}
		if health.State != want {
			t.Fatalf("now=%s health=%+v want=%s", now, health, want)
		}
	}
	freshCheckAt := observedAt.Add(recordedUsageHealthFreshnessTTL - time.Second)
	assertState(freshCheckAt, "healthy_zero")
	if _, err := testPool.Exec(ctx, `
		UPDATE usage_source_coverage
		   SET last_observed_at = $2, updated_at = $3
		 WHERE generation_id = $1`, registration.GenerationID, observedAt, observedAt.Add(-time.Minute),
	); err != nil {
		t.Fatal(err)
	}
	assertState(freshCheckAt, "stale")
	if _, err := testPool.Exec(ctx, `
		UPDATE usage_source_coverage
		   SET last_observed_at = $2, updated_at = $3
		 WHERE generation_id = $1`, registration.GenerationID, observedAt.Add(-time.Minute), observedAt,
	); err != nil {
		t.Fatal(err)
	}
	assertState(freshCheckAt, "stale")
	if _, err := testPool.Exec(ctx, `
		UPDATE usage_source_coverage
		   SET last_observed_at = $2, updated_at = $2
		 WHERE generation_id = $1`, registration.GenerationID, observedAt,
	); err != nil {
		t.Fatal(err)
	}
	assertState(observedAt.Add(recordedUsageHealthFreshnessTTL+time.Second), "stale")

	closureCheckAt := closedThrough.Add(time.Hour + time.Minute)
	if _, err := testPool.Exec(ctx, `
		UPDATE usage_source_coverage
		   SET last_observed_at = $2, updated_at = $2
		 WHERE generation_id = $1`, registration.GenerationID, closureCheckAt,
	); err != nil {
		t.Fatal(err)
	}
	assertState(closureCheckAt, "stale")
}
