package usageingest

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	SchemaVersion = 2
	maxBatchRows  = 500
)

var lowerHex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

func SupportedVersions() []string {
	return []string{"legacy_v1", "v2"}
}

type Registration struct {
	SchemaVersion       int        `json:"schema_version"`
	SourceInstanceID    string     `json:"source_instance_id"`
	GenerationID        string     `json:"generation_id"`
	Provider            string     `json:"provider"`
	SourceKind          string     `json:"source_kind"`
	SourceInstanceIDs   []string   `json:"source_instance_ids"`
	SourceSetHash       string     `json:"source_set_hash"`
	ParserVersion       string     `json:"parser_version"`
	TaxonomyVersion     string     `json:"taxonomy_version"`
	RequestedHandoverAt *time.Time `json:"handover_at,omitempty"`
}

type Request struct {
	Registration
	Rows []Row `json:"rows"`
}

type Row struct {
	ClientRowID string       `json:"client_row_id"`
	Kind        string       `json:"kind"`
	Event       *Event       `json:"event,omitempty"`
	Claim       *Claim       `json:"claim,omitempty"`
	TaskCapture *TaskCapture `json:"task_capture,omitempty"`
}

type Event struct {
	EventKey               string    `json:"event_key"`
	SourceRevision         int64     `json:"source_revision"`
	PayloadHash            string    `json:"payload_hash"`
	SourceState            string    `json:"source_state"`
	EventAt                time.Time `json:"event_at"`
	ModelRaw               string    `json:"model_raw"`
	InputUncachedTokens    int64     `json:"input_uncached_tokens"`
	CacheReadTokens        int64     `json:"cache_read_tokens"`
	CacheWriteTokens       int64     `json:"cache_write_tokens"`
	OutputTokens           int64     `json:"output_tokens"`
	ReasoningTokens        int64     `json:"reasoning_tokens"`
	ReasonCode             string    `json:"reason_code,omitempty"`
	EvidenceHash           *string   `json:"evidence_hash,omitempty"`
	ResolvesConflictHashes []string  `json:"resolves_conflict_hashes,omitempty"`
	ExpectedResolutionSeq  *int64    `json:"expected_resolution_seq,omitempty"`
}

type Claim struct {
	EventKey        string `json:"event_key"`
	TaskID          string `json:"task_id"`
	ClaimRevision   int64  `json:"claim_revision"`
	Status          string `json:"status"`
	EvidenceKind    string `json:"evidence_kind"`
	EvidenceHash    string `json:"evidence_hash"`
	BaselinePresent bool   `json:"baseline_present"`
	UniqueThreadPin bool   `json:"unique_thread_pin"`
	AfterBaseline   bool   `json:"after_baseline"`
	LineageValid    bool   `json:"lineage_valid"`
}

type TaskCapture struct {
	TaskID       string    `json:"task_id"`
	Provider     string    `json:"provider"`
	Mode         string    `json:"mode"`
	StartedAt    time.Time `json:"started_at"`
	BaselineHash string    `json:"baseline_hash"`
}

type CoverageRequest struct {
	Registration
	CoverageStartAt *time.Time `json:"coverage_start_at,omitempty"`
	ClosedThrough   *time.Time `json:"closed_through,omitempty"`
	HealthState     string     `json:"health_state"`
	ReasonCode      string     `json:"reason_code,omitempty"`
	LastObservedAt  *time.Time `json:"last_observed_at,omitempty"`
	FromHour        time.Time  `json:"from_hour"`
	ToHour          time.Time  `json:"to_hour"`
}

type ClaimTransferRequest struct {
	Registration
	EventKey              string `json:"-"`
	ExpectedOldTaskID     string `json:"expected_old_task_id"`
	NewTaskID             string `json:"new_task_id"`
	Reason                string `json:"reason"`
	ExpectedClaimRevision int64  `json:"expected_claim_revision"`
	ExpectedResolutionSeq int64  `json:"expected_resolution_seq"`
	EvidenceKind          string `json:"evidence_kind"`
	EvidenceHash          string `json:"evidence_hash"`
	BaselinePresent       bool   `json:"baseline_present"`
	UniqueThreadPin       bool   `json:"unique_thread_pin"`
	AfterBaseline         bool   `json:"after_baseline"`
	LineageValid          bool   `json:"lineage_valid"`
}

