package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/usageingest"
	"github.com/multica-ai/multica/server/internal/usageledger"
)

func TestSecurePurgeUsageRevokesServerBeforeDeletingLocalLedger(t *testing.T) {
	ctx := context.Background()
	remoteCalled := false
	d, pipeline, ledgerPath, secretPath, closeServer := newUsagePurgeTestDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		remoteCalled = true
		var request usageingest.SourceSetRevokeRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode request: %v", err)
			http.Error(w, "invalid", http.StatusBadRequest)
			return
		}
		if err := usageingest.ValidateSourceSetRevoke(request); err != nil {
			t.Errorf("validate request: %v", err)
			http.Error(w, "invalid", http.StatusBadRequest)
			return
		}
		revoked := make([]usageingest.RevokedSourceGeneration, 0, len(request.Registrations))
		for _, registration := range request.Registrations {
			revoked = append(revoked, usageingest.RevokedSourceGeneration{
				SourceInstanceID: registration.SourceInstanceID,
				GenerationID:     registration.GenerationID,
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(usageingest.SourceSetRevokeResponse{
			SchemaVersion: usageingest.SchemaVersion,
			Status:        "revoked",
			SourceSetHash: request.SourceSetHash,
			Revoked:       revoked,
		})
	})
	defer closeServer()

	result, err := d.securePurgeUsage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !remoteCalled || result.Status != "purged" || result.RevokedGenerations != 1 {
		t.Fatalf("remote_called=%v result=%+v", remoteCalled, result)
	}
	if !pipeline.purged {
		t.Fatal("pipeline was not terminalized after purge")
	}
	if _, exists, markerErr := readUsagePurgeMarker(pipeline.registryDir); markerErr != nil || exists {
		t.Fatalf("purge marker exists=%v err=%v after success", exists, markerErr)
	}
	for _, path := range []string{ledgerPath, ledgerPath + "-wal", ledgerPath + "-shm", secretPath} {
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("purged path %s still exists or stat failed: %v", path, statErr)
		}
	}
	if d.tryEnterClaim() {
		d.exitClaim()
		t.Fatal("claim barrier reopened after successful purge")
	}
}

func TestSecurePurgeUsageRemoteFailurePreservesLocalLedger(t *testing.T) {
	d, pipeline, ledgerPath, secretPath, closeServer := newUsagePurgeTestDaemon(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "server unavailable", http.StatusServiceUnavailable)
	})
	defer closeServer()

	_, err := d.securePurgeUsage(context.Background())
	if !errors.Is(err, ErrUsagePurgeRemoteRevocation) {
		t.Fatalf("error = %v", err)
	}
	if !pipeline.purged {
		t.Fatal("pipeline remained active after ambiguous remote revocation")
	}
	if _, exists, markerErr := readUsagePurgeMarker(pipeline.registryDir); markerErr != nil || !exists {
		t.Fatalf("purge marker exists=%v err=%v after remote failure", exists, markerErr)
	}
	for _, path := range []string{ledgerPath, secretPath} {
		if _, statErr := os.Lstat(path); statErr != nil {
			t.Fatalf("local path %s was not preserved: %v", path, statErr)
		}
	}
	if d.tryEnterClaim() {
		d.exitClaim()
		t.Fatal("claim barrier reopened after ambiguous remote revocation")
	}
}

