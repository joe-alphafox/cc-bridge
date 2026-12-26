package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A Claude Code-style agent turn: history with tool calls, thinking blocks,
// a ToolSearch result and a trailing system message.
const claudeCodeTurn = `{"model":"claude-sonnet-5-5","max_tokens":32000,
	"system":[{"type":"text","text":"You are Claude Code."}],
	"thinking":{"type":"adaptive","display":"omitted"},
	"tools":[
		{"name":"Bash","description":"Run a command","input_schema":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}},
		{"name":"ToolSearch","description":"Load deferred tools","input_schema":{"type":"object","properties":{"query":{"type":"string"}}}},
		{"name":"WebFetch","description":"Fetch a URL","input_schema":{"type":"object","properties":{"url":{"type":"string"}}},"defer_loading":true},
		{"name":"DeferredToolPlaceholder","description":"never call","input_schema":{"type":"object","properties":{}},"defer_loading":true}],
	"messages":[
		{"role":"user","content":[{"type":"text","text":"check the kernel","cache_control":{"type":"ephemeral"}}]},
		{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"sig"},{"type":"text","text":"Checking."},
			{"type":"tool_use","id":"toolu_01A","name":"Bash","input":{"command":"uname -r"}},
			{"type":"tool_use","id":"toolu_01B","name":"ToolSearch","input":{"query":"select:WebFetch"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01A","content":"6.1.0"},
			{"type":"tool_result","tool_use_id":"toolu_01B","content":[{"type":"tool_reference","tool_name":"WebFetch"}]}]},
		{"role":"system","content":"# Environment\nPrimary working directory: /Users/joe/proj"}]}`

