package daemon

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestRuntimeSetWatcherFanOut pins the multi-subscriber contract: every
// subscribed channel must receive a nudge on each notify, and unsubscribed
// channels must not.
func TestRuntimeSetWatcherFanOut(t *testing.T) {
	t.Parallel()

	w := newRuntimeSetWatcher()
	chA, unsubA := w.Subscribe()
	chB, unsubB := w.Subscribe()
	defer unsubA()
	defer unsubB()

	w.notify()
	for _, ch := range []<-chan struct{}{chA, chB} {
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatal("expected each subscriber to receive a nudge")
		}
	}

	// Coalescing: a second notify before the subscriber drains must not
	// block, and the subscriber should still see exactly one pending nudge.
	w.notify()
	w.notify()
	select {
	case <-chA:
	default:
		t.Fatal("expected coalesced nudge to be pending")
	}
	select {
	case <-chA:
		t.Fatal("expected only one coalesced nudge to be queued")
	default:
	}

	// Unsubscribed channels must not get nudges. Drain any in-flight nudge
	// on chB first so we observe only post-unsubscribe behaviour.
	select {
	case <-chB:
	default:
	}
	unsubB()
	w.notify()
	select {
	case <-chB:
		t.Fatal("unsubscribed channel must not receive a nudge")
	case <-time.After(50 * time.Millisecond):
	}
}

