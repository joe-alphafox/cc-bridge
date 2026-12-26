package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	SessionDir     string        // where per-request session files are written
	ToolMode       string        // "native" (default) or "emulate"
	QueueTimeout   time.Duration // longest wait for a free CLI slot before 529 overloaded_error
	SilenceTimeout time.Duration // longest silence of a CLI before the API's reply starts (0: no limit)
	EnvKeep        []string      // extra variable names passed to the CLI despite cliBaseEnv
	CacheTTL       string        // prompt cache lifetime for the CLI: "1h", "5m" or "auto" (the CLI decides)
	Trace          bool          // log each request's structure (hashes only)
	Sandbox        *sandbox      // run the CLI in a bubblewrap sandbox (nil: off)
	ParkMax        int           // most CLIs parked between an agent's tool calls (0: parking off)
	ParkTTL        time.Duration // how long a parked CLI waits for the tool results
	TranscriptMax  int           // most CLI transcripts kept for reuse (0: reuse off, no session persistence)
	TranscriptTTL  time.Duration // how long a transcript is kept for the conversation's next request
	// TranscriptFlush bounds the wait for the CLI to write a reply to its
	// transcript (0: defaultTranscriptFlush; tests shorten it).
	TranscriptFlush time.Duration
	ProjectsDir     string        // host directory where the CLI starts the transcripts of new sessions
	SDK             *sdkBackend   // run Claude Code through the Agent SDK (nil: the CLI backend)
	ResidentMax     int           // SDK backend: most sessions kept alive between user turns (0: off)
	ResidentTTL     time.Duration // how long such a session waits for the next user message
}

// backend names how the bridge runs Claude Code.
func (c Config) backend() string {
	if c.SDK != nil {
		return backendSDK
	}
	return backendCLI
}

// cliWorkDir is the CLI's working directory as the CLI sees it.
func (c Config) cliWorkDir() string {
	if c.Sandbox != nil {
		return sandboxWorkDir
	}
	return c.WorkDir
}

// runSpec describes one CLI invocation.
//
// Like the Agent SDK (and Cindy), the bridge gives the CLI its system prompt
// and JSON schema in the initialize control request on stdin, not as
// arguments: Linux refuses to start a process with any single argument over
// 128 KiB (MAX_ARG_STRLEN), and client system prompts can be larger. The
// conversation's history is a session file passed with --resume, and its
// last user message is sent on stdin after the initialize request.
type runSpec struct {
	Model  string
	Effort string
	// ThinkingDisplay is passed as --thinking-display ("" for the CLI's
	// default, which omits the thinking text).
	ThinkingDisplay string
	System          string
	// ClientClaudeCode is true when the incoming system prompt is already
	// Claude Code's own. In SDK claude_code mode, that prompt is used alone
	// instead of adding the same official prompt a second time.
	ClientClaudeCode bool
	Schema           map[string]interface{} // structured output schema, nil for none
	MaxTokens        int
	// Stdin is the user message (a stream-json line) sent after the
	// initialize request. Empty when Continue is set.
	Stdin []byte

	// Resume is a session file holding the conversation so far, if any.
	Resume string
	// Continue: the session file ends with the user message to answer (tool
	// results). Sent on stdin instead, a reply to tool calls at the end of a
	// resumed session would come after the CLI's "interrupted" placeholder
	// results, so the CLI is told to answer the file's last message itself
	// (CLAUDE_CODE_RESUME_INTERRUPTED_TURN).
	Continue bool
	// ClientTools are the client's tools, offered to the model through an
	// in-process (SDK) MCP server that never executes anything.
	ClientTools []mcpTool
	// BuiltinTools are CLI tools the run may use (e.g. WebSearch).
	BuiltinTools []string

	// Persist lets the CLI write its transcript (transcripts.go); without
	// it the run passes --no-session-persistence.
	Persist bool
	// FromTranscript: Resume is the CLI's own transcript of the previous
	// request (for logs).
	FromTranscript bool

	legacy bool // single-turn transcript mode (for logs)
}

