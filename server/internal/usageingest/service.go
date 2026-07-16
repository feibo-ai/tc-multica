package usageingest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type Beginner interface {
	Begin(context.Context) (pgx.Tx, error)
}

type Runtime struct {
	WorkspaceID string
	RuntimeID   string
	Provider    string
	OwnerID     string
}

type Service struct {
	DB  Beginner
	Now func() time.Time
}

func New(db Beginner) *Service {
	return &Service{DB: db, Now: time.Now}
}

type identity struct {
	ScopeID                    string
	OldestCorrectableAt        time.Time
	HandoverAt                 *time.Time
	AccountingGenerationID     string
	AccountingGenerationStatus string
}

type resolution struct {
	Seq             int64
	EffectiveState  string
	AttributionKind string
	PayloadConflict bool
	ClaimConflict   bool
	Pending         bool
	ActiveClaimTask string
	ReasonCode      string
}

func (s *Service) Ingest(ctx context.Context, runtime Runtime, req Request) (Response, error) {
	response := Response{SchemaVersion: SchemaVersion, Outcomes: make([]Outcome, len(req.Rows))}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return response, fmt.Errorf("begin usage v2 ingest: %w", err)
	}
	defer tx.Rollback(ctx)

	identity, err := s.authorizeIdentity(ctx, tx, runtime, req.Registration)
	if err != nil {
		return response, err
	}

	// Captures are task-start evidence and may appear later in the HTTP array
	// than a claim after outbox coalescing. Persist all of them first while
	// preserving response order, then adjudicate event/claim rows.
	for i, row := range req.Rows {
		if row.Kind != "task_capture" {
			continue
		}
		outcome, err := s.ingestTaskCapture(ctx, tx, runtime, req.Registration, row)
		if err != nil {
			return response, err
		}
		response.Outcomes[i] = outcome
	}
	for i, row := range req.Rows {
		if row.Kind == "task_capture" {
			continue
		}
		var outcome Outcome
		switch row.Kind {
		case "event":
			if row.Event.EventAt.Before(identity.OldestCorrectableAt) {
				return response, requestError(http.StatusGone, "usage event is older than oldest_correctable_at")
			}
			outcome, err = s.ingestEvent(ctx, tx, runtime, req.Registration, row)
		case "claim":
			outcome, err = s.ingestClaim(ctx, tx, runtime, req.Registration, row, identity.OldestCorrectableAt)
		}
		if err != nil {
			return response, err
		}
		response.Outcomes[i] = outcome
	}
	if err := tx.Commit(ctx); err != nil {
		return response, fmt.Errorf("commit usage v2 ingest: %w", err)
	}
	return response, nil
}

func (s *Service) RegisterSource(ctx context.Context, runtime Runtime, reg Registration) (RegistrationResponse, error) {
	response := RegistrationResponse{
		SchemaVersion:       SchemaVersion,
		SourceInstanceID:    reg.SourceInstanceID,
		GenerationID:        reg.GenerationID,
		Assignment:          "assigned",
		UsageIngestVersions: SupportedVersions(),
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return response, fmt.Errorf("begin usage source registration: %w", err)
	}
	defer tx.Rollback(ctx)
	registered, err := s.registerIdentity(ctx, tx, runtime, reg)
	if err != nil {
		return response, err
	}
	response.HandoverAt = registered.HandoverAt
	response.OldestCorrectableAt = registered.OldestCorrectableAt
	response.AccountingGenerationID = registered.AccountingGenerationID
	response.AccountingGenerationStatus = registered.AccountingGenerationStatus
	if err := tx.Commit(ctx); err != nil {
		return response, fmt.Errorf("commit usage source registration: %w", err)
	}
	return response, nil
}