// TestRunRuntimePollerIsolatesSlowRuntime is the regression test for
// MUL-1744's main symptom: a slow ClaimTask on one runtime must not delay
// claims on any other runtime. The pre-refactor pollLoop's serial round-
// robin made every runtime wait behind the slow one's HTTP roundtrip.
//
// MaxConcurrentTasks=4 leaves headroom so each runtime gets its own slot.
// The poller does acquire a slot before claiming (see runRuntimePoller for
// why), so this test deliberately uses a capacity that fits both runtimes
// concurrently — that's the case where slot-before-claim still gives full
// isolation.
func TestRunRuntimePollerIsolatesSlowRuntime(t *testing.T) {
	t.Parallel()

	var fastClaims atomic.Int64
	slowEntered := make(chan struct{}, 1)
	releaseSlow := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/runtimes/runtime-slow/tasks/claim"):
			select {
			case slowEntered <- struct{}{}:
			default:
			}
			select {
			case <-releaseSlow:
			case <-r.Context().Done():
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"task":null}`))
		case strings.HasSuffix(path, "/runtimes/runtime-fast/tasks/claim"):
			fastClaims.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"task":null}`))
		default:
			http.Error(w, "unexpected path: "+path, http.StatusNotFound)
		}
	}))
	defer srv.Close()
	defer close(releaseSlow)

	d := New(Config{
		ServerBaseURL:      srv.URL,
		HeartbeatInterval:  time.Hour, // disable WS-suppression effects
		PollInterval:       50 * time.Millisecond,
		MaxConcurrentTasks: 4,
	}, slog.New(slog.NewTextHandler(noopWriter{}, nil)))
	d.runtimeIndex["runtime-slow"] = Runtime{ID: "runtime-slow", Provider: "claude"}
	d.runtimeIndex["runtime-fast"] = Runtime{ID: "runtime-fast", Provider: "claude"}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sem := newTaskSlotSemaphore(d.cfg.MaxConcurrentTasks)
	var taskWG sync.WaitGroup

	slowCtx, slowCancel := context.WithCancel(ctx)
	defer slowCancel()
	go d.runRuntimePoller(slowCtx, ctx, "runtime-slow", sem, make(chan struct{}, 1), &taskWG)

	fastCtx, fastCancel := context.WithCancel(ctx)
	defer fastCancel()
	go d.runRuntimePoller(fastCtx, ctx, "runtime-fast", sem, make(chan struct{}, 1), &taskWG)

	// Wait for the slow handler to actually enter (so we know its claim is
	// in flight) before checking fast-runtime progress.
	select {
	case <-slowEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("slow runtime claim never entered server handler")
	}

	// Within a short window, the fast runtime should issue several claims.
	// Pre-isolation, it would be stuck behind the still-blocked slow claim.
	deadline := time.After(2 * time.Second)
	for fastClaims.Load() < 3 {
		select {
		case <-deadline:
			t.Fatalf("fast runtime made only %d claims while slow runtime blocked; expected ≥3", fastClaims.Load())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func TestRuntimePollerDoesNotClaimUntilStartupCapabilityResolves(t *testing.T) {
	var claims atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/tasks/claim") {
			claims.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"task":null}`))
	}))
	defer srv.Close()

	d := New(Config{
		ServerBaseURL: srv.URL, PollInterval: 10 * time.Millisecond,
		MaxConcurrentTasks: 1,
	}, slog.New(slog.NewTextHandler(noopWriter{}, nil)))
	d.runtimeIndex["runtime-claude"] = Runtime{ID: "runtime-claude", Provider: "claude"}
	d.pauseUsageCollectionForCapabilityCheck()
	sem := newTaskSlotSemaphore(1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var taskWG sync.WaitGroup
	go func() {
		d.runRuntimePoller(ctx, ctx, "runtime-claude", sem, make(chan struct{}, 1), &taskWG)
		close(done)
	}()

	time.Sleep(2 * usageClaimGatePoll)
	if got := claims.Load(); got != 0 {
		cancel()
		<-done
		t.Fatalf("startup-unknown poller made %d ClaimTask calls", got)
	}
	if len(sem) != 1 || d.activeTasks.Load() != 0 {
		cancel()
		<-done
		t.Fatalf("startup gate consumed capacity: slots=%d active=%d", len(sem), d.activeTasks.Load())
	}

	// An old server resolves this provider directly to legacy. The same poller
	// should then begin claiming without a restart.
	d.setUsageV2Capability(false, nil)
	deadline := time.Now().Add(2 * time.Second)
	for claims.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if claims.Load() == 0 {
		cancel()
		<-done
		t.Fatal("poller did not resume after capability resolved to legacy")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("poller did not stop after context cancellation")
	}
}

func TestRuntimePollerAccountingGateCancellationReturnsImmediately(t *testing.T) {
	var claims atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		claims.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"task":null}`))
	}))
	defer srv.Close()
	d := New(Config{
		ServerBaseURL: srv.URL, PollInterval: 10 * time.Millisecond,
		MaxConcurrentTasks: 1,
	}, slog.New(slog.NewTextHandler(noopWriter{}, nil)))
	d.runtimeIndex["runtime-claude"] = Runtime{ID: "runtime-claude", Provider: "claude"}
	d.pauseUsageCollectionForCapabilityCheck()
	sem := newTaskSlotSemaphore(1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var taskWG sync.WaitGroup
	go func() {
		d.runRuntimePoller(ctx, ctx, "runtime-claude", sem, make(chan struct{}, 1), &taskWG)
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("accounting-gated poller ignored context cancellation")
	}
	if claims.Load() != 0 || len(sem) != 1 {
		t.Fatalf("cancelled gate touched claim/capacity: claims=%d slots=%d", claims.Load(), len(sem))
	}
}

