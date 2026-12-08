package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The reply Claude Code users saw: a sentence, then the tool call.
const claudeCodeStyleReply = "先检查本机环境：仓库位置、gcloud 登录状态、Cloudflare CLI。\n" +
	`{"type":"tool_use","name":"Bash","input":{"command":"pwd; ls -la; for d in /Users/joe/projects/iskra ~/projects/iskra; do [ -d \"$d\" ] && echo \"FOUND $d\"; done; which gcloud wrangler 2>&1","description":"Check repo location, gcloud auth, and Cloudflare CLIs"}}`

func TestExtractToolCalls(t *testing.T) {
	tests := []struct {
		name, text, before string
		names              []string
		after              string
	}{
		{"text then call", claudeCodeStyleReply, "先检查本机环境：仓库位置、gcloud 登录状态、Cloudflare CLI。\n", []string{"Bash"}, ""},
		{"pure call", `{"type":"tool_use","name":"Read","input":{"file_path":"/a"}}`, "", []string{"Read"}, ""},
		{"name before type", `Reading.` + "\n" + `{"name":"Read","type":"tool_use","input":{}}`, "Reading.\n", []string{"Read"}, ""},
		{"fenced", "Let me look.\n```json\n{\"type\":\"tool_use\",\"name\":\"Glob\",\"input\":{\"pattern\":\"*\"}}\n```", "Let me look.\n", []string{"Glob"}, ""},
		{"two calls on lines", "Both:\n{\"type\":\"tool_use\",\"name\":\"A\",\"input\":{}}\n{\"type\":\"tool_use\",\"name\":\"B\",\"input\":{}}", "Both:\n", []string{"A", "B"}, ""},
		{"array", `[{"type":"tool_use","name":"A","input":{}},{"type":"tool_use","name":"B","input":{}}]`, "", []string{"A", "B"}, ""},
		{"nested braces in input", `x {"type":"tool_use","name":"Edit","input":{"old":"{a}","new":"{\"type\":\"tool_use\"}"}}`, "x ", []string{"Edit"}, ""},
		{"trailing text", `{"type":"tool_use","name":"A","input":{}} done`, "", []string{"A"}, " done"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before, calls, after, ok := extractToolCalls(tt.text)
			if !ok {
				t.Fatalf("no tool call found in %q", tt.text)
			}
			if before != tt.before || after != tt.after {
				t.Errorf("before=%q after=%q", before, after)
			}
			var names []string
			for _, c := range calls {
				names = append(names, c.Name)
				if !strings.HasPrefix(c.ID, "toolu_") || c.Input == nil {
					t.Errorf("bad call %+v", c)
				}
			}
			if strings.Join(names, ",") != strings.Join(tt.names, ",") {
				t.Errorf("names = %v, want %v", names, tt.names)
			}
		})
	}

	for _, text := range []string{
		"plain answer",
		"Here is JSON: {\"type\":\"text\",\"name\":\"x\"}",
		"Config example:\n```json\n{\"port\": 8321}\n```",
		`Mention of "type":"tool_use" without an object`,
		`{"type":"tool_use","name":"A","input":{`, /* truncated */
	} {
		if _, _, _, ok := extractToolCalls(text); ok {
			t.Errorf("unexpected tool call in %q", text)
		}
	}
}

func TestApplyToolEmulation_TextThenCall(t *testing.T) {
	out := applyToolEmulation(&AnthropicResponse{StopReason: "end_turn",
		Content: []ContentBlock{{Type: "text", Text: claudeCodeStyleReply}}})
	if out.StopReason != "tool_use" || len(out.Content) != 2 {
		t.Fatalf("response = %+v", out)
	}
	if out.Content[0].Type != "text" || !strings.HasPrefix(out.Content[0].Text, "先检查本机环境") || strings.Contains(out.Content[0].Text, "tool_use") {
		t.Errorf("text block = %q", out.Content[0].Text)
	}
	cmd, _ := out.Content[1].Input.(map[string]interface{})["command"].(string)
	if out.Content[1].Name != "Bash" || !strings.Contains(cmd, `[ -d "$d" ]`) {
		t.Errorf("tool block = %+v", out.Content[1])
	}
}

