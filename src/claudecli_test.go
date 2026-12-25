package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fakeClaude(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "claude")
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// The bridge runs the machine's Claude Code CLI: CLAUDE_CLI_PATH, then
// `claude` on PATH, then the directories Cindy also searches on Linux.
func TestResolveClaudeCLI(t *testing.T) {
	base := t.TempDir()
	// A PATH that holds no claude, for the cases that look elsewhere.
	emptyPath := filepath.Join(base, "empty-path")
	if err := os.MkdirAll(emptyPath, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", emptyPath)
	t.Setenv("HOME", filepath.Join(base, "home"))

	configured := fakeClaude(t, filepath.Join(base, "configured"))
	if got, err := resolveClaudeCLI(configured); err != nil || got != configured {
		t.Errorf("CLAUDE_CLI_PATH: got %q, %v; want %q", got, err, configured)
	}
	if _, err := resolveClaudeCLI(filepath.Join(base, "missing", "claude")); err == nil || !strings.Contains(err.Error(), "CLAUDE_CLI_PATH") {
		t.Errorf("bad CLAUDE_CLI_PATH: err = %v", err)
	}

	// Not configured: `claude` on PATH wins.
	onPath := fakeClaude(t, filepath.Join(base, "pathdir"))
	t.Setenv("PATH", filepath.Dir(onPath))
	if got, err := resolveClaudeCLI(""); err != nil || got != onPath {
		t.Errorf("PATH: got %q, %v; want %q", got, err, onPath)
	}

	// Not on PATH: the installer's ~/.local/bin is next, as in Cindy.
	t.Setenv("PATH", emptyPath)
	home := filepath.Join(base, "home")
	installed := fakeClaude(t, filepath.Join(home, ".local", "bin"))
	if got, err := resolveClaudeCLI(""); err != nil || got != installed {
		t.Errorf("~/.local/bin: got %q, %v; want %q", got, err, installed)
	}

	// Nowhere: the error names the settings and says the SDK's bundled CLI is
	// not used.
	t.Setenv("HOME", filepath.Join(base, "nohome"))
	if _, err := resolveClaudeCLI(""); err == nil || !strings.Contains(err.Error(), "CLAUDE_CLI_PATH") || !strings.Contains(err.Error(), "bundled") {
		t.Errorf("not found: err = %v", err)
	}
}
