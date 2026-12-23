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
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SDK backend (CC_BRIDGE_BACKEND=sdk). Claude Code is started by the official
// Claude Agent SDK instead of by the bridge: one Node process, the SDK host
// (sdk-host/host.mjs), runs an SDK session per conversation and passes the
// SDK's messages on. They are the CLI's stream-json lines, so everything
// after startCLI (relay, tool calls, errors, transcripts) is shared with the
// CLI backend. What differs:
//
//   - Sessions authenticate with ANTHROPIC_API_KEY, in a config directory of
//     the bridge process: no Claude login of this machine is ever used.
//   - Claude Code identifies itself as the SDK does by default (sdk-ts).
//   - A session stays alive across user turns (resident.go).
//   - The system prompt can be Claude Code's own, with the client's appended
//     (CC_BRIDGE_SYSTEM_PROMPT=claude_code).

const (
	backendCLI = "cli"
	backendSDK = "sdk"

	systemPromptClient     = "client"      // the client's system prompt only
	systemPromptClaudeCode = "claude_code" // Claude Code's own, the client's appended
)

// sdkHostStartTimeout bounds the wait for the host process to load the SDK.
const sdkHostStartTimeout = 30 * time.Second

// sdkBlockedEnv never reaches a session, not even through
// CC_BRIDGE_CLI_ENV_KEEP: other credentials, and the variables that say what
// Claude Code runs as and where it keeps its state.
var sdkBlockedEnv = map[string]bool{
	"ANTHROPIC_AUTH_TOKEN": true, "CLAUDE_CODE_OAUTH_TOKEN": true, "CLAUDE_CODE_OAUTH_REFRESH_TOKEN": true,
	"CLAUDE_CODE_ENTRYPOINT": true, "CLAUDE_CONFIG_DIR": true, "ANTHROPIC_API_KEY": true, "ANTHROPIC_BASE_URL": true,
}

// sdkBackend holds the SDK backend's settings and its host process.
type sdkBackend struct {
	Node         string // Node executable
	Script       string // sdk-host/host.mjs
	Executable   string // Claude Code executable ("": the one the SDK ships)
	APIKey       string
	BaseURL      string // "" for the API's own
	ConfigDir    string // CLAUDE_CONFIG_DIR of the sessions
	SystemPrompt string // systemPromptClient or systemPromptClaudeCode

	mu   sync.Mutex
	proc *sdkHostProc // nil until started, and after it died
}

// checkSDKKey refuses a credential the SDK backend must not use.
func checkSDKKey(key string) error {
	switch {
	case key == "":
		return errors.New("the SDK backend needs an Anthropic API key in ANTHROPIC_API_KEY")
	case strings.HasPrefix(key, "sk-ant-oat"), strings.HasPrefix(key, "sk-ant-ort"):
		return errors.New("ANTHROPIC_API_KEY holds a Claude login token; the SDK backend only takes an API key")
	}
	return nil
}

// sdkFromEnv returns the SDK backend's settings, or nil for the CLI backend.
func sdkFromEnv(backend, systemPrompt, sessionDir string) (*sdkBackend, error) {
	switch systemPrompt {
	case systemPromptClient, systemPromptClaudeCode:
	default:
		return nil, fmt.Errorf("unknown system prompt mode %q (use %s or %s)", systemPrompt, systemPromptClient, systemPromptClaudeCode)
	}
	switch backend {
	case backendCLI:
		if systemPrompt != systemPromptClient {
			return nil, fmt.Errorf("the system prompt mode %s needs the SDK backend (--backend sdk)", systemPrompt)
		}
		return nil, nil
	case backendSDK:
	default:
		return nil, fmt.Errorf("unknown backend %q (use %s or %s)", backend, backendCLI, backendSDK)
	}
	b := &sdkBackend{
		Node: getEnvOrDefault("CC_BRIDGE_NODE", "node"), Script: os.Getenv("CC_BRIDGE_SDK_HOST"),
		Executable: os.Getenv("CLAUDE_CLI_PATH"),
		APIKey:     strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY")), BaseURL: os.Getenv("ANTHROPIC_BASE_URL"),
		ConfigDir: filepath.Join(sessionDir, "claude"), SystemPrompt: systemPrompt,
	}
	if err := checkSDKKey(b.APIKey); err != nil {
		return nil, err
	}
	if b.Script == "" {
		b.Script = findSDKHost()
	}
	script, err := filepath.Abs(b.Script)
	if err == nil {
		_, err = os.Stat(script)
	}
	if err != nil {
		return nil, fmt.Errorf("SDK host script not found (run make sdk-host, or set CC_BRIDGE_SDK_HOST): %w", err)
	}
	b.Script = script
	return b, os.MkdirAll(b.ConfigDir, 0o700)
}