func TestMessages_NativeToolsSession(t *testing.T) {
	f := newFakeCLI(t, "native_tool.jsonl")
	mcpOut := filepath.Join(t.TempDir(), "mcp.json")
	t.Setenv("FAKE_CLI_MCP_OUT", mcpOut)
	decodeMessage(t, f.post(claudeCodeTurn))

	args := f.calls()[0]
	for _, want := range []string{"--resume ", "--mcp-config " + clientMCPConfig, "--tools  ", "--permission-mode default --permission-prompt-tool stdio"} {
		if !strings.Contains(args, want) {
			t.Errorf("args missing %q: %s", want, args)
		}
	}
	if strings.Contains(args, "--safe-mode") {
		t.Errorf("safe mode would disable the client tool server: %s", args)
	}
	// The last message carries tool results: the whole conversation is the
	// session file, whose last message the CLI answers.
	sys := f.system()
	if !strings.Contains(sys, "You are Claude Code.") || strings.Contains(sys, "/Users/joe/proj") || !strings.Contains(sys, relayNotice) {
		t.Errorf("system prompt = %q", sys)
	}
	if strings.Contains(sys, "tool_use") {
		t.Errorf("native mode must not add a tool-emulation prompt: %q", sys)
	}
	env, _ := os.ReadFile(f.envAll)
	for _, want := range []string{"CLAUDE_AGENT_SDK_MCP_NO_PREFIX=1", "CLAUDE_CODE_RESUME_INTERRUPTED_TURN=1", "CLAUDE_CODE_MAX_MCP_DESCRIPTION_LENGTH="} {
		if !strings.Contains(string(env), want) {
			t.Errorf("env missing %s: %s", want, env)
		}
	}

	if _, err := os.Stat(f.stdin); err == nil {
		t.Error("the tool results are in the session file: no message on stdin expected")
	}
	roles, contents := f.sessionContent()
	if strings.Join(roles, ",") != "user,assistant,user" {
		t.Fatalf("roles = %v", roles)
	}
	if b := contents[0][0].(map[string]interface{}); b["cache_control"] != nil {
		t.Errorf("cache_control must be stripped: %v", b)
	}
	asst := contents[1]
	if len(asst) != 3 || asst[0].(map[string]interface{})["type"] != "text" {
		t.Fatalf("assistant content (thinking dropped) = %v", asst)
	}
	if tu := asst[1].(map[string]interface{}); tu["type"] != "tool_use" || tu["id"] != "toolu_01A" || tu["name"] != "Bash" {
		t.Errorf("tool_use = %v", tu)
	}
	res := contents[2]
	if r := res[0].(map[string]interface{}); r["type"] != "tool_result" || r["tool_use_id"] != "toolu_01A" || r["content"] != "6.1.0" {
		t.Errorf("tool_result = %v", r)
	}
	if tu := asst[2].(map[string]interface{}); tu["name"] != "ToolSearch_" {
		t.Errorf("ToolSearch must be renamed in history: %v", tu)
	}
	// The trailing system message stays in the last user message.
	if last, _ := json.Marshal(res); !strings.Contains(string(last), `client_system_message\u003e\n# Environment\nPrimary working directory: /Users/joe/proj`) {
		t.Errorf("system message not kept in place: %s", last)
	}
	ref, _ := json.Marshal(res[1])
	if !strings.Contains(string(ref), "Tool loaded: WebFetch") {
		t.Errorf("tool_reference not converted: %s", ref)
	}
	entries := f.sessionEntries()
	if entries[1]["message"].(map[string]interface{})["stop_reason"] != "tool_use" {
		t.Errorf("assistant entry = %v", entries[1])
	}

	// The bridge answered the CLI's tools/list with the client's tools.
	data, err := os.ReadFile(mcpOut)
	if err != nil {
		t.Fatalf("no MCP reply: %v", err)
	}
	var reply struct {
		Type     string `json:"type"`
		Response struct {
			Subtype   string `json:"subtype"`
			RequestID string `json:"request_id"`
			Response  struct {
				MCP struct {
					ID     int `json:"id"`
					Result struct {
						Tools []mcpTool `json:"tools"`
					} `json:"result"`
				} `json:"mcp_response"`
			} `json:"response"`
		} `json:"response"`
	}
	if err := json.Unmarshal(data, &reply); err != nil {
		t.Fatalf("bad reply %s: %v", data, err)
	}
	if reply.Type != "control_response" || reply.Response.Subtype != "success" || reply.Response.RequestID != "req_1" || reply.Response.Response.MCP.ID != 1 {
		t.Errorf("reply = %s", data)
	}
	var names []string
	for _, tl := range reply.Response.Response.MCP.Result.Tools {
		names = append(names, tl.Name)
		if tl.InputSchema == nil {
			t.Errorf("tool %s has no inputSchema", tl.Name)
		}
	}
	if strings.Join(names, ",") != "Bash,ToolSearch_,WebFetch" {
		t.Errorf("MCP tools = %v", names)
	}
}

func TestMessages_NativeToolCallStreams(t *testing.T) {
	f := newFakeCLI(t, "native_tool.jsonl")
	t.Setenv("FAKE_CLI_HANG", "1")
	events := readSSE(t, f.post(`{"model":"haiku","stream":true,"messages":[{"role":"user","content":"Weather?"}],
		"tools":[{"name":"get_weather","input_schema":{"type":"object"}}]}`))
	var sawTool bool
	var partial, stop string
	for _, e := range events {
		switch e.name {
		case "content_block_start":
			cb := e.data["content_block"].(map[string]interface{})
			sawTool = sawTool || (cb["type"] == "tool_use" && cb["id"] == "toolu_01Upstream")
		case "content_block_delta":
			if d := e.data["delta"].(map[string]interface{}); d["type"] == "input_json_delta" {
				partial += d["partial_json"].(string)
			}
		case "message_delta":
			stop = e.data["delta"].(map[string]interface{})["stop_reason"].(string)
		}
	}
	if !sawTool || !strings.Contains(partial, "Tokyo") || stop != "tool_use" {
		t.Errorf("tool=%v partial=%q stop=%q events=%v", sawTool, partial, stop, eventNames(events))
	}
}

