package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func withCacheTTL(ttl string) func(*Config) { return func(c *Config) { c.CacheTTL = ttl } }

// cacheControls returns the index and cache_control of every block of the
// message sent on stdin that carries one.
func cacheControls(t *testing.T, f *fakeCLI) map[int]interface{} {
	t.Helper()
	out := map[int]interface{}{}
	for i, b := range f.stdinContent() {
		if cc, ok := b.(map[string]interface{})["cache_control"]; ok {
			out[i] = cc
		}
	}
	return out
}

func TestClientPrefixMarker_FollowsTheCLIsTTL(t *testing.T) {
	for ttl, want := range map[string]map[string]interface{}{
		"1h":   {"type": "ephemeral", "ttl": "1h"},
		"5m":   {"type": "ephemeral"},
		"auto": nil,
		"":     nil,
	} {
		if got := clientPrefixMarker(ttl); !reflect.DeepEqual(got, want) {
			t.Errorf("clientPrefixMarker(%q) = %v, want %v", ttl, got, want)
		}
	}
}

// Claude Code's auto-mode classifier sends its instructions and the
// conversation so far as user messages, again with blocks appended for every
// tool call. The last block it sent gets the breakpoint, so the next request
// reads everything up to it; the host note after it gets none.
func TestCacheMarker_SingleUserMessageMarksTheClientsLastBlock(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl", withCacheTTL("1h"))
	decodeMessage(t, f.post(`{"model":"claude-haiku-5-5","max_tokens":100,"system":"Classify.","messages":[
		{"role":"user","content":[{"type":"text","text":"Rules"}]},
		{"role":"user","content":[{"type":"text","text":"action 1"},{"type":"text","text":"action 2","cache_control":{"type":"ephemeral"}}]}]}`))

	content := f.stdinContent()
	if len(content) != 4 {
		t.Fatalf("stdin content = %v, want the three client blocks and the host note", content)
	}
	want := map[int]interface{}{2: map[string]interface{}{"type": "ephemeral", "ttl": "1h"}}
	if got := cacheControls(t, f); !reflect.DeepEqual(got, want) {
		t.Errorf("cache_control by block = %v, want %v", got, want)
	}
	if note, _ := content[3].(map[string]interface{})["text"].(string); !strings.Contains(note, "Relay note") {
		t.Errorf("last block must be the host note: %v", content[3])
	}
	if strings.Contains(f.calls()[0], "--resume") {
		t.Errorf("a single message needs no session file: %s", f.calls()[0])
	}
}

