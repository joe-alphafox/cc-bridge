package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeCLI wires the server to testdata/fake-claude.sh replaying fixture.
type fakeCLI struct {
	t       *testing.T
	srv     *httptest.Server
	logFile string
	stdin   string
	envFile string
	session string
	envAll  string
	init    string
	server  *server
}

func newFakeCLI(t *testing.T, fixture string, cfgMods ...func(*Config)) *fakeCLI {
	t.Helper()
	script, err := filepath.Abs("testdata/fake-claude.sh")
	if err != nil {
		t.Fatal(err)
	}
	fixturePath, _ := filepath.Abs(filepath.Join("testdata", fixture))
	dir := t.TempDir()
	f := &fakeCLI{
		t:       t,
		logFile: filepath.Join(dir, "args.log"),
		stdin:   filepath.Join(dir, "stdin.jsonl"),
		envFile: filepath.Join(dir, "env.txt"),
		session: filepath.Join(dir, "session.jsonl"),
		envAll:  filepath.Join(dir, "envall.txt"),
		init:    filepath.Join(dir, "init.json"),
	}
	t.Setenv("FAKE_CLI_FIXTURE", fixturePath)
	t.Setenv("FAKE_CLI_LOG", f.logFile)
	t.Setenv("FAKE_CLI_STDIN", f.stdin)
	t.Setenv("FAKE_CLI_ENV", f.envFile)
	t.Setenv("FAKE_CLI_SESSION", f.session)
	t.Setenv("FAKE_CLI_ENVALL", f.envAll)
	t.Setenv("FAKE_CLI_INIT", f.init)

	cfg := Config{CLIPath: script, WorkDir: t.TempDir(), SessionDir: t.TempDir(), MaxConcurrency: 2, ModelMode: "passthrough"}
	for _, m := range cfgMods {
		m(&cfg)
	}
	f.server = newServer(cfg)
	f.srv = httptest.NewServer(f.server.routes())
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeCLI) post(body string, headers ...string) *http.Response {
	f.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+"/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatalf("request failed: %v", err)
	}
	f.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func (f *fakeCLI) calls() []string {
	data, _ := os.ReadFile(f.logFile)
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// stdinContent returns the user turn's content blocks (legacy mode).
func (f *fakeCLI) stdinContent() []interface{} {
	f.t.Helper()
	return f.stdinMessage()["message"].(map[string]interface{})["content"].([]interface{})
}

// sessionEntries returns the session file the CLI was asked to resume.
func (f *fakeCLI) sessionEntries() []map[string]interface{} {
	f.t.Helper()
	data, err := os.ReadFile(f.session)
	if err != nil {
		f.t.Fatalf("session file not recorded: %v", err)
	}
	var out []map[string]interface{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var e map[string]interface{}
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			f.t.Fatalf("bad session line: %v\n%s", err, line)
		}
		out = append(out, e)
	}
	return out
}

// sessionContent returns the role and content of each message of the
// conversation the last run was given: the session file it resumed, if any,
// then the user message sent on stdin, if any.
func (f *fakeCLI) sessionContent() ([]string, [][]interface{}) {
	f.t.Helper()
	var roles []string
	var contents [][]interface{}
	if _, err := os.Stat(f.session); err == nil {
		for _, e := range f.sessionEntries() {
			msg := e["message"].(map[string]interface{})
			roles = append(roles, msg["role"].(string))
			contents = append(contents, msg["content"].([]interface{}))
		}
	}
	if _, err := os.Stat(f.stdin); err == nil {
		msg := f.stdinMessage()["message"].(map[string]interface{})
		roles = append(roles, msg["role"].(string))
		contents = append(contents, msg["content"].([]interface{}))
	}
	if len(roles) == 0 {
		f.t.Fatal("the CLI was given no conversation")
	}
	return roles, contents
}

// initRequest returns the request of the last run's initialize control
// request.
func (f *fakeCLI) initRequest() map[string]interface{} {
	f.t.Helper()
	data, err := os.ReadFile(f.init)
	if err != nil {
		f.t.Fatalf("initialize request not recorded: %v", err)
	}
	var line struct {
		Type      string                 `json:"type"`
		RequestID string                 `json:"request_id"`
		Request   map[string]interface{} `json:"request"`
	}
	if err := json.Unmarshal(data, &line); err != nil || line.Type != "control_request" || line.RequestID != runInitID || line.Request["subtype"] != "initialize" {
		f.t.Fatalf("bad initialize request (%v): %s", err, data)
	}
	return line.Request
}

// system returns the system prompt the last run was given.
func (f *fakeCLI) system() string {
	f.t.Helper()
	parts, _ := f.initRequest()["systemPrompt"].([]interface{})
	if len(parts) != 1 {
		f.t.Fatalf("want the system prompt as one string, got %v", f.initRequest()["systemPrompt"])
	}
	s, _ := parts[0].(string)
	return s
}

// argValue returns the value following flag in a recorded CLI call.
func argValue(call, flag string) string {
	i := strings.Index(call, flag+" ")
	if i < 0 {
		return ""
	}
	rest := call[i+len(flag)+1:]
	if j := strings.Index(rest, " --"); j >= 0 {
		return rest[:j]
	}
	return rest
}

