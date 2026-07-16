package usageledger

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const localAckedRawRetention = 30 * 24 * time.Hour

type CollectionState string

const (
	CollectionHealthy        CollectionState = "healthy"
	CollectionPausedCapacity CollectionState = "paused_capacity"
)

type CollectionHealth struct {
	State       CollectionState `json:"state"`
	Reason      string          `json:"reason,omitempty"`
	LedgerBytes int64           `json:"ledger_bytes"`
	LimitBytes  int64           `json:"limit_bytes"`
	CheckedAt   time.Time       `json:"checked_at"`
}

type RetentionResult struct {
	Cutoff       time.Time `json:"cutoff"`
	Events       int64     `json:"events"`
	Claims       int64     `json:"claims"`
	TaskCaptures int64     `json:"task_captures"`
}

type RevokedGenerationTombstone struct {
	SourceInstanceID string    `json:"source_instance_id"`
	GenerationID     string    `json:"generation_id"`
	RevokedAt        time.Time `json:"revoked_at"`
}

// CollectionHealth reports the fail-closed capacity gate. Delivery, retention,
// revocation and purge remain available while new collection is paused so the
// operator can drain or remove the ledger.
func (s *Store) CollectionHealth() (CollectionHealth, error) {
	health := CollectionHealth{
		State:      CollectionHealthy,
		LimitBytes: s.maxBytes,
		CheckedAt:  s.now().UTC(),
	}
	for _, path := range s.ledgerPaths() {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return health, fmt.Errorf("inspect usage ledger capacity: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return health, fmt.Errorf("%w: %s", ErrSymlink, path)
		}
		if !info.Mode().IsRegular() {
			return health, fmt.Errorf("usage ledger sidecar is not a regular file: %s", path)
		}
		health.LedgerBytes += info.Size()
	}
	if health.LedgerBytes >= health.LimitBytes {
		health.State = CollectionPausedCapacity
		health.Reason = "ledger_capacity_reached"
	}
	return health, nil
}

func (s *Store) EnsureCollectable() error {
	health, err := s.CollectionHealth()
	if err != nil {
		return err
	}
	if health.State == CollectionPausedCapacity {
		return fmt.Errorf("%w: bytes=%d limit=%d", ErrLedgerCapacity, health.LedgerBytes, health.LimitBytes)
	}
	return nil
}

func (s *Store) ledgerPaths() []string {
	return []string{s.path, s.path + "-wal", s.path + "-shm"}
}

// PruneAckedRaw removes only successfully acknowledged local raw rows older
// than 30 days. Outbox and dead-letter rows deliberately have no retention
// predicate. Compact event tombstones are retained for the generation so a
// pruned terminal event cannot be resurrected by a replay.
func (s *Store) PruneAckedRaw(ctx context.Context) (RetentionResult, error) {
	result := RetentionResult{Cutoff: s.now().UTC().Add(-localAckedRawRetention)}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return result, fmt.Errorf("begin usage ledger retention: %w", err)
	}
	defer tx.Rollback()
	for _, deletion := range []struct {
		statement string
		count     *int64
		name      string
	}{
		{`DELETE FROM usage_events WHERE acked_at IS NOT NULL AND acked_at <= ?`, &result.Events, "events"},
		{`DELETE FROM claims WHERE acked_at IS NOT NULL AND acked_at <= ?`, &result.Claims, "claims"},
		{`DELETE FROM task_captures WHERE acked_at IS NOT NULL AND acked_at <= ?`, &result.TaskCaptures, "task captures"},
	} {
		deleted, err := tx.ExecContext(ctx, deletion.statement, result.Cutoff.UnixMilli())
		if err != nil {
			return result, fmt.Errorf("prune acknowledged usage %s: %w", deletion.name, err)
		}
		*deletion.count, err = deleted.RowsAffected()
		if err != nil {
			return result, fmt.Errorf("inspect pruned usage %s: %w", deletion.name, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf("commit usage ledger retention: %w", err)
	}
	if result.Events+result.Claims+result.TaskCaptures > 0 {
		if _, err := s.db.ExecContext(ctx, `VACUUM`); err != nil {
			return result, fmt.Errorf("compact usage ledger after retention: %w", err)
		}
		if _, err := s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
			return result, fmt.Errorf("checkpoint usage ledger after retention: %w", err)
		}
	}
	return result, s.secureFiles()
}

