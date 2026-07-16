// Package usagev2 contains the provider-neutral, local usage accounting
// contract and pure transcript reducers. It intentionally has no persistence,
// network, or server-rollup dependencies so fixtures can lock provider parsing
// semantics before the daemon ledger and ingest paths are wired in.
package usagev2

import "time"

const (
	ProviderClaude = "claude"
	ProviderCodex  = "codex"
	UnknownModel   = "unknown"

	TaxonomyVersion = 2
)

// SourceState is the producer-side state of a canonical event candidate.
// Server-owned resolution overlays and resolution_seq are deliberately not
// represented here.
type SourceState string

const (
	SourceStateCountable  SourceState = "countable"
	SourceStatePending    SourceState = "pending"
	SourceStateConflict   SourceState = "conflict"
	SourceStateTombstoned SourceState = "tombstoned"
)

// ReasonCode explains why an event or coverage interval is not confidently
// countable. Values are stable wire candidates; do not put free-form provider
// text in them.
type ReasonCode string

const (
	ReasonNone                    ReasonCode = ""
	ReasonClaudePayloadConflict   ReasonCode = "claude_payload_conflict"
	ReasonCodexInheritedBaseline  ReasonCode = "codex_inherited_baseline"
	ReasonCodexCounterReset       ReasonCode = "codex_counter_reset"
	ReasonCodexNegativeDelta      ReasonCode = "codex_negative_delta"
	ReasonCodexInvalidCacheDelta  ReasonCode = "codex_cache_exceeds_input"
	ReasonCodexInvalidReasoning   ReasonCode = "codex_reasoning_exceeds_output"
	ReasonCodexMissingModel       ReasonCode = "codex_missing_model"
	ReasonCodexMissingTokenCount  ReasonCode = "codex_missing_token_count"
	ReasonCodexMissingSessionMeta ReasonCode = "codex_missing_session_meta"
	ReasonCodexInvalidLineage     ReasonCode = "codex_invalid_lineage"
	ReasonTaskSessionPinMissing   ReasonCode = "task_session_pin_missing"
)

// TokenBuckets is the normalized token taxonomy. The four accounting buckets
// are mutually exclusive. Reasoning is a subset of Output and is therefore not
// included a second time by Total.
type TokenBuckets struct {
	InputUncached int64 `json:"input_uncached"`
	CacheRead     int64 `json:"cache_read"`
	CacheWrite    int64 `json:"cache_write"`
	Output        int64 `json:"output"`
	Reasoning     int64 `json:"reasoning"`
}

// Total returns billable/accounted tokens without double-counting reasoning.
func (t TokenBuckets) Total() int64 {
	return t.InputUncached + t.CacheRead + t.CacheWrite + t.Output
}

func (t TokenBuckets) isZero() bool {
	return t.InputUncached == 0 && t.CacheRead == 0 && t.CacheWrite == 0 && t.Output == 0 && t.Reasoning == 0
}

// Occurrence is local-only evidence showing where a provider event was seen.
// FileKey is a ledger-local opaque identifier, not a path and not a server wire
// field. A canonical event can have many occurrences after resume/fork/replay.
type Occurrence struct {
	SessionID string `json:"session_id"`
	FileKey   string `json:"file_key"`
	Offset    int64  `json:"offset"`
	Active    bool   `json:"active"`
}

// Event is the pure reducer output before HMAC keying, local source_revision,
// claims, and server resolution are applied. KeyParts is an unambiguous tuple;
// the ledger must length-prefix and HMAC it rather than joining it naively.
type Event struct {
	Provider          string       `json:"provider"`
	KeyParts          []string     `json:"key_parts"`
	EventAt           time.Time    `json:"event_at"`
	ModelRaw          string       `json:"model_raw"`
	ModelEpoch        int          `json:"model_epoch"`
	CounterGeneration int          `json:"counter_generation"`
	Tokens            TokenBuckets `json:"tokens"`
	State             SourceState  `json:"source_state"`
	Reason            ReasonCode   `json:"reason_code,omitempty"`
	Occurrences       []Occurrence `json:"occurrences,omitempty"`
}

// CoverageGap records a fail-closed parser/reducer condition that cannot be
// represented as a positive canonical event (for example, a rollout with no
// token_count events at all).
type CoverageGap struct {
	Provider  string     `json:"provider"`
	SessionID string     `json:"session_id,omitempty"`
	FileKey   string     `json:"file_key,omitempty"`
	EventAt   time.Time  `json:"event_at,omitempty"`
	Reason    ReasonCode `json:"reason_code"`
}

// Reduction is the deterministic output of a pure provider reducer.
type Reduction struct {
	Events []Event       `json:"events"`
	Gaps   []CoverageGap `json:"gaps,omitempty"`
}
