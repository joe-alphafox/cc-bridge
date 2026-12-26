package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os/exec"
	"strings"
	"time"
)

// requiredCLIFlags are the CLI flags the bridge depends on. A CLI update that
// drops or renames one would break every request, so it is checked at start.
var requiredCLIFlags = []string{
	"--print", "--input-format", "--output-format", "--include-partial-messages", "--system-prompt",
	"--tools", "--setting-sources", "--strict-mcp-config", "--disable-slash-commands", "--safe-mode",
	"--no-session-persistence", "--permission-mode", "--permission-prompt-tool", "--resume",
	"--mcp-config", "--allowedTools", "--effort", "--json-schema", "--model",
}

// selfCheck verifies that the Claude CLI is installed, supports the flags
// the bridge uses and is logged in (it lists the account's models, which
// makes no model call). It returns a one-line summary.
func (s *server) selfCheck(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	if s.cfg.SDK != nil {
		cli := s.cfg.SDK.Executable
		if strings.TrimSpace(cli) == "" {
			cli = s.cfg.CLIPath
		}
		if err := s.checkSDKLogin(ctx); err != nil {
			return "", err
		}
		if _, err := checkCLICompatibility(ctx, cli); err != nil {
			return "", err
		}
		models, err := s.refreshModels(ctx)
		if err != nil {
			return "", fmt.Errorf("the Agent SDK cannot start Claude Code: %v", err)
		}
		return fmt.Sprintf("Agent SDK, %d models available", len(models)), nil
	}

	version, err := checkCLICompatibility(ctx, s.cfg.CLIPath)
	if err != nil {
		return "", err
	}
	models, err := s.refreshModels(ctx)
	if err != nil {
		return "", fmt.Errorf("Claude CLI %s cannot list models (logged in?): %v", version, err)
	}
	return fmt.Sprintf("Claude CLI %s, %d models available", version, len(models)), nil
}

// checkCLICompatibility checks the flags the bridge passes to Claude Code and
// returns the CLI version. The SDK backend runs the same CLI, so it must pass
// this check too; an SDK initialize alone does not exercise every optional flag.
func checkCLICompatibility(ctx context.Context, cliPath string) (string, error) {
	version, err := exec.CommandContext(ctx, cliPath, "--version").Output()
	if err != nil {
		return "", fmt.Errorf("cannot run %s --version: %v", cliPath, err)
	}
	help, err := exec.CommandContext(ctx, cliPath, "--help").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("cannot run %s --help: %v", cliPath, err)
	}
	var missing []string
	for _, f := range requiredCLIFlags {
		if !strings.Contains(string(help), f) {
			missing = append(missing, f)
		}
	}
	if !supportsThinkingDisplay(ctx, cliPath) {
		missing = append(missing, "--thinking-display")
	}
	if len(missing) > 0 {
		return "", fmt.Errorf("Claude CLI %s lacks flags the bridge needs: %s", strings.TrimSpace(string(version)), strings.Join(missing, " "))
	}
	return strings.TrimSpace(string(version)), nil
}

// runSelfCheck runs the self-check, logs and stores the result (served on
// /stats; /health turns 503 while it fails).
func (s *server) runSelfCheck(ctx context.Context) {
	summary, err := s.selfCheck(ctx)
	if ctx.Err() != nil {
		return // shutting down
	}
	res := checkResult{OK: err == nil, Summary: summary, CheckedAt: time.Now()}
	prev := s.lastCheck()
	if err != nil {
		res.Error = err.Error()
		log.Printf("SELF-CHECK FAILED: %v", err)
	} else if prev == nil || !prev.OK {
		log.Printf("Self-check OK: %s", summary)
	} else {
		debugLog("Self-check OK: %s", summary)
	}
	s.setCheck(res)
}

// selfCheckLoop runs the self-check now and then every interval (0: once).
func (s *server) selfCheckLoop(ctx context.Context, interval time.Duration) {
	s.runSelfCheck(ctx)
	if interval <= 0 {
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.runSelfCheck(ctx)
		}
	}
}

// checkSDKLogin checks the subscription login before reporting health. The SDK
// host's initializationResult (models) makes no API call and succeeds even
// when the login is gone; without this check /health would stay 200 and only
// real messages would fail. `claude auth status` is also what install.sh uses.
func (s *server) checkSDKLogin(ctx context.Context) error {
	cli := s.cfg.CLIPath
	if s.cfg.SDK != nil && s.cfg.SDK.Executable != "" {
		cli = s.cfg.SDK.Executable // tests often set only the backend's executable
	}
	if strings.TrimSpace(cli) == "" {
		return fmt.Errorf("the SDK backend has no Claude Code CLI to check the login")
	}
	out, err := exec.CommandContext(ctx, cli, "auth", "status", "--json").Output()
	var status struct {
		LoggedIn   bool   `json:"loggedIn"`
		AuthMethod string `json:"authMethod"`
	}
	jerr := json.Unmarshal(out, &status)
	if jerr == nil && !status.LoggedIn {
		return fmt.Errorf("Claude Code is not logged in (run `claude auth login` on the bridge machine)")
	}
	if err != nil {
		return fmt.Errorf("Claude Code login check failed: %v", err)
	}
	if jerr != nil {
		return fmt.Errorf("Claude Code login check returned unexpected output: %v", jerr)
	}
	// The SDK sessions strip API-key credentials; a status that only means an
	// API key is present would otherwise make /health OK while every session
	// has no usable login.
	if status.AuthMethod != "claude.ai" && status.AuthMethod != "oauth_token" {
		return fmt.Errorf("Claude Code is logged in with auth method %q; the SDK backend needs a subscription login (run `claude auth login` or use CLAUDE_CODE_OAUTH_TOKEN)", status.AuthMethod)
	}
	return nil
}

// supportsThinkingDisplay reports whether the CLI has --thinking-display. The
// flag is hidden from --help, so it is given an invalid value: a CLI that
// has it refuses the value and lists the choices, an older one ignores the
// unknown flag and prints its version.
func supportsThinkingDisplay(ctx context.Context, cliPath string) bool {
	out, err := exec.CommandContext(ctx, cliPath, "--thinking-display", "ccbridge-probe", "--version").CombinedOutput()
	return err != nil && strings.Contains(string(out), "summarized")
}
