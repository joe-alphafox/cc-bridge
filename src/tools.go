package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// ParsedToolCall represents a tool call extracted from the model's reply.
type ParsedToolCall struct {
	Type  string                 `json:"type"`
	Name  string                 `json:"name"`
	Input map[string]interface{} `json:"input"`
	ID    string                 `json:"-"` // generated, not from JSON
}

const idAlphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

// randomID returns n cryptographically random base62 characters.
func randomID(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(err) // crypto/rand does not fail on supported platforms
	}
	for i, b := range buf {
		buf[i] = idAlphabet[int(b)%len(idAlphabet)]
	}
	return string(buf)
}

// generateMessageID creates a unique message ID in the Messages API's form.
func generateMessageID() string { return "msg_" + randomID(24) }

// generateToolID creates a unique tool use ID in the Messages API's form.
func generateToolID() string { return "toolu_" + randomID(24) }

// builtinToolSpecs describes Anthropic-defined (schema-less) tools so the
// model knows their input format. They are emulated like any client tool.
var builtinToolSpecs = []struct {
	prefix      string
	description string
	schema      map[string]interface{}
}{
	{"bash_", "Run a shell command in a persistent bash session on the client's machine.", map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"command": map[string]interface{}{"type": "string", "description": "The bash command to run"},
			"restart": map[string]interface{}{"type": "boolean", "description": "Restart the bash session"},
		},
	}},
	{"text_editor_", "View, create and edit text files on the client's machine.", map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"command":     map[string]interface{}{"type": "string", "enum": []string{"view", "create", "str_replace", "insert", "undo_edit"}},
			"path":        map[string]interface{}{"type": "string"},
			"file_text":   map[string]interface{}{"type": "string", "description": "Content for create"},
			"old_str":     map[string]interface{}{"type": "string", "description": "Exact text to replace (str_replace)"},
			"new_str":     map[string]interface{}{"type": "string", "description": "Replacement or inserted text"},
			"insert_line": map[string]interface{}{"type": "integer", "description": "Line after which to insert (insert)"},
			"view_range":  map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "integer"}},
		},
		"required": []string{"command", "path"},
	}},
}

// describeTools fills in description/schema for Anthropic-defined tools.
func describeTools(tools []Tool) []Tool {
	out := make([]Tool, len(tools))
	for i, t := range tools {
		out[i] = t
		if t.Type == "" || t.Type == "custom" || t.InputSchema != nil {
			continue
		}
		for _, spec := range builtinToolSpecs {
			if strings.HasPrefix(t.Type, spec.prefix) {
				if out[i].Description == "" {
					out[i].Description = spec.description
				}
				out[i].InputSchema = spec.schema
			}
		}
	}
	return out
}

// GenerateToolSystemPrompt creates the system prompt for tool use emulation
func GenerateToolSystemPrompt(tools []Tool, existingSystem string, toolChoice *ToolChoice) string {
	toolsJSON, _ := json.MarshalIndent(describeTools(tools), "", "  ")

	// Collect valid tool names for the prompt
	var toolNames []string
	for _, t := range tools {
		toolNames = append(toolNames, t.Name)
	}
	toolNamesList := strings.Join(toolNames, ", ")

	// Base tool instructions with explicit format
	toolPrompt := fmt.Sprintf(`You have access to the following tools:

<tools>
%s
</tools>

CRITICAL - Tool Calling Format:
When using a tool, you MUST output EXACTLY this JSON structure:
{"type":"tool_use","name":"<TOOL_NAME>","input":{<PARAMETERS>}}

Valid tool names: %s

Example for a tool named "get_weather" with parameter "location":
{"type":"tool_use","name":"get_weather","input":{"location":"Tokyo"}}`, string(toolsJSON), toolNamesList)

	// Add tool_choice specific instructions
	if toolChoice != nil {
		switch toolChoice.Type {
		case "any":
			toolPrompt += fmt.Sprintf(`

MANDATORY REQUIREMENT:
- You MUST call one of these tools: %s
- Output ONLY the JSON object, nothing else
- Do NOT include any text before or after the JSON
- Do NOT use markdown code blocks`, toolNamesList)
		case "tool":
			if toolChoice.Name != "" {
				toolPrompt += fmt.Sprintf(`

MANDATORY REQUIREMENT:
- You MUST call the "%s" tool
- Output ONLY the JSON object with "name":"%s"
- Do NOT include any text before or after the JSON
- Do NOT use markdown code blocks`, toolChoice.Name, toolChoice.Name)
			}
		default: // "auto" or unspecified
			toolPrompt += `

Rules:
1. To call a tool, output the JSON object as plain text (no code block). A short message before it is fine.
2. To call several tools at once, put one JSON object per line.
3. Stop immediately after the last JSON object: the tool results will be sent back to you.
4. If you can answer without tools, respond with normal text.`
		}
	} else {
		// Default behavior (auto)
		toolPrompt += `

Rules:
1. To call a tool, output the JSON object as plain text (no code block). A short message before it is fine.
2. To call several tools at once, put one JSON object per line.
3. Stop immediately after the last JSON object: the tool results will be sent back to you.
4. If you can answer without tools, respond with normal text.`
	}

	if existingSystem != "" {
		return toolPrompt + "\n\n---\n\n" + existingSystem
	}
	return toolPrompt
}

