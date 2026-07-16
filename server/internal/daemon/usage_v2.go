package daemon

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/usageingest"
	"github.com/multica-ai/multica/server/internal/usageledger"
	"github.com/multica-ai/multica/server/internal/usagev2"
)

const (
	usageV2ParserVersion    = "local-reducer-v2.1"
	usageV2TaxonomyVersion  = "usage-v2"
	usageV2CursorFile       = "canonical-root"
	usageClaimGatePoll      = 250 * time.Millisecond
	usageAccountingLockPoll = 10 * time.Millisecond
	usageV2TaskGapCapture   = "task_capture_failed"
	usageV2TaskGapScan      = "task_claim_scan_failed"
	usageV2TaskGapNoEvent   = "task_event_not_found"
	usageV2TaskGapUpload    = "task_claim_upload_failed"
)

type usageV2Mode struct {
	known           bool
	supported       bool
	handoverAt      time.Time
	legacyFinalized bool
}

type taskUsageProtocol struct {
	reportLegacy bool
	captureV2    bool
}

type usageV2Source struct {
	root         usageRoot
	identity     usageledger.SourceRegistration
	secret       []byte
	terminalOnly bool
	runtimeID    string
	registration usageingest.Registration
	handoverAt   time.Time
	// Refreshed on every registration. Events before this boundary are
	// intentionally outside the server's correction contract.
	oldestCorrectableAt time.Time
}

type usageV2EventCursor struct {
	Revision int64               `json:"revision"`
	Hash     string              `json:"hash"`
	State    usagev2.SourceState `json:"state"`
	EventAt  time.Time           `json:"event_at"`
	ModelRaw string              `json:"model_raw"`
}

type usageV2Cursor struct {
	Events map[string]usageV2EventCursor `json:"events"`
}

type usageV2TaskPin struct {
	taskID    string
	provider  string
	mode      string
	startedAt time.Time
	baselines map[string]usageV2TaskBaseline // source ID -> provider baseline
	hashes    map[string]string
	sessionID string
}

type usageV2TaskBaseline struct {
	Version       int                              `json:"version"`
	Provider      string                           `json:"provider"`
	Offsets       map[string]int64                 `json:"offsets"`
	CodexCounters map[string]usagev2.CodexCounters `json:"codex_counters,omitempty"`
}

type usageV2Pipeline struct {
	daemon      *Daemon
	store       *usageledger.Store
	lock        *usageledger.RootLock
	registryDir string
	sources     []*usageV2Source

	mu       sync.Mutex
	taskPins map[string]*usageV2TaskPin
	purged   bool
	// lastPrunedAt bounds production retention work to once per day while
	// still running immediately after a daemon restart.
	lastPrunedAt time.Time
}

func (d *Daemon) usageV2Loop(ctx context.Context) {
	var pipeline *usageV2Pipeline
	for pipeline == nil {
		versions, err := d.client.UsageIngestVersions(ctx)
		if err == nil && !slices.Contains(versions, "v2") {
			d.setUsageV2Capability(false, nil)
			d.logger.Info("usage-v2: server does not advertise v2; retaining legacy collector")
			return
		}
		if err == nil {
			pipeline, err = d.openUsageV2Pipeline(ctx)
		}
		if err != nil {
			d.logger.Warn("usage-v2: startup paused; will retry", "error", err)
			retryAfter := d.cfg.AmbientUsageInterval
			if retryAfter <= 0 {
				retryAfter = DefaultAmbientUsageInterval
			}
			if sleepErr := sleepWithContext(ctx, retryAfter); sleepErr != nil {
				return
			}
		}
	}
	defer pipeline.Close()
	d.setUsageV2Pipeline(pipeline)
	defer d.setUsageV2Pipeline(nil)

	pipeline.run(ctx)
	interval := d.cfg.AmbientUsageInterval
	if interval <= 0 {
		interval = DefaultAmbientUsageInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pipeline.run(ctx)
		}
	}
}

func (d *Daemon) openUsageV2Pipeline(ctx context.Context) (*usageV2Pipeline, error) {
	roots, err := discoverUsageRoots()
	if err != nil {
		return nil, err
	}
	registryDir, err := usageV2RegistryDir()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(registryDir, 0o700); err != nil {
		return nil, fmt.Errorf("create usage v2 registry: %w", err)
	}
	if err := os.Chmod(registryDir, 0o700); err != nil {
		return nil, fmt.Errorf("secure usage v2 registry: %w", err)
	}
	lock, err := usageledger.AcquireRootLock(registryDir)
	if err != nil {
		return nil, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = lock.Close()
		}
	}()

	secret, err := usageledger.LoadOrCreateInstallationSecret(filepath.Join(registryDir, "installation.secret"))
	if err != nil {
		return nil, err
	}
	store, err := usageledger.Open(ctx, filepath.Join(registryDir, "ledger.sqlite"))
	if err != nil {
		return nil, err
	}
	pipeline := &usageV2Pipeline{
		daemon: d, store: store, lock: lock, registryDir: registryDir,
		taskPins: make(map[string]*usageV2TaskPin),
	}
	for _, root := range roots {
		fingerprint, err := usageledger.PathFingerprint(secret, root.Path)
		if err != nil {
			pipeline.Close()
			return nil, err
		}
		identity, err := store.ResolveOrRegisterSource(ctx, root.Provider, usageV2SourceKind(root), fingerprint)
		if err != nil {
			pipeline.Close()
			return nil, err
		}
		sourceSecret, err := usageledger.DeriveSourceSecret(secret, identity.SourceInstanceID)
		if err != nil {
			pipeline.Close()
			return nil, err
		}
		pipeline.sources = append(pipeline.sources, &usageV2Source{root: root, identity: identity, secret: sourceSecret})
	}
	// Claude's terminal result includes the complete four accounting buckets,
	// so a task can explicitly select terminal_snapshot when no transcript root
	// exists. This source is machine-local and never carries a filesystem path.
	if _, _, _, err := d.usageV2Runtime(usagev2.ProviderClaude); err == nil {
		fingerprint := usageledger.EventKey(secret, "terminal-snapshot-source-v2", usagev2.ProviderClaude)
		identity, err := store.ResolveOrRegisterSource(ctx, usagev2.ProviderClaude, "terminal_snapshot", fingerprint)
		if err != nil {
			pipeline.Close()
			return nil, err
		}
		sourceSecret, err := usageledger.DeriveSourceSecret(secret, identity.SourceInstanceID)
		if err != nil {
			pipeline.Close()
			return nil, err
		}
		pipeline.sources = append(pipeline.sources, &usageV2Source{
			root: usageRoot{Provider: usagev2.ProviderClaude}, identity: identity,
			secret: sourceSecret, terminalOnly: true,
		})
	}
	cleanup = false
	return pipeline, nil
}

func usageV2RegistryDir() (string, error) {
	base, err := cli.ProfileDir("")
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "usage-v2"), nil
}

func (d *Daemon) openUsagePurgeRecoveryPipeline(ctx context.Context) (*usageV2Pipeline, error) {
	registryDir, err := usageV2RegistryDir()
	if err != nil {
		return nil, err
	}
	return d.openUsagePurgeRecoveryPipelineAt(ctx, registryDir)
}

func (d *Daemon) openUsagePurgeRecoveryPipelineAt(ctx context.Context, registryDir string) (*usageV2Pipeline, error) {
	if _, err := os.Lstat(registryDir); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("inspect usage v2 registry for purge recovery: %w", err)
	}
	if _, pending, err := readUsagePurgeMarker(registryDir); err != nil {
		return nil, err
	} else if !pending {
		return nil, nil
	}
	lock, err := usageledger.AcquireRootLock(registryDir)
	if err != nil {
		return nil, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = lock.Close()
		}
	}()
	if _, pending, err := readUsagePurgeMarker(registryDir); err != nil {
		return nil, err
	} else if !pending {
		return nil, errors.New("usage purge marker disappeared while acquiring collector lock")
	}
	if _, err := usageledger.LoadOrCreateInstallationSecret(filepath.Join(registryDir, "installation.secret")); err != nil {
		return nil, err
	}
	store, err := usageledger.Open(ctx, filepath.Join(registryDir, "ledger.sqlite"))
	if err != nil {
		return nil, err
	}
	pipeline := &usageV2Pipeline{
		daemon: d, store: store, lock: lock, registryDir: registryDir,
		taskPins: make(map[string]*usageV2TaskPin), purged: true,
	}
	cleanup = false
	return pipeline, nil
}

func (d *Daemon) installUsagePurgeRecovery(pipeline *usageV2Pipeline) {
	d.claimMu.Lock()
	d.pauseClaims = true
	d.claimMu.Unlock()
	d.usagePurgeRecovery.Store(true)
	d.setUsageV2Pipeline(pipeline)
}

func usageV2SourceKind(root usageRoot) string {
	if root.Provider == usagev2.ProviderCodex {
		return "codex_rollout_jsonl"
	}
	return "claude_projects_jsonl"
}

func (p *usageV2Pipeline) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	var errs []error
	if p.store != nil {
		errs = append(errs, p.store.Close())
		p.store = nil
	}
	if p.lock != nil {
		errs = append(errs, p.lock.Close())
		p.lock = nil
	}
	return errors.Join(errs...)
}