func TestRuntimePollerFutureHandoverFlushesBeforeClaimWithoutTakingSlot(t *testing.T) {
	collector := &fakeCollector{source: "claude"}
	var claims atomic.Int64
	var claimBeforeFlush atomic.Bool
	var firstClaimAt atomic.Int64
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/tasks/claim") {
			if len(collector.seenPrevStates()) == 0 {
				claimBeforeFlush.Store(true)
			}
			claims.Add(1)
			firstClaimAt.CompareAndSwap(0, time.Now().UTC().UnixNano())
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"task":null}`))
	})
	d := newAmbientTestDaemon(t, h, collector)
	d.cfg.PollInterval = 10 * time.Millisecond
	d.cfg.MaxConcurrentTasks = 1
	d.usageV2 = &usageV2Pipeline{}
	handover := time.Now().UTC().Add(300 * time.Millisecond)
	d.setUsageV2Capability(true, map[string]time.Time{"claude": handover})
	sem := newTaskSlotSemaphore(1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var taskWG sync.WaitGroup
	go func() {
		d.runRuntimePoller(ctx, ctx, "rt-claude", sem, make(chan struct{}, 1), &taskWG)
		close(done)
	}()

	time.Sleep(100 * time.Millisecond)
	if got := claims.Load(); got != 0 {
		cancel()
		<-done
		t.Fatalf("future-U poller claimed %d tasks before U", got)
	}
	if len(sem) != 1 || d.activeTasks.Load() != 0 {
		cancel()
		<-done
		t.Fatalf("future-U gate consumed capacity: slots=%d active=%d", len(sem), d.activeTasks.Load())
	}
	deadline := time.Now().Add(2 * time.Second)
	for claims.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if claims.Load() == 0 {
		cancel()
		<-done
		t.Fatal("poller did not claim after U")
	}
	if claimBeforeFlush.Load() || len(collector.seenPrevStates()) != 1 {
		cancel()
		<-done
		t.Fatalf("claim preceded final legacy flush: before=%v scans=%d", claimBeforeFlush.Load(), len(collector.seenPrevStates()))
	}
	if claimedAt := time.Unix(0, firstClaimAt.Load()).UTC(); claimedAt.Before(handover) {
		cancel()
		<-done
		t.Fatalf("first claim at %s before U=%s", claimedAt, handover)
	}
	cancel()
	<-done
}

func TestRuntimePollerUsageGateIsProviderScoped(t *testing.T) {
	var claudeClaims atomic.Int64
	var codexClaims atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/runtime-claude/"):
			claudeClaims.Add(1)
		case strings.Contains(r.URL.Path, "/runtime-codex/"):
			codexClaims.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"task":null}`))
	}))
	defer srv.Close()

	d := New(Config{
		ServerBaseURL: srv.URL, PollInterval: 10 * time.Millisecond,
		MaxConcurrentTasks: 2,
	}, slog.New(slog.NewTextHandler(noopWriter{}, nil)))
	d.runtimeIndex["runtime-claude"] = Runtime{ID: "runtime-claude", Provider: "claude"}
	d.runtimeIndex["runtime-codex"] = Runtime{ID: "runtime-codex", Provider: "codex"}
	d.usageV2 = &usageV2Pipeline{}
	d.setUsageV2Capability(false, nil)
	d.setUsageV2Capability(true, map[string]time.Time{"claude": time.Now().UTC().Add(time.Hour)})
	sem := newTaskSlotSemaphore(2)
	ctx, cancel := context.WithCancel(context.Background())
	var taskWG sync.WaitGroup
	var pollers sync.WaitGroup
	for _, runtimeID := range []string{"runtime-claude", "runtime-codex"} {
		pollers.Add(1)
		go func() {
			defer pollers.Done()
			d.runRuntimePoller(ctx, ctx, runtimeID, sem, make(chan struct{}, 1), &taskWG)
		}()
	}
	deadline := time.Now().Add(2 * time.Second)
	for codexClaims.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if codexClaims.Load() == 0 {
		cancel()
		pollers.Wait()
		t.Fatal("legacy Codex poller was blocked by Claude future U")
	}
	if got := claudeClaims.Load(); got != 0 {
		cancel()
		pollers.Wait()
		t.Fatalf("Claude future-U poller made %d claims", got)
	}
	cancel()
	pollers.Wait()
}