// clientMCPConfig declares the SDK MCP server that serves ClientTools.
const clientMCPConfig = `{"mcpServers":{"client":{"type":"sdk","name":"client"}}}`

// runInitID is the request ID of a run's initialize control request.
const runInitID = "ccbridge_run"

// sessionName names every run's session. A new session without a name gets
// one from the model: an extra, billed API request carrying the user's
// message.
const sessionName = "cc-bridge"

// buildCLIArgs returns the arguments for one isolated CLI run.
func buildCLIArgs(spec runSpec) []string {
	args := []string{
		"-p",
		"--model", spec.Model,
		"--include-partial-messages",
		// Read the initialize request (system prompt, schema) before
		// anything else: a resumed turn would otherwise start without it.
		"--await-initialize",
		"--name", sessionName,
	}
	if spec.Resume != "" {
		args = append(args, "--resume", spec.Resume)
	}
	args = append(args,
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		// Built-in tools stay off unless a run needs one (web search, which
		// only talks to the API). Client tools are never executed locally.
		"--tools", strings.Join(spec.BuiltinTools, ","),
		"--setting-sources", "",
		"--strict-mcp-config",
		"--disable-slash-commands",
	)
	if spec.ClientTools != nil {
		// Safe mode would also disable the client tool server.
		args = append(args, "--mcp-config", clientMCPConfig)
	} else if len(spec.BuiltinTools) == 0 {
		args = append(args, "--safe-mode")
	}
	if !spec.Persist {
		args = append(args, "--no-session-persistence")
	}
	if spec.ClientTools != nil {
		// The CLI asks the bridge before running a tool (a can_use_tool
		// control request). The bridge never answers: it returns the call to
		// the client and stops the CLI. With dontAsk the CLI would reject the
		// call at once and start another, billed, API request.
		args = append(args, "--permission-mode", "default", "--permission-prompt-tool", "stdio")
	} else {
		args = append(args, "--permission-mode", "dontAsk")
	}
	if len(spec.BuiltinTools) > 0 {
		args = append(args, "--allowedTools", strings.Join(spec.BuiltinTools, ","))
	}
	if spec.Effort != "" {
		args = append(args, "--effort", spec.Effort)
	}
	if spec.ThinkingDisplay != "" {
		args = append(args, "--thinking-display", spec.ThinkingDisplay)
	}
	return args
}

// initRequest is the initialize control request that starts a run. The
// system prompt replaces (does not append to) Claude Code's own.
func initRequest(spec runSpec) ([]byte, error) {
	req := map[string]interface{}{"subtype": "initialize", "systemPrompt": []string{spec.System}}
	if spec.Schema != nil {
		req["jsonSchema"] = spec.Schema
	}
	line, err := json.Marshal(map[string]interface{}{"type": "control_request", "request_id": runInitID, "request": req})
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}

// cliEnv is the extra environment for a run.
func cliEnv(spec runSpec) []string {
	// CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC is deliberately not set: it
	// also turns off the cache breakpoint the CLI puts at the end of a resumed
	// conversation, which is what lets each request reuse the previous one.
	env := []string{
		// Offer all client tools directly instead of through tool search.
		"ENABLE_TOOL_SEARCH=false",
	}
	if spec.MaxTokens > 0 {
		env = append(env, "CLAUDE_CODE_MAX_OUTPUT_TOKENS="+strconv.Itoa(spec.MaxTokens))
	}
	if spec.Continue {
		// Answer the session's last user message without a new prompt.
		env = append(env, "CLAUDE_CODE_RESUME_INTERRUPTED_TURN=1")
	}
	if spec.ClientTools != nil {
		env = append(env,
			// Client tools keep their own names (no mcp__client__ prefix).
			"CLAUDE_AGENT_SDK_MCP_NO_PREFIX=1",
			// Do not shorten client tool descriptions.
			"CLAUDE_CODE_MAX_MCP_DESCRIPTION_LENGTH=10000000",
			// Client tool results reach the model in full (parked runs).
			"MAX_MCP_OUTPUT_TOKENS=100000000",
			// The client owns the conversation: a parked CLI must not
			// compact it behind the client's back (like the API, the bridge
			// reports a full context window to the client instead).
			"DISABLE_AUTO_COMPACT=1",
		)
	}
	return env
}