// ParseToolCalls reports whether response consists only of tool calls
// (optionally fenced) and extracts them.
func ParseToolCalls(response string) ([]ParsedToolCall, string, bool) {
	before, calls, after, ok := extractToolCalls(response)
	if !ok || strings.TrimSpace(before) != "" || strings.TrimSpace(after) != "" {
		return nil, response, false
	}
	return calls, "", true
}

var toolUseMarker = regexp.MustCompile(`"type"\s*:\s*"tool_use"`)

// extractToolCalls finds emulated tool calls in a reply that may start with
// ordinary text. It returns the text before the calls, the calls, and any
// text after them. Calls may be objects, arrays of objects, several values
// in a row, and may be wrapped in a code fence.
func extractToolCalls(text string) (before string, calls []ParsedToolCall, after string, ok bool) {
	for _, loc := range toolUseMarker.FindAllStringIndex(text, -1) {
		// Try the nearest few '{' before the marker as the object start.
		tried := 0
		for open := strings.LastIndexByte(text[:loc[0]], '{'); open >= 0 && tried < 4; open = strings.LastIndexByte(text[:open], '{') {
			tried++
			start := open
			// Include an enclosing '[' (array of calls).
			if p := strings.TrimRight(text[:open], " \t\r\n"); strings.HasSuffix(p, "[") {
				start = len(p) - 1
			}
			parsed, end := decodeToolCalls(text[start:])
			if len(parsed) == 0 {
				continue
			}
			return stripTrailingFence(text[:start]), parsed, stripLeadingFence(text[start+end:]), true
		}
	}
	return text, nil, "", false
}

// decodeToolCalls decodes consecutive tool-call JSON values (separated by
// whitespace or code fences) and returns them with the number of bytes used.
func decodeToolCalls(s string) ([]ParsedToolCall, int) {
	var calls []ParsedToolCall
	pos := 0
	for {
		rest := s[pos:]
		skip := len(rest) - len(strings.TrimLeft(rest, " \t\r\n"))
		if r := rest[skip:]; len(calls) > 0 && strings.HasPrefix(r, "```") {
			// A fence between calls: skip the fence line.
			nl := strings.IndexByte(r, '\n')
			if nl < 0 {
				return calls, pos
			}
			next := strings.TrimLeft(r[nl+1:], " \t\r\n")
			if !strings.HasPrefix(next, "{") && !strings.HasPrefix(next, "[") {
				return calls, pos
			}
			skip += nl + 1
		}
		rest = s[pos+skip:]
		if !strings.HasPrefix(strings.TrimLeft(rest, " \t\r\n"), "{") && !strings.HasPrefix(strings.TrimLeft(rest, " \t\r\n"), "[") {
			return calls, pos
		}
		dec := json.NewDecoder(strings.NewReader(rest))
		var raw json.RawMessage
		if dec.Decode(&raw) != nil {
			return calls, pos
		}
		batch, valid := toolCallsFromJSON(raw)
		if !valid {
			return calls, pos
		}
		calls = append(calls, batch...)
		pos += skip + int(dec.InputOffset())
	}
}

