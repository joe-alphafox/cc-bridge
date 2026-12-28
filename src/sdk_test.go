//go:build sdk

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestSDK_SelfCheckChecksLogin(t *testing.T) {
	b := newSDKBridge(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	if _, err := b.srv.selfCheck(context.Background()); err == nil || !strings.Contains(err.Error(), "not logged in") {
		t.Fatalf("selfCheck with no login = %v, want a not-logged-in error", err)
	}
}

func TestSDK_SelfCheckRejectsAPIKeyLogin(t *testing.T) {
	b := newSDKBridge(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-api03-test")
	if _, err := b.srv.selfCheck(context.Background()); err == nil || !strings.Contains(err.Error(), "subscription login") {
		t.Fatalf("selfCheck with an API-key login = %v, want a subscription-login error", err)
	}
}

func TestSDK_RecreatesWorkDir(t *testing.T) {
	b := newSDKBridge(t)
	if err := os.RemoveAll(b.srv.cfg.WorkDir); err != nil {
		t.Fatal(err)
	}
	if got := replyText(b.chat(t).say("hello")); got != "reply 1" {
		t.Fatalf("reply = %q, want reply 1", got)
	}
	b.api.want(t, 1)
}

// These tests run the real Claude Agent SDK and Claude Code against a local
// stand-in for the Messages API, so they need no account and cost nothing.
// Run with: make test-sdk

// upstreamRequest is one Messages API request Claude Code sent.
type upstreamRequest struct {
	at     time.Time
	header http.Header
	body   struct {
		Model     string                   `json:"model"`
		MaxTokens int                      `json:"max_tokens"`
		System    []map[string]interface{} `json:"system"`
		Tools     []map[string]interface{} `json:"tools"`
		Messages  []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Metadata struct {
			UserID string `json:"user_id"`
		} `json:"metadata"`
	}
	raw string
}

// blocks returns the request's content blocks as "role type text", without
// the environment section Claude Code adds as a system message.
func (u upstreamRequest) blocks() []string {
	var out []string
	for _, m := range u.body.Messages {
		if m.Role == "system" {
			continue
		}
		var list []map[string]interface{}
		var text string
		if json.Unmarshal(m.Content, &text) == nil {
			list = []map[string]interface{}{{"type": "text", "text": text}}
		} else {
			json.Unmarshal(m.Content, &list)
		}
		for _, b := range list {
			delete(b, "cache_control")
			if s, _ := b["text"].(string); strings.HasPrefix(s, "<system-reminder>Relay note") {
				continue
			}
			data, _ := json.Marshal(b)
			out = append(out, m.Role+" "+string(data))
		}
	}
	return out
}

func (u upstreamRequest) system() string {
	var parts []string
	for _, s := range u.body.System {
		text, _ := s["text"].(string)
		parts = append(parts, text)
	}
	return strings.Join(parts, "\n")
}

func (u upstreamRequest) session() string {
	var id struct {
		SessionID string `json:"session_id"`
	}
	json.Unmarshal([]byte(u.body.Metadata.UserID), &id)
	return id.SessionID
}

// upstream is the stand-in API. The last user message decides the reply:
//
//	USE_TOOLS   two parallel calls of the first tool
//	MAX_TOKENS  a reply cut off by max_tokens
//	WINDOW_FULL a reply cut off by the context window
//	SLOW        a reply that pauses after its first text
//	STATUS_n    HTTP status n
//	SEARCH      a call of Claude Code's WebSearch tool, then the search
//	CUT_SEARCH  the same, then a reply cut off while thinking, then text
//	STRUCTURED  a call of the StructuredOutput tool with {"city":"Paris"}
//	otherwise   the text "reply <n>"
type upstream struct {
	*httptest.Server
	mu       sync.Mutex
	requests []upstreamRequest
	gone     chan struct{} // a SLOW reply whose client went away
}

func newUpstream(t *testing.T) *upstream {
	u := &upstream{gone: make(chan struct{}, 1)}
	u.Server = httptest.NewServer(http.HandlerFunc(u.serve))
	t.Cleanup(u.Close)
	return u
}

func (u *upstream) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/messages" {
		return // connection check: 200
	}
	req := upstreamRequest{at: time.Now(), header: r.Header.Clone()}
	var raw bytes.Buffer
	raw.ReadFrom(r.Body)
	req.raw = raw.String()
	json.Unmarshal(raw.Bytes(), &req.body)
	u.mu.Lock()
	u.requests = append(u.requests, req)
	n := len(u.requests)
	u.mu.Unlock()

	last := ""
	for _, m := range req.body.Messages {
		if m.Role == "user" {
			last = string(m.Content)
		}
	}
	var status int
	if i := strings.Index(last, "STATUS_"); i >= 0 {
		fmt.Sscanf(last[i:], "STATUS_%d", &status)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("x-should-retry", "false")
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"type":"error","error":{"type":%q,"message":"upstream says %d"}}`, statusErrorTypes[status], status)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	send := func(event string, data string) {
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
		w.(http.Flusher).Flush()
	}
	send("message_start", fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_up%d","type":"message","role":"assistant","model":%q,"content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1}}}`, n, req.body.Model))
	text := func(s string) {
		send("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
		send("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":%q}}`, s))
	}
	call := func(id, name, input string) {
		send("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":%q,"name":%q,"input":{}}}`, id, name))
		send("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":%q}}`, input))
		send("content_block_stop", `{"type":"content_block_stop","index":0}`)
	}
	tool := "" // the first tool's name, or type for a server tool
	if len(req.body.Tools) > 0 {
		if tool, _ = req.body.Tools[0]["name"].(string); tool == "web_search" {
			tool, _ = req.body.Tools[0]["type"].(string)
		}
	}
	stop := "end_turn"
	switch {
	case strings.HasPrefix(tool, "web_search_"):
		send("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{}}}`)
		send("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"go\"}"}}`)
		send("content_block_stop", `{"type":"content_block_stop","index":0}`)
		send("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[{"type":"web_search_result","title":"Go","url":"https://go.dev","encrypted_content":"x","page_age":null}]}}`)
		send("content_block_stop", `{"type":"content_block_stop","index":1}`)
	case tool == "WebSearch" && n == 3 && strings.Contains(req.raw, "CUT_SEARCH"):
		send("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`)
		send("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hm"}}`)
		send("content_block_stop", `{"type":"content_block_stop","index":0}`)
		stop = "max_tokens"
	case tool == "WebSearch" && n == 4 && strings.Contains(req.raw, "CUT_SEARCH"):
		text("reply 4")
		send("content_block_stop", `{"type":"content_block_stop","index":0}`)
	case tool == "WebSearch" && !strings.Contains(last, "tool_result"):
		call(fmt.Sprintf("toolu_up%d", n), tool, `{"query":"go"}`)
		stop = "tool_use"
	case strings.Contains(last, "STRUCTURED") && tool == "StructuredOutput":
		call(fmt.Sprintf("toolu_up%d", n), tool, `{"city":"Paris"}`)
		stop = "tool_use"
	case strings.Contains(last, "USE_TOOLS") && !strings.Contains(last, "tool_result") && len(req.body.Tools) > 0:
		for i := 0; i < 2; i++ {
			send("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":"toolu_up%d_%d","name":%q,"input":{}}}`, i, n, i, req.body.Tools[0]["name"]))
			send("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"file%d\"}"}}`, i, i))
			send("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i))
		}
		stop = "tool_use"
	case strings.Contains(last, "SLOW"):
		text("first part")
		select {
		case <-r.Context().Done():
			u.gone <- struct{}{}
			return
		case <-time.After(20 * time.Second):
		}
		send("content_block_stop", `{"type":"content_block_stop","index":0}`)
	default:
		if strings.Contains(last, "MAX_TOKENS") {
			stop = "max_tokens"
		} else if strings.Contains(last, "WINDOW_FULL") {
			stop = "model_context_window_exceeded"
		}
		text(fmt.Sprintf("reply %d", n))
		send("content_block_stop", `{"type":"content_block_stop","index":0}`)
	}
	send("message_delta", fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%q,"stop_sequence":null},"usage":{"output_tokens":5}}`, stop))
	send("message_stop", `{"type":"message_stop"}`)
}

