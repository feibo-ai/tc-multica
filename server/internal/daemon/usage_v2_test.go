package daemon

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/usageingest"
	"github.com/multica-ai/multica/server/internal/usageledger"
	"github.com/multica-ai/multica/server/internal/usagev2"
)

func TestUsageV2ScanRestartIsIdempotentAndWireOmitsRawTranscriptData(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	projects := filepath.Join(root, "projects")
	if err := os.MkdirAll(projects, 0o700); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(projects, "private-user@example.com.jsonl")
	first := `{"type":"assistant","sessionId":"session-a","requestId":"request-a","timestamp":"2026-07-15T01:00:00Z","message":{"id":"message-a","model":"claude-sonnet-4","usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":2,"cache_creation_input_tokens":1}},"prompt":"TOP SECRET","cwd":"/Users/private/repo"}` + "\n"
	if err := os.WriteFile(transcript, []byte(first), 0o600); err != nil {
		t.Fatal(err)
	}

	store, source, ledgerPath := newUsageV2TestSource(t, ctx, root, "claude")
	pipeline := &usageV2Pipeline{store: store, sources: []*usageV2Source{source}, taskPins: make(map[string]*usageV2TaskPin)}
	if _, _, err := pipeline.scanSource(ctx, source); err != nil {
		t.Fatal(err)
	}
	items, err := store.ListDueOutbox(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("outbox rows=%d, want 1", len(items))
	}
	wire := string(items[0].Payload)
	for _, forbidden := range []string{"TOP SECRET", "/Users/private/repo", "private-user@example.com", transcript, root, "session-a", "request-a", "message-a"} {
		if strings.Contains(wire, forbidden) {
			t.Fatalf("wire payload leaked %q: %s", forbidden, wire)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = usageledger.Open(ctx, ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	pipeline.store = store
	if _, _, err := pipeline.scanSource(ctx, source); err != nil {
		t.Fatal(err)
	}
	items, err = store.ListDueOutbox(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("idempotent restart produced %d outbox rows, want 1", len(items))
	}
	second := `{"type":"assistant","sessionId":"session-b","requestId":"request-b","timestamp":"2026-07-15T01:01:00Z","message":{"id":"message-b","model":"claude-opus-4","usage":{"input_tokens":7,"output_tokens":3}}}` + "\n"
	file, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(second); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pipeline.scanSource(ctx, source); err != nil {
		t.Fatal(err)
	}
	items, err = store.ListDueOutbox(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("post-restart append produced %d outbox rows, want 2", len(items))
	}
}

func TestUsageV2MissingTranscriptDoesNotInventTerminalTombstone(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	projects := filepath.Join(root, "projects")
	if err := os.MkdirAll(projects, 0o700); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(projects, "usage.jsonl")
	line := `{"type":"assistant","sessionId":"session-a","requestId":"request-a","timestamp":"2026-07-15T01:00:00Z","message":{"id":"message-a","model":"claude-sonnet-4","usage":{"input_tokens":10,"output_tokens":5}}}` + "\n"
	if err := os.WriteFile(transcript, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	store, source, _ := newUsageV2TestSource(t, ctx, root, usagev2.ProviderClaude)
	pipeline := &usageV2Pipeline{store: store, sources: []*usageV2Source{source}, taskPins: make(map[string]*usageV2TaskPin)}
	if _, _, err := pipeline.scanSource(ctx, source); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(transcript); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pipeline.scanSource(ctx, source); err != nil {
		t.Fatal(err)
	}
	items, err := store.ListDueOutbox(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].SourceRevision != 1 {
		t.Fatalf("missing directory rewrote canonical history: %+v", items)
	}
	rawCursor, err := store.Cursor(ctx, source.identity.SourceInstanceID, usageV2CursorFile)
	if err != nil {
		t.Fatal(err)
	}
	var cursor usageV2Cursor
	if err := json.Unmarshal(rawCursor, &cursor); err != nil {
		t.Fatal(err)
	}
	for _, event := range cursor.Events {
		if event.State != usagev2.SourceStateCountable || event.Revision != 1 {
			t.Fatalf("missing transcript created terminal state: %+v", event)
		}
	}
}

func TestUsageV2CodexExplicitLineageExcludesInheritedReplay(t *testing.T) {
	parent := loadUsageV2CodexFixture(t, "inherited_parent.jsonl")
	child := loadUsageV2CodexFixture(t, "inherited_child.jsonl")
	lineages, gaps := usageV2CodexLineages([]usagev2.CodexFile{parent, child})
	if len(gaps) != 0 {
		t.Fatalf("explicit lineage gaps=%+v", gaps)
	}
	lineage := lineages["codex-child"]
	if lineage.LineageRoot != "codex-parent" || lineage.LogicalOwnerSession != "codex-child" || lineage.Baseline == nil {
		t.Fatalf("child lineage=%+v", lineage)
	}
	result := usagev2.ReduceCodex([]usagev2.CodexFile{parent, child}, lineages)
	var total usagev2.TokenBuckets
	for _, event := range result.Events {
		if event.State != usagev2.SourceStateCountable {
			continue
		}
		total.InputUncached += event.Tokens.InputUncached
		total.CacheRead += event.Tokens.CacheRead
		total.Output += event.Tokens.Output
		total.Reasoning += event.Tokens.Reasoning
	}
	want := usagev2.TokenBuckets{InputUncached: 105, CacheRead: 25, Output: 50, Reasoning: 12}
	if total != want {
		t.Fatalf("explicit lineage total=%+v, want %+v", total, want)
	}
}

func TestUsageV2CodexInvalidLineageFailsClosed(t *testing.T) {
	parent := loadUsageV2CodexFixture(t, "inherited_parent.jsonl")
	child := loadUsageV2CodexFixture(t, "inherited_child.jsonl")
	child.Lines[0] = []byte(`{"timestamp":"2026-07-15T05:01:00Z","type":"session_meta","payload":{"id":"codex-child","forked_from_id":"different-parent","source":{"subagent":{"thread_spawn":{"parent_thread_id":"codex-parent","depth":1}}}}}`)
	lineages, gaps := usageV2CodexLineages([]usagev2.CodexFile{parent, child})
	if len(gaps) != 1 || gaps[0].Reason != usagev2.ReasonCodexInvalidLineage {
		t.Fatalf("invalid lineage gaps=%+v", gaps)
	}
	if got := lineages["codex-child"]; got.LineageRoot != "codex-child" || got.LogicalOwnerSession != "codex-child" || got.Baseline != nil {
		t.Fatalf("invalid lineage was attributed to a parent: %+v", got)
	}
}

func TestUsageV2UploadAcknowledgesSuccessAndDeadLettersBusinessConflict(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"assistant","sessionId":"s","requestId":"r","timestamp":"2026-07-15T01:00:00Z","message":{"id":"m","model":"claude-sonnet-4","usage":{"input_tokens":10,"output_tokens":5}}}` + "\n"
	if err := os.WriteFile(filepath.Join(root, "projects", "usage.jsonl"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request usageingest.Request
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		outcomes := make([]usageingest.Outcome, len(request.Rows))
		for index, row := range request.Rows {
			status := "accepted"
			if index == len(request.Rows)-1 {
				status = "revision_conflict"
			}
			outcomes[index] = usageingest.Outcome{ClientRowID: row.ClientRowID, Kind: row.Kind, Status: status}
		}
		_ = json.NewEncoder(w).Encode(usageingest.Response{SchemaVersion: usageingest.SchemaVersion, Outcomes: outcomes})
	}))
	defer server.Close()

	store, source, _ := newUsageV2TestSource(t, ctx, root, "claude")
	daemon := New(Config{ServerBaseURL: server.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	daemon.client = NewClient(server.URL)
	source.runtimeID = uuid.NewString()
	source.registration = usageV2TestRegistration(source)
	pipeline := &usageV2Pipeline{daemon: daemon, store: store, sources: []*usageV2Source{source}, taskPins: make(map[string]*usageV2TaskPin)}
	if _, _, err := pipeline.scanSource(ctx, source); err != nil {
		t.Fatal(err)
	}
	// A normalized claim gives the batch a second row so both terminal HTTP
	// 200 outcomes are exercised in one transaction-shaped response.
	items, err := store.ListDueOutbox(ctx, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("initial outbox: rows=%d err=%v", len(items), err)
	}
	evidence := []byte(`{"normalized":true}`)
	digest := sha256.Sum256(evidence)
	if _, err := store.RecordClaim(ctx, usageledger.Claim{
		SourceInstanceID: source.identity.SourceInstanceID, GenerationID: source.identity.GenerationID,
		EventKey: items[0].EventKey, TaskID: uuid.NewString(), ClaimRevision: 1, State: "active",
		EvidenceKind: "claude", EvidenceHash: hex.EncodeToString(digest[:]), BaselinePresent: true,
		UniqueThreadPin: true, AfterBaseline: true, LineageValid: true, Evidence: evidence,
	}); err != nil {
		t.Fatal(err)
	}
	if err := pipeline.uploadDue(ctx); err != nil {
		t.Fatal(err)
	}
	items, err = store.ListDueOutbox(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("terminal outcomes left %d retryable rows", len(items))
	}
}

func TestUsageV2UploadTerminalizesOnlyEventsOutsideCorrectionWindow(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	projects := filepath.Join(root, "projects")
	if err := os.MkdirAll(projects, 0o700); err != nil {
		t.Fatal(err)
	}
	cutoff := time.Now().UTC().Add(-90 * 24 * time.Hour).Truncate(time.Second)
	oldAt := cutoff.Add(-time.Hour)
	newAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	transcript := strings.Join([]string{
		fmt.Sprintf(`{"type":"assistant","sessionId":"old-session","requestId":"old-request","timestamp":%q,"message":{"id":"old-message","model":"claude-sonnet-4","usage":{"input_tokens":10,"output_tokens":5}}}`, oldAt.Format(time.RFC3339Nano)),
		fmt.Sprintf(`{"type":"assistant","sessionId":"new-session","requestId":"new-request","timestamp":%q,"message":{"id":"new-message","model":"claude-sonnet-4","usage":{"input_tokens":7,"output_tokens":3}}}`, newAt.Format(time.RFC3339Nano)),
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(projects, "usage.jsonl"), []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	var delivered []usageingest.Row
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request usageingest.Request
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		delivered = append(delivered, request.Rows...)
		outcomes := make([]usageingest.Outcome, len(request.Rows))
		for index, row := range request.Rows {
			outcomes[index] = usageingest.Outcome{ClientRowID: row.ClientRowID, Kind: row.Kind, Status: "accepted"}
		}
		_ = json.NewEncoder(w).Encode(usageingest.Response{SchemaVersion: usageingest.SchemaVersion, Outcomes: outcomes})
	}))
	defer server.Close()

	store, source, _ := newUsageV2TestSource(t, ctx, root, usagev2.ProviderClaude)
	source.runtimeID = uuid.NewString()
	source.registration = usageV2TestRegistration(source)
	daemon := New(Config{ServerBaseURL: server.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	daemon.client = NewClient(server.URL)
	pipeline := &usageV2Pipeline{daemon: daemon, store: store, sources: []*usageV2Source{source}, taskPins: make(map[string]*usageV2TaskPin)}
	// Simulate an outbox written immediately before a registration refresh
	// advances the server correction boundary.
	if _, _, err := pipeline.scanSource(ctx, source); err != nil {
		t.Fatal(err)
	}
	source.oldestCorrectableAt = cutoff
	if err := pipeline.uploadDue(ctx); err != nil {
		t.Fatal(err)
	}
	if len(delivered) != 1 || delivered[0].Event == nil || !delivered[0].Event.EventAt.Equal(newAt) {
		t.Fatalf("server received rows=%+v, want only the correctable event", delivered)
	}
	backlog, err := store.DeliveryBacklog(ctx, source.identity.SourceInstanceID, source.identity.GenerationID)
	if err != nil {
		t.Fatal(err)
	}
	if backlog.Pending != 0 || backlog.DeadLetters != 0 {
		t.Fatalf("outside-window terminal polluted delivery health: %+v", backlog)
	}
}

func TestUsageV2Upload410RefreshTerminalizesOldTaskRowsAndDeliversNewSiblings(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, source, ledgerPath := newUsageV2TestSource(t, ctx, root, usagev2.ProviderClaude)
	source.runtimeID = uuid.NewString()
	source.registration = usageV2TestRegistration(source)
	oldStartedAt := time.Now().UTC().Add(-100 * 24 * time.Hour).Truncate(time.Millisecond)
	newStartedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	cutoff := oldStartedAt.Add(10 * 24 * time.Hour)
	source.oldestCorrectableAt = oldStartedAt.Add(-24 * time.Hour)
	oldTaskID := uuid.NewString()
	newTaskID := uuid.NewString()

	recordTask := func(taskID string, startedAt time.Time, suffix string) {
		t.Helper()
		if _, err := store.RecordTaskCapture(ctx, usageledger.TaskCapture{
			TaskID: taskID, SourceInstanceID: source.identity.SourceInstanceID,
			GenerationID: source.identity.GenerationID, Provider: usagev2.ProviderClaude,
			Mode: "transcript", StartedAt: startedAt,
			BaselineHash: usageledger.EventKey(source.secret, "baseline", suffix),
			Baseline:     json.RawMessage(`{"version":2}`),
		}); err != nil {
			t.Fatal(err)
		}
		evidence := json.RawMessage(`{"normalized":true}`)
		digest := sha256.Sum256(evidence)
		if _, err := store.RecordClaim(ctx, usageledger.Claim{
			SourceInstanceID: source.identity.SourceInstanceID, GenerationID: source.identity.GenerationID,
			EventKey: usageledger.EventKey(source.secret, "event", suffix), TaskID: taskID,
			ClaimRevision: 1, State: "active", EvidenceKind: "claude",
			EvidenceHash: hex.EncodeToString(digest[:]), BaselinePresent: true,
			UniqueThreadPin: true, AfterBaseline: true, LineageValid: true, Evidence: evidence,
		}); err != nil {
			t.Fatal(err)
		}
	}
	recordTask(oldTaskID, oldStartedAt, "old")
	recordTask(newTaskID, newStartedAt, "new")
	if err := store.ResolveTaskGaps(ctx, source.identity.SourceInstanceID, source.identity.GenerationID, newTaskID); err != nil {
		t.Fatal(err)
	}

	var registrationCalls int
	var ingestRequests [][]usageingest.Row
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/sources"):
			registrationCalls++
			handover := cutoff.Add(-24 * time.Hour)
			_ = json.NewEncoder(w).Encode(usageingest.RegistrationResponse{
				SchemaVersion: usageingest.SchemaVersion, SourceInstanceID: source.identity.SourceInstanceID,
				GenerationID: source.identity.GenerationID, Assignment: "assigned",
				UsageIngestVersions: []string{"v2"}, HandoverAt: &handover,
				OldestCorrectableAt: cutoff, AccountingGenerationStatus: "active",
			})
		case strings.HasSuffix(r.URL.Path, "/ingest"):
			var request usageingest.Request
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				return
			}
			ingestRequests = append(ingestRequests, append([]usageingest.Row(nil), request.Rows...))
			if len(ingestRequests) == 1 {
				w.WriteHeader(http.StatusGone)
				_, _ = w.Write([]byte(`{"error":"claim is older than oldest_correctable_at"}`))
				return
			}
			outcomes := make([]usageingest.Outcome, len(request.Rows))
			for index, row := range request.Rows {
				outcomes[index] = usageingest.Outcome{ClientRowID: row.ClientRowID, Kind: row.Kind, Status: "accepted"}
			}
			_ = json.NewEncoder(w).Encode(usageingest.Response{SchemaVersion: usageingest.SchemaVersion, Outcomes: outcomes})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	daemon := New(Config{ServerBaseURL: server.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	daemon.client = NewClient(server.URL)
	pipeline := &usageV2Pipeline{daemon: daemon, store: store, sources: []*usageV2Source{source}, taskPins: make(map[string]*usageV2TaskPin)}
	if err := pipeline.uploadDue(ctx); err != nil {
		t.Fatal(err)
	}
	if registrationCalls != 1 || len(ingestRequests) != 2 {
		t.Fatalf("registration calls=%d ingest requests=%d", registrationCalls, len(ingestRequests))
	}
	if len(ingestRequests[0]) != 4 || len(ingestRequests[1]) != 2 {
		t.Fatalf("ingest row counts first=%d second=%d", len(ingestRequests[0]), len(ingestRequests[1]))
	}
	for _, row := range ingestRequests[1] {
		if row.TaskCapture != nil && row.TaskCapture.TaskID != newTaskID {
			t.Fatalf("old task capture leaked into refreshed batch: %+v", row.TaskCapture)
		}
		if row.Claim != nil && row.Claim.TaskID != newTaskID {
			t.Fatalf("old claim leaked into refreshed batch: %+v", row.Claim)
		}
	}
	backlog, err := store.DeliveryBacklog(ctx, source.identity.SourceInstanceID, source.identity.GenerationID)
	if err != nil || backlog.Pending != 0 || backlog.DeadLetters != 0 {
		t.Fatalf("refreshed task backlog=%+v err=%v", backlog, err)
	}
	reasons, err := store.UnresolvedTaskGapReasons(ctx, source.identity.SourceInstanceID, source.identity.GenerationID)
	if err != nil || len(reasons) != 0 {
		t.Fatalf("outside-window task gaps=%v err=%v", reasons, err)
	}
	auditDB, err := sql.Open("sqlite", "file:"+ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	defer auditDB.Close()
	var terminals int
	if err := auditDB.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM delivery_terminal
		 WHERE reason = 'outside_correction_window'
		   AND json_extract(receipt_json, '$.authoritative_field') = 'task_captures.started_at'`,
	).Scan(&terminals); err != nil {
		t.Fatal(err)
	}
	if terminals != 2 {
		t.Fatalf("task terminal audits=%d, want old capture and claim", terminals)
	}
}

func TestUsageV2RevisionConflictQueuesHigherRevisionRepair(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"assistant","sessionId":"s","requestId":"r","timestamp":"2026-07-15T01:00:00Z","message":{"id":"m","model":"claude-sonnet-4","usage":{"input_tokens":10,"output_tokens":5}}}` + "\n"
	if err := os.WriteFile(filepath.Join(root, "projects", "usage.jsonl"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	conflictHash := strings.Repeat("a", 64)
	var requests []usageingest.Event
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request usageingest.Request
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		if len(request.Rows) != 1 || request.Rows[0].Event == nil {
			t.Errorf("repair request rows=%+v", request.Rows)
			return
		}
		event := *request.Rows[0].Event
		requests = append(requests, event)
		outcome := usageingest.Outcome{ClientRowID: request.Rows[0].ClientRowID, Kind: "event", Status: "accepted"}
		if len(requests) == 1 {
			seq := int64(2)
			outcome.Status = "revision_conflict"
			outcome.ResolutionSeq = &seq
			outcome.ConflictHashes = []string{conflictHash}
		}
		_ = json.NewEncoder(w).Encode(usageingest.Response{SchemaVersion: usageingest.SchemaVersion, Outcomes: []usageingest.Outcome{outcome}})
	}))
	defer server.Close()

	store, source, _ := newUsageV2TestSource(t, ctx, root, usagev2.ProviderClaude)
	daemon := New(Config{ServerBaseURL: server.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	daemon.client = NewClient(server.URL)
	source.runtimeID = uuid.NewString()
	source.registration = usageV2TestRegistration(source)
	pipeline := &usageV2Pipeline{daemon: daemon, store: store, sources: []*usageV2Source{source}, taskPins: make(map[string]*usageV2TaskPin)}
	if _, _, err := pipeline.scanSource(ctx, source); err != nil {
		t.Fatal(err)
	}
	if err := pipeline.uploadDue(ctx); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 2 {
		t.Fatalf("upload requests=%d, want conflict plus repair", len(requests))
	}
	repair := requests[1]
	if repair.SourceRevision != 2 || repair.ExpectedResolutionSeq == nil || *repair.ExpectedResolutionSeq != 2 ||
		len(repair.ResolvesConflictHashes) != 1 || repair.ResolvesConflictHashes[0] != conflictHash {
		t.Fatalf("repair event=%+v", repair)
	}
	backlog, err := store.DeliveryBacklog(ctx, source.identity.SourceInstanceID, source.identity.GenerationID)
	if err != nil {
		t.Fatal(err)
	}
	if backlog.Pending != 0 || backlog.DeadLetters != 0 {
		t.Fatalf("resolved repair backlog=%+v", backlog)
	}
}

func TestUsageV2Upload410RevokesGenerationWithoutRetry(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"assistant","sessionId":"s","requestId":"r","timestamp":"2026-07-15T01:00:00Z","message":{"id":"m","model":"claude-sonnet-4","usage":{"input_tokens":1,"output_tokens":1}}}` + "\n"
	if err := os.WriteFile(filepath.Join(root, "projects", "usage.jsonl"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusGone)
		_, _ = w.Write([]byte(`{"error":"usage generation is revoked"}`))
	}))
	defer server.Close()
	store, source, _ := newUsageV2TestSource(t, ctx, root, "claude")
	daemon := New(Config{ServerBaseURL: server.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	daemon.client = NewClient(server.URL)
	source.runtimeID = uuid.NewString()
	source.registration = usageV2TestRegistration(source)
	pipeline := &usageV2Pipeline{daemon: daemon, store: store, sources: []*usageV2Source{source}, taskPins: make(map[string]*usageV2TaskPin)}
	if _, _, err := pipeline.scanSource(ctx, source); err != nil {
		t.Fatal(err)
	}
	if err := pipeline.uploadDue(ctx); err == nil {
		t.Fatal("expected 410 upload error")
	}
	if _, _, err := pipeline.scanSource(ctx, source); !errors.Is(err, usageledger.ErrSourceRevoked) {
		t.Fatalf("generation remained collectable after 410: %v", err)
	}
}

func TestUsageV2Upload410RefreshFailureIsolatesOldestAndHonorsDeliveryAgeLimit(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, source, ledgerPath := newUsageV2TestSource(t, ctx, root, usagev2.ProviderClaude)
	source.runtimeID = uuid.NewString()
	source.registration = usageV2TestRegistration(source)
	oldTaskID := uuid.NewString()
	newTaskID := uuid.NewString()
	recordTask := func(taskID, suffix string, startedAt time.Time) {
		t.Helper()
		if _, err := store.RecordTaskCapture(ctx, usageledger.TaskCapture{
			TaskID: taskID, SourceInstanceID: source.identity.SourceInstanceID,
			GenerationID: source.identity.GenerationID, Provider: usagev2.ProviderClaude,
			Mode: "transcript", StartedAt: startedAt,
			BaselineHash: usageledger.EventKey(source.secret, "aged-410-baseline", suffix),
			Baseline:     json.RawMessage(`{"version":2}`),
		}); err != nil {
			t.Fatal(err)
		}
		evidence := json.RawMessage(`{"normalized":true}`)
		digest := sha256.Sum256(evidence)
		if _, err := store.RecordClaim(ctx, usageledger.Claim{
			SourceInstanceID: source.identity.SourceInstanceID, GenerationID: source.identity.GenerationID,
			EventKey: usageledger.EventKey(source.secret, "aged-410-event", suffix), TaskID: taskID,
			ClaimRevision: 1, State: "active", EvidenceKind: "claude",
			EvidenceHash: hex.EncodeToString(digest[:]), BaselinePresent: true,
			UniqueThreadPin: true, AfterBaseline: true, LineageValid: true, Evidence: evidence,
		}); err != nil {
			t.Fatal(err)
		}
	}
	recordTask(oldTaskID, "old", time.Now().UTC().Add(-8*24*time.Hour))
	recordTask(newTaskID, "new", time.Now().UTC().Add(-time.Hour))
	auditDB, err := sql.Open("sqlite", "file:"+ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	defer auditDB.Close()
	if _, err := auditDB.ExecContext(ctx, `UPDATE outbox SET created_at = ?`, time.Now().UTC().Add(-8*24*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}

	var ingestCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/ingest"):
			ingestCalls++
			if ingestCalls == 1 {
				w.WriteHeader(http.StatusGone)
				_, _ = w.Write([]byte(`{"error":"claim is older than oldest_correctable_at"}`))
				return
			}
			var request usageingest.Request
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				return
			}
			outcomes := make([]usageingest.Outcome, len(request.Rows))
			for index, row := range request.Rows {
				outcomes[index] = usageingest.Outcome{ClientRowID: row.ClientRowID, Kind: row.Kind, Status: "accepted"}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(usageingest.Response{SchemaVersion: usageingest.SchemaVersion, Outcomes: outcomes})
		case strings.HasSuffix(r.URL.Path, "/sources"):
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"registration unavailable"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	daemon := New(Config{ServerBaseURL: server.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	daemon.client = NewClient(server.URL)
	pipeline := &usageV2Pipeline{daemon: daemon, store: store, sources: []*usageV2Source{source}, taskPins: make(map[string]*usageV2TaskPin)}
	if err := pipeline.uploadDue(ctx); err == nil {
		t.Fatal("expected 410 plus registration refresh error")
	}
	backlog, err := store.DeliveryBacklog(ctx, source.identity.SourceInstanceID, source.identity.GenerationID)
	if err != nil || backlog.Pending != 2 || backlog.DeadLetters != 2 {
		t.Fatalf("bounded 410 backlog=%+v err=%v", backlog, err)
	}
	var minAttempts, maxAttempts int
	if err := auditDB.QueryRowContext(ctx, `SELECT MIN(attempts), MAX(attempts) FROM dead_letter`).Scan(&minAttempts, &maxAttempts); err != nil {
		t.Fatal(err)
	}
	if minAttempts != 1 || maxAttempts != 1 {
		t.Fatalf("410 retry attempts min=%d max=%d, want one bounded attempt", minAttempts, maxAttempts)
	}
	var pendingAttempts int
	if err := auditDB.QueryRowContext(ctx, `SELECT MAX(attempts) FROM outbox`).Scan(&pendingAttempts); err != nil {
		t.Fatal(err)
	}
	if pendingAttempts != 0 {
		t.Fatalf("correctable sibling consumed retry attempts=%d", pendingAttempts)
	}
	if _, err := auditDB.ExecContext(ctx, `UPDATE outbox SET next_attempt_at = ?`, time.Now().UTC().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := pipeline.uploadDue(ctx); err != nil {
		t.Fatalf("correctable sibling upload after isolation: %v", err)
	}
	backlog, err = store.DeliveryBacklog(ctx, source.identity.SourceInstanceID, source.identity.GenerationID)
	if err != nil || backlog.Pending != 0 || backlog.DeadLetters != 2 {
		t.Fatalf("isolated sibling final backlog=%+v err=%v", backlog, err)
	}
}

func TestUsageV2UploadTransientFailureSchedulesDurableRetry(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"assistant","sessionId":"s","requestId":"r","timestamp":"2026-07-15T01:00:00Z","message":{"id":"m","model":"claude-sonnet-4","usage":{"input_tokens":1,"output_tokens":1}}}` + "\n"
	if err := os.WriteFile(filepath.Join(root, "projects", "usage.jsonl"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	store, source, ledgerPath := newUsageV2TestSource(t, ctx, root, "claude")
	daemon := New(Config{ServerBaseURL: server.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	daemon.client = NewClient(server.URL)
	source.runtimeID = uuid.NewString()
	source.registration = usageV2TestRegistration(source)
	pipeline := &usageV2Pipeline{daemon: daemon, store: store, sources: []*usageV2Source{source}, taskPins: make(map[string]*usageV2TaskPin)}
	if _, _, err := pipeline.scanSource(ctx, source); err != nil {
		t.Fatal(err)
	}
	if err := pipeline.uploadDue(ctx); err == nil {
		t.Fatal("expected transient upload error")
	}
	if due, err := store.ListDueOutbox(ctx, 10); err != nil || len(due) != 0 {
		t.Fatalf("retry row remained immediately due: rows=%d err=%v", len(due), err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := usageledger.Open(ctx, ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if due, err := reopened.ListDueOutbox(ctx, 10); err != nil || len(due) != 0 {
		t.Fatalf("retry schedule was not durable: rows=%d err=%v", len(due), err)
	}
}

func TestUsageV2CoverageAdvancesOnlyAfterAckAndSurfacesReducerGap(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"assistant","sessionId":"s","requestId":"r","timestamp":"2026-07-15T01:00:00Z","message":{"id":"m","model":"claude-sonnet-4","usage":{"input_tokens":1,"output_tokens":1}}}` + "\n"
	if err := os.WriteFile(filepath.Join(root, "projects", "usage.jsonl"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	var coverageRequests []usageingest.CoverageRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/ingest"):
			var request usageingest.Request
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				return
			}
			outcomes := make([]usageingest.Outcome, len(request.Rows))
			for index, row := range request.Rows {
				outcomes[index] = usageingest.Outcome{ClientRowID: row.ClientRowID, Kind: row.Kind, Status: "accepted"}
			}
			_ = json.NewEncoder(w).Encode(usageingest.Response{SchemaVersion: usageingest.SchemaVersion, Outcomes: outcomes})
		case strings.HasSuffix(r.URL.Path, "/coverage"):
			var request usageingest.CoverageRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				return
			}
			coverageRequests = append(coverageRequests, request)
			_ = json.NewEncoder(w).Encode(usageingest.CoverageResponse{SchemaVersion: usageingest.SchemaVersion})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	store, source, _ := newUsageV2TestSource(t, ctx, root, "claude")
	daemon := New(Config{ServerBaseURL: server.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	daemon.client = NewClient(server.URL)
	source.runtimeID = uuid.NewString()
	source.registration = usageV2TestRegistration(source)
	source.handoverAt = time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	pipeline := &usageV2Pipeline{daemon: daemon, store: store, sources: []*usageV2Source{source}, taskPins: make(map[string]*usageV2TaskPin)}
	reduction, _, err := pipeline.scanSource(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	if err := pipeline.reportCoverage(ctx, source, reduction); err != nil {
		t.Fatal(err)
	}
	if len(coverageRequests) != 0 {
		t.Fatal("coverage advanced before the canonical outbox was acknowledged")
	}
	if err := pipeline.uploadDue(ctx); err != nil {
		t.Fatal(err)
	}
	if err := pipeline.reportCoverage(ctx, source, reduction); err != nil {
		t.Fatal(err)
	}
	if len(coverageRequests) != 1 || coverageRequests[0].HealthState != "healthy" {
		t.Fatalf("healthy coverage requests=%+v", coverageRequests)
	}
	reduction.Gaps = []usagev2.CoverageGap{{Provider: "claude", Reason: usagev2.ReasonClaudePayloadConflict}}
	if err := pipeline.reportCoverage(ctx, source, reduction); err != nil {
		t.Fatal(err)
	}
	if len(coverageRequests) != 2 || coverageRequests[1].HealthState != "partial" || coverageRequests[1].ReasonCode != string(usagev2.ReasonClaudePayloadConflict) {
		t.Fatalf("partial coverage requests=%+v", coverageRequests)
	}
	reduction.Gaps = nil
	if err := store.RecordTaskGap(ctx, usageledger.TaskGap{
		SourceInstanceID: source.identity.SourceInstanceID,
		GenerationID:     source.identity.GenerationID,
		TaskID:           uuid.NewString(),
		Provider:         usagev2.ProviderClaude,
		Reason:           usageV2TaskGapNoEvent,
		Detail:           json.RawMessage(`{"durable":true}`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := pipeline.reportCoverage(ctx, source, reduction); err != nil {
		t.Fatal(err)
	}
	if len(coverageRequests) != 3 || coverageRequests[2].HealthState != "partial" || coverageRequests[2].ReasonCode != usageV2TaskGapNoEvent {
		t.Fatalf("durable task gap coverage requests=%+v", coverageRequests)
	}
}

func TestUsageV2UploadSchema4xxDeadLettersWithoutRetry(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"assistant","sessionId":"s","requestId":"r","timestamp":"2026-07-15T01:00:00Z","message":{"id":"m","model":"claude-sonnet-4","usage":{"input_tokens":1,"output_tokens":1}}}` + "\n"
	if err := os.WriteFile(filepath.Join(root, "projects", "usage.jsonl"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"schema mismatch"}`))
	}))
	defer server.Close()
	store, source, _ := newUsageV2TestSource(t, ctx, root, "claude")
	daemon := New(Config{ServerBaseURL: server.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	daemon.client = NewClient(server.URL)
	source.runtimeID = uuid.NewString()
	source.registration = usageV2TestRegistration(source)
	pipeline := &usageV2Pipeline{daemon: daemon, store: store, sources: []*usageV2Source{source}, taskPins: make(map[string]*usageV2TaskPin)}
	if _, _, err := pipeline.scanSource(ctx, source); err != nil {
		t.Fatal(err)
	}
	if err := pipeline.uploadDue(ctx); err == nil {
		t.Fatal("expected schema error")
	}
	backlog, err := store.DeliveryBacklog(ctx, source.identity.SourceInstanceID, source.identity.GenerationID)
	if err != nil {
		t.Fatal(err)
	}
	if backlog.Pending != 0 || backlog.DeadLetters != 1 {
		t.Fatalf("schema error backlog=%+v, want one terminal dead letter", backlog)
	}
	if err := pipeline.uploadDue(ctx); err != nil {
		t.Fatalf("schema error was retried: %v", err)
	}
}

func newUsageV2TestSource(t *testing.T, ctx context.Context, root, provider string) (*usageledger.Store, *usageV2Source, string) {
	t.Helper()
	ledgerDir := t.TempDir()
	if err := os.Chmod(ledgerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ledgerPath := filepath.Join(ledgerDir, "ledger.sqlite")
	store, err := usageledger.Open(ctx, ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	secret := make([]byte, 32)
	for index := range secret {
		secret[index] = byte(index + 1)
	}
	fingerprint, err := usageledger.PathFingerprint(secret, root)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := store.ResolveOrRegisterSource(ctx, provider, "test_jsonl", fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AssignWorkspace(ctx, identity.SourceInstanceID, "workspace", []string{"workspace"}); err != nil {
		t.Fatal(err)
	}
	sourceSecret, err := usageledger.DeriveSourceSecret(secret, identity.SourceInstanceID)
	if err != nil {
		t.Fatal(err)
	}
	transcriptDirs := []string{filepath.Join(root, "projects")}
	if provider == "codex" {
		transcriptDirs = []string{filepath.Join(root, "sessions"), filepath.Join(root, "archived_sessions")}
	}
	return store, &usageV2Source{root: usageRoot{Provider: provider, Path: root, TranscriptDirs: transcriptDirs}, identity: identity, secret: sourceSecret}, ledgerPath
}

func loadUsageV2CodexFixture(t *testing.T, name string) usagev2.CodexFile {
	t.Helper()
	path := filepath.Join("..", "usagev2", "testdata", "codex", name)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	trimmed := strings.TrimSpace(string(raw))
	parts := strings.Split(trimmed, "\n")
	lines := make([][]byte, 0, len(parts))
	for _, part := range parts {
		lines = append(lines, []byte(part))
	}
	return usagev2.CodexFile{FileKey: name, Active: true, Lines: lines}
}

func usageV2TestRegistration(source *usageV2Source) usageingest.Registration {
	ids := []string{source.identity.SourceInstanceID}
	return usageingest.Registration{
		SchemaVersion: usageingest.SchemaVersion, SourceInstanceID: source.identity.SourceInstanceID,
		GenerationID: source.identity.GenerationID, Provider: source.root.Provider,
		SourceKind: source.identity.SourceKind, SourceInstanceIDs: ids,
		SourceSetHash: usageingest.SourceSetHash(ids), ParserVersion: usageV2ParserVersion,
		TaxonomyVersion: usageV2TaxonomyVersion,
	}
}

func TestRegisterUsageV2SourceReturnsStructuredRotationConflict(t *testing.T) {
	currentHash := usageingest.SourceSetHash([]string{uuid.NewString()})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error":                   "source-set rotation is required",
			"code":                    "source_set_rotation_required",
			"current_source_set_hash": currentHash,
		})
	}))
	defer server.Close()
	client := NewClient(server.URL)
	sourceID := uuid.NewString()
	registration := usageingest.Registration{
		SchemaVersion: usageingest.SchemaVersion, SourceInstanceID: sourceID,
		GenerationID: uuid.NewString(), Provider: "claude", SourceKind: "claude_config",
		SourceInstanceIDs: []string{sourceID}, ParserVersion: "test", TaxonomyVersion: "test",
	}
	registration.SourceSetHash = usageingest.SourceSetHash(registration.SourceInstanceIDs)
	_, err := client.RegisterUsageV2Source(context.Background(), uuid.NewString(), registration)
	var conflict *UsageV2SourceSetConflictError
	if !errors.As(err, &conflict) || conflict.CurrentSourceSetHash != currentHash {
		t.Fatalf("registration error=%T %v conflict=%+v", err, err, conflict)
	}
}

func TestParseRetryAfterSupportsSecondsAndHTTPDate(t *testing.T) {
	now := time.Date(2026, 7, 15, 1, 0, 0, 0, time.UTC)
	if got := parseRetryAfter("12", now); got != 12*time.Second {
		t.Fatalf("seconds retry-after=%s", got)
	}
	if got := parseRetryAfter(now.Add(time.Minute).Format(http.TimeFormat), now); got != time.Minute {
		t.Fatalf("date retry-after=%s", got)
	}
}

func TestUsageV2HandoverRequiresSuccessfulFinalLegacyFlush(t *testing.T) {
	daemon := New(Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	handover := time.Now().UTC().Add(-time.Hour).Truncate(time.Hour)
	daemon.setUsageV2Capability(true, map[string]time.Time{"claude": handover})
	if daemon.usesUsageV2("claude", time.Now().UTC()) {
		t.Fatal("v2 activated before the final legacy flush")
	}
	if !daemon.shouldCollectLegacyUsage("claude") {
		t.Fatal("legacy collector did not receive its final flush")
	}
	daemon.markLegacyUsageFinalized("claude", time.Now().UTC())
	if !daemon.usesUsageV2("claude", time.Now().UTC()) || daemon.shouldCollectLegacyUsage("claude") {
		t.Fatal("handover did not become exclusive after the final flush")
	}
	// The minute-level registration refresh must preserve the finalized bit.
	daemon.setUsageV2Capability(true, map[string]time.Time{"claude": handover})
	if !daemon.usesUsageV2("claude", time.Now().UTC()) {
		t.Fatal("registration refresh reopened the legacy interval")
	}
}

func TestUsageV2RegistrationFailureIsIsolatedByProvider(t *testing.T) {
	ctx := context.Background()
	t.Setenv("HOME", t.TempDir())
	handover := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "runtime-claude") {
			http.Error(w, "claude registration unavailable", http.StatusServiceUnavailable)
			return
		}
		var registration usageingest.Registration
		if err := json.NewDecoder(r.Body).Decode(&registration); err != nil {
			t.Error(err)
			return
		}
		_ = json.NewEncoder(w).Encode(usageingest.RegistrationResponse{
			SchemaVersion: usageingest.SchemaVersion, SourceInstanceID: registration.SourceInstanceID,
			GenerationID: registration.GenerationID, Assignment: "assigned",
			UsageIngestVersions: []string{"legacy_v1", "v2"}, HandoverAt: &handover,
			OldestCorrectableAt:    time.Now().UTC().Add(-90 * 24 * time.Hour),
			AccountingGenerationID: registration.GenerationID, AccountingGenerationStatus: "active",
		})
	}))
	defer server.Close()

	daemon := New(Config{ServerBaseURL: server.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	daemon.client = NewClient(server.URL)
	daemon.workspaces["workspace"] = &workspaceState{
		workspaceID: "workspace", runtimeIDs: []string{"runtime-claude", "runtime-codex"},
	}
	daemon.runtimeIndex["runtime-claude"] = Runtime{ID: "runtime-claude", Provider: usagev2.ProviderClaude}
	daemon.runtimeIndex["runtime-codex"] = Runtime{ID: "runtime-codex", Provider: usagev2.ProviderCodex}

	ledgerDirectory := t.TempDir()
	if err := os.Chmod(ledgerDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := usageledger.Open(ctx, filepath.Join(ledgerDirectory, "ledger.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var sources []*usageV2Source
	for _, provider := range []string{usagev2.ProviderClaude, usagev2.ProviderCodex} {
		fingerprint := sha256.Sum256([]byte(provider))
		identity, err := store.ResolveOrRegisterSource(ctx, provider, "test_jsonl", hex.EncodeToString(fingerprint[:]))
		if err != nil {
			t.Fatal(err)
		}
		sources = append(sources, &usageV2Source{root: usageRoot{Provider: provider}, identity: identity})
	}
	pipeline := &usageV2Pipeline{daemon: daemon, store: store, sources: sources}
	if err := pipeline.registerSources(ctx); err == nil || !strings.Contains(err.Error(), "claude") {
		t.Fatalf("provider-scoped failure=%v, want Claude registration error", err)
	}
	if sources[0].runtimeID != "" {
		t.Fatalf("failed Claude source became active with runtime %q", sources[0].runtimeID)
	}
	if sources[1].runtimeID != "runtime-codex" {
		t.Fatalf("Codex registration was paused by Claude failure: runtime=%q", sources[1].runtimeID)
	}
	if !daemon.usesUsageV2(usagev2.ProviderCodex, time.Now().UTC()) {
		t.Fatal("successful Codex provider did not complete its independent handover")
	}
}

func TestUsageV2RegistrationSchedulesRecoverableSourceSetRotation(t *testing.T) {
	ctx := context.Background()
	t.Setenv("HOME", t.TempDir())
	oldSourceID := uuid.NewString()
	oldHash := usageingest.SourceSetHash([]string{oldSourceID})
	var rotation usageingest.SourceSetRotationRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/sources"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"code":                    "source_set_rotation_required",
				"current_source_set_hash": oldHash,
				"error":                   "source set changed",
			})
		case strings.HasSuffix(r.URL.Path, "/source-set/rotate"):
			if err := json.NewDecoder(r.Body).Decode(&rotation); err != nil {
				t.Error(err)
				return
			}
			_ = json.NewEncoder(w).Encode(usageingest.SourceSetRotationResponse{
				SchemaVersion: usageingest.SchemaVersion,
				Status:        "scheduled",
				EffectiveFrom: rotation.EffectiveFrom,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	rootA := t.TempDir()
	store, sourceA, _ := newUsageV2TestSource(t, ctx, rootA, usagev2.ProviderClaude)
	rootB := t.TempDir()
	fingerprint := sha256.Sum256([]byte(rootB))
	identityB, err := store.ResolveOrRegisterSource(ctx, usagev2.ProviderClaude, "test_jsonl", hex.EncodeToString(fingerprint[:]))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AssignWorkspace(ctx, identityB.SourceInstanceID, "workspace", []string{"workspace"}); err != nil {
		t.Fatal(err)
	}
	sourceB := &usageV2Source{root: usageRoot{Provider: usagev2.ProviderClaude, Path: rootB}, identity: identityB}
	runtimeID := uuid.NewString()
	daemon := New(Config{ServerBaseURL: server.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	daemon.client = NewClient(server.URL)
	daemon.workspaces["workspace"] = &workspaceState{workspaceID: "workspace", runtimeIDs: []string{runtimeID}}
	daemon.runtimeIndex[runtimeID] = Runtime{ID: runtimeID, Provider: usagev2.ProviderClaude}
	pipeline := &usageV2Pipeline{daemon: daemon, store: store, sources: []*usageV2Source{sourceA, sourceB}}

	err = pipeline.registerSources(ctx)
	if err == nil || !strings.Contains(err.Error(), "rotation scheduled") {
		t.Fatalf("registerSources error=%v, want scheduled rotation pause", err)
	}
	if rotation.ExpectedSourceSetHash != oldHash || rotation.SchemaVersion != usageingest.SchemaVersion {
		t.Fatalf("rotation provenance=%+v", rotation)
	}
	if len(rotation.Registrations) != 2 {
		t.Fatalf("rotation registrations=%d, want complete two-root set", len(rotation.Registrations))
	}
	wantIDs := []string{sourceA.identity.SourceInstanceID, sourceB.identity.SourceInstanceID}
	sort.Strings(wantIDs)
	if rotation.Registrations[0].SourceInstanceID != wantIDs[0] || rotation.Registrations[1].SourceInstanceID != wantIDs[1] {
		t.Fatalf("rotation source order=%s,%s want=%v", rotation.Registrations[0].SourceInstanceID, rotation.Registrations[1].SourceInstanceID, wantIDs)
	}
	if rotation.Registrations[0].SourceSetHash != usageingest.SourceSetHash(wantIDs) || !rotation.EffectiveFrom.Equal(rotation.EffectiveFrom.UTC().Truncate(time.Hour)) {
		t.Fatalf("rotation set/effective=%+v", rotation)
	}
	if sourceA.runtimeID != "" || sourceB.runtimeID != "" {
		t.Fatal("scheduled source-set became active before its future boundary")
	}
}

func TestUsageV2CodexClaimEvidenceUsesCumulativeBaselineAndExplicitLineage(t *testing.T) {
	baseline := usageV2TaskBaseline{
		Version: 2, Provider: usagev2.ProviderCodex,
		Offsets: map[string]int64{"existing": 4},
		CodexCounters: map[string]usagev2.CodexCounters{
			"parent": {Input: 100, CacheRead: 20, Output: 40, Reasoning: 10},
		},
	}
	descendant := usagev2.Event{
		KeyParts:    []string{"codex-v2", "parent", "child"},
		Occurrences: []usagev2.Occurrence{{SessionID: "child", FileKey: "new-child", Offset: 2}},
	}
	baselinePresent, afterBaseline, lineageValid := usageV2ClaimEvidence(descendant, usagev2.ProviderCodex, "parent", baseline)
	if !baselinePresent || !afterBaseline || !lineageValid {
		t.Fatalf("parent task did not claim explicit descendant: %v/%v/%v", baselinePresent, afterBaseline, lineageValid)
	}
	invalidSelf := descendant
	invalidSelf.KeyParts = []string{"codex-v2", "child", "child"}
	_, _, lineageValid = usageV2ClaimEvidence(invalidSelf, usagev2.ProviderCodex, "parent", baseline)
	if lineageValid {
		t.Fatal("invalid self-root child was attributed to the parent task")
	}
	existingWithoutCounter := usagev2.Event{
		KeyParts:    []string{"codex-v2", "parent", "parent"},
		Occurrences: []usagev2.Occurrence{{SessionID: "missing", FileKey: "existing", Offset: 4}},
	}
	baselinePresent, _, _ = usageV2ClaimEvidence(existingWithoutCounter, usagev2.ProviderCodex, "parent", baseline)
	if baselinePresent {
		t.Fatal("existing Codex file without a cumulative counter baseline was accepted")
	}
}

func TestUsageV2TerminalSnapshotIsExplicitAndTaskOnly(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, source, _ := newUsageV2TestSource(t, ctx, root, usagev2.ProviderClaude)
	source.terminalOnly = true
	source.root.TranscriptDirs = nil
	source.runtimeID = uuid.NewString()
	source.registration = usageV2TestRegistration(source)
	var uploaded []usageingest.Row
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request usageingest.Request
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		uploaded = append(uploaded, request.Rows...)
		outcomes := make([]usageingest.Outcome, len(request.Rows))
		for index, row := range request.Rows {
			outcomes[index] = usageingest.Outcome{ClientRowID: row.ClientRowID, Kind: row.Kind, Status: "accepted"}
		}
		_ = json.NewEncoder(w).Encode(usageingest.Response{SchemaVersion: usageingest.SchemaVersion, Outcomes: outcomes})
	}))
	defer server.Close()
	daemon := New(Config{ServerBaseURL: server.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	daemon.client = NewClient(server.URL)
	pipeline := &usageV2Pipeline{daemon: daemon, store: store, sources: []*usageV2Source{source}, taskPins: make(map[string]*usageV2TaskPin)}
	task := Task{ID: uuid.NewString(), RuntimeID: source.runtimeID}
	if err := pipeline.recordTaskCapture(ctx, task, usagev2.ProviderClaude); err != nil {
		t.Fatal(err)
	}
	if pin := pipeline.taskPins[task.ID]; pin == nil || pin.mode != "terminal_snapshot" {
		t.Fatalf("terminal task pin=%+v", pin)
	}
	if err := pipeline.finishTask(ctx, task, usagev2.ProviderClaude, "", []TaskUsageEntry{{
		Provider: usagev2.ProviderClaude, Model: "claude-sonnet-4",
		InputTokens: 10, CacheReadTokens: 2, CacheWriteTokens: 1, OutputTokens: 5,
	}}); err != nil {
		t.Fatal(err)
	}
	var captureMode, evidenceKind string
	var eventRows, claimRows int
	for _, row := range uploaded {
		switch row.Kind {
		case "task_capture":
			captureMode = row.TaskCapture.Mode
		case "event":
			eventRows++
		case "claim":
			claimRows++
			evidenceKind = row.Claim.EvidenceKind
		}
	}
	if captureMode != "terminal_snapshot" || evidenceKind != "terminal_snapshot" || eventRows != 1 || claimRows != 1 {
		t.Fatalf("terminal upload capture=%q evidence=%q events=%d claims=%d", captureMode, evidenceKind, eventRows, claimRows)
	}
}

func TestUsageV2EmptyClaudeRootPinsTerminalBeforeDelayedTranscriptAppears(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	store, transcript, _ := newUsageV2TestSource(t, ctx, root, usagev2.ProviderClaude)
	terminalFingerprint := sha256.Sum256([]byte("terminal-fallback"))
	terminalIdentity, err := store.ResolveOrRegisterSource(ctx, usagev2.ProviderClaude, "terminal_snapshot", hex.EncodeToString(terminalFingerprint[:]))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AssignWorkspace(ctx, terminalIdentity.SourceInstanceID, "workspace", []string{"workspace"}); err != nil {
		t.Fatal(err)
	}
	runtimeID := uuid.NewString()
	transcript.runtimeID = runtimeID
	transcript.registration = usageV2TestRegistration(transcript)
	terminal := &usageV2Source{
		root:         usageRoot{Provider: usagev2.ProviderClaude},
		identity:     terminalIdentity,
		secret:       transcript.secret,
		terminalOnly: true,
		runtimeID:    runtimeID,
	}
	terminal.registration = usageV2TestRegistration(terminal)
	var uploaded []usageingest.Row
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request usageingest.Request
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		uploaded = append(uploaded, request.Rows...)
		outcomes := make([]usageingest.Outcome, len(request.Rows))
		for index, row := range request.Rows {
			outcomes[index] = usageingest.Outcome{ClientRowID: row.ClientRowID, Kind: row.Kind, Status: "accepted"}
		}
		_ = json.NewEncoder(w).Encode(usageingest.Response{SchemaVersion: usageingest.SchemaVersion, Outcomes: outcomes})
	}))
	defer server.Close()
	daemon := New(Config{ServerBaseURL: server.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	daemon.client = NewClient(server.URL)
	pipeline := &usageV2Pipeline{daemon: daemon, store: store, sources: []*usageV2Source{transcript, terminal}, taskPins: make(map[string]*usageV2TaskPin)}
	task := Task{ID: uuid.NewString(), RuntimeID: runtimeID}
	if err := pipeline.recordTaskCapture(ctx, task, usagev2.ProviderClaude); err != nil {
		t.Fatal(err)
	}
	if pin := pipeline.taskPins[task.ID]; pin == nil || pin.mode != "terminal_snapshot" || len(pin.baselines) != 1 {
		t.Fatalf("empty transcript root did not pin terminal: %+v", pin)
	}
	late := `{"type":"assistant","sessionId":"late","requestId":"late-request","timestamp":"2026-07-15T01:00:00Z","message":{"id":"late-message","model":"claude-sonnet-4","usage":{"input_tokens":99,"output_tokens":88}}}` + "\n"
	if err := os.WriteFile(filepath.Join(root, "projects", "late.jsonl"), []byte(late), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := pipeline.finishTask(ctx, task, usagev2.ProviderClaude, "late", []TaskUsageEntry{{
		Provider: usagev2.ProviderClaude, Model: "claude-sonnet-4", InputTokens: 10, OutputTokens: 5,
	}}); err != nil {
		t.Fatal(err)
	}
	var eventRows int
	for _, row := range uploaded {
		if row.Kind == "event" {
			eventRows++
			if row.Event.InputUncachedTokens != 10 || row.Event.OutputTokens != 5 {
				t.Fatalf("late transcript replaced terminal snapshot: %+v", row.Event)
			}
		}
	}
	if eventRows != 1 {
		t.Fatalf("terminal fallback uploaded %d events, want exactly one", eventRows)
	}
}

func TestUsageV2TranscriptFinishRetriesForDelayedProviderFlush(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	projects := filepath.Join(root, "projects")
	if err := os.MkdirAll(projects, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(projects, "session.jsonl")
	seed := `{"type":"assistant","sessionId":"seed","requestId":"seed-request","timestamp":"2026-07-15T01:00:00Z","message":{"id":"seed-message","model":"claude-sonnet-4","usage":{"input_tokens":1,"output_tokens":1}}}` + "\n"
	if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	store, source, _ := newUsageV2TestSource(t, ctx, root, usagev2.ProviderClaude)
	source.runtimeID = uuid.NewString()
	source.registration = usageV2TestRegistration(source)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request usageingest.Request
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		outcomes := make([]usageingest.Outcome, len(request.Rows))
		for index, row := range request.Rows {
			outcomes[index] = usageingest.Outcome{ClientRowID: row.ClientRowID, Kind: row.Kind, Status: "accepted"}
		}
		_ = json.NewEncoder(w).Encode(usageingest.Response{SchemaVersion: usageingest.SchemaVersion, Outcomes: outcomes})
	}))
	defer server.Close()
	daemon := New(Config{ServerBaseURL: server.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	daemon.client = NewClient(server.URL)
	pipeline := &usageV2Pipeline{daemon: daemon, store: store, sources: []*usageV2Source{source}, taskPins: make(map[string]*usageV2TaskPin)}
	task := Task{ID: uuid.NewString(), RuntimeID: source.runtimeID}
	if err := pipeline.recordTaskCapture(ctx, task, usagev2.ProviderClaude); err != nil {
		t.Fatal(err)
	}
	late := `{"type":"assistant","sessionId":"target","requestId":"target-request","timestamp":"2026-07-15T01:00:01Z","message":{"id":"target-message","model":"claude-sonnet-4","usage":{"input_tokens":10,"output_tokens":5}}}` + "\n"
	writeErr := make(chan error, 1)
	go func() {
		time.Sleep(150 * time.Millisecond)
		file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err == nil {
			_, err = file.WriteString(late)
			closeErr := file.Close()
			if err == nil {
				err = closeErr
			}
		}
		writeErr <- err
	}()
	if err := pipeline.finishTask(ctx, task, usagev2.ProviderClaude, "target", nil); err != nil {
		t.Fatal(err)
	}
	if err := <-writeErr; err != nil {
		t.Fatal(err)
	}
	reasons, err := store.UnresolvedTaskGapReasons(ctx, source.identity.SourceInstanceID, source.identity.GenerationID)
	if err != nil || len(reasons) != 0 {
		t.Fatalf("delayed transcript left task gaps=%v err=%v", reasons, err)
	}
}

func TestConcurrentTasksBeforeHandoverDrainThenPinV2(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, source, _ := newUsageV2TestSource(t, ctx, root, usagev2.ProviderClaude)
	source.terminalOnly = true
	source.root.TranscriptDirs = nil
	source.runtimeID = "rt-claude"
	source.registration = usageV2TestRegistration(source)
	var flushCalls atomic.Int64
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		flushCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	collector := &fakeCollector{
		source:    usagev2.ProviderClaude,
		entries:   makeAmbientEntries(1),
		nextState: json.RawMessage(`{"handover":true}`),
	}
	daemon := newAmbientTestDaemon(t, h, collector)
	pipeline := &usageV2Pipeline{
		daemon: daemon, store: store, sources: []*usageV2Source{source},
		taskPins: make(map[string]*usageV2TaskPin),
	}
	daemon.usageV2 = pipeline
	handover := time.Now().UTC().Add(250 * time.Millisecond)
	source.handoverAt = handover
	daemon.setUsageV2Capability(true, map[string]time.Time{usagev2.ProviderClaude: handover})

	type prepareResult struct {
		taskID     string
		protocol   taskUsageProtocol
		returnedAt time.Time
		err        error
	}
	start := make(chan struct{})
	entered := make(chan struct{}, 2)
	results := make(chan prepareResult, 2)
	taskIDs := []string{uuid.NewString(), uuid.NewString()}
	for _, taskID := range taskIDs {
		taskID := taskID
		go func() {
			entered <- struct{}{}
			<-start
			err := daemon.waitForUsageAccountingClaimGate(ctx, usagev2.ProviderClaude)
			var protocol taskUsageProtocol
			if err == nil {
				protocol, err = daemon.prepareTaskUsage(ctx, Task{ID: taskID, RuntimeID: source.runtimeID}, usagev2.ProviderClaude)
			}
			results <- prepareResult{taskID: taskID, protocol: protocol, returnedAt: time.Now().UTC(), err: err}
		}()
	}
	<-entered
	<-entered
	close(start)
	select {
	case result := <-results:
		t.Fatalf("task became launchable before U: %+v", result)
	case <-time.After(50 * time.Millisecond):
	}

	for range 2 {
		select {
		case result := <-results:
			if result.err != nil {
				t.Fatalf("prepare %s: %v", result.taskID, result.err)
			}
			if result.returnedAt.Before(handover) {
				t.Fatalf("task %s became launchable at %s before U=%s", result.taskID, result.returnedAt, handover)
			}
			if result.protocol.reportLegacy || !result.protocol.captureV2 {
				t.Fatalf("task %s protocol=%+v, want exclusive v2", result.taskID, result.protocol)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for handover drain")
		}
	}
	if flushCalls.Load() != 1 || len(collector.seenPrevStates()) != 1 {
		t.Fatalf("final legacy flush calls=%d scans=%d, want one serialized flush", flushCalls.Load(), len(collector.seenPrevStates()))
	}
	if !daemon.usesUsageV2(usagev2.ProviderClaude, time.Now().UTC()) {
		t.Fatal("v2 did not activate after final legacy flush")
	}
	for _, taskID := range taskIDs {
		pin := pipeline.taskPins[taskID]
		if pin == nil || pin.startedAt.Before(handover) {
			t.Fatalf("task %s v2 baseline pin=%+v, want capture at/after U", taskID, pin)
		}
	}
}

func TestLegacyUsageAlsoFailsClosedAcrossMultipleWorkspaces(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	daemon := New(Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	daemon.workspaces["workspace-a"] = &workspaceState{workspaceID: "workspace-a", runtimeIDs: []string{"runtime-a"}}
	daemon.workspaces["workspace-b"] = &workspaceState{workspaceID: "workspace-b", runtimeIDs: []string{"runtime-b"}}
	daemon.runtimeIndex["runtime-a"] = Runtime{ID: "runtime-a", Provider: "claude"}
	daemon.runtimeIndex["runtime-b"] = Runtime{ID: "runtime-b", Provider: "claude"}
	if got := daemon.selectAmbientRuntime("claude"); got != "" {
		t.Fatalf("ambiguous legacy runtime=%q, want fail-closed empty", got)
	}
}
