package usageledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

type TaskCapture struct {
	TaskID           string          `json:"task_id"`
	SourceInstanceID string          `json:"source_instance_id"`
	GenerationID     string          `json:"generation_id"`
	Provider         string          `json:"provider"`
	Mode             string          `json:"mode"`
	StartedAt        time.Time       `json:"started_at"`
	BaselineHash     string          `json:"baseline_hash"`
	Baseline         json.RawMessage `json:"-"`
}

const TaskGapAccountingPending = "task_accounting_pending"

type TaskGap struct {
	SourceInstanceID string
	GenerationID     string
	TaskID           string
	Provider         string
	Reason           string
	Detail           json.RawMessage
}

type Claim struct {
	SourceInstanceID string          `json:"source_instance_id"`
	GenerationID     string          `json:"generation_id"`
	EventKey         string          `json:"event_key"`
	TaskID           string          `json:"task_id"`
	ClaimRevision    int64           `json:"claim_revision"`
	State            string          `json:"state"`
	EvidenceKind     string          `json:"evidence_kind"`
	EvidenceHash     string          `json:"evidence_hash"`
	BaselinePresent  bool            `json:"baseline_present"`
	UniqueThreadPin  bool            `json:"unique_thread_pin"`
	AfterBaseline    bool            `json:"after_baseline"`
	LineageValid     bool            `json:"lineage_valid"`
	Evidence         json.RawMessage `json:"-"`
}

type taskCaptureWire struct {
	TaskID           string    `json:"task_id"`
	SourceInstanceID string    `json:"source_instance_id"`
	GenerationID     string    `json:"generation_id"`
	Provider         string    `json:"provider"`
	Mode             string    `json:"mode"`
	StartedAt        time.Time `json:"started_at"`
	BaselineHash     string    `json:"baseline_hash"`
}

type claimWire struct {
	SourceInstanceID string `json:"source_instance_id"`
	GenerationID     string `json:"generation_id"`
	EventKey         string `json:"event_key"`
	TaskID           string `json:"task_id"`
	ClaimRevision    int64  `json:"claim_revision"`
	Status           string `json:"status"`
	EvidenceKind     string `json:"evidence_kind"`
	EvidenceHash     string `json:"evidence_hash"`
	BaselinePresent  bool   `json:"baseline_present"`
	UniqueThreadPin  bool   `json:"unique_thread_pin"`
	AfterBaseline    bool   `json:"after_baseline"`
	LineageValid     bool   `json:"lineage_valid"`
}

// RecordTaskCapture persists the provider baseline before task execution.
// The per-generation primary key makes transcript and terminal_snapshot modes
// mutually exclusive for each task/source generation while still allowing a
// machine-global task to capture every root in an accounting source set.
// Outbox delivery remains blocked by ListDueOutbox until the source has an
// unambiguous workspace assignment.
func (s *Store) RecordTaskCapture(ctx context.Context, capture TaskCapture) (bool, error) {
	created, err := s.RecordTaskCaptures(ctx, []TaskCapture{capture})
	return created > 0, err
}

