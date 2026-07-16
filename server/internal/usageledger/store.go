package usageledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

const (
	ledgerSchemaVersion        = 4
	defaultMaxDeliveryAttempts = 20
	defaultMaxDeliveryAge      = 7 * 24 * time.Hour
	defaultMaxLedgerBytes      = int64(1 << 30)
)

var (
	ErrNeedsAssignment    = errors.New("usage source needs workspace assignment")
	ErrRevisionConflict   = errors.New("same source revision has different payload hash")
	ErrInvalidTransition  = errors.New("invalid usage event state transition")
	ErrSourceRevoked      = errors.New("usage source generation is revoked")
	ErrCaptureConflict    = errors.New("task capture already exists with different baseline")
	ErrClaimConflict      = errors.New("same claim revision has different evidence")
	ErrUnsupportedSchema  = errors.New("usage ledger schema is newer than this binary")
	ErrSourceIdentity     = errors.New("usage source identity is immutable")
	ErrGenerationIdentity = errors.New("usage generation belongs to a different source")
	ErrLedgerCapacity     = errors.New("usage ledger capacity reached; collection is paused")
)

type Store struct {
	db       *sql.DB
	path     string
	now      func() time.Time
	maxBytes int64
}

type OpenOptions struct {
	// MaxBytes is the fail-closed collection threshold for ledger.sqlite,
	// its WAL and SHM files. Zero uses the production default of 1 GiB.
	MaxBytes int64
}

type SourceRegistration struct {
	SourceInstanceID string
	GenerationID     string
	Provider         string
	SourceKind       string
	PathFingerprint  string
}

// ResolveOrRegisterSource returns the stable opaque identity for a local
// canonical root, creating a random source and active generation when the
// keyed path fingerprint has not been seen before. Keeping this lookup in the
// ledger avoids a second identity registry that could survive SecurePurge and
// accidentally resurrect a purged generation.
func (s *Store) ResolveOrRegisterSource(
	ctx context.Context,
	provider, sourceKind, pathFingerprint string,
) (SourceRegistration, error) {
	var registration SourceRegistration
	if err := s.EnsureCollectable(); err != nil {
		return registration, err
	}
	if strings.TrimSpace(provider) == "" || strings.TrimSpace(sourceKind) == "" || strings.TrimSpace(pathFingerprint) == "" {
		return registration, errors.New("provider, source kind, and path fingerprint are required")
	}
	if err := validateWireHash("path_fingerprint", pathFingerprint); err != nil {
		return registration, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return registration, fmt.Errorf("begin source identity resolution: %w", err)
	}
	defer tx.Rollback()

	registration.Provider = provider
	registration.SourceKind = sourceKind
	registration.PathFingerprint = pathFingerprint
	var existingProvider, existingKind string
	err = tx.QueryRowContext(ctx, `
		SELECT source_instance_id, provider, source_kind
		FROM usage_sources WHERE path_fingerprint = ?`, pathFingerprint,
	).Scan(&registration.SourceInstanceID, &existingProvider, &existingKind)
	if errors.Is(err, sql.ErrNoRows) {
		registration.SourceInstanceID = NewSourceInstanceID()
		now := s.now().UTC().UnixMilli()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO usage_sources (
				source_instance_id, provider, source_kind, path_fingerprint,
				assignment_state, created_at, updated_at
			) VALUES (?, ?, ?, ?, 'needs_assignment', ?, ?)`,
			registration.SourceInstanceID, provider, sourceKind, pathFingerprint, now, now,
		); err != nil {
			return SourceRegistration{}, fmt.Errorf("create usage source identity: %w", err)
		}
	} else if err != nil {
		return SourceRegistration{}, fmt.Errorf("resolve usage source identity: %w", err)
	} else if existingProvider != provider || existingKind != sourceKind {
		return SourceRegistration{}, fmt.Errorf("%w: path_fingerprint=%s", ErrSourceIdentity, pathFingerprint)
	}

	err = tx.QueryRowContext(ctx, `
		SELECT generation_id FROM usage_generations
		WHERE source_instance_id = ? AND state = 'active'`, registration.SourceInstanceID,
	).Scan(&registration.GenerationID)
	if errors.Is(err, sql.ErrNoRows) {
		registration.GenerationID = NewGenerationID()
		now := s.now().UTC().UnixMilli()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO usage_generations (
				generation_id, source_instance_id, state, created_at, updated_at
			) VALUES (?, ?, 'active', ?, ?)`,
			registration.GenerationID, registration.SourceInstanceID, now, now,
		); err != nil {
			return SourceRegistration{}, fmt.Errorf("create usage generation identity: %w", err)
		}
	} else if err != nil {
		return SourceRegistration{}, fmt.Errorf("resolve active usage generation: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return SourceRegistration{}, fmt.Errorf("commit source identity resolution: %w", err)
	}
	if err := s.secureFiles(); err != nil {
		return SourceRegistration{}, err
	}
	return registration, nil
}

type LocalEvent struct {
	EventKey       string
	SourceRevision int64
	PayloadHash    string
	SourceState    string
	EventAt        time.Time
	Payload        json.RawMessage
}

type ScanCommit struct {
	SourceInstanceID string
	GenerationID     string
	FileID           string
	Cursor           json.RawMessage
	Events           []LocalEvent
	CodexOrdinals    map[string]int
}

type ConflictRepairCommit struct {
	ScanCommit
	OriginalOutboxID int64
	Receipt          json.RawMessage
}

type ScanResult struct {
	Accepted  int
	Duplicate int
	Stale     int
	Terminal  int
}

type OutboxItem struct {
	ID               int64
	Kind             string
	DedupeKey        string
	SourceInstanceID string
	GenerationID     string
	EventKey         string
	SourceRevision   int64
	Payload          json.RawMessage
	Attempts         int
	CreatedAt        time.Time
	NextAttemptAt    time.Time
}

type DeliveryOutcome string

const (
	OutcomeAccepted           DeliveryOutcome = "accepted"
	OutcomeDuplicate          DeliveryOutcome = "duplicate"
	OutcomeStale              DeliveryOutcome = "stale"
	OutcomeClaimConflict      DeliveryOutcome = "claim_conflict"
	OutcomeRevisionConflict   DeliveryOutcome = "revision_conflict"
	OutcomeServerIncompatible DeliveryOutcome = "server_incompatible"
)

type DeliveryBacklog struct {
	Pending     int
	DeadLetters int
}

func Open(ctx context.Context, path string) (*Store, error) {
	return OpenWithOptions(ctx, path, OpenOptions{})
}

