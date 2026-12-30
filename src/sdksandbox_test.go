package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The SDK backend sees the same neutral machine as the CLI backend: its
// sessions get the sandbox cwd, home, config dir and executable, and the
// transcript path passed as resume is translated to the sandbox path.
func TestSDKSandboxSpecAndEnv(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "/home/joe/.claude")
	t.Setenv("TMPDIR", "/host/tmp")
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1001")
	sb := &sandbox{bwrap: "bwrap", configDir: "/host/claude", sessionDir: "/inst/sessions", homeDir: "/inst/home"}
	b := &sdkBackend{Executable: "/usr/local/bin/claude", SystemPrompt: systemPromptClaudeCode, Sandbox: sb}

	spec := b.spec(Config{WorkDir: "/inst/work"}, runSpec{Model: "m", Resume: "/inst/sessions/abc.jsonl"})
	if spec.Cwd != sandboxWorkDir {
		t.Errorf("cwd = %q, want %q", spec.Cwd, sandboxWorkDir)
	}
	if spec.Executable != sandboxCLI {
		t.Errorf("executable = %q, want %q", spec.Executable, sandboxCLI)
	}
	if spec.Resume != sandboxSessionDir+"/abc.jsonl" {
		t.Errorf("resume = %q, want %q", spec.Resume, sandboxSessionDir+"/abc.jsonl")
	}

	env := b.sessionEnv(Config{EnvKeep: []string{"ANTHROPIC_BASE_URL"}}, cliEnv(runSpec{MaxTokens: 100}))
	for k, want := range map[string]string{
		"HOME": sandboxHome, "PWD": sandboxWorkDir, "USER": "user", "LOGNAME": "user",
		"CLAUDE_CONFIG_DIR": sandboxHome + "/.claude", "CLAUDE_CODE_ENTRYPOINT": claudeDesktopEntrypoint,
		"CLAUDE_CODE_MAX_OUTPUT_TOKENS": "100",
	} {
		if env[k] != want {
			t.Errorf("%s = %q, want %q", k, env[k], want)
		}
	}
	for _, k := range append([]string{"TMPDIR", "XDG_RUNTIME_DIR", "OLDPWD", "DBUS_SESSION_BUS_ADDRESS"}, sandboxUnsetEnv...) {
		if _, ok := env[k]; ok {
			t.Errorf("host path variable %s reaches the sandbox: %q", k, env[k])
		}
	}

	// Without a sandbox nothing is translated.
	plain := &sdkBackend{Executable: "/usr/local/bin/claude", SystemPrompt: systemPromptClaudeCode}
	ps := plain.spec(Config{WorkDir: "/inst/work"}, runSpec{Resume: "/inst/sessions/abc.jsonl"})
	if ps.Cwd != "/inst/work" || ps.Executable != "/usr/local/bin/claude" || ps.Resume != "/inst/sessions/abc.jsonl" {
		t.Errorf("unsandboxed spec = %+v", ps)
	}
}

// The sandbox command for the SDK host mounts node, the machine CLI, the
// sdk-host directory (its node_modules) and the same neutral state as the CLI
// backend, then runs node /sdk-host/host.mjs.
func TestSandboxSDKHostArgs(t *testing.T) {
	dir := t.TempDir()
	node := writeScript(t, "exit 0")
	cli := writeScript(t, "exit 0")
	script := filepath.Join(dir, "sdk-host", "host.mjs")
	if err := os.MkdirAll(filepath.Dir(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte("// host"), 0o600); err != nil {
		t.Fatal(err)
	}
	sessionDir := filepath.Join(dir, "sessions")
	configDir := filepath.Join(dir, "claude")
	for _, d := range []string{sessionDir, configDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	s := &sandbox{bwrap: "bwrap", configDir: configDir, sessionDir: sessionDir, homeDir: filepath.Join(dir, "home")}

	name, args, err := s.sdkHostCommand(node, script, cli)
	if err != nil {
		t.Fatal(err)
	}
	if name != "bwrap" {
		t.Errorf("program = %q, want bwrap", name)
	}
	nodeReal, _ := filepath.EvalSymlinks(node)
	cliReal, _ := filepath.EvalSymlinks(cli)
	script, _ = filepath.Abs(script)
	for _, seq := range [][]string{
		{"--unshare-pid", "--as-pid-1", "--die-with-parent"},
		{"--hostname", sandboxHostname},
		{"--ro-bind", cliReal, sandboxCLI},
		{"--ro-bind", nodeReal, sandboxNode},
		{"--ro-bind", filepath.Dir(script), sandboxSDKHost},
		{"--bind", configDir, sandboxHome + "/.claude"},
		{"--bind", filepath.Join(sessionDir, "projects"), sandboxHome + "/.claude/projects"},
		{"--bind", sessionDir, sandboxSessionDir},
		{"--setenv", "HOME", sandboxHome},
		{"--setenv", "CLAUDE_CONFIG_DIR", sandboxHome + "/.claude"},
		{"--json-status-fd", "3"},
		{"--", sandboxNode, sandboxSDKHost + "/host.mjs"},
	} {
		if !hasSeq(args, seq...) {
			t.Errorf("missing %q in %q", seq, args)
		}
	}
	if len(args) < 3 || args[len(args)-3] != "--" || args[len(args)-2] != sandboxNode || args[len(args)-1] != sandboxSDKHost+"/host.mjs" {
		t.Errorf("command tail = %q", args)
	}
	if indexOf(args, "--json-status-fd") > indexOf(args, "--") {
		t.Error("bwrap options after the command")
	}
}