type ClaimTransferResponse struct {
	Status                 string `json:"status"`
	OldTaskID              string `json:"old_task_id"`
	NewTaskID              string `json:"new_task_id"`
	ResultingClaimRevision int64  `json:"resulting_claim_revision"`
	ResultingResolutionSeq int64  `json:"resulting_resolution_seq"`
	EffectiveState         string `json:"effective_state"`
}

type GenerationRevokeRequest struct {
	Registration
	Reason string `json:"reason"`
}

type GenerationRevokeResponse struct {
	Status           string `json:"status"`
	SourceInstanceID string `json:"source_instance_id"`
	GenerationID     string `json:"generation_id"`
}

type SourceSetRotationRequest struct {
	SchemaVersion         int            `json:"schema_version"`
	ExpectedSourceSetHash string         `json:"expected_source_set_hash"`
	EffectiveFrom         time.Time      `json:"effective_from"`
	Reason                string         `json:"reason"`
	Registrations         []Registration `json:"registrations"`
}

type SourceSetRotationResponse struct {
	SchemaVersion                int       `json:"schema_version"`
	Status                       string    `json:"status"`
	RotationID                   string    `json:"rotation_id"`
	PreviousSourceSetHash        string    `json:"previous_source_set_hash"`
	NextSourceSetHash            string    `json:"next_source_set_hash"`
	PreviousAccountingGeneration string    `json:"previous_accounting_generation_id"`
	NextAccountingGeneration     string    `json:"next_accounting_generation_id"`
	EffectiveFrom                time.Time `json:"effective_from"`
}

type SourceSetRevokeRequest struct {
	SchemaVersion int            `json:"schema_version"`
	SourceSetHash string         `json:"source_set_hash"`
	Reason        string         `json:"reason"`
	Registrations []Registration `json:"registrations"`
}

type RevokedSourceGeneration struct {
	SourceInstanceID string `json:"source_instance_id"`
	GenerationID     string `json:"generation_id"`
}

type SourceSetRevokeResponse struct {
	SchemaVersion int                       `json:"schema_version"`
	Status        string                    `json:"status"`
	SourceSetHash string                    `json:"source_set_hash"`
	Revoked       []RevokedSourceGeneration `json:"revoked"`
}

type Outcome struct {
	ClientRowID    string   `json:"client_row_id"`
	Kind           string   `json:"kind"`
	Status         string   `json:"status"`
	ResolutionSeq  *int64   `json:"resolution_seq,omitempty"`
	EffectiveState string   `json:"effective_state,omitempty"`
	ConflictHashes []string `json:"conflict_hashes,omitempty"`
	ReasonCode     string   `json:"reason_code,omitempty"`
}

type Response struct {
	SchemaVersion int       `json:"schema_version"`
	Outcomes      []Outcome `json:"outcomes"`
}

type CoverageResponse struct {
	SchemaVersion int   `json:"schema_version"`
	RefreshedRows int64 `json:"refreshed_rows"`
}

type RegistrationResponse struct {
	SchemaVersion              int        `json:"schema_version"`
	SourceInstanceID           string     `json:"source_instance_id"`
	GenerationID               string     `json:"generation_id"`
	Assignment                 string     `json:"assignment"`
	UsageIngestVersions        []string   `json:"usage_ingest_versions"`
	HandoverAt                 *time.Time `json:"handover_at,omitempty"`
	OldestCorrectableAt        time.Time  `json:"oldest_correctable_at"`
	AccountingGenerationID     string     `json:"accounting_generation_id,omitempty"`
	AccountingGenerationStatus string     `json:"accounting_generation_status"`
}

type RequestError struct {
	Status               int
	Message              string
	Code                 string
	CurrentSourceSetHash string
}

func (e *RequestError) Error() string { return e.Message }

