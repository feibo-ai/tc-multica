package usagev2

import (
	"bufio"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestCodexUsageV2ModelEpochsABAAndTaxonomy(t *testing.T) {
	file := loadCodexFixture(t, "model_epochs_aba.jsonl", true)
	result := ReduceCodex([]CodexFile{file}, nil)
	if len(result.Gaps) != 0 {
		t.Fatalf("unexpected gaps: %+v", result.Gaps)
	}
	if len(result.Events) != 3 {
		t.Fatalf("events = %d, want 3: %+v", len(result.Events), result.Events)
	}

	wantEpochs := []int{1, 2, 3}
	for i, event := range result.Events {
		if event.ModelEpoch != wantEpochs[i] {
			t.Fatalf("event %d model epoch = %d, want %d", i, event.ModelEpoch, wantEpochs[i])
		}
		if event.State != SourceStateCountable {
			t.Fatalf("event %d state = %q, want countable", i, event.State)
		}
	}

	byModel := aggregateByModel(result.Events)
	wantA := TokenBuckets{InputUncached: 115, CacheRead: 25, Output: 60, Reasoning: 15}
	wantB := TokenBuckets{InputUncached: 50, CacheRead: 10, Output: 30, Reasoning: 10}
	if byModel["gpt-a"] != wantA || byModel["gpt-b"] != wantB {
		t.Fatalf("model buckets = %+v, want gpt-a=%+v gpt-b=%+v", byModel, wantA, wantB)
	}
	// Output already includes reasoning. The three event totals are therefore
	// 140, 90, and 60 rather than reasoning-inflated values.
	if got := result.Events[0].Tokens.Total(); got != 140 {
		t.Fatalf("first event total = %d, want 140", got)
	}
}

func TestCodexUsageV2CounterResetBaselinesThenCountsGrowth(t *testing.T) {
	result := ReduceCodex([]CodexFile{loadCodexFixture(t, "counter_reset.jsonl", true)}, nil)
	if len(result.Events) != 3 {
		t.Fatalf("events = %d, want 3: %+v", len(result.Events), result.Events)
	}
	reset := result.Events[1]
	if reset.State != SourceStatePending || reset.Reason != ReasonCodexCounterReset || !reset.Tokens.isZero() {
		t.Fatalf("reset baseline event = %+v", reset)
	}
	if reset.CounterGeneration != 1 || result.Events[2].CounterGeneration != 1 {
		t.Fatalf("counter generations = %d/%d, want 1/1", reset.CounterGeneration, result.Events[2].CounterGeneration)
	}
	want := TokenBuckets{InputUncached: 17, CacheRead: 3, Output: 5, Reasoning: 1}
	if got := result.Events[2].Tokens; got != want {
		t.Fatalf("post-reset tokens = %+v, want %+v", got, want)
	}
}

func TestCodexUsageV2InheritedReplayUsesLogicalOwner(t *testing.T) {
	parent := loadCodexFixture(t, "inherited_parent.jsonl", true)
	child := loadCodexFixture(t, "inherited_child.jsonl", true)
	lineages := map[string]CodexLineage{
		"codex-parent": {SessionID: "codex-parent", LineageRoot: "root-1", LogicalOwnerSession: "codex-parent"},
		"codex-child":  {SessionID: "codex-child", LineageRoot: "root-1", LogicalOwnerSession: "codex-parent", Inherited: true},
	}
	result := ReduceCodex([]CodexFile{parent, child}, lineages)
	if len(result.Events) != 2 {
		t.Fatalf("replayed child checkpoint must not add an event; got %d: %+v", len(result.Events), result.Events)
	}
	if len(result.Events[0].Occurrences) != 2 {
		t.Fatalf("parent event occurrences = %d, want parent+child replay evidence", len(result.Events[0].Occurrences))
	}
	wantGrowth := TokenBuckets{InputUncached: 25, CacheRead: 5, Output: 10, Reasoning: 2}
	if got := result.Events[1].Tokens; got != wantGrowth {
		t.Fatalf("child growth = %+v, want %+v", got, wantGrowth)
	}
	for _, event := range result.Events {
		if !reflect.DeepEqual(event.KeyParts[1:3], []string{"root-1", "codex-parent"}) {
			t.Fatalf("event key does not use logical owner: %#v", event.KeyParts)
		}
	}
}

func TestCodexUsageV2InheritedWithoutBaselineFailsClosed(t *testing.T) {
	child := loadCodexFixture(t, "inherited_child.jsonl", true)
	lineages := map[string]CodexLineage{
		"codex-child": {SessionID: "codex-child", LineageRoot: "root-1", LogicalOwnerSession: "codex-parent", Inherited: true},
	}
	result := ReduceCodex([]CodexFile{child}, lineages)
	if len(result.Events) != 2 {
		t.Fatalf("events = %d, want pending baseline + growth", len(result.Events))
	}
	if result.Events[0].State != SourceStatePending || result.Events[0].Reason != ReasonCodexInheritedBaseline {
		t.Fatalf("inherited baseline = %+v", result.Events[0])
	}
}

func TestCodexUsageV2LateInheritedReplayDoesNotResetOwnerStream(t *testing.T) {
	parent := loadCodexFixture(t, "inherited_parent.jsonl", true)
	parent.Lines = append(parent.Lines, []byte(`{"timestamp":"2026-07-15T05:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":200,"cached_input_tokens":40,"output_tokens":80,"reasoning_output_tokens":20}}}}`))
	child := loadCodexFixture(t, "inherited_child.jsonl", true)
	lineages := map[string]CodexLineage{
		"codex-parent": {SessionID: "codex-parent", LineageRoot: "root-1", LogicalOwnerSession: "codex-parent"},
		"codex-child":  {SessionID: "codex-child", LineageRoot: "root-1", LogicalOwnerSession: "codex-parent", Inherited: true},
	}
	result := ReduceCodex([]CodexFile{parent, child}, lineages)
	if len(result.Events) != 3 {
		t.Fatalf("late inherited replay emitted reset/pending event; got %d: %+v", len(result.Events), result.Events)
	}
	for _, event := range result.Events {
		if event.Reason == ReasonCodexCounterReset || event.Reason == ReasonCodexInheritedBaseline {
			t.Fatalf("late inherited replay rewound owner stream: %+v", event)
		}
	}
	if len(result.Events[0].Occurrences) != 2 {
		t.Fatalf("replayed parent checkpoint occurrences=%d, want parent+child", len(result.Events[0].Occurrences))
	}
	wantChildGrowth := TokenBuckets{InputUncached: 25, CacheRead: 5, Output: 10, Reasoning: 2}
	if got := result.Events[2].Tokens; got != wantChildGrowth {
		t.Fatalf("child growth=%+v, want %+v", got, wantChildGrowth)
	}
}

func TestCodexUsageV2InheritedReplayUsesLatestRepeatedCounterGeneration(t *testing.T) {
	parent := CodexFile{
		FileKey: "parent-reset-repeat",
		Active:  true,
		Lines: [][]byte{
			[]byte(`{"timestamp":"2026-07-15T05:00:00Z","type":"session_meta","payload":{"id":"codex-parent"}}`),
			[]byte(`{"timestamp":"2026-07-15T05:00:01Z","type":"turn_context","payload":{"model":"gpt-a"}}`),
			[]byte(`{"timestamp":"2026-07-15T05:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":20,"output_tokens":40,"reasoning_output_tokens":10}}}}`),
			[]byte(`{"timestamp":"2026-07-15T05:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":10,"cached_input_tokens":2,"output_tokens":3,"reasoning_output_tokens":1}}}}`),
			[]byte(`{"timestamp":"2026-07-15T05:00:04Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":20,"output_tokens":40,"reasoning_output_tokens":10}}}}`),
		},
	}
	child := CodexFile{
		FileKey: "child-after-reset-repeat",
		Active:  true,
		Lines: [][]byte{
			[]byte(`{"timestamp":"2026-07-15T05:01:00Z","type":"session_meta","payload":{"id":"codex-child"}}`),
			[]byte(`{"timestamp":"2026-07-15T05:01:01Z","type":"turn_context","payload":{"model":"gpt-a"}}`),
			[]byte(`{"timestamp":"2026-07-15T05:01:02Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":20,"output_tokens":40,"reasoning_output_tokens":10}}}}`),
			[]byte(`{"timestamp":"2026-07-15T05:01:03Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":130,"cached_input_tokens":25,"output_tokens":50,"reasoning_output_tokens":12}}}}`),
		},
	}
	lineages := map[string]CodexLineage{
		"codex-parent": {SessionID: "codex-parent", LineageRoot: "root-1", LogicalOwnerSession: "codex-parent"},
		"codex-child":  {SessionID: "codex-child", LineageRoot: "root-1", LogicalOwnerSession: "codex-parent", Inherited: true},
	}

	result := ReduceCodex([]CodexFile{parent, child}, lineages)
	if len(result.Events) != 4 {
		t.Fatalf("events=%d, want parent/restart/repeated/child growth: %+v", len(result.Events), result.Events)
	}
	if len(result.Events[0].Occurrences) != 1 {
		t.Fatalf("child replay attached to pre-reset counter generation: %+v", result.Events[0])
	}
	if result.Events[2].CounterGeneration != 1 || len(result.Events[2].Occurrences) != 2 {
		t.Fatalf("repeated counter did not own inherited occurrence in generation 1: %+v", result.Events[2])
	}
	if result.Events[3].CounterGeneration != 1 {
		t.Fatalf("child growth generation=%d, want inherited generation 1", result.Events[3].CounterGeneration)
	}
	wantGrowth := TokenBuckets{InputUncached: 25, CacheRead: 5, Output: 10, Reasoning: 2}
	if result.Events[3].Tokens != wantGrowth {
		t.Fatalf("child growth=%+v, want %+v", result.Events[3].Tokens, wantGrowth)
	}
}

func TestCodexUsageV2ConcurrentLineageKeepsLogicalOwnersSeparate(t *testing.T) {
	a := loadCodexFixture(t, "concurrent_child_a.jsonl", true)
	b := loadCodexFixture(t, "concurrent_child_b.jsonl", true)
	lineages := map[string]CodexLineage{
		"codex-concurrent-a": {SessionID: "codex-concurrent-a", LineageRoot: "shared-root", LogicalOwnerSession: "owner-a"},
		"codex-concurrent-b": {SessionID: "codex-concurrent-b", LineageRoot: "shared-root", LogicalOwnerSession: "owner-b"},
	}
	result := ReduceCodex([]CodexFile{b, a}, lineages)
	if len(result.Events) != 2 {
		t.Fatalf("concurrent owners collapsed into %d events: %+v", len(result.Events), result.Events)
	}
	owners := map[string]bool{}
	for _, event := range result.Events {
		owners[event.KeyParts[2]] = true
	}
	if !reflect.DeepEqual(owners, map[string]bool{"owner-a": true, "owner-b": true}) {
		t.Fatalf("logical owners = %v", owners)
	}
}

func TestCodexUsageV2ActiveArchiveCopiesMerge(t *testing.T) {
	active := loadCodexFixture(t, "model_epochs_aba.jsonl", true)
	active.FileKey = "active"
	archive := loadCodexFixture(t, "model_epochs_aba.jsonl", false)
	archive.FileKey = "archive"
	result := ReduceCodex([]CodexFile{archive, active}, nil)
	if len(result.Events) != 3 {
		t.Fatalf("active/archive copies emitted %d events, want 3", len(result.Events))
	}
	for _, event := range result.Events {
		if len(event.Occurrences) != 2 {
			t.Fatalf("checkpoint occurrences = %d, want active+archive: %+v", len(event.Occurrences), event)
		}
	}
}

func TestCodexUsageV2MissingTokenCountProducesCoverageGap(t *testing.T) {
	result := ReduceCodex([]CodexFile{loadCodexFixture(t, "missing_token_count.jsonl", true)}, nil)
	if len(result.Events) != 0 || len(result.Gaps) != 1 || result.Gaps[0].Reason != ReasonCodexMissingTokenCount {
		t.Fatalf("missing-token result = %+v", result)
	}
}

func TestCodexUsageV2InvalidTaxonomyFailsClosed(t *testing.T) {
	tests := []struct {
		fixture string
		reason  ReasonCode
	}{
		{fixture: "invalid_cache.jsonl", reason: ReasonCodexInvalidCacheDelta},
		{fixture: "invalid_reasoning.jsonl", reason: ReasonCodexInvalidReasoning},
	}
	for _, test := range tests {
		t.Run(test.fixture, func(t *testing.T) {
			result := ReduceCodex([]CodexFile{loadCodexFixture(t, test.fixture, true)}, nil)
			if len(result.Events) != 1 {
				t.Fatalf("events = %d, want 1", len(result.Events))
			}
			event := result.Events[0]
			if event.State != SourceStateConflict || event.Reason != test.reason || !event.Tokens.isZero() {
				t.Fatalf("invalid event = %+v", event)
			}
		})
	}
}

func TestCodexUsageV2SameTimestampOrdinalIsStable(t *testing.T) {
	file := loadCodexFixture(t, "same_timestamp.jsonl", true)
	first := ReduceCodex([]CodexFile{file}, nil)
	second := ReduceCodex([]CodexFile{file}, nil)
	if len(first.Events) != 2 || len(second.Events) != 2 {
		t.Fatalf("events = %d/%d, want 2/2", len(first.Events), len(second.Events))
	}
	if first.Events[0].KeyParts[5] != "0" || first.Events[1].KeyParts[5] != "1" {
		t.Fatalf("ordinals = %q/%q, want 0/1", first.Events[0].KeyParts[5], first.Events[1].KeyParts[5])
	}
	if !reflect.DeepEqual(first.Events, second.Events) {
		t.Fatal("same input produced unstable event identity")
	}
}

func TestCodexUsageV2SameTimestampOrdinalSurvivesLateEarlierCheckpoint(t *testing.T) {
	file := loadCodexFixture(t, "same_timestamp.jsonl", true)
	first, state := ReduceCodexWithOrdinalState([]CodexFile{file}, nil, nil)
	if len(first.Events) != 2 || len(state) != 2 {
		t.Fatalf("first reduction events/state=%d/%d", len(first.Events), len(state))
	}
	firstKeys := make(map[string]struct{}, len(first.Events))
	for _, event := range first.Events {
		firstKeys[strings.Join(event.KeyParts, "\x00")] = struct{}{}
	}

	late := []byte(`{"timestamp":"2026-07-15T08:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":5,"cached_input_tokens":1,"output_tokens":2,"reasoning_output_tokens":0}}}}`)
	withLate := file
	withLate.Lines = append([][]byte(nil), file.Lines[:2]...)
	withLate.Lines = append(withLate.Lines, late)
	withLate.Lines = append(withLate.Lines, file.Lines[2:]...)
	second, nextState := ReduceCodexWithOrdinalState([]CodexFile{withLate}, nil, state)
	if len(second.Events) != 3 || len(nextState) != 3 {
		t.Fatalf("second reduction events/state=%d/%d", len(second.Events), len(nextState))
	}
	secondKeys := make(map[string]struct{}, len(second.Events))
	for _, event := range second.Events {
		secondKeys[strings.Join(event.KeyParts, "\x00")] = struct{}{}
	}
	for key := range firstKeys {
		if _, ok := secondKeys[key]; !ok {
			t.Fatalf("late same-timestamp discovery changed existing event key %q", key)
		}
	}
	if second.Events[2].KeyParts[5] != "2" {
		t.Fatalf("late checkpoint ordinal=%q, want append-only 2", second.Events[2].KeyParts[5])
	}
}

func TestCodexUsageV2InfoModelIsFallbackOnly(t *testing.T) {
	result := ReduceCodex([]CodexFile{loadCodexFixture(t, "info_model_fallback.jsonl", true)}, nil)
	if len(result.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(result.Events))
	}
	if result.Events[0].ModelRaw != "gpt-fallback" || result.Events[0].ModelEpoch != 1 {
		t.Fatalf("fallback model event = %+v", result.Events[0])
	}
}

func TestCodexUsageV2MissingModelPreservesTokensAsPendingUnknown(t *testing.T) {
	result := ReduceCodex([]CodexFile{loadCodexFixture(t, "missing_model.jsonl", true)}, nil)
	if len(result.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(result.Events))
	}
	event := result.Events[0]
	if event.ModelRaw != UnknownModel || event.State != SourceStatePending || event.Reason != ReasonCodexMissingModel {
		t.Fatalf("missing-model event = %+v", event)
	}
	want := TokenBuckets{InputUncached: 8, CacheRead: 2, Output: 5, Reasoning: 1}
	if event.Tokens != want {
		t.Fatalf("missing-model tokens = %+v, want %+v", event.Tokens, want)
	}
}

func loadCodexFixture(t *testing.T, name string, active bool) CodexFile {
	t.Helper()
	path := filepath.Join("testdata", "codex", name)
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var lines [][]byte
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		lines = append(lines, append([]byte(nil), scanner.Bytes()...))
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return CodexFile{FileKey: name, Active: active, Lines: lines}
}

func aggregateByModel(events []Event) map[string]TokenBuckets {
	out := make(map[string]TokenBuckets)
	for _, event := range events {
		if event.State != SourceStateCountable {
			continue
		}
		current := out[event.ModelRaw]
		current.InputUncached += event.Tokens.InputUncached
		current.CacheRead += event.Tokens.CacheRead
		current.CacheWrite += event.Tokens.CacheWrite
		current.Output += event.Tokens.Output
		current.Reasoning += event.Tokens.Reasoning
		out[event.ModelRaw] = current
	}
	return out
}
