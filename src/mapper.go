package main

import (
	"encoding/json"
	"fmt"
	"strings"
)

// mapModelName converts Anthropic model names to CLI short names
func mapModelName(model string) string {
	model = strings.ToLower(model)
	switch {
	case strings.Contains(model, "opus"):
		return "opus"
	case strings.Contains(model, "haiku"):
		return "haiku"
	case strings.Contains(model, "sonnet"):
		return "sonnet"
	default:
		return "sonnet" // default to sonnet
	}
}

// buildPrompt constructs the prompt string from messages
func buildPrompt(messages []Message) string {
	var parts []string

	for _, msg := range messages {
		content := extractTextContent(msg.Content)
		if content != "" {
			// For multi-turn, prefix with role for context
			if msg.Role == "assistant" {
				parts = append(parts, fmt.Sprintf("Assistant: %s", content))
			} else {
				parts = append(parts, content)
			}
		}
	}

	return strings.Join(parts, "\n\n")
}

// extractTextContent extracts text from content which may be string or []ContentBlock
func extractTextContent(content interface{}) string {
	switch v := content.(type) {
	case string:
		return v
	case []interface{}:
		var texts []string
		for _, item := range v {
			if block, ok := item.(map[string]interface{}); ok {
				if block["type"] == "text" {
					if text, ok := block["text"].(string); ok {
						texts = append(texts, text)
					}
				}
			}
		}
		return strings.Join(texts, "\n")
	default:
		return fmt.Sprintf("%v", v)
	}
}

// mapToolNames converts Anthropic tool schemas to CLI tool names
func mapToolNames(tools []Tool) []string {
	// Map common tool names to CLI equivalents
	toolNameMap := map[string]string{
		"bash":                       "Bash",
		"shell":                      "Bash",
		"execute":                    "Bash",
		"read":                       "Read",
		"read_file":                  "Read",
		"write":                      "Write",
		"write_file":                 "Write",
		"edit":                       "Edit",
		"str_replace_based_edit_tool": "Edit", // Anthropic's text editor tool name
		"grep":                       "Grep",
		"search":                     "Grep",
		"glob":                       "Glob",
		"find":                       "Glob",
		"list":                       "Glob",
	}

	// Map Anthropic built-in tool types to CLI equivalents
	// These are schema-less tools with type field (e.g., "bash_20250124")
	toolTypeMap := map[string]string{
		"bash_20250124":         "Bash", // Anthropic bash tool (no beta header required)
		"bash_20241022":         "Bash", // Older version
		"text_editor_20250728":  "Edit", // Anthropic text editor (no beta header required)
		"text_editor_20250124":  "Edit", // Older version
		"text_editor_20241022":  "Edit", // Older version
	}

	var names []string
	seen := make(map[string]bool)

	for _, tool := range tools {
		var cliName string

		// First, check if this is an Anthropic built-in tool (has type field)
		if tool.Type != "" {
			if mapped, ok := toolTypeMap[tool.Type]; ok {
				cliName = mapped
			}
		}

		// If not found by type, try by name
		if cliName == "" {
			toolName := strings.ToLower(tool.Name)
			if mapped, ok := toolNameMap[toolName]; ok {
				cliName = mapped
			}
		}

		// Add to list if found and not already seen
		if cliName != "" && !seen[cliName] {
			names = append(names, cliName)
			seen[cliName] = true
		}
	}

	return names
}

// buildCLIArgs constructs command-line arguments for claude -p
func buildCLIArgs(req AnthropicRequest, streaming bool, imageDirs []string) []string {
	args := []string{"-p"}

	// Model
	args = append(args, "--model", mapModelName(req.Model))

	// Performance optimizations for bridge use
	args = append(args, "--no-session-persistence")      // Ephemeral sessions, no disk storage
	args = append(args, "--dangerously-skip-permissions") // Bridge handles its own security

	// Output format
	if streaming {
		args = append(args, "--output-format", "stream-json")
		args = append(args, "--verbose") // Required for stream-json
	} else {
		args = append(args, "--output-format", "json")
	}

	// Note: temperature, top_p, top_k, stop_sequences are accepted by the API
	// but not passed to CLI (no CLI support). They won't break SDK code.

	// System prompt
	if req.System != "" {
		args = append(args, "--append-system-prompt", req.System)
	}

	// Tools - always include Read for image support
	toolNames := []string{"Read"} // Required for vision
	if len(req.Tools) > 0 {
		mappedTools := mapToolNames(req.Tools)
		for _, t := range mappedTools {
			if t != "Read" { // Avoid duplicates
				toolNames = append(toolNames, t)
			}
		}
	}
	args = append(args, "--tools", strings.Join(toolNames, ","))

	// Add image directories with permissions for vision support
	if len(imageDirs) > 0 {
		for _, dir := range imageDirs {
			args = append(args, "--add-dir", dir)
		}
		args = append(args, "--permission-mode", "bypassPermissions")
	}

	// Structured output via JSON schema
	// Two cases: user-provided schema OR tool_use schema for mandatory tool calls
	if req.OutputFormat != nil && req.OutputFormat.Type == "json_schema" && req.OutputFormat.Schema != nil {
		// User-provided schema takes precedence
		schemaJSON, err := json.Marshal(req.OutputFormat.Schema)
		if err == nil {
			args = append(args, "--json-schema", string(schemaJSON))
		}
	} else if ShouldUseToolSchema(req.ToolChoice) && len(req.Tools) > 0 {
		// Mandatory tool calls (tool_choice: any/tool) - use JSON schema to enforce format
		toolSchema := GenerateToolUseSchema(req.Tools, req.ToolChoice)
		schemaJSON, err := json.Marshal(toolSchema)
		if err == nil {
			args = append(args, "--json-schema", string(schemaJSON))
		}
	}

	return args
}
