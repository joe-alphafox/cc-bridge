package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Each bridge process keeps its CLI working directory and session files in
// <tmp>/ccbridge-<uid>/<pid>-<random>/{work,sessions}. They are removed on a
// clean exit; directories left behind by a killed process (SIGKILL, crash,
// power loss) are removed at the next start, once their process is gone.

// instanceDirs creates this process's directories under base and removes
// those of dead instances. It returns the instance directory.
func instanceDirs(base string) (instance, work, sessions string, err error) {
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", "", "", err
	}
	cleanStaleInstances(base)
	instance, err = os.MkdirTemp(base, fmt.Sprintf("%d-*", os.Getpid()))
	if err != nil {
		return "", "", "", err
	}
	work = filepath.Join(instance, "work")
	sessions = filepath.Join(instance, "sessions")
	for _, d := range []string{work, sessions} {
		if err := os.Mkdir(d, 0o700); err != nil {
			os.RemoveAll(instance)
			return "", "", "", err
		}
	}
	return instance, work, sessions, nil
}

// instanceBase is the parent of all instance directories for this user.
func instanceBase() string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("ccbridge-%d", os.Getuid()))
}

// cleanStaleInstances removes instance directories whose process is gone.
func cleanStaleInstances(base string) {
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pidStr, _, ok := strings.Cut(e.Name(), "-")
		pid, err := strconv.Atoi(pidStr)
		if !ok || err != nil || pid <= 0 || pid == os.Getpid() || pidAlive(pid) {
			continue
		}
		dir := filepath.Join(base, e.Name())
		removeInstance(dir)
		log.Printf("Removed temp files left by a previous bridge process: %s", dir)
	}
}

// removeInstance deletes an instance directory and the scratch directory the
// CLI keeps for its working directory (<tmp>/claude-<uid>/<sanitized cwd>).
func removeInstance(dir string) {
	os.RemoveAll(cliScratchDir(filepath.Join(dir, "work")))
	os.RemoveAll(dir)
}

// cliScratchDir is where the Claude CLI keeps per-project temp files for cwd.
func cliScratchDir(cwd string) string {
	var b strings.Builder
	for _, r := range cwd {
		if r < 128 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("claude-%d", os.Getuid()), b.String())
}