func (f *fakeCLI) stdinMessage() map[string]interface{} {
	data, err := os.ReadFile(f.stdin)
	if err != nil {
		f.t.Fatalf("stdin not recorded: %v", err)
	}
	var m map[string]interface{}
	if err := json.Unmarshal(data, &m); err != nil {
		f.t.Fatalf("stdin is not one JSON line: %v\n%s", err, data)
	}
	return m
}

func decodeMessage(t *testing.T, resp *http.Response) AnthropicResponse {
	t.Helper()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	var msg AnthropicResponse
	if err := json.NewDecoder(resp.Body).Decode(&msg); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return msg
}

type sseEvent struct {
	name string
	data map[string]interface{}
}

func readSSE(t *testing.T, resp *http.Response) []sseEvent {
	t.Helper()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("content-type = %q, body = %s", ct, body)
	}
	var events []sseEvent
	var name string
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			var d map[string]interface{}
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &d); err != nil {
				t.Fatalf("bad SSE data %q: %v", line, err)
			}
			events = append(events, sseEvent{name, d})
		}
	}
	return events
}

func jsonEqual(a, b string) bool {
	var x, y interface{}
	if json.Unmarshal([]byte(a), &x) != nil || json.Unmarshal([]byte(b), &y) != nil {
		return false
	}
	xb, _ := json.Marshal(x)
	yb, _ := json.Marshal(y)
	return string(xb) == string(yb)
}

func eventNames(events []sseEvent) []string {
	var names []string
	for _, e := range events {
		names = append(names, e.name)
	}
	return names
}

func TestMessages_NonStreamingText(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl")
	msg := decodeMessage(t, f.post(`{"model":"claude-haiku-5-5","max_tokens":100,"system":"Be terse.","messages":[{"role":"user","content":"Say hi"}]}`))

	if len(msg.Content) != 1 || msg.Content[0].Type != "text" || msg.Content[0].Text != "Hello there, friend!" {
		t.Errorf("content = %+v", msg.Content)
	}
	if msg.StopReason != "end_turn" {
		t.Errorf("stop_reason = %q", msg.StopReason)
	}
	if msg.Model != "claude-haiku-5-5" || !strings.HasPrefix(msg.ID, "msg_") {
		t.Errorf("model/id = %q / %q", msg.Model, msg.ID)
	}
	if msg.Usage.CacheCreationInputTokens != 881 || msg.Usage.OutputTokens != 10 {
		t.Errorf("usage = %+v", msg.Usage)
	}

	args := f.calls()[0]
	for _, want := range []string{"--input-format stream-json", "--include-partial-messages", "--await-initialize",
		"--strict-mcp-config", "--safe-mode", "--disable-slash-commands", "--permission-mode dontAsk", "--model claude-haiku-5-5"} {
		if !strings.Contains(args, want) {
			t.Errorf("CLI args missing %q: %s", want, args)
		}
	}
	for _, bad := range []string{"--dangerously-skip-permissions", "bypassPermissions", "--append-system-prompt", "--add-dir"} {
		if strings.Contains(args, bad) {
			t.Errorf("CLI args must not contain %q: %s", bad, args)
		}
	}
	if env, _ := os.ReadFile(f.envFile); string(env) != "100" {
		t.Errorf("CLAUDE_CODE_MAX_OUTPUT_TOKENS = %q, want 100", env)
	}
	// A one-message conversation is a new session: no session file, the
	// message on stdin.
	if strings.Contains(args, "--resume") || strings.Contains(args, "--system-prompt") {
		t.Errorf("native mode: want neither --resume nor --system-prompt for a first message: %s", args)
	}
	if sys := f.system(); sys != withRelayNotice("Be terse.") {
		t.Errorf("system prompt = %q", sys)
	}
	if _, ok := f.initRequest()["jsonSchema"]; ok {
		t.Error("no schema requested, none expected in the initialize request")
	}
	roles, contents := f.sessionContent()
	if len(roles) != 1 || roles[0] != "user" || contents[0][0].(map[string]interface{})["text"] != "Say hi" {
		t.Errorf("session = %v %v", roles, contents)
	}
	if note, _ := contents[0][len(contents[0])-1].(map[string]interface{})["text"].(string); !strings.Contains(note, "Relay note") {
		t.Errorf("final user message must end with the host note: %v", contents[0])
	}
	env, _ := os.ReadFile(f.envAll)
	if !strings.Contains(string(env), "ENABLE_TOOL_SEARCH=false") {
		t.Errorf("env missing ENABLE_TOOL_SEARCH=false: %s", env)
	}
	if strings.Contains(string(env), "CLAUDE_CODE_RESUME_INTERRUPTED_TURN") {
		t.Errorf("a message sent on stdin needs no resumed turn: %s", env)
	}
	if strings.Contains(string(env), "CLAUDE_AGENT_SDK_MCP_NO_PREFIX") {
		t.Errorf("no client tools, no MCP env expected: %s", env)
	}
}

