package usageledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestPruneAckedRawAfterThirtyDaysKeepsOutboxAndTerminalMarker(t *testing.T) {
	ctx := context.Background()
	store, _, sourceID, generationID := newAssignedStore(t)
	defer store.Close()
	collectedAt := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return collectedAt }
	taskID := testUUID("retention-task")
	if created, err := store.RecordTaskCapture(ctx, TaskCapture{
		TaskID:           taskID,
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		Provider:         "codex",
		Mode:             "transcript",
		StartedAt:        collectedAt,
		BaselineHash:     testHash("retention-baseline"),
		Baseline:         json.RawMessage(`{"checkpoint":1}`),
	}); err != nil || !created {
		t.Fatalf("RecordTaskCapture created=%v err=%v", created, err)
	}
	terminalKey := testEventKey("retention-terminal")
	if _, err := store.CommitScan(ctx, ScanCommit{
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		FileID:           "terminal-file",
		Cursor:           json.RawMessage(`{"offset":1}`),
		Events: []LocalEvent{{
			EventKey: terminalKey, SourceRevision: 1, PayloadHash: testHash("terminal"),
			SourceState: "tombstoned", EventAt: collectedAt,
			Payload: json.RawMessage(`{"state":"tombstoned"}`),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if created, err := store.RecordClaim(ctx, Claim{
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		EventKey:         terminalKey,
		TaskID:           taskID,
		ClaimRevision:    1,
		State:            "pending",
		EvidenceKind:     "codex",
		EvidenceHash:     testHash("retention-evidence"),
		Evidence:         json.RawMessage(`{"checkpoint":1}`),
	}); err != nil || !created {
		t.Fatalf("RecordClaim created=%v err=%v", created, err)
	}
	unackedKey := testEventKey("retention-unacked")
	if _, err := store.CommitScan(ctx, ScanCommit{
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		FileID:           "unacked-file",
		Cursor:           json.RawMessage(`{"offset":1}`),
		Events: []LocalEvent{{
			EventKey: unackedKey, SourceRevision: 1, PayloadHash: testHash("unacked"),
			SourceState: "countable", EventAt: collectedAt,
			Payload: json.RawMessage(`{"state":"countable"}`),
		}},
	}); err != nil {
		t.Fatal(err)
	}

	items, err := store.ListDueOutbox(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.EventKey == unackedKey {
			continue
		}
		if err := store.CompleteOutbox(ctx, item.ID, OutcomeAccepted, nil); err != nil {
			t.Fatalf("CompleteOutbox kind=%s: %v", item.Kind, err)
		}
	}

	store.now = func() time.Time { return collectedAt.Add(31 * 24 * time.Hour) }
	result, err := store.PruneAckedRaw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Events != 1 || result.Claims != 1 || result.TaskCaptures != 1 {
		t.Fatalf("retention result=%+v", result)
	}
	assertRowCount(t, store, "usage_events", 1)
	assertRowCount(t, store, "usage_event_tombstones", 1)
	assertRowCount(t, store, "claims", 0)
	assertRowCount(t, store, "task_captures", 0)
	assertRowCount(t, store, "outbox", 1)

	replayResult, err := store.CommitScan(ctx, ScanCommit{
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		FileID:           "terminal-file",
		Cursor:           json.RawMessage(`{"offset":2}`),
		Events: []LocalEvent{{
			EventKey: terminalKey, SourceRevision: 99, PayloadHash: testHash("resurrection"),
			SourceState: "countable", EventAt: store.now(),
			Payload: json.RawMessage(`{"state":"countable"}`),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if replayResult.Terminal != 1 {
		t.Fatalf("replay result=%+v, want terminal", replayResult)
	}
	assertRowCount(t, store, "outbox", 1)
}

func TestCapacityGatePausesCollectionButAllowsDrainAndSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	store, path, sourceID, generationID := newAssignedStore(t)
	_, err := store.CommitScan(ctx, ScanCommit{
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		FileID:           "capacity-file",
		Cursor:           json.RawMessage(`{"offset":1}`),
		Events: []LocalEvent{{
			EventKey: testEventKey("capacity-1"), SourceRevision: 1, PayloadHash: testHash("capacity-1"),
			SourceState: "countable", EventAt: time.Now().UTC(), Payload: json.RawMessage(`{"usage":1}`),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = OpenWithOptions(ctx, path, OpenOptions{MaxBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	health, err := store.CollectionHealth()
	if err != nil {
		t.Fatal(err)
	}
	if health.State != CollectionPausedCapacity || health.Reason != "ledger_capacity_reached" || health.LedgerBytes < 1 {
		t.Fatalf("capacity health=%+v", health)
	}
	_, err = store.CommitScan(ctx, ScanCommit{
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		FileID:           "capacity-file",
		Cursor:           json.RawMessage(`{"offset":2}`),
	})
	if !errors.Is(err, ErrLedgerCapacity) {
		t.Fatalf("CommitScan error=%v, want ErrLedgerCapacity", err)
	}
	cursor, err := store.Cursor(ctx, sourceID, "capacity-file")
	if err != nil {
		t.Fatal(err)
	}
	if string(cursor) != `{"offset":1}` {
		t.Fatalf("capacity pause advanced cursor to %s", cursor)
	}
	items, err := store.ListDueOutbox(ctx, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("ListDueOutbox items=%+v err=%v", items, err)
	}
	if err := store.CompleteOutbox(ctx, items[0].ID, OutcomeAccepted, nil); err != nil {
		t.Fatalf("drain while paused: %v", err)
	}
	assertRowCount(t, store, "outbox", 0)
}

func TestSecurePurgeReturnsRevokedGenerationAndDeletesLedgerAndSecret(t *testing.T) {
	ctx := context.Background()
	store, path, sourceID, generationID := newAssignedStore(t)
	purgeAt := time.Date(2026, 7, 15, 9, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return purgeAt }
	secretPath := filepath.Join(filepath.Dir(filepath.Dir(path)), "machine", "installation.secret")
	if _, err := LoadOrCreateInstallationSecret(secretPath); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitScan(ctx, ScanCommit{
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		FileID:           "purge-file",
		Cursor:           json.RawMessage(`{"offset":1}`),
		Events: []LocalEvent{{
			EventKey: testEventKey("purge-event"), SourceRevision: 1, PayloadHash: testHash("purge-event"),
			SourceState: "countable", EventAt: purgeAt,
			Payload: json.RawMessage(`{"sensitive":"local-only"}`),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	tombstones, err := store.SecurePurge(ctx, secretPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(tombstones) != 1 || tombstones[0].SourceInstanceID != sourceID ||
		tombstones[0].GenerationID != generationID || !tombstones[0].RevokedAt.Equal(purgeAt) {
		t.Fatalf("purge tombstones=%+v", tombstones)
	}
	for _, purgedPath := range []string{path, path + "-wal", path + "-shm", secretPath} {
		if _, err := os.Lstat(purgedPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("purged path %s still exists or stat failed: %v", purgedPath, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close after SecurePurge: %v", err)
	}
}

func TestLedgerCommittedTransactionSurvivesProcessCrash(t *testing.T) {
	if os.Getenv("MULTICA_USAGE_LEDGER_CRASH_HELPER") == "1" {
		runLedgerCrashHelper(t)
		os.Exit(0)
	}
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "usage", "ledger.sqlite")
	sourceID := testUUID("crash-source")
	generationID := testUUID("crash-generation")
	command := exec.Command(os.Args[0], "-test.run=^TestLedgerCommittedTransactionSurvivesProcessCrash$")
	command.Env = append(os.Environ(),
		"MULTICA_USAGE_LEDGER_CRASH_HELPER=1",
		"MULTICA_USAGE_LEDGER_CRASH_PATH="+path,
		"MULTICA_USAGE_LEDGER_CRASH_SOURCE="+sourceID,
		"MULTICA_USAGE_LEDGER_CRASH_GENERATION="+generationID,
	)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("crash helper: %v\n%s", err, output)
	}
	store, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen after process crash: %v", err)
	}
	defer store.Close()
	cursor, err := store.Cursor(ctx, sourceID, "crash-file")
	if err != nil || string(cursor) != `{"offset":1}` {
		t.Fatalf("cursor after crash=%s err=%v", cursor, err)
	}
	items, err := store.ListDueOutbox(ctx, 10)
	if err != nil || len(items) != 1 || items[0].EventKey != testEventKey("crash-event") {
		t.Fatalf("outbox after crash=%+v err=%v", items, err)
	}
}

func runLedgerCrashHelper(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	path := os.Getenv("MULTICA_USAGE_LEDGER_CRASH_PATH")
	sourceID := os.Getenv("MULTICA_USAGE_LEDGER_CRASH_SOURCE")
	generationID := os.Getenv("MULTICA_USAGE_LEDGER_CRASH_GENERATION")
	store, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterSource(ctx, SourceRegistration{
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		Provider:         "codex",
		SourceKind:       "codex_home",
		PathFingerprint:  "crash-fingerprint",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.AssignWorkspace(ctx, sourceID, "", []string{"workspace"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitScan(ctx, ScanCommit{
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		FileID:           "crash-file",
		Cursor:           json.RawMessage(`{"offset":1}`),
		Events: []LocalEvent{{
			EventKey: testEventKey("crash-event"), SourceRevision: 1, PayloadHash: testHash("crash-event"),
			SourceState: "countable", EventAt: time.Now().UTC(), Payload: json.RawMessage(`{"usage":1}`),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	// Intentionally skip Store.Close: os.Exit simulates a process crash after
	// the FULL-synchronous WAL transaction has committed.
}

func TestOpenMigratesV1LedgerAndBackfillsTerminalMarker(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "usage")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "ledger.sqlite")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`PRAGMA foreign_keys = ON`,
		`CREATE TABLE usage_sources (source_instance_id TEXT PRIMARY KEY)`,
		`CREATE TABLE usage_generations (
			generation_id TEXT PRIMARY KEY, source_instance_id TEXT NOT NULL,
			UNIQUE (generation_id, source_instance_id)
		)`,
		`CREATE TABLE usage_events (
			generation_id TEXT NOT NULL, event_key TEXT NOT NULL, source_revision INTEGER NOT NULL,
			source_state TEXT NOT NULL, updated_at INTEGER NOT NULL
		)`,
		`CREATE TABLE task_captures (
			task_id TEXT PRIMARY KEY, source_instance_id TEXT NOT NULL, generation_id TEXT NOT NULL,
			provider TEXT NOT NULL, mode TEXT NOT NULL, started_at INTEGER NOT NULL,
			baseline_hash TEXT NOT NULL, baseline_json BLOB NOT NULL,
			created_at INTEGER NOT NULL
		)`,
		`CREATE TABLE claims (generation_id TEXT NOT NULL)`,
		`CREATE TABLE dead_letter (
			id INTEGER PRIMARY KEY, outbox_id INTEGER NOT NULL, kind TEXT NOT NULL,
			dedupe_key TEXT NOT NULL, source_instance_id TEXT NOT NULL, generation_id TEXT NOT NULL,
			event_key TEXT NOT NULL, source_revision INTEGER NOT NULL, payload_json BLOB NOT NULL,
			attempts INTEGER NOT NULL, reason TEXT NOT NULL, receipt_json BLOB NOT NULL,
			created_at INTEGER NOT NULL, moved_at INTEGER NOT NULL
		)`,
		`INSERT INTO usage_sources VALUES ('source')`,
		`INSERT INTO usage_generations VALUES ('generation', 'source')`,
		`INSERT INTO usage_events VALUES ('generation', 'event', 4, 'tombstoned', 1234)`,
		`PRAGMA user_version = 1`,
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("Open v1 ledger: %v", err)
	}
	defer store.Close()
	var version, terminalRevision int
	if err := store.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `
		SELECT source_revision FROM usage_event_tombstones
		WHERE generation_id = 'generation' AND event_key = 'event'`).Scan(&terminalRevision); err != nil {
		t.Fatal(err)
	}
	if version != ledgerSchemaVersion || terminalRevision != 4 {
		t.Fatalf("migration version=%d terminal_revision=%d", version, terminalRevision)
	}
}
