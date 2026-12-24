package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Native mode: the conversation so far is written as a Claude Code session
// file and the CLI is started with --resume <file>; the new user message is
// sent on stdin, the way the Agent SDK sends a message to a resumed session.
// A user message with tool results stays in the file instead (see
// runSpec.Continue). The model sees the real message structure (tool_use /
// tool_result blocks included), and the API's prompt cache matches earlier
// turns, because every request repeats the same message prefix.

// newUUID returns a random version 4 UUID.
func newUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

type sessionMessage struct {
	role    string
	content []map[string]interface{}
	// markEnd is the number of content blocks up to and including the last
	// one the client sent with cache_control (which the block itself loses);
	// 0 when the client marked none. prepareSession puts its marker there.
	markEnd int
}

// canUseSession reports whether messages can be answered natively: the CLI
// can only answer a final user message (no assistant prefill).
func canUseSession(messages []Message) bool {
	return len(messages) > 0 && messages[len(messages)-1].Role == "user"
}

// sessionMessages converts API messages into the session's message list.
// With nativeTools, tool_use / tool_result blocks are kept as such; without
// (no tools are defined for this run), they are rendered as text.
func sessionMessages(messages []Message, nativeTools bool) ([]sessionMessage, error) {
	var out []sessionMessage
	for i, m := range messages {
		if m.Role != "user" && m.Role != "assistant" {
			return nil, fmt.Errorf("messages.%d.role: must be \"user\" or \"assistant\"", i)
		}
		blocks, markEnd, err := sessionContent(m.Role, m.Content, nativeTools)
		if err != nil {
			return nil, fmt.Errorf("messages.%d: %w", i, err)
		}
		if len(blocks) == 0 {
			continue
		}
		// Consecutive messages of the same role are merged.
		if n := len(out); n > 0 && out[n-1].role == m.Role {
			if markEnd > 0 {
				out[n-1].markEnd = len(out[n-1].content) + markEnd
			}
			out[n-1].content = append(out[n-1].content, blocks...)
			continue
		}
		out = append(out, sessionMessage{role: m.Role, content: blocks, markEnd: markEnd})
	}
	if len(out) == 0 {
		return nil, errors.New("messages: no usable content")
	}
	if out[len(out)-1].role != "user" {
		return nil, errors.New("messages: the last message must be a user message")
	}
	if out[0].role != "user" {
		out = append([]sessionMessage{{role: "user", content: []map[string]interface{}{{"type": "text", "text": "(conversation start)"}}}}, out...)
	}
	return out, nil
}

// sessionContent converts a message's content to session blocks. markEnd is
// the number of blocks up to and including the last one converted from a
// block the client sent with cache_control, or 0.
func sessionContent(role string, content interface{}, nativeTools bool) (out []map[string]interface{}, markEnd int, err error) {
	var items []interface{}
	switch v := content.(type) {
	case string:
		items = []interface{}{map[string]interface{}{"type": "text", "text": v}}
	case []interface{}:
		items = v
	case nil:
		return nil, 0, nil
	default:
		return nil, 0, errors.New("content: must be a string or an array of content blocks")
	}

	addText := func(s string) {
		if strings.TrimSpace(s) != "" {
			out = append(out, map[string]interface{}{"type": "text", "text": s})
		}
	}
	for j, item := range items {
		b, ok := item.(map[string]interface{})
		if !ok {
			return nil, 0, fmt.Errorf("content.%d: expected an object", j)
		}
		_, marked := b["cache_control"]
		before := len(out)
		typ, _ := b["type"].(string)
		switch typ {
		case "text":
			s, _ := b["text"].(string)
			addText(s)
		case "image", "document":
			blk, err := mediaBlock(typ, b)
			if err != nil {
				return nil, 0, fmt.Errorf("content.%d: %w", j, err)
			}
			out = append(out, blk)
		case "tool_use":
			name, _ := b["name"].(string)
			id, _ := b["id"].(string)
			input := b["input"]
			if input == nil {
				input = map[string]interface{}{}
			}
			if nativeTools && role == "assistant" && id != "" {
				out = append(out, map[string]interface{}{"type": "tool_use", "id": id, "name": cliToolName(name), "input": input})
			} else {
				call, _ := json.Marshal(map[string]interface{}{"type": "tool_use", "name": name, "input": input})
				addText(string(call))
			}
		case "tool_result":
			if nativeTools && role == "user" {
				out = append(out, nativeToolResult(b))
			} else {
				out = append(out, toolResultAsText(b)...)
			}
		case "tool_reference":
			name, _ := b["tool_name"].(string)
			addText("Tool loaded: " + name)
		case "web_search_tool_result":
			addText(webSearchResultText(b))
		case "thinking", "redacted_thinking", "server_tool_use":
			// Earlier thinking is not replayed (the API does not require it);
			// server tool calls are represented by their results.
		default:
			debugLog("Ignoring unsupported content block type %q", typ)
		}
		if marked && len(out) > before {
			markEnd = len(out)
		}
	}
	return out, markEnd, nil
}

