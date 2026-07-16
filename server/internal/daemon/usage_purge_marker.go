package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/usageingest"
)

const (
	usagePurgeMarkerVersion = 1
	usagePurgeMarkerName    = "purge-pending.json"
	usagePurgeMarkerMaxSize = 128 << 10
)

type usagePurgePendingMarker struct {
	Version   int                    `json:"version"`
	CreatedAt time.Time              `json:"created_at"`
	Providers []usagePurgeRemotePlan `json:"providers"`
}

type usagePurgeRemotePlan struct {
	Provider  string                             `json:"provider"`
	RuntimeID string                             `json:"runtime_id"`
	Request   usageingest.SourceSetRevokeRequest `json:"request"`
}

func usagePurgeMarkerPath(registryDir string) string {
	return filepath.Join(registryDir, usagePurgeMarkerName)
}

func readUsagePurgeMarker(registryDir string) (usagePurgePendingMarker, bool, error) {
	var marker usagePurgePendingMarker
	if err := validateUsagePurgeRegistryDir(registryDir); err != nil {
		return marker, false, err
	}
	path := usagePurgeMarkerPath(registryDir)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return marker, false, nil
	}
	if err != nil {
		return marker, false, fmt.Errorf("inspect usage purge marker: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return marker, false, errors.New("usage purge marker must be a regular non-symlink file")
	}
	if info.Mode().Perm() != 0o600 {
		return marker, false, fmt.Errorf("usage purge marker must have mode 0600, got %04o", info.Mode().Perm())
	}
	if info.Size() <= 0 || info.Size() > usagePurgeMarkerMaxSize {
		return marker, false, errors.New("usage purge marker has an invalid size")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return marker, false, fmt.Errorf("read usage purge marker: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&marker); err != nil {
		return marker, false, fmt.Errorf("decode usage purge marker: %w", err)
	}
	if err := requireJSONEOF(decoder); err != nil {
		return marker, false, fmt.Errorf("decode usage purge marker: %w", err)
	}
	if err := validateUsagePurgeMarker(marker); err != nil {
		return marker, false, err
	}
	return marker, true, nil
}

func writeUsagePurgeMarker(registryDir string, marker usagePurgePendingMarker) error {
	if err := validateUsagePurgeRegistryDir(registryDir); err != nil {
		return err
	}
	if err := validateUsagePurgeMarker(marker); err != nil {
		return err
	}
	if _, exists, err := readUsagePurgeMarker(registryDir); err != nil {
		return err
	} else if exists {
		return errors.New("usage purge marker already exists")
	}
	raw, err := json.Marshal(marker)
	if err != nil {
		return fmt.Errorf("encode usage purge marker: %w", err)
	}
	raw = append(raw, '\n')
	if len(raw) > usagePurgeMarkerMaxSize {
		return errors.New("usage purge marker is too large")
	}
	temp, err := os.CreateTemp(registryDir, ".purge-pending-*")
	if err != nil {
		return fmt.Errorf("create usage purge marker temp file: %w", err)
	}
	tempPath := temp.Name()
	cleanup := true
	defer func() {
		_ = temp.Close()
		if cleanup {
			_ = os.Remove(tempPath)
		}
	}()
	if err := temp.Chmod(0o600); err != nil {
		return fmt.Errorf("secure usage purge marker temp file: %w", err)
	}
	if _, err := temp.Write(raw); err != nil {
		return fmt.Errorf("write usage purge marker: %w", err)
	}
	if err := temp.Sync(); err != nil {
		return fmt.Errorf("sync usage purge marker: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close usage purge marker: %w", err)
	}
	path := usagePurgeMarkerPath(registryDir)
	if _, err := os.Lstat(path); err == nil {
		return errors.New("usage purge marker appeared during creation")
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect usage purge marker before rename: %w", err)
	}
	if err := os.Rename(tempPath, path); err != nil {
		return fmt.Errorf("publish usage purge marker: %w", err)
	}
	cleanup = false
	return syncUsagePurgeRegistry(registryDir)
}

func removeUsagePurgeMarker(registryDir string) error {
	if _, exists, err := readUsagePurgeMarker(registryDir); err != nil {
		return err
	} else if !exists {
		return errors.New("usage purge marker is missing")
	}
	if err := os.Remove(usagePurgeMarkerPath(registryDir)); err != nil {
		return fmt.Errorf("remove usage purge marker: %w", err)
	}
	return syncUsagePurgeRegistry(registryDir)
}

func validateUsagePurgeMarker(marker usagePurgePendingMarker) error {
	if marker.Version != usagePurgeMarkerVersion {
		return fmt.Errorf("unsupported usage purge marker version %d", marker.Version)
	}
	if marker.CreatedAt.IsZero() {
		return errors.New("usage purge marker created_at is required")
	}
	if len(marker.Providers) == 0 || len(marker.Providers) > 16 {
		return errors.New("usage purge marker providers must contain between 1 and 16 entries")
	}
	seen := make(map[string]struct{}, len(marker.Providers))
	for index, plan := range marker.Providers {
		if plan.Provider == "" {
			return fmt.Errorf("usage purge marker providers[%d].provider is required", index)
		}
		if _, duplicate := seen[plan.Provider]; duplicate {
			return fmt.Errorf("usage purge marker provider %q is duplicated", plan.Provider)
		}
		seen[plan.Provider] = struct{}{}
		if _, err := uuid.Parse(plan.RuntimeID); err != nil {
			return fmt.Errorf("usage purge marker providers[%d].runtime_id must be a UUID", index)
		}
		if err := usageingest.ValidateSourceSetRevoke(plan.Request); err != nil {
			return fmt.Errorf("usage purge marker providers[%d].request: %w", index, err)
		}
		if plan.Request.Registrations[0].Provider != plan.Provider {
			return fmt.Errorf("usage purge marker providers[%d] provider does not match request", index)
		}
	}
	if !sort.SliceIsSorted(marker.Providers, func(i, j int) bool {
		return marker.Providers[i].Provider < marker.Providers[j].Provider
	}) {
		return errors.New("usage purge marker providers must be sorted")
	}
	return nil
}

func validateUsagePurgeRegistryDir(registryDir string) error {
	if registryDir == "" {
		return errors.New("usage registry path is required")
	}
	info, err := os.Lstat(registryDir)
	if err != nil {
		return fmt.Errorf("inspect usage registry: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("usage registry must be a non-symlink directory")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("usage registry has insecure mode %04o", info.Mode().Perm())
	}
	return nil
}

func syncUsagePurgeRegistry(registryDir string) error {
	dir, err := os.Open(registryDir)
	if err != nil {
		return fmt.Errorf("open usage registry for sync: %w", err)
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync usage registry: %w", err)
	}
	return nil
}

func requireJSONEOF(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("unexpected trailing JSON value")
		}
		return err
	}
	return nil
}