func OpenWithOptions(ctx context.Context, path string, options OpenOptions) (*Store, error) {
	if options.MaxBytes < 0 {
		return nil, errors.New("usage ledger max bytes cannot be negative")
	}
	if options.MaxBytes == 0 {
		options.MaxBytes = defaultMaxLedgerBytes
	}
	if err := ensurePrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	if err := ensurePrivateRegularFile(path); err != nil {
		return nil, err
	}

	dsn := (&url.URL{Scheme: "file", Path: path}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open usage ledger: %w", err)
	}
	db.SetMaxOpenConns(1)
	store := &Store{db: db, path: path, now: time.Now, maxBytes: options.MaxBytes}
	if err := store.rejectFutureSchema(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := store.configure(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := store.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := store.secureFiles(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

func (s *Store) rejectFutureSchema(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("read usage ledger schema version: %w", err)
	}
	if version > ledgerSchemaVersion {
		return fmt.Errorf("%w: database=%d binary=%d", ErrUnsupportedSchema, version, ledgerSchemaVersion)
	}
	return nil
}

func ensurePrivateRegularFile(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		file, createErr := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if createErr != nil {
			return fmt.Errorf("create usage ledger: %w", createErr)
		}
		return file.Close()
	}
	if err != nil {
		return fmt.Errorf("inspect usage ledger: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s", ErrSymlink, path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("usage ledger is not a regular file: %s", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%w: %s mode=%04o", ErrInsecurePermissions, path, info.Mode().Perm())
	}
	return nil
}

func (s *Store) configure(ctx context.Context) error {
	statements := []string{
		"PRAGMA foreign_keys = ON",
		"PRAGMA journal_mode = WAL",
		"PRAGMA synchronous = FULL",
		"PRAGMA busy_timeout = 5000",
	}
	for _, statement := range statements {
		if _, err := s.db.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("configure usage ledger (%s): %w", statement, err)
		}
	}
	return nil
}

func (s *Store) migrate(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("read usage ledger schema version: %w", err)
	}
	if version == ledgerSchemaVersion {
		return nil
	}
	if version == 1 {
		if err := s.migrateV1ToV2(ctx); err != nil {
			return err
		}
		version = 2
	}
	if version == 2 {
		if err := s.migrateV2ToV3(ctx); err != nil {
			return err
		}
		version = 3
	}
	if version == 3 {
		return s.migrateV3ToV4(ctx)
	}
	if version != 0 {
		return fmt.Errorf("unsupported usage ledger schema upgrade: database=%d binary=%d", version, ledgerSchemaVersion)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin usage ledger migration: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, ledgerSchema); err != nil {
		return fmt.Errorf("migrate usage ledger: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit usage ledger migration: %w", err)
	}
	return nil
}

func (s *Store) migrateV1ToV2(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin usage ledger v2 migration: %w", err)
	}
	defer tx.Rollback()
	for _, statement := range []string{
		`ALTER TABLE usage_events ADD COLUMN acked_at INTEGER`,
		`ALTER TABLE task_captures ADD COLUMN acked_at INTEGER`,
		`ALTER TABLE claims ADD COLUMN acked_at INTEGER`,
		`CREATE TABLE usage_event_tombstones (
			generation_id TEXT NOT NULL,
			event_key TEXT NOT NULL,
			source_revision INTEGER NOT NULL CHECK (source_revision > 0),
			tombstoned_at INTEGER NOT NULL,
			PRIMARY KEY (generation_id, event_key),
			CONSTRAINT usage_event_tombstones_generation_fk
				FOREIGN KEY (generation_id) REFERENCES usage_generations(generation_id) ON DELETE CASCADE
		)`,
		`INSERT INTO usage_event_tombstones (generation_id, event_key, source_revision, tombstoned_at)
		 SELECT generation_id, event_key, source_revision, updated_at
		 FROM usage_events WHERE source_state = 'tombstoned'`,
		`PRAGMA user_version = 2`,
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("migrate usage ledger v1 to v2: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit usage ledger v2 migration: %w", err)
	}
	return nil
}

func (s *Store) migrateV2ToV3(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin usage ledger v3 migration: %w", err)
	}
	defer tx.Rollback()
	var hasResolvedAt int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM pragma_table_info('dead_letter') WHERE name = 'resolved_at'`,
	).Scan(&hasResolvedAt); err != nil {
		return fmt.Errorf("inspect usage ledger v3 dead letter schema: %w", err)
	}
	if hasResolvedAt == 0 {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE dead_letter ADD COLUMN resolved_at INTEGER`); err != nil {
			return fmt.Errorf("migrate usage ledger v3 dead letters: %w", err)
		}
	}
	for _, statement := range []string{
		`CREATE TABLE task_captures_v3 (
			task_id TEXT NOT NULL,
			source_instance_id TEXT NOT NULL,
			generation_id TEXT NOT NULL,
			provider TEXT NOT NULL,
			mode TEXT NOT NULL CHECK (mode IN ('transcript', 'terminal_snapshot')),
			started_at INTEGER NOT NULL,
			baseline_hash TEXT NOT NULL,
			baseline_json BLOB NOT NULL CHECK (json_valid(baseline_json)),
			created_at INTEGER NOT NULL,
			acked_at INTEGER,
			PRIMARY KEY (generation_id, task_id),
			CONSTRAINT task_captures_v3_source_fk
				FOREIGN KEY (source_instance_id) REFERENCES usage_sources(source_instance_id) ON DELETE CASCADE,
			CONSTRAINT task_captures_v3_generation_fk
				FOREIGN KEY (generation_id, source_instance_id)
				REFERENCES usage_generations(generation_id, source_instance_id) ON DELETE CASCADE
		)`,
		`INSERT INTO task_captures_v3 (
			task_id, source_instance_id, generation_id, provider, mode, started_at,
			baseline_hash, baseline_json, created_at, acked_at
		) SELECT task_id, source_instance_id, generation_id, provider, mode, started_at,
			baseline_hash, baseline_json, created_at, acked_at FROM task_captures`,
		`DROP TABLE task_captures`,
		`ALTER TABLE task_captures_v3 RENAME TO task_captures`,
		`PRAGMA user_version = 3`,
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("migrate usage ledger v2 to v3: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit usage ledger v3 migration: %w", err)
	}
	return nil
}

func (s *Store) migrateV3ToV4(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin usage ledger v4 migration: %w", err)
	}
	defer tx.Rollback()
	for _, statement := range []string{
		`CREATE TABLE delivery_terminal (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			outbox_id INTEGER NOT NULL UNIQUE,
			kind TEXT NOT NULL,
			dedupe_key TEXT NOT NULL,
			source_instance_id TEXT NOT NULL,
			generation_id TEXT NOT NULL,
			event_key TEXT NOT NULL,
			source_revision INTEGER NOT NULL,
			payload_json BLOB NOT NULL CHECK (json_valid(payload_json)),
			attempts INTEGER NOT NULL,
			reason TEXT NOT NULL,
			receipt_json BLOB NOT NULL CHECK (json_valid(receipt_json)),
			created_at INTEGER NOT NULL,
			terminal_at INTEGER NOT NULL
		)`,
		`CREATE TABLE task_accounting_gap (
			source_instance_id TEXT NOT NULL,
			generation_id TEXT NOT NULL,
			task_id TEXT NOT NULL,
			provider TEXT NOT NULL,
			reason TEXT NOT NULL,
			detail_json BLOB NOT NULL CHECK (json_valid(detail_json)),
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			resolved_at INTEGER,
			PRIMARY KEY (generation_id, task_id, reason),
			CONSTRAINT task_accounting_gap_generation_fk
				FOREIGN KEY (generation_id, source_instance_id)
				REFERENCES usage_generations(generation_id, source_instance_id) ON DELETE CASCADE
		)`,
		`CREATE INDEX task_accounting_gap_unresolved_idx
			ON task_accounting_gap(source_instance_id, generation_id, resolved_at, created_at)`,
		`PRAGMA user_version = 4`,
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("migrate usage ledger v3 to v4: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit usage ledger v4 migration: %w", err)
	}
	return nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	if err := s.secureFiles(); err != nil {
		_ = s.db.Close()
		return err
	}
	return s.db.Close()
}

