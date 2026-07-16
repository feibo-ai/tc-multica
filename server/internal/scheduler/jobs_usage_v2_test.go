package scheduler

import (
	"testing"
	"time"
)

func TestUsageV2JobSpecsAreValidAndKeepDirtyBacklogLive(t *testing.T) {
	rollup := UsageV2RollupJob(nil)
	if err := rollup.validate(); err != nil {
		t.Fatalf("rollup spec: %v", err)
	}
	if rollup.Name != JobNameRollupUsageV2 || rollup.Cadence != time.Minute || rollup.CatchUpMode != CatchUpLatestOnly {
		t.Fatalf("unexpected rollup spec: %+v", rollup)
	}

	retention := UsageV2RetentionJob(nil)
	if err := retention.validate(); err != nil {
		t.Fatalf("retention spec: %v", err)
	}
	if retention.Name != JobNameRetentionUsageV2 || retention.Cadence != 24*time.Hour {
		t.Fatalf("unexpected retention spec: %+v", retention)
	}
}
