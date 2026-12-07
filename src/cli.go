package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Config holds server-wide settings.
type Config struct {
	CLIPath        string
	CLITimeout     time.Duration // 0 = no timeout
	WorkDir        string        // empty directory the CLI runs in
	MaxConcurrency int
	APIKey         string
	ModelMode      string        // "passthrough" (default) or "alias"
	ModelsTTL      time.Duration // how long the /v1/models list is cached
}

// runSpec describes one CLI invocation.
type runSpec struct {
	Model     string
	Effort    string
	System    string
	Schema    map[string]interface{} // --json-schema, nil for none
	MaxTokens int
	Stdin     []byte
}

// buildCLIArgs returns the arguments for one isolated, tool-less CLI run.
func buildCLIArgs(spec runSpec) []string {
	args := []string{
		"-p",
		"--model", spec.Model,
		"--include-partial-messages",
		// Replace (not append to) Claude Code's own system prompt.
		"--system-prompt", spec.System,
	}
	args = append(args, baseCLIArgs()...)
	if spec.Effort != "" {
		args = append(args, "--effort", spec.Effort)
	}
	if spec.Schema != nil {
		if schemaJSON, err := json.Marshal(spec.Schema); err == nil {
			args = append(args, "--json-schema", string(schemaJSON))
		}
	}
	return args
}

// baseCLIArgs are the stream-json I/O and isolation flags used for every run.
func baseCLIArgs() []string {
	return []string{
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose", // required by stream-json output
		// No built-in tools: client tools are emulated, never executed locally.
		"--tools", "",
		// Isolation from the host's Claude Code customizations.
		"--setting-sources", "",
		"--strict-mcp-config",
		"--disable-slash-commands",
		"--safe-mode",
		"--no-session-persistence",
		// Anything that would ask for permission is denied.
		"--permission-mode", "dontAsk",
	}
}

// Model aliases understood by the CLI.
var cliModelAliases = map[string]bool{"default": true, "fable": true, "opus": true, "sonnet": true, "haiku": true}

// familyAlias returns the CLI alias for the model family named in model, or "".
func familyAlias(model string) string {
	m := strings.ToLower(model)
	for _, fam := range []string{"fable", "opus", "haiku", "sonnet"} {
		if strings.Contains(m, fam) {
			return fam
		}
	}
	return ""
}

// resolveModel picks the --model value and an optional fallback to retry
// with when the CLI reports the model as unknown (e.g. a retired model ID).
func resolveModel(model, mode string) (primary, fallback string) {
	m := strings.ToLower(strings.TrimSpace(model))
	if cliModelAliases[m] {
		return m, ""
	}
	alias := familyAlias(m)
	if mode == "alias" {
		if alias == "" {
			alias = "sonnet"
		}
		return alias, ""
	}
	if strings.HasPrefix(m, "claude-") {
		// Pass the exact model ID through; fall back to the family alias.
		return model, alias
	}
	// Non-Claude names (e.g. a client hard-coding another vendor's model):
	// keep the historical behaviour of mapping to a family, default sonnet.
	if alias == "" {
		alias = "sonnet"
	}
	return alias, ""
}

var validEfforts = map[string]bool{"low": true, "medium": true, "high": true, "xhigh": true, "max": true}

// resolveEffort maps output_config.effort or a thinking budget to --effort.
func resolveEffort(req AnthropicRequest) string {
	if req.OutputConfig != nil && validEfforts[req.OutputConfig.Effort] {
		return req.OutputConfig.Effort
	}
	if req.Thinking != nil && req.Thinking.Type == "enabled" && req.Thinking.BudgetTokens > 0 {
		switch b := req.Thinking.BudgetTokens; {
		case b < 4096:
			return "low"
		case b < 16384:
			return "medium"
		case b < 32768:
			return "high"
		case b < 65536:
			return "xhigh"
		default:
			return "max"
		}
	}
	return ""
}

// wantsThinking reports whether thinking blocks should be returned to the client.
func wantsThinking(req AnthropicRequest) bool {
	return req.Thinking != nil && (req.Thinking.Type == "enabled" || req.Thinking.Type == "adaptive")
}

// apiError is an error with an Anthropic error type and HTTP status.
type apiError struct {
	Status  int
	Type    string
	Message string
}

func (e *apiError) Error() string { return e.Message }

var statusErrorTypes = map[int]string{
	400: "invalid_request_error",
	401: "authentication_error",
	403: "permission_error",
	404: "not_found_error",
	413: "request_too_large",
	429: "rate_limit_error",
	500: "api_error",
	529: "overloaded_error",
}

func newAPIError(status int, typ, msg string) *apiError {
	if status == 0 {
		status = 500
	}
	if typ == "" {
		typ = statusErrorTypes[status]
		if typ == "" {
			typ = "api_error"
		}
	}
	return &apiError{Status: status, Type: typ, Message: msg}
}

func asAPIError(err error) *apiError {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae
	}
	return newAPIError(500, "api_error", err.Error())
}

// isModelNotFound reports whether err means the requested model is unknown.
func isModelNotFound(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Status == 404 && ae.Type == "not_found_error"
}