func (s *Store) RegisterSource(ctx context.Context, registration SourceRegistration) error {
	if err := s.EnsureCollectable(); err != nil {
		return err
	}
	if err := validateRegistration(registration); err != nil {
		return err
	}
	now := s.now().UTC().UnixMilli()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin source registration: %w", err)
	}
	defer tx.Rollback()
	var existingProvider, existingKind, existingFingerprint string
	err = tx.QueryRowContext(ctx, `
		SELECT provider, source_kind, path_fingerprint
		FROM usage_sources WHERE source_instance_id = ?`, registration.SourceInstanceID,
	).Scan(&existingProvider, &existingKind, &existingFingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO usage_sources (
				source_instance_id, provider, source_kind, path_fingerprint,
				assignment_state, created_at, updated_at
			) VALUES (?, ?, ?, ?, 'needs_assignment', ?, ?)`,
			registration.SourceInstanceID, registration.Provider, registration.SourceKind,
			registration.PathFingerprint, now, now,
		); err != nil {
			return fmt.Errorf("register usage source: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("load usage source identity: %w", err)
	} else if existingProvider != registration.Provider ||
		existingKind != registration.SourceKind || existingFingerprint != registration.PathFingerprint {
		return fmt.Errorf("%w: source_instance_id=%s", ErrSourceIdentity, registration.SourceInstanceID)
	}
	var generationSourceID string
	err = tx.QueryRowContext(ctx, `
		SELECT source_instance_id FROM usage_generations WHERE generation_id = ?`, registration.GenerationID,
	).Scan(&generationSourceID)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO usage_generations (
				generation_id, source_instance_id, state, created_at, updated_at
			) VALUES (?, ?, 'active', ?, ?)`,
			registration.GenerationID, registration.SourceInstanceID, now, now,
		); err != nil {
			return fmt.Errorf("register usage generation: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("load usage generation identity: %w", err)
	} else if generationSourceID != registration.SourceInstanceID {
		return fmt.Errorf("%w: generation_id=%s", ErrGenerationIdentity, registration.GenerationID)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit source registration: %w", err)
	}
	return s.secureFiles()
}

func validateRegistration(registration SourceRegistration) error {
	if _, err := uuid.Parse(registration.SourceInstanceID); err != nil {
		return fmt.Errorf("invalid source instance id: %w", err)
	}
	if _, err := uuid.Parse(registration.GenerationID); err != nil {
		return fmt.Errorf("invalid generation id: %w", err)
	}
	if strings.TrimSpace(registration.Provider) == "" || strings.TrimSpace(registration.SourceKind) == "" {
		return errors.New("provider and source kind are required")
	}
	if strings.TrimSpace(registration.PathFingerprint) == "" {
		return errors.New("path fingerprint is required")
	}
	return nil
}

