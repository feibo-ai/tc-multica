package usageledger

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCommitScanIsAtomicAndSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	store, path, sourceID, generationID := newAssignedStore(t)
	eventAt := time.Date(2026, 7, 15, 1, 2, 3, 0, time.UTC)
	eventKey := testEventKey("event-1")
	event := LocalEvent{
		EventKey:       eventKey,
		SourceRevision: 1,
		PayloadHash:    testHash("payload-1"),
		SourceState:    "countable",
		EventAt:        eventAt,
		Payload:        json.RawMessage(`{"source_revision":1}`),
	}
	result, err := store.CommitScan(ctx, ScanCommit{
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		FileID:           "transcript-1",
		Cursor:           json.RawMessage(`{"offset":10}`),
		Events:           []LocalEvent{event},
	})
	if err != nil {
		t.Fatalf("CommitScan: %v", err)
	}
	if result.Accepted != 1 {
		t.Fatalf("result=%+v, want one accepted event", result)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen usage ledger: %v", err)
	}
	defer store.Close()
	cursor, err := store.Cursor(ctx, sourceID, "transcript-1")
	if err != nil {
		t.Fatal(err)
	}
	if string(cursor) != `{"offset":10}` {
		t.Fatalf("cursor=%s", cursor)
	}
	items, err := store.ListDueOutbox(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].SourceRevision != 1 {
		t.Fatalf("outbox=%+v, want durable source revision 1", items)
	}

	conflicting := event
	conflicting.PayloadHash = testHash("different-payload")
	conflicting.Payload = json.RawMessage(`{"source_revision":1,"different":true}`)
	_, err = store.CommitScan(ctx, ScanCommit{
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		FileID:           "transcript-1",
		Cursor:           json.RawMessage(`{"offset":20}`),
		Events:           []LocalEvent{conflicting},
	})
	if !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("conflicting scan error=%v, want ErrRevisionConflict", err)
	}
	cursor, err = store.Cursor(ctx, sourceID, "transcript-1")
	if err != nil {
		t.Fatal(err)
	}
	if string(cursor) != `{"offset":10}` {
		t.Fatalf("failed scan advanced cursor to %s", cursor)
	}
	items, err = store.ListDueOutbox(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("failed scan changed outbox: %+v", items)
	}
}