// SecurePurge assumes the caller has already stopped every collector and
// uploader using this Store. It returns generation tombstones that the caller
// must persist in the machine/server registry so an offline old outbox receives
// 410 instead of recreating a purged generation.
func (s *Store) SecurePurge(
	ctx context.Context,
	installationSecretPath string,
) ([]RevokedGenerationTombstone, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("usage ledger is closed")
	}
	secretPath := filepath.Clean(installationSecretPath)
	if secretPath == "." || secretPath == "" {
		return nil, errors.New("installation secret path is required")
	}
	for _, ledgerPath := range s.ledgerPaths() {
		if samePath(secretPath, ledgerPath) {
			return nil, errors.New("installation secret path overlaps usage ledger")
		}
	}
	if _, err := readPrivateSecret(secretPath); err != nil {
		return nil, fmt.Errorf("validate installation secret for purge: %w", err)
	}

	if _, err := s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return nil, fmt.Errorf("checkpoint usage ledger before purge: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `PRAGMA secure_delete = ON`); err != nil {
		return nil, fmt.Errorf("enable secure usage ledger deletion: %w", err)
	}

	tombstones, err := s.revokeAndWipe(ctx)
	if err != nil {
		return nil, err
	}

	var purgeErrors []error
	if _, err := s.db.ExecContext(ctx, `VACUUM`); err != nil {
		purgeErrors = append(purgeErrors, fmt.Errorf("vacuum purged usage ledger: %w", err))
	}
	if _, err := s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		purgeErrors = append(purgeErrors, fmt.Errorf("checkpoint purged usage ledger: %w", err))
	}
	if err := s.db.Close(); err != nil {
		purgeErrors = append(purgeErrors, fmt.Errorf("close purged usage ledger: %w", err))
	}
	s.db = nil
	for _, path := range append(s.ledgerPaths(), secretPath) {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			purgeErrors = append(purgeErrors, fmt.Errorf("remove purged usage file %s: %w", path, err))
		}
	}
	if dir, err := os.Open(filepath.Dir(s.path)); err == nil {
		if syncErr := dir.Sync(); syncErr != nil {
			purgeErrors = append(purgeErrors, fmt.Errorf("sync purged usage directory: %w", syncErr))
		}
		_ = dir.Close()
	} else {
		purgeErrors = append(purgeErrors, fmt.Errorf("open purged usage directory: %w", err))
	}
	return tombstones, errors.Join(purgeErrors...)
}

func (s *Store) revokeAndWipe(ctx context.Context) ([]RevokedGenerationTombstone, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin secure usage ledger purge: %w", err)
	}
	defer tx.Rollback()
	now := s.now().UTC()
	if _, err := tx.ExecContext(ctx, `
		UPDATE usage_generations SET state = 'revoked', updated_at = ?
		WHERE state = 'active'`, now.UnixMilli()); err != nil {
		return nil, fmt.Errorf("revoke generations for usage ledger purge: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT source_instance_id, generation_id, updated_at
		FROM usage_generations ORDER BY generation_id`)
	if err != nil {
		return nil, fmt.Errorf("list revoked generations for usage ledger purge: %w", err)
	}
	var tombstones []RevokedGenerationTombstone
	for rows.Next() {
		var tombstone RevokedGenerationTombstone
		var revokedAt int64
		if err := rows.Scan(&tombstone.SourceInstanceID, &tombstone.GenerationID, &revokedAt); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan revoked generation for usage ledger purge: %w", err)
		}
		tombstone.RevokedAt = time.UnixMilli(revokedAt).UTC()
		tombstones = append(tombstones, tombstone)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate revoked generations for usage ledger purge: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close revoked generation rows: %w", err)
	}
	for _, statement := range []string{
		`DELETE FROM dead_letter`,
		`DELETE FROM delivery_terminal`,
		`DELETE FROM usage_sources`,
		`DELETE FROM sqlite_sequence`,
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return nil, fmt.Errorf("wipe usage ledger for purge: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit secure usage ledger purge: %w", err)
	}
	return tombstones, nil
}

func samePath(left, right string) bool {
	leftAbs, leftErr := filepath.Abs(left)
	rightAbs, rightErr := filepath.Abs(right)
	return leftErr == nil && rightErr == nil && filepath.Clean(leftAbs) == filepath.Clean(rightAbs)
}