// AssignWorkspace fails closed: implicit assignment is only allowed when
// there is exactly one candidate, and an explicit choice must still be one
// of the currently-authorized candidates.
func (s *Store) AssignWorkspace(ctx context.Context, sourceInstanceID, explicit string, candidates []string) error {
	wanted := strings.TrimSpace(explicit)
	state := "needs_assignment"
	if wanted == "" && len(candidates) == 1 {
		wanted = candidates[0]
	}
	if wanted != "" {
		for _, candidate := range candidates {
			if candidate == wanted {
				state = "assigned"
				break
			}
		}
	}
	now := s.now().UTC().UnixMilli()
	result, err := s.db.ExecContext(ctx, `
		UPDATE usage_sources
		SET workspace_id = CASE WHEN ? = 'assigned' THEN ? ELSE NULL END,
			assignment_state = ?, updated_at = ?
		WHERE source_instance_id = ?`, state, wanted, state, now, sourceInstanceID)
	if err != nil {
		return fmt.Errorf("assign usage source workspace: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("inspect workspace assignment: %w", err)
	} else if affected == 0 {
		return sql.ErrNoRows
	}
	if state != "assigned" {
		return ErrNeedsAssignment
	}
	return nil
}

// CommitScan atomically persists producer revisions, the durable outbox and
// the collector cursor. Any invalid event rolls back the entire scan, so a
// restart reparses the same bytes instead of silently skipping usage.
func (s *Store) CommitScan(ctx context.Context, commit ScanCommit) (ScanResult, error) {
	var result ScanResult
	if err := s.EnsureCollectable(); err != nil {
		return result, err
	}
	if len(commit.Cursor) == 0 || !json.Valid(commit.Cursor) {
		return result, errors.New("collector cursor must be valid JSON")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return result, fmt.Errorf("begin scan commit: %w", err)
	}
	defer tx.Rollback()
	if err := ensureUploadReady(ctx, tx, commit.SourceInstanceID, commit.GenerationID); err != nil {
		return result, err
	}
	for _, event := range commit.Events {
		outcome, err := commitEvent(ctx, tx, commit, event, s.now().UTC())
		if err != nil {
			return ScanResult{}, err
		}
		switch outcome {
		case "accepted":
			result.Accepted++
		case "duplicate":
			result.Duplicate++
		case "stale":
			result.Stale++
		case "terminal":
			result.Terminal++
		}
	}
	if err := commitCodexOrdinals(ctx, tx, commit.SourceInstanceID, commit.GenerationID, commit.CodexOrdinals); err != nil {
		return ScanResult{}, err
	}
	now := s.now().UTC().UnixMilli()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO collector_files (source_instance_id, file_id, cursor_json, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(source_instance_id, file_id) DO UPDATE SET
			cursor_json = excluded.cursor_json,
			updated_at = excluded.updated_at`,
		commit.SourceInstanceID, commit.FileID, []byte(commit.Cursor), now,
	); err != nil {
		return ScanResult{}, fmt.Errorf("persist collector cursor: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return ScanResult{}, fmt.Errorf("commit usage scan: %w", err)
	}
	if err := s.secureFiles(); err != nil {
		return ScanResult{}, err
	}
	return result, nil
}

// CommitConflictRepair atomically acknowledges the conflicted delivery into
// the audit dead letter, advances the producer revision with the server's CAS
// evidence, enqueues that repair, and advances the collector cursor. A crash
// therefore cannot strand either the old conflict or its higher-revision fix.
func (s *Store) CommitConflictRepair(ctx context.Context, repair ConflictRepairCommit) error {
	if err := s.EnsureCollectable(); err != nil {
		return err
	}
	if repair.OriginalOutboxID <= 0 || len(repair.Events) != 1 || len(repair.Cursor) == 0 || !json.Valid(repair.Cursor) || !json.Valid(repair.Receipt) {
		return errors.New("conflict repair requires one event, cursor, outbox id, and receipt")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin conflict repair: %w", err)
	}
	defer tx.Rollback()
	if err := ensureUploadReady(ctx, tx, repair.SourceInstanceID, repair.GenerationID); err != nil {
		return err
	}
	outcome, err := commitEvent(ctx, tx, repair.ScanCommit, repair.Events[0], s.now().UTC())
	if err != nil {
		return err
	}
	if outcome != "accepted" {
		return fmt.Errorf("conflict repair local outcome %q", outcome)
	}
	if err := moveToDeadLetterTx(ctx, tx, repair.OriginalOutboxID, string(OutcomeRevisionConflict), repair.Receipt, s.now().UTC()); err != nil {
		return err
	}
	now := s.now().UTC().UnixMilli()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO collector_files (source_instance_id, file_id, cursor_json, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(source_instance_id, file_id) DO UPDATE SET
			cursor_json = excluded.cursor_json,
			updated_at = excluded.updated_at`,
		repair.SourceInstanceID, repair.FileID, []byte(repair.Cursor), now,
	); err != nil {
		return fmt.Errorf("persist conflict repair cursor: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit conflict repair: %w", err)
	}
	return s.secureFiles()
}

func commitCodexOrdinals(
	ctx context.Context,
	tx *sql.Tx,
	sourceInstanceID, generationID string,
	assignments map[string]int,
) error {
	for checkpointKey, ordinal := range assignments {
		separator := strings.LastIndex(checkpointKey, "\x00")
		if separator <= 0 || separator == len(checkpointKey)-1 || ordinal < 0 {
			return fmt.Errorf("invalid codex ordinal assignment")
		}
		ordinalGroup := checkpointKey[:separator]
		result, err := tx.ExecContext(ctx, `
			INSERT INTO codex_checkpoint_ordinals (
				source_instance_id, generation_id, ordinal_group, checkpoint_key, ordinal
			) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(source_instance_id, generation_id, checkpoint_key) DO NOTHING`,
			sourceInstanceID, generationID, ordinalGroup, checkpointKey, ordinal,
		)
		if err != nil {
			return fmt.Errorf("persist codex ordinal: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("inspect codex ordinal insert: %w", err)
		}
		if affected == 0 {
			var existing int
			if err := tx.QueryRowContext(ctx, `
				SELECT ordinal FROM codex_checkpoint_ordinals
				WHERE source_instance_id = ? AND generation_id = ? AND checkpoint_key = ?`,
				sourceInstanceID, generationID, checkpointKey,
			).Scan(&existing); err != nil {
				return fmt.Errorf("load codex ordinal: %w", err)
			}
			if existing != ordinal {
				return fmt.Errorf("codex ordinal is immutable: key=%q existing=%d candidate=%d", checkpointKey, existing, ordinal)
			}
		}
	}
	return nil
}

func ensureUploadReady(ctx context.Context, tx *sql.Tx, sourceInstanceID, generationID string) error {
	var assignmentState, generationState string
	err := tx.QueryRowContext(ctx, `
		SELECT source.assignment_state, generation.state
		FROM usage_sources source
		JOIN usage_generations generation
			ON generation.source_instance_id = source.source_instance_id
		WHERE source.source_instance_id = ? AND generation.generation_id = ?`,
		sourceInstanceID, generationID,
	).Scan(&assignmentState, &generationState)
	if err != nil {
		return fmt.Errorf("load usage source generation: %w", err)
	}
	if generationState != "active" {
		return ErrSourceRevoked
	}
	if assignmentState != "assigned" {
		return ErrNeedsAssignment
	}
	return nil
}

func commitEvent(ctx context.Context, tx *sql.Tx, commit ScanCommit, event LocalEvent, now time.Time) (string, error) {
	if err := validateEvent(event); err != nil {
		return "", err
	}
	var terminal int
	err := tx.QueryRowContext(ctx, `
		SELECT 1 FROM usage_event_tombstones
		WHERE generation_id = ? AND event_key = ?`, commit.GenerationID, event.EventKey,
	).Scan(&terminal)
	if err == nil {
		return "terminal", nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("load usage event tombstone: %w", err)
	}
	var existingRevision int64
	var existingHash, existingState string
	err = tx.QueryRowContext(ctx, `
		SELECT source_revision, payload_hash, source_state
		FROM usage_events
		WHERE generation_id = ? AND event_key = ?`,
		commit.GenerationID, event.EventKey,
	).Scan(&existingRevision, &existingHash, &existingState)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO usage_events (
				source_instance_id, generation_id, event_key, source_revision,
				payload_hash, source_state, event_at, payload_json, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			commit.SourceInstanceID, commit.GenerationID, event.EventKey, event.SourceRevision,
			event.PayloadHash, event.SourceState, event.EventAt.UTC().UnixMilli(), []byte(event.Payload),
			now.UnixMilli(), now.UnixMilli(),
		); err != nil {
			return "", fmt.Errorf("insert usage event: %w", err)
		}
		if err := enqueueEvent(ctx, tx, commit, event, now); err != nil {
			return "", err
		}
		if event.SourceState == "tombstoned" {
			if err := persistEventTombstone(ctx, tx, commit.GenerationID, event, now); err != nil {
				return "", err
			}
		}
		return "accepted", nil
	}
	if err != nil {
		return "", fmt.Errorf("load usage event revision: %w", err)
	}
	if existingState == "tombstoned" {
		return "terminal", nil
	}
	if event.SourceRevision < existingRevision {
		return "stale", nil
	}
	if event.SourceRevision == existingRevision {
		if event.PayloadHash != existingHash {
			return "", fmt.Errorf("%w: event_key=%s revision=%d", ErrRevisionConflict, event.EventKey, event.SourceRevision)
		}
		return "duplicate", nil
	}
	if !validSourceTransition(existingState, event.SourceState) {
		return "", fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, existingState, event.SourceState)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE usage_events
		SET source_revision = ?, payload_hash = ?, source_state = ?, event_at = ?,
			payload_json = ?, updated_at = ?, acked_at = NULL
		WHERE generation_id = ? AND event_key = ?`,
		event.SourceRevision, event.PayloadHash, event.SourceState, event.EventAt.UTC().UnixMilli(),
		[]byte(event.Payload), now.UnixMilli(), commit.GenerationID, event.EventKey,
	); err != nil {
		return "", fmt.Errorf("update usage event revision: %w", err)
	}
	if err := enqueueEvent(ctx, tx, commit, event, now); err != nil {
		return "", err
	}
	if event.SourceState == "tombstoned" {
		if err := persistEventTombstone(ctx, tx, commit.GenerationID, event, now); err != nil {
			return "", err
		}
	}
	return "accepted", nil
}

func persistEventTombstone(
	ctx context.Context,
	tx *sql.Tx,
	generationID string,
	event LocalEvent,
	now time.Time,
) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO usage_event_tombstones (
			generation_id, event_key, source_revision, tombstoned_at
		) VALUES (?, ?, ?, ?)
		ON CONFLICT(generation_id, event_key) DO NOTHING`,
		generationID, event.EventKey, event.SourceRevision, now.UnixMilli(),
	)
	if err != nil {
		return fmt.Errorf("persist usage event tombstone: %w", err)
	}
	return nil
}

func validateEvent(event LocalEvent) error {
	if err := validateWireHash("event_key", event.EventKey); err != nil {
		return err
	}
	if err := validateWireHash("payload_hash", event.PayloadHash); err != nil {
		return err
	}
	if event.SourceRevision < 1 {
		return errors.New("source revision must be positive")
	}
	if event.EventAt.IsZero() {
		return errors.New("event_at is required")
	}
	if !json.Valid(event.Payload) {
		return errors.New("event payload must be valid JSON")
	}
	switch event.SourceState {
	case "pending", "countable", "conflict", "tombstoned":
		return nil
	default:
		return fmt.Errorf("unknown source state %q", event.SourceState)
	}
}

func validSourceTransition(from, to string) bool {
	switch from {
	case "pending":
		return to == "countable" || to == "conflict" || to == "tombstoned"
	case "countable":
		return to == "countable" || to == "conflict" || to == "tombstoned"
	case "conflict":
		return to == "countable" || to == "tombstoned"
	default:
		return false
	}
}