// mediaBlock copies an image or document block without cache_control.
func mediaBlock(typ string, b map[string]interface{}) (map[string]interface{}, error) {
	src, ok := b["source"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("%s block requires a source", typ)
	}
	out := map[string]interface{}{"type": typ, "source": src}
	if typ == "document" {
		for _, k := range []string{"title", "context"} {
			if s, ok := b[k].(string); ok && s != "" {
				out[k] = s
			}
		}
	}
	return out, nil
}

// nativeToolResult keeps a tool_result block, normalizing its content.
func nativeToolResult(b map[string]interface{}) map[string]interface{} {
	id, _ := b["tool_use_id"].(string)
	out := map[string]interface{}{"type": "tool_result", "tool_use_id": id}
	if isErr, _ := b["is_error"].(bool); isErr {
		out["is_error"] = true
	}
	switch c := b["content"].(type) {
	case string:
		out["content"] = c
	case []interface{}:
		var inner []map[string]interface{}
		for _, item := range c {
			ib, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			switch t, _ := ib["type"].(string); t {
			case "text":
				if s, _ := ib["text"].(string); strings.TrimSpace(s) != "" {
					inner = append(inner, map[string]interface{}{"type": "text", "text": s})
				}
			case "image", "document":
				if blk, err := mediaBlock(t, ib); err == nil {
					inner = append(inner, blk)
				}
			case "tool_reference":
				name, _ := ib["tool_name"].(string)
				inner = append(inner, map[string]interface{}{"type": "text", "text": "Tool loaded: " + name})
			default:
				raw, _ := json.Marshal(ib)
				inner = append(inner, map[string]interface{}{"type": "text", "text": string(raw)})
			}
		}
		if len(inner) > 0 {
			out["content"] = inner
		}
	}
	return out
}

// toolResultAsText renders a tool_result for a run without tools.
func toolResultAsText(b map[string]interface{}) []map[string]interface{} {
	tb := &contentBuilder{}
	addContentBlock(tb, b)
	tb.flush()
	return tb.blocks
}