// RecordTaskCaptures atomically persists every root baseline selected for one
// task and opens a durable pending-accounting gap for each generation. A crash
// after task start therefore remains fail-closed until finish resolves every
// root; a partial multi-root capture can never be committed.
func (s *Store) RecordTaskCaptures(ctx context.Context, captures []TaskCapture) (int, error) {
	if err := s.EnsureCollectable(); err != nil {
		return 0, err
	}
	if len(captures) == 0 {
		return 0, errors.New("at least one task capture is required")
	}
	payloads := make([][]byte, len(captures))
	first := captures[0]
	for index, capture := range captures {
		if err := validateTaskCapture(capture); err != nil {
			return 0, err
		}
		if capture.TaskID != first.TaskID || capture.Provider != first.Provider || capture.Mode != first.Mode || !capture.StartedAt.Equal(first.StartedAt) {
			return 0, fmt.Errorf("%w: task capture batch identity mismatch", ErrCaptureConflict)
		}
		payload, err := json.Marshal(taskCaptureWire{
			TaskID:           capture.TaskID,
			SourceInstanceID: capture.SourceInstanceID,
			GenerationID:     capture.GenerationID,
			Provider:         capture.Provider,
			Mode:             capture.Mode,
			StartedAt:        capture.StartedAt,
			BaselineHash:     capture.BaselineHash,
		})
		if err != nil {
			return 0, fmt.Errorf("marshal task capture: %w", err)
		}
		payloads[index] = payload
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin task capture: %w", err)
	}
	defer tx.Rollback()
	for _, capture := range captures {
		if err := ensureGenerationActive(ctx, tx, capture.SourceInstanceID, capture.GenerationID); err != nil {
			return 0, err
		}
	}
	var taskProvider, taskMode string
	var taskStartedAt int64
	err = tx.QueryRowContext(ctx, `
		SELECT provider, mode, started_at FROM task_captures
		WHERE task_id = ? LIMIT 1`, first.TaskID,
	).Scan(&taskProvider, &taskMode, &taskStartedAt)
	if err == nil && (taskProvider != first.Provider || taskMode != first.Mode || taskStartedAt != first.StartedAt.UTC().UnixMilli()) {
		return 0, fmt.Errorf("%w: task_id=%s mode mismatch", ErrCaptureConflict, first.TaskID)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("load task capture mode: %w", err)
	}
	now := s.now().UTC()
	created := 0
	for index, capture := range captures {
		var existingMode, existingHash string
		err = tx.QueryRowContext(ctx, `
			SELECT mode, baseline_hash FROM task_captures
			WHERE generation_id = ? AND task_id = ?`, capture.GenerationID, capture.TaskID,
		).Scan(&existingMode, &existingHash)
		if err == nil {
			if existingMode == capture.Mode && existingHash == capture.BaselineHash {
				continue
			}
			return 0, fmt.Errorf("%w: task_id=%s", ErrCaptureConflict, capture.TaskID)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("load task capture: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO task_captures (
				task_id, source_instance_id, generation_id, provider, mode, started_at,
				baseline_hash, baseline_json, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			capture.TaskID, capture.SourceInstanceID, capture.GenerationID, capture.Provider, capture.Mode,
			capture.StartedAt.UTC().UnixMilli(), capture.BaselineHash, string(capture.Baseline), now.UnixMilli(),
		); err != nil {
			return 0, fmt.Errorf("insert task capture: %w", err)
		}
		if err := enqueueGeneric(ctx, tx, "task_capture", capture.TaskID, capture.SourceInstanceID,
			capture.GenerationID, capture.TaskID, 1, payloads[index], now); err != nil {
			return 0, err
		}
		detail, _ := json.Marshal(map[string]any{"mode": capture.Mode, "started_at": capture.StartedAt})
		if err := recordTaskGapTx(ctx, tx, TaskGap{
			SourceInstanceID: capture.SourceInstanceID, GenerationID: capture.GenerationID,
			TaskID: capture.TaskID, Provider: capture.Provider, Reason: TaskGapAccountingPending, Detail: detail,
		}, now); err != nil {
			return 0, err
		}
		created++
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit task capture: %w", err)
	}
	return created, s.secureFiles()
}

func (s *Store) RecordTaskGap(ctx context.Context, gap TaskGap) error {
	if err := validateTaskGap(gap); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin task accounting gap: %w", err)
	}
	defer tx.Rollback()
	if err := ensureGenerationActive(ctx, tx, gap.SourceInstanceID, gap.GenerationID); err != nil {
		return err
	}
	if err := recordTaskGapTx(ctx, tx, gap, s.now().UTC()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit task accounting gap: %w", err)
	}
	return s.secureFiles()
}

func recordTaskGapTx(ctx context.Context, tx *sql.Tx, gap TaskGap, now time.Time) error {
	if err := validateTaskGap(gap); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO task_accounting_gap (
			source_instance_id, generation_id, task_id, provider, reason,
			detail_json, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(generation_id, task_id, reason) DO UPDATE SET
			detail_json = excluded.detail_json,
			updated_at = excluded.updated_at,
			resolved_at = NULL`,
		gap.SourceInstanceID, gap.GenerationID, gap.TaskID, gap.Provider, gap.Reason,
		[]byte(gap.Detail), now.UnixMilli(), now.UnixMilli(),
	)
	if err != nil {
		return fmt.Errorf("record task accounting gap: %w", err)
	}
	return nil
}

func (s *Store) ResolveTaskGaps(ctx context.Context, sourceInstanceID, generationID, taskID string) error {
	if err := validateWireUUID("source_instance_id", sourceInstanceID); err != nil {
		return err
	}
	if err := validateWireUUID("generation_id", generationID); err != nil {
		return err
	}
	if err := validateWireUUID("task_id", taskID); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE task_accounting_gap
		   SET resolved_at = ?, updated_at = ?
		 WHERE source_instance_id = ? AND generation_id = ? AND task_id = ?
		   AND resolved_at IS NULL`,
		s.now().UTC().UnixMilli(), s.now().UTC().UnixMilli(), sourceInstanceID, generationID, taskID,
	)
	if err != nil {
		return fmt.Errorf("resolve task accounting gaps: %w", err)
	}
	return s.secureFiles()
}

