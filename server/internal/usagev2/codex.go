package usagev2

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"
)

// CodexFile is one rollout JSONL file. Lines must be complete records in file
// order. FileKey is ledger-local and must not contain a raw path on the wire.
type CodexFile struct {
	FileKey string
	Active  bool
	Lines   [][]byte
}

// CodexCounters is Codex's raw cumulative tuple. Cached input is included in
// Input; reasoning output is included in Output.
type CodexCounters struct {
	Input     int64
	CacheRead int64
	Output    int64
	Reasoning int64
}

func (c CodexCounters) equal(other CodexCounters) bool {
	return c == other
}

func (c CodexCounters) regressedFrom(previous CodexCounters) bool {
	return c.Input < previous.Input ||
		c.CacheRead < previous.CacheRead ||
		c.Output < previous.Output ||
		c.Reasoning < previous.Reasoning
}

func (c CodexCounters) minus(previous CodexCounters) CodexCounters {
	return CodexCounters{
		Input:     c.Input - previous.Input,
		CacheRead: c.CacheRead - previous.CacheRead,
		Output:    c.Output - previous.Output,
		Reasoning: c.Reasoning - previous.Reasoning,
	}
}

// CodexLineage is task/ledger evidence supplied to the reducer. The transcript
// parser never guesses parentage. Mapping a replayed child to its parent's
// LogicalOwnerSession makes inherited checkpoints share canonical identity.
type CodexLineage struct {
	SessionID           string
	LineageRoot         string
	LogicalOwnerSession string
	Inherited           bool
	Baseline            *CodexCounters
	// InheritedAfter is the child/fork session start. Provider checkpoints
	// copied from before this boundary are history, not new usage in the child
	// stream, and must not be reduced a second time.
	InheritedAfter time.Time
}

type codexLine struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Payload   *struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Info *struct {
			TotalTokenUsage *codexTokenUsage `json:"total_token_usage"`
			LastTokenUsage  *codexTokenUsage `json:"last_token_usage"`
			Model           string           `json:"model"`
		} `json:"info"`
		Model string `json:"model"`
	} `json:"payload"`
}

type codexTokenUsage struct {
	InputTokens           int64 `json:"input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	CacheReadInputTokens  int64 `json:"cache_read_input_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
}

func (u *codexTokenUsage) counters() CodexCounters {
	if u == nil {
		return CodexCounters{}
	}
	cacheRead := u.CachedInputTokens
	if cacheRead == 0 {
		cacheRead = u.CacheReadInputTokens
	}
	return CodexCounters{
		Input:     u.InputTokens,
		CacheRead: cacheRead,
		Output:    u.OutputTokens,
		Reasoning: u.ReasoningOutputTokens,
	}
}

type codexCheckpoint struct {
	sessionID   string
	lineageRoot string
	owner       string
	eventAt     time.Time
	model       string
	modelEpoch  int
	counters    CodexCounters
	last        *CodexCounters
	inherited   bool
	baseline    *CodexCounters
	ordinal     int
	occurrences []Occurrence
}

// ReduceCodex converts cumulative rollout checkpoints into normalized model
// epochs. It reconciles only lineage explicitly supplied by the caller, merges
// active/archive copies, treats reasoning as an Output subset, and fails closed
// on inherited/reset baselines and invalid delta taxonomy.
func ReduceCodex(files []CodexFile, lineages map[string]CodexLineage) Reduction {
	result, _ := ReduceCodexWithOrdinalState(files, lineages, nil)
	return result
}