func (p *usageV2Pipeline) run(ctx context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.purged {
		return
	}
	if err := p.registerSources(ctx); err != nil {
		// Registration and handover are provider-scoped. A missing Claude
		// assignment must not pause an already-active Codex source set (or the
		// inverse), so continue with sources whose provider completed the gate.
		p.daemon.logger.Warn("usage-v2: one or more provider source registrations paused", "error", err)
	}
	scanned := make(map[*usageV2Source]usagev2.Reduction)
	for _, source := range p.sources {
		if !p.daemon.usesUsageV2(source.root.Provider, time.Now().UTC()) {
			continue
		}
		if source.terminalOnly {
			scanned[source] = usagev2.Reduction{}
			continue
		}
		reduction, _, err := p.scanSource(ctx, source)
		if err != nil {
			p.daemon.logger.Warn("usage-v2: source scan failed", "provider", source.root.Provider, "source_instance_id", source.identity.SourceInstanceID, "error", err)
			continue
		}
		scanned[source] = reduction
	}
	if err := p.uploadDue(ctx); err != nil {
		p.daemon.logger.Warn("usage-v2: outbox upload failed", "error", err)
	}
	if p.lastPrunedAt.IsZero() || time.Since(p.lastPrunedAt) >= 24*time.Hour {
		if result, err := p.store.PruneAckedRaw(ctx); err != nil {
			p.daemon.logger.Warn("usage-v2: local retention deferred", "error", err)
		} else {
			p.lastPrunedAt = time.Now().UTC()
			if result.Events+result.Claims+result.TaskCaptures > 0 {
				p.daemon.logger.Info("usage-v2: pruned acknowledged local raw", "events", result.Events, "claims", result.Claims, "task_captures", result.TaskCaptures)
			}
		}
	}
	for source, reduction := range scanned {
		if err := p.reportCoverage(ctx, source, reduction); err != nil {
			p.daemon.logger.Warn("usage-v2: coverage report deferred", "provider", source.root.Provider, "source_instance_id", source.identity.SourceInstanceID, "error", err)
		}
	}
}

func (p *usageV2Pipeline) registerSources(ctx context.Context) error {
	byProvider := make(map[string][]*usageV2Source)
	for _, source := range p.sources {
		byProvider[source.root.Provider] = append(byProvider[source.root.Provider], source)
	}
	providers := make([]string, 0, len(byProvider))
	for provider := range byProvider {
		providers = append(providers, provider)
	}
	sort.Strings(providers)
	var registrationErrors []error
	for _, provider := range providers {
		sources := byProvider[provider]
		sort.Slice(sources, func(i, j int) bool {
			return sources[i].identity.SourceInstanceID < sources[j].identity.SourceInstanceID
		})
		runtimeID, workspaceID, candidates, err := p.daemon.usageV2Runtime(provider)
		if err != nil {
			for _, source := range sources {
				_ = p.store.AssignWorkspace(ctx, source.identity.SourceInstanceID, workspaceID, candidates)
			}
			registrationErrors = append(registrationErrors, fmt.Errorf("register %s usage sources: %w", provider, err))
			continue
		}
		ids := make([]string, 0, len(sources))
		assignmentFailed := false
		for _, source := range sources {
			ids = append(ids, source.identity.SourceInstanceID)
			if err := p.store.AssignWorkspace(ctx, source.identity.SourceInstanceID, workspaceID, candidates); err != nil {
				registrationErrors = append(registrationErrors, fmt.Errorf("assign %s usage root: %w", provider, err))
				assignmentFailed = true
			}
		}
		if assignmentFailed {
			continue
		}
		sort.Strings(ids)
		setHash := usageingest.SourceSetHash(ids)
		// Leave one full hour of registration headroom so a request crossing
		// the UTC boundary cannot turn the negotiated handover into the past.
		requested := time.Now().UTC().Truncate(time.Hour).Add(2 * time.Hour)
		rotationRegistrations := make([]usageingest.Registration, 0, len(sources))
		for _, source := range sources {
			rotationRegistrations = append(rotationRegistrations, usageingest.Registration{
				SchemaVersion: usageingest.SchemaVersion, SourceInstanceID: source.identity.SourceInstanceID,
				GenerationID: source.identity.GenerationID, Provider: provider,
				SourceKind: source.identity.SourceKind, SourceInstanceIDs: ids, SourceSetHash: setHash,
				ParserVersion: usageV2ParserVersion, TaxonomyVersion: usageV2TaxonomyVersion,
			})
		}
		var providerHandover *time.Time
		allActive := true
		providerFailed := false
		for index, source := range sources {
			registration := rotationRegistrations[index]
			if source.registration.SourceInstanceID == "" {
				registration.RequestedHandoverAt = &requested
			}
			response, err := p.daemon.client.RegisterUsageV2Source(ctx, runtimeID, registration)
			if err != nil && usageV2ImmutableHandover(err) {
				registration.RequestedHandoverAt = nil
				response, err = p.daemon.client.RegisterUsageV2Source(ctx, runtimeID, registration)
			}
			if err != nil {
				var sourceSetConflict *UsageV2SourceSetConflictError
				if errors.As(err, &sourceSetConflict) {
					rotation, rotateErr := p.daemon.client.RotateUsageV2SourceSet(ctx, runtimeID, usageingest.SourceSetRotationRequest{
						SchemaVersion:         usageingest.SchemaVersion,
						ExpectedSourceSetHash: sourceSetConflict.CurrentSourceSetHash,
						EffectiveFrom:         requested,
						Reason:                "local usage root set changed",
						Registrations:         rotationRegistrations,
					})
					if rotateErr != nil {
						registrationErrors = append(registrationErrors, fmt.Errorf("schedule %s usage source-set rotation: %w", provider, rotateErr))
					} else {
						registrationErrors = append(registrationErrors, fmt.Errorf("%s usage source-set rotation scheduled for %s", provider, rotation.EffectiveFrom.UTC().Format(time.RFC3339)))
					}
					providerFailed = true
					break
				}
				registrationErrors = append(registrationErrors, fmt.Errorf("register %s source %s: %w", provider, source.identity.SourceInstanceID, err))
				providerFailed = true
				break
			}
			source.runtimeID = runtimeID
			source.registration = registration
			source.registration.RequestedHandoverAt = nil
			if response.AccountingGenerationStatus != "active" || response.HandoverAt == nil {
				allActive = false
			}
			if response.HandoverAt != nil {
				if providerHandover != nil && !providerHandover.Equal(*response.HandoverAt) {
					registrationErrors = append(registrationErrors, fmt.Errorf("register %s usage sources: inconsistent handover timestamps", provider))
					providerFailed = true
					break
				}
				value := response.HandoverAt.UTC()
				providerHandover = &value
				source.handoverAt = value
			}
			if response.OldestCorrectableAt.IsZero() {
				registrationErrors = append(registrationErrors, fmt.Errorf("register %s source %s: response omitted oldest_correctable_at", provider, source.identity.SourceInstanceID))
				providerFailed = true
				break
			}
			source.oldestCorrectableAt = response.OldestCorrectableAt.UTC()
		}
		if providerFailed {
			continue
		}
		if allActive {
			if providerHandover == nil {
				registrationErrors = append(registrationErrors, fmt.Errorf("register %s usage sources: active generation omitted handover timestamp", provider))
				continue
			}
			p.daemon.setUsageV2Capability(true, map[string]time.Time{provider: *providerHandover})
			if !p.daemon.cfg.AmbientUsageEnabled {
				p.daemon.markLegacyUsageFinalized(provider, time.Now().UTC())
			}
		}
	}
	return errors.Join(registrationErrors...)
}

func usageV2ImmutableHandover(err error) bool {
	var requestErr *requestError
	return errors.As(err, &requestErr) && requestErr.StatusCode == http.StatusConflict && strings.Contains(requestErr.Body, "handover_at")
}

func (p *usageV2Pipeline) scanSource(ctx context.Context, source *usageV2Source) (usagev2.Reduction, map[string]int64, error) {
	cursor := usageV2Cursor{Events: make(map[string]usageV2EventCursor)}
	rawCursor, err := p.store.Cursor(ctx, source.identity.SourceInstanceID, usageV2CursorFile)
	if err == nil {
		if err := json.Unmarshal(rawCursor, &cursor); err != nil || cursor.Events == nil {
			return usagev2.Reduction{}, nil, errors.New("usage v2 collector cursor is corrupt")
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return usagev2.Reduction{}, nil, err
	}

	reduction, offsets, ordinals, err := reduceUsageV2Root(ctx, source, p.store)
	if err != nil {
		return usagev2.Reduction{}, nil, err
	}
	next := usageV2Cursor{Events: make(map[string]usageV2EventCursor, len(cursor.Events)+len(reduction.Events))}
	for key, prior := range cursor.Events {
		if source.oldestCorrectableAt.IsZero() || !prior.EventAt.Before(source.oldestCorrectableAt) {
			next.Events[key] = prior
		}
	}
	localEvents := make([]usageledger.LocalEvent, 0, len(reduction.Events))
	for _, event := range reduction.Events {
		if !source.oldestCorrectableAt.IsZero() && event.EventAt.Before(source.oldestCorrectableAt) {
			continue
		}
		eventKey := usageledger.EventKey(source.secret, event.KeyParts...)
		prior := cursor.Events[eventKey]
		revision := prior.Revision
		if revision == 0 {
			revision = 1
		}
		wire := usageV2WireEvent(eventKey, revision, event)
		payloadHash, payload, err := marshalUsageV2Event(wire)
		if err != nil {
			return usagev2.Reduction{}, nil, err
		}
		if prior.Revision > 0 && prior.Hash != payloadHash {
			revision = prior.Revision + 1
			wire.SourceRevision = revision
			payloadHash, payload, err = marshalUsageV2Event(wire)
			if err != nil {
				return usagev2.Reduction{}, nil, err
			}
		}
		wire.PayloadHash = payloadHash
		payload, err = json.Marshal(wire)
		if err != nil {
			return usagev2.Reduction{}, nil, err
		}
		localEvents = append(localEvents, usageledger.LocalEvent{EventKey: eventKey, SourceRevision: revision, PayloadHash: payloadHash, SourceState: string(event.State), EventAt: event.EventAt, Payload: payload})
		next.Events[eventKey] = usageV2EventCursor{Revision: revision, Hash: payloadHash, State: event.State, EventAt: event.EventAt, ModelRaw: event.ModelRaw}
	}
	cursorJSON, err := json.Marshal(next)
	if err != nil {
		return usagev2.Reduction{}, nil, err
	}
	_, err = p.store.CommitScan(ctx, usageledger.ScanCommit{SourceInstanceID: source.identity.SourceInstanceID, GenerationID: source.identity.GenerationID, FileID: usageV2CursorFile, Cursor: cursorJSON, Events: localEvents, CodexOrdinals: ordinals})
	return reduction, offsets, err
}

func (p *usageV2Pipeline) reportCoverage(ctx context.Context, source *usageV2Source, reduction usagev2.Reduction) error {
	backlog, err := p.store.DeliveryBacklog(ctx, source.identity.SourceInstanceID, source.identity.GenerationID)
	if err != nil {
		return err
	}
	// Advancing the watermark while canonical rows are still waiting for an
	// acknowledgement can publish a healthy-but-incomplete closed hour. Leave
	// the prior heartbeat untouched so the server naturally reports it stale.
	if backlog.Pending > 0 {
		return nil
	}
	closedThrough := time.Now().UTC().Truncate(time.Hour)
	if source.handoverAt.IsZero() || !source.handoverAt.Before(closedThrough) {
		return nil
	}

	healthState := "healthy"
	reasonCode := ""
	if backlog.DeadLetters > 0 {
		healthState = "partial"
		reasonCode = "delivery_dead_letter"
	}
	if healthState == "healthy" && len(reduction.Gaps) > 0 {
		healthState = "partial"
		reasonCode = string(reduction.Gaps[0].Reason)
	}
	if healthState == "healthy" {
		taskGapReasons, err := p.store.UnresolvedTaskGapReasons(ctx, source.identity.SourceInstanceID, source.identity.GenerationID)
		if err != nil {
			return err
		}
		if len(taskGapReasons) > 0 {
			healthState = "partial"
			reasonCode = taskGapReasons[0]
		}
	}
	if healthState == "healthy" {
		for _, event := range reduction.Events {
			if event.State == usagev2.SourceStateCountable || event.State == usagev2.SourceStateTombstoned {
				continue
			}
			healthState = "partial"
			reasonCode = string(event.Reason)
			if reasonCode == "" {
				reasonCode = "non_countable_event"
			}
			break
		}
	}

	fromHour := source.handoverAt
	if lowerBound := closedThrough.Add(-31 * 24 * time.Hour); fromHour.Before(lowerBound) {
		fromHour = lowerBound
	}
	observedAt := time.Now().UTC()
	_, err = p.daemon.client.ReportUsageV2Coverage(ctx, source.runtimeID, usageingest.CoverageRequest{
		Registration:    source.registration,
		CoverageStartAt: &source.handoverAt,
		ClosedThrough:   &closedThrough,
		HealthState:     healthState,
		ReasonCode:      reasonCode,
		LastObservedAt:  &observedAt,
		FromHour:        fromHour,
		ToHour:          closedThrough,
	})
	return err
}

func usageV2WireEvent(eventKey string, revision int64, event usagev2.Event) usageingest.Event {
	return usageingest.Event{
		EventKey: eventKey, SourceRevision: revision, SourceState: string(event.State), EventAt: event.EventAt,
		ModelRaw: event.ModelRaw, InputUncachedTokens: event.Tokens.InputUncached,
		CacheReadTokens: event.Tokens.CacheRead, CacheWriteTokens: event.Tokens.CacheWrite,
		OutputTokens: event.Tokens.Output, ReasoningTokens: event.Tokens.Reasoning,
		ReasonCode: string(event.Reason),
	}
}

func marshalUsageV2Event(event usageingest.Event) (string, json.RawMessage, error) {
	event.PayloadHash = ""
	payload, err := json.Marshal(event)
	if err != nil {
		return "", nil, err
	}
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:]), payload, nil
}

