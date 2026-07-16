package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/multica-ai/multica/server/internal/usageingest"
	"github.com/multica-ai/multica/server/internal/usageledger"
)

var (
	ErrUsagePurgeBusy             = errors.New("usage purge requires an idle daemon")
	ErrUsagePurgeUnavailable      = errors.New("usage purge is unavailable")
	ErrUsagePurgeRemoteRevocation = errors.New("remote usage revocation failed or was ambiguous; local ledger preserved and daemon will stop; restart it and rerun purge")
	ErrUsagePurgeLocalDeletion    = errors.New("remote usage revocation succeeded but local secure deletion failed; daemon will stop; restart it and rerun purge")
	ErrUsagePurgeRecoveryRequired = errors.New("usage purge intent persistence is uncertain; local ledger preserved and daemon will stop; restart it and rerun purge")
)

type UsagePurgeResult struct {
	Status             string `json:"status"`
	RevokedGenerations int    `json:"revoked_generations"`
}

// securePurgeUsage pauses new claims, serializes both legacy and v2
// collectors, atomically revokes each provider's complete source set on the
// server, and only then destroys the local ledger and installation secret.
func (d *Daemon) securePurgeUsage(ctx context.Context) (UsagePurgeResult, error) {
	var result UsagePurgeResult
	if !d.trySetClaimBarrier() {
		return result, ErrUsagePurgeBusy
	}
	releaseBarrier := true
	defer func() {
		if releaseBarrier {
			d.releaseClaimBarrier()
		}
	}()

	// The legacy collector and exact-U task pinning use this mutex. Acquire it
	// before the v2 pipeline mutex to match the existing task-start lock order.
	d.usageAccountingMu.Lock()
	defer d.usageAccountingMu.Unlock()

	d.usageV2Mu.RLock()
	pipeline := d.usageV2
	d.usageV2Mu.RUnlock()
	if pipeline == nil {
		return result, fmt.Errorf("%w: usage v2 pipeline is not running", ErrUsagePurgeUnavailable)
	}
	pipeline.mu.Lock()
	defer pipeline.mu.Unlock()
	d.usageV2Mu.RLock()
	stillCurrent := d.usageV2 == pipeline
	d.usageV2Mu.RUnlock()
	if !stillCurrent {
		return result, fmt.Errorf("%w: usage v2 pipeline is stopping", ErrUsagePurgeUnavailable)
	}
	if pipeline.purged || pipeline.store == nil {
		if pipeline.store == nil {
			return result, fmt.Errorf("%w: usage ledger is not open", ErrUsagePurgeUnavailable)
		}
	}
	if pipeline.registryDir == "" {
		return result, fmt.Errorf("%w: usage registry path is unavailable", ErrUsagePurgeUnavailable)
	}
	secretPath := filepath.Join(pipeline.registryDir, "installation.secret")
	if _, err := usageledger.LoadOrCreateInstallationSecret(secretPath); err != nil {
		return result, fmt.Errorf("%w: validate installation secret: %v", ErrUsagePurgeUnavailable, err)
	}
	marker, pending, err := readUsagePurgeMarker(pipeline.registryDir)
	if err != nil {
		return result, fmt.Errorf("%w: %v", ErrUsagePurgeUnavailable, err)
	}
	if !pending {
		if pipeline.purged {
			return result, fmt.Errorf("%w: purge marker is unavailable", ErrUsagePurgeUnavailable)
		}
		marker, err = d.buildUsagePurgeMarker(pipeline)
		if err != nil {
			return result, err
		}
		if err := writeUsagePurgeMarker(pipeline.registryDir, marker); err != nil {
			if _, statErr := os.Lstat(usagePurgeMarkerPath(pipeline.registryDir)); statErr == nil {
				releaseBarrier = false
				pipeline.purged = true
				return result, fmt.Errorf("%w: %v", ErrUsagePurgeRecoveryRequired, err)
			}
			return result, fmt.Errorf("%w: persist purge marker: %v", ErrUsagePurgeUnavailable, err)
		}
	}
	// A remote commit followed by a lost response is indistinguishable from a
	// transport failure. From the first revoke attempt onward, keep claims
	// paused and terminalize the pipeline on every error; the handler shuts the
	// daemon down and a later invocation safely retries the idempotent API.
	releaseBarrier = false
	pipeline.purged = true

	for _, plan := range marker.Providers {
		response, err := d.client.RevokeUsageV2SourceSet(ctx, plan.RuntimeID, plan.Request)
		if err != nil {
			return result, fmt.Errorf("%w: revoke %s source set: %v", ErrUsagePurgeRemoteRevocation, plan.Provider, err)
		}
		if err := validateUsagePurgeRevocation(response, plan.Request.Registrations); err != nil {
			return result, fmt.Errorf("%w: revoke %s source set: %v", ErrUsagePurgeRemoteRevocation, plan.Provider, err)
		}
	}

	// Remote anti-resurrection tombstones now exist for every active local
	// generation. Continuing to run tasks against them would silently lose
	// accounting even if a local filesystem operation fails.
	tombstones, err := pipeline.store.SecurePurge(ctx, secretPath)
	if err != nil {
		return result, fmt.Errorf("%w: %v", ErrUsagePurgeLocalDeletion, err)
	}
	if err := removeUsagePurgeMarker(pipeline.registryDir); err != nil {
		return result, fmt.Errorf("%w: %v", ErrUsagePurgeLocalDeletion, err)
	}
	result.Status = "purged"
	result.RevokedGenerations = len(tombstones)
	return result, nil
}