func (s *Store) UnresolvedTaskGapReasons(ctx context.Context, sourceInstanceID, generationID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT reason FROM task_accounting_gap
		 WHERE source_instance_id = ? AND generation_id = ? AND resolved_at IS NULL
		 ORDER BY CASE WHEN reason = ? THEN 1 ELSE 0 END, created_at, reason`,
		sourceInstanceID, generationID, TaskGapAccountingPending,
	)
	if err != nil {
		return nil, fmt.Errorf("list unresolved task accounting gaps: %w", err)
	}
	defer rows.Close()
	var reasons []string
	for rows.Next() {
		var reason string
		if err := rows.Scan(&reason); err != nil {
			return nil, fmt.Errorf("scan unresolved task accounting gap: %w", err)
		}
		reasons = append(reasons, reason)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate unresolved task accounting gaps: %w", err)
	}
	return reasons, nil
}

// RecordClaim supports claim-before-event by keying claims to the generation
// and event key without a foreign key to usage_events. The server remains the
// authority for claim_conflict overlays and resolution_seq.
func (s *Store) RecordClaim(ctx context.Context, claim Claim) (bool, error) {
	if err := s.EnsureCollectable(); err != nil {
		return false, err
	}
	if err := validateClaim(claim); err != nil {
		return false, err
	}
	payload, err := json.Marshal(claimWire{
		SourceInstanceID: claim.SourceInstanceID,
		GenerationID:     claim.GenerationID,
		EventKey:         claim.EventKey,
		TaskID:           claim.TaskID,
		ClaimRevision:    claim.ClaimRevision,
		Status:           claim.State,
		EvidenceKind:     claim.EvidenceKind,
		EvidenceHash:     claim.EvidenceHash,
		BaselinePresent:  claim.BaselinePresent,
		UniqueThreadPin:  claim.UniqueThreadPin,
		AfterBaseline:    claim.AfterBaseline,
		LineageValid:     claim.LineageValid,
	})
	if err != nil {
		return false, fmt.Errorf("marshal claim: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin claim: %w", err)
	}
	defer tx.Rollback()
	if err := ensureGenerationActive(ctx, tx, claim.SourceInstanceID, claim.GenerationID); err != nil {
		return false, err
	}
	var existingRevision int64
	var existingState, existingHash string
	err = tx.QueryRowContext(ctx, `
		SELECT claim_revision, state, evidence_hash
		FROM claims
		WHERE generation_id = ? AND event_key = ? AND task_id = ?`,
		claim.GenerationID, claim.EventKey, claim.TaskID,
	).Scan(&existingRevision, &existingState, &existingHash)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO claims (
				generation_id, event_key, task_id, claim_revision, state,
				evidence_hash, evidence_json, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			claim.GenerationID, claim.EventKey, claim.TaskID, claim.ClaimRevision, claim.State,
			claim.EvidenceHash, string(claim.Evidence), s.now().UTC().UnixMilli(),
		); err != nil {
			return false, fmt.Errorf("insert claim: %w", err)
		}
	} else if err != nil {
		return false, fmt.Errorf("load claim revision: %w", err)
	} else {
		if claim.ClaimRevision < existingRevision {
			return false, nil
		}
		if claim.ClaimRevision == existingRevision {
			if claim.EvidenceHash != existingHash || claim.State != existingState {
				return false, fmt.Errorf("%w: event_key=%s task_id=%s revision=%d",
					ErrClaimConflict, claim.EventKey, claim.TaskID, claim.ClaimRevision)
			}
			return false, nil
		}
		if !validClaimTransition(existingState, claim.State) {
			return false, fmt.Errorf("%w: claim %s -> %s", ErrInvalidTransition, existingState, claim.State)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE claims
			SET claim_revision = ?, state = ?, evidence_hash = ?, evidence_json = ?, updated_at = ?, acked_at = NULL
			WHERE generation_id = ? AND event_key = ? AND task_id = ?`,
			claim.ClaimRevision, claim.State, claim.EvidenceHash, string(claim.Evidence), s.now().UTC().UnixMilli(),
			claim.GenerationID, claim.EventKey, claim.TaskID,
		); err != nil {
			return false, fmt.Errorf("update claim: %w", err)
		}
	}
	now := s.now().UTC()
	dedupeKey := claim.EventKey + "\x00" + claim.TaskID
	if err := enqueueGeneric(ctx, tx, "claim", dedupeKey, claim.SourceInstanceID, claim.GenerationID,
		claim.EventKey, claim.ClaimRevision, payload, now); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit claim: %w", err)
	}
	return true, s.secureFiles()
}