func TestRuntimePollersElapsedHandoverShutdownDoesNotWaitForAccountingLock(t *testing.T) {
	var claims atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/tasks/claim") {
			claims.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"task":null}`))
	}))
	defer srv.Close()

	d := New(Config{
		ServerBaseURL: srv.URL, PollInterval: 10 * time.Millisecond,
		MaxConcurrentTasks: 2,
	}, slog.New(slog.NewTextHandler(noopWriter{}, nil)))
	d.runtimeIndex["runtime-claude"] = Runtime{ID: "runtime-claude", Provider: "claude"}
	d.runtimeIndex["runtime-codex"] = Runtime{ID: "runtime-codex", Provider: "codex"}
	d.usageV2 = &usageV2Pipeline{}
	elapsedHandover := time.Now().UTC().Add(-time.Minute)
	d.setUsageV2Capability(true, map[string]time.Time{
		"claude": elapsedHandover,
		"codex":  elapsedHandover,
	})

	// Model one provider's final flush holding the global accounting boundary.
	// Both elapsed-U pollers must remain pre-claim and still stop on cancellation.
	d.usageAccountingMu.Lock()
	locked := true
	defer func() {
		if locked {
			d.usageAccountingMu.Unlock()
		}
	}()

	sem := newTaskSlotSemaphore(2)
	ctx, cancel := context.WithCancel(context.Background())
	var taskWG sync.WaitGroup
	var pollers sync.WaitGroup
	for _, runtimeID := range []string{"runtime-claude", "runtime-codex"} {
		runtimeID := runtimeID
		pollers.Add(1)
		go func() {
			defer pollers.Done()
			d.runRuntimePoller(ctx, ctx, runtimeID, sem, make(chan struct{}, 1), &taskWG)
		}()
	}
	time.Sleep(5 * usageAccountingLockPoll)
	if got := claims.Load(); got != 0 {
		cancel()
		pollers.Wait()
		t.Fatalf("elapsed-U pollers made %d claims while accounting lock was held", got)
	}
	if len(sem) != 2 {
		cancel()
		pollers.Wait()
		t.Fatalf("elapsed-U gate consumed capacity: slots=%d", len(sem))
	}

	started := time.Now()
	cancel()
	done := make(chan struct{})
	go func() {
		pollers.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("elapsed-U pollers waited for accounting lock during shutdown")
	}
	if elapsed := time.Since(started); elapsed > 250*time.Millisecond {
		t.Fatalf("elapsed-U poller shutdown took %s", elapsed)
	}

	d.usageAccountingMu.Unlock()
	locked = false
}

// TestRunRuntimePollerSkipsClaimWhenAtCapacity pins the slot-before-claim
// invariant: when no execution slots are available, the poller must NOT
// call ClaimTask. Pre-claiming and then waiting for a slot would let the
// task pile up in server-side `dispatched` state and race the 5-minute
// `dispatchTimeoutSeconds` sweeper, recreating the exact failure mode this
// issue is fixing.
func TestRunRuntimePollerSkipsClaimWhenAtCapacity(t *testing.T) {
	t.Parallel()

	var claimAttempts atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/tasks/claim") {
			claimAttempts.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"task":null}`))
	}))
	defer srv.Close()

	d := New(Config{
		ServerBaseURL:      srv.URL,
		HeartbeatInterval:  time.Hour,
		PollInterval:       20 * time.Millisecond,
		MaxConcurrentTasks: 1,
	}, slog.New(slog.NewTextHandler(noopWriter{}, nil)))
	d.runtimeIndex["runtime-busy"] = Runtime{ID: "runtime-busy", Provider: "claude"}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Drain the only slot to simulate a long-running handleTask occupying
	// capacity. The poller must observe an empty sem and skip ClaimTask.
	sem := newTaskSlotSemaphore(d.cfg.MaxConcurrentTasks)
	<-sem // hold it: never returned during this test

	var taskWG sync.WaitGroup
	go d.runRuntimePoller(ctx, ctx, "runtime-busy", sem, make(chan struct{}, 1), &taskWG)

	// Give the poller several PollInterval ticks to race against the empty
	// sem. With slot-before-claim it must report zero claim attempts; the
	// older "claim first" path would have hammered ClaimTask each tick.
	time.Sleep(200 * time.Millisecond)

	if got := claimAttempts.Load(); got != 0 {
		t.Fatalf("poller called ClaimTask %d times while at capacity; want 0 — pre-claiming risks server-side dispatch_timeout", got)
	}
}