// streamThrough feeds a text reply, split into deltas, through toolStreamer.
func streamThrough(t *testing.T, deltas []string) (*collector, []string) {
	t.Helper()
	rec := &recordingSink{col: newCollector()}
	ts := newToolStreamer(rec)
	r := newRelay(ts, relayOptions{clientTools: map[string]string{"Bash": "Bash"}})
	events := []string{`{"type":"message_start","message":{"id":"msg_t","model":"m","usage":{"input_tokens":3}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`}
	for _, d := range deltas {
		b, _ := json.Marshal(map[string]interface{}{"type": "content_block_delta", "index": 0, "delta": map[string]interface{}{"type": "text_delta", "text": d}})
		events = append(events, string(b))
	}
	events = append(events, `{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":9}}`, `{"type":"message_stop"}`)
	for _, e := range events {
		if _, err := r.handle(json.RawMessage(e)); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.finish(""); err != nil {
		t.Fatal(err)
	}
	return rec.col, rec.texts
}

type recordingSink struct {
	col   *collector
	texts []string // text deltas as sent
}

func (r *recordingSink) send(event string, p map[string]interface{}) error {
	if event == "content_block_delta" {
		if d := p["delta"].(map[string]interface{}); d["type"] == "text_delta" {
			r.texts = append(r.texts, d["text"].(string))
		}
	}
	return r.col.send(event, p)
}

func TestToolStreamer_TextThenToolCall(t *testing.T) {
	// Split the reply into small chunks, including inside the marker.
	var deltas []string
	for rs := []rune(claudeCodeStyleReply); len(rs) > 0; {
		n := 7
		if n > len(rs) {
			n = len(rs)
		}
		deltas = append(deltas, string(rs[:n]))
		rs = rs[n:]
	}
	col, texts := streamThrough(t, deltas)
	resp := col.response()

	if resp.StopReason != "tool_use" || len(resp.Content) != 2 {
		t.Fatalf("response = %+v", resp)
	}
	if resp.Content[0].Type != "text" || strings.Contains(resp.Content[0].Text, "{") {
		t.Errorf("text = %q", resp.Content[0].Text)
	}
	if len(texts) < 2 {
		t.Errorf("preamble should stream in several deltas, got %q", texts)
	}
	tool := resp.Content[1]
	if tool.Type != "tool_use" || tool.Name != "Bash" || tool.Input.(map[string]interface{})["description"] == nil {
		t.Errorf("tool = %+v", tool)
	}
}

func TestToolStreamer_PlainTextAndCodeStreamThrough(t *testing.T) {
	reply := "Config:\n```json\n{\"port\": 8321}\n```\nand {braces} plus [list] done."
	col, texts := streamThrough(t, []string{"Config:\n``", "`json\n{\"po", "rt\": 8321}\n```\nand {bra", "ces} plus [list] done."})
	resp := col.response()
	if resp.StopReason != "end_turn" || len(resp.Content) != 1 || resp.Content[0].Text != reply {
		t.Errorf("response = %+v", resp)
	}
	if strings.Join(texts, "") != reply {
		t.Errorf("streamed %q", texts)
	}
}

func TestToolStreamer_WhitespaceThenCallOpensNoTextBlock(t *testing.T) {
	col, _ := streamThrough(t, []string{"\n  ", `{"type":"tool_use","name":"Bash","input":{"command":"ls"}}`})
	resp := col.response()
	if len(resp.Content) != 1 || resp.Content[0].Type != "tool_use" {
		t.Errorf("content = %+v", resp.Content)
	}
}

func TestMessages_ClaudeCodeStyleRequest(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl", emulateTools)
	// A Claude Code-like reply: explanation, then a tool call.
	fixture := filepath.Join(t.TempDir(), "cc.jsonl")
	lines := []string{`{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_cc","model":"claude-sonnet-5-5","usage":{"input_tokens":5}}}}`,
		`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`}
	for _, chunk := range []string{claudeCodeStyleReply[:30], claudeCodeStyleReply[30:90], claudeCodeStyleReply[90:]} {
		b, _ := json.Marshal(map[string]interface{}{"type": "stream_event", "event": map[string]interface{}{
			"type": "content_block_delta", "index": 0, "delta": map[string]interface{}{"type": "text_delta", "text": chunk}}})
		lines = append(lines, string(b))
	}
	lines = append(lines, `{"type":"stream_event","event":{"type":"content_block_stop","index":0}}`,
		`{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":80}}}`,
		`{"type":"stream_event","event":{"type":"message_stop"}}`)
	os.WriteFile(fixture, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
	t.Setenv("FAKE_CLI_FIXTURE", fixture)

	body := `{"model":"claude-sonnet-5-5","stream":true,"max_tokens":32000,
		"system":[{"type":"text","text":"You are Claude Code."}],
		"thinking":{"type":"adaptive","display":"omitted"},"output_config":{"effort":"medium"},
		"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]},
		"tools":[{"name":"Bash","input_schema":{"type":"object","properties":{"command":{"type":"string"}}}}],
		"messages":[{"role":"user","content":[{"type":"text","text":"检查环境"}]},
		            {"role":"system","content":[{"type":"text","text":"# Environment\nPrimary working directory: /work"}]}]}`
	events := readSSE(t, f.post(body))

	var sawTool bool
	var text, stop string
	for _, e := range events {
		switch e.name {
		case "content_block_start":
			if cb := e.data["content_block"].(map[string]interface{}); cb["type"] == "tool_use" && cb["name"] == "Bash" {
				sawTool = true
			}
		case "content_block_delta":
			if d := e.data["delta"].(map[string]interface{}); d["type"] == "text_delta" {
				text += d["text"].(string)
			}
		case "message_delta":
			stop = e.data["delta"].(map[string]interface{})["stop_reason"].(string)
		}
	}
	if !sawTool || stop != "tool_use" || strings.Contains(text, "tool_use") || !strings.HasPrefix(text, "先检查本机环境") {
		t.Errorf("tool=%v stop=%q text=%q", sawTool, stop, text)
	}

	args := f.calls()[0]
	if strings.Contains(args, "Primary working directory") || !strings.Contains(args, "--effort medium") {
		t.Errorf("system message must stay out of the system prompt / effort not passed: %s", args)
	}
	// The system message stays in place: after the user's text.
	content := f.stdinContent()
	text0, _ := content[0].(map[string]interface{})["text"].(string)
	if len(content) != 1 || !strings.HasPrefix(text0, "检查环境") || !strings.Contains(text0, "<client_system_message>\n# Environment\nPrimary working directory: /work\n</client_system_message>") {
		t.Errorf("system message not kept in the user turn: %v", content)
	}
}