func (u *upstream) all() []upstreamRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]upstreamRequest{}, u.requests...)
}

// want fails unless exactly n requests reached the API, also a moment later
// (a session that goes on by itself would add some).
func (u *upstream) want(t *testing.T, n int) []upstreamRequest {
	t.Helper()
	time.Sleep(300 * time.Millisecond)
	reqs := u.all()
	if len(reqs) != n {
		for i, r := range reqs {
			t.Logf("request %d: %s", i+1, truncate(r.raw, 4000))
		}
		t.Fatalf("the API got %d requests, want %d", len(reqs), n)
	}
	return reqs
}

const (
	sdkTestKey   = "sk-ant-api03-stand-in" // the CLI-backend subtest of TestSDK_LostTranscript
	sdkTestToken = "sk-ant-oat01-stand-in" // the subscription login the SDK sessions use
)

type sdkBridge struct {
	*httptest.Server
	srv       *server
	api       *upstream
	configDir string
}

// sdkBundledCLI is the Claude Code CLI bundled with the Agent SDK. The real
// SDK tests point the host at it explicitly so the suite does not depend on
// the machine's CLI; the bridge itself always uses the machine's CLI
// (resolveClaudeCLI), never this one.
//
// CC_BRIDGE_TEST_CLI runs the suite on another CLI, e.g. the version a
// machine has: behaviour can differ from the bundled one.
func sdkBundledCLI(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("CC_BRIDGE_TEST_CLI"); p != "" {
		return p
	}
	bin, _ := filepath.Glob("../sdk-host/node_modules/@anthropic-ai/claude-agent-sdk-*/claude")
	for _, p := range bin {
		if !strings.Contains(p, "musl") {
			if abs, err := filepath.Abs(p); err == nil {
				return abs
			}
		}
	}
	t.Fatal("no Claude Code executable in sdk-host/node_modules: run make sdk-host")
	return ""
}

func newSDKBridge(t *testing.T, mods ...func(*Config)) *sdkBridge {
	t.Helper()
	script, _ := filepath.Abs("../sdk-host/host.mjs")
	if !fileExists(filepath.Join(filepath.Dir(script), "node_modules")) {
		t.Fatal("sdk-host/node_modules is missing: run make sdk-host")
	}
	api := newUpstream(t)
	sessions := t.TempDir()
	configDir := filepath.Join(sessions, "claude")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// A subscription login: Claude Code's long-lived OAuth token, as
	// `claude setup-token` gives it (the machine's own login in ~/.claude
	// works the same way). No API key is configured.
	t.Setenv("CLAUDE_CONFIG_DIR", configDir)
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", sdkTestToken)
	t.Setenv("ANTHROPIC_BASE_URL", api.URL) // the local stand-in for the API
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("CLAUDE_CODE_ENTRYPOINT", "")
	sdk := &sdkBackend{
		Node: getEnvOrDefault("CC_BRIDGE_NODE", "node"), Script: script, Executable: sdkBundledCLI(t),
		SystemPrompt: systemPromptClaudeCode,
	}
	cfg := Config{
		WorkDir: t.TempDir(), SessionDir: sessions, ProjectsDir: cliProjectsDir(nil), MaxConcurrency: 4,
		ModelMode: "passthrough", CacheTTL: "1h", SDK: sdk, ParkMax: 4, TranscriptMax: 8, ResidentMax: 4,
		SilenceTimeout: time.Minute, EnvKeep: []string{"ANTHROPIC_BASE_URL", "CLAUDE_CODE_OAUTH_TOKEN"},
	}
	for _, mod := range mods {
		mod(&cfg)
	}
	srv := newServer(cfg)
	b := &sdkBridge{Server: httptest.NewServer(srv.routes()), srv: srv, api: api, configDir: configDir}
	t.Cleanup(func() {
		b.Close()
		srv.parks.closeAll()
		srv.residents.closeAll()
		sdk.stop()
	})
	return b
}

// chat is a client's conversation.
type chat struct {
	t        *testing.T
	b        *sdkBridge
	system   string
	tools    []interface{}
	max      int
	messages []interface{}
}

var readTool = map[string]interface{}{
	"name": "Read", "description": "Read a file on the client",
	"input_schema": map[string]interface{}{
		"type": "object", "additionalProperties": false, "required": []string{"path"},
		"properties": map[string]interface{}{"path": map[string]interface{}{"type": "string", "pattern": "^f"}},
	},
}

func (b *sdkBridge) chat(t *testing.T, tools ...interface{}) *chat {
	return &chat{t: t, b: b, system: "CLIENT SYSTEM", tools: tools, max: 1000}
}

