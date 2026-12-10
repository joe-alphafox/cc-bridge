package main

import (
	"os"
	"strings"
	"testing"
)

// The note explains the CLI's "Continue from where you left off." line only
// when the last message carries tool results (the only case the CLI adds it).
func TestHostNoteContinueLine(t *testing.T) {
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
		if !strings.Contains(string(data), "Relay note") {
			t.Errorf("%s: no relay note", c.name)
		}
	}
}