// ReduceCodexWithOrdinalState preserves same-timestamp event identity across
// incremental scans. ordinalState is local ledger state keyed by an opaque
// checkpoint identity; the returned copy includes newly allocated ordinals
// and must be committed atomically with events/cursors. Existing assignments
// never shift when a later scan discovers another checkpoint at the same
// timestamp.
func ReduceCodexWithOrdinalState(
	files []CodexFile,
	lineages map[string]CodexLineage,
	ordinalState map[string]int,
) (Reduction, map[string]int) {
	result := Reduction{}
	ordinals := make(map[string]int, len(ordinalState))
	for key, ordinal := range ordinalState {
		ordinals[key] = ordinal
	}
	var checkpoints []codexCheckpoint

	for _, file := range files {
		parsed, gaps := parseCodexFile(file, lineages)
		checkpoints = append(checkpoints, parsed...)
		result.Gaps = append(result.Gaps, gaps...)
	}

	groups := make(map[string][]codexCheckpoint)
	for _, checkpoint := range mergeCodexCheckpointCopies(checkpoints) {
		key := checkpoint.lineageRoot + "\x00" + checkpoint.owner
		groups[key] = append(groups[key], checkpoint)
	}
	groupKeys := make([]string, 0, len(groups))
	for key := range groups {
		groupKeys = append(groupKeys, key)
	}
	sort.Strings(groupKeys)

	for _, key := range groupKeys {
		events := reduceCodexGroup(groups[key], ordinals)
		result.Events = append(result.Events, events...)
	}
	sort.Slice(result.Events, func(i, j int) bool {
		a, b := result.Events[i], result.Events[j]
		if !a.EventAt.Equal(b.EventAt) {
			return a.EventAt.Before(b.EventAt)
		}
		return strings.Join(a.KeyParts, "\x00") < strings.Join(b.KeyParts, "\x00")
	})
	return result, ordinals
}

func parseCodexFile(file CodexFile, lineages map[string]CodexLineage) ([]codexCheckpoint, []CoverageGap) {
	// session_meta is normally first, but resolving it in a first pass avoids
	// making correctness depend on provider line ordering.
	sessionID := ""
	for _, raw := range file.Lines {
		var line codexLine
		if err := json.Unmarshal(raw, &line); err != nil || line.Payload == nil {
			continue
		}
		if line.Type == "session_meta" && strings.TrimSpace(line.Payload.ID) != "" {
			sessionID = strings.TrimSpace(line.Payload.ID)
			break
		}
	}
	if sessionID == "" {
		return nil, []CoverageGap{{Provider: ProviderCodex, FileKey: file.FileKey, Reason: ReasonCodexMissingSessionMeta}}
	}

	lineage := lineages[sessionID]
	if lineage.SessionID == "" {
		lineage.SessionID = sessionID
	}
	if lineage.LineageRoot == "" {
		lineage.LineageRoot = sessionID
	}
	if lineage.LogicalOwnerSession == "" {
		lineage.LogicalOwnerSession = sessionID
	}

	var checkpoints []codexCheckpoint
	model := ""
	modelEpoch := 0
	for offset, raw := range file.Lines {
		var line codexLine
		if err := json.Unmarshal(raw, &line); err != nil || line.Payload == nil {
			continue
		}
		switch {
		case line.Type == "turn_context" && strings.TrimSpace(line.Payload.Model) != "":
			model = strings.TrimSpace(line.Payload.Model)
			modelEpoch++
		case line.Payload.Type == "token_count" && line.Payload.Info != nil:
			usage := line.Payload.Info.TotalTokenUsage
			if usage == nil {
				usage = line.Payload.Info.LastTokenUsage
			}
			if usage == nil {
				continue
			}
			eventAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(line.Timestamp))
			if err != nil {
				continue
			}
			if lineage.Inherited && !lineage.InheritedAfter.IsZero() && eventAt.Before(lineage.InheritedAfter) {
				continue
			}
			resolvedModel := model
			resolvedEpoch := modelEpoch
			if resolvedModel == "" {
				resolvedModel = strings.TrimSpace(line.Payload.Info.Model)
				if resolvedModel != "" {
					resolvedEpoch = 1
				}
			}
			var last *CodexCounters
			if line.Payload.Info.LastTokenUsage != nil && line.Payload.Info.TotalTokenUsage != nil {
				lastValue := line.Payload.Info.LastTokenUsage.counters()
				last = &lastValue
			}
			checkpoints = append(checkpoints, codexCheckpoint{
				sessionID:   sessionID,
				lineageRoot: lineage.LineageRoot,
				owner:       lineage.LogicalOwnerSession,
				eventAt:     eventAt.UTC(),
				model:       resolvedModel,
				modelEpoch:  resolvedEpoch,
				counters:    usage.counters(),
				last:        last,
				inherited:   lineage.Inherited,
				baseline:    lineage.Baseline,
				occurrences: []Occurrence{{
					SessionID: sessionID,
					FileKey:   file.FileKey,
					Offset:    int64(offset),
					Active:    file.Active,
				}},
			})
		}
	}

	if len(checkpoints) == 0 {
		return nil, []CoverageGap{{Provider: ProviderCodex, SessionID: sessionID, FileKey: file.FileKey, Reason: ReasonCodexMissingTokenCount}}
	}
	return checkpoints, nil
}

