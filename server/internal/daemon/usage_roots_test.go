package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiscoverUsageRootsSupportsEnvXDGDefaultsAndRealpathDedup(t *testing.T) {
	home := t.TempDir()
	codexDefault := mkdirUsageRoot(t, filepath.Join(home, ".codex"))
	claudeDefault := mkdirUsageRoot(t, filepath.Join(home, ".claude"))
	claudeXDG := mkdirUsageRoot(t, filepath.Join(home, ".config", "claude"))
	claudeExplicit := mkdirUsageRoot(t, filepath.Join(home, "profiles", "claude-work"))

	codexLink := filepath.Join(home, "codex-link")
	if err := os.Symlink(codexDefault, codexLink); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"CODEX_HOME":        codexLink,
		"CLAUDE_CONFIG_DIR": claudeExplicit,
	}
	roots, err := discoverUsageRootsFrom(home, func(key string) string { return env[key] })
	if err != nil {
		t.Fatal(err)
	}
	if len(roots) != 4 {
		t.Fatalf("roots = %d, want codex dedup + 3 claude: %+v", len(roots), roots)
	}

	assertUsageRoot(t, roots, codexSource, codexDefault, usageRootOriginExplicit, []string{"sessions", "archived_sessions"})
	assertUsageRoot(t, roots, claudeSource, claudeDefault, usageRootOriginProviderHome, []string{"projects"})
	assertUsageRoot(t, roots, claudeSource, claudeXDG, usageRootOriginXDG, []string{"projects"})
	assertUsageRoot(t, roots, claudeSource, claudeExplicit, usageRootOriginExplicit, []string{"projects"})
}

func TestDiscoverUsageRootsExpandsTildeAndSkipsMissing(t *testing.T) {
	home := t.TempDir()
	explicit := mkdirUsageRoot(t, filepath.Join(home, "custom", "codex"))
	roots, err := discoverUsageRootsFrom(home, func(key string) string {
		if key == "CODEX_HOME" {
			return "~/custom/codex"
		}
		if key == "CLAUDE_CONFIG_DIR" {
			return filepath.Join(home, "does-not-exist")
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(roots) != 1 || roots[0].Path != explicit || roots[0].Provider != codexSource {
		t.Fatalf("roots = %+v, want only explicit codex", roots)
	}
}

func TestDiscoverUsageRootsRejectsCrossProviderRealpathCollision(t *testing.T) {
	home := t.TempDir()
	shared := mkdirUsageRoot(t, filepath.Join(home, "shared"))
	_, err := discoverUsageRootsFrom(home, func(key string) string {
		switch key {
		case "CODEX_HOME", "CLAUDE_CONFIG_DIR":
			return shared
		default:
			return ""
		}
	})
	if err == nil || !strings.Contains(err.Error(), "configured for both") {
		t.Fatalf("expected cross-provider collision error, got %v", err)
	}
}

func mkdirUsageRoot(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return realPath
}

func assertUsageRoot(t *testing.T, roots []usageRoot, provider, path string, origin usageRootOrigin, transcriptBases []string) {
	t.Helper()
	for _, root := range roots {
		if root.Provider != provider || root.Path != path {
			continue
		}
		if root.Origin != origin {
			t.Fatalf("root %s origin = %q, want %q", path, root.Origin, origin)
		}
		if len(root.TranscriptDirs) != len(transcriptBases) {
			t.Fatalf("root %s transcript dirs = %+v, want %d", path, root.TranscriptDirs, len(transcriptBases))
		}
		for i, base := range transcriptBases {
			if root.TranscriptDirs[i] != filepath.Join(path, base) {
				t.Fatalf("root %s transcript dir %d = %q, want %q", path, i, root.TranscriptDirs[i], filepath.Join(path, base))
			}
		}
		return
	}
	t.Fatalf("root provider=%s path=%s not found in %+v", provider, path, roots)
}