func enqueueEvent(ctx context.Context, tx *sql.Tx, commit ScanCommit, event LocalEvent, now time.Time) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO outbox (
			kind, dedupe_key, source_instance_id, generation_id, event_key, source_revision,
			payload_json, attempts, created_at, next_attempt_at
		) VALUES ('event', ?, ?, ?, ?, ?, ?, 0, ?, ?)
		ON CONFLICT(generation_id, kind, dedupe_key, source_revision) DO NOTHING`,
		event.EventKey, commit.SourceInstanceID, commit.GenerationID, event.EventKey, event.SourceRevision,
		[]byte(event.Payload), now.UnixMilli(), now.UnixMilli(),
	)
	if err != nil {
		return fmt.Errorf("enqueue usage event: %w", err)
	}
	return nil
}

func (s *Store) ListDueOutbox(ctx context.Context, limit int) ([]OutboxItem, error) {
	if limit <= 0 {
		return nil, errors.New("outbox limit must be positive")
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT item.id, item.kind, item.dedupe_key, item.source_instance_id, item.generation_id,
			item.event_key, item.source_revision, item.payload_json, item.attempts,
			item.created_at, item.next_attempt_at
		FROM outbox item
		JOIN usage_sources source ON source.source_instance_id = item.source_instance_id
		JOIN usage_generations generation ON generation.generation_id = item.generation_id
		WHERE item.next_attempt_at <= ?
			AND source.assignment_state = 'assigned'
			AND generation.state = 'active'
		ORDER BY item.id
		LIMIT ?`, s.now().UTC().UnixMilli(), limit)
	if err != nil {
		return nil, fmt.Errorf("list usage outbox: %w", err)
	}
	defer rows.Close()
	var items []OutboxItem
	for rows.Next() {
		var item OutboxItem
		var payload []byte
		var createdAt, nextAttemptAt int64
		if err := rows.Scan(
			&item.ID, &item.Kind, &item.DedupeKey, &item.SourceInstanceID, &item.GenerationID, &item.EventKey,
			&item.SourceRevision, &payload, &item.Attempts, &createdAt, &nextAttemptAt,
		); err != nil {
			return nil, fmt.Errorf("scan usage outbox: %w", err)
		}
		item.Payload = append(json.RawMessage(nil), payload...)
		item.CreatedAt = time.UnixMilli(createdAt).UTC()
		item.NextAttemptAt = time.UnixMilli(nextAttemptAt).UTC()
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate usage outbox: %w", err)
	}
	return items, nil
}

func (s *Store) CompleteOutbox(ctx context.Context, id int64, outcome DeliveryOutcome, receipt json.RawMessage) error {
	switch outcome {
	case OutcomeAccepted, OutcomeDuplicate, OutcomeStale:
		return s.completeSuccessfulOutbox(ctx, id)
	case OutcomeClaimConflict, OutcomeRevisionConflict, OutcomeServerIncompatible:
		if len(receipt) == 0 || !json.Valid(receipt) {
			return errors.New("conflict receipt must be valid JSON")
		}
		return s.moveToDeadLetter(ctx, id, string(outcome), receipt)
	default:
		return fmt.Errorf("unknown delivery outcome %q", outcome)
	}
}

// DiscardOutbox records an expected local terminal without creating an
// unresolved dead letter. It is used only when the server has advertised that
// an event is outside its correction window, so retrying can never succeed and
// must not block current coverage.
func (s *Store) DiscardOutbox(ctx context.Context, id int64, reason string, receipt json.RawMessage) error {
	reason = strings.TrimSpace(reason)
	if reason == "" || len(receipt) == 0 || !json.Valid(receipt) {
		return errors.New("terminal outbox discard requires a reason and valid JSON receipt")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin usage outbox terminal: %w", err)
	}
	defer tx.Rollback()
	if _, _, err := s.discardOutboxTx(ctx, tx, id, reason, receipt, s.now().UTC()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit usage outbox terminal: %w", err)
	}
	return s.secureFiles()
}

// DiscardTaskOutboxBefore terminalizes a task capture or claim only when its
// authoritative local task_captures.started_at is older than the server's
// advertised correction boundary. Claim payloads intentionally do not carry
// started_at, so keeping this lookup and the terminal audit in one transaction
// prevents a batch-level 410 from stranding old claims forever or discarding a
// still-correctable sibling.
func (s *Store) DiscardTaskOutboxBefore(ctx context.Context, id int64, oldestCorrectableAt time.Time) (bool, error) {
	if oldestCorrectableAt.IsZero() {
		return false, errors.New("oldest correctable timestamp is required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin task outbox correction-window check: %w", err)
	}
	defer tx.Rollback()

	var kind, dedupeKey, generationID, eventKey string
	if err := tx.QueryRowContext(ctx, `
		SELECT kind, dedupe_key, generation_id, event_key
		  FROM outbox WHERE id = ?`, id,
	).Scan(&kind, &dedupeKey, &generationID, &eventKey); err != nil {
		return false, fmt.Errorf("load task outbox correction-window identity: %w", err)
	}
	var taskID string
	switch kind {
	case "task_capture":
		taskID = eventKey
		if dedupeKey != taskID {
			return false, errors.New("invalid task capture outbox identity")
		}
	case "claim":
		separator := strings.LastIndex(dedupeKey, "\x00")
		if separator <= 0 || separator == len(dedupeKey)-1 || dedupeKey[:separator] != eventKey {
			return false, errors.New("invalid claim outbox identity")
		}
		taskID = dedupeKey[separator+1:]
	default:
		return false, nil
	}

	var startedAtMillis int64
	if err := tx.QueryRowContext(ctx, `
		SELECT started_at FROM task_captures
		 WHERE generation_id = ? AND task_id = ?`, generationID, taskID,
	).Scan(&startedAtMillis); err != nil {
		return false, fmt.Errorf("load authoritative task capture start: %w", err)
	}
	startedAt := time.UnixMilli(startedAtMillis).UTC()
	oldestCorrectableAt = oldestCorrectableAt.UTC()
	if !startedAt.Before(oldestCorrectableAt) {
		return false, nil
	}
	receipt, err := json.Marshal(map[string]any{
		"reason":                "outside_correction_window",
		"oldest_correctable_at": oldestCorrectableAt,
		"task_started_at":       startedAt,
		"authoritative_field":   "task_captures.started_at",
	})
	if err != nil {
		return false, fmt.Errorf("marshal task outbox terminal receipt: %w", err)
	}
	if _, _, err := s.discardOutboxTx(ctx, tx, id, "outside_correction_window", receipt, s.now().UTC()); err != nil {
		return false, err
	}

	pending, err := taskHasPendingOutboxTx(ctx, tx, generationID, taskID)
	if err != nil {
		return false, err
	}
	if !pending {
		now := s.now().UTC().UnixMilli()
		if _, err := tx.ExecContext(ctx, `
			UPDATE task_accounting_gap
			   SET resolved_at = ?, updated_at = ?
			 WHERE generation_id = ? AND task_id = ? AND resolved_at IS NULL`,
			now, now, generationID, taskID,
		); err != nil {
			return false, fmt.Errorf("resolve outside-window task accounting gaps: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit task outbox correction-window terminal: %w", err)
	}
	return true, s.secureFiles()
}

// TaskOutboxStartedAt returns the task-capture timestamp that authoritatively
// controls correction-window eligibility for a task_capture or claim row.
// The boolean is false for non-task outbox kinds.
func (s *Store) TaskOutboxStartedAt(ctx context.Context, id int64) (time.Time, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("begin task outbox timestamp lookup: %w", err)
	}
	defer tx.Rollback()
	var kind, dedupeKey, generationID, eventKey string
	if err := tx.QueryRowContext(ctx, `
		SELECT kind, dedupe_key, generation_id, event_key
		  FROM outbox WHERE id = ?`, id,
	).Scan(&kind, &dedupeKey, &generationID, &eventKey); err != nil {
		return time.Time{}, false, fmt.Errorf("load task outbox timestamp identity: %w", err)
	}
	var taskID string
	switch kind {
	case "task_capture":
		taskID = eventKey
		if dedupeKey != taskID {
			return time.Time{}, false, errors.New("invalid task capture outbox identity")
		}
	case "claim":
		separator := strings.LastIndex(dedupeKey, "\x00")
		if separator <= 0 || separator == len(dedupeKey)-1 || dedupeKey[:separator] != eventKey {
			return time.Time{}, false, errors.New("invalid claim outbox identity")
		}
		taskID = dedupeKey[separator+1:]
	default:
		return time.Time{}, false, nil
	}
	var startedAtMillis int64
	if err := tx.QueryRowContext(ctx, `
		SELECT started_at FROM task_captures
		 WHERE generation_id = ? AND task_id = ?`, generationID, taskID,
	).Scan(&startedAtMillis); err != nil {
		return time.Time{}, false, fmt.Errorf("load authoritative task outbox timestamp: %w", err)
	}
	return time.UnixMilli(startedAtMillis).UTC(), true, nil
}