func ensureGenerationActive(ctx context.Context, tx *sql.Tx, sourceInstanceID, generationID string) error {
	var state string
	if err := tx.QueryRowContext(ctx, `
		SELECT state FROM usage_generations
		WHERE source_instance_id = ? AND generation_id = ?`, sourceInstanceID, generationID).Scan(&state); err != nil {
		return fmt.Errorf("load usage generation: %w", err)
	}
	if state != "active" {
		return ErrSourceRevoked
	}
	return nil
}

func enqueueGeneric(
	ctx context.Context,
	tx *sql.Tx,
	kind, dedupeKey, sourceInstanceID, generationID, eventKey string,
	revision int64,
	payload []byte,
	now time.Time,
) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO outbox (
			kind, dedupe_key, source_instance_id, generation_id, event_key, source_revision,
			payload_json, attempts, created_at, next_attempt_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?, ?)
		ON CONFLICT(generation_id, kind, dedupe_key, source_revision) DO NOTHING`,
		kind, dedupeKey, sourceInstanceID, generationID, eventKey, revision, string(payload), now.UnixMilli(), now.UnixMilli(),
	)
	if err != nil {
		return fmt.Errorf("enqueue %s: %w", kind, err)
	}
	return nil
}

func validateTaskCapture(capture TaskCapture) error {
	if err := validateWireUUID("task_id", capture.TaskID); err != nil {
		return err
	}
	if err := validateWireUUID("source_instance_id", capture.SourceInstanceID); err != nil {
		return err
	}
	if err := validateWireUUID("generation_id", capture.GenerationID); err != nil {
		return err
	}
	if strings.TrimSpace(capture.Provider) == "" {
		return errors.New("task capture identity is required")
	}
	if capture.Mode != "transcript" && capture.Mode != "terminal_snapshot" {
		return fmt.Errorf("unknown task capture mode %q", capture.Mode)
	}
	if capture.StartedAt.IsZero() || !json.Valid(capture.Baseline) {
		return errors.New("task capture requires started_at, baseline hash and valid baseline JSON")
	}
	if err := validateWireHash("baseline_hash", capture.BaselineHash); err != nil {
		return err
	}
	return nil
}

func validateTaskGap(gap TaskGap) error {
	if err := validateWireUUID("source_instance_id", gap.SourceInstanceID); err != nil {
		return err
	}
	if err := validateWireUUID("generation_id", gap.GenerationID); err != nil {
		return err
	}
	if err := validateWireUUID("task_id", gap.TaskID); err != nil {
		return err
	}
	if strings.TrimSpace(gap.Provider) == "" || strings.TrimSpace(gap.Reason) == "" {
		return errors.New("task accounting gap provider and reason are required")
	}
	if len(gap.Detail) == 0 || !json.Valid(gap.Detail) {
		return errors.New("task accounting gap detail must be valid JSON")
	}
	return nil
}

func validateClaim(claim Claim) error {
	if err := validateWireUUID("source_instance_id", claim.SourceInstanceID); err != nil {
		return err
	}
	if err := validateWireUUID("generation_id", claim.GenerationID); err != nil {
		return err
	}
	if err := validateWireUUID("task_id", claim.TaskID); err != nil {
		return err
	}
	if err := validateWireHash("event_key", claim.EventKey); err != nil {
		return err
	}
	if err := validateWireHash("evidence_hash", claim.EvidenceHash); err != nil {
		return err
	}
	if strings.TrimSpace(claim.EvidenceKind) == "" {
		return errors.New("claim identity and evidence hash are required")
	}
	if claim.ClaimRevision < 1 || !json.Valid(claim.Evidence) {
		return errors.New("claim revision must be positive and evidence must be valid JSON")
	}
	switch claim.State {
	case "pending", "active", "released":
		if claim.State == "active" &&
			(!claim.BaselinePresent || !claim.UniqueThreadPin || !claim.AfterBaseline || !claim.LineageValid) {
			return errors.New("active claim requires complete normalized evidence")
		}
	default:
		return fmt.Errorf("unknown claim state %q", claim.State)
	}
	switch claim.EvidenceKind {
	case "claude", "codex", "terminal_snapshot":
		return nil
	default:
		return fmt.Errorf("unknown claim evidence kind %q", claim.EvidenceKind)
	}
}

func validClaimTransition(from, to string) bool {
	switch from {
	case "pending":
		return to == "active" || to == "released"
	case "active":
		return to == "active" || to == "released"
	default:
		return false
	}
}
