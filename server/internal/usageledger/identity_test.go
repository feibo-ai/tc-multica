package usageledger

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadOrCreateInstallationSecretPersistsPrivateSecret(t *testing.T) {
	root := filepath.Join(t.TempDir(), "usage")
	path := filepath.Join(root, "installation.secret")

	first, err := LoadOrCreateInstallationSecret(path)
	if err != nil {
		t.Fatalf("first LoadOrCreateInstallationSecret: %v", err)
	}
	second, err := LoadOrCreateInstallationSecret(path)
	if err != nil {
		t.Fatalf("second LoadOrCreateInstallationSecret: %v", err)
	}
	if len(first) != installationSecretBytes || !bytes.Equal(first, second) {
		t.Fatalf("installation secret was not stable")
	}
	assertMode(t, root, 0o700)
	assertMode(t, path, 0o600)
}

func TestLoadOrCreateInstallationSecretRejectsInsecurePaths(t *testing.T) {
	t.Run("directory", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "usage")
		if err := os.Mkdir(root, 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := LoadOrCreateInstallationSecret(filepath.Join(root, "installation.secret"))
		if !errors.Is(err, ErrInsecurePermissions) {
			t.Fatalf("got %v, want ErrInsecurePermissions", err)
		}
	})

	t.Run("secret", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "usage")
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, "installation.secret")
		if err := os.WriteFile(path, make([]byte, installationSecretBytes), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := LoadOrCreateInstallationSecret(path)
		if !errors.Is(err, ErrInsecurePermissions) {
			t.Fatalf("got %v, want ErrInsecurePermissions", err)
		}
	})

	t.Run("symlink", func(t *testing.T) {
		base := t.TempDir()
		realRoot := filepath.Join(base, "real")
		if err := os.Mkdir(realRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		linkRoot := filepath.Join(base, "link")
		if err := os.Symlink(realRoot, linkRoot); err != nil {
			t.Fatal(err)
		}
		_, err := LoadOrCreateInstallationSecret(filepath.Join(linkRoot, "installation.secret"))
		if !errors.Is(err, ErrSymlink) {
			t.Fatalf("got %v, want ErrSymlink", err)
		}
	})
}

func TestSourceScopedEventKeys(t *testing.T) {
	installationSecret := bytes.Repeat([]byte{0x5a}, installationSecretBytes)
	sourceA := NewSourceInstanceID()
	sourceB := NewSourceInstanceID()
	secretA1, err := DeriveSourceSecret(installationSecret, sourceA)
	if err != nil {
		t.Fatal(err)
	}
	secretA2, err := DeriveSourceSecret(installationSecret, sourceA)
	if err != nil {
		t.Fatal(err)
	}
	secretB, err := DeriveSourceSecret(installationSecret, sourceB)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(secretA1, secretA2) {
		t.Fatal("same source did not derive the same secret")
	}
	if bytes.Equal(secretA1, secretB) {
		t.Fatal("different sources derived the same secret")
	}
	keyA := EventKey(secretA1, "claude-v2", "message-1", "request-1")
	if keyA != EventKey(secretA2, "claude-v2", "message-1", "request-1") {
		t.Fatal("same canonical tuple did not produce a stable event key")
	}
	if keyA == EventKey(secretB, "claude-v2", "message-1", "request-1") {
		t.Fatal("event key leaked across source scope")
	}
	if EventKey(secretA1, "ab", "c") == EventKey(secretA1, "a", "bc") {
		t.Fatal("tuple encoding is ambiguous")
	}
}

func TestPathFingerprintCanonicalizesSymlinksAndStaysKeyed(t *testing.T) {
	root := t.TempDir()
	realRoot := filepath.Join(root, "source")
	if err := os.Mkdir(realRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	linkRoot := filepath.Join(root, "source-link")
	if err := os.Symlink(realRoot, linkRoot); err != nil {
		t.Fatal(err)
	}
	secretA := bytes.Repeat([]byte{1}, installationSecretBytes)
	secretB := bytes.Repeat([]byte{2}, installationSecretBytes)
	realFingerprint, err := PathFingerprint(secretA, realRoot)
	if err != nil {
		t.Fatal(err)
	}
	linkFingerprint, err := PathFingerprint(secretA, linkRoot)
	if err != nil {
		t.Fatal(err)
	}
	if realFingerprint != linkFingerprint {
		t.Fatal("same realpath produced more than one fingerprint")
	}
	otherFingerprint, err := PathFingerprint(secretB, realRoot)
	if err != nil {
		t.Fatal(err)
	}
	if realFingerprint == otherFingerprint {
		t.Fatal("path fingerprint was not keyed")
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s mode=%04o want=%04o", path, got, want)
	}
}
