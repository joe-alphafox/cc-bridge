package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
)

// Sandbox (CC_BRIDGE_SANDBOX=bwrap, Linux only). Each CLI process runs in a
// bubblewrap sandbox that shows it a neutral machine: working directory
// /work, home /home/user, its own /tmp, no host processes, hostname
// "bridge". The CLI writes the working directory, scratchpad directory and
// hostname-derived details into every request; in the sandbox they are the
// same fixed values on every machine and every start, so they say nothing
// about the host and do not change the cached prompt prefix. The platform,
// OS (kernel) version and the logged-in account's email are still sent: the
// kernel cannot be hidden and the email comes from the login.
//
// Mounts: /usr, /etc and the resolver directory read-only; the CLI binary at
// sandboxCLI; the Claude config directory (~/.claude, with the login) read-
// write, with its history and plugin directories hidden and its projects
// directory replaced by <session directory>/projects (where the CLI starts
// the transcripts of new sessions); a private home holding a copy of
// ~/.claude.json without per-project history (the real file is never
// written); this process's session directory read-write at
// sandboxSessionDir (the CLI appends to the transcripts it resumes). Nothing
// else of the host's home or /tmp is visible.

const (
	sandboxWorkDir    = "/work"
	sandboxHome       = "/home/user"
	sandboxSessionDir = "/sessions"
	sandboxCLI        = "/opt/claude/claude"
	sandboxHostname   = "bridge"
	sandboxNode       = "/opt/node"
	sandboxSDKHost    = "/sdk-host"
)

// sandboxHiddenDirs are Claude config subdirectories replaced by empty
// directories in the sandbox: history and customizations of the user's own
// sessions, which the bridge never uses.
var sandboxHiddenDirs = []string{
	"agents", "backups", "commands", "downloads", "file-history", "paste-cache",
	"plugins", "session-env", "sessions", "shell-snapshots", "skills", "todos",
}

// sandboxUnsetEnv are host variables that would point the CLI at host paths.
var sandboxUnsetEnv = []string{
	"TMPDIR", "OLDPWD", "XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME",
	"XDG_CACHE_HOME", "XDG_STATE_HOME", "DBUS_SESSION_BUS_ADDRESS",
}

// sandbox describes the bubblewrap command line for CLI processes.
type sandbox struct {
	bwrap      string // bubblewrap binary
	configDir  string // host Claude config directory (~/.claude or $CLAUDE_CONFIG_DIR)
	customDir  bool   // configDir comes from CLAUDE_CONFIG_DIR
	homeDir    string // host directory mounted as sandboxHome
	sessionDir string // host session directory, mounted at sandboxSessionDir
	resolvDir  string // directory of the resolv.conf target outside /etc, or ""

	globalConfig string     // host global config copied into homeDir, or "" (customDir)
	dirsMu       sync.Mutex // held by prepareDirs
}

// newSandbox prepares the sandbox for this bridge process: homeDir is
// created inside instanceDir (removed with it on exit).
func newSandbox(instanceDir, sessionDir string) (*sandbox, error) {
	if runtime.GOOS != "linux" {
		return nil, fmt.Errorf("the bwrap sandbox needs Linux (this is %s)", runtime.GOOS)
	}
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		return nil, errors.New("bubblewrap (bwrap) not found; install it (e.g. apt install bubblewrap)")
	}
	s := &sandbox{bwrap: bwrap, sessionDir: sessionDir}

	userHome, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	s.configDir = filepath.Join(userHome, ".claude")
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		s.configDir, s.customDir = dir, true
	}
	if fi, err := os.Stat(s.configDir); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("Claude config directory %s not found (log in with the CLI first)", s.configDir)
	}

	s.homeDir = filepath.Join(instanceDir, "home")
	if !s.customDir {
		// With CLAUDE_CONFIG_DIR the global config lives in that directory.
		s.globalConfig = filepath.Join(userHome, ".claude.json")
	}
	if err := s.prepareDirs(); err != nil {
		return nil, err
	}

	if target, err := filepath.EvalSymlinks("/etc/resolv.conf"); err == nil && !strings.HasPrefix(target, "/etc/") {
		s.resolvDir = filepath.Dir(target)
	}
	return s, nil
}