func TestMessages_StreamingRelaysEvents(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl")
	events := readSSE(t, f.post(`{"model":"haiku","stream":true,"messages":[{"role":"user","content":"Say hi"}]}`))

	names := eventNames(events)
	if names[0] != "message_start" || names[len(names)-1] != "message_stop" || names[len(names)-2] != "message_delta" {
		t.Errorf("event order = %v", names)
	}
	var text strings.Builder
	for _, e := range events {
		if e.name == "content_block_delta" {
			text.WriteString(e.data["delta"].(map[string]interface{})["text"].(string))
		}
	}
	if text.String() != "Hello there, friend!" {
		t.Errorf("streamed text = %q", text.String())
	}
	if n := strings.Count(strings.Join(names, ","), "content_block_delta"); n != 3 {
		t.Errorf("expected the 3 upstream deltas to be relayed as-is, got %d", n)
	}
}

func TestMessages_MaxTokensStopsCLI(t *testing.T) {
	f := newFakeCLI(t, "maxtokens.jsonl")
	t.Setenv("FAKE_CLI_HANG", "1") // the CLI would keep going; we must stop it

	start := time.Now()
	msg := decodeMessage(t, f.post(`{"model":"haiku","max_tokens":20,"messages":[{"role":"user","content":"Count to 200"}]}`))
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("request took %v; CLI was not stopped after the first message", elapsed)
	}
	if msg.StopReason != "max_tokens" {
		t.Errorf("stop_reason = %q, want max_tokens", msg.StopReason)
	}
	if len(msg.Content) != 1 || msg.Content[0].Type != "text" || !strings.HasPrefix(msg.Content[0].Text, "1 2 3") {
		t.Errorf("content = %+v", msg.Content)
	}
}

func TestMessages_StructuredOutput(t *testing.T) {
	f := newFakeCLI(t, "schema.jsonl")
	body := `{"model":"haiku","messages":[{"role":"user","content":"A city in France"}],
		"output_config":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"city":{"type":"string"}}}}}}`
	msg := decodeMessage(t, f.post(body))
	if len(msg.Content) != 1 || !jsonEqual(msg.Content[0].Text, `{"city":"Paris"}`) {
		t.Errorf("content = %+v", msg.Content)
	}
	if msg.StopReason != "end_turn" {
		t.Errorf("stop_reason = %q", msg.StopReason)
	}
	if schema, _ := f.initRequest()["jsonSchema"].(map[string]interface{}); schema["type"] != "object" || strings.Contains(f.calls()[0], "--json-schema") {
		t.Errorf("want the schema in the initialize request only: %v / %s", f.initRequest(), f.calls()[0])
	}
}

func TestMessages_StructuredOutputStreaming(t *testing.T) {
	f := newFakeCLI(t, "schema.jsonl")
	body := `{"model":"haiku","stream":true,"messages":[{"role":"user","content":"A city"}],
		"output_format":{"type":"json_schema","schema":{"type":"object"}}}`
	events := readSSE(t, f.post(body))
	var text string
	for _, e := range events {
		if e.name == "content_block_delta" {
			text += e.data["delta"].(map[string]interface{})["text"].(string)
		}
	}
	if !jsonEqual(text, `{"city":"Paris"}`) {
		t.Errorf("streamed text = %q (events %v)", text, eventNames(events))
	}
}

func TestMessages_ForcedToolChoice(t *testing.T) {
	f := newFakeCLI(t, "tool_any.jsonl")
	body := `{"model":"haiku","messages":[{"role":"user","content":"Weather in Paris?"}],
		"tools":[{"name":"get_weather","input_schema":{"type":"object","properties":{"location":{"type":"string"}}}}],
		"tool_choice":{"type":"any"}}`
	msg := decodeMessage(t, f.post(body))
	if msg.StopReason != "tool_use" || len(msg.Content) != 1 || msg.Content[0].Type != "tool_use" {
		t.Fatalf("response = %+v", msg)
	}
	if msg.Content[0].Name != "get_weather" || msg.Content[0].Input.(map[string]interface{})["location"] != "Paris" {
		t.Errorf("tool call = %+v", msg.Content[0])
	}
	args := f.calls()[0]
	if schema, _ := json.Marshal(f.initRequest()["jsonSchema"]); !strings.Contains(string(schema), "get_weather") || !strings.Contains(f.system(), "get_weather") {
		t.Errorf("initialize request = %v", f.initRequest())
	}
	if strings.Contains(args, "--tools Bash") || strings.Contains(args, "Read") {
		t.Errorf("client tools must not map to real CLI tools: %s", args)
	}
}

func emulateTools(c *Config) { c.ToolMode = "emulate" }

func TestMessages_ToolCallStreaming(t *testing.T) {
	f := newFakeCLI(t, "tool_auto.jsonl", emulateTools)
	body := `{"model":"haiku","stream":true,"messages":[{"role":"user","content":"Weather?"}],
		"tools":[{"name":"get_weather","input_schema":{"type":"object"}}]}`
	events := readSSE(t, f.post(body))

	var sawToolStart, sawJSON bool
	var stop string
	for _, e := range events {
		switch e.name {
		case "content_block_start":
			cb := e.data["content_block"].(map[string]interface{})
			if cb["type"] == "text" {
				t.Errorf("raw JSON text block leaked to the client")
			}
			sawToolStart = cb["type"] == "tool_use" && cb["name"] == "get_weather"
		case "content_block_delta":
			sawJSON = e.data["delta"].(map[string]interface{})["type"] == "input_json_delta"
		case "message_delta":
			stop = e.data["delta"].(map[string]interface{})["stop_reason"].(string)
		}
	}
	if !sawToolStart || !sawJSON || stop != "tool_use" {
		t.Errorf("tool streaming wrong: start=%v json=%v stop=%q events=%v", sawToolStart, sawJSON, stop, eventNames(events))
	}
}