func mergeCodexCheckpointCopies(checkpoints []codexCheckpoint) []codexCheckpoint {
	// An active and archived rollout can coexist briefly. The checkpoint tuple
	// excludes file/session presentation details so exact copies merge while
	// keeping all local occurrences for claim evidence.
	merged := make(map[string]codexCheckpoint)
	for _, checkpoint := range checkpoints {
		key := checkpoint.lineageRoot + "\x00" + checkpoint.owner + "\x00" +
			checkpoint.eventAt.Format(time.RFC3339Nano) + "\x00" + codexCountersKey(checkpoint.counters)
		current, ok := merged[key]
		if !ok {
			merged[key] = checkpoint
			continue
		}
		currentActive := codexCheckpointHasActiveOccurrence(current)
		current.occurrences = append(current.occurrences, checkpoint.occurrences...)
		// Active is authoritative for model epoch metadata when copies disagree.
		if codexCheckpointHasActiveOccurrence(checkpoint) && !currentActive {
			occurrences := current.occurrences
			current = checkpoint
			current.occurrences = occurrences
		}
		merged[key] = current
	}
	out := make([]codexCheckpoint, 0, len(merged))
	for _, checkpoint := range merged {
		sort.Slice(checkpoint.occurrences, func(i, j int) bool {
			if checkpoint.occurrences[i].Active != checkpoint.occurrences[j].Active {
				return checkpoint.occurrences[i].Active
			}
			if checkpoint.occurrences[i].FileKey != checkpoint.occurrences[j].FileKey {
				return checkpoint.occurrences[i].FileKey < checkpoint.occurrences[j].FileKey
			}
			return checkpoint.occurrences[i].Offset < checkpoint.occurrences[j].Offset
		})
		out = append(out, checkpoint)
	}
	return out
}

func codexCheckpointHasActiveOccurrence(checkpoint codexCheckpoint) bool {
	for _, occurrence := range checkpoint.occurrences {
		if occurrence.Active {
			return true
		}
	}
	return false
}

