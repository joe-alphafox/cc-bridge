package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests replace the SDK host with a fake one that needs no Node: the
// test binary itself. sdk_test.go runs the real SDK.

const fakeHostEnv = "CC_BRIDGE_TEST_FAKE_SDK_HOST"

func TestMain(m *testing.M) {
	if keySource := os.Getenv(fakeHostEnv); keySource != "" {
		fakeSDKHost(keySource)
		return
	}
	os.Exit(m.Run())
}

// fakeSDKHost speaks the protocol of sdk-host/host.mjs. Every message gets
// the reply "<session>.<turn>"; a message with DIE ends its session instead,
// and one with BACKGROUND is followed by another call of the model.
func fakeSDKHost(keySource string) {
	out := json.NewEncoder(os.Stdout)
	line := func(id string, l interface{}) { out.Encode(map[string]interface{}{"id": id, "line": l}) }
	event := func(id string, e map[string]interface{}) {
		line(id, map[string]interface{}{"type": "stream_event", "event": e})
	}
	reply := func(id, text string) {
		event(id, map[string]interface{}{"type": "message_start", "message": map[string]interface{}{
			"id": "msg_" + text, "role": "assistant", "model": "claude-opus-5-5", "content": []string{}, "usage": map[string]int{"input_tokens": 1}}})
		event(id, map[string]interface{}{"type": "content_block_start", "index": 0, "content_block": map[string]string{"type": "text", "text": ""}})
		event(id, map[string]interface{}{"type": "content_block_delta", "index": 0, "delta": map[string]string{"type": "text_delta", "text": text}})
		event(id, map[string]interface{}{"type": "content_block_stop", "index": 0})
		event(id, map[string]interface{}{"type": "message_delta", "delta": map[string]string{"stop_reason": "end_turn"}, "usage": map[string]int{"output_tokens": 1}})
		event(id, map[string]interface{}{"type": "message_stop"})
		line(id, map[string]interface{}{"type": "result", "subtype": "success", "result": text, "stop_reason": "end_turn"})
	}
	turns := map[string]int{}
	answer := func(id string, message json.RawMessage) {
		if strings.Contains(string(message), "DIE") {
			delete(turns, id)
			out.Encode(map[string]interface{}{"id": id, "closed": true, "error": "died"})
			return
		}
		turns[id]++
		reply(id, fmt.Sprintf("%s.%d", id, turns[id]))
		if strings.Contains(string(message), "BACKGROUND") {
			reply(id, "unasked")
		}
	}
	out.Encode(map[string]bool{"ready": true})
	in := bufio.NewReader(os.Stdin)
	for {
		raw, err := in.ReadBytes('\n')
		if err != nil {
			return
		}
		var c struct {
			Op, ID  string
			Message json.RawMessage
			Spec    struct{ Message json.RawMessage }
		}
		json.Unmarshal(raw, &c)
		if _, open := turns[c.ID]; !open && c.Op != "open" && c.Op != "usage" {
			continue
		}
		switch c.Op {
		case "open":
			turns[c.ID] = 0
			line(c.ID, map[string]interface{}{"type": "system", "subtype": "init", "session_id": "session-" + c.ID, "apiKeySource": keySource})
			answer(c.ID, c.Spec.Message)
		case "user":
			answer(c.ID, c.Message)
		case "usage":
			line(c.ID, map[string]interface{}{
				"type": "control_response",
				"response": map[string]interface{}{
					"subtype":    "success",
					"request_id": "ccbridge_usage",
					"response": map[string]interface{}{
						"subscription_type":     "team",
						"rate_limits_available": true,
						"rate_limits": map[string]interface{}{
							"five_hour": map[string]interface{}{
								"utilization": 42,
								"resets_at":   "2026-12-08T07:09:59+00:00",
							},
							"account_email": "someone@example.com",
						},
					},
				},
			})
			out.Encode(map[string]interface{}{"id": c.ID, "closed": true})
		case "close":
			delete(turns, c.ID)
			out.Encode(map[string]interface{}{"id": c.ID, "closed": true})
		}
	}
}