func (s *Store) discardOutboxTx(
	ctx context.Context,
	tx *sql.Tx,
	id int64,
	reason string,
	receipt json.RawMessage,
	now time.Time,
) (string, string, error) {
	var kind, dedupeKey, generationID, eventKey string
	if err := tx.QueryRowContext(ctx, `
		SELECT kind, dedupe_key, generation_id, event_key
		FROM outbox WHERE id = ?`, id,
	).Scan(&kind, &dedupeKey, &generationID, &eventKey); err != nil {
		return "", "", fmt.Errorf("load usage outbox terminal: %w", err)
	}
	result, err := tx.ExecContext(ctx, `
		INSERT INTO delivery_terminal (
			outbox_id, kind, dedupe_key, source_instance_id, generation_id,
			event_key, source_revision, payload_json, attempts, reason,
			receipt_json, created_at, terminal_at
		)
		SELECT id, kind, dedupe_key, source_instance_id, generation_id,
		       event_key, source_revision, payload_json, attempts, ?, ?,
		       created_at, ?
		  FROM outbox WHERE id = ?`, reason, []byte(receipt), now.UnixMilli(), id,
	)
	if err != nil {
		return "", "", fmt.Errorf("audit usage outbox terminal: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return "", "", fmt.Errorf("inspect usage outbox terminal audit: %w", err)
	} else if affected != 1 {
		return "", "", sql.ErrNoRows
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM outbox WHERE id = ?`, id); err != nil {
		return "", "", fmt.Errorf("remove terminal usage outbox: %w", err)
	}
	var remaining int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM outbox
		WHERE generation_id = ? AND kind = ? AND dedupe_key = ?`,
		generationID, kind, dedupeKey,
	).Scan(&remaining); err != nil {
		return "", "", fmt.Errorf("inspect remaining terminal usage revisions: %w", err)
	}
	if remaining == 0 {
		if err := markRawAcked(ctx, tx, kind, generationID, eventKey, dedupeKey, now); err != nil {
			return "", "", err
		}
	}
	return generationID, eventKey, nil
}

func taskHasPendingOutboxTx(ctx context.Context, tx *sql.Tx, generationID, taskID string) (bool, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT kind, dedupe_key, event_key FROM outbox
		 WHERE generation_id = ? AND kind IN ('task_capture', 'claim')`, generationID)
	if err != nil {
		return false, fmt.Errorf("list pending task outbox rows: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind, dedupeKey, eventKey string
		if err := rows.Scan(&kind, &dedupeKey, &eventKey); err != nil {
			return false, fmt.Errorf("scan pending task outbox row: %w", err)
		}
		if kind == "task_capture" && eventKey == taskID {
			return true, nil
		}
		if kind == "claim" {
			separator := strings.LastIndex(dedupeKey, "\x00")
			if separator > 0 && separator < len(dedupeKey)-1 && dedupeKey[separator+1:] == taskID {
				return true, nil
			}
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("iterate pending task outbox rows: %w", err)
	}
	return false, nil
}

// DeferOutbox pauses an item without consuming one of its bounded delivery
// attempts. Authentication failures use this path: token renewal may restore
// access, but repeatedly counting a known 401/403 as a transient delivery
// attempt would dead-letter valid local facts without ever retrying a request.
func (s *Store) DeferOutbox(ctx context.Context, id int64, cause error, nextAttempt time.Time) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE outbox
		SET next_attempt_at = ?, last_error = ?
		WHERE id = ?`, nextAttempt.UTC().UnixMilli(), errorString(cause), id)
	if err != nil {
		return fmt.Errorf("defer usage outbox: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("inspect deferred usage outbox: %w", err)
	} else if affected == 0 {
		return sql.ErrNoRows
	}
	return s.secureFiles()
}

// DeliveryBacklog reports whether a source generation still has facts that
// are not durably acknowledged by the server. Coverage must never advance
// while Pending is non-zero, and any durable dead letter makes health partial
// until an operator repairs or replays it.
func (s *Store) DeliveryBacklog(ctx context.Context, sourceInstanceID, generationID string) (DeliveryBacklog, error) {
	var backlog DeliveryBacklog
	if err := s.db.QueryRowContext(ctx, `
		SELECT
			(SELECT COUNT(*) FROM outbox
			  WHERE source_instance_id = ? AND generation_id = ?),
			(SELECT COUNT(*) FROM dead_letter
			  WHERE source_instance_id = ? AND generation_id = ? AND resolved_at IS NULL)`,
		sourceInstanceID, generationID, sourceInstanceID, generationID,
	).Scan(&backlog.Pending, &backlog.DeadLetters); err != nil {
		return DeliveryBacklog{}, fmt.Errorf("inspect usage delivery backlog: %w", err)
	}
	return backlog, nil
}

func (s *Store) completeSuccessfulOutbox(ctx context.Context, id int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin usage outbox ack: %w", err)
	}
	defer tx.Rollback()
	var kind, dedupeKey, generationID, eventKey string
	if err := tx.QueryRowContext(ctx, `
		SELECT kind, dedupe_key, generation_id, event_key
		FROM outbox WHERE id = ?`, id,
	).Scan(&kind, &dedupeKey, &generationID, &eventKey); err != nil {
		return fmt.Errorf("load usage outbox ack: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM outbox WHERE id = ?`, id); err != nil {
		return fmt.Errorf("ack usage outbox: %w", err)
	}
	var remaining int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM outbox
		WHERE generation_id = ? AND kind = ? AND dedupe_key = ?`,
		generationID, kind, dedupeKey,
	).Scan(&remaining); err != nil {
		return fmt.Errorf("inspect remaining usage outbox revisions: %w", err)
	}
	if remaining == 0 {
		if err := markRawAcked(ctx, tx, kind, generationID, eventKey, dedupeKey, s.now().UTC()); err != nil {
			return err
		}
		if kind == "event" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE dead_letter SET resolved_at = ?
				WHERE generation_id = ? AND event_key = ?
				  AND reason = ? AND resolved_at IS NULL`,
				s.now().UTC().UnixMilli(), generationID, eventKey, string(OutcomeRevisionConflict),
			); err != nil {
				return fmt.Errorf("resolve revision conflict dead letter: %w", err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit usage outbox ack: %w", err)
	}
	return s.secureFiles()
}

func markRawAcked(
	ctx context.Context,
	tx *sql.Tx,
	kind, generationID, eventKey, dedupeKey string,
	now time.Time,
) error {
	var statement string
	var args []any
	switch kind {
	case "event":
		statement = `UPDATE usage_events SET acked_at = ? WHERE generation_id = ? AND event_key = ?`
		args = []any{now.UnixMilli(), generationID, eventKey}
	case "claim":
		separator := strings.LastIndex(dedupeKey, "\x00")
		if separator <= 0 || separator == len(dedupeKey)-1 {
			return errors.New("invalid claim outbox dedupe key")
		}
		statement = `UPDATE claims SET acked_at = ? WHERE generation_id = ? AND event_key = ? AND task_id = ?`
		args = []any{now.UnixMilli(), generationID, eventKey, dedupeKey[separator+1:]}
	case "task_capture":
		statement = `UPDATE task_captures SET acked_at = ? WHERE generation_id = ? AND task_id = ?`
		args = []any{now.UnixMilli(), generationID, eventKey}
	default:
		return fmt.Errorf("unknown outbox kind %q", kind)
	}
	if _, err := tx.ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("mark %s raw acknowledged: %w", kind, err)
	}
	return nil
}