func ValidateRequest(req Request) error {
	if err := validateRegistration(req.Registration); err != nil {
		return err
	}
	if len(req.Rows) == 0 || len(req.Rows) > maxBatchRows {
		return fmt.Errorf("rows must contain between 1 and %d items", maxBatchRows)
	}
	seen := make(map[string]struct{}, len(req.Rows))
	for i := range req.Rows {
		row := req.Rows[i]
		if row.ClientRowID == "" || len(row.ClientRowID) > 128 {
			return fmt.Errorf("rows[%d].client_row_id is required and must be at most 128 bytes", i)
		}
		if _, ok := seen[row.ClientRowID]; ok {
			return fmt.Errorf("rows[%d].client_row_id is duplicated", i)
		}
		seen[row.ClientRowID] = struct{}{}
		if err := validateRow(row); err != nil {
			return fmt.Errorf("rows[%d]: %w", i, err)
		}
	}
	return nil
}

func ValidateRegistration(reg Registration) error {
	return validateRegistration(reg)
}

func ValidateCoverage(req CoverageRequest) error {
	if err := validateRegistration(req.Registration); err != nil {
		return err
	}
	switch req.HealthState {
	case "healthy", "stale", "partial", "unconfigured", "error":
	default:
		return fmt.Errorf("unknown health_state %q", req.HealthState)
	}
	for name, value := range map[string]*time.Time{
		"coverage_start_at": req.CoverageStartAt,
		"closed_through":    req.ClosedThrough,
	} {
		if value != nil && !isUTCHour(*value) {
			return fmt.Errorf("%s must be a UTC hour", name)
		}
	}
	if req.CoverageStartAt != nil && req.ClosedThrough != nil && req.CoverageStartAt.After(*req.ClosedThrough) {
		return errors.New("coverage_start_at must not be after closed_through")
	}
	if !isUTCHour(req.FromHour) || !isUTCHour(req.ToHour) || !req.FromHour.Before(req.ToHour) {
		return errors.New("from_hour/to_hour must be a non-empty UTC-hour range")
	}
	if req.ToHour.Sub(req.FromHour) > 31*24*time.Hour {
		return errors.New("coverage refresh range must not exceed 31 days")
	}
	if req.CoverageStartAt != nil && req.FromHour.Before(*req.CoverageStartAt) {
		return errors.New("from_hour must not precede coverage_start_at")
	}
	if req.ClosedThrough != nil && req.ToHour.After(*req.ClosedThrough) {
		return errors.New("to_hour must not exceed closed_through")
	}
	return nil
}

func ValidateClaimTransfer(req ClaimTransferRequest) error {
	if err := validateRegistration(req.Registration); err != nil {
		return err
	}
	if _, err := uuid.Parse(req.ExpectedOldTaskID); err != nil {
		return errors.New("expected_old_task_id must be a UUID")
	}
	if _, err := uuid.Parse(req.NewTaskID); err != nil {
		return errors.New("new_task_id must be a UUID")
	}
	if req.ExpectedOldTaskID == req.NewTaskID {
		return errors.New("new_task_id must differ from expected_old_task_id")
	}
	if strings.TrimSpace(req.Reason) == "" || len(req.Reason) > 512 {
		return errors.New("reason is required and must be at most 512 bytes")
	}
	if req.ExpectedClaimRevision < 1 || req.ExpectedResolutionSeq < 0 {
		return errors.New("expected claim and resolution revisions are invalid")
	}
	claim := Claim{
		TaskID: req.NewTaskID, EventKey: req.EventKey, ClaimRevision: req.ExpectedClaimRevision + 1,
		Status: "active", EvidenceKind: req.EvidenceKind, EvidenceHash: req.EvidenceHash,
		BaselinePresent: req.BaselinePresent, UniqueThreadPin: req.UniqueThreadPin,
		AfterBaseline: req.AfterBaseline, LineageValid: req.LineageValid,
	}
	return validateClaim(claim)
}

func ValidateGenerationRevoke(req GenerationRevokeRequest) error {
	if err := validateRegistration(req.Registration); err != nil {
		return err
	}
	if strings.TrimSpace(req.Reason) == "" || len(req.Reason) > 512 {
		return errors.New("reason is required and must be at most 512 bytes")
	}
	return nil
}

