package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
)

// Request structure trace (CC_BRIDGE_TRACE=true): one log line per request
// with short hashes of the system prompt, the tools and every message, and
// no content. When a request misses the prompt cache, comparing its line
// with the previous request of the same session shows which part changed.

func shortHash(v interface{}) string {
	var data []byte
	switch x := v.(type) {
	case string:
		data = []byte(x)
	default:
		data, _ = json.Marshal(x)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:3])
}

// traceRequest logs the structure of a request as the bridge sends it to the
// CLI (after system messages are folded in).
func traceRequest(r *http.Request, req AnthropicRequest, messages []Message, system string, systemMessages int) {
	session := r.Header.Get("X-Claude-Code-Session-Id")
	if len(session) > 8 {
		session = session[:8]
	}
	hashes := make([]string, len(messages))
	for i, m := range messages {
		// cache_control moves every turn and is dropped by the bridge.
		hashes[i] = string(m.Role[0]) + shortHash(withoutKey(m.Content, "cache_control"))
	}
	thinking := ""
	if req.Thinking != nil {
		thinking = req.Thinking.Type
	}
	log.Print(fmt.Sprintf("Trace: session=%s model=%s system=%s/%d tools=%d/%s sysmsgs=%d thinking=%s effort=%s msgs=%d [%s]",
		session, req.Model, shortHash(system), len(system), len(req.Tools), shortHash(req.Tools), systemMessages,
		thinking, resolveEffort(req), len(messages), strings.Join(hashes, " ")))
}

func countRole(messages []Message, role string) int {
	n := 0
	for _, m := range messages {
		if m.Role == role {
			n++
		}
	}
	return n
}

// withoutKey returns a copy of v without map entries named key, at any depth.
func withoutKey(v interface{}, key string) interface{} {
	switch x := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(x))
		for k, val := range x {
			if k != key {
				out[k] = withoutKey(val, key)
			}
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(x))
		for i, val := range x {
			out[i] = withoutKey(val, key)
		}
		return out
	}
	return v
}
