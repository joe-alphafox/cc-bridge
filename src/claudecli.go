package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// claudeCLICandidates are where the machine's Claude Code CLI is looked for
// when CLAUDE_CLI_PATH is not set and `claude` is not on PATH: the installer's
// ~/.local/bin, the npm global prefixes and the system directories. This is
// the same search Cindy does on Linux (cindy's linux-runtime-fallback).
var claudeCLICandidates = []string{
	"~/.local/bin/claude", "~/.npm-global/bin/claude", "~/.npm/bin/claude",
	"/usr/local/bin/claude", "/usr/bin/claude",
}

// resolveClaudeCLI returns the machine's Claude Code CLI: CLAUDE_CLI_PATH when
// set, otherwise `claude` on PATH, then the usual install directories. The
// bridge and the SDK backend always spawn this CLI; the SDK backend never
// falls back to the copy bundled with the Agent SDK, as Cindy always runs the
// machine's CLI too.
func resolveClaudeCLI(configured string) (string, error) {
	if p := strings.TrimSpace(configured); p != "" {
		resolved, err := exec.LookPath(p)
		if err != nil {
			return "", fmt.Errorf("Claude Code CLI from CLAUDE_CLI_PATH (%s): %w", p, err)
		}
		return absolutePath(resolved), nil
	}
	if p, err := exec.LookPath("claude"); err == nil {
		return absolutePath(p), nil
	}
	home, _ := os.UserHomeDir()
	for _, c := range claudeCLICandidates {
		if strings.HasPrefix(c, "~/") {
			if home == "" {
				continue
			}
			c = filepath.Join(home, strings.TrimPrefix(c, "~/"))
		}
		if p, err := exec.LookPath(c); err == nil {
			return absolutePath(p), nil
		}
	}
	return "", errors.New("Claude Code CLI not found: install it, add `claude` to PATH, or set CLAUDE_CLI_PATH (the SDK backend runs the machine's CLI, not the one bundled with the SDK)")
}

func absolutePath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}