func reduceUsageV2Root(ctx context.Context, source *usageV2Source, store *usageledger.Store) (usagev2.Reduction, map[string]int64, map[string]int, error) {
	switch source.root.Provider {
	case usagev2.ProviderClaude:
		records, offsets, err := readClaudeUsageV2(ctx, source)
		return usagev2.ReduceClaude(records), offsets, nil, err
	case usagev2.ProviderCodex:
		files, offsets, err := readCodexUsageV2(ctx, source)
		if err != nil {
			return usagev2.Reduction{}, nil, nil, err
		}
		ordinals, err := store.LoadCodexOrdinals(ctx, source.identity.SourceInstanceID, source.identity.GenerationID)
		if err != nil {
			return usagev2.Reduction{}, nil, nil, err
		}
		lineages, lineageGaps := usageV2CodexLineages(files)
		reduction, nextOrdinals := usagev2.ReduceCodexWithOrdinalState(files, lineages, ordinals)
		reduction.Gaps = append(reduction.Gaps, lineageGaps...)
		return reduction, offsets, nextOrdinals, nil
	default:
		return usagev2.Reduction{}, nil, nil, fmt.Errorf("unsupported usage provider %q", source.root.Provider)
	}
}

type usageV2CodexTokenUsage struct {
	InputTokens           int64 `json:"input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	CacheReadInputTokens  int64 `json:"cache_read_input_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
}

func (u *usageV2CodexTokenUsage) counters() usagev2.CodexCounters {
	if u == nil {
		return usagev2.CodexCounters{}
	}
	cacheRead := u.CachedInputTokens
	if cacheRead == 0 {
		cacheRead = u.CacheReadInputTokens
	}
	return usagev2.CodexCounters{
		Input:     u.InputTokens,
		CacheRead: cacheRead,
		Output:    u.OutputTokens,
		Reasoning: u.ReasoningOutputTokens,
	}
}

type usageV2CodexMetadata struct {
	sessionID     string
	parentID      string
	startedAt     time.Time
	explicitChild bool
	threadSpawn   bool
	depth         int
	invalid       bool
	checkpoints   []usageV2CodexCheckpoint
}

type usageV2CodexCheckpoint struct {
	eventAt  time.Time
	counters usagev2.CodexCounters
}

// usageV2CodexLineages consumes only explicit provider metadata. Current
// Codex rollouts persist forked_from_id for forks and
// source.subagent.thread_spawn.parent_thread_id for native subagents. We never
// infer lineage from matching counters, timestamps, paths, or model names.
func usageV2CodexLineages(files []usagev2.CodexFile) (map[string]usagev2.CodexLineage, []usagev2.CoverageGap) {
	metadata := usageV2CodexMetadataFromFiles(files)

	validMemo := make(map[string]bool)
	validDone := make(map[string]bool)
	var validLineage func(string, map[string]struct{}) bool
	validLineage = func(sessionID string, seen map[string]struct{}) bool {
		if validDone[sessionID] {
			return validMemo[sessionID]
		}
		entry := metadata[sessionID]
		if entry == nil || !entry.explicitChild || entry.invalid || entry.parentID == "" {
			validDone[sessionID] = true
			validMemo[sessionID] = false
			return false
		}
		if _, cycle := seen[sessionID]; cycle {
			return false
		}
		seen[sessionID] = struct{}{}
		parent := metadata[entry.parentID]
		if parent == nil {
			validDone[sessionID] = true
			validMemo[sessionID] = false
			return false
		}
		valid := true
		if entry.threadSpawn {
			switch {
			case entry.depth == 1:
				valid = !parent.threadSpawn
				if valid && parent.explicitChild {
					valid = validLineage(entry.parentID, seen)
				}
			case entry.depth > 1:
				valid = parent.threadSpawn && parent.depth == entry.depth-1 && validLineage(entry.parentID, seen)
			default:
				valid = false
			}
		} else if parent.explicitChild {
			valid = validLineage(entry.parentID, seen)
		}
		validDone[sessionID] = true
		validMemo[sessionID] = valid
		return valid
	}

	var lineageRoot func(string) string
	lineageRoot = func(sessionID string) string {
		entry := metadata[sessionID]
		if entry == nil || entry.parentID == "" || !validMemo[sessionID] {
			return sessionID
		}
		parent := metadata[entry.parentID]
		if parent == nil || !parent.explicitChild {
			return entry.parentID
		}
		return lineageRoot(entry.parentID)
	}

	for sessionID, entry := range metadata {
		if entry.explicitChild {
			validLineage(sessionID, make(map[string]struct{}))
		}
	}

	lineages := make(map[string]usagev2.CodexLineage)
	var gaps []usagev2.CoverageGap
	sessionIDs := make([]string, 0, len(metadata))
	for sessionID := range metadata {
		sessionIDs = append(sessionIDs, sessionID)
	}
	sort.Strings(sessionIDs)
	for _, sessionID := range sessionIDs {
		entry := metadata[sessionID]
		if !entry.explicitChild {
			continue
		}
		valid := validMemo[sessionID]
		lineage := usagev2.CodexLineage{
			SessionID:           sessionID,
			LineageRoot:         sessionID,
			LogicalOwnerSession: sessionID,
			Inherited:           true,
			InheritedAfter:      entry.startedAt,
		}
		if valid {
			lineage.LineageRoot = lineageRoot(sessionID)
			parent := metadata[entry.parentID]
			var baselineAt time.Time
			for _, checkpoint := range parent.checkpoints {
				if !entry.startedAt.IsZero() && checkpoint.eventAt.After(entry.startedAt) {
					continue
				}
				if !baselineAt.IsZero() && !checkpoint.eventAt.After(baselineAt) {
					continue
				}
				value := checkpoint.counters
				lineage.Baseline = &value
				baselineAt = checkpoint.eventAt
			}
		} else {
			gaps = append(gaps, usagev2.CoverageGap{
				Provider: usagev2.ProviderCodex, SessionID: sessionID,
				Reason: usagev2.ReasonCodexInvalidLineage,
			})
		}
		lineages[sessionID] = lineage
	}
	return lineages, gaps
}

