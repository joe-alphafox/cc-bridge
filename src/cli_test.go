package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestResolveModel(t *testing.T) {
	tests := []struct {
		model, mode, primary, fallback string
	}{
		{"haiku", "passthrough", "haiku", ""},
		{"default", "passthrough", "default", ""},
		{"Fable", "passthrough", "fable", ""},
		{"claude-fable-5-2", "passthrough", "claude-fable-5-2", "fable"},
		{"claude-opus-5-5", "passthrough", "claude-opus-5-5", "opus"},
		{"claude-3-5-haiku-20241022", "passthrough", "claude-3-5-haiku-20241022", "haiku"},
		{"claude-nonexistent-9", "passthrough", "claude-nonexistent-9", ""},
		{"gpt-4o", "passthrough", "", ""},
		{"opus-latest", "passthrough", "opus", ""},
		{"claude-fable-5-2", "alias", "fable", ""},
		{"claude-sonnet-4-20250514", "alias", "sonnet", ""},
		{"whatever", "alias", "sonnet", ""},
	}
	for _, tt := range tests {
		p, f := resolveModel(tt.model, tt.mode)
		if p != tt.primary || f != tt.fallback {
			t.Errorf("resolveModel(%q, %q) = (%q, %q), want (%q, %q)", tt.model, tt.mode, p, f, tt.primary, tt.fallback)
		}
	}
}

