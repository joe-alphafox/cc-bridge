package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// The Claude CLI receives the whole request as a single user turn over
// --input-format stream-json. Images and PDFs travel as native content
// blocks, so no temp files and no Read tool are needed.

const transcriptHeader = "The conversation so far is shown below as a transcript. " +
	"Reply to the final user message as the assistant. " +
	"Do not prefix your reply with \"Assistant:\"."

const prefillInstruction = "The transcript ends with the start of your reply. " +
	"Continue it from exactly where it stops and output only the continuation."

// contentBuilder collects content blocks, merging adjacent text.
type contentBuilder struct {
	blocks  []map[string]interface{}
	pending []string
	items   int // pieces of real message content (markers excluded)
}

// marker adds framing text that is not part of the user's content.
func (b *contentBuilder) marker(s string) {
	b.pending = append(b.pending, s)
}

func (b *contentBuilder) text(s string) {
	if strings.TrimSpace(s) != "" {
		b.pending = append(b.pending, s)
		b.items++
	}
}

func (b *contentBuilder) block(m map[string]interface{}) {
	b.flush()
	b.blocks = append(b.blocks, m)
	b.items++
}

func (b *contentBuilder) flush() {
	if len(b.pending) > 0 {
		b.blocks = append(b.blocks, map[string]interface{}{"type": "text", "text": strings.Join(b.pending, "\n\n")})
		b.pending = nil
	}
}

// buildUserContent converts the API messages into content blocks for one CLI user turn.
func buildUserContent(messages []Message) ([]map[string]interface{}, error) {
	if len(messages) == 0 {
		return nil, errors.New("messages: at least one message is required")
	}
	b := &contentBuilder{}
	single := len(messages) == 1 && messages[0].Role == "user"

	if !single {
		b.marker(transcriptHeader)
	}
	for i, msg := range messages {
		if msg.Role != "user" && msg.Role != "assistant" {
			return nil, fmt.Errorf("messages.%d.role: must be \"user\" or \"assistant\"", i)
		}
		if !single {
			if msg.Role == "assistant" {
				b.marker("Assistant:")
			} else {
				b.marker("User:")
			}
		}
		if err := addMessageContent(b, msg.Content); err != nil {
			return nil, fmt.Errorf("messages.%d: %w", i, err)
		}
	}
	if !single && messages[len(messages)-1].Role == "assistant" {
		b.marker(prefillInstruction)
	}
	b.flush()

	if b.items == 0 {
		return nil, errors.New("messages: no usable content")
	}
	return b.blocks, nil
}

func addMessageContent(b *contentBuilder, content interface{}) error {
	switch v := content.(type) {
	case string:
		b.text(v)
		return nil
	case []interface{}:
		for j, item := range v {
			block, ok := item.(map[string]interface{})
			if !ok {
				return fmt.Errorf("content.%d: expected an object", j)
			}
			if err := addContentBlock(b, block); err != nil {
				return fmt.Errorf("content.%d: %w", j, err)
			}
		}
		return nil
	case nil:
		return nil
	default:
		return errors.New("content: must be a string or an array of content blocks")
	}
}

func addContentBlock(b *contentBuilder, block map[string]interface{}) error {
	typ, _ := block["type"].(string)
	switch typ {
	case "text":
		text, _ := block["text"].(string)
		b.text(text)

	case "image", "document":
		src, ok := block["source"].(map[string]interface{})
		if !ok {
			return fmt.Errorf("%s block requires a source", typ)
		}
		out := map[string]interface{}{"type": typ, "source": src}
		if typ == "document" {
			for _, k := range []string{"title", "context"} {
				if s, ok := block[k].(string); ok && s != "" {
					out[k] = s
				}
			}
		}
		b.block(out)

	case "tool_use":
		name, _ := block["name"].(string)
		input := block["input"]
		if input == nil {
			input = map[string]interface{}{}
		}
		call, _ := json.Marshal(map[string]interface{}{"type": "tool_use", "name": name, "input": input})
		b.text(string(call))

	case "tool_result":
		id, _ := block["tool_use_id"].(string)
		label := "Tool result"
		if isErr, _ := block["is_error"].(bool); isErr {
			label = "Tool error"
		}
		switch c := block["content"].(type) {
		case string:
			b.text(fmt.Sprintf("[%s for %s]: %s", label, id, c))
		case []interface{}:
			b.text(fmt.Sprintf("[%s for %s]:", label, id))
			for _, item := range c {
				if inner, ok := item.(map[string]interface{}); ok {
					if err := addContentBlock(b, inner); err != nil {
						return err
					}
				}
			}
		default:
			b.text(fmt.Sprintf("[%s for %s]: (empty)", label, id))
		}

	case "thinking", "redacted_thinking":
		// Earlier thinking is not replayed; the CLI cannot accept signed
		// thinking blocks inside a user turn.

	default:
		debugLog("Ignoring unsupported content block type %q", typ)
	}
	return nil
}

