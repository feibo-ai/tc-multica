package usageevidence

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/multica-ai/multica/server/internal/usageledger"
	"github.com/multica-ai/multica/server/internal/usagev2"
)

const (
	ManifestSchemaVersion = 2
	MinimumCorpusSize     = 10_000
	MinimumCanaryMachines = 3
	MinimumCanaryWindow   = 72 * time.Hour
	MaximumCanaryWindow   = 7 * 24 * time.Hour
	maximumEvidenceBytes  = 16 << 20
)

type Manifest struct {
	SchemaVersion              int       `json:"schema_version"`
	Fixture                    bool      `json:"fixture"`
	Seed                       string    `json:"seed"`
	CandidateCount             int       `json:"candidate_count"`
	MockOutboxAckCount         int       `json:"mock_outbox_ack_count"`
	ErrorThreshold             float64   `json:"error_threshold"`
	BaseCommit                 string    `json:"base_commit"`
	WindowStart                time.Time `json:"window_start"`
	WindowEnd                  time.Time `json:"window_end"`
	BaselineDescriptor         string    `json:"baseline_descriptor"`
	BaselineHash               string    `json:"baseline_hash"`
	AllowlistDescriptor        string    `json:"allowlist_descriptor"`
	AllowlistHash              string    `json:"allowlist_hash"`
	CanaryInventoryDescriptor  string    `json:"canary_inventory_descriptor"`
	CanaryInventoryHash        string    `json:"canary_inventory_descriptor_hash"`
	ExpectedCanaryInventorySHA string    `json:"expected_canary_inventory_sha256"`
	ExpectedCorpusSHA          string    `json:"expected_corpus_sha256"`
}

type Candidate struct {
	Fixture       bool   `json:"fixture"`
	Ordinal       int    `json:"ordinal"`
	Provider      string `json:"provider"`
	Model         string `json:"model"`
	EventKey      string `json:"event_key"`
	InputUncached int64  `json:"input_uncached"`
	CacheRead     int64  `json:"cache_read"`
	CacheWrite    int64  `json:"cache_write"`
	Output        int64  `json:"output"`
	Reasoning     int64  `json:"reasoning"`
}

type CorpusSummary struct {
	Kind                string    `json:"kind"`
	Fixture             bool      `json:"fixture"`
	ManifestSHA256      string    `json:"manifest_sha256"`
	CorpusSHA256        string    `json:"corpus_sha256"`
	BaseCommit          string    `json:"base_commit"`
	WindowStart         time.Time `json:"window_start"`
	WindowEnd           time.Time `json:"window_end"`
	SampleCount         int       `json:"sample_count"`
	DenominatorTokens   int64     `json:"denominator_tokens"`
	Threshold           float64   `json:"threshold"`
	BaselineHash        string    `json:"baseline_hash"`
	AllowlistHash       string    `json:"allowlist_hash"`
	CanaryInventoryHash string    `json:"canary_inventory_descriptor_hash"`
	ParsedCandidates    int       `json:"parsed_candidates"`
	ReducedEvents       int       `json:"reduced_events"`
	ServerOutboxAcks    int       `json:"server_acknowledged_outbox"`
	DeliveryTransport   string    `json:"delivery_transport"`
	Status              string    `json:"status"`
	Pass                bool      `json:"pass"`
}

type CanaryInput struct {
	Fixture              bool              `json:"fixture"`
	ManifestSHA          string            `json:"manifest_sha256"`
	WindowStart          time.Time         `json:"window_start"`
	WindowEnd            time.Time         `json:"window_end"`
	BaseCommit           string            `json:"base_commit"`
	BaselineHash         string            `json:"baseline_hash"`
	AllowlistHash        string            `json:"allowlist_hash"`
	CanaryInventoryHash  string            `json:"canary_inventory_descriptor_hash"`
	ExpectedInventorySHA string            `json:"expected_inventory_sha256"`
	ExpectedInventory    []CanaryDimension `json:"expected_inventory"`
	Samples              []CanarySample    `json:"samples"`
	Coverage             []CanaryCoverage  `json:"coverage"`
}

