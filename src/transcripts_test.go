package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newReuseCLI is a fake CLI with transcript reuse on: the fake writes its
// transcript (FAKE_CLI_PROJECTS) like the CLI does.
func newReuseCLI(t *testing.T, fixture string, mods ...func(*Config)) *fakeCLI {
	t.Helper()
	projects := t.TempDir()
	t.Setenv("FAKE_CLI_PROJECTS", projects)
	return newFakeCLI(t, fixture, append([]func(*Config){func(c *Config) {
		c.TranscriptMax, c.TranscriptTTL, c.ProjectsDir = 8, time.Minute, projects
	}}, mods...)...)
}

// waitStored waits until the store holds n transcripts that got their reply.
func waitStored(t *testing.T, f *fakeCLI, n int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for f.server.transcripts.stats().Stored < n {
		if time.Now().After(deadline) {
			t.Fatalf("transcripts = %+v, want %d stored", f.server.transcripts.stats(), n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// resumedFile returns the --resume argument of a call, or "".
func resumedFile(call string) string {
	fields := strings.Fields(call)
	for i, a := range fields {
		if a == "--resume" && i+1 < len(fields) {
			return fields[i+1]
		}
	}
	return ""
}

func replyJSON(t *testing.T, msg AnthropicResponse) string {
	t.Helper()
	data, err := json.Marshal(msg.Content)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestTranscriptReuse_ResumesTheCLIsOwnTranscript(t *testing.T) {
	f := newReuseCLI(t, "text.jsonl")
	first := decodeMessage(t, f.post(`{"model":"haiku","messages":[{"role":"user","content":"hi"}]}`))
	if strings.Contains(f.calls()[0], "--no-session-persistence") {
		t.Fatalf("reuse needs the CLI's transcript: %s", f.calls()[0])
	}
	waitStored(t, f, 1)
	// The new session's transcript was moved into the session directory.
	kept, _ := filepath.Glob(filepath.Join(f.server.cfg.SessionDir, "fake-*.jsonl"))
	if len(kept) != 1 {
		t.Fatalf("kept transcripts = %v", kept)
	}

	// The client sends the history back with the reply, as Claude Code does
	// (cache_control moved, a string user message).
	body := `{"model":"haiku","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]},
		{"role":"assistant","content":` + replyJSON(t, first) + `},
		{"role":"user","content":[{"type":"text","text":"more","cache_control":{"type":"ephemeral"}}]}]}`
	decodeMessage(t, f.post(body))
	call := f.calls()[1]
	if resumedFile(call) != kept[0] {
		t.Fatalf("second run must resume the CLI's transcript %s: %s", kept[0], call)
	}
	if msg := f.stdinMessage(); !strings.Contains(string(mustJSON(t, msg)), `"more"`) {
		t.Errorf("new user message not on stdin: %v", msg)
	}
	if st := f.server.transcripts.stats(); st.Reused != 1 {
		t.Errorf("transcripts = %+v", st)
	}
	// Its transcript is kept again for the next request.
	waitStored(t, f, 2)
}

func TestTranscriptReuse_EditedHistoryFallsBack(t *testing.T) {
	f := newReuseCLI(t, "text.jsonl")
	decodeMessage(t, f.post(`{"model":"haiku","messages":[{"role":"user","content":"hi"}]}`))
	waitStored(t, f, 1)
	kept, _ := filepath.Glob(filepath.Join(f.server.cfg.SessionDir, "fake-*.jsonl"))

	decodeMessage(t, f.post(`{"model":"haiku","messages":[{"role":"user","content":"hi"},
		{"role":"assistant","content":"an edited reply"},{"role":"user","content":"more"}]}`))
	call := f.calls()[1]
	if got := resumedFile(call); got == "" || len(kept) != 1 || got == kept[0] {
		t.Fatalf("an edited history must resume a session file written from the messages: %s (kept %v)", call, kept)
	}
	if roles, _ := f.sessionContent(); strings.Join(roles, ",") != "user,assistant,user" {
		t.Errorf("conversation given to the CLI = %v", roles)
	}
	if st := f.server.transcripts.stats(); st.Missed != 1 || st.Reused != 0 {
		t.Errorf("transcripts = %+v", st)
	}
	// The fallback run's own transcript is kept in turn.
	waitStored(t, f, 2)
}

func TestTranscriptReuse_AppendsToolResults(t *testing.T) {
	f := newReuseCLI(t, "native_tool.jsonl", func(c *Config) { c.ParkMax = 0 })
	tools := `"tools":[{"name":"get_weather","description":"Weather","input_schema":{"type":"object","properties":{"location":{"type":"string"}}}}]`
	first := decodeMessage(t, f.post(`{"model":"haiku",`+tools+`,"messages":[{"role":"user","content":"weather in Tokyo?"}]}`))
	if first.StopReason != "tool_use" {
		t.Fatalf("first = %+v", first)
	}
	waitStored(t, f, 1)
	call := first.Content[len(first.Content)-1]

	decodeMessage(t, f.post(`{"model":"haiku",`+tools+`,"messages":[{"role":"user","content":"weather in Tokyo?"},
		{"role":"assistant","content":`+replyJSON(t, first)+`},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"`+call.ID+`","content":"sunny"}]}]}`))
	run := f.calls()[1]
	if resumedFile(run) == "" || !strings.HasPrefix(filepath.Base(resumedFile(run)), "fake-") {
		t.Fatalf("tool results must go to the CLI's transcript: %s", run)
	}
	env, _ := os.ReadFile(f.envAll)
	if !strings.Contains(string(env), "CLAUDE_CODE_RESUME_INTERRUPTED_TURN=1") {
		t.Errorf("tool results are answered as an interrupted turn: %s", env)
	}
	if _, err := os.Stat(f.stdin); err == nil {
		t.Error("no user message on stdin expected")
	}
	entries := f.sessionEntries()
	last := entries[len(entries)-1]
	prev := entries[len(entries)-2]
	content, _ := json.Marshal(last["message"])
	if last["type"] != "user" || last["parentUuid"] != prev["uuid"] || prev["type"] != "assistant" ||
		!strings.Contains(string(content), `"tool_use_id":"`+call.ID+`"`) || !strings.Contains(string(content), "sunny") {
		t.Errorf("appended entry = %v after %v", last, prev["uuid"])
	}
}

func TestTranscriptReuse_UnwrittenTranscriptIsNotKept(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl", func(c *Config) {
		c.TranscriptMax, c.ProjectsDir, c.TranscriptFlush = 8, t.TempDir(), 300*time.Millisecond
	})
	decodeMessage(t, f.post(`{"model":"haiku","messages":[{"role":"user","content":"hi"}]}`))
	deadline := time.Now().Add(3 * time.Second)
	for f.server.transcripts.stats().Unflushed < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("transcripts = %+v", f.server.transcripts.stats())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st := f.server.transcripts.stats(); st.Waiting != 0 || st.Stored != 0 {
		t.Errorf("transcripts = %+v", st)
	}
}

func TestTranscriptReuse_OffKeepsNoSessionPersistence(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl")
	decodeMessage(t, f.post(`{"model":"haiku","messages":[{"role":"user","content":"hi"}]}`))
	if !strings.Contains(f.calls()[0], "--no-session-persistence") {
		t.Errorf("reuse off: %s", f.calls()[0])
	}
}

func TestConversationKey_Canonical(t *testing.T) {
	a := []Message{
		{Role: "user", Content: "hi"},
		{Role: "assistant", Content: []interface{}{
			map[string]interface{}{"type": "thinking", "thinking": "a summary", "signature": "sig"},
			map[string]interface{}{"type": "text", "text": "hello"},
			map[string]interface{}{"type": "tool_use", "id": "toolu_1", "name": "Bash", "input": map[string]interface{}{"command": "ls"}},
		}},
	}
	b := []Message{
		{Role: "user", Content: []interface{}{map[string]interface{}{"type": "text", "text": "hi", "cache_control": map[string]interface{}{"type": "ephemeral"}}}},
		{Role: "assistant", Content: []interface{}{
			map[string]interface{}{"type": "thinking", "thinking": "", "signature": "sig"},
			map[string]interface{}{"type": "text", "text": ""},
			map[string]interface{}{"type": "text", "text": "hello"},
			map[string]interface{}{"type": "tool_use", "id": "toolu_1", "name": "Bash", "input": map[string]interface{}{"command": "ls"}},
		}},
	}
	if conversationKey("m", true, a) != conversationKey("m", true, b) {
		t.Error("cache_control, an empty text block and the thinking summary must not change the key")
	}
	for name, k := range map[string]string{
		"model":        conversationKey("other", true, a),
		"native tools": conversationKey("m", false, a),
		"history":      conversationKey("m", true, a[:1]),
	} {
		if k == conversationKey("m", true, a) {
			t.Errorf("%s must change the key", name)
		}
	}
}

func TestAppendToolResults_RefusesAnAnsweredCall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	lines := `{"type":"user","uuid":"u1","message":{"role":"user","content":"hi"}}
{"type":"assistant","uuid":"a1","sessionId":"s","cwd":"/work","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"x","input":{}}]}}
`
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	result := []map[string]interface{}{{"type": "tool_result", "tool_use_id": "toolu_1", "content": "ok"}}
	if err := appendToolResults(path, result); err != nil {
		t.Fatalf("pending call: %v", err)
	}
	// The CLI's own (aborted) result after the call: the model would see it.
	aborted := lines + `{"type":"user","uuid":"u2","parentUuid":"a1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"Tool permission request failed: AbortError"}]}}
`
	if err := os.WriteFile(path, []byte(aborted), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := appendToolResults(path, result); err == nil {
		t.Error("a call the CLI answered itself must not be answered again")
	}
}

func TestReplyScan_ReadsWhatWasAppended(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.jsonl")
	entry := func(index int) string {
		return `{"type":"assistant","uuid":"a","apiBlockIndex":` + string(rune('0'+index)) + `,"message":{"id":"msg_1","role":"assistant"}}` + "\n"
	}
	// An entry of the same message before the run's offset is not the reply
	// (it proves the scan starts at the offset).
	before := `{"type":"user","uuid":"u","message":{"role":"user","content":"hi"}}` + "\n" + entry(1)
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	scan := newReplyScan(path, int64(len(before)), "msg_1")
	if scan.poll(2) {
		t.Fatal("entries before the offset must not count")
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	second := entry(1)
	f.WriteString(entry(0) + second[:20]) // the CLI is still writing the second entry
	if scan.poll(2) {
		t.Fatal("an incomplete line must not count")
	}
	f.WriteString(second[20:])
	if !scan.poll(2) {
		t.Fatalf("both blocks written: %+v", scan)
	}
	if scan.seen != 2 {
		t.Errorf("seen = %d: the completed line was counted twice or not at all", scan.seen)
	}
}

func TestReplyScan_RewrittenFileIsReadAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 100)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	scan := newReplyScan(path, 101, "msg_1")
	reply := `{"type":"assistant","uuid":"a","apiBlockIndex":0,"message":{"id":"msg_1"}}` + "\n"
	if err := os.WriteFile(path, []byte(reply), 0o600); err != nil { // shorter than the offset
		t.Fatal(err)
	}
	if !scan.poll(1) {
		t.Error("a file shorter than the offset must be read from its start")
	}
}

func TestReplyScan_OffsetInsideALine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.jsonl")
	// The size before the run can fall inside a line the CLI was writing
	// then; the rest of that line is not an entry of the reply.
	content := `{"type":"last-prompt","msg":"msg_1 mentioned"}` + "\n" +
		`{"type":"assistant","uuid":"a","apiBlockIndex":0,"message":{"id":"msg_1"}}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if !newReplyScan(path, 10, "msg_1").poll(1) {
		t.Error("the reply after a partial first line must be found")
	}
}