// Anywhere the CLI can make a second API call, the marker would be a fifth
// breakpoint once the conversation holds an assistant message.
func TestCacheMarker_NotAddedWhereTheCLICanCallAgain(t *testing.T) {
	for _, c := range []struct {
		name, fixture, ttl, body string
	}{
		{"cache ttl auto", "text.jsonl", "auto",
			`{"model":"claude-haiku-5-5","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`},
		{"later turn", "text.jsonl", "1h",
			`{"model":"claude-haiku-5-5","max_tokens":100,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"},{"role":"user","content":"more"}]}`},
		{"client tools", "text.jsonl", "1h",
			`{"model":"claude-haiku-5-5","max_tokens":100,"tools":[{"name":"get_time","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`},
		{"structured output", "schema.jsonl", "1h",
			`{"model":"claude-haiku-5-5","max_tokens":100,"output_config":{"format":{"type":"json_schema","schema":{"type":"object"}}},"messages":[{"role":"user","content":"hi"}]}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeCLI(t, c.fixture, withCacheTTL(c.ttl))
			resp := f.post(c.body)
			if resp.StatusCode != 200 {
				t.Fatalf("status %d", resp.StatusCode)
			}
			if got := cacheControls(t, f); len(got) != 0 {
				t.Errorf("cache_control on stdin = %v, want none", got)
			}
		})
	}
}

// The CLI records the marked message in its transcript; the next request
// resumes that transcript with an assistant message, so it must be gone.
func TestCacheMarker_KeptTranscriptLosesIt(t *testing.T) {
	t.Setenv("FAKE_CLI_RECORD_USER", "1")
	f := newReuseCLI(t, "text.jsonl", withCacheTTL("1h"))
	first := decodeMessage(t, f.post(`{"model":"haiku","messages":[{"role":"user","content":"hi"}]}`))
	if got := cacheControls(t, f); len(got) != 1 {
		t.Fatalf("first message: cache_control on stdin = %v, want one", got)
	}
	waitStored(t, f, 1)
	kept, _ := filepath.Glob(filepath.Join(f.server.cfg.SessionDir, "fake-*.jsonl"))
	if len(kept) != 1 {
		t.Fatalf("kept transcripts = %v", kept)
	}
	data := string(mustRead(t, kept[0]))
	if !strings.Contains(data, `"text":"hi"`) {
		t.Fatalf("the transcript must hold the user message: %s", data)
	}
	if strings.Contains(data, "cache_control") {
		t.Errorf("kept transcript still carries the marker: %s", data)
	}

	decodeMessage(t, f.post(`{"model":"haiku","messages":[{"role":"user","content":"hi"},
		{"role":"assistant","content":`+replyJSON(t, first)+`},{"role":"user","content":"more"}]}`))
	if got := resumedFile(f.calls()[1]); got != kept[0] {
		t.Fatalf("second run must resume the kept transcript %s: %s", kept[0], f.calls()[1])
	}
	if got := cacheControls(t, f); len(got) != 0 {
		t.Errorf("second message: cache_control on stdin = %v, want none", got)
	}
}

func TestUnmarkTranscript_OnlyTouchesUserBlocks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.jsonl")
	user := `{"type":"user","uuid":"u1","message":{"role":"user","content":[{"type":"text","text":"<a> & b","cache_control":{"type":"ephemeral","ttl":"1h"}},{"type":"text","text":"x"}]},"n":12345678901234567890}`
	assistant := `{"type":"assistant","uuid":"a1","message":{"content":[{"type":"text","text":"say \"cache_control\""}]}}`
	other := `not json "cache_control"`
	if err := os.WriteFile(path, []byte(user+"\n"+assistant+"\n"+other+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := unmarkTranscript(path); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(mustRead(t, path)), "\n")
	if len(lines) != 4 || lines[3] != "" {
		t.Fatalf("lines = %q", lines)
	}
	if strings.Contains(lines[0], "cache_control") {
		t.Errorf("user entry keeps the marker: %s", lines[0])
	}
	for _, want := range []string{`"text":"<a> & b"`, `"text":"x"`, `"n":12345678901234567890`, `"uuid":"u1"`} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("user entry lost %s: %s", want, lines[0])
		}
	}
	if lines[1] != assistant || lines[2] != other {
		t.Errorf("other lines changed:\n%s\n%s", lines[1], lines[2])
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", fi.Mode())
	}

	// Nothing to remove: the file is left alone.
	before, _ := os.Stat(path)
	if err := unmarkTranscript(path); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.Stat(path); !os.SameFile(before, after) {
		t.Error("an unmarked transcript was written again")
	}
}

// Claude Code's auto-mode classifier sends the conversation so far followed
// by fixed closing blocks, and marks the last conversation blocks itself.
// The next request inserts blocks before the closing ones, so only an entry
// ending at the client's last marked block is a prefix of it.
func TestCacheMarker_FollowsTheClientsLastMarkedBlock(t *testing.T) {
	for _, c := range []struct {
		name, messages string
		want           int
	}{
		{"one message", `[{"role":"user","content":[
			{"type":"text","text":"action 1"},
			{"type":"text","text":"action 2","cache_control":{"type":"ephemeral"}},
			{"type":"text","text":"action 3","cache_control":{"type":"ephemeral"}},
			{"type":"text","text":"</transcript>"},
			{"type":"text","text":"Classify the last action."}]}]`, 2},
		{"rules then conversation", `[
			{"role":"user","content":[{"type":"text","text":"Rules"}]},
			{"role":"user","content":[
				{"type":"text","text":"action 1","cache_control":{"type":"ephemeral"}},
				{"type":"text","text":"  "},
				{"type":"text","text":"Classify the last action."}]}]`, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeCLI(t, "text.jsonl", withCacheTTL("1h"))
			decodeMessage(t, f.post(`{"model":"claude-haiku-5-5","max_tokens":100,"system":"Classify.","messages":`+c.messages+`}`))
			want := map[int]interface{}{c.want: map[string]interface{}{"type": "ephemeral", "ttl": "1h"}}
			if got := cacheControls(t, f); !reflect.DeepEqual(got, want) {
				t.Errorf("cache_control by block = %v, want %v", got, want)
			}
		})
	}
}