// prepareDirs creates what is missing of the bridge's own directories that
// the sandbox mounts, and the private global config. It runs before every
// CLI start: they are in the system temp directory, which hosts clean on a
// schedule (see startProcess), and bwrap does not start when the source of a
// mount is missing. The lock keeps a CLI from starting on a config that
// another request is still writing.
func (s *sandbox) prepareDirs() error {
	s.dirsMu.Lock()
	defer s.dirsMu.Unlock()
	for _, dir := range []string{s.projectsDir(), s.homeDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	if s.globalConfig == "" {
		return nil
	}
	private := filepath.Join(s.homeDir, ".claude.json")
	if _, err := os.Stat(private); !errors.Is(err, os.ErrNotExist) {
		return err // the CLI updates its copy: keep it
	}
	return writePrivateGlobalConfig(s.globalConfig, private)
}

// writePrivateGlobalConfig copies the CLI's global config (account and
// onboarding state) for the sandbox, without "projects" (the paths and
// history of the user's own project directories). A missing file is fine.
func writePrivateGlobalConfig(src, dst string) error {
	data, err := os.ReadFile(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var cfg map[string]json.RawMessage
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("reading %s: %w", src, err)
	}
	delete(cfg, "projects")
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(dst, out, 0o600)
}

// projectsDir is the host directory the sandboxed CLI sees as its projects
// directory: inside the session directory, so the transcripts of new
// sessions can be resumed by path like any session file.
func (s *sandbox) projectsDir() string {
	return filepath.Join(s.sessionDir, "projects")
}

// cliConfigDir is the config directory as the sandboxed CLI sees it.
func (s *sandbox) cliConfigDir() string {
	return sandboxHome + "/.claude"
}

// command returns the program and arguments that run the CLI (cliPath,
// resolved again for every run so CLI updates are picked up) with args in
// the sandbox. With statusFD, bwrap reports the CLI's PID as JSON on fd 3.
func (s *sandbox) command(cliPath string, args []string, statusFD bool) (string, []string, error) {
	bin, err := exec.LookPath(cliPath)
	if err != nil {
		return "", nil, err
	}
	if bin, err = filepath.EvalSymlinks(bin); err != nil {
		return "", nil, err
	}
	if err := s.prepareDirs(); err != nil {
		return "", nil, err
	}
	return s.bwrap, s.buildArgs(bin, args, statusFD), nil
}

// systemArgs are the bwrap options shared by every sandboxed process: the
// namespaces, hostname, the normally read-only system mounts, /proc, /dev
// and a private /tmp.
func (s *sandbox) systemArgs() []string {
	a := []string{
		// The CLI is PID 1 of its own PID namespace, so SIGTERM from the
		// bridge reaches it directly; it dies with the bridge.
		"--unshare-pid", "--as-pid-1", "--die-with-parent",
		"--unshare-ipc", "--unshare-uts", "--hostname", sandboxHostname,
		"--ro-bind", "/usr", "/usr",
	}
	for _, l := range []string{"bin", "sbin", "lib", "lib32", "lib64"} {
		a = append(a, rootLinkArgs(l)...)
	}
	a = append(a, "--ro-bind", "/etc", "/etc")
	if s.resolvDir != "" {
		a = append(a, "--ro-bind-try", s.resolvDir, s.resolvDir)
	}
	return append(a, "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp")
}

// environmentArgs mounts the sandbox's writable state: the private home and
// the shared Claude config directory (with its history and plugins hidden,
// and its projects directory replaced by the bridge's), the session
// directory, the empty /work and the neutral identity variables. These are
// the same for the CLI backend and the SDK host (all SDK sessions live in
// the same namespace).
func (s *sandbox) environmentArgs() []string {
	a := []string{
		"--bind", s.homeDir, sandboxHome,
		"--bind", s.configDir, s.cliConfigDir(),
	}
	for _, d := range sandboxHiddenDirs {
		if fi, err := os.Stat(filepath.Join(s.configDir, d)); err == nil && fi.IsDir() {
			a = append(a, "--tmpfs", s.cliConfigDir()+"/"+d)
		}
	}
	a = append(a,
		"--bind", s.projectsDir(), s.cliConfigDir()+"/projects",
		"--bind", s.sessionDir, sandboxSessionDir,
		"--dir", sandboxWorkDir, "--chdir", sandboxWorkDir,
		"--setenv", "HOME", sandboxHome, "--setenv", "PWD", sandboxWorkDir,
		"--setenv", "USER", "user", "--setenv", "LOGNAME", "user",
	)
	if s.customDir {
		a = append(a, "--setenv", "CLAUDE_CONFIG_DIR", s.cliConfigDir())
	}
	for _, v := range sandboxUnsetEnv {
		a = append(a, "--unsetenv", v)
	}
	return a
}

// buildArgs is the bwrap command line for the CLI binary bin.
func (s *sandbox) buildArgs(bin string, args []string, statusFD bool) []string {
	a := s.systemArgs()
	a = append(a, "--ro-bind", bin, sandboxCLI)
	a = append(a, s.environmentArgs()...)
	if statusFD {
		a = append(a, "--json-status-fd", "3")
	}
	a = append(a, "--", sandboxCLI)
	for _, arg := range args {
		a = append(a, s.mapPath(arg))
	}
	return a
}

// sdkHostCommand is the bwrap command line for the SDK host: node running
// sdk-host/host.mjs. The host's Claude Code sessions are its children and
// inherit this namespace, so they get the same neutral machine as the CLI
// backend's processes. The machine CLI itself is mounted at sandboxCLI (the
// host is given that path as its executable), node at sandboxNode and the
// sdk-host directory (with its node_modules) read-only at sandboxSDKHost.
// The host is PID 1 of the namespace; closing its stdin ends it and every
// session (see sdkHostProc.stop).
func (s *sandbox) sdkHostCommand(node, script, cliPath string) (string, []string, error) {
	nodeBin, err := exec.LookPath(node)
	if err != nil {
		return "", nil, err
	}
	if nodeBin, err = filepath.EvalSymlinks(nodeBin); err != nil {
		return "", nil, err
	}
	cliBin, err := exec.LookPath(cliPath)
	if err != nil {
		return "", nil, err
	}
	if cliBin, err = filepath.EvalSymlinks(cliBin); err != nil {
		return "", nil, err
	}
	script, err = filepath.Abs(script)
	if err != nil {
		return "", nil, err
	}
	if _, err := os.Stat(script); err != nil {
		return "", nil, err
	}
	if err := s.prepareDirs(); err != nil {
		return "", nil, err
	}
	a := s.systemArgs()
	a = append(a,
		"--ro-bind", cliBin, sandboxCLI,
		"--ro-bind", nodeBin, sandboxNode,
		"--ro-bind", filepath.Dir(script), sandboxSDKHost,
	)
	a = append(a, s.environmentArgs()...)
	// Unlike the CLI backend the host needs an explicit config dir inside the
	// sandbox (its environment comes from the bridge, not from HOME).
	if !s.customDir {
		a = append(a, "--setenv", "CLAUDE_CONFIG_DIR", s.cliConfigDir())
	}
	a = append(a, "--json-status-fd", "3")
	a = append(a, "--", sandboxNode, sandboxSDKHost+"/"+filepath.Base(script))
	return s.bwrap, a, nil
}

// rootLinkArgs recreates /name in the sandbox: as the same symlink on
// merged-/usr systems, otherwise as a read-only bind. Missing: nothing.
func rootLinkArgs(name string) []string {
	p := "/" + name
	fi, err := os.Lstat(p)
	if err != nil {
		return nil
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		if target, err := os.Readlink(p); err == nil {
			return []string{"--symlink", target, p}
		}
		return nil
	}
	return []string{"--ro-bind", p, p}
}

// mapPath translates a host path in the session directory (the --resume
// argument) to its path in the sandbox. Other values are unchanged.
func (s *sandbox) mapPath(p string) string {
	if rel, ok := strings.CutPrefix(p, s.sessionDir+string(filepath.Separator)); ok && s.sessionDir != "" {
		return sandboxSessionDir + "/" + filepath.ToSlash(rel)
	}
	return p
}

// readChildPID reads bwrap's --json-status-fd output and stores the PID of
// the sandboxed CLI (as seen from the bridge) in pid, and -1 once bwrap
// reports that the CLI exited (its PID may then be reused). It returns at EOF.
func readChildPID(r *os.File, pid *atomic.Int64) {
	defer r.Close()
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		var st struct {
			ChildPID int64            `json:"child-pid"`
			ExitCode *json.RawMessage `json:"exit-code"`
		}
		if json.Unmarshal(sc.Bytes(), &st) != nil {
			continue
		}
		if st.ExitCode != nil {
			pid.Store(-1)
		} else if st.ChildPID > 0 {
			pid.Store(st.ChildPID)
		}
	}
}

// probe runs "claude --version" in the sandbox to check that it works.
func (s *sandbox) probe(cliPath string) (string, error) {
	name, args, err := s.command(cliPath, []string{"--version"}, false)
	if err != nil {
		return "", err
	}
	cmd := exec.Command(name, args...)
	cmd.Env = cliBaseEnv(os.Environ(), nil)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}