func ValidateSourceSetRotation(req SourceSetRotationRequest) error {
	if req.SchemaVersion != SchemaVersion {
		return fmt.Errorf("unsupported schema_version %d", req.SchemaVersion)
	}
	if !lowerHex64.MatchString(req.ExpectedSourceSetHash) {
		return errors.New("expected_source_set_hash must be 64 lowercase hexadecimal characters")
	}
	if !isUTCHour(req.EffectiveFrom) {
		return errors.New("effective_from must be a UTC hour")
	}
	if strings.TrimSpace(req.Reason) == "" || len(req.Reason) > 512 {
		return errors.New("reason is required and must be at most 512 bytes")
	}
	if len(req.Registrations) == 0 || len(req.Registrations) > 32 {
		return errors.New("registrations must contain between 1 and 32 sources")
	}
	first := req.Registrations[0]
	if err := validateRegistration(first); err != nil {
		return fmt.Errorf("registrations[0]: %w", err)
	}
	if first.RequestedHandoverAt != nil {
		return errors.New("rotation registrations must not request a new handover")
	}
	sourceIDs := make(map[string]struct{}, len(req.Registrations))
	generationIDs := make(map[string]struct{}, len(req.Registrations))
	for index, registration := range req.Registrations {
		if err := validateRegistration(registration); err != nil {
			return fmt.Errorf("registrations[%d]: %w", index, err)
		}
		if registration.RequestedHandoverAt != nil {
			return fmt.Errorf("registrations[%d]: rotation registrations must not request a new handover", index)
		}
		if registration.Provider != first.Provider || registration.SourceSetHash != first.SourceSetHash {
			return errors.New("rotation registrations must describe one identical provider source set")
		}
		if _, exists := sourceIDs[registration.SourceInstanceID]; exists {
			return errors.New("rotation registrations must contain unique source_instance_id values")
		}
		if _, exists := generationIDs[registration.GenerationID]; exists {
			return errors.New("rotation registrations must contain unique generation_id values")
		}
		sourceIDs[registration.SourceInstanceID] = struct{}{}
		generationIDs[registration.GenerationID] = struct{}{}
	}
	if len(sourceIDs) != len(first.SourceInstanceIDs) {
		return errors.New("rotation registrations must include every source in source_instance_ids exactly once")
	}
	for _, sourceID := range first.SourceInstanceIDs {
		if _, exists := sourceIDs[sourceID]; !exists {
			return errors.New("rotation registrations must include every source in source_instance_ids exactly once")
		}
	}
	if first.SourceSetHash == req.ExpectedSourceSetHash {
		return errors.New("rotation must change source_set_hash")
	}
	return nil
}

func ValidateSourceSetRevoke(req SourceSetRevokeRequest) error {
	if req.SchemaVersion != SchemaVersion {
		return fmt.Errorf("unsupported schema_version %d", req.SchemaVersion)
	}
	if !lowerHex64.MatchString(req.SourceSetHash) {
		return errors.New("source_set_hash must be 64 lowercase hexadecimal characters")
	}
	if strings.TrimSpace(req.Reason) == "" || len(req.Reason) > 512 {
		return errors.New("reason is required and must be at most 512 bytes")
	}
	if len(req.Registrations) == 0 || len(req.Registrations) > 32 {
		return errors.New("registrations must contain between 1 and 32 sources")
	}
	first := req.Registrations[0]
	sources := make(map[string]struct{}, len(req.Registrations))
	generations := make(map[string]struct{}, len(req.Registrations))
	for index, registration := range req.Registrations {
		if err := validateRegistration(registration); err != nil {
			return fmt.Errorf("registrations[%d]: %w", index, err)
		}
		if registration.RequestedHandoverAt != nil {
			return fmt.Errorf("registrations[%d]: revoke registrations must not request a new handover", index)
		}
		if registration.Provider != first.Provider || registration.SourceSetHash != req.SourceSetHash {
			return errors.New("revoke registrations must describe one identical provider source set")
		}
		if _, exists := sources[registration.SourceInstanceID]; exists {
			return errors.New("revoke registrations must contain unique source_instance_id values")
		}
		if _, exists := generations[registration.GenerationID]; exists {
			return errors.New("revoke registrations must contain unique generation_id values")
		}
		sources[registration.SourceInstanceID] = struct{}{}
		generations[registration.GenerationID] = struct{}{}
	}
	if len(sources) != len(first.SourceInstanceIDs) || req.SourceSetHash != first.SourceSetHash {
		return errors.New("revoke registrations must include every source in source_instance_ids exactly once")
	}
	for _, sourceID := range first.SourceInstanceIDs {
		if _, exists := sources[sourceID]; !exists {
			return errors.New("revoke registrations must include every source in source_instance_ids exactly once")
		}
	}
	return nil
}