func usageV2CodexMetadataFromFiles(files []usagev2.CodexFile) map[string]*usageV2CodexMetadata {
	metadata := make(map[string]*usageV2CodexMetadata)
	for _, file := range files {
		var current *usageV2CodexMetadata
		for _, raw := range file.Lines {
			var line struct {
				Type      string `json:"type"`
				Timestamp string `json:"timestamp"`
				Payload   *struct {
					ID             string          `json:"id"`
					ForkedFromID   string          `json:"forked_from_id"`
					ParentThreadID string          `json:"parent_thread_id"`
					Source         json.RawMessage `json:"source"`
					Type           string          `json:"type"`
					Info           *struct {
						TotalTokenUsage *usageV2CodexTokenUsage `json:"total_token_usage"`
						LastTokenUsage  *usageV2CodexTokenUsage `json:"last_token_usage"`
					} `json:"info"`
				} `json:"payload"`
			}
			if json.Unmarshal(raw, &line) != nil || line.Payload == nil {
				continue
			}
			switch {
			case line.Type == "session_meta" && strings.TrimSpace(line.Payload.ID) != "":
				sessionID := strings.TrimSpace(line.Payload.ID)
				current = metadata[sessionID]
				if current == nil {
					current = &usageV2CodexMetadata{sessionID: sessionID}
					metadata[sessionID] = current
				}
				forkedFromID := strings.TrimSpace(line.Payload.ForkedFromID)
				topParentID := strings.TrimSpace(line.Payload.ParentThreadID)
				threadParentID, depth, isSubagent, isThreadSpawn := usageV2CodexThreadSpawn(line.Payload.Source)
				parentID := ""
				invalid := false
				switch {
				case isThreadSpawn:
					parentID = threadParentID
					invalid = parentID == "" || depth < 1 ||
						(topParentID != "" && topParentID != parentID) ||
						(forkedFromID != "" && forkedFromID != parentID)
				case isSubagent:
					// Review/compact/unknown subagent variants do not expose a
					// parent chain in the rollout. Treat them as inherited but
					// unresolved so their first cumulative total cannot count.
					invalid = true
				case forkedFromID != "":
					parentID = forkedFromID
					invalid = topParentID != "" && topParentID != parentID
				case topParentID != "":
					// A legacy top-level field alone is not the structured
					// provider-authored ThreadSpawn contract.
					invalid = true
				}
				explicitChild := isSubagent || forkedFromID != "" || topParentID != ""
				if current.explicitChild && (current.parentID != parentID || current.depth != depth || current.threadSpawn != isThreadSpawn) {
					current.invalid = true
				}
				current.parentID = parentID
				current.explicitChild = explicitChild
				current.threadSpawn = isThreadSpawn
				current.depth = depth
				current.invalid = current.invalid || invalid
				if startedAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(line.Timestamp)); err == nil {
					current.startedAt = startedAt.UTC()
				}
			case current != nil && line.Payload.Type == "token_count" && line.Payload.Info != nil:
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
				current.checkpoints = append(current.checkpoints, usageV2CodexCheckpoint{eventAt: eventAt.UTC(), counters: usage.counters()})
			}
		}
	}

	return metadata
}

func usageV2CodexThreadSpawn(raw json.RawMessage) (parentID string, depth int, isSubagent bool, isThreadSpawn bool) {
	if len(raw) == 0 {
		return "", 0, false, false
	}
	var source map[string]json.RawMessage
	if json.Unmarshal(raw, &source) != nil {
		return "", 0, false, false
	}
	subagent, ok := source["subagent"]
	if !ok {
		return "", 0, false, false
	}
	isSubagent = true
	var variants map[string]json.RawMessage
	if json.Unmarshal(subagent, &variants) != nil {
		return "", 0, true, false
	}
	threadSpawn, ok := variants["thread_spawn"]
	if !ok {
		return "", 0, true, false
	}
	var value struct {
		ParentThreadID string `json:"parent_thread_id"`
		Depth          int    `json:"depth"`
	}
	if json.Unmarshal(threadSpawn, &value) != nil {
		return "", 0, true, true
	}
	return strings.TrimSpace(value.ParentThreadID), value.Depth, true, true
}

func readClaudeUsageV2(ctx context.Context, source *usageV2Source) ([]usagev2.ClaudeRecord, map[string]int64, error) {
	var records []usagev2.ClaudeRecord
	offsets := make(map[string]int64)
	err := walkUsageV2JSONL(ctx, source, func(path, fileKey string, active bool, file *os.File) error {
		reader := bufio.NewReader(file)
		var offset int64
		for {
			raw, err := reader.ReadBytes('\n')
			if len(raw) > 0 && err == nil {
				records = append(records, usagev2.ClaudeRecord{Raw: slices.Clone(raw[:len(raw)-1]), Occurrence: usagev2.Occurrence{FileKey: fileKey, Offset: offset, Active: active}})
				offset += int64(len(raw))
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				return err
			}
		}
		offsets[fileKey] = offset
		return nil
	})
	return records, offsets, err
}

func readCodexUsageV2(ctx context.Context, source *usageV2Source) ([]usagev2.CodexFile, map[string]int64, error) {
	var files []usagev2.CodexFile
	offsets := make(map[string]int64)
	err := walkUsageV2JSONL(ctx, source, func(path, fileKey string, active bool, file *os.File) error {
		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 64*1024), 4<<20)
		var lines [][]byte
		for scanner.Scan() {
			lines = append(lines, slices.Clone(scanner.Bytes()))
		}
		if err := scanner.Err(); err != nil {
			return err
		}
		offsets[fileKey] = int64(len(lines))
		files = append(files, usagev2.CodexFile{FileKey: fileKey, Active: active, Lines: lines})
		return nil
	})
	return files, offsets, err
}

func walkUsageV2JSONL(ctx context.Context, source *usageV2Source, visit func(string, string, bool, *os.File) error) error {
	for index, dir := range source.root.TranscriptDirs {
		active := source.root.Provider != usagev2.ProviderCodex || index == 0
		err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if entry.IsDir() {
				if entry.Name() == ".git" {
					return filepath.SkipDir
				}
				return nil
			}
			if entry.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(entry.Name(), ".jsonl") {
				return nil
			}
			info, err := entry.Info()
			if err != nil || !info.Mode().IsRegular() {
				return err
			}
			relative, err := filepath.Rel(source.root.Path, path)
			if err != nil {
				return err
			}
			fileKey := usageledger.EventKey(source.secret, "usage-file-v2", filepath.ToSlash(relative))
			file, err := os.Open(path)
			if err != nil {
				return err
			}
			visitErr := visit(path, fileKey, active, file)
			closeErr := file.Close()
			return errors.Join(visitErr, closeErr)
		})
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (p *usageV2Pipeline) uploadDue(ctx context.Context) error {
	for {
		items, err := p.store.ListDueOutbox(ctx, 500)
		if err != nil || len(items) == 0 {
			return err
		}
		source := p.sourceForOutbox(items[0])
		if source == nil || source.runtimeID == "" {
			return errors.New("usage v2 outbox source is not registered in the active daemon")
		}
		selected := make([]usageledger.OutboxItem, 0, len(items))
		rows := make([]usageingest.Row, 0, len(items))
		discardedOutsideWindow := false
		for _, item := range items {
			if item.SourceInstanceID != source.identity.SourceInstanceID || item.GenerationID != source.identity.GenerationID {
				continue
			}
			row, err := usageV2OutboxRow(item)
			if err != nil {
				_ = p.store.RetryOutbox(ctx, item.ID, err, time.Now().UTC().Add(24*time.Hour))
				continue
			}
			discarded, err := p.discardOutsideCorrectionWindow(ctx, source, item, row)
			if err != nil {
				return err
			}
			if discarded {
				discardedOutsideWindow = true
				continue
			}
			candidate := append(rows, row)
			request := usageingest.Request{Registration: source.registration, Rows: candidate}
			encoded, err := json.Marshal(request)
			if err != nil {
				return err
			}
			if len(encoded) > usageV2MaxRequestBytes {
				if len(rows) == 0 {
					_ = p.store.RetryOutbox(ctx, item.ID, errors.New("usage v2 row exceeds request limit"), time.Now().UTC().Add(24*time.Hour))
				}
				break
			}
			rows = candidate
			selected = append(selected, item)
		}
		if len(rows) == 0 {
			if discardedOutsideWindow {
				continue
			}
			return nil
		}
		response, err := p.daemon.client.UploadUsageV2(ctx, source.runtimeID, usageingest.Request{Registration: source.registration, Rows: rows})
		if err != nil {
			if usageV2OutsideWindowGone(err) {
				refreshErr := p.refreshCorrectionWindow(ctx, source)
				if refreshErr == nil {
					discarded := false
					for index, item := range selected {
						terminal, terminalErr := p.discardOutsideCorrectionWindow(ctx, source, item, rows[index])
						if terminalErr != nil {
							return errors.Join(err, terminalErr)
						}
						discarded = discarded || terminal
					}
					if discarded {
						// The server rejected the whole transaction, so every
						// correctable sibling remains due and can be retried now
						// after the old task/event rows have been peeled away.
						continue
					}
				}
				retryErr := p.retryOldestCorrectionCandidate(ctx, selected, rows, err)
				return errors.Join(err, refreshErr, retryErr)
			}
			p.handleUploadError(ctx, selected, err)
			return err
		}
		outcomes := make(map[string]usageingest.Outcome, len(response.Outcomes))
		for _, outcome := range response.Outcomes {
			outcomes[outcome.ClientRowID] = outcome
		}
		for _, item := range selected {
			outcome, ok := outcomes[strconv.FormatInt(item.ID, 10)]
			if !ok {
				_ = p.store.RetryOutbox(ctx, item.ID, errors.New("usage v2 response omitted row outcome"), usageV2NextAttempt(item, nil))
				continue
			}
			receipt, _ := json.Marshal(outcome)
			switch outcome.Status {
			case "accepted":
				err = p.store.CompleteOutbox(ctx, item.ID, usageledger.OutcomeAccepted, nil)
			case "duplicate":
				err = p.store.CompleteOutbox(ctx, item.ID, usageledger.OutcomeDuplicate, nil)
			case "stale", "terminal":
				err = p.store.CompleteOutbox(ctx, item.ID, usageledger.OutcomeStale, nil)
			case "claim_conflict":
				err = p.store.CompleteOutbox(ctx, item.ID, usageledger.OutcomeClaimConflict, receipt)
			case "revision_conflict":
				if item.Kind == "event" && outcome.ResolutionSeq != nil && len(outcome.ConflictHashes) > 0 {
					err = p.queueRevisionConflictRepair(ctx, source, item, outcome, receipt)
				} else {
					err = p.store.CompleteOutbox(ctx, item.ID, usageledger.OutcomeRevisionConflict, receipt)
				}
			default:
				err = p.store.RetryOutbox(ctx, item.ID, fmt.Errorf("unknown usage v2 outcome %q", outcome.Status), usageV2NextAttempt(item, nil))
			}
			if err != nil {
				return err
			}
		}
	}
}