// baseCLIArgs are the I/O and isolation flags for runs that make no model
// call (the models list).
func baseCLIArgs() []string {
	return []string{
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose", // required by stream-json output
		"--tools", "",
		"--setting-sources", "",
		"--strict-mcp-config",
		"--disable-slash-commands",
		"--safe-mode",
		"--no-session-persistence",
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
// An empty primary means the model is not one the bridge serves.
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
	// A name that is not a Claude model but names a family (e.g. "opus-latest")
	// runs on that family. Any other name gets the Messages API's 404: running
	// it on sonnet would answer, and log usage, under a model never asked for.
	return alias, ""
}

// with1MContext returns model with Claude Code's 1M-context suffix, the CLI's
// form of the context-1m beta.
func with1MContext(model string) string {
	if model == "" || strings.HasSuffix(strings.ToLower(model), "[1m]") {
		return model
	}
	return model + "[1m]"
}

// wantsContext1M reports whether the client asked for the 1M context window
// with the anthropic-beta header (context-1m-YYYY-MM-DD).
func wantsContext1M(h http.Header) bool {
	for _, value := range h.Values("anthropic-beta") {
		for _, beta := range strings.Split(value, ",") {
			if strings.HasPrefix(strings.TrimSpace(beta), "context-1m") {
				return true
			}
		}
	}
	return false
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

// cliThinkingDisplays are the thinking.display values the CLI accepts.
var cliThinkingDisplays = map[string]bool{"summarized": true, "omitted": true, "highlights": true}

// thinkingDisplay returns the --thinking-display value for a request: the
// client's thinking.display when it enabled thinking and the CLI accepts the
// value. "updates" and an unset display keep the CLI's default (no text).
func thinkingDisplay(req AnthropicRequest) string {
	if wantsThinking(req) && cliThinkingDisplays[req.Thinking.Display] {
		return req.Thinking.Display
	}
	return ""
}

// wantsThinkingUpdates reports whether the client accepts thinking progress
// updates (empty thinking deltas carrying estimated_tokens).
func wantsThinkingUpdates(req AnthropicRequest) bool {
	return wantsThinking(req) && req.Thinking.Display == "updates"
}

// apiError is an error with an Anthropic error type and HTTP status.
type apiError struct {
	Status     int
	Type       string
	Message    string
	RetryAfter int // seconds, sent as Retry-After when > 0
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
	RequestID         string          `json:"request_id"`
	Request           json.RawMessage `json:"request"` // control_request payload
	ToolUseResult     json.RawMessage `json:"tool_use_result"`
	Usage             *Usage          `json:"usage"`
	RateLimitInfo     json.RawMessage `json:"rate_limit_info"` // rate_limit_event

	raw []byte // the line as received (for logs)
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

// lineReader is where a cliProcess's output lines come from.
type lineReader interface {
	ReadBytes(delim byte) ([]byte, error)
}

// cliProcess is a running Claude CLI, started by the bridge (cmd) or by the
// Agent SDK (sdk).
type cliProcess struct {
	cmd     *exec.Cmd
	sdk     *sdkSession
	out     lineReader
	stdin   io.WriteCloser // open while the CLI may send control requests
	tools   []mcpTool      // served to the CLI's SDK MCP requests
	stderr  *tailBuffer
	cancel  context.CancelFunc
	ctx     context.Context
	waitErr error
	once    sync.Once
	initErr string // the CLI rejected the initialize request
	// initTools are the tool names of the CLI's init line, for diagnostics.
	initTools []string
	// sessionID is the session of the init line (the transcript's name).
	sessionID string
	// childPID is the CLI's own PID in the sandbox (bwrap reports it): 0
	// until known, -1 once the CLI exited. Unsandboxed, the CLI is cmd.
	childPID *atomic.Int64

	// Client tool calls (park.go): permission requests waiting for a
	// result, and the results the client sent, by tool_use ID. Only the
	// goroutine reading the CLI's output uses them.
	held    []heldPermission
	results map[string]map[string]interface{}

	progress int // stream events and results relayed so far

	afterExit func() // removes files nobody else owns, or nil

	// SDK sessions kept between user turns (resident.go).
	settings string // residentSettings the session was started with
	turns    int    // user turns answered so far

	silent  atomic.Bool // killed by watchSilence
	expired atomic.Bool // killed by limitTurn
}

// startCLI launches the CLI for spec. The process is not tied to a request
// (a parked CLI outlives it): whoever drives it cancels it when its client
// goes away.
func startCLI(cfg Config, spec runSpec) (*cliProcess, error) {
	if cfg.SDK != nil {
		p, err := cfg.SDK.start(cfg, spec)
		if err != nil {
			return nil, err
		}
		p.settings = residentSettings(spec)
		return p, nil
	}
	stdin, err := initRequest(spec)
	if err != nil {
		return nil, newAPIError(500, "api_error", "building the initialize request: "+err.Error())
	}
	stdin = append(stdin, spec.Stdin...)
	p, err := startProcess(context.Background(), cfg, buildCLIArgs(spec), cliEnv(spec), stdin, spec.ClientTools != nil)
	if err != nil {
		return nil, err
	}
	p.tools = spec.ClientTools
	return p, nil
}

// startProcess launches the CLI with args, extra environment and initial
// stdin. With keepStdin, stdin stays open so control requests from the CLI
// (SDK MCP messages) can be answered; otherwise it is closed after writing.
func startProcess(ctx context.Context, cfg Config, args, extraEnv []string, stdin []byte, keepStdin bool) (*cliProcess, error) {
	var cancel context.CancelFunc
	if cfg.CLITimeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, cfg.CLITimeout)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}

	// The working directory sits in the system temp directory, which hosts
	// clean on a schedule (systemd-tmpfiles removes what has not changed for
	// 10 days, and nothing changes in it). Recreate it rather than fail every
	// request until the next restart.
	if cfg.WorkDir != "" {
		if err := os.MkdirAll(cfg.WorkDir, 0o700); err != nil {
			cancel()
			return nil, newAPIError(500, "api_error", fmt.Sprintf("failed to start Claude CLI (%s): %v", cfg.CLIPath, err))
		}
	}

	name, argv := cfg.CLIPath, args
	var statusR, statusW *os.File
	if cfg.Sandbox != nil {
		var err error
		if name, argv, err = cfg.Sandbox.command(cfg.CLIPath, args, true); err != nil {
			cancel()
			return nil, newAPIError(500, "api_error", fmt.Sprintf("failed to start Claude CLI (%s): %v", cfg.CLIPath, err))
		}
	}

	cmd := exec.CommandContext(ctx, name, argv...)
	cmd.Dir = cfg.WorkDir
	cmd.Env = append(cliBaseEnv(os.Environ(), cfg.EnvKeep), extraEnv...)
	if cfg.CacheTTL != "" && cfg.CacheTTL != "auto" {
		cmd.Env = append(cmd.Env, "CLAUDE_CODE_PROMPT_CACHE_TTL="+cfg.CacheTTL)
	}
	// In the sandbox, SIGTERM goes to the CLI itself (bwrap reports its PID),
	// not to bwrap, whose death would kill the CLI at once.
	childPID := new(atomic.Int64)
	cmd.Cancel = func() error {
		switch pid := childPID.Load(); {
		case pid > 0:
			if proc, err := os.FindProcess(int(pid)); err == nil {
				return proc.Signal(syscall.SIGTERM)
			}
		case pid < 0: // the CLI already exited; bwrap is about to
			return nil
		}
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = 5 * time.Second

	stderr := &tailBuffer{max: 8 * 1024}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}

	if cfg.Sandbox != nil {
		if statusR, statusW, err = os.Pipe(); err != nil {
			cancel()
			return nil, newAPIError(500, "api_error", "creating sandbox status pipe: "+err.Error())
		}
		cmd.ExtraFiles = []*os.File{statusW} // fd 3: --json-status-fd
	}

	debugLog("Executing CLI: %s %s", cfg.CLIPath, redactArgs(args))
	err = cmd.Start()
	if statusW != nil {
		statusW.Close()
		if err == nil {
			go readChildPID(statusR, childPID)
		} else {
			statusR.Close()
		}
	}
	if err != nil {
		cancel()
		return nil, newAPIError(500, "api_error", fmt.Sprintf("failed to start Claude CLI (%s): %v", cfg.CLIPath, err))
	}

	p := &cliProcess{
		cmd:      cmd,
		out:      bufio.NewReaderSize(stdout, 256*1024),
		stdin:    stdinPipe,
		stderr:   stderr,
		cancel:   cancel,
		ctx:      ctx,
		childPID: childPID,
	}
	if len(stdin) > 0 {
		if _, err := stdinPipe.Write(stdin); err != nil {
			p.stop()
			return nil, newAPIError(500, "api_error", "writing to Claude CLI: "+err.Error())
		}
	}
	if !keepStdin {
		stdinPipe.Close()
		p.stdin = nil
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
				if line.Type == "system" {
					line.raw = append([]byte(nil), raw...)
					if line.Subtype == "init" {
						var init struct {
							Tools        []string `json:"tools"`
							SessionID    string   `json:"session_id"`
							APIKeySource string   `json:"apiKeySource"`
						}
						if json.Unmarshal(raw, &init) == nil {
							// The SDK backend is for the subscription login:
							// apiKeySource is "none" for OAuth (or the legacy
							// "oauth"). API-key logins would otherwise run
							// with Claude Desktop's identity.
							if p.sdk != nil && !isSubscriptionCredential(init.APIKeySource) {
								log.Printf("SDK session uses credential %q instead of the subscription login, stopping it", init.APIKeySource)
								p.kill()
								return cliLine{}, errSubscriptionLogin
							}
							debugLog("Session %s credential source: %q", init.SessionID, init.APIKeySource)
							p.initTools = init.Tools
							if init.SessionID != "" {
								p.sessionID = init.SessionID
							}
						}
					}
				}
				if debugMode && line.Type != "stream_event" {
					debugLog("CLI line: %s", truncate(string(raw), 300))
				}
				if line.Type == "control_request" {
					p.answerControl(line)
					continue
				}
				if line.Type == "control_response" && p.initResponse(line) {
					continue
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

// initResponse handles the reply to a run's initialize request and reports
// whether line was that reply. A rejected request is reported when the CLI
// exits (see exitError).
func (p *cliProcess) initResponse(line cliLine) bool {
	var r struct {
		Subtype   string `json:"subtype"`
		RequestID string `json:"request_id"`
		Error     string `json:"error"`
	}
	if json.Unmarshal(line.Response, &r) != nil || r.RequestID != runInitID {
		return false
	}
	if r.Subtype == "error" {
		p.initErr = r.Error
		if p.initErr == "" {
			p.initErr = "rejected"
		}
		debugLog("CLI rejected the initialize request: %s", p.initErr)
	}
	return true
}

// isSubscriptionCredential reports whether the API credential an SDK session
// reported in its init line is the Claude Code subscription login. An OAuth
// login reports "none"; "oauth" is a legacy value. API keys, apiKeyHelper and
// /login managed keys report something else.
func isSubscriptionCredential(apiKeySource string) bool {
	return apiKeySource == "none" || apiKeySource == "oauth"
}

// errSubscriptionLogin stops an SDK session that authenticates with an API
// key: the SDK backend runs with the subscription login and claude-desktop's
// identity, as the CLI backend does with the machine's login.
var errSubscriptionLogin = errors.New("the SDK backend needs the Claude Code subscription login; API key credentials are not accepted")

// wait waits for the process to exit (idempotent) and returns its error.
func (p *cliProcess) wait() error {
	p.once.Do(func() {
		if p.sdk != nil {
			p.waitErr = p.sdk.wait()
			io.WriteString(p.stderr, p.sdk.stderrText())
		} else {
			p.waitErr = p.cmd.Wait()
		}
		if p.afterExit != nil {
			p.afterExit()
		}
		p.cancel()
	})
	return p.waitErr
}

// limitTurn kills an SDK session whose reply takes longer than limit
// (CLITimeout), and returns what ends the watch. A CLI has its limit from the
// start; a session also waits for its client between turns, which must not
// count.
func (p *cliProcess) limitTurn(limit time.Duration) func() bool {
	if p.sdk == nil || limit <= 0 {
		return func() bool { return false }
	}
	return time.AfterFunc(limit, func() {
		p.expired.Store(true)
		p.kill()
	}).Stop
}

// silenceWatch kills a CLI that prints nothing before the API's reply starts.
type silenceWatch struct {
	timer *time.Timer // nil: no limit
	limit time.Duration
}

// watchSilence starts the watch. A CLI that finds nothing to answer sends no
// request and waits for input forever, and the client would wait with it. Once
// the reply has started the API keeps the stream alive, and the CLI times out
// a stalled one itself.
func (p *cliProcess) watchSilence(limit time.Duration) *silenceWatch {
	w := &silenceWatch{limit: limit}
	if limit > 0 {
		w.timer = time.AfterFunc(limit, func() {
			p.silent.Store(true)
			log.Printf("Claude CLI printed nothing for %s before a reply started, killing it", limit)
			p.kill()
		})
	}
	return w
}

// observe restarts the wait at a line of output (e.g. the CLI retrying an API
// call) and ends the watch at the first stream event.
func (w *silenceWatch) observe(line cliLine) {
	if w.timer != nil && w.timer.Stop() && line.Type != "stream_event" {
		w.timer.Reset(w.limit)
	}
}

func (w *silenceWatch) stop() {
	if w.timer != nil {
		w.timer.Stop()
	}
}

// stop terminates the CLI if it is still running and reaps it. The CLI is
// killed outright: a graceful exit could still send background requests.
func (p *cliProcess) stop() {
	p.kill()
	p.cancel()
	if p.stdin != nil {
		p.stdin.Close()
	}
	p.wait()
}

// kill sends SIGKILL to the CLI, without reaping it.
func (p *cliProcess) kill() {
	if p.sdk != nil {
		p.sdk.close()
		return
	}
	// Kill the CLI itself first: killing bwrap leaves it running, and the
	// SIGTERM of cancel lets it end the turn gracefully, which writes an
	// aborted tool result for a pending permission request to its transcript.
	var pid int64
	if p.childPID != nil {
		pid = p.childPID.Load()
	}
	if pid > 0 {
		if proc, err := os.FindProcess(int(pid)); err == nil {
			proc.Kill()
		}
	}
	if p.cmd.Process != nil {
		p.cmd.Process.Kill()
	}
}

// exitError describes why the CLI ended without a usable result.
func (p *cliProcess) exitError() *apiError {
	err := p.wait()
	if p.silent.Load() {
		return newAPIError(504, "timeout_error", "Claude CLI did not start a reply in time")
	}
	if p.expired.Load() || errors.Is(p.ctx.Err(), context.DeadlineExceeded) {
		return newAPIError(504, "timeout_error", "Claude CLI timed out")
	}
	// stderr and the exit status can name local paths and settings, so they
	// stay in the log. The initialize rejection is about the request's own
	// system prompt or schema, so the client gets it.
	detail := strings.TrimSpace(p.stderr.String())
	if detail == "" && err != nil {
		detail = err.Error()
	}
	if detail != "" {
		log.Printf("Claude CLI failed: %s", truncate(detail, 2000))
	}
	if p.initErr != "" {
		return newAPIError(500, "api_error", "initialize request: "+p.initErr)
	}
	if detail == "" {
		return newAPIError(500, "api_error", "Claude CLI exited without a result")
	}
	return newAPIError(500, "api_error", "Internal server error")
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