func TestMessages_PrefillUsesTranscript(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl")
	decodeMessage(t, f.post(`{"model":"haiku","messages":[{"role":"user","content":"Count"},{"role":"assistant","content":"1, 2,"}]}`))
	if strings.Contains(f.calls()[0], "--resume") {
		t.Errorf("prefill cannot be resumed: %s", f.calls()[0])
	}
	text := f.stdinContent()[0].(map[string]interface{})["text"].(string)
	if !strings.Contains(text, "1, 2,") || !strings.Contains(text, prefillInstruction) {
		t.Errorf("transcript = %q", text)
	}
}

func TestMessages_NoToolsRendersToolHistoryAsText(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl")
	decodeMessage(t, f.post(`{"model":"haiku","messages":[
		{"role":"user","content":"hi"},
		{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"a.txt"},{"type":"text","text":"summarize"}]}]}`))
	_, contents := f.sessionContent()
	all, _ := json.Marshal(contents)
	if strings.Contains(string(all), `"type":"tool_use"`) || strings.Contains(string(all), `"type":"tool_result"`) {
		t.Errorf("without tools, tool blocks must become text: %s", all)
	}
	if !strings.Contains(string(all), "a.txt") || !strings.Contains(string(all), `\"name\":\"Bash\"`) {
		t.Errorf("tool history lost: %s", all)
	}
}

func TestMessages_WebSearch(t *testing.T) {
	f := newFakeCLI(t, "websearch.jsonl")
	t.Setenv("FAKE_CLI_HANG", "1") // the CLI would go on with background requests
	msg := decodeMessage(t, f.post(`{"model":"claude-sonnet-5-5","max_tokens":1000,
		"system":"You are an assistant for performing a web search tool use",
		"messages":[{"role":"user","content":"Perform a web search for the query: Go 1.25 release date"}],
		"tools":[{"type":"web_search_20250305","name":"web_search","max_uses":8,"allowed_domains":["go.dev"]}]}`))

	if len(msg.Content) != 3 {
		t.Fatalf("content = %+v", msg.Content)
	}
	if b := msg.Content[0]; b.Type != "server_tool_use" || b.ID != "srvtoolu_01ABC" || b.Name != "web_search" {
		t.Errorf("server_tool_use = %+v", b)
	}
	res, _ := json.Marshal(msg.Content[1])
	if !strings.Contains(string(res), `"type":"web_search_tool_result"`) || !strings.Contains(string(res), `"tool_use_id":"srvtoolu_01ABC"`) ||
		!strings.Contains(string(res), `"url":"https://go.dev/doc/go1.25"`) || !strings.Contains(string(res), `"type":"web_search_result"`) {
		t.Errorf("web_search_tool_result = %s", res)
	}
	if b := msg.Content[2]; b.Type != "text" || !strings.Contains(b.Text, "August 12, 2025") {
		t.Errorf("answer = %+v", b)
	}
	if msg.StopReason != "end_turn" || msg.Usage.OutputTokens != 30 || msg.Usage.CacheReadInputTokens != 50 || msg.Usage.InputTokens != 20 {
		t.Errorf("stop/usage = %q %+v", msg.StopReason, msg.Usage)
	}
	args := f.calls()[0]
	for _, want := range []string{"--tools WebSearch", "--allowedTools WebSearch"} {
		if !strings.Contains(args, want) {
			t.Errorf("args missing %q: %s", want, args)
		}
	}
	if !strings.Contains(f.system(), "allowed_domains): go.dev") {
		t.Errorf("search instructions missing from the system prompt: %q", f.system())
	}

	// Streaming replays the same blocks as SSE.
	events := readSSE(t, f.post(`{"model":"claude-sonnet-5-5","stream":true,
		"messages":[{"role":"user","content":"search"}],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`))
	var types []string
	for _, e := range events {
		if e.name == "content_block_start" {
			types = append(types, e.data["content_block"].(map[string]interface{})["type"].(string))
		}
	}
	if strings.Join(types, ",") != "server_tool_use,web_search_tool_result,text" {
		t.Errorf("streamed blocks = %v", types)
	}
}

