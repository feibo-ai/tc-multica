package scheduler

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// Stable audit names. The SQL functions hold their own advisory lock, so
	// duplicate app instances and an operator-triggered run converge safely.
	JobNameRollupUsageV2    = "rollup_usage_v2_dirty"
	JobNameRetentionUsageV2 = "prune_usage_v2_data"
)

// UsageV2RollupJob drains the durable replacement queue. It deliberately uses
// latest-only scheduling: dirty rows are never expired, and the handler keeps
// draining them in bounded SQL batches on every tick.
func UsageV2RollupJob(pool *pgxpool.Pool) JobSpec {
	return JobSpec{
		Name:              JobNameRollupUsageV2,
		Cadence:           time.Minute,
		ScheduleDelay:     0,
		CatchUpMode:       CatchUpLatestOnly,
		CatchUpWindow:     24 * time.Hour,
		RunTimeout:        4 * time.Minute,
		StaleTimeout:      5 * time.Minute,
		HeartbeatInterval: 30 * time.Second,
		AllowStaleReentry: true,
		MaxAttempts:       3,
		RetryBackoff:      []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute},
		Scopes:            StaticScopes(ScopeGlobal),
		Handler:           makeUsageV2RollupHandler(pool),
	}
}

func makeUsageV2RollupHandler(pool *pgxpool.Pool) Handler {
	return func(ctx context.Context, in HandlerInput) (HandlerResult, error) {
		var backlogBefore int64
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM usage_v2_hourly_dirty`).Scan(&backlogBefore); err != nil {
			return HandlerResult{}, fmt.Errorf("read usage v2 dirty backlog: %w", err)
		}

		var rows int64
		if err := pool.QueryRow(ctx, `SELECT rollup_usage_v2_dirty()`).Scan(&rows); err != nil {
			return HandlerResult{}, fmt.Errorf("rollup_usage_v2_dirty: %w", err)
		}

		var backlogAfter int64
		var lastError *string
		if err := pool.QueryRow(ctx, `
			SELECT (SELECT COUNT(*) FROM usage_v2_hourly_dirty), last_error
			  FROM usage_v2_rollup_state
			 WHERE id = 1`).Scan(&backlogAfter, &lastError); err != nil {
			return HandlerResult{}, fmt.Errorf("read usage v2 rollup state: %w", err)
		}
		if in.Heartbeat != nil {
			_ = in.Heartbeat(ctx)
		}
		result := map[string]any{
			"advisory_lock_id": 4248,
			"backlog_before":   backlogBefore,
			"backlog_after":    backlogAfter,
		}
		if lastError != nil && *lastError != "" {
			result["last_error"] = *lastError
		}
		return HandlerResult{RowsAffected: rows, Result: result}, nil
	}
}

// UsageV2RetentionJob applies the approved 90-day raw and 400-day rollup
// windows once per day. Dirty replacement rows are intentionally outside this
// function and therefore have no age-based deletion path.
func UsageV2RetentionJob(pool *pgxpool.Pool) JobSpec {
	return JobSpec{
		Name:              JobNameRetentionUsageV2,
		Cadence:           24 * time.Hour,
		ScheduleDelay:     15 * time.Minute,
		CatchUpMode:       CatchUpLatestOnly,
		CatchUpWindow:     7 * 24 * time.Hour,
		RunTimeout:        25 * time.Minute,
		StaleTimeout:      30 * time.Minute,
		HeartbeatInterval: 30 * time.Second,
		AllowStaleReentry: true,
		MaxAttempts:       3,
		RetryBackoff:      []time.Duration{5 * time.Minute, 15 * time.Minute, time.Hour},
		Scopes:            StaticScopes(ScopeGlobal),
		Handler:           makeUsageV2RetentionHandler(pool),
	}
}

func makeUsageV2RetentionHandler(pool *pgxpool.Pool) Handler {
	return func(ctx context.Context, in HandlerInput) (HandlerResult, error) {
		var rawRows, rollupRows int64
		if err := pool.QueryRow(ctx, `
			SELECT raw_rows, rollup_rows
			  FROM prune_usage_v2_data(INTERVAL '90 days', INTERVAL '400 days')`,
		).Scan(&rawRows, &rollupRows); err != nil {
			return HandlerResult{}, fmt.Errorf("prune_usage_v2_data: %w", err)
		}
		if in.Heartbeat != nil {
			_ = in.Heartbeat(ctx)
		}
		return HandlerResult{
			RowsAffected: rawRows + rollupRows,
			Result: map[string]any{
				"raw_rows":         rawRows,
				"rollup_rows":      rollupRows,
				"raw_retention":    "90 days",
				"rollup_retention": "400 days",
			},
		}, nil
	}
}
