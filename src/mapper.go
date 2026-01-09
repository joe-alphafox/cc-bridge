package main

import (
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
	toolMap := map[string]string{
		"bash":       "Bash",
		"shell":      "Bash",
		"execute":    "Bash",
		"read":       "Read",
		"read_file":  "Read",
		"write":      "Write",
		"write_file": "Write",
		"edit":       "Edit",
		"grep":       "Grep",
		"search":     "Grep",
		"glob":       "Glob",
		"find":       "Glob",
		"list":       "Glob",
	}

	var names []string
	seen := make(map[string]bool)

	for _, tool := range tools {
		toolName := strings.ToLower(tool.Name)
		if cliName, ok := toolMap[toolName]; ok {
			if !seen[cliName] {
				names = append(names, cliName)
				seen[cliName] = true
			}
		}
	}

	return names
}

// buildCLIArgs constructs command-line arguments for claude -p
func buildCLIArgs(req AnthropicRequest, streaming bool, imageDirs []string) []string {
	args := []string{"-p"}

	// Model
	args = append(args, "--model", mapModelName(req.Model))

	// Output format
	if streaming {
		args = append(args, "--output-format", "stream-json")
		args = append(args, "--verbose") // Required for stream-json
	} else {
		args = append(args, "--output-format", "json")
	}

	// Temperature
	if req.Temperature != nil {
		args = append(args, "--temperature", fmt.Sprintf("%.2f", *req.Temperature))
	}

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

	return args
}