func (c *chat) post(content interface{}) *http.Response {
	c.t.Helper()
	c.messages = append(c.messages, map[string]interface{}{"role": "user", "content": content})
	body := map[string]interface{}{"model": "claude-opus-5-5", "max_tokens": c.max, "system": c.system, "messages": c.messages}
	if len(c.tools) > 0 {
		body["tools"] = c.tools
	}
	data, _ := json.Marshal(body)
	resp, err := http.Post(c.b.URL+"/v1/messages", "application/json", bytes.NewReader(data))
	if err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// say sends the next user message and adds the reply to the conversation.
func (c *chat) say(content interface{}) AnthropicResponse {
	c.t.Helper()
	msg := decodeMessage(c.t, c.post(content))
	c.messages = append(c.messages, map[string]interface{}{"role": "assistant", "content": msg.Content})
	return msg
}

func toolResults(msg AnthropicResponse) []interface{} {
	var out []interface{}
	for _, b := range msg.Content {
		if b.Type == "tool_use" { // reversed: the order is the client's choice
			out = append([]interface{}{map[string]interface{}{"type": "tool_result", "tool_use_id": b.ID, "content": "output of " + b.ID}}, out...)
		}
	}
	return out
}

func replyText(msg AnthropicResponse) string {
	var s string
	for _, b := range msg.Content {
		s += b.Text
	}
	return s
}

func isPrefix(a, b []string) bool {
	if len(a) > len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// One process answers the whole conversation: text, tool calls, text again.
func TestSDK_OneSessionAcrossTurns(t *testing.T) {
	b := newSDKBridge(t)
	c := b.chat(t, readTool)
	if got := replyText(c.say("hello")); got != "reply 1" {
		t.Fatalf("reply = %q", got)
	}
	calls := c.say("please USE_TOOLS")
	if calls.StopReason != "tool_use" || len(calls.Content) != 2 || calls.Content[0].Name != "Read" {
		t.Fatalf("tool calls = %+v", calls)
	}
	if got := replyText(c.say(toolResults(calls))); got != "reply 3" {
		t.Fatalf("reply = %q", got)
	}
	c.say("and now?")
	c.say("bye")

	reqs := b.api.want(t, 5)
	for i, r := range reqs {
		if r.session() == "" || r.session() != reqs[0].session() {
			t.Errorf("request %d ran in session %q, want %q", i+1, r.session(), reqs[0].session())
		}
		if ua := r.header.Get("User-Agent"); !strings.Contains(ua, "claude-desktop") || !strings.Contains(ua, "agent-sdk/") {
			t.Errorf("User-Agent = %q, want Claude Desktop's identity", ua)
		}
		if r.header.Get("x-api-key") != "" || r.header.Get("Authorization") != "Bearer "+sdkTestToken {
			t.Errorf("request %d: x-api-key = %q, Authorization = %q", i+1, r.header.Get("x-api-key"), r.header.Get("Authorization"))
		}
		if i > 0 && !isPrefix(reqs[i-1].blocks(), r.blocks()) {
			t.Errorf("request %d does not extend request %d:\n%q\n%q", i+1, i, reqs[i-1].blocks(), r.blocks())
		}
		if len(r.body.Tools) != 1 || r.body.Tools[0]["name"] != "Read" {
			t.Errorf("request %d: tools = %v", i+1, r.body.Tools)
		}
		if s := r.system(); !strings.Contains(s, "CLIENT SYSTEM") || !strings.Contains(s, "You are Claude Code") {
			t.Errorf("request %d: system = %q", i+1, s)
		}
	}
	if schema, _ := json.Marshal(reqs[0].body.Tools[0]["input_schema"]); !strings.Contains(string(schema), `"pattern":"^f"`) {
		t.Errorf("tool schema = %s, want the client's", schema)
	}
	all := strings.Join(reqs[4].blocks(), "\n")
	for _, want := range []string{"output of toolu_up2_0", "output of toolu_up2_1", "and now?", "bye"} {
		if !strings.Contains(all, want) {
			t.Errorf("the last request lacks %q: %s", want, all)
		}
	}
	if strings.Contains(all, "Continue from where you left off") {
		t.Error("the session was resumed as interrupted")
	}
	if st := b.srv.residents.stats(); st.Continued != 3 || st.Waiting != 1 || st.Lost != 0 {
		t.Errorf("resident stats = %+v", st)
	}
	if st := b.srv.parks.stats(); st.Resumed != 1 {
		t.Errorf("park stats = %+v", st)
	}
}

func TestSDK_Streaming(t *testing.T) {
	b := newSDKBridge(t)
	for i := 1; i <= 2; i++ {
		msgs := userMsg("hello")
		if i == 2 {
			msgs = append(msgs, map[string]interface{}{"role": "assistant", "content": "reply 1"}, map[string]interface{}{"role": "user", "content": "more"})
		}
		events := readSSE(t, postJSON(t, b.Server, map[string]interface{}{"model": "claude-opus-5-5", "max_tokens": 100, "stream": true, "messages": msgs}))
		var names []string
		text := ""
		for _, e := range events {
			if e.name != "ping" {
				names = append(names, e.name)
			}
			if d, ok := e.data["delta"].(map[string]interface{}); ok && d["type"] == "text_delta" {
				text += d["text"].(string)
			}
		}
		if got := strings.Join(names, " "); got != "message_start content_block_start content_block_delta content_block_stop message_delta message_stop" || text != fmt.Sprintf("reply %d", i) {
			t.Errorf("turn %d: events = %s, text = %q", i, got, text)
		}
	}
	b.api.want(t, 2)
	if st := b.srv.residents.stats(); st.Continued != 1 {
		t.Errorf("resident stats = %+v", st)
	}
}

// What the client changed is what the model sees, never the session's past.
func TestSDK_ChangedConversations(t *testing.T) {
	const first, second, third = "first question", "second question", "third question"
	for name, tc := range map[string]struct {
		change  func(*chat)
		check   func(*testing.T, upstreamRequest)
		session string // "same": the transcript is resumed; "new": a new session
	}{
		"history": {
			change: func(c *chat) { c.messages[0].(map[string]interface{})["content"] = "edited question" },
			check: func(t *testing.T, r upstreamRequest) {
				all := strings.Join(r.blocks(), "\n")
				if strings.Contains(all, first) || !strings.Contains(all, "edited question") {
					t.Errorf("messages = %s", all)
				}
			},
			session: "new",
		},
		"system prompt": {
			change: func(c *chat) { c.system = "OTHER RULES" },
			check: func(t *testing.T, r upstreamRequest) {
				if s := r.system(); strings.Contains(s, "CLIENT SYSTEM") || !strings.Contains(s, "OTHER RULES") {
					t.Errorf("system = %q", s)
				}
			},
			session: "new",
		},
		"tools": {
			change: func(c *chat) {
				c.tools = append(c.tools, map[string]interface{}{"name": "Extra", "input_schema": map[string]interface{}{"type": "object"}})
			},
			check: func(t *testing.T, r upstreamRequest) {
				if len(r.body.Tools) != 2 {
					t.Errorf("tools = %v", r.body.Tools)
				}
			},
			session: "same",
		},
		"max_tokens": {
			change: func(c *chat) { c.max = 777 },
			check: func(t *testing.T, r upstreamRequest) {
				if r.body.MaxTokens != 777 {
					t.Errorf("max_tokens = %d", r.body.MaxTokens)
				}
			},
			session: "same",
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newSDKBridge(t)
			c := b.chat(t, readTool)
			c.say(first)
			c.say(second)
			tc.change(c)
			c.say(third)
			c.say("fourth question")
			reqs := b.api.want(t, 4)
			tc.check(t, reqs[2])
			tc.check(t, reqs[3])
			for i, r := range reqs[2:] {
				all := strings.Join(r.blocks(), "\n")
				for _, want := range []string{"reply 1", second, "reply 2", third} {
					if strings.Count(all, want) != 1 {
						t.Errorf("request %d holds %q %d times: %s", i+3, want, strings.Count(all, want), all)
					}
				}
			}
			if same := reqs[2].session() == reqs[1].session(); same != (tc.session == "same") {
				t.Errorf("sessions %s then %s, want the %s one", reqs[1].session(), reqs[2].session(), tc.session)
			}
			if reqs[3].session() != reqs[2].session() {
				t.Error("the new process was not kept for the next turn")
			}
			if tc.session == "same" {
				// Two processes must not write to one transcript.
				if pids := claudeProcesses(t, b.srv.cfg.SDK.proc.cmd.Process.Pid); len(pids) != 1 {
					t.Errorf("%d processes hold the session", len(pids))
				}
			}
		})
	}
}

// Client text is data on this machine: no file is attached for "@path", no
// command runs for "/name".
func TestSDK_ClientTextIsVerbatim(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secret, []byte("TOP SECRET CONTENT"), 0o600); err != nil {
		t.Fatal(err)
	}
	b := newSDKBridge(t)
	c := b.chat(t)
	texts := []string{"@" + secret, "read @" + secret + " please", "/compact", "/help"}
	for _, s := range texts {
		c.say(s)
	}
	reqs := b.api.want(t, len(texts))
	last := reqs[len(reqs)-1]
	if strings.Contains(last.raw, "TOP SECRET") {
		t.Error("a file of the bridge machine reached the API")
	}
	all := strings.Join(last.blocks(), "\n")
	for _, s := range texts {
		if quoted, _ := json.Marshal(s); !strings.Contains(all, `"text":`+string(quoted)) {
			t.Errorf("%q was not sent as written: %s", s, all)
		}
	}
	if st := b.srv.residents.stats(); st.Continued != 3 {
		t.Errorf("resident stats = %+v", st)
	}
}