func reduceCodexGroup(checkpoints []codexCheckpoint, ordinalState map[string]int) []Event {
	sort.Slice(checkpoints, func(i, j int) bool {
		a, b := checkpoints[i], checkpoints[j]
		if !a.eventAt.Equal(b.eventAt) {
			return a.eventAt.Before(b.eventAt)
		}
		if a.sessionID != b.sessionID {
			return a.sessionID < b.sessionID
		}
		if a.modelEpoch != b.modelEpoch {
			return a.modelEpoch < b.modelEpoch
		}
		aOccurrence := a.occurrences[0]
		bOccurrence := b.occurrences[0]
		if aOccurrence.FileKey != bOccurrence.FileKey {
			return aOccurrence.FileKey < bOccurrence.FileKey
		}
		if aOccurrence.Offset != bOccurrence.Offset {
			return aOccurrence.Offset < bOccurrence.Offset
		}
		return codexCountersKey(a.counters) < codexCountersKey(b.counters)
	})

	var events []Event
	type streamState struct {
		generation   int
		previous     CodexCounters
		havePrevious bool
	}
	streams := make(map[string]*streamState)
	eventByCheckpoint := make(map[string]int)
	type counterMatch struct {
		eventIndex int
		generation int
	}
	// Counter tuples can repeat after a reset. Because checkpoints are reduced
	// chronologically, the latest match is the only safe inherited baseline;
	// carrying its generation prevents child growth from falling back to an
	// older generation that happened to use the same cumulative values.
	eventByCounters := make(map[string]counterMatch)

	for i := range checkpoints {
		checkpoint := &checkpoints[i]
		stream := streams[checkpoint.sessionID]
		if stream == nil {
			stream = &streamState{}
			streams[checkpoint.sessionID] = stream
		}
		if !stream.havePrevious {
			switch {
			case checkpoint.baseline != nil:
				stream.previous = *checkpoint.baseline
				stream.havePrevious = true
			case checkpoint.inherited:
				if match, ok := eventByCounters[codexCountersKey(checkpoint.counters)]; ok {
					events[match.eventIndex].Occurrences = appendUniqueOccurrences(events[match.eventIndex].Occurrences, checkpoint.occurrences...)
					stream.generation = match.generation
					stream.previous = checkpoint.counters
					stream.havePrevious = true
					continue
				}
				assignCodexOrdinal(checkpoint, stream.generation, ordinalState)
				events = append(events, codexEvent(*checkpoint, stream.generation, TokenBuckets{}, SourceStatePending, ReasonCodexInheritedBaseline))
				eventByCheckpoint[codexStreamCheckpointKey(checkpoint.sessionID, stream.generation, checkpoint.counters)] = len(events) - 1
				eventByCounters[codexCountersKey(checkpoint.counters)] = counterMatch{eventIndex: len(events) - 1, generation: stream.generation}
				stream.previous = checkpoint.counters
				stream.havePrevious = true
				continue
			default:
				// A root session starts from the provider's zero cumulative.
				stream.previous = CodexCounters{}
				stream.havePrevious = true
			}
		}

		if checkpoint.inherited {
			if match, ok := eventByCounters[codexCountersKey(checkpoint.counters)]; ok {
				events[match.eventIndex].Occurrences = appendUniqueOccurrences(events[match.eventIndex].Occurrences, checkpoint.occurrences...)
				if checkpoint.counters.equal(stream.previous) {
					continue
				}
				// A copied older checkpoint is occurrence evidence only and must
				// not rewind this physical session's cumulative baseline.
				if checkpoint.counters.regressedFrom(stream.previous) {
					continue
				}
			}
		}

		if checkpoint.counters.equal(stream.previous) {
			if eventIndex, ok := eventByCheckpoint[codexStreamCheckpointKey(checkpoint.sessionID, stream.generation, checkpoint.counters)]; ok {
				events[eventIndex].Occurrences = appendUniqueOccurrences(events[eventIndex].Occurrences, checkpoint.occurrences...)
			}
			continue // duplicate/replayed cumulative checkpoint
		}

		if checkpoint.counters.regressedFrom(stream.previous) {
			stream.generation++
			assignCodexOrdinal(checkpoint, stream.generation, ordinalState)
			if checkpoint.last == nil {
				events = append(events, codexEvent(*checkpoint, stream.generation, TokenBuckets{}, SourceStatePending, ReasonCodexCounterReset))
				eventByCheckpoint[codexStreamCheckpointKey(checkpoint.sessionID, stream.generation, checkpoint.counters)] = len(events) - 1
				eventByCounters[codexCountersKey(checkpoint.counters)] = counterMatch{eventIndex: len(events) - 1, generation: stream.generation}
				stream.previous = checkpoint.counters
				continue
			}
			tokens, state, reason := normalizeCodexDelta(*checkpoint.last)
			if checkpoint.model == "" && state == SourceStateCountable {
				state = SourceStatePending
				reason = ReasonCodexMissingModel
			}
			events = append(events, codexEvent(*checkpoint, stream.generation, tokens, state, reason))
			eventByCheckpoint[codexStreamCheckpointKey(checkpoint.sessionID, stream.generation, checkpoint.counters)] = len(events) - 1
			eventByCounters[codexCountersKey(checkpoint.counters)] = counterMatch{eventIndex: len(events) - 1, generation: stream.generation}
			stream.previous = checkpoint.counters
			continue
		}

		delta := checkpoint.counters.minus(stream.previous)
		tokens, state, reason := normalizeCodexDelta(delta)
		if checkpoint.model == "" && state == SourceStateCountable {
			state = SourceStatePending
			reason = ReasonCodexMissingModel
		}
		assignCodexOrdinal(checkpoint, stream.generation, ordinalState)
		events = append(events, codexEvent(*checkpoint, stream.generation, tokens, state, reason))
		eventByCheckpoint[codexStreamCheckpointKey(checkpoint.sessionID, stream.generation, checkpoint.counters)] = len(events) - 1
		eventByCounters[codexCountersKey(checkpoint.counters)] = counterMatch{eventIndex: len(events) - 1, generation: stream.generation}
		stream.previous = checkpoint.counters
	}
	return events
}