// toolCallsFromJSON accepts {"type":"tool_use",...} or an array of them.
func toolCallsFromJSON(raw json.RawMessage) ([]ParsedToolCall, bool) {
	var batch []ParsedToolCall
	if strings.HasPrefix(strings.TrimSpace(string(raw)), "[") {
		if json.Unmarshal(raw, &batch) != nil || len(batch) == 0 {
			return nil, false
		}
	} else {
		var one ParsedToolCall
		if json.Unmarshal(raw, &one) != nil {
			return nil, false
		}
		batch = []ParsedToolCall{one}
	}
	for i := range batch {
		if batch[i].Type != "tool_use" || batch[i].Name == "" {
			return nil, false
		}
		if batch[i].Input == nil {
			batch[i].Input = map[string]interface{}{}
		}
		batch[i].ID = generateToolID()
	}
	return batch, true
}

// stripTrailingFence removes an opening ``` / ```json line at the end of s.
func stripTrailingFence(s string) string {
	t := strings.TrimRight(s, " \t\r\n")
	if i := strings.LastIndex(t, "```"); i >= 0 && !strings.Contains(t[i:], "\n") {
		if lang := strings.TrimSpace(t[i+3:]); lang == "" || lang == "json" || lang == "JSON" {
			return t[:i]
		}
	}
	return s
}

// stripLeadingFence removes a closing ``` at the start of s.
func stripLeadingFence(s string) string {
	t := strings.TrimLeft(s, " \t\r\n")
	if strings.HasPrefix(t, "```") {
		return strings.TrimPrefix(t, "```")
	}
	return s
}

// HasToolsInRequest checks if the request offers tools the model may call.
func HasToolsInRequest(req AnthropicRequest) bool {
	return len(req.Tools) > 0 && (req.ToolChoice == nil || req.ToolChoice.Type != "none")
}

// GenerateToolUseSchema creates a JSON schema to enforce valid tool_use output
// This is used with --json-schema for mandatory tool calls (tool_choice: any/tool)
func GenerateToolUseSchema(tools []Tool, toolChoice *ToolChoice) map[string]interface{} {
	// Collect valid tool names
	var toolNames []interface{}
	for _, t := range tools {
		// If specific tool is required, only allow that one
		if toolChoice != nil && toolChoice.Type == "tool" && toolChoice.Name != "" {
			if t.Name == toolChoice.Name {
				toolNames = append(toolNames, t.Name)
			}
		} else {
			toolNames = append(toolNames, t.Name)
		}
	}

	// If no tools matched (shouldn't happen), allow any string
	if len(toolNames) == 0 {
		for _, t := range tools {
			toolNames = append(toolNames, t.Name)
		}
	}

	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"type": map[string]interface{}{
				"type": "string",
				"enum": []string{"tool_use"},
			},
			"name": map[string]interface{}{
				"type": "string",
				"enum": toolNames,
			},
			"input": map[string]interface{}{
				"type": "object",
			},
		},
		"required":             []string{"type", "name", "input"},
		"additionalProperties": false,
	}
}

// ShouldUseToolSchema returns true if we should use JSON schema for tool calls
func ShouldUseToolSchema(toolChoice *ToolChoice) bool {
	if toolChoice == nil {
		return false
	}
	// Use schema enforcement for mandatory tool calls
	return toolChoice.Type == "any" || toolChoice.Type == "tool"
}

// applyToolEmulation turns emulated tool calls in a collected reply into
// tool_use blocks. Text before a call stays a text block; text after the
// calls (which the model should not write) is appended to it.
func applyToolEmulation(resp *AnthropicResponse) *AnthropicResponse {
	var content []ContentBlock
	found := false
	for _, b := range resp.Content {
		if b.Type != "text" {
			if b.Type == "tool_use" {
				found = true
			}
			content = append(content, b)
			continue
		}
		before, calls, after, ok := extractToolCalls(b.Text)
		if !ok {
			content = append(content, b)
			continue
		}
		found = true
		text := strings.TrimRight(before, " \t\r\n")
		if rest := strings.TrimSpace(after); rest != "" {
			text = strings.TrimSpace(text + "\n\n" + rest)
		}
		if text != "" {
			content = append(content, ContentBlock{Type: "text", Text: text})
		}
		for _, c := range calls {
			content = append(content, ContentBlock{Type: "tool_use", ID: c.ID, Name: c.Name, Input: c.Input})
		}
	}
	if !found {
		return resp
	}
	out := *resp
	out.Content = content
	if resp.StopReason != "max_tokens" && resp.StopReason != "refusal" {
		out.StopReason = "tool_use"
		out.StopDetails = nil
	}
	return &out
}
