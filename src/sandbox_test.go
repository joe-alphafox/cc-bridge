package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func indexOf(args []string, v string) int {
	for i, a := range args {
		if a == v {
			return i
		}
	}
	return -1
}

// hasSeq reports whether args contains seq as consecutive elements.
func hasSeq(args []string, seq ...string) bool {
	for i := 0; i+len(seq) <= len(args); i++ {
		match := true
		for j, s := range seq {
			if args[i+j] != s {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func TestSandboxBuildArgs(t *testing.T) {
	config := t.TempDir()
	os.Mkdir(filepath.Join(config, "projects"), 0o700)
	os.WriteFile(filepath.Join(config, "skills"), nil, 0o600) // a file, not a directory: not hidden
	s := &sandbox{bwrap: "bwrap", configDir: config, homeDir: "/inst/home", sessionDir: "/inst/sessions"}

	args := s.buildArgs("/real/claude", []string{"-p", "--resume", "/inst/sessions/abc.jsonl", "--model", "haiku"}, true)

	for _, seq := range [][]string{
		{"--unshare-pid", "--as-pid-1", "--die-with-parent"},
		{"--hostname", sandboxHostname},
		{"--ro-bind", "/real/claude", sandboxCLI},
		{"--bind", "/inst/home", sandboxHome},
		{"--bind", config, sandboxHome + "/.claude"},
		// The user's projects stay hidden: the CLI's projects directory is
		// the bridge's, inside the (writable) session directory.
		{"--bind", "/inst/sessions/projects", sandboxHome + "/.claude/projects"},
		{"--bind", "/inst/sessions", sandboxSessionDir},
		{"--chdir", sandboxWorkDir},
		{"--setenv", "HOME", sandboxHome},
		{"--unsetenv", "TMPDIR"},
		{"--json-status-fd", "3"},
		{"--", sandboxCLI, "-p", "--resume", sandboxSessionDir + "/abc.jsonl", "--model", "haiku"},
	} {
		if !hasSeq(args, seq...) {
			t.Errorf("missing %q in %q", seq, args)
		}
	}
	if hasSeq(args, "--tmpfs", sandboxHome+"/.claude/skills") {
		t.Error("a missing directory must not be hidden")
	}
	if indexOf(args, "CLAUDE_CONFIG_DIR") >= 0 {
		t.Error("CLAUDE_CONFIG_DIR set without a custom config directory")
	}
	// Options must all come before the command.
	if sep := indexOf(args, "--"); sep < 0 || indexOf(args, "--json-status-fd") > sep {
		t.Errorf("bwrap options after the command: %q", args)
	}

	s.customDir = true
	if !hasSeq(s.buildArgs("/real/claude", nil, false), "--setenv", "CLAUDE_CONFIG_DIR", sandboxHome+"/.claude") {
		t.Error("custom config directory not passed to the CLI")
	}
	if indexOf(s.buildArgs("/real/claude", nil, false), "--json-status-fd") >= 0 {
		t.Error("status fd requested without statusFD")
	}
}

func TestSandboxMapPath(t *testing.T) {
	s := &sandbox{sessionDir: "/inst/sessions"}
	for in, want := range map[string]string{
		"/inst/sessions/a.jsonl":      sandboxSessionDir + "/a.jsonl",
		"/inst/sessions-other/a.json": "/inst/sessions-other/a.json",
		"/inst/sessions":              "/inst/sessions",
		"haiku":                       "haiku",
	} {
		if got := s.mapPath(in); got != want {
			t.Errorf("mapPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWritePrivateGlobalConfig(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.json"), filepath.Join(dir, "dst.json")
	os.WriteFile(src, []byte(`{"oauthAccount":{"emailAddress":"a@b"},"userID":"u1","projects":{"/home/me/secret":{"history":[1]}}}`), 0o600)
	if err := writePrivateGlobalConfig(src, dst); err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	data, _ := os.ReadFile(dst)
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["projects"]; ok || got["userID"] == nil || got["oauthAccount"] == nil {
		t.Errorf("private config = %s", data)
	}
	if fi, _ := os.Stat(dst); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", fi.Mode().Perm())
	}
	if err := writePrivateGlobalConfig(filepath.Join(dir, "missing.json"), filepath.Join(dir, "x.json")); err != nil {
		t.Errorf("missing config: %v", err)
	}
}

func TestReadChildPID(t *testing.T) {
	r, w, _ := os.Pipe()
	var pid atomic.Int64
	done := make(chan struct{})
	go func() { readChildPID(r, &pid); close(done) }()
	w.WriteString(`{ "child-pid": 4242, "cgroup-namespace": 1 }` + "\n")
	for deadline := time.Now().Add(2 * time.Second); pid.Load() != 4242; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("pid = %d", pid.Load())
		}
	}
	w.WriteString(`{ "exit-code": 0 }` + "\n")
	w.Close()
	<-done
	if pid.Load() != -1 {
		t.Errorf("pid after exit = %d, want -1", pid.Load())
	}
}

func TestSandboxModeDefault(t *testing.T) {
	for _, c := range []struct{ flag, env, goos, want string }{
		{"", "", "linux", "bwrap"},
		{"", "", "darwin", "off"},
		{"", "", "windows", "off"},
		{"", "off", "linux", "off"},
		{"off", "bwrap", "linux", "off"},
		{"", "bwrap", "darwin", "bwrap"}, // explicit: fails at startup with a clear error
	} {
		if got := sandboxMode(c.flag, c.env, c.goos); got != c.want {
			t.Errorf("sandboxMode(%q, %q, %q) = %q, want %q", c.flag, c.env, c.goos, got, c.want)
		}
	}
}

func TestConfigCLIWorkDir(t *testing.T) {
	if got := (Config{WorkDir: "/tmp/w"}).cliWorkDir(); got != "/tmp/w" {
		t.Errorf("no sandbox: %q", got)
	}
	if got := (Config{WorkDir: "/tmp/w", Sandbox: &sandbox{}}).cliWorkDir(); got != sandboxWorkDir {
		t.Errorf("sandbox: %q", got)
	}
}

// newTestSandbox sets up a fake home with a Claude config and returns a
// sandbox for it, skipping the test where bubblewrap cannot run.
func newTestSandbox(t *testing.T) (*sandbox, string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("bwrap sandbox is Linux only")
	}
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("bwrap not installed")
	}
	if err := exec.Command("bwrap", "--ro-bind", "/", "/", "true").Run(); err != nil {
		t.Skipf("bwrap cannot create namespaces here: %v", err)
	}
	home := t.TempDir()
	os.MkdirAll(filepath.Join(home, ".claude", "projects", "-home-me"), 0o700)
	os.WriteFile(filepath.Join(home, ".claude", "projects", "-home-me", "s.jsonl"), []byte("{}"), 0o600)
	os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"userID":"u1","projects":{"/home/me":{}}}`), 0o600)
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	instance := t.TempDir()
	sessions := filepath.Join(instance, "sessions")
	os.Mkdir(sessions, 0o700)
	s, err := newSandbox(instance, sessions)
	if err != nil {
		t.Fatal(err)
	}
	return s, instance
}

func writeScript(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "cli.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// The sandboxed CLI sees fixed, neutral paths and nothing of the host.
func TestSandboxEnvironment(t *testing.T) {
	s, instance := newTestSandbox(t)
	hostDir, _ := os.Getwd()
	script := writeScript(t, `{
  pwd; echo "$HOME"; cat /proc/sys/kernel/hostname
  tr '\0' ' ' < /proc/1/cmdline; echo
  ls -A /tmp | wc -l; ls -A "$HOME/.claude/projects" | wc -l
  if [ -e "$HOST_DIR" ]; then echo host-visible; else echo host-hidden; fi
  echo "tmpdir=$TMPDIR"; echo "args=$*"
} > /home/user/probe.txt
`)
	name, args, err := s.command(script, []string{"--resume", filepath.Join(s.sessionDir, "x.jsonl")}, false)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "HOST_DIR="+hostDir, "TMPDIR=/tmp/host-tmp")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	data, err := os.ReadFile(filepath.Join(instance, "home", "probe.txt"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	want := []string{sandboxWorkDir, sandboxHome, sandboxHostname, "", "0", "0", "host-hidden", "tmpdir=", "args=--resume " + sandboxSessionDir + "/x.jsonl"}
	if len(lines) != len(want) {
		t.Fatalf("probe output:\n%s", data)
	}
	for i, w := range want {
		if i == 3 { // PID 1 is the CLI itself
			if !strings.Contains(lines[i], sandboxCLI) {
				t.Errorf("PID 1 = %q", lines[i])
			}
			continue
		}
		if strings.TrimSpace(lines[i]) != w {
			t.Errorf("line %d = %q, want %q", i, lines[i], w)
		}
	}
	if cfg, _ := os.ReadFile(filepath.Join(instance, "home", ".claude.json")); strings.Contains(string(cfg), "/home/me") || !strings.Contains(string(cfg), "u1") {
		t.Errorf("private .claude.json = %s", cfg)
	}
}

// A native request runs through the sandbox: the session file is resumed
// from the sandbox path and records the sandbox working directory, which the
// host note on the new message names.
func TestSandboxNativeRequest(t *testing.T) {
	s, instance := newTestSandbox(t)
	home := filepath.Join(instance, "home")
	fixture, _ := os.ReadFile(filepath.Join("testdata", "text.jsonl"))
	os.WriteFile(filepath.Join(home, "fixture.jsonl"), fixture, 0o600)
	t.Setenv("FAKE_CLI_FIXTURE", sandboxHome+"/fixture.jsonl")
	t.Setenv("FAKE_CLI_LOG", sandboxHome+"/args.log")
	t.Setenv("FAKE_CLI_SESSION", sandboxHome+"/session.jsonl")
	t.Setenv("FAKE_CLI_STDIN", sandboxHome+"/stdin.jsonl")
	script, _ := filepath.Abs(filepath.Join("testdata", "fake-claude.sh"))

	f := &fakeCLI{t: t}
	f.server = newServer(Config{CLIPath: script, WorkDir: t.TempDir(), SessionDir: s.sessionDir, MaxConcurrency: 2, ModelMode: "passthrough", Sandbox: s})
	f.srv = httptest.NewServer(f.server.routes())
	t.Cleanup(f.srv.Close)
	msg := decodeMessage(t, f.post(`{"model":"claude-haiku-5-5","max_tokens":100,"messages":[{"role":"user","content":"Hi"},
		{"role":"assistant","content":"Hello."},{"role":"user","content":"Say hi"}]}`))
	if len(msg.Content) != 1 || msg.Content[0].Text != "Hello there, friend!" {
		t.Fatalf("content = %+v", msg.Content)
	}

	argLog, _ := os.ReadFile(filepath.Join(home, "args.log"))
	if !strings.Contains(string(argLog), "--resume "+sandboxSessionDir+"/") {
		t.Errorf("args = %s", argLog)
	}
	sess, err := os.Open(filepath.Join(home, "session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	sc := bufio.NewScanner(sess)
	sc.Buffer(nil, 1<<20)
	n := 0
	for sc.Scan() {
		var e struct {
			Cwd string `json:"cwd"`
		}
		json.Unmarshal(sc.Bytes(), &e)
		if e.Cwd != sandboxWorkDir {
			t.Errorf("session cwd = %q", e.Cwd)
		}
		n++
	}
	if n != 2 {
		t.Errorf("session file has %d entries, want the 2 history messages", n)
	}
	if stdin, _ := os.ReadFile(filepath.Join(home, "stdin.jsonl")); !strings.Contains(string(stdin), "Relay note") ||
		!strings.Contains(string(stdin), "working directory "+sandboxWorkDir) || !strings.Contains(string(stdin), "Say hi") {
		t.Errorf("new message / host note on stdin = %s", stdin)
	}
}

// Cancelling a request sends SIGTERM to the CLI inside the sandbox (not only
// to bwrap, whose death would kill the CLI without a chance to clean up).
func TestSandboxCancelSignalsCLI(t *testing.T) {
	s, instance := newTestSandbox(t)
	script := writeScript(t, `trap 'echo term > /home/user/term.txt; exit 0' TERM
echo started > /home/user/started.txt
while :; do sleep 0.1; done
`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p, err := startProcess(ctx, Config{CLIPath: script, WorkDir: t.TempDir(), Sandbox: s}, nil, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	started := filepath.Join(instance, "home", "started.txt")
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			p.stop()
			t.Fatal("sandboxed CLI did not start")
		}
	}
	cancel()
	done := make(chan struct{})
	go func() { p.wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(4 * time.Second): // before WaitDelay would kill bwrap
		p.stop()
		t.Fatal("CLI did not exit after cancel")
	}
	if data, err := os.ReadFile(filepath.Join(instance, "home", "term.txt")); err != nil || strings.TrimSpace(string(data)) != "term" {
		t.Errorf("CLI did not receive SIGTERM: %v %q", err, data)
	}
}

// fakeBwrap stands in for bubblewrap where it cannot run: like bwrap it fails
// when the source of a mount is missing, then runs the CLI unsandboxed.
const fakeBwrap = `cli=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --) shift 2; break ;;
    --bind|--ro-bind)
      [ -e "$2" ] || { echo "bwrap: Can't find source path $2: No such file or directory" >&2; exit 1; }
      [ "$3" = "` + sandboxCLI + `" ] && cli="$2"
      shift 3 ;;
    *) shift ;;
  esac