func codexStreamCheckpointKey(sessionID string, generation int, counters CodexCounters) string {
	return sessionID + "\x00" + strconv.Itoa(generation) + "\x00" + codexCountersKey(counters)
}

func assignCodexOrdinal(checkpoint *codexCheckpoint, generation int, ordinalState map[string]int) {
	prefix := checkpoint.lineageRoot + "\x00" + checkpoint.owner + "\x00" +
		strconv.Itoa(generation) + "\x00" + checkpoint.eventAt.Format(time.RFC3339Nano) + "\x00"
	identity := prefix + codexCountersKey(checkpoint.counters)
	if ordinal, ok := ordinalState[identity]; ok {
		checkpoint.ordinal = ordinal
		return
	}
	next := 0
	for key, ordinal := range ordinalState {
		if strings.HasPrefix(key, prefix) && ordinal >= next {
			next = ordinal + 1
		}
	}
	ordinalState[identity] = next
	checkpoint.ordinal = next
}

func appendUniqueOccurrences(existing []Occurrence, additions ...Occurrence) []Occurrence {
	seen := make(map[Occurrence]struct{}, len(existing)+len(additions))
	for _, occurrence := range existing {
		seen[occurrence] = struct{}{}
	}
	for _, occurrence := range additions {
		if _, ok := seen[occurrence]; ok {
			continue
		}
		seen[occurrence] = struct{}{}
		existing = append(existing, occurrence)
	}
	sort.Slice(existing, func(i, j int) bool {
		if existing[i].SessionID != existing[j].SessionID {
			return existing[i].SessionID < existing[j].SessionID
		}
		if existing[i].Active != existing[j].Active {
			return existing[i].Active
		}
		if existing[i].FileKey != existing[j].FileKey {
			return existing[i].FileKey < existing[j].FileKey
		}
		return existing[i].Offset < existing[j].Offset
	})
	return existing
}

func normalizeCodexDelta(delta CodexCounters) (TokenBuckets, SourceState, ReasonCode) {
	if delta.Input < 0 || delta.CacheRead < 0 || delta.Output < 0 || delta.Reasoning < 0 {
		return TokenBuckets{}, SourceStateConflict, ReasonCodexNegativeDelta
	}
	if delta.CacheRead > delta.Input {
		return TokenBuckets{}, SourceStateConflict, ReasonCodexInvalidCacheDelta
	}
	if delta.Reasoning > delta.Output {
		return TokenBuckets{}, SourceStateConflict, ReasonCodexInvalidReasoning
	}
	return TokenBuckets{
		InputUncached: delta.Input - delta.CacheRead,
		CacheRead:     delta.CacheRead,
		Output:        delta.Output,
		Reasoning:     delta.Reasoning,
	}, SourceStateCountable, ReasonNone
}

func codexEvent(checkpoint codexCheckpoint, generation int, tokens TokenBuckets, state SourceState, reason ReasonCode) Event {
	model := checkpoint.model
	if model == "" {
		model = UnknownModel
	}
	return Event{
		Provider: ProviderCodex,
		KeyParts: []string{
			"codex-v2",
			checkpoint.lineageRoot,
			checkpoint.owner,
			strconv.Itoa(generation),
			checkpoint.eventAt.Format(time.RFC3339Nano),
			strconv.Itoa(checkpoint.ordinal),
		},
		EventAt:           checkpoint.eventAt,
		ModelRaw:          model,
		ModelEpoch:        checkpoint.modelEpoch,
		CounterGeneration: generation,
		Tokens:            tokens,
		State:             state,
		Reason:            reason,
		Occurrences:       checkpoint.occurrences,
	}
}

func codexCountersKey(counters CodexCounters) string {
	return strconv.FormatInt(counters.Input, 10) + "/" +
		strconv.FormatInt(counters.CacheRead, 10) + "/" +
		strconv.FormatInt(counters.Output, 10) + "/" +
		strconv.FormatInt(counters.Reasoning, 10)
}