func (p *usageV2Pipeline) discardOutsideCorrectionWindow(
	ctx context.Context,
	source *usageV2Source,
	item usageledger.OutboxItem,
	row usageingest.Row,
) (bool, error) {
	if source.oldestCorrectableAt.IsZero() {
		return false, nil
	}
	if row.Event != nil {
		if !row.Event.EventAt.Before(source.oldestCorrectableAt) {
			return false, nil
		}
		receipt, _ := json.Marshal(map[string]any{
			"reason":                "outside_correction_window",
			"oldest_correctable_at": source.oldestCorrectableAt,
			"event_at":              row.Event.EventAt,
		})
		if err := p.store.DiscardOutbox(ctx, item.ID, "outside_correction_window", receipt); err != nil {
			return false, err
		}
		return true, nil
	}
	if row.TaskCapture != nil || row.Claim != nil {
		return p.store.DiscardTaskOutboxBefore(ctx, item.ID, source.oldestCorrectableAt)
	}
	return false, nil
}

func usageV2OutsideWindowGone(err error) bool {
	var requestErr *requestError
	if !errors.As(err, &requestErr) || requestErr.StatusCode != http.StatusGone {
		return false
	}
	body := strings.ToLower(requestErr.Body)
	return !(strings.Contains(body, "generation") && strings.Contains(body, "revoked"))
}

func (p *usageV2Pipeline) refreshCorrectionWindow(ctx context.Context, source *usageV2Source) error {
	response, err := p.daemon.client.RegisterUsageV2Source(ctx, source.runtimeID, source.registration)
	if err != nil {
		return fmt.Errorf("refresh usage v2 correction window: %w", err)
	}
	if response.SourceInstanceID != source.identity.SourceInstanceID || response.GenerationID != source.identity.GenerationID {
		return errors.New("refresh usage v2 correction window returned a different source identity")
	}
	if response.OldestCorrectableAt.IsZero() {
		return errors.New("refresh usage v2 correction window omitted oldest_correctable_at")
	}
	source.oldestCorrectableAt = response.OldestCorrectableAt.UTC()
	if response.HandoverAt != nil {
		source.handoverAt = response.HandoverAt.UTC()
	}
	return nil
}

// retryOldestCorrectionCandidate isolates the oldest task/event identity after
// a batch-level 410 that registration refresh could not classify. Only that
// identity consumes the bounded attempts/age budget; later siblings are
// deferred until the likely stale row is terminal, then are retried normally.
// This prevents one old claim from dead-lettering an otherwise valid batch
// without restoring the immortal DeferOutbox loop.
func (p *usageV2Pipeline) retryOldestCorrectionCandidate(
	ctx context.Context,
	items []usageledger.OutboxItem,
	rows []usageingest.Row,
	cause error,
) error {
	if len(items) != len(rows) || len(items) == 0 {
		return errors.New("outside-window retry requires aligned non-empty rows")
	}
	timestamps := make([]time.Time, len(items))
	keys := make([]string, len(items))
	oldestIndex := 0
	for index, item := range items {
		at, key, err := p.outboxCorrectionCandidate(ctx, item, rows[index])
		if err != nil {
			return err
		}
		timestamps[index] = at
		keys[index] = key
		if index == 0 || at.Before(timestamps[oldestIndex]) {
			oldestIndex = index
		}
	}
	oldestKey := keys[oldestIndex]
	now := time.Now().UTC()
	var updateErrors []error
	for index, item := range items {
		if keys[index] == oldestKey {
			updateErrors = append(updateErrors, p.store.RetryOutbox(ctx, item.ID, cause, usageV2NextAttempt(item, nil)))
			continue
		}
		updateErrors = append(updateErrors, p.store.DeferOutbox(ctx, item.ID, cause, now.Add(time.Minute)))
	}
	return errors.Join(updateErrors...)
}

func (p *usageV2Pipeline) outboxCorrectionCandidate(
	ctx context.Context,
	item usageledger.OutboxItem,
	row usageingest.Row,
) (time.Time, string, error) {
	if row.Event != nil {
		if row.Event.EventAt.IsZero() {
			return time.Time{}, "", errors.New("usage event correction timestamp is missing")
		}
		return row.Event.EventAt.UTC(), "event:" + item.EventKey, nil
	}
	startedAt, taskScoped, err := p.store.TaskOutboxStartedAt(ctx, item.ID)
	if err != nil {
		return time.Time{}, "", err
	}
	if !taskScoped {
		return time.Time{}, "", fmt.Errorf("outbox kind %q has no correction timestamp", item.Kind)
	}
	var taskID string
	if row.TaskCapture != nil {
		taskID = row.TaskCapture.TaskID
	} else if row.Claim != nil {
		taskID = row.Claim.TaskID
	}
	if taskID == "" {
		return time.Time{}, "", errors.New("task-scoped outbox row omitted task_id")
	}
	return startedAt, "task:" + taskID, nil
}

func (p *usageV2Pipeline) queueRevisionConflictRepair(
	ctx context.Context,
	source *usageV2Source,
	item usageledger.OutboxItem,
	outcome usageingest.Outcome,
	receipt json.RawMessage,
) error {
	rawCursor, err := p.store.Cursor(ctx, source.identity.SourceInstanceID, usageV2CursorFile)
	if err != nil {
		return fmt.Errorf("load usage v2 conflict repair cursor: %w", err)
	}
	var cursor usageV2Cursor
	if err := json.Unmarshal(rawCursor, &cursor); err != nil || cursor.Events == nil {
		return errors.New("usage v2 conflict repair cursor is corrupt")
	}
	prior, ok := cursor.Events[item.EventKey]
	if !ok || prior.Revision != item.SourceRevision {
		return errors.New("usage v2 conflict repair cursor does not match outbox revision")
	}
	var event usageingest.Event
	if err := json.Unmarshal(item.Payload, &event); err != nil {
		return fmt.Errorf("decode usage v2 conflict repair event: %w", err)
	}
	event.SourceRevision = item.SourceRevision + 1
	event.ResolvesConflictHashes = append([]string(nil), outcome.ConflictHashes...)
	sort.Strings(event.ResolvesConflictHashes)
	resolutionSeq := *outcome.ResolutionSeq
	event.ExpectedResolutionSeq = &resolutionSeq
	payloadHash, _, err := marshalUsageV2Event(event)
	if err != nil {
		return err
	}
	event.PayloadHash = payloadHash
	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}
	cursor.Events[item.EventKey] = usageV2EventCursor{
		Revision: event.SourceRevision, Hash: payloadHash, State: usagev2.SourceState(event.SourceState),
		EventAt: event.EventAt, ModelRaw: event.ModelRaw,
	}
	nextCursor, err := json.Marshal(cursor)
	if err != nil {
		return err
	}
	return p.store.CommitConflictRepair(ctx, usageledger.ConflictRepairCommit{
		ScanCommit: usageledger.ScanCommit{
			SourceInstanceID: source.identity.SourceInstanceID, GenerationID: source.identity.GenerationID,
			FileID: usageV2CursorFile, Cursor: nextCursor,
			Events: []usageledger.LocalEvent{{
				EventKey: item.EventKey, SourceRevision: event.SourceRevision, PayloadHash: payloadHash,
				SourceState: event.SourceState, EventAt: event.EventAt, Payload: payload,
			}},
		},
		OriginalOutboxID: item.ID,
		Receipt:          receipt,
	})
}

func (p *usageV2Pipeline) sourceForOutbox(item usageledger.OutboxItem) *usageV2Source {
	for _, source := range p.sources {
		if source.identity.SourceInstanceID == item.SourceInstanceID && source.identity.GenerationID == item.GenerationID {
			return source
		}
	}
	return nil
}

func usageV2OutboxRow(item usageledger.OutboxItem) (usageingest.Row, error) {
	row := usageingest.Row{ClientRowID: strconv.FormatInt(item.ID, 10), Kind: item.Kind}
	switch item.Kind {
	case "event":
		row.Event = &usageingest.Event{}
		return row, json.Unmarshal(item.Payload, row.Event)
	case "claim":
		row.Claim = &usageingest.Claim{}
		return row, json.Unmarshal(item.Payload, row.Claim)
	case "task_capture":
		row.TaskCapture = &usageingest.TaskCapture{}
		return row, json.Unmarshal(item.Payload, row.TaskCapture)
	default:
		return row, fmt.Errorf("unknown usage v2 outbox kind %q", item.Kind)
	}
}

func (p *usageV2Pipeline) handleUploadError(ctx context.Context, items []usageledger.OutboxItem, err error) {
	var requestErr *requestError
	if errors.As(err, &requestErr) && requestErr.StatusCode == http.StatusGone {
		if strings.Contains(strings.ToLower(requestErr.Body), "generation") && strings.Contains(strings.ToLower(requestErr.Body), "revoked") {
			if len(items) > 0 {
				_ = p.store.RevokeGeneration(ctx, items[0].GenerationID)
			}
			return
		}
		// A caller refreshes registration before reaching this fallback. If the
		// refreshed boundary still cannot explain the 410, consume the normal
		// bounded retry budget instead of creating an immortal deferred backlog.
		for _, item := range items {
			_ = p.store.RetryOutbox(ctx, item.ID, err, usageV2NextAttempt(item, requestErr))
		}
		return
	}
	if requestErr != nil && (requestErr.StatusCode == http.StatusUnauthorized || requestErr.StatusCode == http.StatusForbidden) {
		pause := 5 * time.Minute
		if requestErr.RetryAfter > 0 {
			pause = requestErr.RetryAfter
		}
		for _, item := range items {
			_ = p.store.DeferOutbox(ctx, item.ID, err, time.Now().UTC().Add(pause))
		}
		return
	}
	if requestErr != nil && requestErr.StatusCode >= 400 && requestErr.StatusCode < 500 &&
		requestErr.StatusCode != http.StatusRequestTimeout && requestErr.StatusCode != http.StatusTooManyRequests {
		receipt, _ := json.Marshal(map[string]any{
			"status": requestErr.StatusCode,
			"reason": "server_incompatible",
			"body":   requestErr.Body,
		})
		for _, item := range items {
			_ = p.store.CompleteOutbox(ctx, item.ID, usageledger.OutcomeServerIncompatible, receipt)
		}
		return
	}
	for _, item := range items {
		_ = p.store.RetryOutbox(ctx, item.ID, err, usageV2NextAttempt(item, requestErr))
	}
}