func (s *Service) RecordCoverage(ctx context.Context, runtime Runtime, req CoverageRequest) (CoverageResponse, error) {
	response := CoverageResponse{SchemaVersion: SchemaVersion}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return response, fmt.Errorf("begin usage v2 coverage: %w", err)
	}
	defer tx.Rollback(ctx)
	registered, err := s.authorizeIdentity(ctx, tx, runtime, req.Registration)
	if err != nil {
		return response, err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO usage_source_coverage (
			generation_id, source_instance_id, coverage_start_at, closed_through,
			health_state, reason_code, last_observed_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, now())
		ON CONFLICT (generation_id) DO UPDATE SET
			source_instance_id = EXCLUDED.source_instance_id,
			coverage_start_at = EXCLUDED.coverage_start_at,
			closed_through = EXCLUDED.closed_through,
			health_state = EXCLUDED.health_state,
			reason_code = EXCLUDED.reason_code,
			last_observed_at = EXCLUDED.last_observed_at,
			updated_at = now()`,
		req.GenerationID, req.SourceInstanceID, req.CoverageStartAt, req.ClosedThrough,
		req.HealthState, req.ReasonCode, req.LastObservedAt,
	)
	if err != nil {
		return response, fmt.Errorf("persist usage v2 coverage: %w", err)
	}
	if err := tx.QueryRow(ctx,
		`SELECT refresh_usage_legacy_compat_coverage($1, $2, $3)`,
		registered.ScopeID, req.FromHour, req.ToHour,
	).Scan(&response.RefreshedRows); err != nil {
		return response, fmt.Errorf("refresh usage v2 compat coverage: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return response, fmt.Errorf("commit usage v2 coverage: %w", err)
	}
	return response, nil
}

func (s *Service) TransferClaim(ctx context.Context, runtime Runtime, req ClaimTransferRequest) (ClaimTransferResponse, error) {
	response := ClaimTransferResponse{
		Status: "accepted", OldTaskID: req.ExpectedOldTaskID, NewTaskID: req.NewTaskID,
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return response, fmt.Errorf("begin usage claim transfer: %w", err)
	}
	defer tx.Rollback(ctx)
	registered, err := s.authorizeIdentity(ctx, tx, runtime, req.Registration)
	if err != nil {
		return response, err
	}
	newOwnerID, newAgentID, newProjectID, err := loadTaskSnapshot(ctx, tx, runtime, req.NewTaskID)
	if err != nil {
		return response, err
	}
	var captureMode, captureProvider, captureSource, captureGeneration string
	var captureStartedAt time.Time
	if err := tx.QueryRow(ctx, `
		SELECT mode, provider, source_instance_id::text, generation_id::text, started_at
		  FROM usage_task_capture WHERE task_id = $1 AND generation_id = $2`, req.NewTaskID, req.GenerationID,
	).Scan(&captureMode, &captureProvider, &captureSource, &captureGeneration, &captureStartedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return response, requestError(http.StatusBadRequest, "claim transfer requires a matching new task_capture")
		}
		return response, fmt.Errorf("load claim transfer task capture: %w", err)
	}
	if captureProvider != req.Provider || captureSource != req.SourceInstanceID || captureGeneration != req.GenerationID ||
		(req.EvidenceKind == "terminal_snapshot") != (captureMode == "terminal_snapshot") {
		return response, requestError(http.StatusBadRequest, "claim transfer task_capture identity or mode mismatch")
	}
	if captureStartedAt.Before(registered.OldestCorrectableAt) {
		return response, requestError(http.StatusGone, "claim transfer is older than oldest_correctable_at")
	}

	var currentTaskID, currentStatus, currentEvidenceKind string
	var currentClaimRevision int64
	var oldOwner, oldAgent, oldProject pgtype.UUID
	if err := tx.QueryRow(ctx, `
		SELECT task_id::text, claim_revision, status, evidence_kind,
		       owner_id_snapshot, agent_id_snapshot, project_id_snapshot
		  FROM usage_event_claim
		 WHERE generation_id = $1 AND event_key = $2
		 FOR UPDATE`, req.GenerationID, req.EventKey,
	).Scan(&currentTaskID, &currentClaimRevision, &currentStatus, &currentEvidenceKind, &oldOwner, &oldAgent, &oldProject); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return response, requestError(http.StatusConflict, "claim transfer CAS failed")
		}
		return response, fmt.Errorf("load claim transfer state: %w", err)
	}
	currentResolution, err := loadResolution(ctx, tx, req.GenerationID, req.EventKey)
	if err != nil {
		return response, fmt.Errorf("load claim transfer resolution: %w", err)
	}
	if currentTaskID != req.ExpectedOldTaskID || currentClaimRevision != req.ExpectedClaimRevision ||
		currentResolution.Seq != req.ExpectedResolutionSeq || currentStatus != "active" ||
		currentResolution.EffectiveState == "tombstoned" {
		return response, requestError(http.StatusConflict, "claim transfer CAS failed")
	}
	if _, err := tx.Exec(ctx, `
		UPDATE usage_event_claim SET
			task_id = $3, claim_revision = $4, status = 'active',
			evidence_kind = $5, evidence_hash = $6,
			baseline_present = $7, unique_thread_pin = $8,
			after_baseline = $9, lineage_valid = $10,
			owner_id_snapshot = $11, agent_id_snapshot = $12,
			project_id_snapshot = $13
		 WHERE generation_id = $1 AND event_key = $2`,
		req.GenerationID, req.EventKey, req.NewTaskID, req.ExpectedClaimRevision+1,
		req.EvidenceKind, req.EvidenceHash, req.BaselinePresent, req.UniqueThreadPin,
		req.AfterBaseline, req.LineageValid, nullableUUID(newOwnerID), nullableUUID(newAgentID),
		nullableUUID(newProjectID),
	); err != nil {
		return response, fmt.Errorf("update transferred usage claim: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE usage_event_claim_conflict SET resolved_at = now()
		 WHERE generation_id = $1 AND event_key = $2
		   AND canonical_task_id = $3 AND candidate_task_id = $4
		   AND resolved_at IS NULL`,
		req.GenerationID, req.EventKey, req.ExpectedOldTaskID, req.NewTaskID,
	); err != nil {
		return response, fmt.Errorf("resolve transferred usage claim conflict: %w", err)
	}
	if err := enqueueTransferDirty(ctx, tx, req.GenerationID, req.EventKey,
		uuidString(oldOwner), uuidString(oldAgent), uuidString(oldProject),
		newOwnerID, newAgentID, newProjectID, currentEvidenceKind, req.EvidenceKind,
	); err != nil {
		return response, err
	}
	resultingResolution, err := refreshResolution(ctx, tx, req.GenerationID, req.EventKey, true)
	if err != nil {
		return response, err
	}
	if resultingResolution.Seq != req.ExpectedResolutionSeq+1 {
		return response, fmt.Errorf("claim transfer resolution sequence advanced unexpectedly")
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO usage_claim_transfer_audit (
			generation_id, event_key, old_task_id, new_task_id,
			expected_claim_revision, expected_resolution_seq,
			resulting_claim_revision, resulting_resolution_seq,
			reason, transferred_by
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		req.GenerationID, req.EventKey, req.ExpectedOldTaskID, req.NewTaskID,
		req.ExpectedClaimRevision, req.ExpectedResolutionSeq,
		req.ExpectedClaimRevision+1, resultingResolution.Seq, req.Reason,
		nullableUUID(runtime.OwnerID),
	); err != nil {
		return response, fmt.Errorf("record usage claim transfer audit: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return response, fmt.Errorf("commit usage claim transfer: %w", err)
	}
	response.ResultingClaimRevision = req.ExpectedClaimRevision + 1
	response.ResultingResolutionSeq = resultingResolution.Seq
	response.EffectiveState = resultingResolution.EffectiveState
	return response, nil
}

func (s *Service) RevokeGeneration(ctx context.Context, runtime Runtime, req GenerationRevokeRequest) (GenerationRevokeResponse, error) {
	response := GenerationRevokeResponse{
		Status: "revoked", SourceInstanceID: req.SourceInstanceID, GenerationID: req.GenerationID,
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return response, fmt.Errorf("begin usage generation revoke: %w", err)
	}
	defer tx.Rollback(ctx)
	if _, err := s.authorizeIdentity(ctx, tx, runtime, req.Registration); err != nil {
		return response, err
	}
	revocationResult, err := tx.Exec(ctx, `
		INSERT INTO usage_generation_revocation (
			generation_id, workspace_id, runtime_id, provider, reason
		) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (generation_id) DO NOTHING`,
		req.GenerationID, runtime.WorkspaceID, runtime.RuntimeID, req.Provider, req.Reason,
	)
	if err != nil {
		return response, fmt.Errorf("record usage generation revocation: %w", err)
	}
	if revocationResult.RowsAffected() == 0 {
		return response, requestError(http.StatusGone, "usage generation is revoked")
	}
	if _, err := tx.Exec(ctx, `
		UPDATE usage_accounting_generation SET status = 'revoked'
		 WHERE id IN (
			SELECT accounting_generation_id
			  FROM usage_accounting_generation_member
			 WHERE source_generation_id = $1
		 ) AND status <> 'revoked'`, req.GenerationID,
	); err != nil {
		return response, fmt.Errorf("revoke accounting generation: %w", err)
	}
	generationResult, err := tx.Exec(ctx, `
		UPDATE usage_generation
		   SET status = 'revoked', revoked_at = now()
		 WHERE id = $1 AND source_instance_id = $2 AND status = 'active'`,
		req.GenerationID, req.SourceInstanceID,
	)
	if err != nil {
		return response, fmt.Errorf("revoke usage generation: %w", err)
	}
	if generationResult.RowsAffected() != 1 {
		return response, requestError(http.StatusConflict, "usage generation revoke CAS failed")
	}
	sourceResult, err := tx.Exec(ctx, `
		UPDATE usage_source_instance
		   SET status = 'revoked', revoked_at = now()
		 WHERE id = $1 AND status = 'active'`, req.SourceInstanceID,
	)
	if err != nil {
		return response, fmt.Errorf("revoke usage source: %w", err)
	}
	if sourceResult.RowsAffected() != 1 {
		return response, requestError(http.StatusConflict, "usage source revoke CAS failed")
	}
	if err := tx.Commit(ctx); err != nil {
		return response, fmt.Errorf("commit usage generation revoke: %w", err)
	}
	return response, nil
}

func (s *Service) RevokeSourceSet(ctx context.Context, runtime Runtime, req SourceSetRevokeRequest) (SourceSetRevokeResponse, error) {
	response := SourceSetRevokeResponse{
		SchemaVersion: SchemaVersion,
		Status:        "revoked",
		SourceSetHash: req.SourceSetHash,
		Revoked:       make([]RevokedSourceGeneration, 0, len(req.Registrations)),
	}
	if err := ValidateSourceSetRevoke(req); err != nil {
		return response, requestError(http.StatusBadRequest, err.Error())
	}
	provider := req.Registrations[0].Provider
	if runtime.Provider != provider {
		return response, requestError(http.StatusNotFound, "usage source not found")
	}
	registrations := append([]Registration(nil), req.Registrations...)
	slices.SortFunc(registrations, func(left, right Registration) int {
		return strings.Compare(left.SourceInstanceID, right.SourceInstanceID)
	})
	sourceIDs := make([]string, 0, len(registrations))
	generationIDs := make([]string, 0, len(registrations))
	for _, registration := range registrations {
		response.Revoked = append(response.Revoked, RevokedSourceGeneration{
			SourceInstanceID: registration.SourceInstanceID,
			GenerationID:     registration.GenerationID,
		})
		sourceIDs = append(sourceIDs, registration.SourceInstanceID)
		generationIDs = append(generationIDs, registration.GenerationID)
	}

	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return response, fmt.Errorf("begin usage source-set revoke: %w", err)
	}
	defer tx.Rollback(ctx)
	var terminalRevocations int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM usage_generation_revocation
		 WHERE generation_id = ANY($1::uuid[])
		   AND workspace_id = $2 AND runtime_id = $3 AND provider = $4`,
		generationIDs, runtime.WorkspaceID, runtime.RuntimeID, provider,
	).Scan(&terminalRevocations); err != nil {
		return response, fmt.Errorf("load terminal usage source-set revocations: %w", err)
	}
	if terminalRevocations == len(generationIDs) {
		response.Status = "already_revoked"
		if err := tx.Commit(ctx); err != nil {
			return response, fmt.Errorf("commit terminal usage source-set revoke replay: %w", err)
		}
		return response, nil
	}
	var scopeID, currentHash string
	if err := tx.QueryRow(ctx, `
		SELECT id::text, COALESCE(source_set_hash, '')
		  FROM usage_accounting_scope
		 WHERE workspace_id = $1 AND runtime_id = $2 AND provider = $3
		 FOR UPDATE`, runtime.WorkspaceID, runtime.RuntimeID, provider,
	).Scan(&scopeID, &currentHash); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return response, requestError(http.StatusNotFound, "usage accounting scope not found")
		}
		return response, fmt.Errorf("load usage source-set revoke scope: %w", err)
	}

	activeCount := 0
	revokedCount := 0
	for _, registration := range registrations {
		var sourceScope, sourceKind, sourceStatus string
		var generationSource, parserVersion, taxonomyVersion, generationStatus string
		var revoked bool
		err := tx.QueryRow(ctx, `
			SELECT source.scope_id::text, source.source_kind, source.status,
			       generation.source_instance_id::text, generation.parser_version,
			       generation.taxonomy_version, generation.status,
			       EXISTS (
			           SELECT 1 FROM usage_generation_revocation revocation
			            WHERE revocation.generation_id = generation.id
			              AND revocation.workspace_id = $3
			              AND revocation.runtime_id = $4
			              AND revocation.provider = $5
			       )
			  FROM usage_source_instance source
			  JOIN usage_generation generation
			    ON generation.source_instance_id = source.id AND generation.id = $2
			 WHERE source.id = $1
			 FOR UPDATE OF source, generation`, registration.SourceInstanceID,
			registration.GenerationID, runtime.WorkspaceID, runtime.RuntimeID, provider,
		).Scan(&sourceScope, &sourceKind, &sourceStatus, &generationSource,
			&parserVersion, &taxonomyVersion, &generationStatus, &revoked)
		if errors.Is(err, pgx.ErrNoRows) {
			return response, requestError(http.StatusNotFound, "usage source registration not found")
		}
		if err != nil {
			return response, fmt.Errorf("load usage source-set revoke member: %w", err)
		}
		if sourceScope != scopeID || generationSource != registration.SourceInstanceID {
			return response, requestError(http.StatusNotFound, "usage source not found")
		}
		if sourceKind != registration.SourceKind || parserVersion != registration.ParserVersion ||
			taxonomyVersion != registration.TaxonomyVersion {
			return response, requestError(http.StatusConflict, "usage source generation contract mismatch")
		}
		switch {
		case sourceStatus == "active" && generationStatus == "active" && !revoked:
			activeCount++
		case sourceStatus == "revoked" && generationStatus == "revoked" && revoked:
			revokedCount++
		default:
			return response, requestError(http.StatusConflict, "source-set revoke found a partially transitioned member")
		}
	}
	if revokedCount == len(registrations) {
		response.Status = "already_revoked"
		if err := tx.Commit(ctx); err != nil {
			return response, fmt.Errorf("commit idempotent usage source-set revoke: %w", err)
		}
		return response, nil
	}
	if activeCount != len(registrations) || currentHash != req.SourceSetHash {
		return response, requestError(http.StatusConflict, "source-set revoke does not match the current active source set")
	}
	var currentSourceCount int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM usage_source_instance
		 WHERE scope_id = $1 AND status = 'active'`, scopeID,
	).Scan(&currentSourceCount); err != nil {
		return response, fmt.Errorf("count current usage source set: %w", err)
	}
	if currentSourceCount != len(registrations) {
		return response, requestError(http.StatusConflict, "source-set revoke must cover every active source")
	}
	var accountingGenerationID string
	if err := tx.QueryRow(ctx, `
		SELECT generation.id::text
		  FROM usage_accounting_generation generation
		 WHERE generation.scope_id = $1
		   AND generation.source_set_hash = $2
		   AND generation.status = 'active'
		   AND (
		       SELECT count(*) FROM usage_accounting_generation_member member
		        WHERE member.accounting_generation_id = generation.id
		   ) = $3
		   AND NOT EXISTS (
		       SELECT 1 FROM unnest($4::uuid[], $5::uuid[]) requested(source_id, generation_id)
		        WHERE NOT EXISTS (
		            SELECT 1 FROM usage_accounting_generation_member member
		             WHERE member.accounting_generation_id = generation.id
		               AND member.source_instance_id = requested.source_id
		               AND member.source_generation_id = requested.generation_id
		        )
		   )
		 ORDER BY generation.created_at DESC LIMIT 1 FOR UPDATE`,
		scopeID, req.SourceSetHash, len(registrations), sourceIDs, generationIDs,
	).Scan(&accountingGenerationID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return response, requestError(http.StatusConflict, "source-set revoke has no matching active accounting generation")
		}
		return response, fmt.Errorf("load source-set revoke accounting generation: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO usage_generation_revocation (
			generation_id, workspace_id, runtime_id, provider, reason
		)
		SELECT generation_id, $2, $3, $4, $5 FROM unnest($1::uuid[]) generation_id
		ON CONFLICT (generation_id) DO NOTHING`, generationIDs, runtime.WorkspaceID,
		runtime.RuntimeID, provider, req.Reason,
	); err != nil {
		return response, fmt.Errorf("record usage source-set revocations: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE usage_accounting_generation SET status = 'revoked'
		 WHERE id = $1 AND status = 'active'`, accountingGenerationID,
	); err != nil {
		return response, fmt.Errorf("revoke usage source-set accounting generation: %w", err)
	}
	now := s.Now().UTC()
	if result, err := tx.Exec(ctx, `
		UPDATE usage_generation SET status = 'revoked', revoked_at = $2
		 WHERE id = ANY($1::uuid[]) AND status = 'active'`, generationIDs, now,
	); err != nil {
		return response, fmt.Errorf("revoke usage source-set generations: %w", err)
	} else if result.RowsAffected() != int64(len(generationIDs)) {
		return response, requestError(http.StatusConflict, "usage source-set generation revoke CAS failed")
	}
	if result, err := tx.Exec(ctx, `
		UPDATE usage_source_instance SET status = 'revoked', revoked_at = $2
		 WHERE id = ANY($1::uuid[]) AND status = 'active'`, sourceIDs, now,
	); err != nil {
		return response, fmt.Errorf("revoke usage source-set sources: %w", err)
	} else if result.RowsAffected() != int64(len(sourceIDs)) {
		return response, requestError(http.StatusConflict, "usage source-set source revoke CAS failed")
	}
	if err := tx.Commit(ctx); err != nil {
		return response, fmt.Errorf("commit usage source-set revoke: %w", err)
	}
	return response, nil
}