// findSDKHost looks for sdk-host/host.mjs next to the executable, in the
// directory above it (build/ccbridge in a checkout) and in the working
// directory.
func findSDKHost() string {
	rel := filepath.Join("sdk-host", "host.mjs")
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		for _, base := range []string{dir, filepath.Dir(dir)} {
			if p := filepath.Join(base, rel); fileExists(p) {
				return p
			}
		}
	}
	return rel
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// projectsDir is where Claude Code starts the transcripts of new sessions.
func (b *sdkBackend) projectsDir() string { return filepath.Join(b.ConfigDir, "projects") }

// sessionEnv is the whole environment of a session's Claude Code process.
func (b *sdkBackend) sessionEnv(cfg Config, extra []string) map[string]string {
	var keep []string
	for _, k := range cfg.EnvKeep {
		if !sdkBlockedEnv[strings.TrimSpace(k)] {
			keep = append(keep, k)
		}
	}
	env := map[string]string{}
	for _, kv := range append(cliBaseEnv(os.Environ(), keep), extra...) {
		if name, value, ok := strings.Cut(kv, "="); ok {
			env[name] = value
		}
	}
	env["CLAUDE_CONFIG_DIR"] = b.ConfigDir
	// Claude Code's own system prompt would ask the model to keep memory files
	// in a directory of this machine, with the client's Write tool.
	env["CLAUDE_CODE_DISABLE_AUTO_MEMORY"] = "1"
	env["ANTHROPIC_API_KEY"] = b.APIKey
	if b.BaseURL != "" {
		env["ANTHROPIC_BASE_URL"] = b.BaseURL
	}
	if cfg.CacheTTL != "" && cfg.CacheTTL != "auto" {
		env["CLAUDE_CODE_PROMPT_CACHE_TTL"] = cfg.CacheTTL
	}
	return env
}

// sdkSpec is a session as the host takes it (sessionOptions in host.mjs).
type sdkSpec struct {
	Model           string                 `json:"model,omitempty"`
	Cwd             string                 `json:"cwd"`
	Env             map[string]string      `json:"env"`
	Executable      string                 `json:"executable,omitempty"`
	System          string                 `json:"system"`
	SystemMode      string                 `json:"systemMode"`
	Effort          string                 `json:"effort,omitempty"`
	ThinkingDisplay string                 `json:"thinkingDisplay,omitempty"`
	Schema          map[string]interface{} `json:"schema,omitempty"`
	Resume          string                 `json:"resume,omitempty"`
	Persist         bool                   `json:"persist"`
	Tools           []mcpTool              `json:"tools,omitempty"`
	BuiltinTools    []string               `json:"builtinTools,omitempty"`
	Message         json.RawMessage        `json:"message,omitempty"`
}

func (b *sdkBackend) spec(cfg Config, spec runSpec) sdkSpec {
	return sdkSpec{
		Model: spec.Model, Cwd: cfg.WorkDir, Env: b.sessionEnv(cfg, cliEnv(spec)), Executable: b.Executable,
		// Claude Code adds its own x-anthropic-billing-header line.
		System:     strings.TrimSpace(strings.TrimPrefix(spec.System, relayMarker)),
		SystemMode: b.SystemPrompt, Effort: spec.Effort, ThinkingDisplay: spec.ThinkingDisplay,
		Schema: spec.Schema, Resume: spec.Resume, Persist: spec.Persist,
		Tools: spec.ClientTools, BuiltinTools: spec.BuiltinTools, Message: bytes.TrimSpace(spec.Stdin),
	}
}

// start opens a session for spec. Like startCLI, it is not tied to a request.
func (b *sdkBackend) start(cfg Config, spec runSpec) (*cliProcess, error) {
	p, err := b.open(context.Background(), cfg, "open", b.spec(cfg, spec))
	if err != nil {
		return nil, err
	}
	p.tools = spec.ClientTools
	return p, nil
}

