package usagev2

import (
	"encoding/json"
	"sort"
	"strings"
	"time"
)

// ClaudeRecord is one complete JSONL record plus local occurrence evidence.
// Raw is decoded into a numbers-and-identifiers-only shape below.
type ClaudeRecord struct {
	Raw        []byte
	Occurrence Occurrence
}

type claudeLine struct {
	Type      string `json:"type"`
	SessionID string `json:"sessionId"`
	RequestID string `json:"requestId"`
	Timestamp string `json:"timestamp"`
	Message   struct {
		ID    string `json:"id"`
		Model string `json:"model"`
		Usage struct {
			InputTokens              int64 `json:"input_tokens"`
			OutputTokens             int64 `json:"output_tokens"`
			CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
}

type claudeCandidate struct {
	messageID string
	requestID string
	eventAt   time.Time
	model     string
	tokens    TokenBuckets
	occ       Occurrence
}

// ReduceClaude canonicalizes Claude Code assistant usage records. Streaming
// chunks and resume/fork copies share (message.id, requestId), so they become a
// single event independent of session, model, and file path. A unique payload
// that component-wise dominates all earlier chunks wins; incomparable payloads
// fail closed as a conflict instead of silently choosing by file order.
func ReduceClaude(records []ClaudeRecord) Reduction {
	groups := make(map[string][]claudeCandidate)
	for _, record := range records {
		candidate, ok := parseClaudeRecord(record)
		if !ok {
			continue
		}
		key := candidate.messageID + "\x00" + candidate.requestID
		groups[key] = append(groups[key], candidate)
	}

	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	result := Reduction{Events: make([]Event, 0, len(keys))}
	for _, key := range keys {
		result.Events = append(result.Events, reduceClaudeGroup(groups[key]))
	}
	return result
}

func parseClaudeRecord(record ClaudeRecord) (claudeCandidate, bool) {
	var line claudeLine
	if err := json.Unmarshal(record.Raw, &line); err != nil || line.Type != "assistant" {
		return claudeCandidate{}, false
	}

	messageID := strings.TrimSpace(line.Message.ID)
	requestID := strings.TrimSpace(line.RequestID)
	sessionID := strings.TrimSpace(line.SessionID)
	model := strings.TrimSpace(line.Message.Model)
	if messageID == "" || requestID == "" || sessionID == "" || model == "" || model == "<synthetic>" {
		return claudeCandidate{}, false
	}
	eventAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(line.Timestamp))
	if err != nil {
		return claudeCandidate{}, false
	}

	u := line.Message.Usage
	if u.InputTokens < 0 || u.OutputTokens < 0 || u.CacheReadInputTokens < 0 || u.CacheCreationInputTokens < 0 {
		return claudeCandidate{}, false
	}
	tokens := TokenBuckets{
		InputUncached: u.InputTokens,
		CacheRead:     u.CacheReadInputTokens,
		CacheWrite:    u.CacheCreationInputTokens,
		Output:        u.OutputTokens,
	}
	if tokens.isZero() {
		return claudeCandidate{}, false
	}

	occ := record.Occurrence
	occ.SessionID = sessionID
	return claudeCandidate{
		messageID: messageID,
		requestID: requestID,
		eventAt:   eventAt.UTC(),
		model:     model,
		tokens:    tokens,
		occ:       occ,
	}, true
}

func reduceClaudeGroup(candidates []claudeCandidate) Event {
	// Find every candidate that dominates the entire group. Identical final
	// chunks can produce more than one winner; deterministic tie-breaking below
	// picks a representative while all occurrences remain attached.
	var winners []claudeCandidate
	for _, candidate := range candidates {
		dominatesAll := true
		for _, other := range candidates {
			if !claudeDominates(candidate, other) {
				dominatesAll = false
				break
			}
		}
		if dominatesAll {
			winners = append(winners, candidate)
		}
	}

	state := SourceStateCountable
	reason := ReasonNone
	pool := winners
	if len(pool) == 0 {
		state = SourceStateConflict
		reason = ReasonClaudePayloadConflict
		pool = candidates
	}
	sort.Slice(pool, func(i, j int) bool { return claudeCandidateLess(pool[i], pool[j]) })
	winner := pool[len(pool)-1]

	occurrences := make([]Occurrence, 0, len(candidates))
	seenOccurrences := make(map[Occurrence]struct{}, len(candidates))
	for _, candidate := range candidates {
		if _, seen := seenOccurrences[candidate.occ]; seen {
			continue
		}
		seenOccurrences[candidate.occ] = struct{}{}
		occurrences = append(occurrences, candidate.occ)
	}
	sort.Slice(occurrences, func(i, j int) bool {
		if occurrences[i].SessionID != occurrences[j].SessionID {
			return occurrences[i].SessionID < occurrences[j].SessionID
		}
		if occurrences[i].FileKey != occurrences[j].FileKey {
			return occurrences[i].FileKey < occurrences[j].FileKey
		}
		return occurrences[i].Offset < occurrences[j].Offset
	})

	return Event{
		Provider:    ProviderClaude,
		KeyParts:    []string{"claude-v2", winner.messageID, winner.requestID},
		EventAt:     winner.eventAt,
		ModelRaw:    winner.model,
		ModelEpoch:  1,
		Tokens:      winner.tokens,
		State:       state,
		Reason:      reason,
		Occurrences: occurrences,
	}
}

func claudeDominates(candidate, other claudeCandidate) bool {
	if candidate.model != other.model {
		return false
	}
	return candidate.tokens.InputUncached >= other.tokens.InputUncached &&
		candidate.tokens.CacheRead >= other.tokens.CacheRead &&
		candidate.tokens.CacheWrite >= other.tokens.CacheWrite &&
		candidate.tokens.Output >= other.tokens.Output &&
		candidate.tokens.Reasoning >= other.tokens.Reasoning
}

func claudeCandidateLess(a, b claudeCandidate) bool {
	if !a.eventAt.Equal(b.eventAt) {
		return a.eventAt.Before(b.eventAt)
	}
	if a.model != b.model {
		return a.model < b.model
	}
	if a.tokens.Total() != b.tokens.Total() {
		return a.tokens.Total() < b.tokens.Total()
	}
	if a.occ.FileKey != b.occ.FileKey {
		return a.occ.FileKey < b.occ.FileKey
	}
	return a.occ.Offset < b.occ.Offset
}