func usageV2NextAttempt(item usageledger.OutboxItem, requestErr *requestError) time.Time {
	if requestErr != nil && requestErr.RetryAfter > 0 {
		return time.Now().UTC().Add(requestErr.RetryAfter)
	}
	delay := time.Second * time.Duration(1<<min(item.Attempts, 8))
	if requestErr != nil && (requestErr.StatusCode == http.StatusUnauthorized || requestErr.StatusCode == http.StatusForbidden) {
		delay = time.Hour
	}
	return time.Now().UTC().Add(delay)
}

func (d *Daemon) usageV2Runtime(provider string) (runtimeID, workspaceID string, candidates []string, err error) {
	config, configErr := cli.LoadCLIConfigForProfile(d.cfg.Profile)
	if configErr != nil {
		return "", "", nil, configErr
	}
	explicit := strings.TrimSpace(config.WorkspaceID)
	d.mu.Lock()
	defer d.mu.Unlock()
	workspaceSet := make(map[string]struct{})
	var runtimeCandidates []struct{ runtimeID, workspaceID string }
	for wsID, workspace := range d.workspaces {
		for _, id := range workspace.runtimeIDs {
			if runtime, ok := d.runtimeIndex[id]; ok && runtime.Provider == provider {
				runtimeCandidates = append(runtimeCandidates, struct{ runtimeID, workspaceID string }{id, wsID})
				workspaceSet[wsID] = struct{}{}
			}
		}
	}
	for candidate := range workspaceSet {
		candidates = append(candidates, candidate)
	}
	sort.Strings(candidates)
	if explicit == "" && len(candidates) == 1 {
		explicit = candidates[0]
	}
	if explicit == "" {
		return "", "", candidates, usageledger.ErrNeedsAssignment
	}
	for _, candidate := range candidates {
		if candidate == explicit {
			workspaceID = explicit
			break
		}
	}
	if workspaceID == "" {
		return "", explicit, candidates, usageledger.ErrNeedsAssignment
	}
	for _, candidate := range runtimeCandidates {
		if candidate.workspaceID != workspaceID {
			continue
		}
		if runtimeID != "" {
			return "", workspaceID, candidates, errors.New("multiple provider runtimes exist in the selected workspace")
		}
		runtimeID = candidate.runtimeID
	}
	if runtimeID == "" {
		return "", workspaceID, candidates, usageledger.ErrNeedsAssignment
	}
	return runtimeID, workspaceID, candidates, nil
}

func (d *Daemon) setUsageV2Capability(supported bool, handovers map[string]time.Time) {
	d.usageV2Mu.Lock()
	defer d.usageV2Mu.Unlock()
	if !supported {
		for _, provider := range []string{usagev2.ProviderClaude, usagev2.ProviderCodex} {
			d.usageV2Modes[provider] = usageV2Mode{known: true}
		}
		return
	}
	for provider, handover := range handovers {
		handover = handover.UTC()
		existing := d.usageV2Modes[provider]
		finalized := existing.supported && existing.handoverAt.Equal(handover) && existing.legacyFinalized
		d.usageV2Modes[provider] = usageV2Mode{known: true, supported: true, handoverAt: handover, legacyFinalized: finalized}
	}
}

func (d *Daemon) pauseUsageCollectionForCapabilityCheck() {
	d.usageV2Mu.Lock()
	defer d.usageV2Mu.Unlock()
	for _, provider := range []string{usagev2.ProviderClaude, usagev2.ProviderCodex} {
		d.usageV2Modes[provider] = usageV2Mode{}
	}
}

func (d *Daemon) usesUsageV2(provider string, now time.Time) bool {
	d.usageV2Mu.RLock()
	mode := d.usageV2Modes[provider]
	d.usageV2Mu.RUnlock()
	return mode.known && mode.supported && mode.legacyFinalized && !mode.handoverAt.IsZero() && !now.Before(mode.handoverAt)
}

func (d *Daemon) shouldCollectLegacyUsage(provider string) bool {
	d.usageV2Mu.RLock()
	mode := d.usageV2Modes[provider]
	d.usageV2Mu.RUnlock()
	if !mode.known {
		return false
	}
	return !mode.supported || time.Now().UTC().Before(mode.handoverAt) || !mode.legacyFinalized
}

func (d *Daemon) markLegacyUsageFinalized(provider string, now time.Time) {
	d.usageV2Mu.Lock()
	defer d.usageV2Mu.Unlock()
	mode := d.usageV2Modes[provider]
	if mode.supported && !mode.handoverAt.IsZero() && !now.Before(mode.handoverAt) {
		mode.legacyFinalized = true
		d.usageV2Modes[provider] = mode
	}
}

func (d *Daemon) setUsageV2Pipeline(pipeline *usageV2Pipeline) {
	d.usageV2Mu.Lock()
	d.usageV2 = pipeline
	d.usageV2Mu.Unlock()
}

// pinTaskUsageProtocol performs an immediate serialized boundary decision.
// Long startup/U waits belong exclusively to the pre-claim gate.
func (d *Daemon) pinTaskUsageProtocol(ctx context.Context, provider string) (taskUsageProtocol, error) {
	if err := d.lockUsageAccounting(ctx); err != nil {
		return taskUsageProtocol{}, err
	}
	defer d.usageAccountingMu.Unlock()
	protocol, waitUntil, err := d.pinTaskUsageProtocolLocked(ctx, provider, true)
	if err == nil && !waitUntil.IsZero() {
		err = errors.New("usage accounting claim gate is not ready")
	}
	return protocol, err
}

// prepareTaskUsage is the post-claim race defense. The runtime poller already
// passed the provider-scoped claim gate, so this method never waits for U: it
// atomically revalidates the mode and records the v2 baseline before launch.
func (d *Daemon) prepareTaskUsage(ctx context.Context, task Task, provider string) (taskUsageProtocol, error) {
	if err := d.lockUsageAccounting(ctx); err != nil {
		return taskUsageProtocol{}, err
	}
	defer d.usageAccountingMu.Unlock()
	protocol, waitUntil, err := d.pinTaskUsageProtocolLocked(ctx, provider, false)
	if err != nil {
		return taskUsageProtocol{}, err
	}
	if !waitUntil.IsZero() {
		return taskUsageProtocol{}, errors.New("usage accounting claim gate is not ready")
	}
	if protocol.captureV2 {
		if err := d.recordUsageV2TaskCapture(ctx, task, provider); err != nil {
			return taskUsageProtocol{}, err
		}
	}
	return protocol, nil
}

// waitForUsageAccountingClaimGate keeps tasks server-side queued until their
// provider has an unambiguous accounting protocol. It runs before execution
// slot acquisition and ClaimTask, so startup negotiation and a future U never
// consume a slot or create dispatched/running timeout exposure.
func (d *Daemon) waitForUsageAccountingClaimGate(ctx context.Context, provider string) error {
	lastDiagnostic := ""
	for {
		ready, waitUntil, reason, gateErr := d.usageAccountingClaimGateStep(ctx, provider)
		if ready {
			return nil
		}
		diagnostic := reason
		if gateErr != nil {
			diagnostic += ": " + gateErr.Error()
		}
		if diagnostic != lastDiagnostic && d.logger != nil {
			if gateErr != nil {
				d.logger.Warn("usage accounting claim gate paused", "provider", provider, "reason", reason, "error", gateErr)
			} else {
				d.logger.Debug("usage accounting claim gate waiting", "provider", provider, "reason", reason, "wait_until", waitUntil)
			}
			lastDiagnostic = diagnostic
		}
		delay := usageClaimGatePoll
		if !waitUntil.IsZero() {
			until := time.Until(waitUntil)
			if until <= 0 {
				continue
			}
			if until < delay {
				delay = until
			}
		}
		if err := sleepWithContext(ctx, delay); err != nil {
			return err
		}
	}
}

func (d *Daemon) usageAccountingClaimGateStep(ctx context.Context, provider string) (ready bool, waitUntil time.Time, reason string, err error) {
	now := time.Now().UTC()
	d.usageV2Mu.RLock()
	mode := d.usageV2Modes[provider]
	pipeline := d.usageV2
	capabilityLoopConfigured := d.usageV2Modes != nil
	d.usageV2Mu.RUnlock()
	if !capabilityLoopConfigured || (mode.known && !mode.supported) {
		return true, time.Time{}, "legacy_ready", nil
	}
	if !mode.known {
		return false, time.Time{}, "capability_unresolved", nil
	}
	if pipeline == nil {
		return false, time.Time{}, "pipeline_unavailable", nil
	}
	if mode.handoverAt.IsZero() {
		return false, time.Time{}, "handover_unavailable", nil
	}
	if now.Before(mode.handoverAt) {
		return false, mode.handoverAt, "future_handover", nil
	}

	// Only the exact/elapsed U transition enters the global accounting
	// critical section. Future-U and unsupported providers never contend here.
	if lockErr := d.lockUsageAccounting(ctx); lockErr != nil {
		return false, time.Time{}, "boundary_lock_cancelled", lockErr
	}
	defer d.usageAccountingMu.Unlock()
	protocol, changedWaitUntil, pinErr := d.pinTaskUsageProtocolLocked(ctx, provider, true)
	if pinErr != nil {
		return false, time.Time{}, "boundary_finalize_failed", pinErr
	}
	if !changedWaitUntil.IsZero() {
		return false, changedWaitUntil, "future_handover", nil
	}
	return protocol.reportLegacy || protocol.captureV2, time.Time{}, "ready", nil
}

// lockUsageAccounting acquires the zero-value accounting mutex without making
// daemon shutdown wait behind another provider's final legacy flush. TryLock
// keeps the existing mutex usable by Daemon literals while the bounded sleep
// makes lock contention context-aware without spinning.
func (d *Daemon) lockUsageAccounting(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.usageAccountingMu.TryLock() {
			return nil
		}
		if err := sleepWithContext(ctx, usageAccountingLockPoll); err != nil {
			return err
		}
	}
}