done
exec "$cli" "$@"
`

// testSandboxDirs returns a sandbox on fakeBwrap whose directories were
// prepared as at the bridge's start, and its instance directory.
func testSandboxDirs(t *testing.T) (*sandbox, string) {
	t.Helper()
	home, instance := t.TempDir(), t.TempDir()
	os.Mkdir(filepath.Join(home, ".claude"), 0o700)
	os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"userID":"u1","projects":{"/home/me":{}}}`), 0o600)
	s := &sandbox{
		bwrap:        writeScript(t, fakeBwrap),
		configDir:    filepath.Join(home, ".claude"),
		homeDir:      filepath.Join(instance, "home"),
		sessionDir:   filepath.Join(instance, "sessions"),
		globalConfig: filepath.Join(home, ".claude.json"),
	}
	if err := s.prepareDirs(); err != nil {
		t.Fatal(err)
	}
	return s, instance
}

// A request works after the host's temp cleanup removed any of the
// directories the sandbox mounts.
func TestSandbox_RecreatesRemovedMounts(t *testing.T) {
	for _, removed := range []string{"home", "home/.claude.json", "sessions/projects", "sessions", "."} {
		t.Run(removed, func(t *testing.T) {
			s, instance := testSandboxDirs(t)
			f := newFakeCLI(t, "text.jsonl", func(c *Config) { c.Sandbox, c.SessionDir = s, s.sessionDir })
			if err := os.RemoveAll(filepath.Join(instance, filepath.Clean("/"+removed))); err != nil {
				t.Fatal(err)
			}
			resp := f.post(`{"model":"claude-haiku-5-5","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`)
			if resp.StatusCode != 200 {
				t.Fatalf("status = %d after %s was removed", resp.StatusCode, removed)
			}
			decodeMessage(t, resp)
			cfg, err := os.ReadFile(filepath.Join(s.homeDir, ".claude.json"))
			if err != nil || !strings.Contains(string(cfg), "u1") || strings.Contains(string(cfg), "/home/me") {
				t.Errorf("private .claude.json = %s (%v)", cfg, err)
			}
			for _, dir := range []string{s.homeDir, s.projectsDir()} {
				if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
					t.Errorf("%s not recreated with mode 700: %v", dir, err)
				}
			}
		})
	}
}

// The CLI keeps its own state in the private config, so a later start must
// not write the host's copy over it.
func TestSandbox_KeepsTheCLIsConfig(t *testing.T) {
	s, _ := testSandboxDirs(t)
	private := filepath.Join(s.homeDir, ".claude.json")
	os.WriteFile(private, []byte(`{"userID":"changed by the CLI"}`), 0o600)
	if err := s.prepareDirs(); err != nil {
		t.Fatal(err)
	}
	if cfg, _ := os.ReadFile(private); !strings.Contains(string(cfg), "changed by the CLI") {
		t.Errorf("private .claude.json = %s", cfg)
	}
}

// The same with bubblewrap itself, where it can run.
func TestSandboxStartsAfterTempCleanup(t *testing.T) {
	s, instance := newTestSandbox(t)
	if err := os.RemoveAll(instance); err != nil {
		t.Fatal(err)
	}
	name, args, err := s.command(writeScript(t, `cat "$HOME/.claude.json"; ls -d "$HOME/.claude/projects"`), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil || !strings.Contains(string(out), "u1") {
		t.Fatalf("%v: %s", err, out)
	}
}