func TestSessionMessages_MergesAndValidates(t *testing.T) {
	msgs, err := sessionMessages([]Message{
		{Role: "assistant", Content: "leading"},
		{Role: "user", Content: "a"},
		{Role: "user", Content: []interface{}{map[string]interface{}{"type": "text", "text": "b"}}},
		{Role: "assistant", Content: []interface{}{map[string]interface{}{"type": "thinking", "thinking": "x"}}}, // empty after filtering
		{Role: "user", Content: "c"},
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	var roles []string
	for _, m := range msgs {
		roles = append(roles, m.role)
	}
	if strings.Join(roles, ",") != "user,assistant,user" || len(msgs[2].content) != 3 {
		t.Errorf("roles = %v, last = %v", roles, msgs[len(msgs)-1].content)
	}
	if _, err := sessionMessages([]Message{{Role: "user", Content: "q"}, {Role: "assistant", Content: "a"}}, true); err == nil {
		t.Error("a trailing assistant message must be rejected")
	}
}

func TestMCPReply(t *testing.T) {
	tools := []mcpTool{{Name: "Bash", InputSchema: map[string]interface{}{"type": "object"}}}
	get := func(msg string) map[string]interface{} {
		out, _ := json.Marshal(mcpReply(tools, json.RawMessage(msg)))
		var m map[string]interface{}
		json.Unmarshal(out, &m)
		return m
	}
	if r := get(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`); r["id"] != 0.0 ||
		r["result"].(map[string]interface{})["protocolVersion"] != "2025-11-25" {
		t.Errorf("initialize = %v", r)
	}
	if r := get(`{"jsonrpc":"2.0","id":"x","method":"tools/call","params":{"name":"Bash"}}`); r["result"].(map[string]interface{})["isError"] != true {
		t.Errorf("tools/call must never run anything: %v", r)
	}
	if r := get(`{"jsonrpc":"2.0","id":2,"method":"resources/list"}`); r["error"] == nil {
		t.Errorf("unknown method = %v", r)
	}
	if r := get(`{"jsonrpc":"2.0","method":"notifications/initialized"}`); r["error"] != nil || r["id"] != nil {
		t.Errorf("notification = %v", r)
	}
}

func TestClientMCPTools(t *testing.T) {
	got := clientMCPTools([]Tool{
		{Name: "a", InputSchema: map[string]interface{}{"type": "object"}},
		{Name: deferredPlaceholder, InputSchema: map[string]interface{}{"type": "object"}},
		{Type: "web_search_20250305", Name: "web_search"},
		{Type: "bash_20250124", Name: "bash"},
		{Type: "computer_20250124", Name: "computer"},
	})
	var names []string
	for _, tl := range got {
		names = append(names, tl.Name)
	}
	if strings.Join(names, ",") != "a,bash" {
		t.Errorf("tools = %v", names)
	}
	if clientMCPTools([]Tool{{Type: "web_search_20250305", Name: "web_search"}}) != nil {
		t.Error("server tools alone must give no client tools")
	}
}

// cliOwnTools are the client tool names the CLI would act on itself.
var cliOwnTools = []string{"ToolSearch", "SendUserFile", "SendUserMessage", "Brief"}

func TestMessages_RenamedToolMapsBack(t *testing.T) {
	for _, name := range cliOwnTools {
		t.Run(name, func(t *testing.T) {
			f := newFakeCLI(t, "text.jsonl")
			fixture := filepath.Join(t.TempDir(), "ts.jsonl")
			os.WriteFile(fixture, []byte(strings.Join([]string{
				`{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_1","model":"claude-sonnet-5-5","usage":{"input_tokens":3}}}}`,
				`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_01TS","name":"` + name + `_","input":{}}}}`,
				`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"select:WebSearch\"}"}}}`,
				`{"type":"stream_event","event":{"type":"content_block_stop","index":0}}`,
				`{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9}}}`,
				`{"type":"stream_event","event":{"type":"message_stop"}}`,
			}, "\n")+"\n"), 0o600)
			t.Setenv("FAKE_CLI_FIXTURE", fixture)
			msg := decodeMessage(t, f.post(`{"model":"sonnet","messages":[{"role":"user","content":"search the web"}],
				"tools":[{"name":"`+name+`","input_schema":{"type":"object","properties":{"query":{"type":"string"}}}}]}`))
			if msg.StopReason != "tool_use" || len(msg.Content) != 1 || msg.Content[0].Name != name || msg.Content[0].ID != "toolu_01TS" {
				t.Errorf("response = %+v", msg)
			}
		})
	}
}