// pinTaskUsageProtocolLocked performs one boundary decision while
// usageAccountingMu is held. A non-zero waitUntil means the pre-claim gate
// must keep the task queued and retry after releasing the mutex. Only the
// pre-claim gate passes finalizeLegacy=true; post-claim preparation is I/O-free
// apart from its required local v2 baseline capture.
func (d *Daemon) pinTaskUsageProtocolLocked(ctx context.Context, provider string, finalizeLegacy bool) (protocol taskUsageProtocol, waitUntil time.Time, err error) {
	now := time.Now().UTC()
	d.usageV2Mu.RLock()
	mode := d.usageV2Modes[provider]
	pipeline := d.usageV2
	capabilityLoopConfigured := d.usageV2Modes != nil
	d.usageV2Mu.RUnlock()
	// A handful of isolated embedders/tests construct Daemon literals and do
	// not run the capability loop. Preserve their historical v1-only contract;
	// production New always allocates the map and Run explicitly sets unknown.
	if !capabilityLoopConfigured {
		return taskUsageProtocol{reportLegacy: true}, time.Time{}, nil
	}
	if !mode.known {
		return taskUsageProtocol{}, time.Time{}, errors.New("usage accounting capability is not resolved")
	}
	if !mode.supported {
		return taskUsageProtocol{reportLegacy: true}, time.Time{}, nil
	}
	if pipeline == nil {
		return taskUsageProtocol{}, time.Time{}, errors.New("usage v2 ledger is not available")
	}
	if mode.handoverAt.IsZero() {
		return taskUsageProtocol{}, time.Time{}, errors.New("usage v2 handover is not available")
	}
	if now.Before(mode.handoverAt) {
		return taskUsageProtocol{}, mode.handoverAt, nil
	}
	if !mode.legacyFinalized {
		if !finalizeLegacy {
			return taskUsageProtocol{}, time.Time{}, errors.New("usage accounting claim gate has not finalized legacy usage")
		}
		if d.cfg.AmbientUsageEnabled {
			d.runAmbientUsageLocked(ctx, provider)
		} else {
			d.markLegacyUsageFinalized(provider, now)
		}
	}
	d.usageV2Mu.RLock()
	mode = d.usageV2Modes[provider]
	pipeline = d.usageV2
	d.usageV2Mu.RUnlock()
	if pipeline == nil || !mode.legacyFinalized {
		return taskUsageProtocol{}, time.Time{}, errors.New("final legacy usage flush has not completed")
	}
	return taskUsageProtocol{captureV2: true}, time.Time{}, nil
}

func (d *Daemon) recordUsageV2TaskCapture(ctx context.Context, task Task, provider string) error {
	d.usageV2Mu.RLock()
	pipeline := d.usageV2
	d.usageV2Mu.RUnlock()
	if pipeline == nil {
		return errors.New("usage v2 ledger is not available")
	}
	if err := pipeline.recordTaskCapture(ctx, task, provider); err != nil {
		d.logger.Warn("usage-v2: task capture failed closed", "task", shortID(task.ID), "provider", provider, "error", err)
		return err
	}
	return nil
}

func (p *usageV2Pipeline) recordTaskCapture(ctx context.Context, task Task, provider string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	var matches []*usageV2Source
	var terminal *usageV2Source
	for _, source := range p.sources {
		if source.root.Provider == provider && source.runtimeID == task.RuntimeID {
			if source.terminalOnly {
				terminal = source
			} else {
				matches = append(matches, source)
			}
		}
	}
	mode := "transcript"
	if len(matches) == 0 && terminal != nil {
		matches = []*usageV2Source{terminal}
		mode = "terminal_snapshot"
	}
	if len(matches) == 0 {
		return fmt.Errorf("task capture requires at least one assigned %s transcript root", provider)
	}
	startedAt := time.Now().UTC()
	baselines := make(map[string]usageV2TaskBaseline, len(matches))
	if mode == "transcript" {
		readableFiles := 0
		for _, source := range matches {
			baseline, err := usageV2BaselineSnapshot(ctx, source)
			if err != nil {
				p.recordTaskGapForSources(ctx, task, provider, matches, usageV2TaskGapCapture, err.Error())
				return err
			}
			baselines[source.identity.SourceInstanceID] = baseline
			readableFiles += len(baseline.Offsets)
		}
		// An existing but empty Claude config directory is not transcript
		// evidence. Select the mutually-exclusive terminal source before the
		// task starts; a transcript that appears later cannot be double-counted.
		if provider == usagev2.ProviderClaude && readableFiles == 0 && terminal != nil {
			matches = []*usageV2Source{terminal}
			mode = "terminal_snapshot"
			baselines = map[string]usageV2TaskBaseline{
				terminal.identity.SourceInstanceID: {Version: 2, Provider: provider, Offsets: map[string]int64{}},
			}
		}
	}
	pin := &usageV2TaskPin{
		taskID: task.ID, provider: provider, mode: mode, startedAt: startedAt,
		baselines: make(map[string]usageV2TaskBaseline, len(matches)),
		hashes:    make(map[string]string, len(matches)),
	}
	captures := make([]usageledger.TaskCapture, 0, len(matches))
	for _, source := range matches {
		baseline, ok := baselines[source.identity.SourceInstanceID]
		if !ok {
			baseline = usageV2TaskBaseline{Version: 2, Provider: provider, Offsets: map[string]int64{}}
		}
		encoded, err := json.Marshal(baseline)
		if err != nil {
			return err
		}
		digest := sha256.Sum256(encoded)
		baselineHash := hex.EncodeToString(digest[:])
		captures = append(captures, usageledger.TaskCapture{
			TaskID: task.ID, SourceInstanceID: source.identity.SourceInstanceID, GenerationID: source.identity.GenerationID,
			Provider: provider, Mode: mode, StartedAt: startedAt,
			BaselineHash: baselineHash, Baseline: encoded,
		})
		pin.baselines[source.identity.SourceInstanceID] = baseline
		pin.hashes[source.identity.SourceInstanceID] = baselineHash
	}
	if _, err := p.store.RecordTaskCaptures(ctx, captures); err != nil {
		p.recordTaskGapForSources(ctx, task, provider, matches, usageV2TaskGapCapture, err.Error())
		return err
	}
	p.taskPins[task.ID] = pin
	return nil
}

func (p *usageV2Pipeline) recordTaskGapForSources(ctx context.Context, task Task, provider string, sources []*usageV2Source, reason, detail string) {
	payload, _ := json.Marshal(map[string]string{"detail": detail})
	for _, source := range sources {
		if err := p.store.RecordTaskGap(ctx, usageledger.TaskGap{
			SourceInstanceID: source.identity.SourceInstanceID,
			GenerationID:     source.identity.GenerationID,
			TaskID:           task.ID,
			Provider:         provider,
			Reason:           reason,
			Detail:           payload,
		}); err != nil {
			p.daemon.logger.Warn("usage-v2: persist task accounting gap failed", "task", shortID(task.ID), "reason", reason, "error", err)
		}
	}
}

func (p *usageV2Pipeline) resolveTaskGaps(ctx context.Context, taskID string, pin *usageV2TaskPin) error {
	for _, source := range p.sources {
		if _, ok := pin.baselines[source.identity.SourceInstanceID]; !ok {
			continue
		}
		if err := p.store.ResolveTaskGaps(ctx, source.identity.SourceInstanceID, source.identity.GenerationID, taskID); err != nil {
			return err
		}
	}
	return nil
}

func (p *usageV2Pipeline) finalizeTaskGaps(ctx context.Context, task Task, pin *usageV2TaskPin) error {
	return p.resolveTaskGaps(ctx, task.ID, pin)
}

func usageV2BaselineSnapshot(ctx context.Context, source *usageV2Source) (usageV2TaskBaseline, error) {
	baseline := usageV2TaskBaseline{Version: 2, Provider: source.root.Provider, Offsets: make(map[string]int64)}
	switch source.root.Provider {
	case usagev2.ProviderClaude:
		err := walkUsageV2JSONL(ctx, source, func(_ string, fileKey string, _ bool, file *os.File) error {
			info, err := file.Stat()
			if err != nil {
				return err
			}
			baseline.Offsets[fileKey] = info.Size()
			return nil
		})
		return baseline, err
	case usagev2.ProviderCodex:
		files, offsets, err := readCodexUsageV2(ctx, source)
		if err != nil {
			return usageV2TaskBaseline{}, err
		}
		baseline.Offsets = offsets
		baseline.CodexCounters = make(map[string]usagev2.CodexCounters)
		for sessionID, metadata := range usageV2CodexMetadataFromFiles(files) {
			var latest usageV2CodexCheckpoint
			var found bool
			for _, checkpoint := range metadata.checkpoints {
				if found && !checkpoint.eventAt.After(latest.eventAt) {
					continue
				}
				latest = checkpoint
				found = true
			}
			if found {
				baseline.CodexCounters[sessionID] = latest.counters
			}
		}
		return baseline, nil
	default:
		return usageV2TaskBaseline{}, fmt.Errorf("unsupported task baseline provider %q", source.root.Provider)
	}
}

func (d *Daemon) finishUsageV2Task(ctx context.Context, task Task, provider, sessionID string, usage []TaskUsageEntry) {
	d.usageV2Mu.RLock()
	pipeline := d.usageV2
	d.usageV2Mu.RUnlock()
	if pipeline == nil {
		return
	}
	if err := pipeline.finishTask(ctx, task, provider, sessionID, usage); err != nil {
		d.logger.Warn("usage-v2: task claim failed closed", "task", shortID(task.ID), "provider", provider, "error", err)
	}
}