func (s *Service) RotateSourceSet(ctx context.Context, runtime Runtime, req SourceSetRotationRequest) (SourceSetRotationResponse, error) {
	response := SourceSetRotationResponse{SchemaVersion: SchemaVersion, Status: "scheduled"}
	if err := ValidateSourceSetRotation(req); err != nil {
		return response, requestError(http.StatusBadRequest, err.Error())
	}
	if runtime.Provider != req.Registrations[0].Provider {
		return response, requestError(http.StatusNotFound, "usage source not found")
	}
	now := s.Now().UTC()
	nextUTC := now.Truncate(time.Hour).Add(time.Hour)
	if req.EffectiveFrom.Before(nextUTC) {
		return response, requestError(http.StatusBadRequest, "effective_from must be a future UTC hour")
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return response, fmt.Errorf("begin usage source-set rotation: %w", err)
	}
	defer tx.Rollback(ctx)

	var scopeID, provider, currentHash string
	var handoverAt pgtype.Timestamptz
	if err := tx.QueryRow(ctx, `
		SELECT id::text, provider, COALESCE(source_set_hash, ''), handover_at
		  FROM usage_accounting_scope
		 WHERE workspace_id = $1 AND runtime_id = $2
		 FOR UPDATE`, runtime.WorkspaceID, runtime.RuntimeID,
	).Scan(&scopeID, &provider, &currentHash, &handoverAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return response, requestError(http.StatusNotFound, "usage accounting scope not found")
		}
		return response, fmt.Errorf("load usage source-set rotation scope: %w", err)
	}
	if provider != runtime.Provider || provider != req.Registrations[0].Provider {
		return response, requestError(http.StatusNotFound, "usage source not found")
	}
	if currentHash != req.ExpectedSourceSetHash {
		return response, requestError(http.StatusConflict, "source-set rotation expected hash does not match current scope")
	}
	if !handoverAt.Valid || req.EffectiveFrom.Before(handoverAt.Time.UTC()) {
		return response, requestError(http.StatusConflict, "source-set rotation cannot precede the immutable handover")
	}

	nextHash := req.Registrations[0].SourceSetHash
	var existingRotationID, existingStatus, existingExpectedHash, existingNextHash string
	var existingEffective time.Time
	var existingPreviousGeneration, existingNextGeneration string
	err = tx.QueryRow(ctx, `
		SELECT id::text, status, expected_source_set_hash, next_source_set_hash,
		       effective_from, previous_accounting_generation_id::text,
		       next_accounting_generation_id::text
		  FROM usage_source_set_rotation
		 WHERE scope_id = $1 AND status = 'scheduled'
		 FOR UPDATE`, scopeID,
	).Scan(&existingRotationID, &existingStatus, &existingExpectedHash, &existingNextHash,
		&existingEffective, &existingPreviousGeneration, &existingNextGeneration)
	if err == nil {
		if existingExpectedHash != req.ExpectedSourceSetHash || existingNextHash != nextHash ||
			!existingEffective.Equal(req.EffectiveFrom) {
			return response, requestError(http.StatusConflict, "a different source-set rotation is already scheduled")
		}
		response.RotationID = existingRotationID
		response.Status = existingStatus
		response.PreviousSourceSetHash = existingExpectedHash
		response.NextSourceSetHash = existingNextHash
		response.PreviousAccountingGeneration = existingPreviousGeneration
		response.NextAccountingGeneration = existingNextGeneration
		response.EffectiveFrom = existingEffective.UTC()
		if err := tx.Commit(ctx); err != nil {
			return response, fmt.Errorf("commit idempotent usage source-set rotation: %w", err)
		}
		return response, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return response, fmt.Errorf("load scheduled usage source-set rotation: %w", err)
	}

	var previousAccountingGeneration string
	if err := tx.QueryRow(ctx, `
		SELECT id::text FROM usage_accounting_generation
		 WHERE scope_id = $1 AND source_set_hash = $2 AND status = 'active'
		 ORDER BY created_at DESC LIMIT 1 FOR UPDATE`, scopeID, currentHash,
	).Scan(&previousAccountingGeneration); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return response, requestError(http.StatusConflict, "current source set has no active accounting generation")
		}
		return response, fmt.Errorf("load current accounting generation: %w", err)
	}

	for _, registration := range req.Registrations {
		var sourceScope, sourceKind, sourceStatus string
		err := tx.QueryRow(ctx, `
			SELECT scope_id::text, source_kind, status
			  FROM usage_source_instance WHERE id = $1 FOR UPDATE`, registration.SourceInstanceID,
		).Scan(&sourceScope, &sourceKind, &sourceStatus)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			if _, err := tx.Exec(ctx, `
				INSERT INTO usage_source_instance (id, scope_id, source_kind, status)
				VALUES ($1, $2, $3, 'staged')`, registration.SourceInstanceID, scopeID, registration.SourceKind); err != nil {
				return response, fmt.Errorf("stage usage source: %w", err)
			}
		case err != nil:
			return response, fmt.Errorf("load rotation usage source: %w", err)
		case sourceScope != scopeID:
			return response, requestError(http.StatusNotFound, "usage source not found")
		case sourceKind != registration.SourceKind:
			return response, requestError(http.StatusConflict, "usage source identity is immutable")
		case sourceStatus != "active":
			return response, requestError(http.StatusGone, "usage source is revoked or already staged")
		}

		var generationSource, parserVersion, taxonomyVersion, generationStatus string
		err = tx.QueryRow(ctx, `
			SELECT source_instance_id::text, parser_version, taxonomy_version, status
			  FROM usage_generation WHERE id = $1 FOR UPDATE`, registration.GenerationID,
		).Scan(&generationSource, &parserVersion, &taxonomyVersion, &generationStatus)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			if sourceStatus == "active" {
				return response, requestError(http.StatusConflict, "retained sources must retain their active generation")
			}
			oldestCorrectable := now.Add(-90 * 24 * time.Hour)
			if _, err := tx.Exec(ctx, `
				INSERT INTO usage_generation (
					id, source_instance_id, parser_version, taxonomy_version,
					status, oldest_correctable_at
				) VALUES ($1, $2, $3, $4, 'staged', $5)`,
				registration.GenerationID, registration.SourceInstanceID,
				registration.ParserVersion, registration.TaxonomyVersion, oldestCorrectable,
			); err != nil {
				return response, fmt.Errorf("stage usage generation: %w", err)
			}
		case err != nil:
			return response, fmt.Errorf("load rotation usage generation: %w", err)
		case generationSource != registration.SourceInstanceID:
			return response, requestError(http.StatusNotFound, "usage generation not found")
		case generationStatus != "active":
			return response, requestError(http.StatusGone, "usage generation is revoked or already staged")
		case parserVersion != registration.ParserVersion || taxonomyVersion != registration.TaxonomyVersion:
			return response, requestError(http.StatusConflict, "usage generation contract is immutable")
		}
	}

	var nextAccountingGeneration string
	if err := tx.QueryRow(ctx, `
		INSERT INTO usage_accounting_generation (scope_id, source_set_hash)
		VALUES ($1, $2) RETURNING id::text`, scopeID, nextHash,
	).Scan(&nextAccountingGeneration); err != nil {
		return response, fmt.Errorf("create scheduled accounting generation: %w", err)
	}
	for _, registration := range req.Registrations {
		if _, err := tx.Exec(ctx, `
			INSERT INTO usage_accounting_generation_member (
				accounting_generation_id, source_instance_id, source_generation_id
			) VALUES ($1, $2, $3)`, nextAccountingGeneration,
			registration.SourceInstanceID, registration.GenerationID,
		); err != nil {
			return response, fmt.Errorf("populate scheduled accounting generation: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE usage_accounting_generation SET status = 'scheduled' WHERE id = $1`,
		nextAccountingGeneration,
	); err != nil {
		return response, fmt.Errorf("seal scheduled accounting generation: %w", err)
	}

	var rotationID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO usage_source_set_rotation (
			scope_id, expected_source_set_hash, next_source_set_hash,
			previous_accounting_generation_id, next_accounting_generation_id,
			effective_from, reason, created_by
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING id::text`, scopeID, currentHash, nextHash,
		previousAccountingGeneration, nextAccountingGeneration, req.EffectiveFrom,
		req.Reason, nullableUUID(runtime.OwnerID),
	).Scan(&rotationID); err != nil {
		return response, fmt.Errorf("record usage source-set rotation: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		SELECT schedule_usage_source_set_selection($1, $2, $3, $4, $5, $6)`,
		scopeID, req.EffectiveFrom, nextHash, nextAccountingGeneration,
		req.Reason, nullableUUID(runtime.OwnerID),
	); err != nil {
		return response, fmt.Errorf("schedule usage source-set selection: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return response, fmt.Errorf("commit usage source-set rotation: %w", err)
	}
	response.RotationID = rotationID
	response.PreviousSourceSetHash = currentHash
	response.NextSourceSetHash = nextHash
	response.PreviousAccountingGeneration = previousAccountingGeneration
	response.NextAccountingGeneration = nextAccountingGeneration
	response.EffectiveFrom = req.EffectiveFrom.UTC()
	return response, nil
}

func (s *Service) applyDueSourceSetRotation(ctx context.Context, tx pgx.Tx, runtime Runtime, provider string) error {
	var scopeID, currentHash string
	err := tx.QueryRow(ctx, `
		SELECT id::text, COALESCE(source_set_hash, '')
		  FROM usage_accounting_scope
		 WHERE workspace_id = $1 AND runtime_id = $2 AND provider = $3
		 FOR UPDATE`, runtime.WorkspaceID, runtime.RuntimeID, provider,
	).Scan(&scopeID, &currentHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load due usage source-set rotation scope: %w", err)
	}
	var rotationID, expectedHash, nextHash, previousGeneration, nextGeneration string
	err = tx.QueryRow(ctx, `
		SELECT id::text, expected_source_set_hash, next_source_set_hash,
		       previous_accounting_generation_id::text, next_accounting_generation_id::text
		  FROM usage_source_set_rotation
		 WHERE scope_id = $1 AND status = 'scheduled' AND effective_from <= $2
		 ORDER BY effective_from LIMIT 1 FOR UPDATE`, scopeID, s.Now().UTC(),
	).Scan(&rotationID, &expectedHash, &nextHash, &previousGeneration, &nextGeneration)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load due usage source-set rotation: %w", err)
	}
	if currentHash != expectedHash {
		return requestError(http.StatusConflict, "scheduled source-set rotation no longer matches current scope")
	}
	if _, err := tx.Exec(ctx, `
		UPDATE usage_accounting_generation SET status = 'retired'
		 WHERE id = $1 AND status = 'active'`, previousGeneration,
	); err != nil {
		return fmt.Errorf("retire previous accounting generation: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO usage_generation_revocation (
			generation_id, workspace_id, runtime_id, provider, reason
		)
		SELECT old_member.source_generation_id, $3, $4, $5,
		       'source removed by scheduled source-set rotation ' || $6
		  FROM usage_accounting_generation_member old_member
		 WHERE old_member.accounting_generation_id = $1
		   AND NOT EXISTS (
		       SELECT 1 FROM usage_accounting_generation_member next_member
		        WHERE next_member.accounting_generation_id = $2
		          AND next_member.source_instance_id = old_member.source_instance_id
		   )
		ON CONFLICT (generation_id) DO NOTHING`, previousGeneration, nextGeneration,
		runtime.WorkspaceID, runtime.RuntimeID, provider, rotationID,
	); err != nil {
		return fmt.Errorf("record rotated generation revocations: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE usage_generation generation
		   SET status = 'revoked', revoked_at = $3
		  FROM usage_accounting_generation_member old_member
		 WHERE old_member.accounting_generation_id = $1
		   AND generation.id = old_member.source_generation_id
		   AND generation.status = 'active'
		   AND NOT EXISTS (
		       SELECT 1 FROM usage_accounting_generation_member next_member
		        WHERE next_member.accounting_generation_id = $2
		          AND next_member.source_instance_id = old_member.source_instance_id
		   )`, previousGeneration, nextGeneration, s.Now().UTC(),
	); err != nil {
		return fmt.Errorf("revoke removed usage generations: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE usage_source_instance source
		   SET status = 'revoked', revoked_at = $3
		  FROM usage_accounting_generation_member old_member
		 WHERE old_member.accounting_generation_id = $1
		   AND source.id = old_member.source_instance_id
		   AND source.status = 'active'
		   AND NOT EXISTS (
		       SELECT 1 FROM usage_accounting_generation_member next_member
		        WHERE next_member.accounting_generation_id = $2
		          AND next_member.source_instance_id = old_member.source_instance_id
		   )`, previousGeneration, nextGeneration, s.Now().UTC(),
	); err != nil {
		return fmt.Errorf("revoke removed usage sources: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE usage_source_instance source SET status = 'active', revoked_at = NULL
		  FROM usage_accounting_generation_member member
		 WHERE member.accounting_generation_id = $1
		   AND source.id = member.source_instance_id AND source.status = 'staged'`, nextGeneration,
	); err != nil {
		return fmt.Errorf("activate staged usage sources: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE usage_generation generation SET status = 'active', revoked_at = NULL
		  FROM usage_accounting_generation_member member
		 WHERE member.accounting_generation_id = $1
		   AND generation.id = member.source_generation_id AND generation.status = 'staged'`, nextGeneration,
	); err != nil {
		return fmt.Errorf("activate staged usage generations: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE usage_accounting_scope SET source_set_hash = $2 WHERE id = $1`, scopeID, nextHash); err != nil {
		return fmt.Errorf("activate rotated usage source set: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE usage_accounting_generation SET status = 'active'
		 WHERE id = $1 AND status = 'scheduled'`, nextGeneration,
	); err != nil {
		return fmt.Errorf("activate rotated accounting generation: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE usage_source_set_rotation
		   SET status = 'applied', applied_at = $2
		 WHERE id = $1 AND status = 'scheduled'`, rotationID, s.Now().UTC(),
	); err != nil {
		return fmt.Errorf("complete usage source-set rotation: %w", err)
	}
	return nil
}

func (s *Service) registerIdentity(ctx context.Context, tx pgx.Tx, runtime Runtime, reg Registration) (identity, error) {
	if runtime.Provider != reg.Provider {
		return identity{}, requestError(http.StatusNotFound, "usage source not found")
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO usage_accounting_scope (
			workspace_id, runtime_id, provider, source_set_hash
		) VALUES ($1, $2, $3, $4)
		ON CONFLICT (workspace_id, runtime_id) DO NOTHING`,
		runtime.WorkspaceID, runtime.RuntimeID, reg.Provider, reg.SourceSetHash,
	); err != nil {
		return identity{}, fmt.Errorf("create usage accounting scope: %w", err)
	}
	if err := s.applyDueSourceSetRotation(ctx, tx, runtime, reg.Provider); err != nil {
		return identity{}, err
	}
	var scopeID, provider, sourceSetHash string
	var handoverAt pgtype.Timestamptz
	if err := tx.QueryRow(ctx, `
		SELECT id::text, provider, COALESCE(source_set_hash, ''), handover_at
		  FROM usage_accounting_scope
		 WHERE workspace_id = $1 AND runtime_id = $2
		 FOR UPDATE`, runtime.WorkspaceID, runtime.RuntimeID,
	).Scan(&scopeID, &provider, &sourceSetHash, &handoverAt); err != nil {
		return identity{}, fmt.Errorf("load usage accounting scope: %w", err)
	}
	if provider != reg.Provider {
		return identity{}, requestError(http.StatusNotFound, "usage source not found")
	}
	if sourceSetHash != reg.SourceSetHash {
		var revoked bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM usage_generation_revocation WHERE generation_id = $1
			)`, reg.GenerationID,
		).Scan(&revoked); err != nil {
			return identity{}, fmt.Errorf("check usage generation revocation during source-set mismatch: %w", err)
		}
		if revoked {
			return identity{}, requestError(http.StatusGone, "usage generation is revoked")
		}
		var activeAccountingGenerations int
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM usage_accounting_generation
			 WHERE scope_id = $1 AND status = 'active'`, scopeID,
		).Scan(&activeAccountingGenerations); err != nil {
			return identity{}, fmt.Errorf("check active accounting generations: %w", err)
		}
		if activeAccountingGenerations != 0 {
			return identity{}, sourceSetConflictError(sourceSetHash)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE usage_accounting_scope SET source_set_hash = $2 WHERE id = $1`,
			scopeID, reg.SourceSetHash,
		); err != nil {
			return identity{}, fmt.Errorf("rotate usage source set: %w", err)
		}
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO usage_source_instance (id, scope_id, source_kind)
		VALUES ($1, $2, $3)
		ON CONFLICT (id) DO NOTHING`, reg.SourceInstanceID, scopeID, reg.SourceKind); err != nil {
		return identity{}, fmt.Errorf("register usage source: %w", err)
	}
	var sourceScopeID, sourceStatus, sourceKind string
	if err := tx.QueryRow(ctx, `
		SELECT scope_id::text, status, source_kind FROM usage_source_instance WHERE id = $1 FOR UPDATE`,
		reg.SourceInstanceID,
	).Scan(&sourceScopeID, &sourceStatus, &sourceKind); err != nil {
		return identity{}, fmt.Errorf("load usage source: %w", err)
	}
	if sourceScopeID != scopeID {
		return identity{}, requestError(http.StatusNotFound, "usage source not found")
	}
	if sourceKind != reg.SourceKind {
		return identity{}, requestError(http.StatusConflict, "usage source identity is immutable")
	}
	if sourceStatus != "active" {
		return identity{}, requestError(http.StatusGone, "usage source is revoked")
	}

	var revoked bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM usage_generation_revocation WHERE generation_id = $1)`, reg.GenerationID).Scan(&revoked); err != nil {
		return identity{}, fmt.Errorf("check usage generation revocation: %w", err)
	}
	if revoked {
		return identity{}, requestError(http.StatusGone, "usage generation is revoked")
	}
	var generationSource, parserVersion, taxonomyVersion, generationStatus string
	var oldestCorrectable time.Time
	err := tx.QueryRow(ctx, `
		SELECT source_instance_id::text, parser_version, taxonomy_version, status, oldest_correctable_at
		  FROM usage_generation WHERE id = $1 FOR UPDATE`, reg.GenerationID,
	).Scan(&generationSource, &parserVersion, &taxonomyVersion, &generationStatus, &oldestCorrectable)
	if errors.Is(err, pgx.ErrNoRows) {
		var activeGeneration string
		activeErr := tx.QueryRow(ctx, `
			SELECT id::text FROM usage_generation
			 WHERE source_instance_id = $1 AND status = 'active'`, reg.SourceInstanceID,
		).Scan(&activeGeneration)
		if activeErr == nil {
			return identity{}, requestError(http.StatusConflict, "source already has a different active generation")
		}
		if !errors.Is(activeErr, pgx.ErrNoRows) {
			return identity{}, fmt.Errorf("load active usage generation: %w", activeErr)
		}
		oldestCorrectable = s.Now().UTC().Add(-90 * 24 * time.Hour)
		if _, err := tx.Exec(ctx, `
			INSERT INTO usage_generation (
				id, source_instance_id, parser_version, taxonomy_version,
				oldest_correctable_at
			) VALUES ($1, $2, $3, $4, $5)`,
			reg.GenerationID, reg.SourceInstanceID, reg.ParserVersion, reg.TaxonomyVersion,
			oldestCorrectable,
		); err != nil {
			return identity{}, fmt.Errorf("register usage generation: %w", err)
		}
	} else if err != nil {
		return identity{}, fmt.Errorf("load usage generation: %w", err)
	} else {
		if generationSource != reg.SourceInstanceID {
			return identity{}, requestError(http.StatusNotFound, "usage generation not found")
		}
		if generationStatus != "active" {
			return identity{}, requestError(http.StatusGone, "usage generation is revoked")
		}
		if parserVersion != reg.ParserVersion || taxonomyVersion != reg.TaxonomyVersion {
			return identity{}, requestError(http.StatusConflict, "usage generation contract is immutable")
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE usage_source_instance SET last_seen_at = now() WHERE id = $1`, reg.SourceInstanceID); err != nil {
		return identity{}, fmt.Errorf("touch usage source: %w", err)
	}
	accountingGenerationID, accountingStatus, err := ensureAccountingGeneration(ctx, tx, scopeID, reg)
	if err != nil {
		return identity{}, err
	}
	if reg.RequestedHandoverAt != nil {
		if handoverAt.Valid && !handoverAt.Time.Equal(*reg.RequestedHandoverAt) {
			return identity{}, requestError(http.StatusConflict, "handover_at is immutable")
		}
		if !handoverAt.Valid && accountingStatus == "active" {
			if _, err := tx.Exec(ctx, `UPDATE usage_accounting_scope SET handover_at = $2 WHERE id = $1`, scopeID, reg.RequestedHandoverAt); err != nil {
				return identity{}, requestError(http.StatusConflict, "handover_at must be a future UTC hour")
			}
			handoverAt = pgtype.Timestamptz{Time: reg.RequestedHandoverAt.UTC(), Valid: true}
		}
	}
	// Selection history becomes authoritative only after the complete source
	// set has sealed an active accounting generation and the immutable
	// handover boundary exists. Keeping this in the registration transaction
	// prevents a pending first root from exposing an open selection tail and
	// makes the last-root activation, handover, and initial legacy tail atomic.
	if accountingStatus == "active" && handoverAt.Valid {
		if _, err := tx.Exec(ctx,
			`SELECT initialize_usage_accounting_selection($1, 'v2 source-set handshake')`,
			scopeID,
		); err != nil {
			return identity{}, fmt.Errorf("initialize usage accounting selection: %w", err)
		}
	}
	var handover *time.Time
	if handoverAt.Valid {
		value := handoverAt.Time.UTC()
		handover = &value
	}
	return identity{
		ScopeID: scopeID, OldestCorrectableAt: oldestCorrectable.UTC(), HandoverAt: handover,
		AccountingGenerationID: accountingGenerationID, AccountingGenerationStatus: accountingStatus,
	}, nil
}

func (s *Service) authorizeIdentity(ctx context.Context, tx pgx.Tx, runtime Runtime, reg Registration) (identity, error) {
	if runtime.Provider != reg.Provider {
		return identity{}, requestError(http.StatusNotFound, "usage source not found")
	}
	if err := s.applyDueSourceSetRotation(ctx, tx, runtime, reg.Provider); err != nil {
		return identity{}, err
	}
	var result identity
	var workspaceID, runtimeID, provider, sourceSetHash, sourceKind, sourceStatus string
	var generationSource, parserVersion, taxonomyVersion, generationStatus string
	var handoverAt pgtype.Timestamptz
	err := tx.QueryRow(ctx, `
		SELECT sc.id::text, sc.workspace_id::text, sc.runtime_id::text, sc.provider,
		       COALESCE(sc.source_set_hash, ''), sc.handover_at,
		       si.source_kind, si.status,
		       g.source_instance_id::text, g.parser_version, g.taxonomy_version,
		       g.status, g.oldest_correctable_at, ag.id::text
		  FROM usage_source_instance si
		  JOIN usage_accounting_scope sc ON sc.id = si.scope_id
		  JOIN usage_generation g
		    ON g.source_instance_id = si.id AND g.id = $2
		  JOIN usage_accounting_generation ag
		    ON ag.scope_id = sc.id
		   AND ag.source_set_hash = sc.source_set_hash
		   AND ag.status = 'active'
		  JOIN usage_accounting_generation_member member
		    ON member.accounting_generation_id = ag.id
		   AND member.source_instance_id = si.id
		   AND member.source_generation_id = g.id
		 WHERE si.id = $1
		 ORDER BY ag.created_at DESC
		 LIMIT 1
		 FOR UPDATE OF si, g`, reg.SourceInstanceID, reg.GenerationID,
	).Scan(
		&result.ScopeID, &workspaceID, &runtimeID, &provider, &sourceSetHash, &handoverAt,
		&sourceKind, &sourceStatus, &generationSource, &parserVersion, &taxonomyVersion,
		&generationStatus, &result.OldestCorrectableAt, &result.AccountingGenerationID,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		var revoked bool
		if checkErr := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM usage_generation_revocation WHERE generation_id = $1)`, reg.GenerationID).Scan(&revoked); checkErr != nil {
			return identity{}, fmt.Errorf("check usage generation revocation: %w", checkErr)
		}
		if revoked {
			return identity{}, requestError(http.StatusGone, "usage generation is revoked")
		}
		return identity{}, requestError(http.StatusNotFound, "usage source registration not found")
	}
	if err != nil {
		return identity{}, fmt.Errorf("authorize usage source generation: %w", err)
	}
	if workspaceID != runtime.WorkspaceID || runtimeID != runtime.RuntimeID || provider != reg.Provider || generationSource != reg.SourceInstanceID {
		return identity{}, requestError(http.StatusNotFound, "usage source not found")
	}
	if sourceSetHash != reg.SourceSetHash || sourceKind != reg.SourceKind || parserVersion != reg.ParserVersion || taxonomyVersion != reg.TaxonomyVersion {
		return identity{}, requestError(http.StatusConflict, "usage source generation contract mismatch")
	}
	if sourceStatus != "active" || generationStatus != "active" {
		return identity{}, requestError(http.StatusGone, "usage source generation is revoked")
	}
	result.OldestCorrectableAt = result.OldestCorrectableAt.UTC()
	result.AccountingGenerationStatus = "active"
	if handoverAt.Valid {
		value := handoverAt.Time.UTC()
		result.HandoverAt = &value
	}
	return result, nil
}

func ensureAccountingGeneration(ctx context.Context, tx pgx.Tx, scopeID string, reg Registration) (string, string, error) {
	rows, err := tx.Query(ctx, `
		SELECT id::text FROM usage_source_instance
		 WHERE scope_id = $1 AND status = 'active'
		 ORDER BY id::text`, scopeID)
	if err != nil {
		return "", "", fmt.Errorf("load active usage source set: %w", err)
	}
	var activeSources []string
	for rows.Next() {
		var sourceID string
		if err := rows.Scan(&sourceID); err != nil {
			rows.Close()
			return "", "", fmt.Errorf("scan active usage source set: %w", err)
		}
		activeSources = append(activeSources, sourceID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", "", fmt.Errorf("iterate active usage source set: %w", err)
	}
	rows.Close()
	expectedSources := append([]string(nil), reg.SourceInstanceIDs...)
	slices.Sort(expectedSources)
	for _, activeSource := range activeSources {
		if !slices.Contains(expectedSources, activeSource) {
			return "", "", requestError(http.StatusConflict, "source_set does not cover every active root")
		}
	}
	if !slices.Equal(activeSources, expectedSources) {
		return "", "pending_source_set", nil
	}

	var accountingGenerationID string
	err = tx.QueryRow(ctx, `
		SELECT ag.id::text
		  FROM usage_accounting_generation ag
		 WHERE ag.scope_id = $1
		   AND ag.source_set_hash = $2
		   AND ag.status = 'active'
		   AND NOT EXISTS (
		       SELECT 1 FROM usage_source_instance si
		        LEFT JOIN usage_generation g
		          ON g.source_instance_id = si.id AND g.status = 'active'
		        LEFT JOIN usage_accounting_generation_member member
		          ON member.accounting_generation_id = ag.id
		         AND member.source_instance_id = si.id
		         AND member.source_generation_id = g.id
		       WHERE si.scope_id = ag.scope_id AND si.status = 'active'
		         AND member.source_instance_id IS NULL
		   )
		 ORDER BY ag.created_at DESC
		 LIMIT 1`, scopeID, reg.SourceSetHash,
	).Scan(&accountingGenerationID)
	if err == nil {
		return accountingGenerationID, "active", nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", "", fmt.Errorf("load active accounting generation: %w", err)
	}

	err = tx.QueryRow(ctx, `
		SELECT id::text FROM usage_accounting_generation
		 WHERE scope_id = $1 AND source_set_hash = $2 AND status = 'draft'
		 ORDER BY created_at
		 LIMIT 1
		 FOR UPDATE`, scopeID, reg.SourceSetHash,
	).Scan(&accountingGenerationID)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := tx.QueryRow(ctx, `
			INSERT INTO usage_accounting_generation (scope_id, source_set_hash)
			VALUES ($1, $2) RETURNING id::text`, scopeID, reg.SourceSetHash,
		).Scan(&accountingGenerationID); err != nil {
			return "", "", fmt.Errorf("create accounting generation: %w", err)
		}
	} else if err != nil {
		return "", "", fmt.Errorf("load draft accounting generation: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO usage_accounting_generation_member (
			accounting_generation_id, source_instance_id, source_generation_id
		)
		SELECT $1, si.id, g.id
		  FROM usage_source_instance si
		  JOIN usage_generation g
		    ON g.source_instance_id = si.id AND g.status = 'active'
		 WHERE si.scope_id = $2 AND si.status = 'active'
		ON CONFLICT (accounting_generation_id, source_instance_id) DO NOTHING`,
		accountingGenerationID, scopeID,
	); err != nil {
		return "", "", fmt.Errorf("populate accounting generation members: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE usage_accounting_generation SET status = 'active' WHERE id = $1`,
		accountingGenerationID,
	); err != nil {
		return "", "", fmt.Errorf("activate accounting generation: %w", err)
	}
	return accountingGenerationID, "active", nil
}

func (s *Service) ingestTaskCapture(ctx context.Context, tx pgx.Tx, runtime Runtime, reg Registration, row Row) (Outcome, error) {
	outcome := Outcome{ClientRowID: row.ClientRowID, Kind: row.Kind}
	capture := row.TaskCapture
	if capture.Provider != reg.Provider {
		return outcome, requestError(http.StatusBadRequest, "task_capture provider does not match batch provider")
	}
	if _, _, _, err := loadTaskSnapshot(ctx, tx, runtime, capture.TaskID); err != nil {
		return outcome, err
	}
	var taskProvider, taskMode string
	var taskStartedAt time.Time
	err := tx.QueryRow(ctx, `
		SELECT provider, mode, started_at FROM usage_task_capture
		WHERE task_id = $1 LIMIT 1`, capture.TaskID,
	).Scan(&taskProvider, &taskMode, &taskStartedAt)
	if err == nil && (taskProvider != capture.Provider || taskMode != capture.Mode || !taskStartedAt.Equal(capture.StartedAt)) {
		outcome.Status = "claim_conflict"
		outcome.ReasonCode = "task_capture_mode_conflict"
		return outcome, nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return outcome, fmt.Errorf("load usage task capture mode: %w", err)
	}
	var sourceID, generationID, provider, mode, baselineHash string
	var startedAt time.Time
	err = tx.QueryRow(ctx, `
		SELECT source_instance_id::text, generation_id::text, provider, mode, started_at, baseline_hash
		  FROM usage_task_capture WHERE task_id = $1 AND generation_id = $2`, capture.TaskID, reg.GenerationID,
	).Scan(&sourceID, &generationID, &provider, &mode, &startedAt, &baselineHash)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, err := tx.Exec(ctx, `
			INSERT INTO usage_task_capture (
				task_id, source_instance_id, generation_id, provider, mode, started_at, baseline_hash
			) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			capture.TaskID, reg.SourceInstanceID, reg.GenerationID, capture.Provider,
			capture.Mode, capture.StartedAt, capture.BaselineHash,
		); err != nil {
			return outcome, fmt.Errorf("insert usage task capture: %w", err)
		}
		outcome.Status = "accepted"
		return outcome, nil
	}
	if err != nil {
		return outcome, fmt.Errorf("load usage task capture: %w", err)
	}
	if sourceID == reg.SourceInstanceID && generationID == reg.GenerationID && provider == capture.Provider && mode == capture.Mode && startedAt.Equal(capture.StartedAt) && baselineHash == capture.BaselineHash {
		outcome.Status = "duplicate"
		return outcome, nil
	}
	outcome.Status = "claim_conflict"
	outcome.ReasonCode = "task_capture_mode_or_baseline_conflict"
	return outcome, nil
}

func (s *Service) ingestEvent(ctx context.Context, tx pgx.Tx, runtime Runtime, reg Registration, row Row) (Outcome, error) {
	outcome := Outcome{ClientRowID: row.ClientRowID, Kind: row.Kind}
	event := row.Event
	var terminal bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM usage_event_tombstone
			 WHERE generation_id = $1 AND event_key = $2
		)`, reg.GenerationID, event.EventKey,
	).Scan(&terminal); err != nil {
		return outcome, fmt.Errorf("check usage event tombstone: %w", err)
	}
	if terminal {
		outcome.Status = "terminal"
		outcome.EffectiveState = "tombstoned"
		if res, err := loadResolution(ctx, tx, reg.GenerationID, event.EventKey); err == nil {
			setResolutionOutcome(&outcome, res)
		}
		return outcome, nil
	}

	var currentRevision int64
	var currentHash, currentState string
	err := tx.QueryRow(ctx, `
		SELECT source_revision, payload_hash, source_state
		  FROM usage_event
		 WHERE generation_id = $1 AND event_key = $2
		 FOR UPDATE`, reg.GenerationID, event.EventKey,
	).Scan(&currentRevision, &currentHash, &currentState)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, err := tx.Exec(ctx, `
			INSERT INTO usage_event (
				generation_id, event_key, source_revision, payload_hash, source_state,
				event_at, provider, model_raw, parser_version, taxonomy_version,
				input_uncached_tokens, cache_read_tokens, cache_write_tokens,
				output_tokens, reasoning_tokens, reason_code, evidence_hash,
				owner_id_snapshot, resolves_conflict_hashes
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7, $8, $9, $10,
				$11, $12, $13, $14, $15, $16, $17, $18, $19
			)`,
			reg.GenerationID, event.EventKey, event.SourceRevision, event.PayloadHash, event.SourceState,
			event.EventAt, reg.Provider, event.ModelRaw, reg.ParserVersion, reg.TaxonomyVersion,
			event.InputUncachedTokens, event.CacheReadTokens, event.CacheWriteTokens,
			event.OutputTokens, event.ReasoningTokens, event.ReasonCode, event.EvidenceHash,
			nullableUUID(runtime.OwnerID), stringArray(event.ResolvesConflictHashes),
		); err != nil {
			return outcome, fmt.Errorf("insert usage event: %w", err)
		}
		res, err := refreshResolution(ctx, tx, reg.GenerationID, event.EventKey, true)
		if err != nil {
			return outcome, err
		}
		outcome.Status = "accepted"
		setResolutionOutcome(&outcome, res)
		return outcome, nil
	}
	if err != nil {
		return outcome, fmt.Errorf("load usage event: %w", err)
	}
	if event.SourceRevision < currentRevision {
		outcome.Status = "stale"
		if res, err := loadResolution(ctx, tx, reg.GenerationID, event.EventKey); err == nil {
			setResolutionOutcome(&outcome, res)
		}
		return outcome, nil
	}
	if event.SourceRevision == currentRevision {
		if event.PayloadHash == currentHash {
			outcome.Status = "duplicate"
			if res, err := loadResolution(ctx, tx, reg.GenerationID, event.EventKey); err == nil {
				setResolutionOutcome(&outcome, res)
			}
			return outcome, nil
		}
		result, err := tx.Exec(ctx, `
			INSERT INTO usage_event_revision_conflict (
				generation_id, event_key, source_revision,
				canonical_payload_hash, candidate_payload_hash,
				candidate_source_state, candidate_event_at, candidate_model_raw,
				candidate_parser_version, candidate_taxonomy_version,
				candidate_input_uncached, candidate_cache_read, candidate_cache_write,
				candidate_output, candidate_reasoning
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7, $8, $9, $10,
				$11, $12, $13, $14, $15
			)
			ON CONFLICT (generation_id, event_key, source_revision, candidate_payload_hash)
			DO NOTHING`,
			reg.GenerationID, event.EventKey, event.SourceRevision, currentHash, event.PayloadHash,
			event.SourceState, event.EventAt, event.ModelRaw, reg.ParserVersion, reg.TaxonomyVersion,
			event.InputUncachedTokens, event.CacheReadTokens, event.CacheWriteTokens,
			event.OutputTokens, event.ReasoningTokens,
		)
		if err != nil {
			return outcome, fmt.Errorf("record usage revision conflict: %w", err)
		}
		res, err := refreshResolution(ctx, tx, reg.GenerationID, event.EventKey, result.RowsAffected() > 0)
		if err != nil {
			return outcome, err
		}
		outcome.Status = "revision_conflict"
		outcome.ConflictHashes, err = openConflictHashes(ctx, tx, reg.GenerationID, event.EventKey)
		if err != nil {
			return outcome, err
		}
		setResolutionOutcome(&outcome, res)
		return outcome, nil
	}

	if !validSourceTransition(currentState, event.SourceState) {
		outcome.Status = "revision_conflict"
		outcome.ReasonCode = "invalid_source_state_transition"
		return outcome, nil
	}
	openHashes, err := openConflictHashes(ctx, tx, reg.GenerationID, event.EventKey)
	if err != nil {
		return outcome, err
	}
	if len(openHashes) > 0 {
		currentResolution, err := loadResolution(ctx, tx, reg.GenerationID, event.EventKey)
		if err != nil {
			return outcome, err
		}
		provided := append([]string(nil), event.ResolvesConflictHashes...)
		slices.Sort(openHashes)
		slices.Sort(provided)
		if event.ExpectedResolutionSeq == nil || *event.ExpectedResolutionSeq != currentResolution.Seq || !slices.Equal(openHashes, provided) {
			outcome.Status = "revision_conflict"
			outcome.ReasonCode = "repair_cas_or_conflict_hash_mismatch"
			outcome.ConflictHashes = openHashes
			setResolutionOutcome(&outcome, currentResolution)
			return outcome, nil
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE usage_event SET
			source_revision = $3, payload_hash = $4, source_state = $5,
			event_at = $6, provider = $7, model_raw = $8,
			parser_version = $9, taxonomy_version = $10,
			input_uncached_tokens = $11, cache_read_tokens = $12,
			cache_write_tokens = $13, output_tokens = $14,
			reasoning_tokens = $15, reason_code = $16, evidence_hash = $17,
			owner_id_snapshot = $18, resolves_conflict_hashes = $19
		 WHERE generation_id = $1 AND event_key = $2`,
		reg.GenerationID, event.EventKey, event.SourceRevision, event.PayloadHash, event.SourceState,
		event.EventAt, reg.Provider, event.ModelRaw, reg.ParserVersion, reg.TaxonomyVersion,
		event.InputUncachedTokens, event.CacheReadTokens, event.CacheWriteTokens,
		event.OutputTokens, event.ReasoningTokens, event.ReasonCode, event.EvidenceHash,
		nullableUUID(runtime.OwnerID), stringArray(event.ResolvesConflictHashes),
	); err != nil {
		return outcome, fmt.Errorf("update usage event: %w", err)
	}
	if len(openHashes) > 0 {
		if _, err := tx.Exec(ctx, `
			UPDATE usage_event_revision_conflict SET resolved_at = now()
			 WHERE generation_id = $1 AND event_key = $2 AND resolved_at IS NULL`,
			reg.GenerationID, event.EventKey,
		); err != nil {
			return outcome, fmt.Errorf("resolve usage revision conflicts: %w", err)
		}
	}
	res, err := refreshResolution(ctx, tx, reg.GenerationID, event.EventKey, true)
	if err != nil {
		return outcome, err
	}
	outcome.Status = "accepted"
	setResolutionOutcome(&outcome, res)
	return outcome, nil
}

func (s *Service) ingestClaim(ctx context.Context, tx pgx.Tx, runtime Runtime, reg Registration, row Row, oldestCorrectable time.Time) (Outcome, error) {
	outcome := Outcome{ClientRowID: row.ClientRowID, Kind: row.Kind}
	claim := row.Claim
	ownerID, agentID, projectID, err := loadTaskSnapshot(ctx, tx, runtime, claim.TaskID)
	if err != nil {
		return outcome, err
	}
	var captureMode, captureProvider, captureSource, captureGeneration string
	var captureStartedAt time.Time
	if err := tx.QueryRow(ctx, `
		SELECT mode, provider, source_instance_id::text, generation_id::text, started_at
		  FROM usage_task_capture WHERE task_id = $1 AND generation_id = $2`, claim.TaskID, reg.GenerationID,
	).Scan(&captureMode, &captureProvider, &captureSource, &captureGeneration, &captureStartedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return outcome, requestError(http.StatusBadRequest, "claim requires a matching task_capture")
		}
		return outcome, fmt.Errorf("load claim task capture: %w", err)
	}
	if captureProvider != reg.Provider || captureSource != reg.SourceInstanceID || captureGeneration != reg.GenerationID {
		return outcome, requestError(http.StatusBadRequest, "claim task_capture identity mismatch")
	}
	if (claim.EvidenceKind == "terminal_snapshot") != (captureMode == "terminal_snapshot") {
		return outcome, requestError(http.StatusBadRequest, "claim evidence_kind does not match task_capture mode")
	}
	if captureStartedAt.Before(oldestCorrectable) {
		return outcome, requestError(http.StatusGone, "claim is older than oldest_correctable_at")
	}

	var current Claim
	var currentOwner, currentAgent, currentProject pgtype.UUID
	err = tx.QueryRow(ctx, `
		SELECT event_key, task_id::text, claim_revision, status, evidence_kind,
		       evidence_hash, baseline_present, unique_thread_pin, after_baseline,
		       lineage_valid, owner_id_snapshot, agent_id_snapshot, project_id_snapshot
		  FROM usage_event_claim
		 WHERE generation_id = $1 AND event_key = $2
		 FOR UPDATE`, reg.GenerationID, claim.EventKey,
	).Scan(
		&current.EventKey, &current.TaskID, &current.ClaimRevision, &current.Status,
		&current.EvidenceKind, &current.EvidenceHash, &current.BaselinePresent,
		&current.UniqueThreadPin, &current.AfterBaseline, &current.LineageValid,
		&currentOwner, &currentAgent, &currentProject,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, err := tx.Exec(ctx, `
			INSERT INTO usage_event_claim (
				generation_id, event_key, claim_revision, task_id, status,
				evidence_kind, evidence_hash, baseline_present, unique_thread_pin,
				after_baseline, lineage_valid, owner_id_snapshot, agent_id_snapshot,
				project_id_snapshot
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
			reg.GenerationID, claim.EventKey, claim.ClaimRevision, claim.TaskID, claim.Status,
			claim.EvidenceKind, claim.EvidenceHash, claim.BaselinePresent, claim.UniqueThreadPin,
			claim.AfterBaseline, claim.LineageValid, nullableUUID(ownerID), nullableUUID(agentID),
			nullableUUID(projectID),
		); err != nil {
			return outcome, fmt.Errorf("insert usage claim: %w", err)
		}
		res, err := refreshResolution(ctx, tx, reg.GenerationID, claim.EventKey, true)
		if err != nil {
			return outcome, err
		}
		outcome.Status = "accepted"
		setResolutionOutcome(&outcome, res)
		return outcome, nil
	}
	if err != nil {
		return outcome, fmt.Errorf("load usage claim: %w", err)
	}
	if current.TaskID != claim.TaskID {
		result, err := tx.Exec(ctx, `
			INSERT INTO usage_event_claim_conflict (
				generation_id, event_key, canonical_task_id, candidate_task_id,
				candidate_claim_revision, candidate_evidence_hash
			) VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (generation_id, event_key, candidate_task_id, candidate_claim_revision)
			DO NOTHING`, reg.GenerationID, claim.EventKey, current.TaskID, claim.TaskID,
			claim.ClaimRevision, claim.EvidenceHash,
		)
		if err != nil {
			return outcome, fmt.Errorf("record usage claim conflict: %w", err)
		}
		res, err := refreshResolution(ctx, tx, reg.GenerationID, claim.EventKey, result.RowsAffected() > 0)
		if err != nil {
			return outcome, err
		}
		outcome.Status = "claim_conflict"
		setResolutionOutcome(&outcome, res)
		return outcome, nil
	}
	if claim.ClaimRevision < current.ClaimRevision {
		outcome.Status = "stale"
		if res, err := loadResolution(ctx, tx, reg.GenerationID, claim.EventKey); err == nil {
			setResolutionOutcome(&outcome, res)
		}
		return outcome, nil
	}
	if claim.ClaimRevision == current.ClaimRevision {
		if equalClaim(current, *claim) {
			outcome.Status = "duplicate"
		} else {
			outcome.Status = "claim_conflict"
			outcome.ReasonCode = "same_claim_revision_different_evidence"
		}
		if res, err := loadResolution(ctx, tx, reg.GenerationID, claim.EventKey); err == nil {
			setResolutionOutcome(&outcome, res)
		}
		return outcome, nil
	}
	if !validClaimTransition(current.Status, claim.Status) {
		outcome.Status = "claim_conflict"
		outcome.ReasonCode = "invalid_claim_status_transition"
		return outcome, nil
	}
	if _, err := tx.Exec(ctx, `
		UPDATE usage_event_claim SET
			claim_revision = $3, status = $4, evidence_kind = $5, evidence_hash = $6,
			baseline_present = $7, unique_thread_pin = $8, after_baseline = $9,
			lineage_valid = $10, owner_id_snapshot = $11,
			agent_id_snapshot = $12, project_id_snapshot = $13
		 WHERE generation_id = $1 AND event_key = $2`,
		reg.GenerationID, claim.EventKey, claim.ClaimRevision, claim.Status,
		claim.EvidenceKind, claim.EvidenceHash, claim.BaselinePresent, claim.UniqueThreadPin,
		claim.AfterBaseline, claim.LineageValid, nullableUUID(ownerID), nullableUUID(agentID),
		nullableUUID(projectID),
	); err != nil {
		return outcome, fmt.Errorf("update usage claim: %w", err)
	}
	res, err := refreshResolution(ctx, tx, reg.GenerationID, claim.EventKey, true)
	if err != nil {
		return outcome, err
	}
	outcome.Status = "accepted"
	setResolutionOutcome(&outcome, res)
	return outcome, nil
}

func refreshResolution(ctx context.Context, tx pgx.Tx, generationID, eventKey string, forceAdvance bool) (resolution, error) {
	derived, err := deriveResolution(ctx, tx, generationID, eventKey)
	if err != nil {
		return resolution{}, err
	}
	current, err := loadResolution(ctx, tx, generationID, eventKey)
	if errors.Is(err, pgx.ErrNoRows) {
		derived.Seq = 1
		if _, err := tx.Exec(ctx, `
			INSERT INTO usage_event_resolution (
				generation_id, event_key, resolution_seq, effective_state,
				attribution_kind, payload_conflict, claim_conflict,
				pending_attribution, active_claim_task_id, reason_code
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
			generationID, eventKey, derived.Seq, derived.EffectiveState,
			derived.AttributionKind, derived.PayloadConflict, derived.ClaimConflict,
			derived.Pending, nullableUUID(derived.ActiveClaimTask), derived.ReasonCode,
		); err != nil {
			return resolution{}, fmt.Errorf("insert usage resolution: %w", err)
		}
		return derived, nil
	}
	if err != nil {
		return resolution{}, err
	}
	if !forceAdvance && equalResolutionState(current, derived) {
		return current, nil
	}
	derived.Seq = current.Seq + 1
	if _, err := tx.Exec(ctx, `
		UPDATE usage_event_resolution SET
			resolution_seq = $3, effective_state = $4, attribution_kind = $5,
			payload_conflict = $6, claim_conflict = $7, pending_attribution = $8,
			active_claim_task_id = $9, reason_code = $10
		 WHERE generation_id = $1 AND event_key = $2`,
		generationID, eventKey, derived.Seq, derived.EffectiveState, derived.AttributionKind,
		derived.PayloadConflict, derived.ClaimConflict, derived.Pending,
		nullableUUID(derived.ActiveClaimTask), derived.ReasonCode,
	); err != nil {
		return resolution{}, fmt.Errorf("update usage resolution: %w", err)
	}
	return derived, nil
}

func deriveResolution(ctx context.Context, tx pgx.Tx, generationID, eventKey string) (resolution, error) {
	var result resolution
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM usage_event_revision_conflict
			 WHERE generation_id = $1 AND event_key = $2 AND resolved_at IS NULL
		), EXISTS (
			SELECT 1 FROM usage_event_claim_conflict
			 WHERE generation_id = $1 AND event_key = $2 AND resolved_at IS NULL
		)`, generationID, eventKey,
	).Scan(&result.PayloadConflict, &result.ClaimConflict); err != nil {
		return result, fmt.Errorf("derive usage conflict overlays: %w", err)
	}
	var sourceState string
	eventErr := tx.QueryRow(ctx, `
		SELECT source_state FROM usage_event WHERE generation_id = $1 AND event_key = $2`,
		generationID, eventKey,
	).Scan(&sourceState)
	var claimStatus string
	var claimTaskID string
	claimErr := tx.QueryRow(ctx, `
		SELECT status, task_id::text FROM usage_event_claim
		 WHERE generation_id = $1 AND event_key = $2`, generationID, eventKey,
	).Scan(&claimStatus, &claimTaskID)
	if claimErr != nil && !errors.Is(claimErr, pgx.ErrNoRows) {
		return result, fmt.Errorf("derive usage claim: %w", claimErr)
	}
	if eventErr != nil && !errors.Is(eventErr, pgx.ErrNoRows) {
		return result, fmt.Errorf("derive usage event: %w", eventErr)
	}

	result.AttributionKind = "pending"
	result.Pending = true
	result.EffectiveState = "pending"
	switch {
	case sourceState == "tombstoned":
		result.EffectiveState = "tombstoned"
		result.ReasonCode = "source_tombstone"
	case result.PayloadConflict:
		result.EffectiveState = "conflict"
		result.ReasonCode = "payload_conflict"
	case result.ClaimConflict:
		result.EffectiveState = "conflict"
		result.ReasonCode = "claim_conflict"
	case errors.Is(eventErr, pgx.ErrNoRows):
		result.ReasonCode = "event_pending"
	case sourceState == "conflict":
		result.EffectiveState = "conflict"
		result.ReasonCode = "source_conflict"
	case sourceState == "pending":
		result.ReasonCode = "source_pending"
	case claimStatus == "pending":
		result.ReasonCode = "claim_pending"
	case claimStatus == "active":
		result.EffectiveState = "countable"
		result.AttributionKind = "task"
		result.Pending = false
		result.ActiveClaimTask = claimTaskID
	case claimStatus == "released" || errors.Is(claimErr, pgx.ErrNoRows):
		result.EffectiveState = "countable"
		result.AttributionKind = "ambient"
		result.Pending = false
	default:
		result.ReasonCode = "attribution_pending"
	}
	return result, nil
}

func loadResolution(ctx context.Context, tx pgx.Tx, generationID, eventKey string) (resolution, error) {
	var result resolution
	var activeClaim pgtype.UUID
	err := tx.QueryRow(ctx, `
		SELECT resolution_seq, effective_state, attribution_kind,
		       payload_conflict, claim_conflict, pending_attribution,
		       active_claim_task_id, reason_code
		  FROM usage_event_resolution
		 WHERE generation_id = $1 AND event_key = $2`, generationID, eventKey,
	).Scan(&result.Seq, &result.EffectiveState, &result.AttributionKind,
		&result.PayloadConflict, &result.ClaimConflict, &result.Pending,
		&activeClaim, &result.ReasonCode)
	if err != nil {
		return result, err
	}
	if activeClaim.Valid {
		result.ActiveClaimTask = activeClaim.String()
	}
	return result, nil
}

func openConflictHashes(ctx context.Context, tx pgx.Tx, generationID, eventKey string) ([]string, error) {
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT candidate_payload_hash
		  FROM usage_event_revision_conflict
		 WHERE generation_id = $1 AND event_key = $2 AND resolved_at IS NULL
		 ORDER BY candidate_payload_hash`, generationID, eventKey)
	if err != nil {
		return nil, fmt.Errorf("load usage conflict hashes: %w", err)
	}
	defer rows.Close()
	var hashes []string
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			return nil, fmt.Errorf("scan usage conflict hash: %w", err)
		}
		hashes = append(hashes, hash)
	}
	return hashes, rows.Err()
}

func loadTaskSnapshot(ctx context.Context, tx pgx.Tx, runtime Runtime, taskID string) (string, string, string, error) {
	var ownerID, agentID, projectID string
	err := tx.QueryRow(ctx, `
		SELECT COALESCE(a.owner_id::text, ''), q.agent_id::text,
		       COALESCE(i.project_id::text, '')
		  FROM agent_task_queue q
		  JOIN agent a ON a.id = q.agent_id
		  LEFT JOIN issue i ON i.id = q.issue_id
		 WHERE q.id = $1
		   AND q.runtime_id = $2
		   AND a.workspace_id = $3`, taskID, runtime.RuntimeID, runtime.WorkspaceID,
	).Scan(&ownerID, &agentID, &projectID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", "", requestError(http.StatusNotFound, "task not found")
	}
	if err != nil {
		return "", "", "", fmt.Errorf("load usage claim task: %w", err)
	}
	return ownerID, agentID, projectID, nil
}

func equalClaim(current, incoming Claim) bool {
	return current.EventKey == incoming.EventKey && current.TaskID == incoming.TaskID &&
		current.ClaimRevision == incoming.ClaimRevision && current.Status == incoming.Status &&
		current.EvidenceKind == incoming.EvidenceKind && current.EvidenceHash == incoming.EvidenceHash &&
		current.BaselinePresent == incoming.BaselinePresent &&
		current.UniqueThreadPin == incoming.UniqueThreadPin &&
		current.AfterBaseline == incoming.AfterBaseline && current.LineageValid == incoming.LineageValid
}

func equalResolutionState(left, right resolution) bool {
	return left.EffectiveState == right.EffectiveState && left.AttributionKind == right.AttributionKind &&
		left.PayloadConflict == right.PayloadConflict && left.ClaimConflict == right.ClaimConflict &&
		left.Pending == right.Pending && left.ActiveClaimTask == right.ActiveClaimTask &&
		left.ReasonCode == right.ReasonCode
}

func setResolutionOutcome(outcome *Outcome, value resolution) {
	outcome.ResolutionSeq = &value.Seq
	outcome.EffectiveState = value.EffectiveState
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

func validClaimTransition(from, to string) bool {
	switch from {
	case "pending":
		return to == "active" || to == "released"
	case "active":
		return to == "active" || to == "released"
	case "released":
		return to == "released"
	default:
		return false
	}
}

func nullableUUID(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

func uuidString(value pgtype.UUID) string {
	if !value.Valid {
		return ""
	}
	return value.String()
}

func enqueueTransferDirty(
	ctx context.Context,
	tx pgx.Tx,
	generationID, eventKey string,
	oldOwnerID, oldAgentID, oldProjectID string,
	newOwnerID, newAgentID, newProjectID string,
	oldEvidenceKind, newEvidenceKind string,
) error {
	keys := []struct {
		sourceKind string
		ownerID    string
		agentID    string
		projectID  string
		confidence string
	}{
		{sourceKind: "ambient", confidence: "exact"},
		{sourceKind: "task", ownerID: oldOwnerID, agentID: oldAgentID, projectID: oldProjectID, confidence: evidenceConfidence(oldEvidenceKind)},
		{sourceKind: "task", ownerID: newOwnerID, agentID: newAgentID, projectID: newProjectID, confidence: evidenceConfidence(newEvidenceKind)},
	}
	for _, key := range keys {
		ownerID := nullableUUID(key.ownerID)
		if key.sourceKind == "ambient" {
			ownerID = nil
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO usage_v2_hourly_dirty (
				bucket_hour, scope_id, workspace_id, runtime_id,
				source_instance_id, generation_id, provider, source_kind,
				owner_id_snapshot, agent_id_snapshot, project_id_snapshot,
				model, accounting_confidence
			)
			SELECT
				usage_v2_utc_hour(e.event_at), sc.id, sc.workspace_id, sc.runtime_id,
				si.id, e.generation_id, e.provider, $3,
				CASE WHEN $3 = 'ambient' THEN e.owner_id_snapshot ELSE $4::uuid END,
				$5::uuid, $6::uuid, e.model_raw, $7
			  FROM usage_event e
			  JOIN usage_generation g ON g.id = e.generation_id
			  JOIN usage_source_instance si ON si.id = g.source_instance_id
			  JOIN usage_accounting_scope sc ON sc.id = si.scope_id
			 WHERE e.generation_id = $1 AND e.event_key = $2
			ON CONFLICT ON CONSTRAINT uq_usage_v2_hourly_dirty DO UPDATE
				SET enqueued_at = GREATEST(usage_v2_hourly_dirty.enqueued_at, EXCLUDED.enqueued_at)`,
			generationID, eventKey, key.sourceKind, ownerID,
			nullableUUID(key.agentID), nullableUUID(key.projectID), key.confidence,
		); err != nil {
			return fmt.Errorf("enqueue claim transfer dirty key: %w", err)
		}
	}
	return nil
}

func evidenceConfidence(evidenceKind string) string {
	if evidenceKind == "terminal_snapshot" {
		return "synthetic"
	}
	return "exact"
}

func stringArray(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func requestError(status int, message string) error {
	return &RequestError{Status: status, Message: message}
}

func sourceSetConflictError(currentSourceSetHash string) error {
	return &RequestError{
		Status:               http.StatusConflict,
		Message:              "source-set rotation is required",
		Code:                 "source_set_rotation_required",
		CurrentSourceSetHash: currentSourceSetHash,
	}
}