func validateRegistration(reg Registration) error {
	if reg.SchemaVersion != SchemaVersion {
		return fmt.Errorf("unsupported schema_version %d", reg.SchemaVersion)
	}
	if _, err := uuid.Parse(reg.SourceInstanceID); err != nil {
		return errors.New("source_instance_id must be a UUID")
	}
	if _, err := uuid.Parse(reg.GenerationID); err != nil {
		return errors.New("generation_id must be a UUID")
	}
	if strings.TrimSpace(reg.Provider) == "" || len(reg.Provider) > 64 {
		return errors.New("provider is required and must be at most 64 bytes")
	}
	if strings.TrimSpace(reg.SourceKind) == "" || len(reg.SourceKind) > 64 {
		return errors.New("source_kind is required and must be at most 64 bytes")
	}
	if len(reg.SourceInstanceIDs) == 0 || len(reg.SourceInstanceIDs) > 32 {
		return errors.New("source_instance_ids must contain between 1 and 32 roots")
	}
	seenSource := make(map[string]struct{}, len(reg.SourceInstanceIDs))
	containsCurrent := false
	for _, sourceID := range reg.SourceInstanceIDs {
		if _, err := uuid.Parse(sourceID); err != nil {
			return errors.New("source_instance_ids must contain UUIDs")
		}
		if _, seen := seenSource[sourceID]; seen {
			return errors.New("source_instance_ids must not contain duplicates")
		}
		seenSource[sourceID] = struct{}{}
		containsCurrent = containsCurrent || sourceID == reg.SourceInstanceID
	}
	if !containsCurrent {
		return errors.New("source_instance_ids must contain source_instance_id")
	}
	if !lowerHex64.MatchString(reg.SourceSetHash) {
		return errors.New("source_set_hash must be 64 lowercase hexadecimal characters")
	}
	if SourceSetHash(reg.SourceInstanceIDs) != reg.SourceSetHash {
		return errors.New("source_set_hash does not match source_instance_ids")
	}
	if strings.TrimSpace(reg.ParserVersion) == "" || len(reg.ParserVersion) > 128 {
		return errors.New("parser_version is required and must be at most 128 bytes")
	}
	if strings.TrimSpace(reg.TaxonomyVersion) == "" || len(reg.TaxonomyVersion) > 128 {
		return errors.New("taxonomy_version is required and must be at most 128 bytes")
	}
	if reg.RequestedHandoverAt != nil {
		if !isUTCHour(*reg.RequestedHandoverAt) {
			return errors.New("handover_at must be a UTC hour")
		}
	}
	return nil
}

func SourceSetHash(sourceInstanceIDs []string) string {
	ids := append([]string(nil), sourceInstanceIDs...)
	slices.Sort(ids)
	digest := sha256.Sum256([]byte(strings.Join(ids, "\n")))
	return hex.EncodeToString(digest[:])
}

func validateRow(row Row) error {
	switch row.Kind {
	case "event":
		if row.Event == nil || row.Claim != nil || row.TaskCapture != nil {
			return errors.New("event row must contain only event")
		}
		return validateEvent(*row.Event)
	case "claim":
		if row.Claim == nil || row.Event != nil || row.TaskCapture != nil {
			return errors.New("claim row must contain only claim")
		}
		return validateClaim(*row.Claim)
	case "task_capture":
		if row.TaskCapture == nil || row.Event != nil || row.Claim != nil {
			return errors.New("task_capture row must contain only task_capture")
		}
		return validateTaskCapture(*row.TaskCapture)
	default:
		return fmt.Errorf("unknown kind %q", row.Kind)
	}
}