func TestResolveEffort(t *testing.T) {
	budget := func(n int) AnthropicRequest {
		return AnthropicRequest{Thinking: &ThinkingConfig{Type: "enabled", BudgetTokens: n}}
	}
	tests := []struct {
		name string
		req  AnthropicRequest
		want string
	}{
		{"none", AnthropicRequest{}, ""},
		{"output_config", AnthropicRequest{OutputConfig: &OutputConfig{Effort: "xhigh"}}, "xhigh"},
		{"invalid effort ignored", AnthropicRequest{OutputConfig: &OutputConfig{Effort: "turbo"}}, ""},
		{"small budget", budget(1024), "low"},
		{"medium budget", budget(10000), "medium"},
		{"large budget", budget(20000), "high"},
		{"huge budget", budget(100000), "max"},
		{"adaptive", AnthropicRequest{Thinking: &ThinkingConfig{Type: "adaptive"}}, ""},
		{"disabled", AnthropicRequest{Thinking: &ThinkingConfig{Type: "disabled", BudgetTokens: 5000}}, ""},
	}
	for _, tt := range tests {
		if got := resolveEffort(tt.req); got != tt.want {
			t.Errorf("%s: resolveEffort = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestBuildCLIArgs(t *testing.T) {
	args := buildCLIArgs(runSpec{Model: "opus", Effort: "high", System: "sys",
		Schema: map[string]interface{}{"type": "object"}})
	joined := strings.Join(args, "\x00")
	for _, pair := range [][2]string{
		{"--model", "opus"}, {"--tools", ""}, {"--setting-sources", ""}, {"--await-initialize", "--name"},
		{"--name", sessionName}, {"--effort", "high"}, {"--input-format", "stream-json"},
		{"--output-format", "stream-json"}, {"--permission-mode", "dontAsk"},
	} {
		if !strings.Contains(joined, pair[0]+"\x00"+pair[1]) {
			t.Errorf("missing %s %q in %q", pair[0], pair[1], args)
		}
	}
	// The system prompt and the schema go in the initialize request.
	for _, bad := range []string{"--dangerously-skip-permissions", "--append-system-prompt", "--add-dir", "--system-prompt", "--json-schema", "sys", "object"} {
		if strings.Contains(joined, bad) {
			t.Errorf("unexpected %s", bad)
		}
	}
	if strings.Contains(strings.Join(buildCLIArgs(runSpec{Model: "haiku"}), " "), "--effort") {
		t.Error("--effort should be omitted when not requested")
	}
}

func TestSystemText(t *testing.T) {
	tests := map[string]string{
		``:        "",
		`null`:    "",
		`"plain"`: "plain",
		`[{"type":"text","text":"a"},{"type":"text","text":"b","cache_control":{"type":"ephemeral"}}]`: "a\n\nb",
	}
	for raw, want := range tests {
		req := AnthropicRequest{System: json.RawMessage(raw)}
		if got := req.SystemText(); got != want {
			t.Errorf("SystemText(%s) = %q, want %q", raw, got, want)
		}
	}
}

func TestJSONSchemaSources(t *testing.T) {
	schema := map[string]interface{}{"type": "object"}
	if (AnthropicRequest{OutputConfig: &OutputConfig{Format: &OutputFormat{Type: "json_schema", Schema: schema}}}).JSONSchema() == nil {
		t.Error("output_config.format not recognised")
	}
	if (AnthropicRequest{OutputFormat: &OutputFormat{Type: "json_schema", Schema: schema}}).JSONSchema() == nil {
		t.Error("legacy output_format not recognised")
	}
	if (AnthropicRequest{}).JSONSchema() != nil {
		t.Error("no schema expected")
	}
}

func TestBuildUserContent(t *testing.T) {
	t.Run("single message is passed as-is", func(t *testing.T) {
		blocks, err := buildUserContent([]Message{{Role: "user", Content: "hello"}})
		if err != nil || len(blocks) != 1 || blocks[0]["text"] != "hello" {
			t.Fatalf("blocks = %v, err = %v", blocks, err)
		}
	})

	t.Run("documents keep title, drop cache_control", func(t *testing.T) {
		blocks, err := buildUserContent([]Message{{Role: "user", Content: []interface{}{
			map[string]interface{}{"type": "document", "title": "Report", "cache_control": map[string]interface{}{"type": "ephemeral"},
				"source": map[string]interface{}{"type": "base64", "media_type": "application/pdf", "data": "JVBERi0="}},
			map[string]interface{}{"type": "text", "text": "Summarise"},
		}}})
		if err != nil || len(blocks) != 2 {
			t.Fatalf("blocks = %v, err = %v", blocks, err)
		}
		if blocks[0]["type"] != "document" || blocks[0]["title"] != "Report" || blocks[0]["cache_control"] != nil {
			t.Errorf("document block = %v", blocks[0])
		}
	})

	t.Run("tool history becomes text, tool_result images stay images", func(t *testing.T) {
		blocks, err := buildUserContent([]Message{
			{Role: "user", Content: "Weather?"},
			{Role: "assistant", Content: []interface{}{
				map[string]interface{}{"type": "thinking", "thinking": "hmm", "signature": "x"},
				map[string]interface{}{"type": "tool_use", "id": "toolu_1", "name": "get_weather", "input": map[string]interface{}{"location": "Paris"}},
			}},
			{Role: "user", Content: []interface{}{
				map[string]interface{}{"type": "tool_result", "tool_use_id": "toolu_1", "content": []interface{}{
					map[string]interface{}{"type": "text", "text": "Sunny"},
					map[string]interface{}{"type": "image", "source": map[string]interface{}{"type": "base64", "media_type": "image/png", "data": "AA=="}},
				}},
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(blocks) != 2 || blocks[1]["type"] != "image" {
			t.Fatalf("blocks = %v", blocks)
		}
		text := blocks[0]["text"].(string)
		for _, want := range []string{`"name":"get_weather"`, "[Tool result for toolu_1]:", "Sunny"} {
			if !strings.Contains(text, want) {
				t.Errorf("missing %q in %s", want, text)
			}
		}
		if strings.Contains(text, "hmm") {
			t.Error("thinking from history must not be replayed")
		}
	})

	t.Run("assistant prefill gets an instruction", func(t *testing.T) {
		blocks, _ := buildUserContent([]Message{{Role: "user", Content: "Write JSON"}, {Role: "assistant", Content: "{"}})
		if !strings.Contains(blocks[0]["text"].(string), prefillInstruction) {
			t.Errorf("prefill instruction missing: %v", blocks)
		}
	})
}

func TestContentBlockMarshal(t *testing.T) {
	tests := []struct {
		block ContentBlock
		want  string
	}{
		{ContentBlock{Type: "text"}, `{"text":"","type":"text"}`},
		{ContentBlock{Type: "thinking", Signature: "s"}, `{"signature":"s","thinking":"","type":"thinking"}`},
		{ContentBlock{Type: "tool_use", ID: "t", Name: "n"}, `{"id":"t","input":{},"name":"n","type":"tool_use"}`},
	}
	for _, tt := range tests {
		got, _ := json.Marshal(tt.block)
		if string(got) != tt.want {
			t.Errorf("marshal %+v = %s, want %s", tt.block, got, tt.want)
		}
	}
}

func TestRelay_NonASCIIAndIndexRenumbering(t *testing.T) {
	col := newCollector()
	r := newRelay(col, relayOptions{})
	events := []string{
		`{"type":"message_start","message":{"id":"msg_x","model":"m","usage":{"input_tokens":5}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"secret"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"你好，"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"世界🌍"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`,
		`{"type":"message_stop"}`,
	}
	for i, e := range events {
		ended, err := r.handle(json.RawMessage(e))
		if err != nil {
			t.Fatal(err)
		}
		// A final stop reason ends the message at message_delta.
		if ended != (i == len(events)-2) {
			t.Fatalf("event %d: ended = %v", i, ended)
		}
		if ended {
			break
		}
	}
	if err := r.finish(""); err != nil {
		t.Fatal(err)
	}
	resp := col.response()
	if len(resp.Content) != 1 || resp.Content[0].Text != "你好，世界🌍" || !utf8.ValidString(resp.Content[0].Text) {
		t.Errorf("content = %+v", resp.Content)
	}
	if resp.Usage.InputTokens != 5 || resp.Usage.OutputTokens != 7 || resp.StopReason != "end_turn" || resp.ID != "msg_x" {
		t.Errorf("resp = %+v", resp)
	}
}

func TestTruncateKeepsUTF8(t *testing.T) {
	s := strings.Repeat("中", 10)
	for n := 1; n < len(s); n++ {
		if got := truncate(s, n); !utf8.ValidString(got) {
			t.Fatalf("truncate(%d) produced invalid UTF-8: %q", n, got)
		}
	}
}

func TestIsLoopbackHost(t *testing.T) {
	for host, want := range map[string]bool{
		"127.0.0.1": true, "::1": true, "localhost": true,
		"0.0.0.0": false, "": false, "192.168.1.5": false, "::": false,
	} {
		if got := isLoopbackHost(host); got != want {
			t.Errorf("isLoopbackHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestGeneratedIDsAreUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		id := generateToolID()
		if seen[id] {
			t.Fatalf("duplicate id %s", id)
		}
		seen[id] = true
	}
	// IDs take the Messages API's form: its prefix, then the random part.
	if id := generateMessageID(); !regexp.MustCompile(`^msg_[A-Za-z0-9]{24}$`).MatchString(id) {
		t.Errorf("message id %q", id)
	}
	if id := generateToolID(); !regexp.MustCompile(`^toolu_[A-Za-z0-9]{24}$`).MatchString(id) {
		t.Errorf("tool id %q", id)
	}
}

type eventRecorder struct{ events []string }

func (e *eventRecorder) send(event string, p map[string]interface{}) error {
	if event == "content_block_delta" {
		d, _ := json.Marshal(p["delta"])
		event += " " + string(d)
	}
	e.events = append(e.events, event)
	return nil
}

// Thinking arrives as progress updates without text. The stream must not go
// silent: updates are forwarded when the client asked for them, otherwise
// the bridge sends pings (throttled).
func TestRelay_ThinkingUpdatesKeepStreamAlive(t *testing.T) {
	events := []string{
		`{"type":"message_start","message":{"id":"msg_x","model":"m","usage":{"input_tokens":5}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"ping"}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"","estimated_tokens":50}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"","estimated_tokens":null}}`,
	}
	run := func(opts relayOptions, wait time.Duration) []string {
		rec := &eventRecorder{}
		r := newRelay(rec, opts)
		for _, e := range events {
			if _, err := r.handle(json.RawMessage(e)); err != nil {
				t.Fatal(err)
			}
			time.Sleep(wait)
		}
		return rec.events
	}

	got := run(relayOptions{includeThinking: true, thinkingUpdates: true}, 0)
	want := []string{"message_start", "content_block_start", "ping",
		`content_block_delta {"estimated_tokens":50,"thinking":"","type":"thinking_delta"}`,
		`content_block_delta {"thinking":"","type":"thinking_delta"}`}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("updates:\n got %v\nwant %v", got, want)
	}

	// Display not "updates": pings, at most one per pingInterval.
	got = run(relayOptions{includeThinking: true}, 0)
	if strings.Join(got, "|") != "message_start|content_block_start|ping" {
		t.Errorf("no updates: %v", got)
	}
	// Thinking not requested: the block is dropped, the stream still pings.
	got = run(relayOptions{}, pingInterval/2+10*time.Millisecond)
	if strings.Join(got, "|") != "message_start|ping|ping" {
		t.Errorf("no thinking: %v", got)
	}
}

// The system prompt passed to the CLI must start with the attribution line,
// or the CLI uses a server-side thread and the history misses the cache.
func TestWithRelayNotice_StartsWithMarker(t *testing.T) {
	for _, in := range []string{"", "Be terse.", "x-anthropic-billing-header: cc_version=1; cc_entrypoint=sdk-cli;\n\nYou are Claude Code."} {
		out := withRelayNotice(in)
		if !strings.HasPrefix(out, relayMarker) || strings.Count(out, relayMarker) != 1 || !strings.HasSuffix(out, relayNotice) {
			t.Errorf("withRelayNotice(%q) = %q", in, out)
		}
	}
	// The client's attribution line changes with every prompt; it must not
	// reach the (cached) system prompt.
	a := withRelayNotice("x-anthropic-billing-header: cc_version=2.1.339.e3f; cc_prompt_index=1; cch=11111;\n\nYou are Claude Code.")
	b := withRelayNotice("x-anthropic-billing-header: cc_version=2.1.339.e3f; cc_prompt_index=2; cch=22222;\n\nYou are Claude Code.")
	if a != b || !strings.HasPrefix(a, relayMarker+"\n\nYou are Claude Code.") {
		t.Errorf("attribution line not normalized:\n%q\n%q", a, b)
	}
}

func TestHasClaudeCodeSystemPrompt(t *testing.T) {
	for _, tc := range []struct {
		name, system string
		want         bool
	}{
		{"official prompt", "x-anthropic-billing-header: cc_version=2.1.358; cc_entrypoint=cli;\n\nYou are Claude Code, Anthropic's official CLI for Claude.", true},
		{"attribution header", "x-anthropic-billing-header: cc_version=2.1.358; cc_entrypoint=cli;", true},
		{"generic client", "You are a helpful assistant.", false},
		{"phrase inside a sentence", "Do not claim You are Claude Code.", false},
	} {
		if got := hasClaudeCodeSystemPrompt(tc.system); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A system prompt far over Linux's 128 KiB limit for a single argument
// ("argument list too long") reaches the CLI whole, in the initialize request.
func TestMessages_LargeSystemPrompt(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl")
	system := strings.Repeat("Follow the house style for every reply. ", 5000) + "END-OF-SYSTEM"
	body, _ := json.Marshal(map[string]interface{}{
		"model": "claude-haiku-5-5", "max_tokens": 100, "system": system,
		"messages": []map[string]interface{}{{"role": "user", "content": "Say hi"}},
	})
	msg := decodeMessage(t, f.post(string(body)))
	if len(msg.Content) != 1 || msg.Content[0].Text != "Hello there, friend!" {
		t.Fatalf("content = %+v", msg.Content)
	}
	if got := f.system(); got != withRelayNotice(system) {
		t.Errorf("CLI got a different system prompt (%d bytes, want %d)", len(got), len(withRelayNotice(system)))
	}
	if args := f.calls()[0]; strings.Contains(args, "END-OF-SYSTEM") || len(args) > 4096 {
		t.Errorf("the system prompt must not be an argument (%d bytes of arguments)", len(args))
	}
}

// A CLI that rejects the initialize request fails the request with its reason.
func TestMessages_InitializeRejected(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl")
	t.Setenv("FAKE_CLI_INIT_ERROR", "bad systemPrompt")
	resp := f.post(`{"model":"haiku","messages":[{"role":"user","content":"hi"}]}`)
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusInternalServerError || !strings.Contains(string(data), "initialize request: bad systemPrompt") {
		t.Errorf("status %d: %s", resp.StatusCode, data)
	}
}

// A CLI failure reaches the client as Anthropic's 500, named by the request ID
// the response header carries. Its stderr, which can name local paths, stays
// in the bridge's log.
func TestMessages_CLIFailureKeepsStderrInTheLog(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl")
	t.Setenv("FAKE_CLI_STDERR", "Error: cannot read /home/operator/.claude/settings.json")
	resp := f.post(`{"model":"haiku","messages":[{"role":"user","content":"hi"}]}`)
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusInternalServerError || strings.Contains(string(data), "/home/operator") {
		t.Fatalf("status %d: %s", resp.StatusCode, data)
	}
	var body ErrorResponse
	if err := json.Unmarshal(data, &body); err != nil {
		t.Fatal(err)
	}
	id := resp.Header.Get("request-id")
	if !strings.HasPrefix(id, "req_") || body.RequestID != id || body.Error.Type != "api_error" {
		t.Errorf("request-id %q, body %+v", id, body)
	}
}

func TestInitRequest(t *testing.T) {
	line, err := initRequest(runSpec{System: "Be <brief> & kind", Schema: map[string]interface{}{"type": "object"}})
	if err != nil || !bytes.HasSuffix(line, []byte("\n")) || bytes.Count(line, []byte("\n")) != 1 {
		t.Fatalf("line = %q, %v", line, err)
	}
	var msg struct {
		Type      string `json:"type"`
		RequestID string `json:"request_id"`
		Request   struct {
			Subtype      string                 `json:"subtype"`
			SystemPrompt []string               `json:"systemPrompt"`
			JSONSchema   map[string]interface{} `json:"jsonSchema"`
		} `json:"request"`
	}
	if err := json.Unmarshal(line, &msg); err != nil {
		t.Fatal(err)
	}
	if msg.Type != "control_request" || msg.RequestID != runInitID || msg.Request.Subtype != "initialize" ||
		len(msg.Request.SystemPrompt) != 1 || msg.Request.SystemPrompt[0] != "Be <brief> & kind" || msg.Request.JSONSchema["type"] != "object" {
		t.Errorf("initialize request = %+v", msg)
	}
	line, _ = initRequest(runSpec{System: "x"})
	if bytes.Contains(line, []byte("jsonSchema")) {
		t.Errorf("no schema expected: %s", line)
	}
}
