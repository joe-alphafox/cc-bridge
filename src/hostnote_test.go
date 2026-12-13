package main

import (
	"os"
	"strings"
	"testing"
)

// Only tool results the CLI answers as an interrupted turn get a note, and it
// explains the CLI's "Continue from where you left off." line; which environment
// is the user's is said once, in the relay notice.
func TestContinueNoteOnlyAfterToolResults(t *testing.T) {
	const line = "Continue from where you left off."
	for _, c := range []struct {
		name    string
		content []map[string]interface{}
		want    bool
	}{
		{"text", []map[string]interface{}{{"type": "text", "text": "hi"}}, false},
		{"tool result", []map[string]interface{}{{"type": "tool_result", "tool_use_id": "toolu_1", "content": "ok"}}, true},
		{"tool result and text", []map[string]interface{}{{"type": "tool_result", "tool_use_id": "toolu_1", "content": "ok"}, {"type": "text", "text": "and"}}, true},
	} {
		path, err := writeSessionFile(t.TempDir(), "/work", "m", []sessionMessage{{role: "user", content: c.content}})
		if err != nil {
			t.Fatal(err)
		}
		data, _ := os.ReadFile(path)
		if got := strings.Contains(string(data), line); got != c.want {
			t.Errorf("%s: note mentions the continue line = %v, want %v", c.name, got, c.want)
		}
		if got := strings.Contains(string(data), "Relay note"); got != c.want {
			t.Errorf("%s: relay note present = %v, want %v", c.name, got, c.want)
		}
		if strings.Contains(string(data), "bridge host") {
			t.Errorf("%s: the session file repeats the environment rule of the relay notice", c.name)
		}
	}
}
