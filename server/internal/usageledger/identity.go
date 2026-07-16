package usageledger

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"golang.org/x/crypto/hkdf"
)

const (
	installationSecretBytes = 32
	sourceKeyInfo           = "multica-usage-event-key-v2"
)

var (
	ErrInsecurePermissions = errors.New("usage ledger path has group or world permissions")
	ErrSymlink             = errors.New("usage ledger path must not be a symlink")
)

// LoadOrCreateInstallationSecret returns the machine-scoped installation
// secret. The caller must place it outside profile directories so changing
// servers or profiles never changes local source identity.
func LoadOrCreateInstallationSecret(path string) ([]byte, error) {
	dir := filepath.Dir(path)
	if err := ensurePrivateDir(dir); err != nil {
		return nil, err
	}

	secret, err := readPrivateSecret(path)
	if err == nil {
		return secret, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	secret = make([]byte, installationSecretBytes)
	if _, err := io.ReadFull(rand.Reader, secret); err != nil {
		return nil, fmt.Errorf("generate installation secret: %w", err)
	}

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return readPrivateSecret(path)
	}
	if err != nil {
		return nil, fmt.Errorf("create installation secret: %w", err)
	}
	created := true
	defer func() {
		_ = f.Close()
		if created {
			_ = os.Remove(path)
		}
	}()
	if _, err := f.Write(secret); err != nil {
		return nil, fmt.Errorf("write installation secret: %w", err)
	}
	if err := f.Sync(); err != nil {
		return nil, fmt.Errorf("sync installation secret: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("close installation secret: %w", err)
	}
	created = false
	return secret, nil
}

func ensurePrivateDir(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return fmt.Errorf("create usage ledger directory: %w", err)
		}
		info, err = os.Lstat(path)
	}
	if err != nil {
		return fmt.Errorf("inspect usage ledger directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s", ErrSymlink, path)
	}
	if !info.IsDir() {
		return fmt.Errorf("usage ledger directory is not a directory: %s", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%w: %s mode=%04o", ErrInsecurePermissions, path, info.Mode().Perm())
	}
	return nil
}

func readPrivateSecret(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: %s", ErrSymlink, path)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("installation secret is not a regular file: %s", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%w: %s mode=%04o", ErrInsecurePermissions, path, info.Mode().Perm())
	}
	secret, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read installation secret: %w", err)
	}
	if len(secret) != installationSecretBytes {
		return nil, fmt.Errorf("installation secret must be %d bytes, got %d", installationSecretBytes, len(secret))
	}
	return secret, nil
}

// NewSourceInstanceID mints the opaque random ID sent to the server. Paths
// and their fingerprints remain local-only.
func NewSourceInstanceID() string {
	return uuid.NewString()
}

// NewGenerationID mints an opaque accounting generation ID. A secret reset
// must create a new source and generation rather than reusing either ID.
func NewGenerationID() string {
	return uuid.NewString()
}

// PathFingerprint returns a keyed local-only fingerprint for a canonical
// root. It must only be used as a lookup key in the local ledger.
func PathFingerprint(installationSecret []byte, root string) (string, error) {
	realPath, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("resolve source root: %w", err)
	}
	realPath, err = filepath.Abs(realPath)
	if err != nil {
		return "", fmt.Errorf("make source root absolute: %w", err)
	}
	mac := hmac.New(sha256.New, installationSecret)
	writeTuple(mac, "multica-usage-path-v2", filepath.Clean(realPath))
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// DeriveSourceSecret derives a different event-key secret for every random
// source_instance_id using the contract's HKDF-SHA256 construction.
func DeriveSourceSecret(installationSecret []byte, sourceInstanceID string) ([]byte, error) {
	if len(installationSecret) != installationSecretBytes {
		return nil, fmt.Errorf("installation secret must be %d bytes", installationSecretBytes)
	}
	parsed, err := uuid.Parse(sourceInstanceID)
	if err != nil {
		return nil, fmt.Errorf("parse source instance id: %w", err)
	}
	reader := hkdf.New(sha256.New, installationSecret, parsed[:], []byte(sourceKeyInfo))
	secret := make([]byte, installationSecretBytes)
	if _, err := io.ReadFull(reader, secret); err != nil {
		return nil, fmt.Errorf("derive source secret: %w", err)
	}
	return secret, nil
}

// EventKey returns the source-scoped keyed identity for a provider's
// canonical tuple. Length-prefixing makes the tuple encoding unambiguous.
func EventKey(sourceSecret []byte, canonicalTuple ...string) string {
	mac := hmac.New(sha256.New, sourceSecret)
	writeTuple(mac, canonicalTuple...)
	return hex.EncodeToString(mac.Sum(nil))
}

func writeTuple(w io.Writer, parts ...string) {
	var size [binary.MaxVarintLen64]byte
	for _, part := range parts {
		n := binary.PutUvarint(size[:], uint64(len(part)))
		_, _ = w.Write(size[:n])
		_, _ = io.WriteString(w, part)
	}
}