func validateEvent(event Event) error {
	if !lowerHex64.MatchString(event.EventKey) || !lowerHex64.MatchString(event.PayloadHash) {
		return errors.New("event_key and payload_hash must be 64 lowercase hexadecimal characters")
	}
	if event.EvidenceHash != nil && !lowerHex64.MatchString(*event.EvidenceHash) {
		return errors.New("evidence_hash must be 64 lowercase hexadecimal characters")
	}
	if event.SourceRevision < 1 || event.EventAt.IsZero() || strings.TrimSpace(event.ModelRaw) == "" {
		return errors.New("source_revision, event_at, and model_raw are required")
	}
	switch event.SourceState {
	case "pending", "countable", "conflict", "tombstoned":
	default:
		return fmt.Errorf("unknown source_state %q", event.SourceState)
	}
	counts := []int64{event.InputUncachedTokens, event.CacheReadTokens, event.CacheWriteTokens, event.OutputTokens, event.ReasoningTokens}
	for _, count := range counts {
		if count < 0 {
			return errors.New("token counts must be non-negative")
		}
	}
	if event.ReasoningTokens > event.OutputTokens {
		return errors.New("reasoning_tokens must be a subset of output_tokens")
	}
	if event.SourceState == "tombstoned" {
		for _, count := range counts {
			if count != 0 {
				return errors.New("tombstoned event token counts must be zero")
			}
		}
	}
	seen := make(map[string]struct{}, len(event.ResolvesConflictHashes))
	for _, hash := range event.ResolvesConflictHashes {
		if !lowerHex64.MatchString(hash) {
			return errors.New("resolves_conflict_hashes must contain 64-character lowercase hashes")
		}
		if _, ok := seen[hash]; ok {
			return errors.New("resolves_conflict_hashes must not contain duplicates")
		}
		seen[hash] = struct{}{}
	}
	if event.ExpectedResolutionSeq != nil && *event.ExpectedResolutionSeq < 0 {
		return errors.New("expected_resolution_seq must be non-negative")
	}
	return nil
}

func validateClaim(claim Claim) error {
	if !lowerHex64.MatchString(claim.EventKey) || !lowerHex64.MatchString(claim.EvidenceHash) {
		return errors.New("event_key and evidence_hash must be 64 lowercase hexadecimal characters")
	}
	if _, err := uuid.Parse(claim.TaskID); err != nil {
		return errors.New("task_id must be a UUID")
	}
	if claim.ClaimRevision < 1 {
		return errors.New("claim_revision must be positive")
	}
	switch claim.Status {
	case "pending", "active", "released":
	default:
		return fmt.Errorf("unknown claim status %q", claim.Status)
	}
	switch claim.EvidenceKind {
	case "claude", "codex", "terminal_snapshot":
	default:
		return fmt.Errorf("unknown evidence_kind %q", claim.EvidenceKind)
	}
	if claim.Status == "active" && (!claim.BaselinePresent || !claim.UniqueThreadPin || !claim.AfterBaseline || !claim.LineageValid) {
		return errors.New("active claim requires complete normalized evidence")
	}
	return nil
}

func validateTaskCapture(capture TaskCapture) error {
	if _, err := uuid.Parse(capture.TaskID); err != nil {
		return errors.New("task_capture.task_id must be a UUID")
	}
	if strings.TrimSpace(capture.Provider) == "" || capture.StartedAt.IsZero() || !lowerHex64.MatchString(capture.BaselineHash) {
		return errors.New("task_capture provider, started_at, and baseline_hash are required")
	}
	if capture.Mode != "transcript" && capture.Mode != "terminal_snapshot" {
		return fmt.Errorf("unknown task_capture mode %q", capture.Mode)
	}
	return nil
}

func isUTCHour(value time.Time) bool {
	return value.Location() == time.UTC && value.Equal(value.UTC().Truncate(time.Hour))
}