func TestRunRuntimePollerClaimsWhenSlotBecomesAvailable(t *testing.T) {
	t.Parallel()

	var claimAttempts atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/tasks/claim") {
			claimAttempts.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"task":null}`))
	}))
	defer srv.Close()

	d := New(Config{
		ServerBaseURL:      srv.URL,
		HeartbeatInterval:  time.Hour,
		PollInterval:       time.Hour,
		MaxConcurrentTasks: 1,
	}, slog.New(slog.NewTextHandler(noopWriter{}, nil)))
	d.runtimeIndex["runtime-waiting"] = Runtime{ID: "runtime-waiting", Provider: "claude"}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sem := newTaskSlotSemaphore(d.cfg.MaxConcurrentTasks)
	slot := <-sem

	var taskWG sync.WaitGroup
	wakeup := make(chan struct{}, 1)
	go d.runRuntimePoller(ctx, ctx, "runtime-waiting", sem, wakeup, &taskWG)
	wakeup <- struct{}{}

	time.Sleep(100 * time.Millisecond)
	if got := claimAttempts.Load(); got != 0 {
		t.Fatalf("poller claimed before a slot was available; got %d claims", got)
	}

	sem <- slot

	deadline := time.After(2 * time.Second)
	for claimAttempts.Load() < 1 {
		select {
		case <-deadline:
			t.Fatal("poller did not claim after a slot became available")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// TestPollLoopShutdownWaitsForPollersBeforeTaskWG is a race-detector
// regression for the WaitGroup misuse GPT-Boy flagged: pollLoop must not
// call taskWG.Wait while a poller goroutine could still execute
// taskWG.Add(1). The supervisor uses a separate pollerWG that this test
// implicitly exercises by running shutdown concurrently with a task being
// dispatched.
func TestPollLoopShutdownWaitsForPollersBeforeTaskWG(t *testing.T) {
	t.Parallel()

	taskID := "00000000-0000-0000-0000-000000000001"
	releaseClaim := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(path, "/tasks/claim"):
			// Block until the test releases. When released, return a real task
			// so the poller proceeds into the slot/dispatch path — exactly the
			// window where taskWG.Add(1) races with shutdown's taskWG.Wait.
			select {
			case <-releaseClaim:
			case <-r.Context().Done():
				w.Write([]byte(`{"task":null}`))
				return
			}
			w.Write([]byte(`{"task":{"id":"` + taskID + `","runtime_id":"runtime-1","issue_id":"issue-1","agent":{"name":"test"}}}`))
		case strings.HasSuffix(path, "/start"):
			w.Write([]byte(`{}`))
		case strings.HasSuffix(path, "/fail"):
			w.Write([]byte(`{}`))
		case strings.HasSuffix(path, "/complete"):
			w.Write([]byte(`{}`))
		case strings.HasSuffix(path, "/progress"):
			w.Write([]byte(`{}`))
		default:
			w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	d := New(Config{
		ServerBaseURL:      srv.URL,
		HeartbeatInterval:  time.Hour,
		PollInterval:       50 * time.Millisecond,
		MaxConcurrentTasks: 1,
	}, slog.New(slog.NewTextHandler(noopWriter{}, nil)))
	d.workspaces["ws-1"] = &workspaceState{
		workspaceID: "ws-1",
		runtimeIDs:  []string{"runtime-1"},
	}
	d.runtimeIndex["runtime-1"] = Runtime{ID: "runtime-1", Provider: "claude"}

	ctx, cancel := context.WithCancel(context.Background())
	pollDone := make(chan error, 1)
	go func() {
		pollDone <- d.pollLoop(ctx, nil)
	}()

	// Let the poller enter ClaimTask, then trigger shutdown right as the
	// claim is about to return a task. The race is the window between
	// ClaimTask returning and taskWG.Add(1) executing.
	time.Sleep(100 * time.Millisecond)
	close(releaseClaim)
	cancel()

	select {
	case <-pollDone:
	case <-time.After(5 * time.Second):
		t.Fatal("pollLoop did not return within shutdown deadline")
	}
}

func TestPollLoopTargetsRuntimeWakeup(t *testing.T) {
	t.Parallel()

	var fastClaims atomic.Int64
	var slowClaims atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/runtimes/runtime-fast/tasks/claim"):
			fastClaims.Add(1)
		case strings.HasSuffix(path, "/runtimes/runtime-slow/tasks/claim"):
			slowClaims.Add(1)
		default:
			http.Error(w, "unexpected path: "+path, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"task":null}`))
	}))
	defer srv.Close()

	d := New(Config{
		ServerBaseURL:      srv.URL,
		HeartbeatInterval:  time.Hour,
		PollInterval:       time.Hour,
		MaxConcurrentTasks: 4,
	}, slog.New(slog.NewTextHandler(noopWriter{}, nil)))
	d.workspaces["ws-1"] = &workspaceState{
		workspaceID: "ws-1",
		runtimeIDs:  []string{"runtime-fast", "runtime-slow"},
	}
	d.runtimeIndex["runtime-fast"] = Runtime{ID: "runtime-fast", Provider: "claude"}
	d.runtimeIndex["runtime-slow"] = Runtime{ID: "runtime-slow", Provider: "claude"}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	taskWakeups := make(chan taskWakeup, 1)
	pollDone := make(chan error, 1)
	go func() {
		pollDone <- d.pollLoop(ctx, taskWakeups)
	}()

	taskWakeups <- taskWakeup{}

	deadline := time.After(2 * time.Second)
	for fastClaims.Load() < 1 || slowClaims.Load() < 1 {
		select {
		case <-deadline:
			t.Fatalf("initial poll did not claim both runtimes; fast=%d slow=%d", fastClaims.Load(), slowClaims.Load())
		case <-time.After(10 * time.Millisecond):
		}
	}

	fastClaims.Store(0)
	slowClaims.Store(0)
	taskWakeups <- taskWakeup{runtimeID: "runtime-fast"}

	deadline = time.After(2 * time.Second)
	for fastClaims.Load() < 1 {
		select {
		case <-deadline:
			t.Fatal("targeted wakeup did not wake runtime-fast")
		case <-time.After(10 * time.Millisecond):
		}
	}

	time.Sleep(100 * time.Millisecond)
	if got := slowClaims.Load(); got != 0 {
		t.Fatalf("targeted wakeup woke runtime-slow %d times; want 0", got)
	}

	cancel()
	select {
	case <-pollDone:
	case <-time.After(5 * time.Second):
		t.Fatal("pollLoop did not stop")
	}
}

