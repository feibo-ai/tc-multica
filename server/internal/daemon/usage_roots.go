package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type usageRootOrigin string

const (
	usageRootOriginExplicit     usageRootOrigin = "explicit_env"
	usageRootOriginXDG          usageRootOrigin = "xdg_default"
	usageRootOriginProviderHome usageRootOrigin = "provider_default"
)

// usageRoot is a canonical local provider root. Path is the real config root;
// TranscriptDirs are canonical directories beneath it that collectors scan.
// These paths are local-only identity inputs and must never cross the wire.
type usageRoot struct {
	Provider       string
	Path           string
	TranscriptDirs []string
	Origin         usageRootOrigin
}

type usageRootCandidate struct {
	provider string
	path     string
	origin   usageRootOrigin
}

// discoverUsageRoots resolves every supported local Codex/Claude Code root.
// Explicit environment roots take precedence, but existing defaults remain
// visible as separate source candidates. Canonical realpath dedup guarantees
// that a symlinked explicit/default pair maps to one source instance.
func discoverUsageRoots() ([]usageRoot, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("discover usage roots: user home: %w", err)
	}
	return discoverUsageRootsFrom(home, os.Getenv)
}

func discoverUsageRootsFrom(home string, getenv func(string) string) ([]usageRoot, error) {
	var candidates []usageRootCandidate
	if root := strings.TrimSpace(getenv("CODEX_HOME")); root != "" {
		candidates = append(candidates, usageRootCandidate{provider: codexSource, path: expandUsageRootHome(root, home), origin: usageRootOriginExplicit})
	}
	if root := strings.TrimSpace(getenv("CLAUDE_CONFIG_DIR")); root != "" {
		candidates = append(candidates, usageRootCandidate{provider: claudeSource, path: expandUsageRootHome(root, home), origin: usageRootOriginExplicit})
	}
	// Claude Code has used both the XDG-style and provider-home layouts.
	candidates = append(candidates,
		usageRootCandidate{provider: claudeSource, path: filepath.Join(home, ".config", "claude"), origin: usageRootOriginXDG},
		usageRootCandidate{provider: claudeSource, path: filepath.Join(home, ".claude"), origin: usageRootOriginProviderHome},
		usageRootCandidate{provider: codexSource, path: filepath.Join(home, ".codex"), origin: usageRootOriginProviderHome},
	)

	byRealPath := make(map[string]usageRoot)
	for _, candidate := range candidates {
		realPath, ok := canonicalExistingUsageRoot(candidate.path)
		if !ok {
			continue
		}
		if existing, duplicate := byRealPath[realPath]; duplicate {
			if existing.Provider != candidate.provider {
				return nil, fmt.Errorf("usage root %q is configured for both %s and %s", realPath, existing.Provider, candidate.provider)
			}
			// Candidate order is precedence order, so retain the first origin.
			continue
		}

		root := usageRoot{
			Provider: candidate.provider,
			Path:     realPath,
			Origin:   candidate.origin,
		}
		switch candidate.provider {
		case claudeSource:
			root.TranscriptDirs = []string{filepath.Join(realPath, "projects")}
		case codexSource:
			root.TranscriptDirs = []string{
				filepath.Join(realPath, "sessions"),
				filepath.Join(realPath, "archived_sessions"),
			}
		}
		byRealPath[realPath] = root
	}

	roots := make([]usageRoot, 0, len(byRealPath))
	for _, root := range byRealPath {
		roots = append(roots, root)
	}
	sort.Slice(roots, func(i, j int) bool {
		if roots[i].Provider != roots[j].Provider {
			return roots[i].Provider < roots[j].Provider
		}
		return roots[i].Path < roots[j].Path
	})
	return roots, nil
}

func canonicalExistingUsageRoot(path string) (string, bool) {
	if strings.TrimSpace(path) == "" {
		return "", false
	}
	abs, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return "", false
	}
	realPath, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", false
	}
	info, err := os.Stat(realPath)
	if err != nil || !info.IsDir() {
		return "", false
	}
	return filepath.Clean(realPath), true
}

func expandUsageRootHome(path, home string) string {
	if path == "~" {
		return home
	}
	prefix := "~" + string(os.PathSeparator)
	if strings.HasPrefix(path, prefix) {
		return filepath.Join(home, strings.TrimPrefix(path, prefix))
	}
	return path
}