func (s *Store) RetryOutbox(ctx context.Context, id int64, cause error, nextAttempt time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin outbox retry: %w", err)
	}
	defer tx.Rollback()
	var attempts int
	var createdAt int64
	err = tx.QueryRowContext(ctx, `SELECT attempts, created_at FROM outbox WHERE id = ?`, id).Scan(&attempts, &createdAt)
	if err != nil {
		return fmt.Errorf("load outbox retry state: %w", err)
	}
	attempts++
	age := s.now().UTC().Sub(time.UnixMilli(createdAt))
	if attempts >= defaultMaxDeliveryAttempts || age >= defaultMaxDeliveryAge {
		if _, err := tx.ExecContext(ctx, `
			UPDATE outbox SET attempts = ?, last_error = ? WHERE id = ?`,
			attempts, errorString(cause), id); err != nil {
			return fmt.Errorf("persist exhausted outbox attempt: %w", err)
		}
		receipt, marshalErr := json.Marshal(map[string]any{
			"attempts": attempts,
			"age_ms":   age.Milliseconds(),
			"error":    errorString(cause),
		})
		if marshalErr != nil {
			return fmt.Errorf("marshal retry dead letter: %w", marshalErr)
		}
		if err := moveToDeadLetterTx(ctx, tx, id, "retry_exhausted", receipt, s.now().UTC()); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `
			UPDATE outbox
			SET attempts = ?, next_attempt_at = ?, last_error = ?
			WHERE id = ?`, attempts, nextAttempt.UTC().UnixMilli(), errorString(cause), id); err != nil {
			return fmt.Errorf("schedule outbox retry: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit outbox retry: %w", err)
	}
	return s.secureFiles()
}

func (s *Store) moveToDeadLetter(ctx context.Context, id int64, reason string, receipt json.RawMessage) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin dead letter: %w", err)
	}
	defer tx.Rollback()
	if err := moveToDeadLetterTx(ctx, tx, id, reason, receipt, s.now().UTC()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit dead letter: %w", err)
	}
	return s.secureFiles()
}

