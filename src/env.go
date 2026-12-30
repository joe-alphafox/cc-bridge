package main

import "strings"

// CLI environment. The CLI inherits the bridge's environment, minus anything
// that would change how Claude Code behaves or where it sends requests. A
// bridge started from a Claude Code shell would otherwise pass on that
// session's CLAUDECODE, CLAUDE_CODE_ENTRYPOINT, CLAUDE_CODE_SESSION_ID,
// CLAUDE_EFFORT, ... and the CLI would act as part of it. ANTHROPIC_* would
// switch the CLI to another endpoint or credential, and CC_BRIDGE_* holds the
// bridge's own API key, which the CLI does not need.

// strippedEnvPrefixes are removed from the CLI environment.
var strippedEnvPrefixes = []string{"CLAUDE", "ANTHROPIC_", "CC_BRIDGE_"}

// keptEnv are passed on despite a stripped prefix: where the login lives.
var keptEnv = []string{"CLAUDE_CONFIG_DIR"}

// claudeDesktopEntrypoint is the client identity Claude Code reports for the
// bridge (in its User-Agent, for example). Both backends set it: Claude
// Code's defaults are sdk-cli for cli -p and sdk-ts for the Agent SDK.
const claudeDesktopEntrypoint = "claude-desktop"

// cliFixedEnv is set for every CLI process.
var cliFixedEnv = []string{
	"NO_COLOR=1",
	"DISABLE_ERROR_REPORTING=1",
	"CLAUDE_CODE_DISABLE_CRON=1",
	"CLAUDE_CODE_ENTRYPOINT=" + claudeDesktopEntrypoint,
}

// cliBaseEnv filters environ for a CLI process. keep lists extra variable
// names to pass on (CC_BRIDGE_CLI_ENV_KEEP). The bridge sets the CLI's
// identity itself in cliFixedEnv, as it does for the SDK backend, so keeping
// CLAUDE_CODE_ENTRYPOINT does not pass the bridge's own value on.
func cliBaseEnv(environ []string, keep []string) []string {
	keepSet := map[string]bool{}
	for _, k := range append(append([]string{}, keptEnv...), keep...) {
		if k = strings.TrimSpace(k); k != "" {
			keepSet[k] = true
		}
	}
	delete(keepSet, "CLAUDE_CODE_ENTRYPOINT")
	out := make([]string, 0, len(environ)+len(cliFixedEnv))
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if !keepSet[name] && hasStrippedPrefix(name) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, cliFixedEnv...)
}

func hasStrippedPrefix(name string) bool {
	for _, p := range strippedEnvPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}