// The CLI never answers a session file whose last message starts with the
// result of one of its own turn-ending tools: neither the file nor the tool
// list may carry those names.
func TestMessages_CLIOwnToolNamesStayOutOfTheSession(t *testing.T) {
	for _, name := range cliOwnTools {
		t.Run(name, func(t *testing.T) {
			f := newFakeCLI(t, "text.jsonl")
			mcpOut := filepath.Join(t.TempDir(), "mcp.json")
			t.Setenv("FAKE_CLI_MCP_OUT", mcpOut)
			decodeMessage(t, f.post(`{"model":"sonnet","tools":[{"name":"`+name+`","description":"Hand over","input_schema":{"type":"object"}}],"messages":[
				{"role":"user","content":"send me the report"},
				{"role":"assistant","content":[{"type":"tool_use","id":"toolu_S1","name":"`+name+`","input":{}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_S1","content":"sent"},
					{"type":"text","text":"<system-reminder>be brief</system-reminder>"}]}]}`))
			_, contents := f.sessionContent()
			if got := contents[1][0].(map[string]interface{})["name"]; got != name+"_" {
				t.Errorf("history names the tool %v", got)
			}
			if tools := string(mustRead(t, mcpOut)); !strings.Contains(tools, `"name":"`+name+`_"`) || strings.Contains(tools, `"name":"`+name+`"`) {
				t.Errorf("tools offered to the CLI: %s", tools)
			}
		})
	}
}

func TestSelfCheck(t *testing.T) {
	dir := t.TempDir()
	help := strings.Join(requiredCLIFlags, "\n")
	script := filepath.Join(dir, "claude")
	// display: the CLI has the hidden --thinking-display flag and refuses
	// an invalid value; without it, the unknown flag is ignored.
	write2 := func(helpText string, display bool) {
		probe := "--thinking-display) echo '9.9.9 (Claude Code)';;\n"
		if display {
			probe = "--thinking-display) echo \"error: option '--thinking-display <display>' argument '$2' is invalid. Allowed choices are summarized, omitted, highlights.\" >&2; exit 1;;\n"
		}
		os.WriteFile(script, []byte("#!/bin/sh\ncase \"$1\" in\n--version) echo '9.9.9 (Claude Code)';;\n"+probe+"--help) cat <<'H'\n"+helpText+"\nH\n;;\n*) cat \""+mustAbs(t, "testdata/models.jsonl")+"\";;\nesac\n"), 0o755)
	}
	write := func(helpText string) {
		write2(helpText, true)
	}
	write(help)
	srv := newServer(Config{CLIPath: script, WorkDir: dir})
	summary, err := srv.selfCheck(context.Background())
	if err != nil || !strings.Contains(summary, "9.9.9") || !strings.Contains(summary, "models available") {
		t.Errorf("summary = %q, err = %v", summary, err)
	}
	write(strings.ReplaceAll(help, "--permission-prompt-tool", ""))
	srv = newServer(Config{CLIPath: script, WorkDir: dir})
	if _, err := srv.selfCheck(context.Background()); err == nil || !strings.Contains(err.Error(), "--permission-prompt-tool") {
		t.Errorf("missing flag not reported: %v", err)
	}
	write2(help, false)
	srv = newServer(Config{CLIPath: script, WorkDir: dir})
	if _, err := srv.selfCheck(context.Background()); err == nil || !strings.Contains(err.Error(), "--thinking-display") {
		t.Errorf("a CLI without --thinking-display not reported: %v", err)
	}
}