// initialize opens a session that only reports Claude Code's initialize
// response (the models list). No model call is made.
func (b *sdkBackend) initialize(ctx context.Context, cfg Config) (*cliProcess, error) {
	return b.open(ctx, cfg, "init", b.spec(cfg, runSpec{}))
}

func (b *sdkBackend) open(ctx context.Context, cfg Config, op string, spec sdkSpec) (*cliProcess, error) {
	proc, err := b.host()
	if err != nil {
		log.Printf("SDK host unavailable: %v", err)
		return nil, newAPIError(500, "api_error", "Internal server error")
	}
	s, err := proc.open(op, spec)
	if err != nil {
		log.Printf("SDK host unavailable: %v", err)
		return nil, newAPIError(500, "api_error", "Internal server error")
	}
	ctx, cancel := context.WithCancel(ctx) // CLITimeout: see limitTurn
	context.AfterFunc(ctx, s.close)
	return &cliProcess{sdk: s, out: s, stderr: &tailBuffer{max: 8 * 1024}, cancel: cancel, ctx: ctx}, nil
}

// host returns the running host process, starting it if needed.
func (b *sdkBackend) host() (*sdkHostProc, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.proc != nil && !b.proc.dead() {
		return b.proc, nil
	}
	b.proc = nil
	proc, err := startSDKHost(b.Node, b.Script)
	if err != nil {
		return nil, err
	}
	b.proc = proc
	return proc, nil
}

// stop ends the host process and with it every session.
func (b *sdkBackend) stop() {
	if b == nil {
		return
	}
	b.mu.Lock()
	proc := b.proc
	b.proc = nil
	b.mu.Unlock()
	if proc != nil {
		proc.stop()
	}
}

// sdkHostProc is a running host process.
type sdkHostProc struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	writeMu sync.Mutex
	ready   chan struct{} // closed when the SDK is loaded
	exited  chan struct{} // closed when the process is gone

	mu       sync.Mutex
	sessions map[string]*sdkSession // nil once the process is gone
	seq      int
}

// hostEnv is the host's own environment. Sessions get theirs with the open
// command, so the host needs no credential.
func hostEnv() []string { return cliBaseEnv(os.Environ(), nil) }

func startSDKHost(node, script string) (*sdkHostProc, error) {
	cmd := exec.Command(node, script)
	cmd.Dir = filepath.Dir(script)
	cmd.Env = hostEnv()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting %s %s: %w", node, script, err)
	}
	h := &sdkHostProc{cmd: cmd, stdin: stdin, ready: make(chan struct{}), exited: make(chan struct{}), sessions: map[string]*sdkSession{}}
	logged := make(chan struct{})
	go func() {
		defer close(logged)
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			log.Printf("SDK host: %s", truncate(sc.Text(), 1000))
		}
		io.Copy(io.Discard, stderr) // after a line too long for the scanner
	}()
	go h.read(stdout, logged)
	select {
	case <-h.ready:
		return h, nil
	case <-h.exited:
		return nil, errors.New("the SDK host exited while starting")
	case <-time.After(sdkHostStartTimeout):
		h.stop()
		return nil, fmt.Errorf("the SDK host did not start within %s", sdkHostStartTimeout)
	}
}

// read hands the host's messages to their sessions until the host exits.
func (h *sdkHostProc) read(stdout io.Reader, logged <-chan struct{}) {
	r := bufio.NewReaderSize(stdout, 256*1024)
	for {
		raw, err := r.ReadBytes('\n')
		if raw = bytes.TrimSpace(raw); len(raw) > 0 {
			var m struct {
				Ready  bool            `json:"ready"`
				ID     string          `json:"id"`
				Line   json.RawMessage `json:"line"`
				Closed bool            `json:"closed"`
				Error  string          `json:"error"`
				Stderr string          `json:"stderr"`
			}
			if jerr := json.Unmarshal(raw, &m); jerr != nil {
				log.Printf("SDK host: unreadable message: %s", truncate(string(raw), 200))
			} else if m.Ready {
				close(h.ready)
			} else if s := h.session(m.ID, m.Closed); s != nil {
				if len(m.Line) > 0 {
					s.push(m.Line)
				}
				if m.Closed {
					s.finish(firstNonEmpty(m.Error, "the session ended"), m.Stderr)
				}
			}
		}
		if err != nil {
			break
		}
	}
	<-logged
	err := h.cmd.Wait()
	h.mu.Lock()
	sessions := h.sessions
	h.sessions = nil
	h.mu.Unlock()
	if len(sessions) > 0 {
		log.Printf("SDK host exited (%v) with %d sessions", err, len(sessions))
	}
	for _, s := range sessions {
		s.finish("the SDK host exited", "")
	}
	close(h.exited)
}