func TestUsagePurgePendingSurvivesRestartAndRecoversWithoutCollection(t *testing.T) {
	var phase atomic.Int32
	phase.Store(1)
	var remoteCalls atomic.Int32
	d, pipeline, ledgerPath, _, closeServer := newUsagePurgeTestDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		remoteCalls.Add(1)
		if phase.Load() == 1 {
			http.Error(w, "response unknown", http.StatusServiceUnavailable)
			return
		}
		var request usageingest.SourceSetRevokeRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid", http.StatusBadRequest)
			return
		}
		revoked := make([]usageingest.RevokedSourceGeneration, 0, len(request.Registrations))
		for _, registration := range request.Registrations {
			revoked = append(revoked, usageingest.RevokedSourceGeneration{
				SourceInstanceID: registration.SourceInstanceID,
				GenerationID:     registration.GenerationID,
			})
		}
		_ = json.NewEncoder(w).Encode(usageingest.SourceSetRevokeResponse{
			SchemaVersion: usageingest.SchemaVersion, Status: "already_revoked",
			SourceSetHash: request.SourceSetHash, Revoked: revoked,
		})
	})
	defer closeServer()
	registryDir := pipeline.registryDir
	secret, err := os.ReadFile(filepath.Join(registryDir, "installation.secret"))
	if err != nil {
		t.Fatal(err)
	}
	eventKey := usageledger.EventKey(secret, "pending-restart-event")
	if _, err := pipeline.store.CommitScan(context.Background(), usageledger.ScanCommit{
		SourceInstanceID: pipeline.sources[0].identity.SourceInstanceID,
		GenerationID:     pipeline.sources[0].identity.GenerationID,
		FileID:           "pending-restart",
		Cursor:           json.RawMessage(`{"offset":1}`),
		Events: []usageledger.LocalEvent{{
			EventKey: eventKey, SourceRevision: 1,
			PayloadHash: usageledger.EventKey(secret, "pending-restart-payload"),
			SourceState: "countable", EventAt: time.Now().UTC(),
			Payload: json.RawMessage(`{"usage":1}`),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.securePurgeUsage(context.Background()); !errors.Is(err, ErrUsagePurgeRemoteRevocation) {
		t.Fatalf("first purge error = %v", err)
	}
	if err := pipeline.Close(); err != nil {
		t.Fatal(err)
	}
	d.setUsageV2Pipeline(nil)

	d2 := New(Config{ServerBaseURL: d.client.baseURL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d2.client = NewClient(d.client.baseURL)
	recovery, err := d2.openUsagePurgeRecoveryPipelineAt(context.Background(), registryDir)
	if err != nil {
		t.Fatal(err)
	}
	if recovery == nil {
		t.Fatal("startup did not open recovery-only pipeline")
	}
	defer recovery.Close()
	d2.installUsagePurgeRecovery(recovery)
	if d2.tryEnterClaim() {
		d2.exitClaim()
		t.Fatal("startup reopened task claims while purge marker existed")
	}
	recovery.run(context.Background())
	if got := remoteCalls.Load(); got != 1 {
		t.Fatalf("recovery pipeline performed upload or registration; remote calls=%d", got)
	}
	items, err := recovery.store.ListDueOutbox(context.Background(), 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("recovery changed outbox items=%d err=%v", len(items), err)
	}

	phase.Store(2)
	result, err := d2.securePurgeUsage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != "purged" || remoteCalls.Load() != 2 {
		t.Fatalf("result=%+v remote_calls=%d", result, remoteCalls.Load())
	}
	if _, err := os.Lstat(ledgerPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ledger remains after recovery purge: %v", err)
	}
	if _, exists, err := readUsagePurgeMarker(registryDir); err != nil || exists {
		t.Fatalf("marker exists=%v err=%v after recovery", exists, err)
	}
}

func TestUsagePurgeMarkerRejectsSymlinkWidePermissionsAndCorruption(t *testing.T) {
	valid := usagePurgeTestMarker(t)
	t.Run("secure creation", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeUsagePurgeMarker(dir, valid); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(usagePurgeMarkerPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("marker mode=%v", info.Mode().Perm())
		}
	})
	t.Run("symlink", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "target")
		if err := os.WriteFile(target, []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, usagePurgeMarkerPath(dir)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := readUsagePurgeMarker(dir); err == nil {
			t.Fatal("symlink marker was accepted")
		}
	})
	t.Run("wide permissions", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeUsagePurgeMarker(dir, valid); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(usagePurgeMarkerPath(dir), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, err := readUsagePurgeMarker(dir); err == nil {
			t.Fatal("wide marker permissions were accepted")
		}
	})
	t.Run("corrupt", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(usagePurgeMarkerPath(dir), []byte(`{"version":1`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := readUsagePurgeMarker(dir); err == nil {
			t.Fatal("corrupt marker was accepted")
		}
	})
}

func usagePurgeTestMarker(t *testing.T) usagePurgePendingMarker {
	t.Helper()
	sourceID := uuid.NewString()
	registration := usageingest.Registration{
		SchemaVersion: usageingest.SchemaVersion, SourceInstanceID: sourceID,
		GenerationID: uuid.NewString(), Provider: "claude", SourceKind: "claude_projects_jsonl",
		SourceInstanceIDs: []string{sourceID}, ParserVersion: usageV2ParserVersion,
		TaxonomyVersion: usageV2TaxonomyVersion,
	}
	registration.SourceSetHash = usageingest.SourceSetHash(registration.SourceInstanceIDs)
	return usagePurgePendingMarker{
		Version: usagePurgeMarkerVersion, CreatedAt: time.Now().UTC(),
		Providers: []usagePurgeRemotePlan{{
			Provider: "claude", RuntimeID: uuid.NewString(),
			Request: usageingest.SourceSetRevokeRequest{
				SchemaVersion: usageingest.SchemaVersion,
				SourceSetHash: registration.SourceSetHash,
				Reason:        "test purge", Registrations: []usageingest.Registration{registration},
			},
		}},
	}
}

func TestSecurePurgeUsageSecondProviderFailurePreservesLedgerAndStopsCollection(t *testing.T) {
	var providers []string
	d, pipeline, ledgerPath, secretPath, closeServer := newUsagePurgeTestDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		var request usageingest.SourceSetRevokeRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid", http.StatusBadRequest)
			return
		}
		provider := request.Registrations[0].Provider
		providers = append(providers, provider)
		if provider == "codex" {
			http.Error(w, "codex unavailable", http.StatusServiceUnavailable)
			return
		}
		revoked := []usageingest.RevokedSourceGeneration{{
			SourceInstanceID: request.Registrations[0].SourceInstanceID,
			GenerationID:     request.Registrations[0].GenerationID,
		}}
		_ = json.NewEncoder(w).Encode(usageingest.SourceSetRevokeResponse{
			SchemaVersion: usageingest.SchemaVersion, Status: "revoked",
			SourceSetHash: request.SourceSetHash, Revoked: revoked,
		})
	})
	defer closeServer()
	secret, err := os.ReadFile(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	codexIdentity, err := pipeline.store.ResolveOrRegisterSource(
		context.Background(), "codex", "codex_rollout_jsonl",
		usageledger.EventKey(secret, "purge-test-codex-root"),
	)
	if err != nil {
		t.Fatal(err)
	}
	pipeline.sources = append(pipeline.sources, &usageV2Source{
		root: usageRoot{Provider: "codex"}, identity: codexIdentity, runtimeID: uuid.NewString(),
	})

	_, err = d.securePurgeUsage(context.Background())
	if !errors.Is(err, ErrUsagePurgeRemoteRevocation) {
		t.Fatalf("error = %v", err)
	}
	if len(providers) != 2 || providers[0] != "claude" || providers[1] != "codex" {
		t.Fatalf("provider revoke order = %v", providers)
	}
	for _, path := range []string{ledgerPath, secretPath} {
		if _, statErr := os.Lstat(path); statErr != nil {
			t.Fatalf("local path %s was not preserved: %v", path, statErr)
		}
	}
	if !pipeline.purged {
		t.Fatal("collection resumed after partial cross-provider revocation")
	}
	if d.tryEnterClaim() {
		d.exitClaim()
		t.Fatal("claims resumed after partial cross-provider revocation")
	}
}

func TestUsagePurgeHandlerRequiresExplicitConfirmation(t *testing.T) {
	t.Parallel()
	d := &Daemon{}

	request := httptest.NewRequest(http.MethodPost, "/usage-v2/purge", nil)
	recorder := httptest.NewRecorder()
	d.usagePurgeHandler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", recorder.Code)
	}
}

func TestUsagePurgeHandlerRejectsBusyDaemonWithoutCancelling(t *testing.T) {
	t.Parallel()
	cancelled := make(chan struct{})
	d := &Daemon{cancelFunc: func() { close(cancelled) }}
	d.activeTasks.Store(1)
	request := httptest.NewRequest(http.MethodPost, "/usage-v2/purge", strings.NewReader(`{"confirmation":"PURGE"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Multica-Usage-Purge", "PURGE")
	recorder := httptest.NewRecorder()
	d.usagePurgeHandler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusConflict {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	select {
	case <-cancelled:
		t.Fatal("busy purge cancelled daemon")
	case <-time.After(20 * time.Millisecond):
	}
}

func TestUsagePurgeHandlerStopsAfterAmbiguousRemoteFailure(t *testing.T) {
	d, _, ledgerPath, secretPath, closeServer := newUsagePurgeTestDaemon(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "response lost", http.StatusServiceUnavailable)
	})
	defer closeServer()
	ctx, cancel := context.WithCancel(context.Background())
	d.cancelFunc = cancel
	request := httptest.NewRequest(http.MethodPost, "/usage-v2/purge", strings.NewReader(`{"confirmation":"PURGE"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Multica-Usage-Purge", "PURGE")
	recorder := httptest.NewRecorder()
	d.usagePurgeHandler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("daemon was not cancelled after ambiguous remote revoke")
	}
	for _, path := range []string{ledgerPath, secretPath} {
		if _, statErr := os.Lstat(path); statErr != nil {
			t.Fatalf("local path %s was not preserved: %v", path, statErr)
		}
	}
}

func newUsagePurgeTestDaemon(
	t *testing.T,
	remote http.HandlerFunc,
) (*Daemon, *usageV2Pipeline, string, string, func()) {
	t.Helper()
	server := httptest.NewServer(remote)
	registryDir := t.TempDir()
	if err := os.Chmod(registryDir, 0o700); err != nil {
		t.Fatal(err)
	}
	secretPath := filepath.Join(registryDir, "installation.secret")
	secret, err := usageledger.LoadOrCreateInstallationSecret(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	ledgerPath := filepath.Join(registryDir, "ledger.sqlite")
	store, err := usageledger.Open(context.Background(), ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	identity, err := store.ResolveOrRegisterSource(
		context.Background(),
		"claude",
		"claude_projects_jsonl",
		usageledger.EventKey(secret, "purge-test-root"),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AssignWorkspace(context.Background(), identity.SourceInstanceID, "workspace", []string{"workspace"}); err != nil {
		t.Fatal(err)
	}
	runtimeID := uuid.NewString()
	source := &usageV2Source{
		root:      usageRoot{Provider: "claude"},
		identity:  identity,
		runtimeID: runtimeID,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	d := New(Config{ServerBaseURL: server.URL}, logger)
	d.client = NewClient(server.URL)
	pipeline := &usageV2Pipeline{
		daemon: d, store: store, registryDir: registryDir,
		sources: []*usageV2Source{source}, taskPins: make(map[string]*usageV2TaskPin),
	}
	d.usageV2 = pipeline
	return d, pipeline, ledgerPath, secretPath, server.Close
}
