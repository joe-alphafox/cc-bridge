package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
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
// CLI (after system messages are folded in). Each message is shown as its
// role, a hash and its block types; when the system prompt of a session
// changes, a second line names the sections (Markdown headings) that changed.
func (s *server) traceRequest(r *http.Request, req AnthropicRequest, messages []Message, system string, systemMessages int) {
	session := r.Header.Get("X-Claude-Code-Session-Id")
	if len(session) > 8 {
		session = session[:8]
	}
	hashes := make([]string, len(messages))
	for i, m := range messages {
		// cache_control moves every turn and is dropped by the bridge.
		hashes[i] = string(m.Role[0]) + shortHash(withoutKey(m.Content, "cache_control")) + blockTypes(m.Content)
	}
	thinking := ""
	if req.Thinking != nil {
		thinking = req.Thinking.Type
	}
	log.Print(fmt.Sprintf("Trace: session=%s model=%s system=%s/%d tools=%d/%s sysmsgs=%d thinking=%s effort=%s msgs=%d [%s]",
		session, req.Model, shortHash(system), len(system), len(req.Tools), shortHash(req.Tools), systemMessages,
		thinking, resolveEffort(req), len(messages), strings.Join(hashes, " ")))

	if session == "" {
		return
	}
	sections := systemSections(system)
	if prev := s.trace.swap(session, sections); prev != nil {
		if diff := diffSections(prev, sections); diff != "" {
			log.Printf("Trace: session=%s system prompt changed: %s", session, diff)
		}
	}
}

// blockTypes lists a message's content block types: t text, i image,
// d document, u tool_use, r tool_result (r:i when it holds an image), k
// thinking, ? other.
func blockTypes(content interface{}) string {
	blocks, ok := content.([]interface{})
	if !ok {
		return "(t)"
	}
	codes := make([]string, 0, len(blocks))
	for _, b := range blocks {
		bm, _ := b.(map[string]interface{})
		typ, _ := bm["type"].(string)
		code := "?"
		switch typ {
		case "text":
			code = "t"
		case "image":
			code = "i"
		case "document":
			code = "d"
		case "tool_use":
			code = "u"
		case "thinking", "redacted_thinking":
			code = "k"
		case "tool_result":
			code = "r"
			if inner, ok := bm["content"].([]interface{}); ok {
				for _, ib := range inner {
					if im, _ := ib.(map[string]interface{}); im["type"] == "image" {
						code = "r:i"
						break
					}
				}
			}
		}
		codes = append(codes, code)
	}
	return "(" + strings.Join(codes, ",") + ")"
}

// systemSection is one part of the system prompt: the text from a Markdown
// heading to the next one. Only the heading, a hash and the length are kept.
type systemSection struct {
	title string
	hash  string
	size  int
}

// systemSections splits a system prompt at Markdown headings.
func systemSections(system string) []systemSection {
	var out []systemSection
	title := "(start)"
	var b strings.Builder
	flush := func() {
		out = append(out, systemSection{title: title, hash: shortHash(b.String()), size: b.Len()})
		b.Reset()
	}
	for _, line := range strings.SplitAfter(system, "\n") {
		if t := strings.TrimSpace(line); strings.HasPrefix(t, "#") && strings.HasPrefix(strings.TrimLeft(t, "#"), " ") {
			flush()
			title = t
			if len(title) > 60 {
				title = title[:60] + "..."
			}
		}
		b.WriteString(line)
	}
	flush()
	return out
}

// diffSections describes how the sections changed: ~changed (old→new size),
// +added, -removed. Sections are matched by heading and occurrence.
func diffSections(prev, cur []systemSection) string {
	key := func(list []systemSection) (map[string]systemSection, []string) {
		m := map[string]systemSection{}
		var order []string
		seen := map[string]int{}
		for _, sec := range list {
			seen[sec.title]++
			k := fmt.Sprintf("%s#%d", sec.title, seen[sec.title])
			m[k] = sec
			order = append(order, k)
		}
		return m, order
	}
	pm, porder := key(prev)
	cm, corder := key(cur)
	var parts []string
	name := func(k string) string { return strings.TrimSuffix(k, "#1") }
	for _, k := range corder {
		c := cm[k]
		p, ok := pm[k]
		switch {
		case !ok:
			parts = append(parts, fmt.Sprintf("+%q (%d)", name(k), c.size))
		case p.hash != c.hash:
			parts = append(parts, fmt.Sprintf("~%q (%d→%d)", name(k), p.size, c.size))
		}
	}
	for _, k := range porder {
		if _, ok := cm[k]; !ok {
			parts = append(parts, fmt.Sprintf("-%q (%d)", name(k), pm[k].size))
		}
	}
	return strings.Join(parts, ", ")
}

// traceState remembers the system prompt sections of recent sessions.
type traceState struct {
	mu       sync.Mutex
	sessions map[string][]systemSection
	order    []string
}

const traceSessions = 100

// swap stores the sections of a session and returns the previous ones.
func (t *traceState) swap(session string, sections []systemSection) []systemSection {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sessions == nil {
		t.sessions = map[string][]systemSection{}
	}
	prev, ok := t.sessions[session]
	if !ok {
		t.order = append(t.order, session)
		if len(t.order) > traceSessions {
			delete(t.sessions, t.order[0])
			t.order = t.order[1:]
		}
	}
	t.sessions[session] = sections
	return prev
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