func (p *usageV2Pipeline) finishTask(ctx context.Context, task Task, provider, sessionID string, usage []TaskUsageEntry) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	pin := p.taskPins[task.ID]
	if pin == nil || pin.provider != provider {
		var matches []*usageV2Source
		for _, source := range p.sources {
			if source.root.Provider == provider && source.runtimeID == task.RuntimeID {
				matches = append(matches, source)
			}
		}
		p.recordTaskGapForSources(ctx, task, provider, matches, usageV2TaskGapCapture, "task capture is not available")
		return errors.New("task capture is not available")
	}
	defer delete(p.taskPins, task.ID)
	if pin.mode == "terminal_snapshot" {
		if err := p.finishTerminalTask(ctx, task, pin, usage); err != nil {
			p.recordTaskGapForPin(ctx, task, pin, usageV2TaskGapNoEvent, err.Error())
			return err
		}
		return p.finalizeTaskGaps(ctx, task, pin)
	}
	if sessionID == "" {
		p.recordTaskGapForPin(ctx, task, pin, string(usagev2.ReasonTaskSessionPinMissing), "provider session id is empty")
		return errors.New("transcript task completed without a provider session id")
	}
	pin.sessionID = sessionID
	var claimed int
	for attempt := 0; attempt < 4 && claimed == 0; attempt++ {
		if attempt > 0 {
			if err := sleepWithContext(ctx, 100*time.Millisecond); err != nil {
				p.recordTaskGapForPin(ctx, task, pin, usageV2TaskGapNoEvent, err.Error())
				return err
			}
		}
		var err error
		claimed, err = p.claimTaskTranscriptOnce(ctx, task, pin, provider, sessionID)
		if err != nil {
			p.recordTaskGapForPin(ctx, task, pin, usageV2TaskGapScan, err.Error())
			return err
		}
	}
	if claimed == 0 {
		p.recordTaskGapForPin(ctx, task, pin, usageV2TaskGapNoEvent, "no post-baseline provider event matched the pinned session after the bounded retry window")
		return errors.New("no post-baseline provider event matched the pinned session")
	}
	if err := p.uploadDue(ctx); err != nil {
		p.recordTaskGapForPin(ctx, task, pin, usageV2TaskGapUpload, err.Error())
		return err
	}
	return p.finalizeTaskGaps(ctx, task, pin)
}

func (p *usageV2Pipeline) claimTaskTranscriptOnce(ctx context.Context, task Task, pin *usageV2TaskPin, provider, sessionID string) (int, error) {
	claimed := 0
	for _, source := range p.sources {
		baseline, ok := pin.baselines[source.identity.SourceInstanceID]
		if !ok {
			continue
		}
		reduction, _, err := p.scanSource(ctx, source)
		if err != nil {
			return 0, err
		}
		invalidLineage := make(map[string]struct{})
		for _, gap := range reduction.Gaps {
			if gap.Reason == usagev2.ReasonCodexInvalidLineage {
				invalidLineage[gap.SessionID] = struct{}{}
			}
		}
		for _, event := range reduction.Events {
			baselinePresent, afterBaseline, lineageValid := usageV2ClaimEvidence(event, provider, sessionID, baseline)
			if _, invalid := invalidLineage[sessionID]; invalid {
				lineageValid = false
			}
			if !usageV2EventMatchesSession(event, provider, sessionID) || !afterBaseline {
				continue
			}
			claimState := "pending"
			if baselinePresent && lineageValid {
				claimState = "active"
			}
			eventKey := usageledger.EventKey(source.secret, event.KeyParts...)
			evidence, _ := json.Marshal(map[string]any{
				"event_key": eventKey, "session_id": sessionID, "started_at": pin.startedAt,
				"baseline_hash": pin.hashes[source.identity.SourceInstanceID],
			})
			digest := sha256.Sum256(evidence)
			_, err := p.store.RecordClaim(ctx, usageledger.Claim{
				SourceInstanceID: source.identity.SourceInstanceID, GenerationID: source.identity.GenerationID,
				EventKey: eventKey, TaskID: task.ID, ClaimRevision: 1, State: claimState,
				EvidenceKind: provider, EvidenceHash: hex.EncodeToString(digest[:]), BaselinePresent: baselinePresent,
				UniqueThreadPin: sessionID != "", AfterBaseline: afterBaseline, LineageValid: lineageValid, Evidence: evidence,
			})
			if err != nil {
				return 0, err
			}
			claimed++
		}
	}
	return claimed, nil
}

func (p *usageV2Pipeline) recordTaskGapForPin(ctx context.Context, task Task, pin *usageV2TaskPin, reason, detail string) {
	var sources []*usageV2Source
	for _, source := range p.sources {
		if _, ok := pin.baselines[source.identity.SourceInstanceID]; ok {
			sources = append(sources, source)
		}
	}
	p.recordTaskGapForSources(ctx, task, pin.provider, sources, reason, detail)
}

func usageV2EventMatchesSession(event usagev2.Event, provider, sessionID string) bool {
	if sessionID == "" {
		return false
	}
	if provider == usagev2.ProviderCodex && len(event.KeyParts) >= 3 && event.KeyParts[0] == "codex-v2" {
		if event.KeyParts[1] == sessionID || event.KeyParts[2] == sessionID {
			return true
		}
	}
	for _, occurrence := range event.Occurrences {
		if occurrence.SessionID == sessionID {
			return true
		}
	}
	return false
}

func (p *usageV2Pipeline) finishTerminalTask(ctx context.Context, task Task, pin *usageV2TaskPin, usage []TaskUsageEntry) error {
	if pin.provider != usagev2.ProviderClaude {
		return fmt.Errorf("terminal snapshot is unsupported for incomplete provider usage %q", pin.provider)
	}
	if len(pin.baselines) != 1 || len(usage) == 0 {
		return errors.New("terminal snapshot requires one pinned source and non-empty complete usage")
	}
	var source *usageV2Source
	for _, candidate := range p.sources {
		if candidate.terminalOnly {
			if _, ok := pin.baselines[candidate.identity.SourceInstanceID]; ok {
				source = candidate
				break
			}
		}
	}
	if source == nil {
		return errors.New("terminal snapshot source is not available")
	}

	eventAt := time.Now().UTC()
	localEvents := make([]usageledger.LocalEvent, 0, len(usage))
	eventKeys := make([]string, 0, len(usage))
	models := make(map[string]struct{}, len(usage))
	for _, entry := range usage {
		model := strings.TrimSpace(entry.Model)
		if entry.Provider != pin.provider || model == "" || entry.InputTokens < 0 || entry.OutputTokens < 0 ||
			entry.CacheReadTokens < 0 || entry.CacheWriteTokens < 0 {
			return errors.New("terminal snapshot usage is incomplete or invalid")
		}
		if _, duplicate := models[model]; duplicate {
			return fmt.Errorf("terminal snapshot repeats model %q", model)
		}
		models[model] = struct{}{}
		event := usagev2.Event{
			Provider: pin.provider, KeyParts: []string{"terminal-snapshot-v2", task.ID, model},
			EventAt: eventAt, ModelRaw: model,
			Tokens: usagev2.TokenBuckets{
				InputUncached: entry.InputTokens, CacheRead: entry.CacheReadTokens,
				CacheWrite: entry.CacheWriteTokens, Output: entry.OutputTokens,
			},
			State: usagev2.SourceStateCountable,
		}
		eventKey := usageledger.EventKey(source.secret, event.KeyParts...)
		wire := usageV2WireEvent(eventKey, 1, event)
		payloadHash, _, err := marshalUsageV2Event(wire)
		if err != nil {
			return err
		}
		wire.PayloadHash = payloadHash
		payload, err := json.Marshal(wire)
		if err != nil {
			return err
		}
		localEvents = append(localEvents, usageledger.LocalEvent{
			EventKey: eventKey, SourceRevision: 1, PayloadHash: payloadHash,
			SourceState: string(event.State), EventAt: eventAt, Payload: payload,
		})
		eventKeys = append(eventKeys, eventKey)
	}
	cursor, _ := json.Marshal(map[string]any{"version": 1, "finished_at": eventAt, "events": len(localEvents)})
	if _, err := p.store.CommitScan(ctx, usageledger.ScanCommit{
		SourceInstanceID: source.identity.SourceInstanceID, GenerationID: source.identity.GenerationID,
		FileID: usageV2CursorFile, Cursor: cursor, Events: localEvents,
	}); err != nil {
		return err
	}
	for _, eventKey := range eventKeys {
		evidence, _ := json.Marshal(map[string]any{
			"event_key": eventKey, "task_id": task.ID, "started_at": pin.startedAt,
			"baseline_hash": pin.hashes[source.identity.SourceInstanceID], "mode": pin.mode,
		})
		digest := sha256.Sum256(evidence)
		if _, err := p.store.RecordClaim(ctx, usageledger.Claim{
			SourceInstanceID: source.identity.SourceInstanceID, GenerationID: source.identity.GenerationID,
			EventKey: eventKey, TaskID: task.ID, ClaimRevision: 1, State: "active",
			EvidenceKind: "terminal_snapshot", EvidenceHash: hex.EncodeToString(digest[:]),
			BaselinePresent: true, UniqueThreadPin: true, AfterBaseline: true, LineageValid: true,
			Evidence: evidence,
		}); err != nil {
			return err
		}
	}
	return p.uploadDue(ctx)
}

func usageV2ClaimEvidence(event usagev2.Event, provider, sessionID string, baseline usageV2TaskBaseline) (bool, bool, bool) {
	if baseline.Version != 2 || baseline.Provider != provider || sessionID == "" {
		return false, false, false
	}
	lineageValid := provider == usagev2.ProviderClaude
	if provider == usagev2.ProviderCodex {
		if len(event.KeyParts) < 3 || event.KeyParts[0] != "codex-v2" {
			return true, false, false
		}
		lineageValid = event.KeyParts[1] == sessionID || event.KeyParts[2] == sessionID
	}
	if !lineageValid {
		return true, false, false
	}
	for _, occurrence := range event.Occurrences {
		if provider == usagev2.ProviderClaude && occurrence.SessionID != sessionID {
			continue
		}
		start, existed := baseline.Offsets[occurrence.FileKey]
		if occurrence.Offset < start {
			continue
		}
		if provider == usagev2.ProviderCodex && existed {
			if _, ok := baseline.CodexCounters[occurrence.SessionID]; !ok {
				return false, true, lineageValid
			}
		}
		return true, true, lineageValid
	}
	return true, false, lineageValid
}