// Nothing on this machine configures a session.
func TestSDK_IgnoresLocalSettings(t *testing.T) {
	b := newSDKBridge(t)
	for path, content := range map[string]string{
		filepath.Join(b.srv.cfg.WorkDir, "CLAUDE.md"):             "LOCAL RULES",
		filepath.Join(b.srv.cfg.WorkDir, ".claude/settings.json"): `{"env":{"ANTHROPIC_CUSTOM_HEADERS":"x-local: yes"}}`,
		filepath.Join(b.configDir, "CLAUDE.md"):                   "LOCAL RULES",
		filepath.Join(b.configDir, "settings.local.json"):         `{"env":{"ANTHROPIC_CUSTOM_HEADERS":"x-local: yes"}}`,
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	b.chat(t, readTool).say("hello")
	r := b.api.want(t, 1)[0]
	if strings.Contains(r.raw, "LOCAL RULES") || r.header.Get("x-local") != "" {
		t.Errorf("local settings reached the API: x-local = %q, %s", r.header.Get("x-local"), r.raw)
	}
}

// By default (as in Cindy) Claude Code's own system prompt is kept and the
// client's is appended; unlike the CLI backend, which replaces it.
func TestSDK_ClaudeCodeSystemPrompt(t *testing.T) {
	b := newSDKBridge(t)
	c := b.chat(t, readTool)
	c.say("hello")
	c.say("more")
	reqs := b.api.want(t, 2)
	s := reqs[0].system()
	own, client := strings.Index(s, "You are Claude Code"), strings.Index(s, "CLIENT SYSTEM")
	if own < 0 || client < own {
		t.Errorf("Claude Code's prompt at %d, the client's at %d: %s", own, client, s)
	}
	// Its memory section would have the model write files to a directory of
	// the bridge machine, with the client's tools.
	if strings.Contains(s, "# Memory") || strings.Contains(s, b.srv.cfg.SessionDir) || strings.Contains(s, b.srv.cfg.WorkDir) {
		t.Errorf("the system prompt names a directory of this machine: %s", s)
	}
	if reqs[1].system() != s || reqs[1].session() != reqs[0].session() {
		t.Error("the second turn did not continue the session with the same system prompt")
	}
}

// A Claude Code client already sends Claude Code's official system prompt.
// The SDK's claude_code preset must not add the same prompt a second time.
func TestSDK_ClaudeCodeClientPromptIsNotDuplicated(t *testing.T) {
	b := newSDKBridge(t)
	c := b.chat(t)
	c.system = "x-anthropic-billing-header: cc_version=2.1.358; cc_entrypoint=cli; cch=abc;\n\n" +
		"You are Claude Code, Anthropic's official CLI for Claude.\n\nCLIENT PROMPT TAIL MARKER"
	c.say("hello")
	s := b.api.want(t, 1)[0].system()
	if n := strings.Count(s, "You are Claude Code"); n != 1 {
		t.Errorf("Claude Code system prompt appears %d times, want the client's once", n)
	}
	if !strings.Contains(s, "CLIENT PROMPT TAIL MARKER") {
		t.Errorf("the client's prompt was dropped: %q", s)
	}
	if strings.Contains(s, "running within the Claude Agent SDK") {
		t.Errorf("the SDK preset was added on top of the client's Claude Code prompt: %q", s)
	}
}

// --system-prompt client switches back to the client's prompt only.
func TestSDK_ClientSystemPromptOnly(t *testing.T) {
	b := newSDKBridge(t, func(c *Config) { c.SDK.SystemPrompt = systemPromptClient })
	c := b.chat(t, readTool)
	c.say("hello")
	s := b.api.want(t, 1)[0].system()
	if strings.Contains(s, "You are Claude Code") || !strings.Contains(s, "CLIENT SYSTEM") {
		t.Errorf("system = %q, want the client's prompt only", s)
	}
}

// Lost processes cost a restart, not the conversation.
func TestSDK_RecoversLostProcesses(t *testing.T) {
	for name, kill := range map[string]func(*testing.T, *sdkBridge){
		"Claude Code": func(t *testing.T, b *sdkBridge) {
			for _, run := range b.srv.residents.runs {
				run.p.kill()
				<-run.p.sdk.done
			}
		},
		"SDK host": func(t *testing.T, b *sdkBridge) {
			proc := b.srv.cfg.SDK.proc
			proc.cmd.Process.Kill()
			<-proc.exited
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newSDKBridge(t)
			c := b.chat(t, readTool)
			c.say("first question")
			c.say("second question")
			b.api.want(t, 2) // the turn is settled
			kill(t, b)
			c.say("third question")
			c.say("fourth question")
			reqs := b.api.want(t, 4)
			if !isPrefix(reqs[1].blocks(), reqs[2].blocks()) {
				t.Errorf("the history changed:\n%q\n%q", reqs[1].blocks(), reqs[2].blocks())
			}
			if reqs[2].system() != reqs[1].system() {
				t.Errorf("the system prompt changed:\n%q\n%q", reqs[1].system(), reqs[2].system())
			}
			if reqs[3].session() != reqs[2].session() {
				t.Error("the new process was not kept for the next turn")
			}
		})
	}
}