func TestMessages_ToolsWithTextReplyStreamsLive(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl")
	body := `{"model":"haiku","stream":true,"messages":[{"role":"user","content":"Hi"}],
		"tools":[{"name":"get_weather","input_schema":{"type":"object"}}]}`
	events := readSSE(t, f.post(body))
	if n := strings.Count(strings.Join(eventNames(events), ","), "content_block_delta"); n != 3 {
		t.Errorf("plain-text reply should be relayed delta by delta, got %d deltas", n)
	}
}

func TestMessages_RetiredModelFallsBackToAlias(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl")
	bad, _ := filepath.Abs("testdata/badmodel.jsonl")
	t.Setenv("FAKE_CLI_BAD_MODEL", "claude-3-5-haiku-20241022")
	t.Setenv("FAKE_CLI_BAD_FIXTURE", bad)

	msg := decodeMessage(t, f.post(`{"model":"claude-3-5-haiku-20241022","messages":[{"role":"user","content":"hi"}]}`))
	if msg.Content[0].Text != "Hello there, friend!" {
		t.Errorf("content = %+v", msg.Content)
	}
	calls := f.calls()
	if len(calls) != 2 || !strings.Contains(calls[1], "--model haiku") {
		t.Errorf("expected retry with alias, calls = %q", calls)
	}
}

func TestMessages_UnknownModelReturns404(t *testing.T) {
	f := newFakeCLI(t, "badmodel.jsonl")
	resp := f.post(`{"model":"claude-nonexistent-9","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var e ErrorResponse
	json.NewDecoder(resp.Body).Decode(&e)
	if e.Error.Type != "not_found_error" || !strings.Contains(e.Error.Message, "claude-nonexistent-9") {
		t.Errorf("error = %+v", e)
	}
}

// A name that is no Claude model gets the Messages API's 404 without running
// the CLI, instead of an answer from a model the client never asked for.
func TestMessages_NonClaudeModelReturns404WithoutRunningTheCLI(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl")
	resp := f.post(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`)
	var e ErrorResponse
	json.NewDecoder(resp.Body).Decode(&e)
	if resp.StatusCode != http.StatusNotFound || e.Error.Type != "not_found_error" || e.Error.Message != "model: gpt-4o" {
		t.Fatalf("status %d, error %+v", resp.StatusCode, e)
	}
	if calls := f.calls(); len(calls) != 1 || calls[0] != "" {
		t.Errorf("the CLI ran: %q", calls)
	}
}