func webSearchResultText(b map[string]interface{}) string {
	results, _ := b["content"].([]interface{})
	var lines []string
	for _, r := range results {
		if m, ok := r.(map[string]interface{}); ok {
			title, _ := m["title"].(string)
			url, _ := m["url"].(string)
			lines = append(lines, "- "+title+" "+url)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "Web search results:\n" + strings.Join(lines, "\n")
}

// prepareSession sets spec up to answer msgs: the history goes to a session
// file in dir and the last user message to stdin, or, when that message
// carries tool results, the whole conversation goes to the file (Continue).
// It returns the session file to remove after the run ("" for none).
//
// marker (clientPrefixMarker, nil for none) is put on the last block the
// client sent when msgs is a single user message sent on stdin; marked tells
// whether it was. Only a run that makes a single API call may get one.
func prepareSession(spec *runSpec, dir, cwd string, msgs []sessionMessage, marker map[string]interface{}) (path string, marked bool, err error) {
	last := msgs[len(msgs)-1]
	if hasToolResult(last.content) {
		path, err := writeSessionFile(dir, cwd, spec.Model, msgs)
		if err != nil {
			return "", false, err
		}
		spec.Resume, spec.Continue = path, true
		return path, false, nil
	}
	content := append([]map[string]interface{}{}, last.content...)
	if len(msgs) == 1 && marker != nil && len(content) > 0 {
		at := len(content) - 1
		if last.markEnd > 0 {
			at = last.markEnd - 1
		}
		content[at] = withCacheControl(content[at], marker)
		marked = true
	}
	stdin, err := buildStdinMessage(append(content, hostNote(cwd, false)))
	if err != nil {
		return "", false, err
	}
	spec.Stdin = stdin
	if len(msgs) == 1 {
		return "", marked, nil
	}
	path, err = writeSessionFile(dir, cwd, spec.Model, msgs[:len(msgs)-1])
	if err != nil {
		return "", false, err
	}
	spec.Resume = path
	return path, false, nil
}

// clientPrefixMarker returns the prompt cache breakpoint prepareSession puts
// on the last block the client marked with cache_control, or on its last
// block when it marked none, before the host note and the CLI's environment
// section that follow it. The CLI's own breakpoints are on the end of the
// message, so an entry it writes ends with the note and the environment and
// is never a prefix of the next request. A client that resends one growing
// user message therefore rewrote all of it to the cache on every request.
// Claude Code's auto-mode classifier sends the conversation so far, once per
// tool call, followed by fixed closing blocks, and marks the last
// conversation block itself; the next request inserts blocks before the
// closing ones, so only an entry at the client's mark is a prefix of it.
//
// The API allows four breakpoints and the CLI uses up to four: two on the
// system prompt, one on the last assistant message and one on the end of
// the conversation. A request with no assistant message leaves one free, so
// the marker may only reach an API call made for a single user message: a
// run that can make a second call in the same CLI process (client tools,
// structured output, web search) gets none, and a kept transcript loses it
// (unmarkTranscript) before the next request resumes it.
//
// It carries the CLI's ttl (Config.CacheTTL), because the API refuses a
// 1-hour breakpoint after a 5-minute one. With "auto" the CLI picks the ttl
// and nil is returned.
func clientPrefixMarker(cacheTTL string) map[string]interface{} {
	switch cacheTTL {
	case "1h":
		return map[string]interface{}{"type": "ephemeral", "ttl": "1h"}
	case "5m":
		return map[string]interface{}{"type": "ephemeral"}
	}
	return nil
}

// withCacheControl returns a copy of block carrying marker.
func withCacheControl(block, marker map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(block)+1)
	for k, v := range block {
		out[k] = v
	}
	out["cache_control"] = marker
	return out
}

// hostNote is added to the end of the final user message. The CLI appends
// an environment section describing the bridge host (working directory,
// scratchpad, platform) right after it; the note keeps the model on the
// client's environment. Being in the last message, it does not affect the
// cached prefix of a later request that adds messages; one that only adds
// blocks to the same message relies on clientPrefixMarker.
//
// When the message carries tool results, the CLI (answering the session
// file's last message with CLAUDE_CODE_RESUME_INTERRUPTED_TURN) also adds
// "Continue from where you left off." after it on every request, which
// Claude Code otherwise uses when a session was interrupted, restarted or
// moved. Taken at face value, agents
// announce a resume and re-check their state after every tool call; the
// note says what that line is.
func hostNote(workDir string, afterToolResult bool) map[string]interface{} {
	text := "<system-reminder>Relay note: this request comes through an API bridge. " +
		"The environment details the bridge adds (working directory " + workDir + ", scratchpad directory, platform, " +
		"OS version) and any account email describe the bridge host, not the user's machine. Do not use or mention them; " +
		"use the environment given by the client's own instructions."
	if afterToolResult {
		text += " The bridge also adds \"Continue from where you left off.\" after every tool result. It does not mean that " +
			"the conversation was interrupted, restarted or moved: the tool results above are the fresh output of your last " +
			"tool calls and nothing happened in between. Go on with the next step exactly as you would without that line: " +
			"do not say that you are resuming or continuing, do not re-check state and do not repeat earlier summaries because of it."
	}
	return map[string]interface{}{"type": "text", "text": text + "</system-reminder>"}
}

// hasToolResult reports whether content contains a tool_result block.
func hasToolResult(content []map[string]interface{}) bool {
	for _, b := range content {
		if b["type"] == "tool_result" {
			return true
		}
	}
	return false
}

// writeSessionFile writes msgs as a session file in dir and returns its path.
// A final user message gets the host note.
func writeSessionFile(dir, cwd, model string, msgs []sessionMessage) (string, error) {
	sessionID := newUUID()
	path := filepath.Join(dir, sessionID+".jsonl")
	// dir is in the system temp directory, which hosts clean on a schedule.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	enc := json.NewEncoder(f)
	enc.SetEscapeHTML(false)
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	var parent interface{}
	for i, m := range msgs {
		if i == len(msgs)-1 && m.role == "user" {
			m.content = append(append([]map[string]interface{}{}, m.content...), hostNote(cwd, hasToolResult(m.content)))
		}
		id := newUUID()
		entry := map[string]interface{}{
			"parentUuid":  parent,
			"isSidechain": false,
			"type":        m.role,
			"uuid":        id,
			"timestamp":   now,
			"userType":    "external",
			"cwd":         cwd,
			"sessionId":   sessionID,
		}
		if m.role == "assistant" {
			stop := "end_turn"
			for _, b := range m.content {
				if b["type"] == "tool_use" {
					stop = "tool_use"
				}
			}
			entry["message"] = map[string]interface{}{
				"id": generateMessageID(), "type": "message", "role": "assistant", "model": model,
				"content": m.content, "stop_reason": stop, "stop_sequence": nil,
				"usage": map[string]interface{}{"input_tokens": 0, "output_tokens": 0},
			}
		} else {
			entry["message"] = map[string]interface{}{"role": "user", "content": m.content}
		}
		if err := enc.Encode(entry); err != nil {
			f.Close()
			os.Remove(path)
			return "", err
		}
		parent = id
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return "", err
	}
	return path, nil
}