func TestSDK_StopsAtMaxTokens(t *testing.T) {
	b := newSDKBridge(t)
	c := b.chat(t, readTool)
	if msg := c.say("MAX_TOKENS"); msg.StopReason != "max_tokens" {
		t.Errorf("stop_reason = %q", msg.StopReason)
	}
	b.api.want(t, 1) // Claude Code would go on by itself
	if st := b.srv.residents.stats(); st.Waiting != 0 {
		t.Errorf("resident stats = %+v", st)
	}
}

// slowSink is a client that takes a second to read the end of a reply.
type slowSink struct{ eventSink }

func (s slowSink) send(event string, p map[string]interface{}) error {
	if event == "message_delta" {
		time.Sleep(time.Second)
	}
	return s.eventSink.send(event, p)
}

// After a cut-off reply Claude Code asks the API to go on. It must be stopped
// before that, however long the client takes to read the reply's end.
func TestSDK_CutOffReplyMakesNoSecondRequest(t *testing.T) {
	cliBackend := func(c *Config) { c.CLIPath, c.SDK = c.SDK.Executable, nil }
	for name, mods := range map[string][]func(*Config){"sdk": nil, "cli": {cliBackend}} {
		for _, reason := range []string{"max_tokens", "model_context_window_exceeded"} {
			for _, schema := range []map[string]interface{}{nil, {"type": "object"}} {
				t.Run(fmt.Sprintf("%s %s schema=%v", name, reason, schema != nil), func(t *testing.T) {
					b := newSDKBridge(t, mods...)
					prompt := map[string]string{"max_tokens": "MAX_TOKENS", "model_context_window_exceeded": "WINDOW_FULL"}[reason]
					stdin, err := buildStdinMessage([]map[string]interface{}{{"type": "text", "text": prompt}})
					if err != nil {
						t.Fatal(err)
					}
					p, err := startCLI(b.srv.cfg, runSpec{Model: "claude-opus-5-5", System: "S", Stdin: stdin, Schema: schema})
					if err != nil {
						t.Fatal(err)
					}
					col := newCollector()
					if _, err := b.srv.drive(context.Background(), p, relayOptions{schemaMode: schema != nil}, slowSink{col}, nil); err != nil {
						t.Fatal(err)
					}
					if got := col.response().StopReason; got != reason {
						t.Errorf("stop_reason = %q, want %q", got, reason)
					}
					b.api.want(t, 1)
				})
			}
		}
	}
}

// The SDK host stops Claude Code by itself: a busy bridge may read the end of
// the reply late.
func TestSDK_HostStopsACutOffReply(t *testing.T) {
	b := newSDKBridge(t)
	stdin, err := buildStdinMessage([]map[string]interface{}{{"type": "text", "text": "MAX_TOKENS"}})
	if err != nil {
		t.Fatal(err)
	}
	p, err := startCLI(b.srv.cfg, runSpec{Model: "claude-opus-5-5", System: "S", Stdin: stdin})
	if err != nil {
		t.Fatal(err)
	}
	defer p.stop()
	select {
	case <-p.sdk.done:
	case <-time.After(20 * time.Second):
		t.Fatal("the session goes on after a cut-off reply")
	}
	var all string
	for _, line := range p.sdk.pending() {
		all += string(line) + "\n"
	}
	if !strings.Contains(all, "reply 1") || !strings.Contains(all, `"stop_reason":"max_tokens"`) {
		t.Errorf("the reply is incomplete: %s", all)
	}
	b.api.want(t, 1)
}

