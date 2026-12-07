package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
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

// generateMessageID creates a unique message ID.
func generateMessageID() string { return "msg_bridge_" + randomID(24) }

// generateToolID creates a unique tool use ID.
func generateToolID() string { return "toolu_bridge_" + randomID(24) }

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

To call several tools at once, output a JSON array of such objects.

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
1. If a tool is needed, output ONLY the JSON object (no text, no code blocks)
2. If you can answer without tools, respond with normal text
3. Never mix tool calls with text in the same response
4. Stop immediately after the JSON object`
		}
	} else {
		// Default behavior (auto)
		toolPrompt += `

Rules:
1. If a tool is needed, output ONLY the JSON object (no text, no code blocks)
2. If you can answer without tools, respond with normal text
3. Never mix tool calls with text in the same response
4. Stop immediately after the JSON object`
	}

	if existingSystem != "" {
		return toolPrompt + "\n\n---\n\n" + existingSystem
	}
	return toolPrompt
}

// ParseToolCalls checks if response contains tool calls and extracts them
func ParseToolCalls(response string) ([]ParsedToolCall, string, bool) {
	trimmed := stripCodeFence(strings.TrimSpace(response))

	// Quick check: tool calls must start with { or [
	if !strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[") {
		return nil, response, false
	}

	// Accept one object, an array, or several objects/arrays in a row
	// (e.g. one per line).
	dec := json.NewDecoder(strings.NewReader(trimmed))
	var calls []ParsedToolCall
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			if err == io.EOF {
				break
			}
			return nil, response, false
		}
		var batch []ParsedToolCall
		if strings.HasPrefix(strings.TrimSpace(string(raw)), "[") {
			if json.Unmarshal(raw, &batch) != nil {
				return nil, response, false
			}
		} else {
			var one ParsedToolCall
			if json.Unmarshal(raw, &one) != nil {
				return nil, response, false
			}
			batch = []ParsedToolCall{one}
		}
		for _, c := range batch {
			if c.Type != "tool_use" || c.Name == "" {
				return nil, response, false
			}
			if c.Input == nil {
				c.Input = map[string]interface{}{}
			}
			c.ID = generateToolID()
			calls = append(calls, c)
		}
	}
	if len(calls) > 0 {
		return calls, "", true
	}

	// Not a valid tool call, return original response
	return nil, response, false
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

// stripCodeFence removes a surrounding ```/```json fence, if present.
func stripCodeFence(s string) string {
	if !strings.HasPrefix(s, "```") || !strings.HasSuffix(s, "```") || len(s) < 6 {
		return s
	}
	inner := strings.TrimSuffix(s, "```")
	if nl := strings.IndexByte(inner, '\n'); nl >= 0 {
		inner = inner[nl+1:]
	} else {
		inner = strings.TrimPrefix(inner, "```")
	}
	return strings.TrimSpace(inner)
}

// applyToolEmulation turns an emulated tool call in a collected reply into
// tool_use blocks. Thinking blocks are kept in front of the calls.
func applyToolEmulation(resp *AnthropicResponse) *AnthropicResponse {
	var text strings.Builder
	var kept []ContentBlock
	for _, b := range resp.Content {
		switch b.Type {
		case "text":
			text.WriteString(b.Text)
		case "thinking", "redacted_thinking", "tool_use":
			kept = append(kept, b)
		}
	}
	calls, _, ok := ParseToolCalls(text.String())
	if !ok {
		return resp
	}
	out := *resp
	out.Content = kept
	for _, c := range calls {
		out.Content = append(out.Content, ContentBlock{Type: "tool_use", ID: c.ID, Name: c.Name, Input: c.Input})
	}
	if resp.StopReason != "max_tokens" {
		out.StopReason = "tool_use"
	}
	return &out
}