// CanaryDimension is one independently inventoried comparison row. The
// inventory is frozen before the canary window and must include dimensions
// whose expected token counts are zero.
type CanaryDimension struct {
	MachineID string `json:"machine_id"`
	SourceID  string `json:"source_id"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Day       string `json:"day"`
}

type CanarySample struct {
	MachineID    string `json:"machine_id"`
	SourceID     string `json:"source_id"`
	Provider     string `json:"provider"`
	Model        string `json:"model"`
	Day          string `json:"day"`
	LocalTokens  int64  `json:"local_tokens"`
	ServerTokens int64  `json:"server_tokens"`
}

// CanaryCoverage is an independently exported closure proof for one exact
// source/provider/model/day comparison dimension. Both local collection and
// server rollup must have advanced beyond the UTC day, with no delivery
// backlog, before that dimension can contribute to a cutover decision.
type CanaryCoverage struct {
	MachineID           string    `json:"machine_id"`
	SourceID            string    `json:"source_id"`
	Provider            string    `json:"provider"`
	Model               string    `json:"model"`
	Day                 string    `json:"day"`
	LocalClosedThrough  time.Time `json:"local_closed_through"`
	ServerClosedThrough time.Time `json:"server_closed_through"`
	PendingOutbox       int       `json:"pending_outbox"`
	DeadLetters         int       `json:"dead_letters"`
}

type CanarySummary struct {
	Kind                 string    `json:"kind"`
	Fixture              bool      `json:"fixture"`
	ManifestSHA256       string    `json:"manifest_sha256"`
	BaseCommit           string    `json:"base_commit"`
	WindowStart          time.Time `json:"window_start"`
	WindowEnd            time.Time `json:"window_end"`
	WindowHours          float64   `json:"window_hours"`
	MachineCount         int       `json:"machine_count"`
	ProviderCount        int       `json:"provider_count"`
	ModelCount           int       `json:"model_count"`
	DayCount             int       `json:"day_count"`
	SampleCount          int       `json:"sample_count"`
	DimensionCount       int       `json:"dimension_count"`
	InventoryExpected    int       `json:"inventory_expected"`
	CoverageExpected     int       `json:"coverage_expected"`
	CoverageClosed       int       `json:"coverage_closed"`
	DenominatorTokens    int64     `json:"denominator_tokens"`
	AbsoluteError        int64     `json:"absolute_error_tokens"`
	ErrorRatio           *float64  `json:"error_ratio,omitempty"`
	Threshold            float64   `json:"threshold"`
	BaselineHash         string    `json:"baseline_hash"`
	AllowlistHash        string    `json:"allowlist_hash"`
	CanaryInventoryHash  string    `json:"canary_inventory_descriptor_hash"`
	ExpectedInventorySHA string    `json:"expected_inventory_sha256"`
	ProvenanceMatched    bool      `json:"provenance_matched"`
	Status               string    `json:"status"`
	Reason               string    `json:"reason,omitempty"`
	Pass                 bool      `json:"pass"`
}

func LoadManifest(path string) (Manifest, []byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Manifest{}, nil, fmt.Errorf("read evidence manifest: %w", err)
	}
	var manifest Manifest
	decoder := json.NewDecoder(bufio.NewReaderSize(bytes.NewReader(raw), len(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return Manifest{}, nil, fmt.Errorf("decode evidence manifest: %w", err)
	}
	if err := requireJSONEOF(decoder); err != nil {
		return Manifest{}, nil, fmt.Errorf("decode evidence manifest: %w", err)
	}
	if err := validateManifest(manifest); err != nil {
		return Manifest{}, nil, err
	}
	return manifest, raw, nil
}

func validateManifest(manifest Manifest) error {
	if manifest.SchemaVersion != ManifestSchemaVersion {
		return fmt.Errorf("unsupported evidence manifest schema %d", manifest.SchemaVersion)
	}
	if !manifest.Fixture {
		return errors.New("corpus manifest must be marked fixture=true")
	}
	if manifest.Seed == "" || manifest.CandidateCount < MinimumCorpusSize {
		return fmt.Errorf("corpus must define a seed and at least %d candidates", MinimumCorpusSize)
	}
	if manifest.MockOutboxAckCount < 100 {
		return errors.New("mock outbox evidence must acknowledge at least 100 rows")
	}
	if manifest.ErrorThreshold <= 0 || manifest.ErrorThreshold >= 1 {
		return errors.New("error_threshold must be between zero and one")
	}
	if manifest.WindowStart.IsZero() || !manifest.WindowStart.Before(manifest.WindowEnd) {
		return errors.New("manifest window must be non-empty")
	}
	if !isLowerHex(manifest.BaseCommit, 40) {
		return errors.New("base_commit must be a 40-character lowercase git object id")
	}
	for name, value := range map[string]string{
		"baseline_hash":                    manifest.BaselineHash,
		"allowlist_hash":                   manifest.AllowlistHash,
		"canary_inventory_descriptor_hash": manifest.CanaryInventoryHash,
		"expected_canary_inventory_sha256": manifest.ExpectedCanaryInventorySHA,
		"expected_corpus_sha256":           manifest.ExpectedCorpusSHA,
	} {
		if !isLowerHex64(value) {
			return fmt.Errorf("%s must be 64 lowercase hexadecimal characters", name)
		}
	}
	if sha256Hex(manifest.BaselineDescriptor) != manifest.BaselineHash {
		return errors.New("baseline_hash does not match baseline_descriptor")
	}
	if sha256Hex(manifest.AllowlistDescriptor) != manifest.AllowlistHash {
		return errors.New("allowlist_hash does not match allowlist_descriptor")
	}
	if strings.TrimSpace(manifest.CanaryInventoryDescriptor) == "" {
		return errors.New("canary_inventory_descriptor must define an independent inventory source")
	}
	if sha256Hex(manifest.CanaryInventoryDescriptor) != manifest.CanaryInventoryHash {
		return errors.New("canary_inventory_descriptor_hash does not match canary_inventory_descriptor")
	}
	return nil
}

func Corpus(ctx context.Context, manifest Manifest) (CorpusSummary, error) {
	if err := validateManifest(manifest); err != nil {
		return CorpusSummary{}, err
	}
	hasher := sha256.New()
	encoder := json.NewEncoder(hasher)
	var denominator int64
	events := make([]usagev2.Event, 0, manifest.MockOutboxAckCount)
	for ordinal := 0; ordinal < manifest.CandidateCount; ordinal++ {
		if err := ctx.Err(); err != nil {
			return CorpusSummary{}, err
		}
		expected := candidateAt(manifest, ordinal)
		event, err := reduceCandidate(manifest, expected)
		if err != nil {
			return CorpusSummary{}, fmt.Errorf("reduce corpus candidate %d: %w", ordinal, err)
		}
		candidate := candidateFromEvent(expected.Ordinal, event)
		if candidate != expected {
			return CorpusSummary{}, fmt.Errorf("candidate %d reducer mismatch: expected=%+v actual=%+v", ordinal, expected, candidate)
		}
		if err := encoder.Encode(candidate); err != nil {
			return CorpusSummary{}, fmt.Errorf("hash corpus candidate: %w", err)
		}
		total := candidate.InputUncached + candidate.CacheRead + candidate.CacheWrite + candidate.Output
		if total > (1<<63-1)-denominator {
			return CorpusSummary{}, errors.New("corpus token denominator overflow")
		}
		denominator += total
		if len(events) < manifest.MockOutboxAckCount {
			events = append(events, event)
		}
	}
	acked, err := replayCorpusOutbox(ctx, events)
	if err != nil {
		return CorpusSummary{}, err
	}
	corpusSHA := hex.EncodeToString(hasher.Sum(nil))
	pass := corpusSHA == manifest.ExpectedCorpusSHA && acked >= manifest.MockOutboxAckCount
	status := "pass"
	if !pass {
		status = "fail"
	}
	return CorpusSummary{
		Kind: "corpus", Fixture: true, CorpusSHA256: corpusSHA,
		BaseCommit: manifest.BaseCommit, WindowStart: manifest.WindowStart, WindowEnd: manifest.WindowEnd,
		SampleCount: manifest.CandidateCount, DenominatorTokens: denominator,
		Threshold: manifest.ErrorThreshold, BaselineHash: manifest.BaselineHash,
		AllowlistHash: manifest.AllowlistHash, CanaryInventoryHash: manifest.CanaryInventoryHash,
		ParsedCandidates: manifest.CandidateCount,
		ReducedEvents:    manifest.CandidateCount, ServerOutboxAcks: acked,
		DeliveryTransport: "isolated_http_tenant",
		Status:            status, Pass: pass,
	}, nil
}

func EvaluateCanary(manifest Manifest, manifestSHA string, input CanaryInput) CanarySummary {
	summary := CanarySummary{
		Kind: "canary", Fixture: input.Fixture, ManifestSHA256: manifestSHA, BaseCommit: input.BaseCommit,
		WindowStart: input.WindowStart, WindowEnd: input.WindowEnd,
		WindowHours: input.WindowEnd.Sub(input.WindowStart).Hours(), SampleCount: len(input.Samples),
		Threshold: manifest.ErrorThreshold, BaselineHash: input.BaselineHash,
		AllowlistHash: input.AllowlistHash, CanaryInventoryHash: input.CanaryInventoryHash,
		ExpectedInventorySHA: manifest.ExpectedCanaryInventorySHA, Status: "N/A", Pass: false,
	}
	if input.Fixture {
		summary.Status = "fail"
		summary.Reason = "fixture samples are forbidden in production canary evidence"
		return summary
	}
	if canaryInputIsEmpty(input) {
		summary.BaseCommit = manifest.BaseCommit
		summary.BaselineHash = manifest.BaselineHash
		summary.AllowlistHash = manifest.AllowlistHash
		summary.CanaryInventoryHash = manifest.CanaryInventoryHash
		summary.Reason = "no real canary token denominator"
		return summary
	}
	if !isLowerHex64(manifestSHA) || input.ManifestSHA != manifestSHA {
		summary.Status = "fail"
		summary.Reason = "canary manifest hash does not match the loaded manifest"
		return summary
	}
	if input.BaseCommit == "" || input.BaseCommit != manifest.BaseCommit {
		summary.Status = "fail"
		summary.Reason = "canary base commit does not match the evidence manifest"
		return summary
	}
	if input.BaselineHash != manifest.BaselineHash {
		summary.Status = "fail"
		summary.Reason = "canary baseline hash does not match the evidence manifest"
		return summary
	}
	if input.AllowlistHash != manifest.AllowlistHash {
		summary.Status = "fail"
		summary.Reason = "canary allowlist hash does not match the evidence manifest"
		return summary
	}
	if input.CanaryInventoryHash != manifest.CanaryInventoryHash {
		summary.Status = "fail"
		summary.Reason = "canary inventory descriptor hash does not match the evidence manifest"
		return summary
	}
	summary.ProvenanceMatched = true
	if input.WindowStart.IsZero() || !input.WindowStart.Before(input.WindowEnd) {
		summary.Status = "fail"
		summary.Reason = "canary window must be non-empty"
		return summary
	}
	if !isUTCMidnight(input.WindowStart) || !isUTCMidnight(input.WindowEnd) {
		summary.Status = "fail"
		summary.Reason = "canary window boundaries must be UTC day boundaries"
		return summary
	}
	if input.WindowEnd.Sub(input.WindowStart) < MinimumCanaryWindow {
		summary.Reason = "canary window is shorter than 72 hours"
		return summary
	}
	if input.WindowEnd.Sub(input.WindowStart) > MaximumCanaryWindow {
		summary.Status = "fail"
		summary.Reason = "canary window exceeds the seven day observation limit"
		return summary
	}
	if input.WindowEnd.After(time.Now().UTC()) {
		summary.Reason = "canary window has not elapsed in natural time"
		return summary
	}
	expected, expectedSHA, err := canonicalCanaryInventory(input)
	if err != nil {
		summary.Status = "fail"
		summary.Reason = "invalid expected inventory: " + err.Error()
		return summary
	}
	if !isLowerHex64(input.ExpectedInventorySHA) || input.ExpectedInventorySHA != expectedSHA {
		summary.Status = "fail"
		summary.Reason = "expected inventory hash does not match the canonical inventory"
		return summary
	}
	// The exact pre-window inventory must be frozen in the reviewed manifest.
	// Hashing an inventory inside the same mutable evidence envelope only proves
	// internal consistency and would let a producer delete a bad dimension from
	// expected_inventory, samples, and coverage together before recomputing it.
	if input.ExpectedInventorySHA != manifest.ExpectedCanaryInventorySHA {
		summary.Status = "fail"
		summary.Reason = "expected inventory hash does not match the frozen canary manifest"
		return summary
	}
	summary.InventoryExpected = len(expected)
	summary.CoverageExpected = len(expected)
	machines := make(map[string]struct{})
	providers := make(map[string]struct{})
	models := make(map[string]struct{})
	days := make(map[string]struct{})
	machineTokens := make(map[string]int64)
	machineDays := make(map[string]map[string]struct{})
	sourceMachines := make(map[string]string)
	dimensions := make(map[string]CanarySample)
	for _, sample := range input.Samples {
		_, key, err := validateCanaryDimension(input, sample.MachineID, sample.SourceID, sample.Provider, sample.Model, sample.Day)
		if err != nil {
			summary.Status = "fail"
			summary.Reason = err.Error()
			return summary
		}
		if _, duplicate := dimensions[key]; duplicate {
			summary.Status = "fail"
			summary.Reason = "duplicate source/provider/model/day canary dimension"
			return summary
		}
		if _, inventoried := expected[key]; !inventoried {
			summary.Status = "fail"
			summary.Reason = "sample keys do not exactly match the expected inventory"
			return summary
		}
		dimensions[key] = sample
		machines[sample.MachineID] = struct{}{}
		if assigned, ok := sourceMachines[sample.SourceID]; ok && assigned != sample.MachineID {
			summary.Status = "fail"
			summary.Reason = "a source_id cannot belong to more than one canary machine"
			return summary
		}
		sourceMachines[sample.SourceID] = sample.MachineID
		if machineDays[sample.MachineID] == nil {
			machineDays[sample.MachineID] = make(map[string]struct{})
		}
		machineDays[sample.MachineID][sample.Day] = struct{}{}
		providers[sample.Provider] = struct{}{}
		models[sample.Provider+"\x00"+sample.Model] = struct{}{}
		days[sample.Day] = struct{}{}
	}
	if len(dimensions) != len(expected) {
		summary.Status = "fail"
		summary.Reason = "sample keys do not exactly match the expected inventory"
		return summary
	}
	for key := range expected {
		if _, ok := dimensions[key]; !ok {
			summary.Status = "fail"
			summary.Reason = "sample keys do not exactly match the expected inventory"
			return summary
		}
	}
	for _, sample := range input.Samples {
		if sample.LocalTokens < 0 || sample.ServerTokens < 0 {
			summary.Status = "fail"
			summary.Reason = "token counts must be non-negative"
			return summary
		}
		if sample.LocalTokens > (1<<63-1)-summary.DenominatorTokens {
			summary.Status = "fail"
			summary.Reason = "local token denominator overflow"
			return summary
		}
		summary.DenominatorTokens += sample.LocalTokens
		machineTokens[sample.MachineID] += sample.LocalTokens
		var difference int64
		if sample.ServerTokens >= sample.LocalTokens {
			difference = sample.ServerTokens - sample.LocalTokens
		} else {
			difference = sample.LocalTokens - sample.ServerTokens
		}
		if difference > (1<<63-1)-summary.AbsoluteError {
			summary.Status = "fail"
			summary.Reason = "absolute token error overflow"
			return summary
		}
		summary.AbsoluteError += difference
		if sample.LocalTokens == 0 && sample.ServerTokens > 0 {
			summary.Status = "fail"
			summary.Reason = "server reported tokens while local denominator was zero"
		}
	}
	summary.MachineCount = len(machines)
	summary.ProviderCount = len(providers)
	summary.ModelCount = len(models)
	summary.DayCount = len(days)
	summary.DimensionCount = len(dimensions)
	if summary.Status == "fail" {
		return summary
	}
	if summary.DenominatorTokens == 0 {
		summary.Reason = "no real canary token denominator"
		return summary
	}
	if summary.MachineCount < MinimumCanaryMachines {
		summary.Reason = fmt.Sprintf("need at least %d machines", MinimumCanaryMachines)
		return summary
	}
	for machine := range machines {
		if machineTokens[machine] == 0 {
			summary.Reason = "every canary machine must contribute a non-zero local denominator"
			return summary
		}
		for day := input.WindowStart.UTC(); day.Before(input.WindowEnd.UTC()); day = day.Add(24 * time.Hour) {
			if _, ok := machineDays[machine][day.Format("2006-01-02")]; !ok {
				summary.Reason = "every canary machine must have a dimension row for every UTC day in the window"
				return summary
			}
		}
	}
	coverage := make(map[string]CanaryCoverage)
	for _, proof := range input.Coverage {
		day, key, err := validateCanaryDimension(input, proof.MachineID, proof.SourceID, proof.Provider, proof.Model, proof.Day)
		if err != nil {
			summary.Status = "fail"
			summary.Reason = "invalid coverage proof: " + err.Error()
			return summary
		}
		if _, duplicate := coverage[key]; duplicate {
			summary.Status = "fail"
			summary.Reason = "duplicate source/provider/model/day coverage proof"
			return summary
		}
		if _, inventoried := expected[key]; !inventoried {
			summary.Status = "fail"
			summary.Reason = "coverage keys do not exactly match the expected inventory"
			return summary
		}
		coverage[key] = proof
		dayEnd := day.Add(24 * time.Hour)
		if proof.PendingOutbox < 0 || proof.DeadLetters < 0 {
			summary.Status = "fail"
			summary.Reason = "coverage backlog counts must be non-negative"
			return summary
		}
		if proof.PendingOutbox != 0 || proof.DeadLetters != 0 || proof.LocalClosedThrough.Before(dayEnd) || proof.ServerClosedThrough.Before(dayEnd) {
			continue
		}
		summary.CoverageClosed++
	}
	if len(coverage) != len(expected) {
		summary.Status = "fail"
		summary.Reason = "coverage keys do not exactly match the expected inventory"
		return summary
	}
	for key := range expected {
		proof, ok := coverage[key]
		if !ok {
			summary.Status = "fail"
			summary.Reason = "coverage keys do not exactly match the expected inventory"
			return summary
		}
		day, _ := time.Parse("2006-01-02", proof.Day)
		dayEnd := day.Add(24 * time.Hour)
		if proof.PendingOutbox != 0 || proof.DeadLetters != 0 || proof.LocalClosedThrough.Before(dayEnd) || proof.ServerClosedThrough.Before(dayEnd) {
			summary.Reason = "coverage is not closed for every source/provider/model/day dimension"
			return summary
		}
	}
	ratio := float64(summary.AbsoluteError) / float64(summary.DenominatorTokens)
	summary.ErrorRatio = &ratio
	if ratio < manifest.ErrorThreshold {
		summary.Status = "pass"
		summary.Pass = true
		return summary
	}
	summary.Status = "fail"
	summary.Reason = "relative absolute error reached or exceeded threshold"
	return summary
}

func ReadCanary(path string) (CanaryInput, error) {
	if path == "" {
		return CanaryInput{}, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return CanaryInput{}, fmt.Errorf("open canary input: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return CanaryInput{}, fmt.Errorf("inspect canary input: %w", err)
	}
	if info.Size() > maximumEvidenceBytes {
		return CanaryInput{}, fmt.Errorf("canary input exceeds %d bytes", maximumEvidenceBytes)
	}
	decoder := json.NewDecoder(io.LimitReader(file, maximumEvidenceBytes))
	decoder.DisallowUnknownFields()
	var input CanaryInput
	if err := decoder.Decode(&input); err != nil {
		return CanaryInput{}, fmt.Errorf("decode canary input: %w", err)
	}
	if err := requireJSONEOF(decoder); err != nil {
		return CanaryInput{}, fmt.Errorf("decode canary input: %w", err)
	}
	return input, nil
}

func requireJSONEOF(decoder *json.Decoder) error {
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("multiple JSON documents are not allowed")
		}
		return err
	}
	return nil
}

func ManifestSHA(raw []byte) string {
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func candidateAt(manifest Manifest, ordinal int) Candidate {
	provider := usagev2.ProviderClaude
	models := []string{"claude-sonnet-4-6", "claude-opus-4-7"}
	if ordinal%2 == 1 {
		provider = usagev2.ProviderCodex
		models = []string{"gpt-5.3-codex", "gpt-5.4"}
	}
	model := models[(ordinal/2)%len(models)]
	input := int64(17 + ordinal%997)
	cacheRead := int64(ordinal % 71)
	cacheWrite := int64(0)
	if provider == usagev2.ProviderClaude {
		cacheWrite = int64(ordinal % 29)
	}
	output := int64(5 + ordinal%313)
	reasoning := int64(0)
	if provider == usagev2.ProviderCodex {
		reasoning = output / 3
	}
	var keyParts []string
	if provider == usagev2.ProviderClaude {
		keyParts = []string{"claude-v2", corpusMessageID(manifest.Seed, ordinal), fmt.Sprintf("request-%d", ordinal)}
	} else {
		sessionID := corpusSessionID(manifest.Seed, ordinal)
		keyParts = []string{"codex-v2", sessionID, sessionID, "0", candidateTimestamp(manifest, ordinal).Format(time.RFC3339Nano), "0"}
	}
	return Candidate{
		Fixture: true, Ordinal: ordinal, Provider: provider, Model: model,
		EventKey: eventKey(keyParts), InputUncached: input,
		CacheRead: cacheRead, CacheWrite: cacheWrite, Output: output, Reasoning: reasoning,
	}
}

func reduceCandidate(manifest Manifest, candidate Candidate) (usagev2.Event, error) {
	eventAt := candidateTimestamp(manifest, candidate.Ordinal)
	if candidate.Provider == usagev2.ProviderClaude {
		raw, err := json.Marshal(map[string]any{
			"type": "assistant", "sessionId": corpusSessionID(manifest.Seed, candidate.Ordinal),
			"requestId": fmt.Sprintf("request-%d", candidate.Ordinal), "timestamp": eventAt.Format(time.RFC3339Nano),
			"message": map[string]any{
				"id": corpusMessageID(manifest.Seed, candidate.Ordinal), "model": candidate.Model,
				"usage": map[string]int64{
					"input_tokens": candidate.InputUncached, "output_tokens": candidate.Output,
					"cache_read_input_tokens": candidate.CacheRead, "cache_creation_input_tokens": candidate.CacheWrite,
				},
			},
		})
		if err != nil {
			return usagev2.Event{}, err
		}
		reduction := usagev2.ReduceClaude([]usagev2.ClaudeRecord{{Raw: raw, Occurrence: usagev2.Occurrence{
			FileKey: fmt.Sprintf("claude-fixture-%d", candidate.Ordinal), Offset: 1, Active: true,
		}}})
		return onlyCountableEvent(reduction)
	}

	sessionID := corpusSessionID(manifest.Seed, candidate.Ordinal)
	meta, err := json.Marshal(map[string]any{"type": "session_meta", "timestamp": eventAt.Add(-time.Second).Format(time.RFC3339Nano), "payload": map[string]any{"id": sessionID}})
	if err != nil {
		return usagev2.Event{}, err
	}
	turn, err := json.Marshal(map[string]any{"type": "turn_context", "timestamp": eventAt.Add(-time.Millisecond).Format(time.RFC3339Nano), "payload": map[string]any{"model": candidate.Model}})
	if err != nil {
		return usagev2.Event{}, err
	}
	tokens, err := json.Marshal(map[string]any{
		"type": "event_msg", "timestamp": eventAt.Format(time.RFC3339Nano),
		"payload": map[string]any{"type": "token_count", "info": map[string]any{
			"total_token_usage": map[string]int64{
				"input_tokens":        candidate.InputUncached + candidate.CacheRead,
				"cached_input_tokens": candidate.CacheRead, "output_tokens": candidate.Output,
				"reasoning_output_tokens": candidate.Reasoning,
			},
		}},
	})
	if err != nil {
		return usagev2.Event{}, err
	}
	reduction := usagev2.ReduceCodex([]usagev2.CodexFile{{
		FileKey: fmt.Sprintf("codex-fixture-%d", candidate.Ordinal), Active: true, Lines: [][]byte{meta, turn, tokens},
	}}, nil)
	return onlyCountableEvent(reduction)
}

func onlyCountableEvent(reduction usagev2.Reduction) (usagev2.Event, error) {
	if len(reduction.Gaps) != 0 || len(reduction.Events) != 1 || reduction.Events[0].State != usagev2.SourceStateCountable {
		return usagev2.Event{}, fmt.Errorf("expected one countable reducer event, got events=%d gaps=%d", len(reduction.Events), len(reduction.Gaps))
	}
	return reduction.Events[0], nil
}

func candidateFromEvent(ordinal int, event usagev2.Event) Candidate {
	return Candidate{
		Fixture: true, Ordinal: ordinal, Provider: event.Provider, Model: event.ModelRaw,
		EventKey: eventKey(event.KeyParts), InputUncached: event.Tokens.InputUncached,
		CacheRead: event.Tokens.CacheRead, CacheWrite: event.Tokens.CacheWrite,
		Output: event.Tokens.Output, Reasoning: event.Tokens.Reasoning,
	}
}

func candidateTimestamp(manifest Manifest, ordinal int) time.Time {
	window := manifest.WindowEnd.Sub(manifest.WindowStart)
	return manifest.WindowStart.Add(time.Duration(ordinal) * time.Second % window).UTC()
}

func corpusSessionID(seed string, ordinal int) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("%s\x00session\x00%d", seed, ordinal)))
	return "session-" + hex.EncodeToString(digest[:8])
}

func corpusMessageID(seed string, ordinal int) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("%s\x00message\x00%d", seed, ordinal)))
	return "message-" + hex.EncodeToString(digest[:8])
}

func eventKey(parts []string) string {
	secret := sha256.Sum256([]byte("multica-usage-v2-evidence-fixture-source-secret"))
	return usageledger.EventKey(secret[:], parts...)
}

const isolatedTenant = "usage-v2-evidence-fixture"

type replayRequest struct {
	Fixture bool         `json:"fixture"`
	Items   []replayItem `json:"items"`
}

type replayItem struct {
	ID               int64           `json:"id"`
	SourceInstanceID string          `json:"source_instance_id"`
	GenerationID     string          `json:"generation_id"`
	EventKey         string          `json:"event_key"`
	SourceRevision   int64           `json:"source_revision"`
	Payload          json.RawMessage `json:"payload"`
}

type replayResponse struct {
	Results []replayResult `json:"results"`
}

type replayResult struct {
	ID             int64  `json:"id"`
	EventKey       string `json:"event_key"`
	SourceRevision int64  `json:"source_revision"`
	Outcome        string `json:"outcome"`
}

func replayCorpusOutbox(ctx context.Context, events []usagev2.Event) (int, error) {
	server := httptest.NewServer(isolatedReplayHandler())
	defer server.Close()
	server.Client().Timeout = 10 * time.Second

	directory, err := os.MkdirTemp("", "multica-usage-v2-evidence-")
	if err != nil {
		return 0, fmt.Errorf("create evidence ledger directory: %w", err)
	}
	defer os.RemoveAll(directory)
	if err := os.Chmod(directory, 0o700); err != nil {
		return 0, fmt.Errorf("secure evidence ledger directory: %w", err)
	}
	store, err := usageledger.Open(ctx, filepath.Join(directory, "ledger.sqlite"))
	if err != nil {
		return 0, err
	}
	defer store.Close()

	byProvider := make(map[string][]usagev2.Event)
	for _, event := range events {
		byProvider[event.Provider] = append(byProvider[event.Provider], event)
	}
	for _, provider := range []string{usagev2.ProviderClaude, usagev2.ProviderCodex} {
		providerEvents := byProvider[provider]
		if len(providerEvents) == 0 {
			continue
		}
		registration := usageledger.SourceRegistration{
			SourceInstanceID: usageledger.NewSourceInstanceID(), GenerationID: usageledger.NewGenerationID(),
			Provider: provider, SourceKind: "fixture", PathFingerprint: sha256Hex("fixture-root-" + provider),
		}
		if err := store.RegisterSource(ctx, registration); err != nil {
			return 0, err
		}
		if err := store.AssignWorkspace(ctx, registration.SourceInstanceID, isolatedTenant, []string{isolatedTenant}); err != nil {
			return 0, err
		}
		localEvents := make([]usageledger.LocalEvent, 0, len(providerEvents))
		for _, event := range providerEvents {
			payload, err := json.Marshal(event)
			if err != nil {
				return 0, fmt.Errorf("marshal reduced event: %w", err)
			}
			localEvents = append(localEvents, usageledger.LocalEvent{
				EventKey: eventKey(event.KeyParts), SourceRevision: 1, PayloadHash: sha256Bytes(payload),
				SourceState: string(event.State), EventAt: event.EventAt, Payload: payload,
			})
		}
		result, err := store.CommitScan(ctx, usageledger.ScanCommit{
			SourceInstanceID: registration.SourceInstanceID, GenerationID: registration.GenerationID,
			FileID: "fixture-" + provider, Cursor: json.RawMessage(fmt.Sprintf(`{"events":%d}`, len(localEvents))),
			Events: localEvents,
		})
		if err != nil {
			return 0, err
		}
		if result.Accepted != len(localEvents) {
			return 0, fmt.Errorf("evidence ledger accepted %d events, want %d", result.Accepted, len(localEvents))
		}
	}
	return deliverOutbox(ctx, store, server.Client(), server.URL)
}

func isolatedReplayHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v2/usage/ingest", func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("X-Multica-Evidence-Tenant") != isolatedTenant {
			http.Error(writer, "isolated tenant required", http.StatusForbidden)
			return
		}
		decoder := json.NewDecoder(io.LimitReader(request.Body, maximumEvidenceBytes))
		decoder.DisallowUnknownFields()
		var payload replayRequest
		if err := decoder.Decode(&payload); err != nil || requireJSONEOF(decoder) != nil || !payload.Fixture || len(payload.Items) == 0 {
			http.Error(writer, "invalid fixture replay", http.StatusBadRequest)
			return
		}
		response := replayResponse{Results: make([]replayResult, 0, len(payload.Items))}
		seen := make(map[int64]struct{}, len(payload.Items))
		for _, item := range payload.Items {
			if _, duplicate := seen[item.ID]; duplicate || item.ID <= 0 || item.SourceRevision < 1 || !isLowerHex64(item.EventKey) {
				http.Error(writer, "invalid outbox identity", http.StatusBadRequest)
				return
			}
			seen[item.ID] = struct{}{}
			var event usagev2.Event
			if err := json.Unmarshal(item.Payload, &event); err != nil || event.State != usagev2.SourceStateCountable || eventKey(event.KeyParts) != item.EventKey {
				http.Error(writer, "invalid reduced event", http.StatusUnprocessableEntity)
				return
			}
			if event.Provider != usagev2.ProviderClaude && event.Provider != usagev2.ProviderCodex {
				http.Error(writer, "invalid provider", http.StatusUnprocessableEntity)
				return
			}
			if strings.TrimSpace(event.ModelRaw) == "" || event.EventAt.IsZero() || event.Tokens.Total() <= 0 {
				http.Error(writer, "incomplete event dimensions", http.StatusUnprocessableEntity)
				return
			}
			response.Results = append(response.Results, replayResult{
				ID: item.ID, EventKey: item.EventKey, SourceRevision: item.SourceRevision, Outcome: string(usageledger.OutcomeAccepted),
			})
		}
		writer.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(writer).Encode(response); err != nil {
			return
		}
	})
	return mux
}

func deliverOutbox(ctx context.Context, store *usageledger.Store, client *http.Client, endpoint string) (int, error) {
	items, err := store.ListDueOutbox(ctx, 1000)
	if err != nil {
		return 0, err
	}
	if len(items) == 0 {
		return 0, errors.New("evidence replay has no due outbox rows")
	}
	payload := replayRequest{Fixture: true, Items: make([]replayItem, 0, len(items))}
	for _, item := range items {
		if item.Kind != "event" {
			return 0, fmt.Errorf("unexpected evidence outbox kind %q", item.Kind)
		}
		payload.Items = append(payload.Items, replayItem{
			ID: item.ID, SourceInstanceID: item.SourceInstanceID, GenerationID: item.GenerationID,
			EventKey: item.EventKey, SourceRevision: item.SourceRevision, Payload: item.Payload,
		})
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(endpoint, "/")+"/v2/usage/ingest", bytes.NewReader(raw))
	if err != nil {
		return 0, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Multica-Evidence-Tenant", isolatedTenant)
	response, err := client.Do(request)
	if err != nil {
		return 0, fmt.Errorf("deliver evidence outbox: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("evidence server rejected outbox: status=%d", response.StatusCode)
	}
	var receipt replayResponse
	decoder := json.NewDecoder(io.LimitReader(response.Body, maximumEvidenceBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&receipt); err != nil {
		return 0, fmt.Errorf("decode evidence server receipt: %w", err)
	}
	if err := requireJSONEOF(decoder); err != nil {
		return 0, fmt.Errorf("decode evidence server receipt: %w", err)
	}
	if len(receipt.Results) != len(items) {
		return 0, fmt.Errorf("evidence receipt count=%d want=%d", len(receipt.Results), len(items))
	}
	byID := make(map[int64]usageledger.OutboxItem, len(items))
	for _, item := range items {
		byID[item.ID] = item
	}
	for _, result := range receipt.Results {
		item, ok := byID[result.ID]
		if !ok || result.EventKey != item.EventKey || result.SourceRevision != item.SourceRevision || result.Outcome != string(usageledger.OutcomeAccepted) {
			return 0, errors.New("evidence server receipt does not match the durable outbox")
		}
		delete(byID, result.ID)
	}
	if len(byID) != 0 {
		return 0, errors.New("evidence server receipt omitted durable outbox rows")
	}
	for _, result := range receipt.Results {
		if err := store.CompleteOutbox(ctx, result.ID, usageledger.OutcomeAccepted, nil); err != nil {
			return 0, fmt.Errorf("ack server-confirmed evidence outbox: %w", err)
		}
	}
	remaining, err := store.ListDueOutbox(ctx, 1)
	if err != nil {
		return 0, err
	}
	if len(remaining) != 0 {
		return 0, errors.New("server-confirmed evidence outbox still has pending rows")
	}
	return len(receipt.Results), nil
}

func canaryInputIsEmpty(input CanaryInput) bool {
	return input.ManifestSHA == "" && input.WindowStart.IsZero() && input.WindowEnd.IsZero() &&
		input.BaseCommit == "" && input.BaselineHash == "" && input.AllowlistHash == "" &&
		input.CanaryInventoryHash == "" && input.ExpectedInventorySHA == "" &&
		len(input.ExpectedInventory) == 0 && len(input.Samples) == 0 && len(input.Coverage) == 0
}

// ExpectedInventorySHA256 returns the order-independent canonical hash that a
// canary producer must freeze alongside its independently collected inventory.
func ExpectedInventorySHA256(windowStart, windowEnd time.Time, inventory []CanaryDimension) (string, error) {
	_, digest, err := canonicalCanaryInventory(CanaryInput{
		WindowStart: windowStart, WindowEnd: windowEnd, ExpectedInventory: inventory,
	})
	return digest, err
}

func canonicalCanaryInventory(input CanaryInput) (map[string]CanaryDimension, string, error) {
	if len(input.ExpectedInventory) == 0 {
		return nil, "", errors.New("expected_inventory must not be empty")
	}
	inventory := make(map[string]CanaryDimension, len(input.ExpectedInventory))
	keys := make([]string, 0, len(input.ExpectedInventory))
	sourceMachines := make(map[string]string)
	for _, dimension := range input.ExpectedInventory {
		_, key, err := validateCanaryDimension(input, dimension.MachineID, dimension.SourceID, dimension.Provider, dimension.Model, dimension.Day)
		if err != nil {
			return nil, "", err
		}
		if _, duplicate := inventory[key]; duplicate {
			return nil, "", errors.New("duplicate source/provider/model/day expected inventory dimension")
		}
		if assigned, ok := sourceMachines[dimension.SourceID]; ok && assigned != dimension.MachineID {
			return nil, "", errors.New("a source_id cannot belong to more than one expected inventory machine")
		}
		sourceMachines[dimension.SourceID] = dimension.MachineID
		inventory[key] = dimension
		keys = append(keys, key)
	}
	sort.Strings(keys)
	canonical := make([]CanaryDimension, 0, len(keys))
	for _, key := range keys {
		canonical = append(canonical, inventory[key])
	}
	raw, err := json.Marshal(canonical)
	if err != nil {
		return nil, "", fmt.Errorf("encode canonical expected inventory: %w", err)
	}
	return inventory, sha256Bytes(raw), nil
}

func validateCanaryDimension(input CanaryInput, machineID, sourceID, provider, model, dayValue string) (time.Time, string, error) {
	if strings.TrimSpace(machineID) == "" || strings.TrimSpace(sourceID) == "" || strings.TrimSpace(model) == "" {
		return time.Time{}, "", errors.New("machine_id, source_id, and model are required")
	}
	if provider != usagev2.ProviderClaude && provider != usagev2.ProviderCodex {
		return time.Time{}, "", fmt.Errorf("unsupported provider %q", provider)
	}
	day, err := time.Parse("2006-01-02", dayValue)
	if err != nil {
		return time.Time{}, "", errors.New("day must use UTC YYYY-MM-DD")
	}
	if day.Before(input.WindowStart.UTC()) || day.Add(24*time.Hour).After(input.WindowEnd.UTC()) {
		return time.Time{}, "", errors.New("sample day is outside the canary window")
	}
	keyParts := []string{machineID, sourceID, provider, model, dayValue}
	keyRaw, _ := json.Marshal(keyParts)
	return day, string(keyRaw), nil
}

func isUTCMidnight(value time.Time) bool {
	utc := value.UTC()
	_, offset := value.Zone()
	return offset == 0 && utc.Hour() == 0 && utc.Minute() == 0 && utc.Second() == 0 && utc.Nanosecond() == 0
}

func sha256Bytes(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}

func isLowerHex64(value string) bool {
	return isLowerHex(value, 64)
}

func isLowerHex(value string, length int) bool {
	if len(value) != length {
		return false
	}
	for _, character := range value {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

func sha256Hex(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func StableMachineIDs(samples []CanarySample) []string {
	seen := make(map[string]struct{})
	for _, sample := range samples {
		if sample.MachineID != "" {
			seen[sample.MachineID] = struct{}{}
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}