func TestSDK_ClientDisconnects(t *testing.T) {
	b := newSDKBridge(t)
	c := b.chat(t, readTool)
	c.say("hello")
	body, _ := json.Marshal(map[string]interface{}{"model": "claude-opus-5-5", "max_tokens": 1000, "system": c.system, "tools": c.tools, "stream": true,
		"messages": append(append([]interface{}{}, c.messages...), userMsg("SLOW")...)})
	resp, err := http.Post(b.URL+"/v1/messages", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	resp.Body.Read(buf) // the reply has started
	resp.Body.Close()
	select {
	case <-b.api.gone:
	case <-time.After(10 * time.Second):
		t.Fatal("the API call went on without a client")
	}
	// The client asks something else instead.
	c.say("another question")
	reqs := b.api.want(t, 3)
	if all := strings.Join(reqs[2].blocks(), "\n"); strings.Contains(all, "SLOW") || !strings.Contains(all, "reply 1") {
		t.Errorf("messages = %s", all)
	}
}

func TestSDK_Errors(t *testing.T) {
	b := newSDKBridge(t)
	for _, status := range []int{400, 401} {
		resp := b.chat(t, readTool).post(fmt.Sprintf("STATUS_%d", status))
		var body ErrorResponse
		json.NewDecoder(resp.Body).Decode(&body)
		if resp.StatusCode != status || body.Error.Type != statusErrorTypes[status] {
			t.Errorf("status = %d, error = %+v, want %d", resp.StatusCode, body.Error, status)
		}
	}
	if st := b.srv.residents.stats(); st.Waiting != 0 {
		t.Errorf("resident stats = %+v", st)
	}
}

// A message that can grow by blocks gets a cache breakpoint of the bridge.
// The API takes four per request.
func TestSDK_CacheBreakpoints(t *testing.T) {
	b := newSDKBridge(t)
	block := func(s string) interface{} { return map[string]interface{}{"type": "text", "text": s} }
	c := b.chat(t)
	c.say([]interface{}{block("rules"), block("conversation so far")})
	c.say("more")
	c.say("and more")
	reqs := b.api.want(t, 3)
	for i, r := range reqs {
		if n := strings.Count(r.raw, `"cache_control":`); n > 4 {
			t.Errorf("request %d has %d breakpoints", i+1, n)
		}
	}
	marked := false
	for _, m := range reqs[0].body.Messages {
		var content []map[string]interface{}
		json.Unmarshal(m.Content, &content)
		for _, block := range content {
			marked = marked || block["text"] == "conversation so far" && block["cache_control"] != nil
		}
	}
	if !marked {
		t.Errorf("no breakpoint on the client's last block: %s", reqs[0].raw)
	}
	if reqs[1].session() != reqs[0].session() || reqs[2].session() != reqs[1].session() {
		t.Error("the conversation left its session")
	}
	if st := b.srv.residents.stats(); st.Continued != 1 {
		t.Errorf("resident stats = %+v", st)
	}
}

// The SDK backend uses the subscription login and identifies as Claude
// Desktop, as Cindy does. API-key credentials never reach a session, even
// when the environment holds them or CC_BRIDGE_CLI_ENV_KEEP names them.
func TestSDK_SubscriptionLoginIdentity(t *testing.T) {
	b := newSDKBridge(t, func(c *Config) {
		c.EnvKeep = append(c.EnvKeep, "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY", "CLAUDE_CODE_ENTRYPOINT")
	})
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-api03-other")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "login-token")
	t.Setenv("CLAUDE_CODE_ENTRYPOINT", "sdk-ts")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "sk-ant-oat01-env-token")
	b.chat(t).say("hello")
	r := b.api.want(t, 1)[0]
	// A subscription token passed on through EnvKeep is used; the API key
	// and bearer token are not.
	if r.header.Get("x-api-key") != "" || r.header.Get("Authorization") != "Bearer sk-ant-oat01-env-token" {
		t.Errorf("Authorization = %q, x-api-key = %q", r.header.Get("Authorization"), r.header.Get("x-api-key"))
	}
	if ua := r.header.Get("User-Agent"); !strings.Contains(ua, "claude-desktop") || strings.Contains(ua, "sdk-ts") {
		t.Errorf("User-Agent = %q, want claude-desktop", ua)
	}
}

func TestSDK_Images(t *testing.T) {
	b := newSDKBridge(t)
	c := b.chat(t, readTool)
	c.say("hello")
	c.say([]interface{}{
		map[string]interface{}{"type": "text", "text": "what is this?"},
		map[string]interface{}{"type": "image", "source": map[string]interface{}{"type": "base64", "media_type": "image/png",
			"data": "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="}},
	})
	reqs := b.api.want(t, 2)
	if all := strings.Join(reqs[1].blocks(), "\n"); !strings.Contains(all, `"type":"image"`) || !strings.Contains(all, "what is this?") {
		t.Errorf("messages = %s", truncate(all, 1000))
	}
}

func TestSDK_ParallelConversations(t *testing.T) {
	b := newSDKBridge(t)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := b.chat(t, readTool)
			c.say(fmt.Sprintf("conversation %d USE_TOOLS", i))
			last := c.messages[len(c.messages)-1].(map[string]interface{})["content"].([]ContentBlock)
			c.say(toolResults(AnthropicResponse{Content: last}))
			c.say(fmt.Sprintf("more of %d", i))
		}()
	}
	wg.Wait()
	bySession := map[string]map[string]bool{}
	for _, r := range b.api.want(t, 12) {
		if bySession[r.session()] == nil {
			bySession[r.session()] = map[string]bool{}
		}
		for i := 0; i < 4; i++ {
			if strings.Contains(strings.Join(r.blocks(), "\n"), fmt.Sprintf("conversation %d ", i)) {
				bySession[r.session()][fmt.Sprint(i)] = true
			}
		}
	}
	if len(bySession) != 4 {
		t.Errorf("%d sessions, want 4", len(bySession))
	}
	for s, convs := range bySession {
		if len(convs) != 1 {
			t.Errorf("session %s answered conversations %v", s, convs)
		}
	}
}

func TestSDK_ModelsAndUsage(t *testing.T) {
	b := newSDKBridge(t)
	resp, err := http.Get(b.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var list struct {
		Data []ModelInfo `json:"data"`
	}
	json.NewDecoder(resp.Body).Decode(&list)
	if resp.StatusCode != 200 || len(list.Data) == 0 || !strings.HasPrefix(list.Data[0].ID, "claude-") {
		t.Errorf("status = %d, models = %+v", resp.StatusCode, list.Data)
	}
	resp, err = http.Get(b.URL + "/usage")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Errorf("/usage: %d %s", resp.StatusCode, body)
	}
	var usage struct {
		RateLimits map[string]json.RawMessage `json:"rate_limits"`
	}
	if err := json.Unmarshal(body, &usage); err != nil || usage.RateLimits == nil {
		t.Errorf("/usage: %s (%v)", body, err)
	}
	b.api.want(t, 0)
}

// Ending the bridge leaves no Claude Code process behind.
func TestSDK_StopEndsEveryProcess(t *testing.T) {
	b := newSDKBridge(t)
	b.chat(t, readTool).say("hello")
	b.chat(t, readTool).say("please USE_TOOLS")
	host := b.srv.cfg.SDK.proc.cmd.Process.Pid
	pids := claudeProcesses(t, host)
	if len(pids) != 2 {
		t.Fatalf("Claude Code processes = %v, want the resident and the parked one", pids)
	}
	b.srv.cfg.SDK.stop()
	for _, pid := range append(pids, host) {
		for deadline := time.Now().Add(5 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("process %d still runs", pid)
			}
		}
	}
}