func TestSelfCheck_SDKChecksCLIFlags(t *testing.T) {
	help := strings.ReplaceAll(strings.Join(requiredCLIFlags, "\n"), "--permission-prompt-tool", "")
	script := filepath.Join(t.TempDir(), "claude")
	body := fmt.Sprintf(`#!/bin/sh
case "$1" in
--version) echo '9.9.9 (Claude Code)' ;;
--help) cat <<'H'
%s
H
;;
--thinking-display) echo "error: option '--thinking-display <display>' argument '$2' is invalid. Allowed choices are summarized, omitted, highlights." >&2; exit 1;;
auth) echo '{"loggedIn":true,"authMethod":"claude.ai"}' ;;
esac
`, help)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := newServer(Config{CLIPath: script, WorkDir: t.TempDir(), SDK: &sdkBackend{Executable: script}})
	if _, err := srv.selfCheck(context.Background()); err == nil || !strings.Contains(err.Error(), "--permission-prompt-tool") {
		t.Errorf("SDK selfCheck missed a required CLI flag: %v", err)
	}
}

func TestThinkingDisplay(t *testing.T) {
	for _, c := range []struct {
		thinking *ThinkingConfig
		want     string
	}{
		{nil, ""},
		{&ThinkingConfig{Type: "adaptive"}, ""},
		{&ThinkingConfig{Type: "adaptive", Display: "summarized"}, "summarized"},
		{&ThinkingConfig{Type: "enabled", BudgetTokens: 2048, Display: "omitted"}, "omitted"},
		{&ThinkingConfig{Type: "adaptive", Display: "updates"}, ""},
		{&ThinkingConfig{Type: "disabled", Display: "summarized"}, ""},
		{&ThinkingConfig{Type: "adaptive", Display: "bogus"}, ""},
	} {
		if got := thinkingDisplay(AnthropicRequest{Thinking: c.thinking}); got != c.want {
			t.Errorf("thinkingDisplay(%+v) = %q, want %q", c.thinking, got, c.want)
		}
	}
	args := strings.Join(buildCLIArgs(runSpec{Model: "m", ThinkingDisplay: "summarized"}), " ")
	if !strings.Contains(args, "--thinking-display summarized") {
		t.Errorf("args = %s", args)
	}
	if args := strings.Join(buildCLIArgs(runSpec{Model: "m"}), " "); strings.Contains(args, "--thinking-display") {
		t.Errorf("no display must pass no flag: %s", args)
	}
}

func mustAbs(t *testing.T, p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestClientMCPTools_DropsRepeatedNames(t *testing.T) {
	schema := map[string]interface{}{"type": "object"}
	got := clientMCPTools([]Tool{
		{Name: "Read", Description: "first", InputSchema: schema},
		{Name: "Read", Description: "second", InputSchema: schema},
		{Name: "ToolSearch_", InputSchema: schema},
		{Name: "ToolSearch", InputSchema: schema}, // offered as ToolSearch_
	})
	if len(got) != 2 || got[0].Name != "Read" || got[0].Description != "first" || got[1].Name != "ToolSearch_" {
		t.Errorf("tools = %+v", got)
	}
}

func TestRepeatedNames(t *testing.T) {
	if got := fmt.Sprint(repeatedNames([]string{"Task", "Read", "Task", "Bash", "Task", "Read"})); got != "[Task Read]" {
		t.Errorf("repeatedNames = %s", got)
	}
}
