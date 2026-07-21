package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/multica-ai/multica/server/internal/cli"
)

// Collector is a pluggable source of ambient (task-less) token usage: the local
// CLI sessions a user runs directly, never dispatched through agent_task_queue
// and so invisible to every task-based report today.
//
// Adding a new CLI (e.g. Codex) is a drop-in: implement Collector in a new file
// and append it to defaultAmbientCollectors. The loop, the wire type
// (AmbientUsageEntry), the endpoint, and the server rollup are all untouched —
// the whole point of the framework (completion criterion "pluggable").
//
// Scan MUST be pure with respect to persistence: it reads new usage since
// prevState — its own opaque, serialized watermark, nil/empty on first run —
// and returns the entries plus the nextState to persist. The loop commits
// nextState only AFTER a successful upload, so a failed post is retried from the
// same watermark. The daemon side is best-effort by design; the server's
// composite-key ON CONFLICT is the authoritative dedup, so a re-send is always
// a safe no-op.
type Collector interface {
	// Source is the adapter id stamped on every entry (e.g. "claude"). It also
	// selects which runtime provider the usage is attributed to.
	Source() string
	Scan(ctx context.Context, prevState json.RawMessage) (entries []AmbientUsageEntry, nextState json.RawMessage, err error)
}

// ambientBackfillVersion is the schema version of the one-time historical
// backfill. It is stamped on each collector state once that state's backfill
// pass has run. A state whose BackfillVersion is below this constant triggers a
// single windowed backfill on the next scan — which covers BOTH a brand-new
// daemon (empty state) AND an already-seeded daemon upgrading into this version
// (forward-only watermark present, BackfillVersion 0). Bumping the constant
// re-runs the backfill fleet-wide without anyone deleting state files.
// Version 2 is the full-history backfill generation (zero cutoff via the
// backfill-all flag): the bump makes every already-seeded daemon run the
// backfill pass once more.
const ambientBackfillVersion = 2

// defaultAmbientCollectors is the registry of active collectors. New() assigns
// it to d.collectorsFn; runAmbientUsage goes through that field so tests can
// substitute a deterministic fake.
func (d *Daemon) defaultAmbientCollectors() []Collector {
	return []Collector{
		newClaudeCollector(d.logger, d.cfg.AmbientBackfillDays, d.cfg.AmbientBackfillAll),
		newCodexCollector(d.logger, d.cfg.AmbientBackfillDays, d.cfg.AmbientBackfillAll),
	}
}

// collectorStore is the on-disk { source -> opaque collector state }, persisted
// next to the daemon identity so the forward-only watermark survives a bounce.
type collectorStore struct {
	Collectors map[string]json.RawMessage `json:"collectors"`
}

func (d *Daemon) ambientStatePath() (string, error) {
	dir, err := cli.ProfileDir(d.cfg.Profile)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "ambient-usage-state.json"), nil
}

func (d *Daemon) loadCollectorStore() collectorStore {
	empty := collectorStore{Collectors: map[string]json.RawMessage{}}
	path, err := d.ambientStatePath()
	if err != nil {
		return empty
	}
	data, err := os.ReadFile(path)
	if err != nil {
		// Missing/unreadable → empty state. First run seeds forward-only.
		return empty
	}
	var store collectorStore
	if err := json.Unmarshal(data, &store); err != nil || store.Collectors == nil {
		return empty
	}
	return store
}

func (d *Daemon) saveCollectorStore(store collectorStore) {
	path, err := d.ambientStatePath()
	if err != nil {
		return
	}
	data, err := json.Marshal(store)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		d.logger.Warn("ambient-usage: mkdir state dir failed", "error", err)
		return
	}
	// Temp + rename so a crash mid-write can't leave a half-written watermark
	// that loses the whole map (which would re-seed and silently drop history).
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		d.logger.Warn("ambient-usage: write state failed", "error", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		d.logger.Warn("ambient-usage: rename state failed", "error", err)
	}
}

// selectAmbientRuntime applies the same explicit-or-single-workspace rule as
// v2 even when an old server only supports the legacy endpoint. Ambiguity must
// pause collection instead of silently choosing the lexicographically smallest
// runtime and leaking machine-global usage into an unrelated workspace.
func (d *Daemon) selectAmbientRuntime(source string) string {
	if runtimeID, _, _, err := d.usageV2Runtime(source); err == nil {
		return runtimeID
	}
	// Unit fixtures predating workspaceState populate runtimeIndex directly.
	// Preserve that isolated single-runtime shape without weakening production
	// ambiguity handling (real registered runtimes always belong to workspaces).
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.workspaces) != 0 {
		return ""
	}
	var only string
	for id, rt := range d.runtimeIndex {
		if rt.Provider == source {
			if only != "" {
				return ""
			}
			only = id
		}
	}
	return only
}