// claudeProcesses are the Claude Code processes of the SDK host.
func claudeProcesses(t *testing.T, host int) []int {
	t.Helper()
	out, _ := exec.Command("pgrep", "-P", strconv.Itoa(host)).Output()
	var pids []int
	for _, f := range strings.Fields(string(out)) {
		pid, err := strconv.Atoi(f)
		if err != nil {
			t.Fatal(err)
		}
		pids = append(pids, pid)
	}
	return pids
}

// An abandoned conversation costs its process no longer than the TTL, and its
// transcript still continues it afterwards.
func TestSDK_ExpiredSession(t *testing.T) {
	b := newSDKBridge(t, func(c *Config) { c.ResidentTTL = time.Second })
	c := b.chat(t, readTool)
	c.say("first question")
	first := b.api.want(t, 1)[0]
	host := b.srv.cfg.SDK.proc.cmd.Process.Pid
	for deadline := time.Now().Add(10 * time.Second); len(claudeProcesses(t, host)) > 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the process outlived its TTL")
		}
	}
	c.say("second question")
	reqs := b.api.want(t, 2)
	if !isPrefix(first.blocks(), reqs[1].blocks()) || reqs[1].session() != first.session() {
		t.Errorf("the transcript was not resumed:\n%q\n%q", first.blocks(), reqs[1].blocks())
	}
	if st := b.srv.residents.stats(); st.Expired != 1 || st.Continued != 0 {
		t.Errorf("resident stats = %+v", st)
	}
}

// Results that come after their process is gone still reach the model.
func TestSDK_LateToolResults(t *testing.T) {
	b := newSDKBridge(t)
	c := b.chat(t, readTool)
	calls := c.say("please USE_TOOLS")
	time.Sleep(500 * time.Millisecond)
	b.srv.parks.closeAll()
	if got := replyText(c.say(toolResults(calls))); got != "reply 2" {
		t.Errorf("reply = %q", got)
	}
	c.say("and now?")
	reqs := b.api.want(t, 3)
	for _, r := range reqs[1:] {
		all := strings.Join(r.blocks(), "\n")
		for _, id := range []string{"toolu_up1_0", "toolu_up1_1"} {
			if strings.Count(all, "output of "+id) != 1 || strings.Count(all, `"tool_use_id":"`+id+`"`) != 1 {
				t.Errorf("result of %s: %s", id, all)
			}
		}
	}
	if reqs[2].session() != reqs[1].session() {
		t.Error("the conversation did not become resident after the results")
	}
}

// Tool results answered by a new process must not come with Claude Code's
// notice that the model has no tools: the model then ends its turn instead
// of reading on. Text next to the results (a hook's, or a system message of
// the client) is what usually keeps them from a parked process.
func TestSDK_ContinuedTurnKeepsItsTools(t *testing.T) {
	hook := map[string]interface{}{"type": "text", "text": "HOOK TEXT"}
	for name, tc := range map[string]struct {
		mod   func(*Config)
		extra []interface{}
	}{
		"transcript, text next to the results": {func(*Config) {}, []interface{}{hook}},
		"transcript, process gone":             {func(c *Config) { c.ParkMax = 0 }, nil},
		"session file":                         {func(c *Config) { c.ParkMax, c.TranscriptMax = 0, 0 }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			b := newSDKBridge(t, tc.mod)
			c := b.chat(t, readTool)
			calls := c.say("please USE_TOOLS")
			if got := replyText(c.say(append(toolResults(calls), tc.extra...))); got != "reply 2" {
				t.Fatalf("reply = %q", got)
			}
			if st := b.srv.parks.stats(); st.Resumed != 0 {
				t.Fatalf("park stats = %+v, want a new process", st)
			}
			req := b.api.want(t, 2)[1]
			if len(req.body.Tools) != 1 || req.body.Tools[0]["name"] != "Read" {
				t.Errorf("tools = %v, want Read once", req.body.Tools)
			}
			if strings.Contains(req.raw, "You have no tools") {
				t.Errorf("the model was told it has no tools: %s", req.raw)
			}
		})
	}
}

// The bundled CLI may not have the notice above, so check its cause too: the
// client's tool server is named on Claude Code's command line.
func TestSDK_DeclaresClientToolsAtStart(t *testing.T) {
	b := newSDKBridge(t)
	args := func() string {
		var out string
		for _, pid := range claudeProcesses(t, b.srv.cfg.SDK.proc.cmd.Process.Pid) {
			data, _ := exec.Command("ps", "-ww", "-o", "args=", "-p", strconv.Itoa(pid)).Output()
			out += string(data)
		}
		return out
	}
	b.chat(t).say("no tools")
	if got := args(); got == "" || strings.Contains(got, "--mcp-config") {
		t.Errorf("without client tools: %q", got)
	}
	b.chat(t, readTool).say("with tools")
	if got := args(); !strings.Contains(got, `{"mcpServers":{"client":{"type":"sdk","name":"client"}}}`) {
		t.Errorf("with client tools: %q", got)
	}
}

// CLAUDE_CLI_TIMEOUT limits a reply, not the life of a session.
func TestSDK_TimeoutIsPerTurn(t *testing.T) {
	b := newSDKBridge(t, func(c *Config) { c.CLITimeout = 6 * time.Second })
	c := b.chat(t, readTool)
	c.say("hello")
	time.Sleep(7 * time.Second)
	c.say("more")
	if st := b.srv.residents.stats(); st.Continued != 1 {
		t.Errorf("resident stats = %+v: the wait for the client counted", st)
	}
	start := time.Now()
	resp := c.post("SLOW")
	if resp.StatusCode != http.StatusGatewayTimeout || time.Since(start) > 12*time.Second {
		t.Errorf("status = %d after %s, want 504", resp.StatusCode, time.Since(start))
	}
}

// A web search whose answer was cut off before any text lets Claude Code go
// on: that request brings the answer.
func TestSDK_WebSearchGoesOnAfterACutOffWithoutText(t *testing.T) {
	b := newSDKBridge(t)
	msg := b.chat(t, map[string]interface{}{"type": "web_search_20250305", "name": "web_search"}).say("CUT_SEARCH for go")
	if got := replyText(msg); got != "reply 4" {
		t.Errorf("reply = %q, want reply 4", got)
	}
	b.api.want(t, 4)
}