func (d *Daemon) buildUsagePurgeMarker(pipeline *usageV2Pipeline) (usagePurgePendingMarker, error) {
	marker := usagePurgePendingMarker{Version: usagePurgeMarkerVersion, CreatedAt: time.Now().UTC()}
	if len(pipeline.sources) == 0 {
		return marker, fmt.Errorf("%w: no registered usage source set is loaded", ErrUsagePurgeUnavailable)
	}
	byProvider := make(map[string][]*usageV2Source)
	for _, source := range pipeline.sources {
		byProvider[source.root.Provider] = append(byProvider[source.root.Provider], source)
	}
	providers := make([]string, 0, len(byProvider))
	for provider := range byProvider {
		providers = append(providers, provider)
	}
	sort.Strings(providers)
	for _, provider := range providers {
		local := byProvider[provider]
		runtimeID := ""
		for _, source := range local {
			if source.runtimeID == "" {
				continue
			}
			if runtimeID != "" && runtimeID != source.runtimeID {
				return marker, fmt.Errorf("%w: %s source set spans multiple runtimes", ErrUsagePurgeUnavailable, provider)
			}
			runtimeID = source.runtimeID
		}
		if runtimeID == "" {
			var err error
			runtimeID, _, _, err = d.usageV2Runtime(provider)
			if err != nil {
				return marker, fmt.Errorf("%w: resolve %s runtime: %v", ErrUsagePurgeUnavailable, provider, err)
			}
		}
		sourceIDs := make([]string, 0, len(local))
		for _, source := range local {
			sourceIDs = append(sourceIDs, source.identity.SourceInstanceID)
		}
		sort.Strings(sourceIDs)
		setHash := usageingest.SourceSetHash(sourceIDs)
		wire := make([]usageingest.Registration, 0, len(local))
		for _, source := range local {
			wire = append(wire, usageingest.Registration{
				SchemaVersion:     usageingest.SchemaVersion,
				SourceInstanceID:  source.identity.SourceInstanceID,
				GenerationID:      source.identity.GenerationID,
				Provider:          source.identity.Provider,
				SourceKind:        source.identity.SourceKind,
				SourceInstanceIDs: sourceIDs,
				SourceSetHash:     setHash,
				ParserVersion:     usageV2ParserVersion,
				TaxonomyVersion:   usageV2TaxonomyVersion,
			})
		}
		marker.Providers = append(marker.Providers, usagePurgeRemotePlan{
			Provider: provider, RuntimeID: runtimeID,
			Request: usageingest.SourceSetRevokeRequest{
				SchemaVersion: usageingest.SchemaVersion,
				SourceSetHash: setHash,
				Reason:        "machine-local secure usage purge",
				Registrations: wire,
			},
		})
	}
	return marker, nil
}

func validateUsagePurgeRevocation(
	response usageingest.SourceSetRevokeResponse,
	registrations []usageingest.Registration,
) error {
	if response.Status != "revoked" && response.Status != "already_revoked" {
		return fmt.Errorf("unexpected status %q", response.Status)
	}
	if len(registrations) == 0 || response.SourceSetHash != registrations[0].SourceSetHash {
		return errors.New("server confirmed a different source set")
	}
	expected := make([]string, 0, len(registrations))
	for _, registration := range registrations {
		expected = append(expected, registration.SourceInstanceID+"/"+registration.GenerationID)
	}
	actual := make([]string, 0, len(response.Revoked))
	for _, revoked := range response.Revoked {
		actual = append(actual, revoked.SourceInstanceID+"/"+revoked.GenerationID)
	}
	sort.Strings(expected)
	sort.Strings(actual)
	if !slices.Equal(expected, actual) {
		return errors.New("server did not confirm every requested generation")
	}
	return nil
}