// The context-1m beta selects the CLI's 1M-context model, for the fallback
// alias too.
func TestMessages_Context1MBetaSelectsThe1MModel(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl")
	decodeMessage(t, f.post(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hi"}]}`,
		"anthropic-beta", "interleaved-thinking-2025-05-14, context-1m-2025-08-07"))
	decodeMessage(t, f.post(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hi"}]}`))
	calls := f.calls()
	if len(calls) != 2 || !strings.Contains(calls[0], "--model claude-sonnet-5-5[1m] ") || strings.Contains(calls[1], "[1m]") {
		t.Errorf("calls = %q", calls)
	}
	if got := with1MContext("sonnet"); got != "sonnet[1m]" {
		t.Errorf("fallback alias = %q", got)
	}
	if got := with1MContext("claude-sonnet-5-5[1M]"); got != "claude-sonnet-5-5[1M]" {
		t.Errorf("already 1M = %q", got)
	}
}

// count_tokens answers with a local estimate and never runs the CLI, which
// could only count by sending the request to the model.
func TestCountTokens(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl")
	count := func(body string) (int, *http.Response) {
		req, _ := http.NewRequest(http.MethodPost, f.srv.URL+"/v1/messages/count_tokens", strings.NewReader(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct {
			InputTokens int `json:"input_tokens"`
		}
		json.NewDecoder(resp.Body).Decode(&out)
		return out.InputTokens, resp
	}
	short, resp := count(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusOK || short < 1 || short > 10 {
		t.Fatalf("status %d, short = %d", resp.StatusCode, short)
	}
	long, _ := count(`{"model":"claude-sonnet-5-5","system":"` + strings.Repeat("word ", 400) + `","messages":[{"role":"user","content":"hi"}]}`)
	if long < 400 || long > 700 {
		t.Errorf("2000 characters of English = %d tokens, want about 500", long)
	}
	cjk, _ := count(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"` + strings.Repeat("你好", 100) + `"}]}`)
	if cjk < 200 || cjk > 220 {
		t.Errorf("200 CJK characters = %d tokens, want about 200", cjk)
	}
	image, _ := count(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + strings.Repeat("A", 100000) + `"}}]}]}`)
	if image < imageTokenEstimate || image > imageTokenEstimate+20 {
		t.Errorf("one image = %d tokens, want about %d", image, imageTokenEstimate)
	}
	if _, resp := count(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`); resp.StatusCode != http.StatusNotFound {
		t.Errorf("non-Claude model: status %d", resp.StatusCode)
	}
	if _, resp := count(`{"model":"claude-sonnet-5-5"}`); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("missing messages: status %d", resp.StatusCode)
	}
	if calls := f.calls(); len(calls) != 1 || calls[0] != "" {
		t.Errorf("the CLI ran: %q", calls)
	}
}

// Any other path answers with the Messages API's JSON 404, not Go's text.
func TestUnknownPathReturnsJSON404(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl")
	resp, err := http.Post(f.srv.URL+"/v1/complete", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var e ErrorResponse
	json.NewDecoder(resp.Body).Decode(&e)
	if resp.StatusCode != http.StatusNotFound || e.Type != "error" || e.Error.Type != "not_found_error" || !strings.HasPrefix(e.RequestID, "req_") {
		t.Errorf("status %d, body %+v", resp.StatusCode, e)
	}
}

func TestMessages_ThinkingFilteredUnlessRequested(t *testing.T) {
	f := newFakeCLI(t, "thinking.jsonl")
	msg := decodeMessage(t, f.post(`{"model":"sonnet","messages":[{"role":"user","content":"Is 391 prime?"}]}`))
	for _, b := range msg.Content {
		if b.Type == "thinking" {
			t.Errorf("thinking block returned without being requested")
		}
	}
	if len(msg.Content) != 1 || !strings.Contains(msg.Content[0].Text, "17") {
		t.Errorf("content = %+v", msg.Content)
	}

	msg = decodeMessage(t, f.post(`{"model":"sonnet","thinking":{"type":"enabled","budget_tokens":10000},"messages":[{"role":"user","content":"Is 391 prime?"}]}`))
	if len(msg.Content) != 2 || msg.Content[0].Type != "thinking" || msg.Content[0].Signature != "sig_test" || msg.Content[1].Type != "text" {
		t.Errorf("content = %+v", msg.Content)
	}
	if !strings.Contains(f.calls()[1], "--effort medium") {
		t.Errorf("thinking budget not mapped to --effort: %s", f.calls()[1])
	}
	if strings.Contains(f.calls()[1], "--thinking-display") {
		t.Errorf("no display requested, none passed: %s", f.calls()[1])
	}

	decodeMessage(t, f.post(`{"model":"sonnet","thinking":{"type":"adaptive","display":"summarized"},"messages":[{"role":"user","content":"Is 391 prime?"}]}`))
	if !strings.Contains(f.calls()[2], "--thinking-display summarized") {
		t.Errorf("display not passed to the CLI: %s", f.calls()[2])
	}
}

func TestMessages_MultiTurnWithImage(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl")
	body := `{"model":"haiku","system":[{"type":"text","text":"Part one."},{"type":"text","text":"Part two.","cache_control":{"type":"ephemeral"}}],
		"messages":[
		{"role":"user","content":"Remember the number 7."},
		{"role":"assistant","content":"OK."},
		{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="},"cache_control":{"type":"ephemeral"}},{"type":"text","text":"What is in the image?"}]}]}`
	decodeMessage(t, f.post(body))

	roles, contents := f.sessionContent()
	if strings.Join(roles, ",") != "user,assistant,user" || len(contents[2]) != 3 {
		t.Fatalf("session = %v %v", roles, contents)
	}
	if contents[0][0].(map[string]interface{})["text"] != "Remember the number 7." || contents[1][0].(map[string]interface{})["text"] != "OK." {
		t.Errorf("history = %v", contents)
	}
	img := contents[2][0].(map[string]interface{})
	if img["type"] != "image" || img["cache_control"] != nil {
		t.Errorf("image block = %v", img)
	}
	// The history is the session file; the new message goes on stdin.
	entries := f.sessionEntries()
	if len(entries) != 2 || entries[0]["parentUuid"] != nil || entries[1]["parentUuid"] != entries[0]["uuid"] {
		t.Errorf("session entries are not chained: %v", entries)
	}
	if !strings.Contains(f.calls()[0], "--resume ") {
		t.Errorf("history not resumed: %s", f.calls()[0])
	}
	if env, _ := os.ReadFile(f.envAll); strings.Contains(string(env), "CLAUDE_CODE_RESUME_INTERRUPTED_TURN") {
		t.Errorf("a message sent on stdin needs no resumed turn: %s", env)
	}
	if !strings.Contains(f.system(), "Part one.\n\nPart two.") {
		t.Errorf("system array not flattened: %q", f.system())
	}
}

func TestMessages_CLIFailure(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl")
	t.Setenv("FAKE_CLI_FIXTURE", "/dev/null")
	resp := f.post(`{"model":"haiku","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("status = %d", resp.StatusCode)
	}
	resp = f.post(`{"model":"haiku","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusInternalServerError || resp.Header.Get("Content-Type") != "application/json" {
		t.Errorf("streaming error before output should be a plain HTTP error, got %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
}

func silenceLimit(d time.Duration) func(*Config) {
	return func(c *Config) { c.SilenceTimeout = d }
}

// A CLI that starts, sends no request and waits must not hold the client.
func TestMessages_SilentCLIIsKilled(t *testing.T) {
	const question = `"model":"haiku","messages":[{"role":"user","content":"hi"}]`
	for name, body := range map[string]string{
		"plain":      `{` + question + `}`,
		"stream":     `{"stream":true,` + question + `}`,
		"web search": `{` + question + `,"tools":[{"type":"web_search_20250305","name":"web_search"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeCLI(t, "text.jsonl", silenceLimit(500*time.Millisecond))
			fixture := filepath.Join(t.TempDir(), "init.jsonl")
			os.WriteFile(fixture, []byte(`{"type":"system","subtype":"init","model":"claude-haiku-5-5"}`+"\n"), 0o600)
			t.Setenv("FAKE_CLI_FIXTURE", fixture)
			t.Setenv("FAKE_CLI_HANG", "1") // for 30 s
			start := time.Now()
			resp := f.post(body)
			data, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusGatewayTimeout || !strings.Contains(string(data), `"timeout_error"`) {
				t.Errorf("status = %d, body = %s", resp.StatusCode, data)
			}
			if d := time.Since(start); d > 10*time.Second {
				t.Errorf("answered after %s", d)
			}
		})
	}
}

// A reply that has started may pause for longer than the limit.
func TestMessages_StartedReplyMayPause(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl", silenceLimit(500*time.Millisecond))
	fixture := filepath.Join(t.TempDir(), "started.jsonl")
	os.WriteFile(fixture, []byte(`{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_1","model":"claude-haiku-5-5","usage":{"input_tokens":3}}}}`+"\n"), 0o600)
	t.Setenv("FAKE_CLI_FIXTURE", fixture)
	t.Setenv("FAKE_CLI_HANG", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, f.srv.URL+"/v1/messages", strings.NewReader(`{"model":"haiku","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(string(data), "message_start") {
		t.Errorf("the stream ended before the client gave up: err = %v, body = %s", err, data)
	}
}

// Output such as the CLI's API retries extends the wait.
func TestWatchSilence_OutputExtendsTheWait(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &cliProcess{cmd: cmd}
	watch := p.watchSilence(time.Second)
	defer watch.stop()
	for i := 0; i < 15; i++ {
		time.Sleep(100 * time.Millisecond)
		watch.observe(cliLine{Type: "system", Subtype: "api_retry"})
	}
	if p.silent.Load() {
		t.Fatal("killed while it was printing")
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		cmd.Process.Kill()
		t.Fatal("not killed after going silent")
	}
	if !p.silent.Load() {
		t.Error("the kill was not recorded")
	}
}

func TestMessages_Auth(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl", func(c *Config) { c.APIKey = "secret" })
	body := `{"model":"haiku","messages":[{"role":"user","content":"hi"}]}`
	if resp := f.post(body); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("no key: status = %d", resp.StatusCode)
	}
	if resp := f.post(body, "x-api-key", "wrong"); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("wrong key: status = %d", resp.StatusCode)
	}
	if resp := f.post(body, "x-api-key", "secret"); resp.StatusCode != http.StatusOK {
		t.Errorf("x-api-key: status = %d", resp.StatusCode)
	}
	if resp := f.post(body, "Authorization", "Bearer secret"); resp.StatusCode != http.StatusOK {
		t.Errorf("bearer: status = %d", resp.StatusCode)
	}
	health, _ := http.Get(f.srv.URL + "/health")
	if health.StatusCode != http.StatusOK {
		t.Errorf("health should not require auth")
	}
}

func TestMessages_BadRequests(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl")
	cases := map[string]string{
		"invalid json":    `{invalid`,
		"missing model":   `{"messages":[{"role":"user","content":"hi"}]}`,
		"missing msgs":    `{"model":"haiku"}`,
		"empty msgs":      `{"model":"haiku","messages":[]}`,
		"bad role":        `{"model":"haiku","messages":[{"role":"system","content":"hi"}]}`,
		"empty content":   `{"model":"haiku","messages":[{"role":"user","content":""}]}`,
		"image no source": `{"model":"haiku","messages":[{"role":"user","content":[{"type":"image"}]}]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			resp := f.post(body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("status = %d", resp.StatusCode)
			}
			var e ErrorResponse
			json.NewDecoder(resp.Body).Decode(&e)
			if e.Type != "error" || e.Error.Type != "invalid_request_error" {
				t.Errorf("error = %+v", e)
			}
		})
	}

	req, _ := http.NewRequest(http.MethodGet, f.srv.URL+"/v1/messages", nil)
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET status = %d", resp.StatusCode)
	}
	if _, err := os.Stat(f.logFile); err == nil {
		t.Errorf("CLI must not run for invalid requests")
	}
}

func TestHandleHealth(t *testing.T) {
	s := newServer(Config{})
	health := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleHealth(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
		return rec
	}
	if rec := health(); rec.Code != http.StatusOK || rec.Body.String() != "OK" {
		t.Errorf("health before self-check = %d %q", rec.Code, rec.Body.String())
	}
	s.setCheck(checkResult{OK: false, Error: "CLI gone", CheckedAt: time.Now()})
	if rec := health(); rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "CLI gone") {
		t.Errorf("health after failed check = %d %q (details belong on /stats)", rec.Code, rec.Body.String())
	}
	s.setCheck(checkResult{OK: true, CheckedAt: time.Now()})
	if rec := health(); rec.Code != http.StatusOK {
		t.Errorf("health after recovery = %d", rec.Code)
	}
}

func TestLoggingMiddleware_CapturesStatusAndFlushes(t *testing.T) {
	h := loggingMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := w.(http.Flusher); !ok {
			t.Error("wrapped writer must implement http.Flusher")
		}
		w.WriteHeader(http.StatusTeapot)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusTeapot {
		t.Errorf("status = %d", rec.Code)
	}
}

func TestMessages_NativeClientToolCall(t *testing.T) {
	for _, forced := range []bool{false, true} {
		f := newFakeCLI(t, "native_tool.jsonl")
		t.Setenv("FAKE_CLI_HANG", "1")
		choice := ""
		if forced {
			choice = `,"tool_choice":{"type":"any"}`
		}
		body := `{"model":"haiku","messages":[{"role":"user","content":"Weather in Tokyo?"}],
			"tools":[{"name":"get_weather","input_schema":{"type":"object"}}]` + choice + `}`
		msg := decodeMessage(t, f.post(body))
		if msg.StopReason != "tool_use" || len(msg.Content) != 1 {
			t.Fatalf("forced=%v: response = %+v", forced, msg)
		}
		b := msg.Content[0]
		if b.Type != "tool_use" || b.Name != "get_weather" || b.Input.(map[string]interface{})["location"] != "Tokyo" || b.ID != "toolu_01Upstream" {
			t.Errorf("forced=%v: tool block = %+v", forced, b)
		}
	}

	f := newFakeCLI(t, "native_tool.jsonl")
	events := readSSE(t, f.post(`{"model":"haiku","stream":true,"messages":[{"role":"user","content":"Weather?"}],
		"tools":[{"name":"get_weather","input_schema":{"type":"object"}}]}`))
	var partial, stop string
	for _, e := range events {
		switch e.name {
		case "content_block_delta":
			partial += e.data["delta"].(map[string]interface{})["partial_json"].(string)
		case "message_delta":
			stop = e.data["delta"].(map[string]interface{})["stop_reason"].(string)
		}
	}
	if !jsonEqual(partial, `{"location":"Tokyo"}`) || stop != "tool_use" {
		t.Errorf("stream: partial=%q stop=%q events=%v", partial, stop, eventNames(events))
	}
}

func TestMessages_StructuredOutputAfterPlainTextReply(t *testing.T) {
	// The model first answers in text; the CLI then enforces the schema and
	// the model calls StructuredOutput. Only the structured output counts.
	f := newFakeCLI(t, "schema_retry.jsonl")
	body := `{"model":"haiku","messages":[{"role":"user","content":"A city"}],
		"output_config":{"format":{"type":"json_schema","schema":{"type":"object"}}}}`
	msg := decodeMessage(t, f.post(body))
	if len(msg.Content) != 1 || !jsonEqual(msg.Content[0].Text, `{"city":"Paris"}`) {
		t.Errorf("content = %+v", msg.Content)
	}
	if msg.Usage.OutputTokens <= 24 {
		t.Errorf("usage should cover both API calls: %+v", msg.Usage)
	}
}

func (f *fakeCLI) get(path string, headers ...string) *http.Response {
	f.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, f.srv.URL+path, nil)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatalf("request failed: %v", err)
	}
	f.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

type modelList struct {
	Data    []ModelInfo `json:"data"`
	HasMore bool        `json:"has_more"`
	FirstID *string     `json:"first_id"`
	LastID  *string     `json:"last_id"`
}

func decodeModels(t *testing.T, resp *http.Response) modelList {
	t.Helper()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	var l modelList
	if err := json.NewDecoder(resp.Body).Decode(&l); err != nil {
		t.Fatal(err)
	}
	return l
}

func TestModels_List(t *testing.T) {
	f := newFakeCLI(t, "models.jsonl")
	l := decodeModels(t, f.get("/v1/models?limit=100"))

	var ids []string
	for _, m := range l.Data {
		ids = append(ids, m.ID)
		if m.Type != "model" || m.DisplayName == "" || m.CreatedAt == "" {
			t.Errorf("incomplete model object: %+v", m)
		}
		if _, err := time.Parse(time.RFC3339, m.CreatedAt); err != nil {
			t.Errorf("created_at %q is not RFC 3339", m.CreatedAt)
		}
	}
	want := []string{"claude-opus-5-5", "claude-fable-5-2", "claude-sonnet-5-5", "claude-haiku-5-5"}
	if len(ids) < len(want) || strings.Join(ids[:len(want)], ",") != strings.Join(want, ",") {
		t.Errorf("ids = %v", ids)
	}
	if len(ids) != 13 || l.HasMore {
		t.Errorf("expected 13 unique models without more pages, got %d (has_more %v)", len(ids), l.HasMore)
	}
	opus := l.Data[0]
	if opus.DisplayName != "Opus 5.5" || strings.Join(opus.Aliases, ",") != "default,opus" || len(opus.SupportedEffortLevels) == 0 {
		t.Errorf("opus entry = %+v", opus)
	}
	for _, m := range l.Data {
		if m.ID == "claude-haiku-4-5-20251001" && m.CreatedAt != "2025-10-01T00:00:00Z" {
			t.Errorf("dated id created_at = %q", m.CreatedAt)
		}
	}
	if *l.FirstID != "claude-opus-5-5" || *l.LastID != ids[len(ids)-1] {
		t.Errorf("first/last = %v/%v", *l.FirstID, *l.LastID)
	}

	// Cached: a second request does not start the CLI again.
	decodeModels(t, f.get("/v1/models"))
	if n := len(f.calls()); n != 1 {
		t.Errorf("CLI started %d times, want 1 (cache)", n)
	}
	if args := f.calls()[0]; strings.Contains(args, "--model") || !strings.Contains(args, "--safe-mode") {
		t.Errorf("args = %s", args)
	}
	if !strings.Contains(string(mustRead(t, f.stdin)), `"subtype":"initialize"`) {
		t.Errorf("initialize request not sent")
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestModels_Pagination(t *testing.T) {
	f := newFakeCLI(t, "models.jsonl")
	p1 := decodeModels(t, f.get("/v1/models?limit=5"))
	if len(p1.Data) != 5 || !p1.HasMore {
		t.Fatalf("page 1 = %d items, has_more %v", len(p1.Data), p1.HasMore)
	}
	p2 := decodeModels(t, f.get("/v1/models?limit=5&after_id="+*p1.LastID))
	if p2.Data[0].ID == p1.Data[4].ID || !p2.HasMore {
		t.Errorf("page 2 = %+v", p2)
	}
	back := decodeModels(t, f.get("/v1/models?limit=5&before_id="+*p2.FirstID))
	if *back.FirstID != *p1.FirstID || back.HasMore {
		t.Errorf("before_id page = %+v", back)
	}
	for _, q := range []string{"limit=0", "limit=abc", "after_id=nope", "after_id=a&before_id=b"} {
		if resp := f.get("/v1/models?" + q); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status = %d", q, resp.StatusCode)
		}
	}
}

func TestModels_GetByIDOrAlias(t *testing.T) {
	f := newFakeCLI(t, "models.jsonl")
	for path, want := range map[string]string{
		"/v1/models/claude-fable-5-2": "claude-fable-5-2",
		"/v1/models/haiku":            "claude-haiku-5-5",
		"/v1/models/default":          "claude-opus-5-5",
		"/models/sonnet":              "claude-sonnet-5-5",
	} {
		var m ModelInfo
		resp := f.get(path)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d", path, resp.StatusCode)
		}
		json.NewDecoder(resp.Body).Decode(&m)
		if m.ID != want {
			t.Errorf("%s -> %q, want %q", path, m.ID, want)
		}
	}
	resp := f.get("/v1/models/claude-nope")
	var e ErrorResponse
	json.NewDecoder(resp.Body).Decode(&e)
	if resp.StatusCode != http.StatusNotFound || e.Error.Type != "not_found_error" {
		t.Errorf("unknown model: %d %+v", resp.StatusCode, e)
	}
}

func TestModels_AuthAndErrors(t *testing.T) {
	f := newFakeCLI(t, "models_error.jsonl", func(c *Config) { c.APIKey = "secret" })
	if resp := f.get("/v1/models"); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("no key: status = %d", resp.StatusCode)
	}
	resp := f.get("/v1/models", "x-api-key", "secret")
	var e ErrorResponse
	json.NewDecoder(resp.Body).Decode(&e)
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(e.Error.Message, "not logged in") {
		t.Errorf("CLI error: %d %+v", resp.StatusCode, e)
	}
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+"/v1/models", nil)
	req.Header.Set("x-api-key", "secret")
	if r, _ := http.DefaultClient.Do(req); r.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d", r.StatusCode)
	}
}

func TestMessages_DuplicateToolNamesFallsBackToLegacy(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			// One slot: the native run must give it back before the legacy run.
			f := newFakeCLI(t, "text.jsonl", func(c *Config) { c.MaxConcurrency = 1 })
			dup, _ := filepath.Abs("testdata/dupnames.jsonl")
			t.Setenv("FAKE_CLI_MCP_FIXTURE", dup)

			body := fmt.Sprintf(`{"model":"haiku","stream":%v,"messages":[{"role":"user","content":"Hi"}],
				"tools":[{"name":"get_weather","input_schema":{"type":"object"}}]}`, stream)
			resp := f.post(body)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d", resp.StatusCode)
			}
			if stream {
				events := readSSE(t, resp)
				if names := strings.Join(eventNames(events), ","); strings.Contains(names, "error") || !strings.Contains(names, "message_stop") {
					t.Errorf("events = %s", names)
				}
			} else if msg := decodeMessage(t, resp); msg.Content[0].Text != "Hello there, friend!" {
				t.Errorf("content = %+v", msg.Content)
			}
			calls := f.calls()
			if len(calls) != 2 || !strings.Contains(calls[0], "--mcp-config") || strings.Contains(calls[1], "--mcp-config") {
				t.Fatalf("expected a native run, then a legacy run without client tools: %q", calls)
			}
			init, _ := os.ReadFile(f.init)
			if !strings.Contains(string(init), "get_weather") {
				t.Errorf("legacy run should describe the client tools in its system prompt: %s", init)
			}
		})
	}
}

func TestMessages_DuplicateToolNamesInLegacyModeIsReturned(t *testing.T) {
	// A forced tool_choice already runs in legacy mode: no second attempt.
	f := newFakeCLI(t, "dupnames.jsonl")
	resp := f.post(`{"model":"haiku","messages":[{"role":"user","content":"Hi"}],
		"tools":[{"name":"get_weather","input_schema":{"type":"object"}}],"tool_choice":{"type":"any"}}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if calls := f.calls(); len(calls) != 1 {
		t.Errorf("calls = %q", calls)
	}
}