func TestSDK_WebSearch(t *testing.T) {
	b := newSDKBridge(t)
	msg := b.chat(t, map[string]interface{}{"type": "web_search_20250305", "name": "web_search"}).say("SEARCH for go")
	if len(msg.Content) != 3 || msg.Content[0].Type != "server_tool_use" || msg.Content[1].Type != "web_search_tool_result" || msg.Content[2].Type != "text" {
		t.Errorf("content = %+v", msg.Content)
	}
	b.api.want(t, 3)
}

func TestSDK_StructuredOutput(t *testing.T) {
	b := newSDKBridge(t)
	format := map[string]interface{}{"format": map[string]interface{}{"type": "json_schema", "schema": map[string]interface{}{
		"type": "object", "properties": map[string]interface{}{"city": map[string]interface{}{"type": "string"}}}}}
	msg := decodeMessage(t, postJSON(t, b.Server, map[string]interface{}{"model": "claude-opus-5-5", "max_tokens": 100,
		"messages": userMsg("STRUCTURED: a city in France"), "output_config": format}))
	if !jsonEqual(replyText(msg), `{"city":"Paris"}`) || msg.StopReason != "end_turn" {
		t.Errorf("reply = %+v", msg)
	}
	if st := b.srv.residents.stats(); st.Kept != 0 {
		t.Errorf("resident stats = %+v, want no session kept", st)
	}
}

func TestSDK_LargeStructuredOutputSchema(t *testing.T) {
	wrapper := filepath.Join(t.TempDir(), "claude")
	script := "#!/bin/sh\nfor arg do\n  if [ ${#arg} -gt 131000 ]; then echo 'argument too long' >&2; exit 2; fi\ndone\nexec \"$SDK_PARITY_REAL_CLI\" \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SDK_PARITY_REAL_CLI", sdkBundledCLI(t))
	b := newSDKBridge(t, func(c *Config) { c.SDK.Executable = wrapper })
	description := strings.Repeat("x", 140<<10)
	format := map[string]interface{}{"format": map[string]interface{}{"type": "json_schema", "schema": map[string]interface{}{
		"type": "object", "properties": map[string]interface{}{"city": map[string]interface{}{"type": "string", "description": description}}}}}
	msg := decodeMessage(t, postJSON(t, b.Server, map[string]interface{}{"model": "claude-opus-5-5", "max_tokens": 100,
		"messages": userMsg("STRUCTURED: a city in France"), "output_config": format}))
	if !jsonEqual(replyText(msg), `{"city":"Paris"}`) || msg.StopReason != "end_turn" {
		t.Errorf("reply = %+v", msg)
	}
}

// With the tool emulation the client's tools are described in the prompt.
func TestSDK_EmulatedTools(t *testing.T) {
	b := newSDKBridge(t, emulateTools)
	c := b.chat(t, readTool)
	if got := replyText(c.say("hello")); got != "reply 1" {
		t.Errorf("reply = %q", got)
	}
	if got := replyText(c.say("more")); got != "reply 2" {
		t.Errorf("reply = %q", got)
	}
	for i, r := range b.api.want(t, 2) {
		if len(r.body.Tools) != 0 || !strings.Contains(r.raw, "Read a file on the client") {
			t.Errorf("request %d: tools = %v", i+1, r.body.Tools)
		}
	}
}

func userMsg(content interface{}) []interface{} {
	return []interface{}{map[string]interface{}{"role": "user", "content": content}}
}

func postJSON(t *testing.T, s *httptest.Server, body interface{}) *http.Response {
	t.Helper()
	data, _ := json.Marshal(body)
	resp, err := http.Post(s.URL+"/v1/messages", "application/json", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// A process that goes on after the bridge dropped its transcript (too many
// kept, or expired) writes a new file that lacks the conversation's
// beginning. That file must never be resumed. The CLI backend's parked
// processes have the same case, so it is tested here with the real CLI.
func TestSDK_LostTranscript(t *testing.T) {
	cli := func(c *Config) {
		t.Setenv("ANTHROPIC_API_KEY", sdkTestKey)
		c.EnvKeep = []string{"ANTHROPIC_BASE_URL", "ANTHROPIC_API_KEY"}
		c.CLIPath = sdkBundledCLI(t)
		c.SDK = nil
	}
	for name, tc := range map[string]struct {
		mod   func(*Config)
		tools bool
	}{
		"resident session": {func(*Config) {}, false},
		"parked session":   {func(*Config) {}, true},
		"parked CLI":       {cli, true},
	} {
		t.Run(name, func(t *testing.T) {
			b := newSDKBridge(t, func(c *Config) { c.TranscriptMax = 1 }, tc.mod)
			settled := func() { time.Sleep(500 * time.Millisecond) }
			c := b.chat(t, readTool)
			want := []string{"first question", "third question"}
			var calls AnthropicResponse
			if tc.tools {
				calls = c.say("first question: USE_TOOLS")
				want = append(want, "output of "+calls.Content[0].ID, "output of "+calls.Content[1].ID)
			} else {
				c.say("first question")
				want = append(want, "second question")
			}
			settled()
			b.chat(t, readTool).say("another conversation")
			settled()
			if tc.tools {
				c.say(toolResults(calls))
			} else {
				c.say("second question")
			}
			settled()
			if st := b.srv.parks.stats(); tc.tools && st.Resumed != 1 {
				t.Fatalf("park stats = %+v, want the waiting process used", st)
			}
			if st := b.srv.residents.stats(); !tc.tools && st.Continued != 1 {
				t.Fatalf("resident stats = %+v, want the waiting process used", st)
			}
			b.srv.residents.closeAll()
			c.say("third question")
			reqs := b.api.want(t, 4)
			all := strings.Join(reqs[3].blocks(), "\n")
			for _, w := range want {
				if strings.Count(all, w) != 1 {
					t.Errorf("the model saw %q %d times: %s", w, strings.Count(all, w), all)
				}
			}
			// The incomplete file goes with its process.
			settled()
			var files []string
			filepath.WalkDir(b.srv.cfg.SessionDir, func(path string, d os.DirEntry, err error) error {
				if strings.HasSuffix(path, ".jsonl") {
					if data, _ := os.ReadFile(path); !strings.Contains(string(data), "first question") {
						files = append(files, path)
					}
				}
				return nil
			})
			if len(files) > 0 {
				t.Errorf("incomplete transcripts left: %v", files)
			}
		})
	}
}