// newFakeSDK is a bridge with the fake host. keySource is what its sessions
// report as their credential.
func newFakeSDK(t *testing.T, keySource string, mods ...func(*Config)) *fakeCLI {
	t.Helper()
	dir := t.TempDir()
	node := filepath.Join(dir, "node")
	script := fmt.Sprintf("#!/bin/sh\n%s=%q exec '%s'\n", fakeHostEnv, keySource, os.Args[0])
	if err := os.WriteFile(node, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	sdk := &sdkBackend{Node: node, Script: filepath.Join(dir, "host.mjs"), Executable: os.Args[0], SystemPrompt: systemPromptClaudeCode}
	t.Cleanup(sdk.stop)
	return newFakeCLI(t, "text.jsonl", append([]func(*Config){func(c *Config) {
		c.SDK, c.ProjectsDir = sdk, filepath.Join(dir, "projects")
		c.TranscriptMax, c.TranscriptFlush, c.ResidentMax = 8, 100*time.Millisecond, 2
	}}, mods...)...)
}

// talk sends a conversation of texts (user and assistant in turn).
func talk(t *testing.T, f *fakeCLI, extra string, texts ...string) string {
	t.Helper()
	var messages []map[string]string
	for i, s := range texts {
		messages = append(messages, map[string]string{"role": []string{"user", "assistant"}[i%2], "content": s})
	}
	data, _ := json.Marshal(messages)
	msg := decodeMessage(t, f.post(`{"model":"claude-opus-5-5","messages":`+string(data)+extra+`}`))
	if len(msg.Content) != 1 {
		t.Fatalf("content = %+v", msg.Content)
	}
	return msg.Content[0].Text
}

func TestResident_ContinuesOnlyItsOwnConversation(t *testing.T) {
	for name, tc := range map[string]struct {
		extra string // added to the third request
		texts []string
		want  string
	}{
		"next message":      {"", []string{"a", "1.1", "b", "1.2", "c"}, "1.3"},
		"edited history":    {"", []string{"a", "1.1", "B", "1.2", "c"}, "2.1"},
		"edited reply":      {"", []string{"a", "1.1", "b", "other", "c"}, "2.1"},
		"another system":    {`,"system":"other"`, []string{"a", "1.1", "b", "1.2", "c"}, "2.1"},
		"another limit":     {`,"max_tokens":5`, []string{"a", "1.1", "b", "1.2", "c"}, "2.1"},
		"added tool":        {`,"tools":[{"name":"t","input_schema":{"type":"object"}}]`, []string{"a", "1.1", "b", "1.2", "c"}, "2.1"},
		"another effort":    {`,"output_config":{"effort":"low"}`, []string{"a", "1.1", "b", "1.2", "c"}, "2.1"},
		"structured output": {`,"output_config":{"format":{"type":"json_schema","schema":{"type":"object"}}}`, []string{"a", "1.1", "b", "1.2", "c"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeSDK(t, "none")
			talk(t, f, "", "a")
			if got := talk(t, f, "", "a", "1.1", "b"); got != "1.2" {
				t.Fatalf("second turn answered by %s, want the first session", got)
			}
			if tc.want == "" { // the fake host gives no structured output
				data, _ := json.Marshal(tc.texts[4])
				f.post(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"a"},{"role":"assistant","content":"1.1"},{"role":"user","content":"b"},{"role":"assistant","content":"1.2"},{"role":"user","content":` + string(data) + `}]` + tc.extra + `}`).Body.Close()
				if got := talk(t, f, "", tc.texts...); got != "1.3" {
					t.Errorf("answered by %s: the other request must not use the session", got)
				}
				return
			}
			if got := talk(t, f, tc.extra, tc.texts...); got != tc.want {
				t.Errorf("third turn answered by %s, want %s", got, tc.want)
			}
		})
	}
}

func TestResident_LostSessionIsReplaced(t *testing.T) {
	f := newFakeSDK(t, "none")
	talk(t, f, "", "a")
	// The session dies on this message, and so does the one that replaces it.
	resp := f.post(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"a"},{"role":"assistant","content":"1.1"},{"role":"user","content":"DIE"}]}`)
	resp.Body.Close()
	if resp.StatusCode != 500 {
		t.Errorf("status = %d", resp.StatusCode)
	}
	if got := talk(t, f, "", "a", "1.1", "b"); got != "3.1" {
		t.Errorf("answered by %s, want a new session", got)
	}
}

func TestResident_ChangedToolsNeedAnotherProcess(t *testing.T) {
	const one = `{"name":"t","input_schema":{"type":"object"}}`
	for extra, want := range map[string]string{
		`,"tools":[` + one + `]`: "1.2",
		`,"tools":[` + one + `,{"name":"u","input_schema":{"type":"object"}}]`:       "2.1",
		`,"tools":[{"name":"t","description":"d","input_schema":{"type":"object"}}]`: "2.1",
	} {
		f := newFakeSDK(t, "none")
		talk(t, f, `,"tools":[`+one+`]`, "a")
		if got := talk(t, f, extra, "a", "1.1", "b"); got != want {
			t.Errorf("%s: answered by %s, want %s", extra, got, want)
		}
	}
}

// A process that calls the model by itself no longer holds what the client
// sent and got.
func TestResident_SelfActingSessionIsNotReused(t *testing.T) {
	f := newFakeSDK(t, "none")
	talk(t, f, "", "BACKGROUND")
	time.Sleep(200 * time.Millisecond)
	if got := talk(t, f, "", "BACKGROUND", "1.1", "b"); got != "2.1" {
		t.Errorf("answered by %s, want a new session", got)
	}
}

func TestResident_OffAndCLIBackend(t *testing.T) {
	f := newFakeSDK(t, "none", func(c *Config) { c.ResidentMax = 0 })
	talk(t, f, "", "a")
	if got := talk(t, f, "", "a", "1.1", "b"); got != "2.1" {
		t.Errorf("answered by %s with resident sessions off", got)
	}
	if srv := newServer(Config{ResidentMax: 8, TranscriptMax: 8}); srv.residents.enabled() {
		t.Error("the CLI backend cannot keep sessions")
	}
}

// The subscription login (no API key: apiKeySource "none") is what the SDK
// backend expects; a session that reports it is accepted.
func TestSDK_SubscriptionLoginAccepted(t *testing.T) {
	for _, source := range []string{"none", "oauth"} {
		f := newFakeSDK(t, source)
		if got := talk(t, f, "", "a"); got != "1.1" {
			t.Errorf("%s: reply = %q, want the session's answer", source, got)
		}
	}
}

// The SDK backend is for the subscription login. A session whose init line
// reports an API key (apiKeyHelper, a /login managed key, ...) is stopped.
func TestSDK_RefusesAPIKeyLogin(t *testing.T) {
	for _, source := range []string{"ANTHROPIC_API_KEY", "apiKeyHelper", "/login managed key"} {
		f := newFakeSDK(t, source)
		resp := f.post(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"a"}]}`)
		var body ErrorResponse
		json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if resp.StatusCode != 500 || body.Error.Type != "api_error" || !strings.Contains(body.Error.Message, "subscription login") {
			t.Errorf("%s: status = %d, error = %+v", source, resp.StatusCode, body.Error)
		}
	}
}

func TestSDK_SessionEnv(t *testing.T) {
	for k, v := range map[string]string{
		"CLAUDE_CODE_OAUTH_TOKEN": "login", "ANTHROPIC_AUTH_TOKEN": "login", "CLAUDE_CODE_ENTRYPOINT": "cli",
		"CLAUDE_CONFIG_DIR": "/home/user/.claude", "ANTHROPIC_API_KEY": "other", "ANTHROPIC_BASE_URL": "https://proxy.example",
		"CLAUDE_CODE_USE_BEDROCK": "1", "ANTHROPIC_CUSTOM_HEADERS": "x-api-key: nope", "CLAUDE_SECURESTORAGE_CONFIG_DIR": "/elsewhere",
		"KEEP_ME": "yes",
	} {
		t.Setenv(k, v)
	}
	b := &sdkBackend{SystemPrompt: systemPromptClaudeCode}
	env := b.sessionEnv(Config{EnvKeep: []string{"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_ENTRYPOINT",
		"CLAUDE_CONFIG_DIR", "ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL", "KEEP_ME",
		"CLAUDE_CODE_USE_BEDROCK", "ANTHROPIC_CUSTOM_HEADERS", "CLAUDE_SECURESTORAGE_CONFIG_DIR"}}, nil)
	for k, want := range map[string]string{
		// A subscription token and the config dir where the login lives pass.
		"CLAUDE_CODE_OAUTH_TOKEN": "login", "CLAUDE_CONFIG_DIR": "/home/user/.claude",
		// API keys, other providers and the identity do not.
		"ANTHROPIC_API_KEY": "", "ANTHROPIC_AUTH_TOKEN": "", "CLAUDE_CODE_ENTRYPOINT": "claude-desktop",
		"CLAUDE_CODE_USE_BEDROCK": "", "ANTHROPIC_CUSTOM_HEADERS": "", "CLAUDE_SECURESTORAGE_CONFIG_DIR": "",
		"ANTHROPIC_BASE_URL": "https://proxy.example", "KEEP_ME": "yes",
		"CLAUDE_CODE_DISABLE_AUTO_MEMORY": "1",
	} {
		if env[k] != want {
			t.Errorf("%s = %q, want %q", k, env[k], want)
		}
	}
	// Without CC_BRIDGE_CLI_ENV_KEEP the login token and the endpoint are
	// stripped, as for the CLI backend; the login in the config dir remains.
	env = b.sessionEnv(Config{}, nil)
	for k, want := range map[string]string{
		"CLAUDE_CODE_OAUTH_TOKEN": "", "ANTHROPIC_BASE_URL": "", "ANTHROPIC_API_KEY": "",
		"CLAUDE_CONFIG_DIR": "/home/user/.claude", "CLAUDE_CODE_ENTRYPOINT": "claude-desktop",
	} {
		if env[k] != want {
			t.Errorf("without EnvKeep: %s = %q, want %q", k, env[k], want)
		}
	}
}

func TestSDKFromEnv(t *testing.T) {
	script := filepath.Join(t.TempDir(), "host.mjs")
	if err := os.WriteFile(script, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CC_BRIDGE_SDK_HOST", script)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-api03-x") // not used by the SDK backend
	const cliPath = "/opt/claude/claude"
	for _, tc := range []struct{ backend, prompt, wantPrompt, cliPath, err string }{
		{"cli", "", systemPromptClient, "", ""},
		{"cli", "client", systemPromptClient, "", ""},
		{"cli", "claude_code", "", "", "needs the SDK backend"},
		{"sdk", "", systemPromptClaudeCode, cliPath, ""},
		{"sdk", "client", systemPromptClient, cliPath, ""},
		{"sdk", "claude_code", systemPromptClaudeCode, cliPath, ""},
		{"sdk", "", "", "", "needs the machine's Claude Code CLI"},
		{"sdk", "mine", "", cliPath, "unknown system prompt"},
		{"SDK", "", "", cliPath, "unknown backend"},
	} {
		sdk, err := sdkFromEnv(tc.backend, tc.prompt, tc.cliPath)
		if (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%+v: err = %v", tc, err)
		}
		if err == nil && (sdk != nil) != (tc.backend == "sdk") {
			t.Errorf("%+v: backend = %+v", tc, sdk)
		}
		if sdk != nil && sdk.SystemPrompt != tc.wantPrompt {
			t.Errorf("%+v: system prompt = %q, want %q", tc, sdk.SystemPrompt, tc.wantPrompt)
		}
		if sdk != nil && sdk.Executable != tc.cliPath {
			t.Errorf("%+v: CLI = %q, want the machine's %q", tc, sdk.Executable, tc.cliPath)
		}
	}
	t.Setenv("CC_BRIDGE_SDK_HOST", script+".missing")
	if _, err := sdkFromEnv("sdk", "", cliPath); err == nil || !strings.Contains(err.Error(), "make sdk-host") {
		t.Errorf("missing host script: err = %v", err)
	}
}

// One-off requests must not push out the conversations that go on.
func TestResident_VictimIsAOneOffRequest(t *testing.T) {
	now := time.Now()
	rp := newResidentPool(4, 0)
	for key, r := range map[string]*residentRun{
		"old chat":     {turns: 5, used: now.Add(-3 * time.Minute)},
		"old one-off":  {turns: 1, used: now.Add(-2 * time.Minute)},
		"new one-off":  {turns: 1, used: now.Add(-time.Minute)},
		"current chat": {turns: 2, used: now},
	} {
		r.key = key
		rp.runs[key] = r
	}
	for _, want := range []string{"old one-off", "new one-off", "old chat", "current chat"} {
		v := rp.victim()
		if v.key != want {
			t.Errorf("victim = %s, want %s", v.key, want)
		}
		delete(rp.runs, want)
	}
}