func (h *sdkHostProc) session(id string, remove bool) *sdkSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[id]
	if remove {
		delete(h.sessions, id)
	}
	return s
}

func (h *sdkHostProc) dead() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions == nil
}

func (h *sdkHostProc) open(op string, spec sdkSpec) (*sdkSession, error) {
	h.mu.Lock()
	if h.sessions == nil {
		h.mu.Unlock()
		return nil, errors.New("the SDK host exited")
	}
	h.seq++
	s := &sdkSession{id: strconv.Itoa(h.seq), host: h, done: make(chan struct{})}
	s.cond = sync.NewCond(&s.mu)
	h.sessions[s.id] = s
	h.mu.Unlock()
	if err := h.write(map[string]interface{}{"op": op, "id": s.id, "spec": spec}); err != nil {
		h.session(s.id, true)
		return nil, err
	}
	return s, nil
}

func (h *sdkHostProc) write(command map[string]interface{}) error {
	line, err := json.Marshal(command)
	if err != nil {
		return err
	}
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	_, err = h.stdin.Write(append(line, '\n'))
	return err
}

// stop ends the host. It kills its Claude Code processes when its stdin
// closes.
func (h *sdkHostProc) stop() {
	h.stdin.Close()
	select {
	case <-h.exited:
	case <-time.After(5 * time.Second):
		h.cmd.Process.Kill()
		<-h.exited
	}
}

// sdkSession is one SDK session in the host. It queues the session's output
// so that a slow client never holds up the other sessions.
type sdkSession struct {
	id   string
	host *sdkHostProc
	done chan struct{} // closed when the session ended

	mu     sync.Mutex
	cond   *sync.Cond
	lines  [][]byte
	ended  bool
	reason string // why it ended
	stderr string
}

func (s *sdkSession) push(line []byte) {
	s.mu.Lock()
	s.lines = append(s.lines, line)
	s.mu.Unlock()
	s.cond.Signal()
}

func (s *sdkSession) finish(reason, stderr string) {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	s.ended, s.reason, s.stderr = true, reason, stderr
	s.mu.Unlock()
	s.cond.Broadcast()
	close(s.done)
}

// ReadBytes returns the session's next line, like bufio.Reader (cliProcess
// reads both). Lines queued before the session ended are still returned.
func (s *sdkSession) ReadBytes(byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.lines) == 0 && !s.ended {
		s.cond.Wait()
	}
	if len(s.lines) == 0 {
		return nil, io.EOF
	}
	line := s.lines[0]
	s.lines = s.lines[1:]
	return line, nil
}

// pending removes and returns the lines queued so far.
func (s *sdkSession) pending() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	lines := s.lines
	s.lines = nil
	return lines
}

// close kills the session's Claude Code process.
func (s *sdkSession) close() {
	select {
	case <-s.done:
	default:
		s.host.write(map[string]interface{}{"op": "close", "id": s.id})
	}
}

// wait returns why the session ended, waiting for it.
func (s *sdkSession) wait() error {
	select {
	case <-s.done:
	case <-time.After(10 * time.Second):
		return errors.New("the session did not end")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return errors.New(s.reason)
}

// stderrText is the end of Claude Code's stderr, once the session ended.
func (s *sdkSession) stderrText() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stderr
}

// say sends the next user message (a stream-json line) to the session.
func (s *sdkSession) say(message []byte) error {
	return s.host.write(map[string]interface{}{"op": "user", "id": s.id, "message": json.RawMessage(bytes.TrimSpace(message))})
}

// deliver hands over the client's tool results.
func (s *sdkSession) deliver(results map[string]map[string]interface{}) error {
	select {
	case <-s.done:
		return io.ErrClosedPipe
	default:
	}
	return s.host.write(map[string]interface{}{"op": "results", "id": s.id, "results": results})
}