func TestCommitScanRevisionAndTombstoneRules(t *testing.T) {
	ctx := context.Background()
	store, _, sourceID, generationID := newAssignedStore(t)
	defer store.Close()
	eventAt := time.Date(2026, 7, 15, 1, 0, 0, 0, time.UTC)
	commit := func(cursor int, event LocalEvent) ScanResult {
		t.Helper()
		encodedCursor, _ := json.Marshal(map[string]int{"offset": cursor})
		result, err := store.CommitScan(ctx, ScanCommit{
			SourceInstanceID: sourceID,
			GenerationID:     generationID,
			FileID:           "file",
			Cursor:           encodedCursor,
			Events:           []LocalEvent{event},
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	rev1 := LocalEvent{
		EventKey: testEventKey("event"), SourceRevision: 1, PayloadHash: testHash("payload-1"), SourceState: "countable",
		EventAt: eventAt, Payload: json.RawMessage(`{"revision":1}`),
	}
	if got := commit(1, rev1); got.Accepted != 1 {
		t.Fatalf("rev1 result=%+v", got)
	}
	if got := commit(2, rev1); got.Duplicate != 1 {
		t.Fatalf("duplicate result=%+v", got)
	}
	rev2 := rev1
	rev2.SourceRevision = 2
	rev2.PayloadHash = testHash("payload-2")
	rev2.Payload = json.RawMessage(`{"revision":2}`)
	if got := commit(3, rev2); got.Accepted != 1 {
		t.Fatalf("rev2 result=%+v", got)
	}
	if got := commit(4, rev1); got.Stale != 1 {
		t.Fatalf("stale result=%+v", got)
	}
	tombstone := rev2
	tombstone.SourceRevision = 3
	tombstone.PayloadHash = testHash("payload-3")
	tombstone.SourceState = "tombstoned"
	tombstone.Payload = json.RawMessage(`{"revision":3,"state":"tombstoned"}`)
	if got := commit(5, tombstone); got.Accepted != 1 {
		t.Fatalf("tombstone result=%+v", got)
	}
	replay := rev2
	replay.SourceRevision = 99
	replay.PayloadHash = testHash("payload-99")
	replay.Payload = json.RawMessage(`{"revision":99}`)
	if got := commit(6, replay); got.Terminal != 1 {
		t.Fatalf("post-tombstone replay result=%+v", got)
	}
	items, err := store.ListDueOutbox(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("outbox has %d items, want rev1/rev2/tombstone only", len(items))
	}
}

func TestCommitScanPersistsCodexOrdinalsAtomically(t *testing.T) {
	ctx := context.Background()
	store, _, sourceID, generationID := newAssignedStore(t)
	defer store.Close()
	ordinalKey := "root\x00owner\x000\x002026-07-15T08:00:02Z\x0010/2/5/1"
	_, err := store.CommitScan(ctx, ScanCommit{
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		FileID:           "rollout",
		Cursor:           json.RawMessage(`{"offset":1}`),
		CodexOrdinals:    map[string]int{ordinalKey: 0},
	})
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.LoadCodexOrdinals(ctx, sourceID, generationID)
	if err != nil {
		t.Fatal(err)
	}
	if state[ordinalKey] != 0 || len(state) != 1 {
		t.Fatalf("ordinal state=%v", state)
	}

	_, err = store.CommitScan(ctx, ScanCommit{
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		FileID:           "rollout",
		Cursor:           json.RawMessage(`{"offset":2}`),
		CodexOrdinals:    map[string]int{ordinalKey: 1},
	})
	if err == nil || !strings.Contains(err.Error(), "ordinal is immutable") {
		t.Fatalf("ordinal reassignment error=%v", err)
	}
	cursor, err := store.Cursor(ctx, sourceID, "rollout")
	if err != nil {
		t.Fatal(err)
	}
	if string(cursor) != `{"offset":1}` {
		t.Fatalf("ordinal conflict advanced cursor to %s", cursor)
	}
}

func TestCommitScanRequiresUnambiguousWorkspace(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "usage", "ledger.sqlite")
	store, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sourceID := NewSourceInstanceID()
	generationID := NewGenerationID()
	if err := store.RegisterSource(ctx, SourceRegistration{
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		Provider:         "claude",
		SourceKind:       "claude_config",
		PathFingerprint:  "fingerprint",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.AssignWorkspace(ctx, sourceID, "", []string{"workspace-a", "workspace-b"}); !errors.Is(err, ErrNeedsAssignment) {
		t.Fatalf("ambiguous assignment error=%v", err)
	}
	_, err = store.CommitScan(ctx, ScanCommit{
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		FileID:           "file",
		Cursor:           json.RawMessage(`{"offset":1}`),
	})
	if !errors.Is(err, ErrNeedsAssignment) {
		t.Fatalf("unassigned scan error=%v", err)
	}
	if _, err := store.Cursor(ctx, sourceID, "file"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unassigned scan cursor error=%v, want sql.ErrNoRows", err)
	}
	if err := store.AssignWorkspace(ctx, sourceID, "workspace-b", []string{"workspace-a"}); !errors.Is(err, ErrNeedsAssignment) {
		t.Fatalf("unauthorized explicit assignment error=%v", err)
	}
	if err := store.AssignWorkspace(ctx, sourceID, "workspace-a", []string{"workspace-a", "workspace-b"}); err != nil {
		t.Fatalf("authorized explicit assignment: %v", err)
	}
}

func TestRegisterSourceRejectsIdentityReuse(t *testing.T) {
	ctx := context.Background()
	store, _, sourceID, generationID := newAssignedStore(t)
	defer store.Close()

	exact := SourceRegistration{
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		Provider:         "codex",
		SourceKind:       "codex_home",
		PathFingerprint:  "fingerprint-" + sourceID,
	}
	if err := store.RegisterSource(ctx, exact); err != nil {
		t.Fatalf("idempotent source registration: %v", err)
	}
	changed := exact
	changed.PathFingerprint = "different-root"
	if err := store.RegisterSource(ctx, changed); !errors.Is(err, ErrSourceIdentity) {
		t.Fatalf("reused source identity error=%v", err)
	}

	otherSource := NewSourceInstanceID()
	reusedGeneration := SourceRegistration{
		SourceInstanceID: otherSource,
		GenerationID:     generationID,
		Provider:         "codex",
		SourceKind:       "codex_home",
		PathFingerprint:  "fingerprint-" + otherSource,
	}
	if err := store.RegisterSource(ctx, reusedGeneration); !errors.Is(err, ErrGenerationIdentity) {
		t.Fatalf("reused generation identity error=%v", err)
	}
	var count int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM usage_sources WHERE source_instance_id = ?`, otherSource).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("failed generation registration left a partial source row")
	}
}

func TestResolveOrRegisterSourcePersistsIdentityAcrossRestartAndRotatesRevokedGeneration(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "ledger.sqlite")
	fingerprint := testHash("canonical-root")

	store, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	first, err := store.ResolveOrRegisterSource(ctx, "codex", "transcript", fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.ResolveOrRegisterSource(ctx, "codex", "transcript", fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("identity changed in one process: first=%+v second=%+v", first, second)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	reopened, err := store.ResolveOrRegisterSource(ctx, "codex", "transcript", fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if reopened != first {
		t.Fatalf("identity changed after restart: first=%+v reopened=%+v", first, reopened)
	}
	if err := store.RevokeGeneration(ctx, first.GenerationID); err != nil {
		t.Fatal(err)
	}
	rotated, err := store.ResolveOrRegisterSource(ctx, "codex", "transcript", fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if rotated.SourceInstanceID != first.SourceInstanceID {
		t.Fatalf("source changed during generation rotation: first=%s rotated=%s", first.SourceInstanceID, rotated.SourceInstanceID)
	}
	if rotated.GenerationID == first.GenerationID {
		t.Fatal("revoked generation was reused")
	}
}

func TestResolveOrRegisterSourceRejectsFingerprintIdentityCollision(t *testing.T) {
	store, _, _, _ := newAssignedStore(t)
	fingerprint := testHash("collision")
	if _, err := store.ResolveOrRegisterSource(context.Background(), "claude", "transcript", fingerprint); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ResolveOrRegisterSource(context.Background(), "codex", "transcript", fingerprint); !errors.Is(err, ErrSourceIdentity) {
		t.Fatalf("expected ErrSourceIdentity, got %v", err)
	}
}

func TestResolveOrRegisterSourceConcurrentCallersShareOneIdentity(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := Open(ctx, filepath.Join(dir, "ledger.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const callers = 12
	results := make(chan SourceRegistration, callers)
	errorsCh := make(chan error, callers)
	var wait sync.WaitGroup
	for range callers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			registration, err := store.ResolveOrRegisterSource(ctx, "claude", "transcript", testHash("concurrent-root"))
			if err != nil {
				errorsCh <- err
				return
			}
			results <- registration
		}()
	}
	wait.Wait()
	close(results)
	close(errorsCh)
	for err := range errorsCh {
		t.Fatal(err)
	}
	var first SourceRegistration
	for registration := range results {
		if first.SourceInstanceID == "" {
			first = registration
			continue
		}
		if registration != first {
			t.Fatalf("concurrent identity mismatch: first=%+v candidate=%+v", first, registration)
		}
	}
	if first.SourceInstanceID == "" {
		t.Fatal("no concurrent resolver returned an identity")
	}
}

func TestTaskCaptureAndClaimBeforeEventWaitForWorkspaceAssignment(t *testing.T) {
	ctx := context.Background()
	store, _, sourceID, generationID := newUnassignedStore(t)
	defer store.Close()
	taskID := testUUID("task-capture")
	created, err := store.RecordTaskCapture(ctx, TaskCapture{
		TaskID:           taskID,
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		Provider:         "claude",
		Mode:             "transcript",
		StartedAt:        time.Date(2026, 7, 15, 2, 0, 0, 0, time.UTC),
		BaselineHash:     testHash("baseline-1"),
		Baseline:         json.RawMessage(`{"files":{"session.jsonl":123}}`),
	})
	if err != nil || !created {
		t.Fatalf("RecordTaskCapture created=%v err=%v", created, err)
	}
	created, err = store.RecordClaim(ctx, Claim{
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		EventKey:         testEventKey("event-before-ingest"),
		TaskID:           taskID,
		ClaimRevision:    1,
		State:            "pending",
		EvidenceKind:     "claude",
		EvidenceHash:     testHash("evidence-1"),
		Evidence:         json.RawMessage(`{"session_pin":"SECRET_SESSION_1","path":"/private/repo"}`),
	})
	if err != nil || !created {
		t.Fatalf("RecordClaim created=%v err=%v", created, err)
	}
	items, err := store.ListDueOutbox(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("unassigned source exposed outbox items: %+v", items)
	}
	if err := store.AssignWorkspace(ctx, sourceID, "", []string{"workspace"}); err != nil {
		t.Fatal(err)
	}
	items, err = store.ListDueOutbox(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].Kind != "task_capture" || items[1].Kind != "claim" {
		t.Fatalf("assigned outbox=%+v", items)
	}
	for _, item := range items {
		payload := string(item.Payload)
		for _, forbidden := range []string{"session.jsonl", "SECRET_SESSION_1", "/private/repo"} {
			if strings.Contains(payload, forbidden) {
				t.Fatalf("%s outbox leaked local evidence %q: %s", item.Kind, forbidden, payload)
			}
		}
		if item.Kind == "claim" {
			var wire map[string]any
			if err := json.Unmarshal(item.Payload, &wire); err != nil {
				t.Fatal(err)
			}
			if wire["status"] != "pending" {
				t.Fatalf("claim wire status=%v payload=%s", wire["status"], payload)
			}
			if _, leaked := wire["state"]; leaked {
				t.Fatalf("claim wire used local-only state field: %s", payload)
			}
		}
	}

	_, err = store.RecordTaskCapture(ctx, TaskCapture{
		TaskID:           taskID,
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		Provider:         "claude",
		Mode:             "terminal_snapshot",
		StartedAt:        time.Date(2026, 7, 15, 2, 0, 0, 0, time.UTC),
		BaselineHash:     testHash("different"),
		Baseline:         json.RawMessage(`{}`),
	})
	if !errors.Is(err, ErrCaptureConflict) {
		t.Fatalf("capture mode conflict error=%v", err)
	}
}

func TestTaskCaptureSupportsEveryRootInOneTaskSourceSet(t *testing.T) {
	ctx := context.Background()
	store, _, sourceA, generationA := newAssignedStore(t)
	defer store.Close()
	sourceB := NewSourceInstanceID()
	generationB := NewGenerationID()
	if err := store.RegisterSource(ctx, SourceRegistration{
		SourceInstanceID: sourceB, GenerationID: generationB, Provider: "claude",
		SourceKind: "claude_projects_jsonl", PathFingerprint: testHash("second-root"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.AssignWorkspace(ctx, sourceB, "workspace", []string{"workspace"}); err != nil {
		t.Fatal(err)
	}
	taskID := testUUID("multi-root-task")
	startedAt := time.Date(2026, 7, 15, 2, 0, 0, 0, time.UTC)
	for index, identity := range []struct{ source, generation string }{{sourceA, generationA}, {sourceB, generationB}} {
		created, err := store.RecordTaskCapture(ctx, TaskCapture{
			TaskID: taskID, SourceInstanceID: identity.source, GenerationID: identity.generation,
			Provider: "claude", Mode: "transcript", StartedAt: startedAt,
			BaselineHash: testHash(fmt.Sprintf("root-%d", index)), Baseline: json.RawMessage(`{"version":2}`),
		})
		if err != nil || !created {
			t.Fatalf("root %d capture created=%v err=%v", index, created, err)
		}
	}
	items, err := store.ListDueOutbox(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	var captures int
	for _, item := range items {
		if item.Kind == "task_capture" {
			captures++
		}
	}
	if captures != 2 {
		t.Fatalf("task capture outbox rows=%d, want one per root", captures)
	}
}

func TestRecordTaskCapturesRollsBackEveryRootWhenOneGenerationIsRevoked(t *testing.T) {
	ctx := context.Background()
	store, _, sourceA, generationA := newAssignedStore(t)
	defer store.Close()
	sourceB := NewSourceInstanceID()
	generationB := NewGenerationID()
	if err := store.RegisterSource(ctx, SourceRegistration{
		SourceInstanceID: sourceB, GenerationID: generationB, Provider: "claude",
		SourceKind: "claude_projects_jsonl", PathFingerprint: testHash("atomic-second-root"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.AssignWorkspace(ctx, sourceB, "workspace", []string{"workspace"}); err != nil {
		t.Fatal(err)
	}
	if err := store.RevokeGeneration(ctx, generationB); err != nil {
		t.Fatal(err)
	}
	taskID := testUUID("atomic-multi-root-task")
	startedAt := time.Date(2026, 7, 15, 2, 0, 0, 0, time.UTC)
	_, err := store.RecordTaskCaptures(ctx, []TaskCapture{
		{TaskID: taskID, SourceInstanceID: sourceA, GenerationID: generationA, Provider: "claude", Mode: "transcript", StartedAt: startedAt, BaselineHash: testHash("atomic-a"), Baseline: json.RawMessage(`{"version":2}`)},
		{TaskID: taskID, SourceInstanceID: sourceB, GenerationID: generationB, Provider: "claude", Mode: "transcript", StartedAt: startedAt, BaselineHash: testHash("atomic-b"), Baseline: json.RawMessage(`{"version":2}`)},
	})
	if !errors.Is(err, ErrSourceRevoked) {
		t.Fatalf("RecordTaskCaptures error=%v, want ErrSourceRevoked", err)
	}
	var captures, outbox, gaps int
	for query, target := range map[string]*int{
		`SELECT COUNT(*) FROM task_captures WHERE task_id = ?`:       &captures,
		`SELECT COUNT(*) FROM outbox WHERE kind = 'task_capture'`:    &outbox,
		`SELECT COUNT(*) FROM task_accounting_gap WHERE task_id = ?`: &gaps,
	} {
		args := []any{}
		if strings.Contains(query, "task_id = ?") {
			args = append(args, taskID)
		}
		if err := store.db.QueryRowContext(ctx, query, args...).Scan(target); err != nil {
			t.Fatal(err)
		}
	}
	if captures != 0 || outbox != 0 || gaps != 0 {
		t.Fatalf("partial atomic capture persisted captures=%d outbox=%d gaps=%d", captures, outbox, gaps)
	}
}

func TestTaskAccountingGapSurvivesReopenUntilExplicitResolution(t *testing.T) {
	ctx := context.Background()
	store, path, sourceID, generationID := newAssignedStore(t)
	taskID := testUUID("durable-task-gap")
	startedAt := time.Date(2026, 7, 15, 2, 0, 0, 0, time.UTC)
	if _, err := store.RecordTaskCapture(ctx, TaskCapture{
		TaskID: taskID, SourceInstanceID: sourceID, GenerationID: generationID,
		Provider: "claude", Mode: "transcript", StartedAt: startedAt,
		BaselineHash: testHash("durable-gap"), Baseline: json.RawMessage(`{"version":2}`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordTaskGap(ctx, TaskGap{
		SourceInstanceID: sourceID, GenerationID: generationID, TaskID: taskID,
		Provider: "claude", Reason: "task_event_not_found", Detail: json.RawMessage(`{"attempt":1}`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	reasons, err := store.UnresolvedTaskGapReasons(ctx, sourceID, generationID)
	if err != nil {
		t.Fatal(err)
	}
	if len(reasons) != 2 || reasons[0] != "task_event_not_found" || reasons[1] != TaskGapAccountingPending {
		t.Fatalf("durable task gap reasons=%v", reasons)
	}
	if err := store.ResolveTaskGaps(ctx, sourceID, generationID, taskID); err != nil {
		t.Fatal(err)
	}
	reasons, err = store.UnresolvedTaskGapReasons(ctx, sourceID, generationID)
	if err != nil || len(reasons) != 0 {
		t.Fatalf("resolved task gap reasons=%v err=%v", reasons, err)
	}
}

func TestClaimRevisionConflictRollsBackAndHigherRevisionRepairs(t *testing.T) {
	ctx := context.Background()
	store, _, sourceID, generationID := newAssignedStore(t)
	defer store.Close()
	claim := Claim{
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		EventKey:         testEventKey("event"),
		TaskID:           testUUID("claim-task"),
		ClaimRevision:    1,
		State:            "pending",
		EvidenceKind:     "codex",
		EvidenceHash:     testHash("evidence-1"),
		Evidence:         json.RawMessage(`{"pin":"thread-1"}`),
	}
	if created, err := store.RecordClaim(ctx, claim); err != nil || !created {
		t.Fatalf("initial claim created=%v err=%v", created, err)
	}
	conflict := claim
	conflict.State = "active"
	conflict.BaselinePresent = true
	conflict.UniqueThreadPin = true
	conflict.AfterBaseline = true
	conflict.LineageValid = true
	conflict.EvidenceHash = testHash("different")
	conflict.Evidence = json.RawMessage(`{"pin":"thread-2"}`)
	if _, err := store.RecordClaim(ctx, conflict); !errors.Is(err, ErrClaimConflict) {
		t.Fatalf("same revision conflict error=%v", err)
	}
	assertRowCount(t, store, "outbox", 1)
	repair := claim
	repair.ClaimRevision = 2
	repair.State = "active"
	repair.BaselinePresent = true
	repair.UniqueThreadPin = true
	repair.AfterBaseline = true
	repair.LineageValid = true
	repair.EvidenceHash = testHash("evidence-2")
	repair.Evidence = json.RawMessage(`{"pin":"thread-1","after_baseline":true}`)
	if created, err := store.RecordClaim(ctx, repair); err != nil || !created {
		t.Fatalf("repair claim created=%v err=%v", created, err)
	}
	assertRowCount(t, store, "outbox", 2)
}

func TestOutboxConflictAndRetryExhaustionAreDurableDeadLetters(t *testing.T) {
	ctx := context.Background()
	store, _, sourceID, generationID := newAssignedStore(t)
	defer store.Close()
	addEvent := func(key string) int64 {
		t.Helper()
		eventKey := testEventKey(key)
		_, err := store.CommitScan(ctx, ScanCommit{
			SourceInstanceID: sourceID,
			GenerationID:     generationID,
			FileID:           key,
			Cursor:           json.RawMessage(`{"offset":1}`),
			Events: []LocalEvent{{
				EventKey: eventKey, SourceRevision: 1, PayloadHash: testHash(key), SourceState: "countable",
				EventAt: time.Now().UTC(), Payload: json.RawMessage(`{"event":"` + key + `"}`),
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		items, err := store.ListDueOutbox(ctx, 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range items {
			if item.EventKey == eventKey {
				return item.ID
			}
		}
		t.Fatalf("outbox item %s not found", key)
		return 0
	}

	conflictID := addEvent("conflict")
	if err := store.CompleteOutbox(ctx, conflictID, OutcomeClaimConflict, json.RawMessage(`{"status":"claim_conflict"}`)); err != nil {
		t.Fatal(err)
	}
	assertRowCount(t, store, "outbox", 0)
	assertRowCount(t, store, "dead_letter", 1)

	retryID := addEvent("retry")
	if _, err := store.db.ExecContext(ctx, `UPDATE outbox SET attempts = ? WHERE id = ?`, defaultMaxDeliveryAttempts-1, retryID); err != nil {
		t.Fatal(err)
	}
	if err := store.RetryOutbox(ctx, retryID, errors.New("server unavailable"), time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	assertRowCount(t, store, "outbox", 0)
	assertRowCount(t, store, "dead_letter", 2)
	var attempts int
	if err := store.db.QueryRowContext(ctx, `
		SELECT attempts FROM dead_letter WHERE outbox_id = ?`, retryID).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != defaultMaxDeliveryAttempts {
		t.Fatalf("dead-letter attempts=%d want=%d", attempts, defaultMaxDeliveryAttempts)
	}
}

func TestWireContractRejectsStableServerSchemaFailures(t *testing.T) {
	validEvent := LocalEvent{
		EventKey:       testEventKey("valid-event"),
		SourceRevision: 1,
		PayloadHash:    testHash("valid-payload"),
		SourceState:    "countable",
		EventAt:        time.Now().UTC(),
		Payload:        json.RawMessage(`{"valid":true}`),
	}
	invalidEventKey := validEvent
	invalidEventKey.EventKey = "not-an-hmac"
	if err := validateEvent(invalidEventKey); err == nil {
		t.Fatal("malformed event_key entered the durable outbox contract")
	}
	invalidPayloadHash := validEvent
	invalidPayloadHash.PayloadHash = strings.ToUpper(testHash("uppercase"))
	if err := validateEvent(invalidPayloadHash); err == nil {
		t.Fatal("uppercase payload_hash entered the durable outbox contract")
	}

	validClaim := Claim{
		SourceInstanceID: testUUID("source"),
		GenerationID:     testUUID("generation"),
		EventKey:         testEventKey("claim-event"),
		TaskID:           testUUID("task"),
		ClaimRevision:    1,
		State:            "pending",
		EvidenceKind:     "claude",
		EvidenceHash:     testHash("claim-evidence"),
		Evidence:         json.RawMessage(`{}`),
	}
	for _, producerInvalidState := range []string{"conflict", "transferred", "revoked"} {
		candidate := validClaim
		candidate.State = producerInvalidState
		if err := validateClaim(candidate); err == nil {
			t.Fatalf("server-owned claim state %q entered producer wire", producerInvalidState)
		}
	}
	invalidTask := validClaim
	invalidTask.TaskID = "task-1"
	if err := validateClaim(invalidTask); err == nil {
		t.Fatal("non-UUID task_id entered claim wire")
	}

	validCapture := TaskCapture{
		TaskID:           validClaim.TaskID,
		SourceInstanceID: validClaim.SourceInstanceID,
		GenerationID:     validClaim.GenerationID,
		Provider:         "claude",
		Mode:             "transcript",
		StartedAt:        time.Now().UTC(),
		BaselineHash:     testHash("baseline"),
		Baseline:         json.RawMessage(`{}`),
	}
	invalidCapture := validCapture
	invalidCapture.GenerationID = "generation-1"
	if err := validateTaskCapture(invalidCapture); err == nil {
		t.Fatal("non-UUID generation_id entered task-capture wire")
	}
}

func TestLedgerFilesArePrivate(t *testing.T) {
	store, path, _, _ := newAssignedStore(t)
	defer store.Close()
	assertMode(t, filepath.Dir(path), 0o700)
	assertMode(t, path, 0o600)
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(path + suffix); err == nil {
			assertMode(t, path+suffix, 0o600)
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
}

func TestOpenRejectsFutureSchemaWithoutDowngradingVersion(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "usage", "ledger.sqlite")
	store, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	futureVersion := ledgerSchemaVersion + 1
	if _, err := db.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, futureVersion)); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := Open(ctx, path); !errors.Is(err, ErrUnsupportedSchema) {
		t.Fatalf("Open future schema error=%v, want ErrUnsupportedSchema", err)
	}
	db, err = sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != futureVersion {
		t.Fatalf("future schema version was changed to %d", version)
	}
}

func TestDeliveryBacklogAndAuthDeferralDoNotConsumeRetryBudget(t *testing.T) {
	ctx := context.Background()
	store, _, sourceID, generationID := newAssignedStore(t)
	defer store.Close()
	event := LocalEvent{
		EventKey:       testEventKey("delivery-health"),
		SourceRevision: 1,
		PayloadHash:    testHash("delivery-health"),
		SourceState:    "countable",
		EventAt:        time.Date(2026, 7, 15, 1, 0, 0, 0, time.UTC),
		Payload:        json.RawMessage(`{"source_revision":1}`),
	}
	if _, err := store.CommitScan(ctx, ScanCommit{
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		FileID:           "delivery-health",
		Cursor:           json.RawMessage(`{"offset":1}`),
		Events:           []LocalEvent{event},
	}); err != nil {
		t.Fatal(err)
	}
	backlog, err := store.DeliveryBacklog(ctx, sourceID, generationID)
	if err != nil || backlog.Pending != 1 || backlog.DeadLetters != 0 {
		t.Fatalf("initial backlog=%+v err=%v", backlog, err)
	}
	items, err := store.ListDueOutbox(ctx, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("outbox rows=%d err=%v", len(items), err)
	}
	if err := store.DeferOutbox(ctx, items[0].ID, errors.New("unauthorized"), time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var attempts int
	if err := store.db.QueryRowContext(ctx, `SELECT attempts FROM outbox WHERE id = ?`, items[0].ID).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != 0 {
		t.Fatalf("auth deferral consumed %d attempts", attempts)
	}
	if err := store.CompleteOutbox(ctx, items[0].ID, OutcomeServerIncompatible, json.RawMessage(`{"status":400}`)); err != nil {
		t.Fatal(err)
	}
	backlog, err = store.DeliveryBacklog(ctx, sourceID, generationID)
	if err != nil || backlog.Pending != 0 || backlog.DeadLetters != 1 {
		t.Fatalf("terminal backlog=%+v err=%v", backlog, err)
	}
}

func TestDiscardOutboxAuditsExpectedTerminalWithoutDeadLetter(t *testing.T) {
	ctx := context.Background()
	store, _, sourceID, generationID := newAssignedStore(t)
	defer store.Close()
	eventKey := testEventKey("outside-correction-window")
	if _, err := store.CommitScan(ctx, ScanCommit{
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		FileID:           "outside-correction-window",
		Cursor:           json.RawMessage(`{"offset":1}`),
		Events: []LocalEvent{{
			EventKey: eventKey, SourceRevision: 1, PayloadHash: testHash("outside-correction-window"),
			SourceState: "countable", EventAt: time.Now().UTC().Add(-100 * 24 * time.Hour),
			Payload: json.RawMessage(`{"source_revision":1}`),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	items, err := store.ListDueOutbox(ctx, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("outbox rows=%d err=%v", len(items), err)
	}
	receipt := json.RawMessage(`{"reason":"outside_correction_window"}`)
	if err := store.DiscardOutbox(ctx, items[0].ID, "outside_correction_window", receipt); err != nil {
		t.Fatal(err)
	}
	backlog, err := store.DeliveryBacklog(ctx, sourceID, generationID)
	if err != nil || backlog.Pending != 0 || backlog.DeadLetters != 0 {
		t.Fatalf("expected terminal polluted backlog=%+v err=%v", backlog, err)
	}
	var reason string
	if err := store.db.QueryRowContext(ctx, `SELECT reason FROM delivery_terminal WHERE outbox_id = ?`, items[0].ID).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if reason != "outside_correction_window" {
		t.Fatalf("terminal reason=%q", reason)
	}
	var ackedAt sql.NullInt64
	if err := store.db.QueryRowContext(ctx, `SELECT acked_at FROM usage_events WHERE generation_id = ? AND event_key = ?`, generationID, eventKey).Scan(&ackedAt); err != nil {
		t.Fatal(err)
	}
	if !ackedAt.Valid {
		t.Fatal("terminalized raw event was not made retention-eligible")
	}
}

func TestDiscardTaskOutboxBeforeUsesCaptureStartAndResolvesGap(t *testing.T) {
	ctx := context.Background()
	store, _, sourceID, generationID := newAssignedStore(t)
	defer store.Close()
	taskID := testUUID("outside-window-task")
	eventKey := testEventKey("outside-window-task-event")
	startedAt := time.Now().UTC().Add(-100 * 24 * time.Hour).Truncate(time.Millisecond)
	cutoff := startedAt.Add(10 * 24 * time.Hour)
	if _, err := store.RecordTaskCapture(ctx, TaskCapture{
		TaskID: taskID, SourceInstanceID: sourceID, GenerationID: generationID,
		Provider: "claude", Mode: "transcript", StartedAt: startedAt,
		BaselineHash: testHash("outside-window-task-baseline"), Baseline: json.RawMessage(`{"version":2}`),
	}); err != nil {
		t.Fatal(err)
	}
	evidence := json.RawMessage(`{"normalized":true}`)
	if _, err := store.RecordClaim(ctx, Claim{
		SourceInstanceID: sourceID, GenerationID: generationID,
		EventKey: eventKey, TaskID: taskID, ClaimRevision: 1, State: "active",
		EvidenceKind: "claude", EvidenceHash: testHash("outside-window-task-evidence"),
		BaselinePresent: true, UniqueThreadPin: true, AfterBaseline: true, LineageValid: true,
		Evidence: evidence,
	}); err != nil {
		t.Fatal(err)
	}
	items, err := store.ListDueOutbox(ctx, 10)
	if err != nil || len(items) != 2 {
		t.Fatalf("task outbox rows=%d err=%v", len(items), err)
	}
	for _, item := range items {
		discarded, err := store.DiscardTaskOutboxBefore(ctx, item.ID, cutoff)
		if err != nil || !discarded {
			t.Fatalf("discard kind=%s discarded=%v err=%v", item.Kind, discarded, err)
		}
	}
	backlog, err := store.DeliveryBacklog(ctx, sourceID, generationID)
	if err != nil || backlog.Pending != 0 || backlog.DeadLetters != 0 {
		t.Fatalf("outside-window task backlog=%+v err=%v", backlog, err)
	}
	reasons, err := store.UnresolvedTaskGapReasons(ctx, sourceID, generationID)
	if err != nil || len(reasons) != 0 {
		t.Fatalf("outside-window task gaps=%v err=%v", reasons, err)
	}
	var terminals int
	if err := store.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM delivery_terminal
		 WHERE generation_id = ? AND reason = 'outside_correction_window'
		   AND json_extract(receipt_json, '$.authoritative_field') = 'task_captures.started_at'`,
		generationID,
	).Scan(&terminals); err != nil {
		t.Fatal(err)
	}
	if terminals != 2 {
		t.Fatalf("audited task terminals=%d, want capture and claim", terminals)
	}
	var captureAcked, claimAcked sql.NullInt64
	if err := store.db.QueryRowContext(ctx, `
		SELECT acked_at FROM task_captures WHERE generation_id = ? AND task_id = ?`,
		generationID, taskID,
	).Scan(&captureAcked); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `
		SELECT acked_at FROM claims WHERE generation_id = ? AND event_key = ? AND task_id = ?`,
		generationID, eventKey, taskID,
	).Scan(&claimAcked); err != nil {
		t.Fatal(err)
	}
	if !captureAcked.Valid || !claimAcked.Valid {
		t.Fatalf("task terminal raw ack capture=%v claim=%v", captureAcked.Valid, claimAcked.Valid)
	}
}

func newAssignedStore(t *testing.T) (*Store, string, string, string) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "usage", "ledger.sqlite")
	store, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	sourceID := NewSourceInstanceID()
	generationID := NewGenerationID()
	if err := store.RegisterSource(ctx, SourceRegistration{
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		Provider:         "codex",
		SourceKind:       "codex_home",
		PathFingerprint:  "fingerprint-" + sourceID,
	}); err != nil {
		store.Close()
		t.Fatal(err)
	}
	if err := store.AssignWorkspace(ctx, sourceID, "", []string{"workspace"}); err != nil {
		store.Close()
		t.Fatal(err)
	}
	return store, path, sourceID, generationID
}

func newUnassignedStore(t *testing.T) (*Store, string, string, string) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "usage", "ledger.sqlite")
	store, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	sourceID := NewSourceInstanceID()
	generationID := NewGenerationID()
	if err := store.RegisterSource(ctx, SourceRegistration{
		SourceInstanceID: sourceID,
		GenerationID:     generationID,
		Provider:         "claude",
		SourceKind:       "claude_config",
		PathFingerprint:  "fingerprint-" + sourceID,
	}); err != nil {
		store.Close()
		t.Fatal(err)
	}
	return store, path, sourceID, generationID
}

func assertRowCount(t *testing.T, store *Store, table string, want int) {
	t.Helper()
	var got int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("%s row count=%d want=%d", table, got, want)
	}
}

func testUUID(seed string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(seed)).String()
}

func testHash(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func testEventKey(value string) string {
	return EventKey([]byte("0123456789abcdef0123456789abcdef"), "usage-ledger-test-v2", value)
}