// cliLine is one line of the CLI's stream-json output (only fields we use).
type cliLine struct {
	Type              string          `json:"type"`
	Subtype           string          `json:"subtype"`
	Event             json.RawMessage `json:"event"`
	Message           json.RawMessage `json:"message"`
	IsError           bool            `json:"is_error"`
	Result            string          `json:"result"`
	StructuredOutput  json.RawMessage `json:"structured_output"`
	APIErrorStatus    *int            `json:"api_error_status"`
	APIErrorType      string          `json:"api_error_type"`
	Error             json.RawMessage `json:"error"`
	IsAPIErrorMessage bool            `json:"is_api_error_message"`
	StopReason        string          `json:"stop_reason"`
	Response          json.RawMessage `json:"response"` // control_response payload
}

// resultError converts an is_error result line into an apiError.
func (l cliLine) resultError() *apiError {
	status := 500
	if l.APIErrorStatus != nil && *l.APIErrorStatus > 0 {
		status = *l.APIErrorStatus
	}
	msg := strings.TrimSpace(l.Result)
	if msg == "" {
		msg = "Claude CLI reported an error (" + l.Subtype + ")"
	}
	return newAPIError(status, l.APIErrorType, msg)
}

// cliProcess is a running Claude CLI.
type cliProcess struct {
	cmd     *exec.Cmd
	out     *bufio.Reader
	stderr  *tailBuffer
	cancel  context.CancelFunc
	ctx     context.Context
	waitErr error
	once    sync.Once
}

// startCLI launches the CLI for spec. The process is tied to ctx: when the
// client goes away, the CLI is terminated.
func startCLI(ctx context.Context, cfg Config, spec runSpec) (*cliProcess, error) {
	var env []string
	if spec.MaxTokens > 0 {
		env = append(env, "CLAUDE_CODE_MAX_OUTPUT_TOKENS="+strconv.Itoa(spec.MaxTokens))
	}
	return startProcess(ctx, cfg, buildCLIArgs(spec), env, spec.Stdin)
}

// startProcess launches the CLI with args, extra environment and stdin.
func startProcess(ctx context.Context, cfg Config, args, extraEnv []string, stdin []byte) (*cliProcess, error) {
	var cancel context.CancelFunc
	if cfg.CLITimeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, cfg.CLITimeout)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}

	cmd := exec.CommandContext(ctx, cfg.CLIPath, args...)
	cmd.Dir = cfg.WorkDir
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.Env = append(os.Environ(), extraEnv...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second

	stderr := &tailBuffer{max: 8 * 1024}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}

	debugLog("Executing CLI: %s %s", cfg.CLIPath, redactArgs(args))
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, newAPIError(500, "api_error", fmt.Sprintf("failed to start Claude CLI (%s): %v", cfg.CLIPath, err))
	}

	p := &cliProcess{
		cmd:    cmd,
		out:    bufio.NewReaderSize(stdout, 256*1024),
		stderr: stderr,
		cancel: cancel,
		ctx:    ctx,
	}
	return p, nil
}

// next returns the next parsed output line, or io.EOF when the CLI is done.
// Lines have no length limit.
func (p *cliProcess) next() (cliLine, error) {
	for {
		raw, err := p.out.ReadBytes('\n')
		raw = bytes.TrimSpace(raw)
		if len(raw) > 0 {
			var line cliLine
			if jerr := json.Unmarshal(raw, &line); jerr != nil {
				debugLog("Skipping non-JSON CLI output: %s", truncate(string(raw), 200))
			} else {
				if debugMode && line.Type != "stream_event" {
					debugLog("CLI line: %s", truncate(string(raw), 300))
				}
				return line, nil
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, os.ErrClosed) {
				return cliLine{}, io.EOF
			}
			return cliLine{}, err
		}
	}
}

// wait waits for the process to exit (idempotent) and returns its error.
func (p *cliProcess) wait() error {
	p.once.Do(func() {
		p.waitErr = p.cmd.Wait()
		p.cancel()
	})
	return p.waitErr
}

// stop terminates the CLI if it is still running and reaps it.
func (p *cliProcess) stop() {
	p.cancel()
	p.wait()
}

// exitError describes why the CLI ended without a usable result.
func (p *cliProcess) exitError() *apiError {
	err := p.wait()
	if errors.Is(p.ctx.Err(), context.DeadlineExceeded) {
		return newAPIError(504, "timeout_error", "Claude CLI timed out")
	}
	msg := strings.TrimSpace(p.stderr.String())
	if msg == "" && err != nil {
		msg = err.Error()
	}
	if msg == "" {
		msg = "Claude CLI exited without a result"
	}
	return newAPIError(500, "api_error", "Claude CLI failed: "+msg)
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, b...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(b), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// redactArgs shortens long argument values (system prompts, schemas) for logs.
func redactArgs(args []string) string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = strconv.Quote(truncate(a, 80))
	}
	return strings.Join(out, " ")
}

// truncate shortens a string for logging without splitting UTF-8 characters.
func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	cut := maxLen
	for cut > 0 && !utf8RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }
