package usagev2

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestTokenBucketsTotalDoesNotDoubleCountReasoning(t *testing.T) {
	tokens := TokenBuckets{InputUncached: 10, CacheRead: 3, CacheWrite: 2, Output: 7, Reasoning: 5}
	if got, want := tokens.Total(), int64(22); got != want {
		t.Fatalf("Total() = %d, want %d; reasoning must remain an output subset", got, want)
	}
}

func TestClaudeUsageV2StreamingFinalWinsAndCopiesCollapse(t *testing.T) {
	records := loadClaudeFixture(t, "streaming_fork.jsonl")
	result := ReduceClaude(records)
	if len(result.Events) != 2 {
		t.Fatalf("events = %d, want 2: %+v", len(result.Events), result.Events)
	}

	opus := findEventByModel(t, result.Events, "claude-opus-4-7")
	wantOpus := TokenBuckets{InputUncached: 10, Output: 9}
	if opus.Tokens != wantOpus {
		t.Fatalf("opus tokens = %+v, want %+v", opus.Tokens, wantOpus)
	}
	if opus.State != SourceStateCountable {
		t.Fatalf("opus state = %q, want countable", opus.State)
	}
	if want := []string{"claude-v2", "m1", "r1"}; !reflect.DeepEqual(opus.KeyParts, want) {
		t.Fatalf("key parts = %#v, want %#v", opus.KeyParts, want)
	}
	if len(opus.Occurrences) != 3 {
		t.Fatalf("stream/fork occurrences = %d, want 3", len(opus.Occurrences))
	}

	sonnet := findEventByModel(t, result.Events, "claude-sonnet-4-6")
	wantSonnet := TokenBuckets{InputUncached: 7, CacheRead: 3, CacheWrite: 4, Output: 2}
	if sonnet.Tokens != wantSonnet || len(sonnet.Occurrences) != 2 {
		t.Fatalf("sonnet event = %+v, want tokens=%+v occurrences=2", sonnet, wantSonnet)
	}

	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"SECRET_FIRST", "SECRET_FINAL", "COPIED_ON_RESUME", "/private/repo"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("private transcript content %q leaked into reducer output", secret)
		}
	}
}

func TestClaudeUsageV2IncomparablePayloadFailsClosed(t *testing.T) {
	result := ReduceClaude(loadClaudeFixture(t, "payload_conflict.jsonl"))
	if len(result.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(result.Events))
	}
	event := result.Events[0]
	if event.State != SourceStateConflict || event.Reason != ReasonClaudePayloadConflict {
		t.Fatalf("conflict event = %+v", event)
	}
	if event.KeyParts[1] != "m-conflict" || event.KeyParts[2] != "r-conflict" {
		t.Fatalf("unexpected canonical key: %#v", event.KeyParts)
	}
}

func TestUsageV2FixtureManifestPinsTaxonomy(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		TaxonomyVersion int                        `json:"taxonomy_version"`
		Claude          map[string]json.RawMessage `json:"claude"`
		Codex           map[string]json.RawMessage `json:"codex"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.TaxonomyVersion != TaxonomyVersion {
		t.Fatalf("manifest taxonomy = %d, code = %d", manifest.TaxonomyVersion, TaxonomyVersion)
	}
	if len(manifest.Claude) < 2 || len(manifest.Codex) < 3 {
		t.Fatalf("manifest does not enumerate required truth fixtures: %+v", manifest)
	}
}

func loadClaudeFixture(t *testing.T, name string) []ClaudeRecord {
	t.Helper()
	path := filepath.Join("testdata", "claude", name)
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	var records []ClaudeRecord
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		raw := append([]byte(nil), scanner.Bytes()...)
		records = append(records, ClaudeRecord{
			Raw: raw,
			Occurrence: Occurrence{
				FileKey: filepath.Base(path),
				Offset:  int64(len(records)),
			},
		})
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return records
}

func findEventByModel(t *testing.T, events []Event, model string) Event {
	t.Helper()
	for _, event := range events {
		if event.ModelRaw == model {
			return event
		}
	}
	t.Fatalf("model %q not found in %+v", model, events)
	return Event{}
}