func moveToDeadLetterTx(ctx context.Context, tx *sql.Tx, id int64, reason string, receipt json.RawMessage, now time.Time) error {
	result, err := tx.ExecContext(ctx, `
		INSERT INTO dead_letter (
			outbox_id, kind, dedupe_key, source_instance_id, generation_id, event_key, source_revision,
			payload_json, attempts, reason, receipt_json, created_at, moved_at
		)
		SELECT id, kind, dedupe_key, source_instance_id, generation_id, event_key, source_revision,
			payload_json, attempts, ?, ?, created_at, ?
		FROM outbox WHERE id = ?`, reason, []byte(receipt), now.UnixMilli(), id)
	if err != nil {
		return fmt.Errorf("persist usage dead letter: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("inspect usage dead letter: %w", err)
	} else if affected == 0 {
		return sql.ErrNoRows
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM outbox WHERE id = ?`, id); err != nil {
		return fmt.Errorf("ack dead-lettered outbox: %w", err)
	}
	return nil
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (s *Store) RevokeGeneration(ctx context.Context, generationID string) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE usage_generations SET state = 'revoked', updated_at = ?
		WHERE generation_id = ? AND state = 'active'`, s.now().UTC().UnixMilli(), generationID)
	if err != nil {
		return fmt.Errorf("revoke usage generation: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("inspect generation revocation: %w", err)
	} else if affected == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *Store) Cursor(ctx context.Context, sourceInstanceID, fileID string) (json.RawMessage, error) {
	var cursor []byte
	if err := s.db.QueryRowContext(ctx, `
		SELECT cursor_json FROM collector_files
		WHERE source_instance_id = ? AND file_id = ?`, sourceInstanceID, fileID).Scan(&cursor); err != nil {
		return nil, err
	}
	return append(json.RawMessage(nil), cursor...), nil
}

func (s *Store) LoadCodexOrdinals(ctx context.Context, sourceInstanceID, generationID string) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT checkpoint_key, ordinal FROM codex_checkpoint_ordinals
		WHERE source_instance_id = ? AND generation_id = ?`, sourceInstanceID, generationID)
	if err != nil {
		return nil, fmt.Errorf("load codex ordinal state: %w", err)
	}
	defer rows.Close()
	state := make(map[string]int)
	for rows.Next() {
		var key string
		var ordinal int
		if err := rows.Scan(&key, &ordinal); err != nil {
			return nil, fmt.Errorf("scan codex ordinal state: %w", err)
		}
		state[key] = ordinal
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate codex ordinal state: %w", err)
	}
	return state, nil
}

func (s *Store) secureFiles() error {
	for _, path := range []string{s.path, s.path + "-wal", s.path + "-shm"} {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect usage ledger file: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s", ErrSymlink, path)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("usage ledger sidecar is not a regular file: %s", path)
		}
		if err := os.Chmod(path, 0o600); err != nil {
			return fmt.Errorf("secure usage ledger file %s: %w", path, err)
		}
	}
	return nil
}

const ledgerSchema = `
CREATE TABLE IF NOT EXISTS usage_sources (
	source_instance_id TEXT PRIMARY KEY,
	provider TEXT NOT NULL,
	source_kind TEXT NOT NULL,
	path_fingerprint TEXT NOT NULL UNIQUE,
	workspace_id TEXT,
	assignment_state TEXT NOT NULL CHECK (assignment_state IN ('needs_assignment', 'assigned')),
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS usage_generations (
	generation_id TEXT PRIMARY KEY,
	source_instance_id TEXT NOT NULL,
	state TEXT NOT NULL CHECK (state IN ('active', 'revoked')),
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	UNIQUE (generation_id, source_instance_id),
	CONSTRAINT usage_generations_source_fk
		FOREIGN KEY (source_instance_id) REFERENCES usage_sources(source_instance_id) ON DELETE CASCADE
);

CREATE UNIQUE INDEX IF NOT EXISTS usage_generations_one_active_idx
	ON usage_generations(source_instance_id) WHERE state = 'active';

CREATE TABLE IF NOT EXISTS collector_files (
	source_instance_id TEXT NOT NULL,
	file_id TEXT NOT NULL,
	cursor_json BLOB NOT NULL CHECK (json_valid(cursor_json)),
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (source_instance_id, file_id),
	CONSTRAINT collector_files_source_fk
		FOREIGN KEY (source_instance_id) REFERENCES usage_sources(source_instance_id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS usage_events (
	source_instance_id TEXT NOT NULL,
	generation_id TEXT NOT NULL,
	event_key TEXT NOT NULL,
	source_revision INTEGER NOT NULL CHECK (source_revision > 0),
	payload_hash TEXT NOT NULL,
	source_state TEXT NOT NULL CHECK (source_state IN ('pending', 'countable', 'conflict', 'tombstoned')),
	event_at INTEGER NOT NULL,
	payload_json BLOB NOT NULL CHECK (json_valid(payload_json)),
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	acked_at INTEGER,
	PRIMARY KEY (generation_id, event_key),
	CONSTRAINT usage_events_source_fk
		FOREIGN KEY (source_instance_id) REFERENCES usage_sources(source_instance_id) ON DELETE CASCADE,
	CONSTRAINT usage_events_generation_fk
		FOREIGN KEY (generation_id, source_instance_id)
		REFERENCES usage_generations(generation_id, source_instance_id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS usage_event_tombstones (
	generation_id TEXT NOT NULL,
	event_key TEXT NOT NULL,
	source_revision INTEGER NOT NULL CHECK (source_revision > 0),
	tombstoned_at INTEGER NOT NULL,
	PRIMARY KEY (generation_id, event_key),
	CONSTRAINT usage_event_tombstones_generation_fk
		FOREIGN KEY (generation_id) REFERENCES usage_generations(generation_id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS codex_checkpoint_ordinals (
	source_instance_id TEXT NOT NULL,
	generation_id TEXT NOT NULL,
	ordinal_group TEXT NOT NULL,
	checkpoint_key TEXT NOT NULL,
	ordinal INTEGER NOT NULL CHECK (ordinal >= 0),
	PRIMARY KEY (source_instance_id, generation_id, checkpoint_key),
	UNIQUE (source_instance_id, generation_id, ordinal_group, ordinal),
	CONSTRAINT codex_checkpoint_ordinals_generation_fk
		FOREIGN KEY (generation_id, source_instance_id)
		REFERENCES usage_generations(generation_id, source_instance_id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS task_captures (
	task_id TEXT NOT NULL,
	source_instance_id TEXT NOT NULL,
	generation_id TEXT NOT NULL,
	provider TEXT NOT NULL,
	mode TEXT NOT NULL CHECK (mode IN ('transcript', 'terminal_snapshot')),
	started_at INTEGER NOT NULL,
	baseline_hash TEXT NOT NULL,
	baseline_json BLOB NOT NULL CHECK (json_valid(baseline_json)),
	created_at INTEGER NOT NULL,
	acked_at INTEGER,
	PRIMARY KEY (generation_id, task_id),
	CONSTRAINT task_captures_source_fk
		FOREIGN KEY (source_instance_id) REFERENCES usage_sources(source_instance_id) ON DELETE CASCADE,
	CONSTRAINT task_captures_generation_fk
		FOREIGN KEY (generation_id, source_instance_id)
		REFERENCES usage_generations(generation_id, source_instance_id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS claims (
	generation_id TEXT NOT NULL,
	event_key TEXT NOT NULL,
	task_id TEXT NOT NULL,
	claim_revision INTEGER NOT NULL CHECK (claim_revision > 0),
	state TEXT NOT NULL CHECK (state IN ('pending', 'active', 'released')),
	evidence_hash TEXT NOT NULL,
	evidence_json BLOB NOT NULL CHECK (json_valid(evidence_json)),
	updated_at INTEGER NOT NULL,
	acked_at INTEGER,
	PRIMARY KEY (generation_id, event_key, task_id),
	CONSTRAINT claims_generation_fk
		FOREIGN KEY (generation_id) REFERENCES usage_generations(generation_id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS outbox (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	kind TEXT NOT NULL CHECK (kind IN ('event', 'claim', 'task_capture')),
	dedupe_key TEXT NOT NULL,
	source_instance_id TEXT NOT NULL,
	generation_id TEXT NOT NULL,
	event_key TEXT NOT NULL,
	source_revision INTEGER NOT NULL,
	payload_json BLOB NOT NULL CHECK (json_valid(payload_json)),
	attempts INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	next_attempt_at INTEGER NOT NULL,
	last_error TEXT,
	UNIQUE (generation_id, kind, dedupe_key, source_revision),
	CONSTRAINT outbox_generation_fk
		FOREIGN KEY (generation_id, source_instance_id)
		REFERENCES usage_generations(generation_id, source_instance_id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS outbox_due_idx ON outbox(next_attempt_at, id);

CREATE TABLE IF NOT EXISTS dead_letter (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	outbox_id INTEGER NOT NULL,
	kind TEXT NOT NULL,
	dedupe_key TEXT NOT NULL,
	source_instance_id TEXT NOT NULL,
	generation_id TEXT NOT NULL,
	event_key TEXT NOT NULL,
	source_revision INTEGER NOT NULL,
	payload_json BLOB NOT NULL CHECK (json_valid(payload_json)),
	attempts INTEGER NOT NULL,
	reason TEXT NOT NULL,
	receipt_json BLOB NOT NULL CHECK (json_valid(receipt_json)),
	created_at INTEGER NOT NULL,
	moved_at INTEGER NOT NULL,
	resolved_at INTEGER
);

-- Facts outside the server-advertised correction window are expected local
-- terminals, not delivery failures. Preserve a compact audit record while
-- keeping them out of the unresolved dead-letter health signal.
CREATE TABLE IF NOT EXISTS delivery_terminal (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	outbox_id INTEGER NOT NULL UNIQUE,
	kind TEXT NOT NULL,
	dedupe_key TEXT NOT NULL,
	source_instance_id TEXT NOT NULL,
	generation_id TEXT NOT NULL,
	event_key TEXT NOT NULL,
	source_revision INTEGER NOT NULL,
	payload_json BLOB NOT NULL CHECK (json_valid(payload_json)),
	attempts INTEGER NOT NULL,
	reason TEXT NOT NULL,
	receipt_json BLOB NOT NULL CHECK (json_valid(receipt_json)),
	created_at INTEGER NOT NULL,
	terminal_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS task_accounting_gap (
	source_instance_id TEXT NOT NULL,
	generation_id TEXT NOT NULL,
	task_id TEXT NOT NULL,
	provider TEXT NOT NULL,
	reason TEXT NOT NULL,
	detail_json BLOB NOT NULL CHECK (json_valid(detail_json)),
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	resolved_at INTEGER,
	PRIMARY KEY (generation_id, task_id, reason),
	CONSTRAINT task_accounting_gap_generation_fk
		FOREIGN KEY (generation_id, source_instance_id)
		REFERENCES usage_generations(generation_id, source_instance_id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS task_accounting_gap_unresolved_idx
	ON task_accounting_gap(source_instance_id, generation_id, resolved_at, created_at);

PRAGMA user_version = 4;
`
