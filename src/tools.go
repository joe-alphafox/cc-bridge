package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
)

// toolIDCounter for generating unique tool IDs
var toolIDCounter uint64

// ParsedToolCall represents a tool call extracted from CLI response
type ParsedToolCall struct {
	Type  string                 `json:"type"`
	Name  string                 `json:"name"`
	Input map[string]interface{} `json:"input"`
	ID    string                 `json:"-"` // Generated, not from JSON
}

// generateToolID creates a unique tool use ID
func generateToolID() string {
	id := atomic.AddUint64(&toolIDCounter, 1)
	return fmt.Sprintf("toolu_%d", id)
}

// GenerateToolSystemPrompt creates the system prompt for tool use emulation
func GenerateToolSystemPrompt(tools []Tool, existingSystem string) string {
	toolsJSON, _ := json.MarshalIndent(tools, "", "  ")

	toolPrompt := fmt.Sprintf(`You have access to the following tools:

<tools>
%s
</tools>

IMPORTANT - Tool Calling Instructions:
When you need to use a tool, respond with ONLY this JSON format (nothing else):
{"type":"tool_use","name":"TOOL_NAME","input":{...}}

Rules:
1. Output ONLY the JSON. No other text before or after.
2. Stop immediately after the JSON. Wait for the tool result.
3. If you can answer without using tools, respond normally with text.
4. Only use tools from the list above.`, string(toolsJSON))

	if existingSystem != "" {
		return toolPrompt + "\n\n---\n\n" + existingSystem
	}
	return toolPrompt
}

// ParseToolCalls checks if response contains tool calls and extracts them
func ParseToolCalls(response string) ([]ParsedToolCall, string, bool) {
	trimmed := strings.TrimSpace(response)

	// Quick check: tool calls must start with { or [
	if !strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[") {
		return nil, response, false
	}

	// Try parsing as a single tool call
	var single ParsedToolCall
	if err := json.Unmarshal([]byte(trimmed), &single); err == nil {
		if single.Type == "tool_use" && single.Name != "" {
			single.ID = generateToolID()
			return []ParsedToolCall{single}, "", true
		}
	}

	// Try parsing as array of tool calls
	var multiple []ParsedToolCall
	if err := json.Unmarshal([]byte(trimmed), &multiple); err == nil {
		valid := make([]ParsedToolCall, 0, len(multiple))
		for _, call := range multiple {
			if call.Type == "tool_use" && call.Name != "" {
				call.ID = generateToolID()
				valid = append(valid, call)
			}
		}
		if len(valid) > 0 {
			return valid, "", true
		}
	}

	// Not a valid tool call, return original response
	return nil, response, false
}

// FormatToolUseResponse creates an Anthropic-compatible tool_use response
func FormatToolUseResponse(calls []ParsedToolCall, req AnthropicRequest, usage Usage) *AnthropicResponse {
	content := make([]ContentBlock, len(calls))
	for i, call := range calls {
		content[i] = ContentBlock{
			Type:  "tool_use",
			ID:    call.ID,
			Name:  call.Name,
			Input: call.Input,
		}
	}

	return &AnthropicResponse{
		ID:         generateMessageID(),
		Type:       "message",
		Role:       "assistant",
		Content:    content,
		Model:      req.Model,
		StopReason: "tool_use",
		Usage:      usage,
	}
}

// ConvertMessagesWithTools converts messages to text prompt, handling tool_use and tool_result
func ConvertMessagesWithTools(messages []Message) string {
	var parts []string

	for _, msg := range messages {
		switch v := msg.Content.(type) {
		case string:
			prefix := "User: "
			if msg.Role == "assistant" {
				prefix = "Assistant: "
			}
			parts = append(parts, prefix+v)

		case []interface{}:
			for _, block := range v {
				b, ok := block.(map[string]interface{})
				if !ok {
					continue
				}

				blockType, _ := b["type"].(string)

				switch blockType {
				case "text":
					text, _ := b["text"].(string)
					prefix := "User: "
					if msg.Role == "assistant" {
						prefix = "Assistant: "
					}
					if text != "" {
						parts = append(parts, prefix+text)
					}

				case "tool_use":
					// Reconstruct the JSON that Claude would have output
					name, _ := b["name"].(string)
					input, _ := b["input"].(map[string]interface{})
					callJSON, _ := json.Marshal(map[string]interface{}{
						"type":  "tool_use",
						"name":  name,
						"input": input,
					})
					parts = append(parts, "Assistant: "+string(callJSON))

				case "tool_result":
					// Format tool result for Claude to see
					content, _ := b["content"].(string)
					toolUseID, _ := b["tool_use_id"].(string)
					if content != "" {
						parts = append(parts, fmt.Sprintf("[Tool Result for %s]: %s", toolUseID, content))
					}
				}
			}
		}
	}

	return strings.Join(parts, "\n\n")
}

// HasToolsInRequest checks if the request includes tools
func HasToolsInRequest(req AnthropicRequest) bool {
	return len(req.Tools) > 0
}

// HasToolResultInMessages checks if messages contain tool_result blocks
func HasToolResultInMessages(messages []Message) bool {
	for _, msg := range messages {
		if blocks, ok := msg.Content.([]interface{}); ok {
			for _, block := range blocks {
				if b, ok := block.(map[string]interface{}); ok {
					if b["type"] == "tool_result" {
						return true
					}
				}
			}
		}
	}
	return false
}
