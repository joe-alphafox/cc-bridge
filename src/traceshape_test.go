package main

import (
	"bytes"
	"log"
	"strings"
	"testing"
)

// captureLog returns what fn writes to the standard logger.
func captureLog(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	prev, flags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	defer func() { log.SetOutput(prev); log.SetFlags(flags) }()
	fn()
	return buf.String()
}

func withTrace(c *Config) { c.Trace = true }

func TestTraceShape_ShowsFieldsMarksAndBlocksWithoutContent(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl", withCacheTTL("1h"), withTrace)
	out := captureLog(t, func() {
		decodeMessage(t, f.post(`{"model":"claude-haiku-5-5","max_tokens":100,"system":[{"type":"text","text":"Classify.","cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[
			{"role":"user","content":[{"type":"text","text":"Rules"}]},
			{"role":"user","content":[{"type":"text","text":"secret one"},{"type":"text","text":"secret two!","cache_control":{"type":"ephemeral"}}]}]}`))
	})
	if strings.Contains(out, "secret") || strings.Contains(out, "Rules") {
		t.Fatalf("trace leaks content:\n%s", out)
	}
	for _, want := range []string{
		"shape: keys=max_tokens,messages,model,system format=- cache_control=[s0:1h m1.1:5m] last=2 [",
		":10 ", ":11]", // text lengths of the last message's blocks
		"cache marker added",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("trace lacks %q:\n%s", want, out)
		}
	}
}

func TestTraceMarker_NamesWhatStoppedIt(t *testing.T) {
	f := newFakeCLI(t, "schema.jsonl", withCacheTTL("1h"), withTrace)
	out := captureLog(t, func() {
		f.post(`{"model":"claude-haiku-5-5","max_tokens":100,"output_config":{"format":{"type":"json_schema","schema":{"type":"object"}}},"messages":[{"role":"user","content":"hi"}]}`)
	})
	if !strings.Contains(out, "format=json_schema") || !strings.Contains(out, "cache marker skipped: structured output") {
		t.Errorf("trace:\n%s", out)
	}
}
