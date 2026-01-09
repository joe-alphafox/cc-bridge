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
func GenerateToolSystemPrompt(tools []Tool, existingSystem string, toolChoice *ToolChoice) string {
	toolsJSON, _ := json.MarshalIndent(tools, "", "  ")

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

// GenerateThinkingPrompt creates a system prompt that simulates extended thinking
func GenerateThinkingPrompt(thinking *ThinkingConfig, existingSystem string) string {
	if thinking == nil || thinking.Type != "enabled" {
		return existingSystem
	}

	thinkingPrompt := `IMPORTANT: Before answering, you MUST show your reasoning process.

Format your response as follows:
1. First, wrap your thinking/reasoning in <thinking> tags
2. Then provide your final answer after the thinking block

Example format:
<thinking>
[Your step-by-step reasoning here...]
</thinking>

[Your final answer here]

Rules:
- Always include <thinking> tags with your reasoning process
- Be thorough in your thinking - consider multiple angles
- The thinking section should be substantive, not just a summary
- After thinking, provide a clear, direct answer`

	if existingSystem != "" {
		return thinkingPrompt + "\n\n---\n\n" + existingSystem
	}
	return thinkingPrompt
}

// ParseThinkingBlocks extracts thinking content from response
func ParseThinkingBlocks(response string) (thinking string, answer string, hasThinking bool) {
	// Look for <thinking>...</thinking> blocks
	startTag := "<thinking>"
	endTag := "</thinking>"

	startIdx := strings.Index(response, startTag)
	if startIdx == -1 {
		return "", response, false
	}

	endIdx := strings.Index(response, endTag)
	if endIdx == -1 {
		return "", response, false
	}

	thinking = strings.TrimSpace(response[startIdx+len(startTag) : endIdx])

	// Get the content after the thinking block
	afterThinking := strings.TrimSpace(response[endIdx+len(endTag):])

	return thinking, afterThinking, true
}

// FormatThinkingResponse creates an Anthropic response with thinking blocks
func FormatThinkingResponse(thinking, answer string, req AnthropicRequest, usage Usage) *AnthropicResponse {
	content := []ContentBlock{}

	if thinking != "" {
		content = append(content, ContentBlock{
			Type:     "thinking",
			Thinking: thinking,
		})
	}

	content = append(content, ContentBlock{
		Type: "text",
		Text: answer,
	})

	return &AnthropicResponse{
		ID:         generateMessageID(),
		Type:       "message",
		Role:       "assistant",
		Content:    content,
		Model:      req.Model,
		StopReason: "end_turn",
		Usage:      usage,
	}
}

// HasThinkingEnabled checks if thinking is enabled in the request
func HasThinkingEnabled(req AnthropicRequest) bool {
	return req.Thinking != nil && req.Thinking.Type == "enabled"
}