// ambientUsageLoop periodically scans local CLI transcripts for token usage
// from sessions never dispatched as tasks, and reports it per-runtime. Mirrors
// gcLoop: a short startup delay (let registration settle so a runtime exists to
// attribute to), then a fixed-interval tick.
func (d *Daemon) ambientUsageLoop(ctx context.Context) {
	if !d.cfg.AmbientUsageEnabled {
		d.logger.Info("ambient-usage: disabled")
		return
	}
	d.logger.Info("ambient-usage: started", "interval", d.cfg.AmbientUsageInterval)

	if err := sleepWithContext(ctx, 30*time.Second); err != nil {
		return
	}
	d.runAmbientUsage(ctx)

	ticker := time.NewTicker(d.cfg.AmbientUsageInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.runAmbientUsage(ctx)
		}
	}
}

// runAmbientUsage performs one scan+report cycle per collector. State is
// committed only after a successful upload, so a transient post failure is
// retried from the same watermark next tick (lossless, best-effort).
func (d *Daemon) runAmbientUsage(ctx context.Context) {
	d.usageAccountingMu.Lock()
	defer d.usageAccountingMu.Unlock()
	d.runAmbientUsageLocked(ctx, "")
}

// runAmbientUsageLocked performs a scan while usageAccountingMu is held. When
// onlyProvider is non-empty it is the synchronous final legacy flush used by a
// task that starts at or after U; unrelated provider watermarks are untouched.
func (d *Daemon) runAmbientUsageLocked(ctx context.Context, onlyProvider string) {
	store := d.loadCollectorStore()
	changed := false

collectorLoop:
	for _, c := range d.collectorsFn() {
		if onlyProvider != "" && c.Source() != onlyProvider {
			continue
		}
		if !d.shouldCollectLegacyUsage(c.Source()) {
			// Capability is either still unknown or this provider has crossed
			// its v2 handover. Do not advance the v1 watermark in either case:
			// an old server can resume legacy collection without a gap, while a
			// v2 server never receives both representations of the same hour.
			continue
		}
		target := d.selectAmbientRuntime(c.Source())
		if target == "" {
			// Nothing to attribute to yet — skip without advancing the
			// watermark so nothing is lost; retry once a runtime registers.
			continue
		}

		entries, next, err := c.Scan(ctx, store.Collectors[c.Source()])
		if err != nil {
			d.logger.Warn("ambient-usage: scan failed", "source", c.Source(), "error", err)
			continue
		}

		uploadEntries := entries
		if cutoff, ok := d.legacyUsageHandoverCutoff(c.Source(), time.Now().UTC()); ok {
			uploadEntries = make([]AmbientUsageEntry, 0, len(entries))
			for _, entry := range entries {
				eventAt, err := time.Parse(time.RFC3339Nano, entry.EventAt)
				if err != nil {
					d.logger.Warn("ambient-usage: invalid event time during handover", "source", c.Source(), "error", err)
					continue collectorLoop
				}
				if eventAt.UTC().Before(cutoff) {
					uploadEntries = append(uploadEntries, entry)
				}
			}
		}

		if len(uploadEntries) > 0 {
			if err := d.client.ReportRuntimeUsage(ctx, target, uploadEntries); err != nil {
				d.logger.Warn("ambient-usage: report failed",
					"source", c.Source(), "runtime_id", target, "count", len(uploadEntries), "error", err)
				continue // do not commit; retry from the same watermark next tick
			}
			d.logger.Info("ambient-usage: reported",
				"source", c.Source(), "runtime_id", target, "count", len(uploadEntries))
		}

		store.Collectors[c.Source()] = next
		changed = true
		// The first successful legacy scan at/after U is the final flush for
		// the half-open legacy interval. Only after it succeeds may the v2
		// pipeline start, which closes the sub-minute gap between the last
		// pre-U ticker and the exact handover boundary.
		d.markLegacyUsageFinalized(c.Source(), time.Now().UTC())
	}

	if changed {
		d.saveCollectorStore(store)
	}
}

func (d *Daemon) legacyUsageHandoverCutoff(provider string, now time.Time) (time.Time, bool) {
	d.usageV2Mu.RLock()
	mode := d.usageV2Modes[provider]
	d.usageV2Mu.RUnlock()
	if !mode.known || !mode.supported || mode.handoverAt.IsZero() || now.Before(mode.handoverAt) {
		return time.Time{}, false
	}
	return mode.handoverAt, true
}