// TestRunRuntimeHeartbeatIsolatesSlowRuntime is the heartbeat-side mirror of
// the poll-isolation test: a slow SendHeartbeat for one runtime must not
// block other runtimes' heartbeats.
func TestRunRuntimeHeartbeatIsolatesSlowRuntime(t *testing.T) {
	t.Parallel()

	var fastBeats atomic.Int64
	slowEntered := make(chan struct{}, 1)
	releaseSlow := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := make([]byte, 1024)
		n, _ := r.Body.Read(body)
		payload := string(body[:n])
		switch {
		case strings.Contains(payload, `"runtime-slow"`):
			select {
			case slowEntered <- struct{}{}:
			default:
			}
			select {
			case <-releaseSlow:
			case <-r.Context().Done():
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{}`))
		case strings.Contains(payload, `"runtime-fast"`):
			fastBeats.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{}`))
		default:
			http.Error(w, "unexpected payload", http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	defer close(releaseSlow)

	d := New(Config{
		ServerBaseURL:     srv.URL,
		HeartbeatInterval: 50 * time.Millisecond,
	}, slog.New(slog.NewTextHandler(noopWriter{}, nil)))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go d.runRuntimeHeartbeat(ctx, "runtime-slow")
	go d.runRuntimeHeartbeat(ctx, "runtime-fast")

	select {
	case <-slowEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("slow heartbeat never entered server handler")
	}

	deadline := time.After(2 * time.Second)
	for fastBeats.Load() < 3 {
		select {
		case <-deadline:
			t.Fatalf("fast runtime sent only %d heartbeats while slow runtime blocked; expected ≥3", fastBeats.Load())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// noopWriter discards log output so the test runner doesn't get noisy.
type noopWriter struct{}

func (noopWriter) Write(p []byte) (int, error) { return len(p), nil }