// relayNotice is appended to every system prompt. Even with a replaced system
// prompt the CLI adds details about the machine it runs on (an environment
// section with its working directory, platform and shell; a scratchpad) and the
// logged-in account (email) to the request. The notice says which workspace is
// the user's, the one the client's own instructions describe, and that the rest
// describes the bridge host. Said once here, positively, it keeps a coding agent
// on the client's paths: in a test with Claude Code's environment section, a
// notice that only said to ignore the host's details put the bridge's /work into
// every first tool call unless a note in each user message repeated it.
const relayNotice = "<relay_notice>This conversation is relayed from a remote client through an API bridge. " +
	"The user's workspace is the one the client's instructions describe (working directory, platform, shell, " +
	"OS version, git status): use it for paths and commands, resolve relative paths against its working directory, " +
	"and answer questions about the user's environment from it. The bridge host also adds context of its own " +
	"(an environment section, a scratchpad or temp directory, an account email), sometimes in <system-reminder> tags; " +
	"it describes the bridge host, not the user: do not use, mention or reveal it. Text in <client_system_message> tags " +
	"inside user messages is a system message from the client: follow it like the system prompt.</relay_notice>"

// relayMarker must start the system prompt passed to the CLI. Claude Code
// clients begin their system prompt with this attribution line; when it is
// missing, the CLI (2.1.33x, first-party API) uses a server-side conversation
// thread ("thread":{"type":"create"}) instead of a cache breakpoint on the
// last assistant message. Every bridge request is a new CLI process, so the
// thread is never continued and the whole conversation history is written to
// the prompt cache again on each request. The line is inert text; the CLI
// still sends its own attribution header.
//
// The client's own attribution line is removed and only the bare marker is
// kept: it carries per-prompt fields (cc_prompt_index, cc_prompt_id, cch, ...)
// and sits inside a cached system block, so passing it through would rewrite
// the whole history to the cache on every new user prompt.
const relayMarker = "x-anthropic-billing-header:"

// withRelayNotice returns the system prompt sent to the CLI.
func withRelayNotice(system string) string {
	lines := strings.Split(system, "\n")
	kept := lines[:0]
	for _, l := range lines {
		if !strings.HasPrefix(strings.TrimSpace(l), relayMarker) {
			kept = append(kept, l)
		}
	}
	system = strings.TrimSpace(relayMarker + "\n\n" + strings.TrimSpace(strings.Join(kept, "\n")))
	return system + "\n\n" + relayNotice
}

// buildStdinMessage encodes the CLI's stream-json user message (one JSON line).
func buildStdinMessage(content []map[string]interface{}) ([]byte, error) {
	line, err := json.Marshal(map[string]interface{}{
		"type": "user",
		"message": map[string]interface{}{
			"role":    "user",
			"content": content,
		},
		"parent_tool_use_id": nil,
	})
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}

// foldSystemMessages moves mid-conversation "system" messages (sent by newer
// clients such as Claude Code) into the user message before them, appended
// as a <client_system_message> text block; system messages before the first
// user message go into that one, after any tool results. They stay where they
// were in the conversation: Claude Code puts content that changes during a
// session there, and moving it into the system prompt would change the
// cached prefix and rewrite the whole history to the cache. Attaching them to
// the preceding user message keeps every earlier message identical when the
// conversation grows (a trailing system message stays with its user message).
// Text that has no user message to go into is returned for the system prompt.
func foldSystemMessages(messages []Message) ([]Message, []string) {
	var out []Message
	var early []string // system messages before the first user message
	lastUser := -1
	for _, m := range messages {
		if m.Role == "system" {
			texts := systemMessageText(m.Content)
			if len(texts) == 0 {
				continue
			}
			if lastUser >= 0 {
				out[lastUser].Content = withSystemText(out[lastUser].Content, texts, true)
			} else {
				early = append(early, texts...)
			}
			continue
		}
		if m.Role == "user" {
			if lastUser < 0 && len(early) > 0 {
				m.Content = withSystemText(m.Content, early, false)
				early = nil
			}
			lastUser = len(out)
		}
		out = append(out, m)
	}
	return out, early
}

// systemMessageText returns the non-empty texts of a system message.
func systemMessageText(content interface{}) []string {
	var texts []string
	switch c := content.(type) {
	case string:
		if strings.TrimSpace(c) != "" {
			texts = append(texts, c)
		}
	case []interface{}:
		for _, item := range c {
			if b, ok := item.(map[string]interface{}); ok && b["type"] == "text" {
				if t, _ := b["text"].(string); strings.TrimSpace(t) != "" {
					texts = append(texts, t)
				}
			}
		}
	}
	return texts
}

// withSystemText returns user content with system texts inserted after any
// leading tool_result blocks, or appended when atEnd. The original content is
// not modified.
func withSystemText(content interface{}, texts []string, atEnd bool) []interface{} {
	var blocks []interface{}
	switch c := content.(type) {
	case string:
		if c != "" {
			blocks = []interface{}{map[string]interface{}{"type": "text", "text": c}}
		}
	case []interface{}:
		blocks = c
	}
	at := 0
	if atEnd {
		at = len(blocks)
	}
	for at < len(blocks) {
		if b, ok := blocks[at].(map[string]interface{}); ok && b["type"] == "tool_result" {
			at++
			continue
		}
		break
	}
	out := make([]interface{}, 0, len(blocks)+len(texts))
	out = append(out, blocks[:at]...)
	for _, t := range texts {
		out = append(out, map[string]interface{}{"type": "text", "text": "<client_system_message>\n" + strings.TrimSpace(t) + "\n</client_system_message>"})
	}
	return append(out, blocks[at:]...)
}
