package main

import (
	"testing"
)

func TestMapModelName(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"opus full name", "claude-opus-4-5-20251101", "opus"},
		{"sonnet full name", "claude-sonnet-4-20250514", "sonnet"},
		{"haiku full name", "claude-haiku-3-5-20241022", "haiku"},
		{"opus uppercase", "CLAUDE-OPUS-4", "opus"},
		{"sonnet mixed case", "Claude-Sonnet-4", "sonnet"},
		{"just opus", "opus", "opus"},
		{"just sonnet", "sonnet", "sonnet"},
		{"just haiku", "haiku", "haiku"},
		{"unknown defaults to sonnet", "gpt-4", "sonnet"},
		{"empty defaults to sonnet", "", "sonnet"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := mapModelName(tt.input)
			if result != tt.expected {
				t.Errorf("mapModelName(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}

func TestBuildPrompt(t *testing.T) {
	tests := []struct {
		name     string
		messages []Message
		expected string
	}{
		{
			name: "single user message",
			messages: []Message{
				{Role: "user", Content: "Hello"},
			},
			expected: "Hello",
		},
		{
			name: "user and assistant",
			messages: []Message{
				{Role: "user", Content: "Hello"},
				{Role: "assistant", Content: "Hi there!"},
				{Role: "user", Content: "How are you?"},
			},
			expected: "Hello\n\nAssistant: Hi there!\n\nHow are you?",
		},
		{
			name: "content as array",
			messages: []Message{
				{Role: "user", Content: []interface{}{
					map[string]interface{}{"type": "text", "text": "Hello world"},
				}},
			},
			expected: "Hello world",
		},
		{
			name: "multiple text blocks",
			messages: []Message{
				{Role: "user", Content: []interface{}{
					map[string]interface{}{"type": "text", "text": "First"},
					map[string]interface{}{"type": "text", "text": "Second"},
				}},
			},
			expected: "First\nSecond",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := buildPrompt(tt.messages)
			if result != tt.expected {
				t.Errorf("buildPrompt() = %q, want %q", result, tt.expected)
			}
		})
	}
}

func TestExtractTextContent(t *testing.T) {
	tests := []struct {
		name     string
		content  interface{}
		expected string
	}{
		{"string content", "Hello", "Hello"},
		{"empty string", "", ""},
		{
			"array with text block",
			[]interface{}{
				map[string]interface{}{"type": "text", "text": "Hello"},
			},
			"Hello",
		},
		{
			"array with multiple text blocks",
			[]interface{}{
				map[string]interface{}{"type": "text", "text": "Hello"},
				map[string]interface{}{"type": "text", "text": "World"},
			},
			"Hello\nWorld",
		},
		{
			"array with non-text blocks ignored",
			[]interface{}{
				map[string]interface{}{"type": "image", "url": "http://example.com"},
				map[string]interface{}{"type": "text", "text": "Caption"},
			},
			"Caption",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := extractTextContent(tt.content)
			if result != tt.expected {
				t.Errorf("extractTextContent() = %q, want %q", result, tt.expected)
			}
		})
	}
}

func TestMapToolNames(t *testing.T) {
	tests := []struct {
		name     string
		tools    []Tool
		expected []string
	}{
		{
			name:     "empty tools",
			tools:    []Tool{},
			expected: nil,
		},
		{
			name: "bash tool",
			tools: []Tool{
				{Name: "bash", Description: "Run commands"},
			},
			expected: []string{"Bash"},
		},
		{
			name: "multiple tools",
			tools: []Tool{
				{Name: "bash"},
				{Name: "read"},
				{Name: "write"},
			},
			expected: []string{"Bash", "Read", "Write"},
		},
		{
			name: "case insensitive",
			tools: []Tool{
				{Name: "BASH"},
				{Name: "Read"},
				{Name: "WRITE"},
			},
			expected: []string{"Bash", "Read", "Write"},
		},
		{
			name: "deduplication",
			tools: []Tool{
				{Name: "bash"},
				{Name: "shell"}, // maps to Bash
				{Name: "execute"}, // maps to Bash
			},
			expected: []string{"Bash"},
		},
		{
			name: "unknown tools ignored",
			tools: []Tool{
				{Name: "bash"},
				{Name: "unknown_tool"},
				{Name: "read"},
			},
			expected: []string{"Bash", "Read"},
		},
		{
			name: "alternative names",
			tools: []Tool{
				{Name: "read_file"},
				{Name: "write_file"},
				{Name: "search"},
				{Name: "find"},
			},
			expected: []string{"Read", "Write", "Grep", "Glob"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := mapToolNames(tt.tools)
			if len(result) != len(tt.expected) {
				t.Errorf("mapToolNames() returned %d items, want %d", len(result), len(tt.expected))
				return
			}
			for i, v := range result {
				if v != tt.expected[i] {
					t.Errorf("mapToolNames()[%d] = %q, want %q", i, v, tt.expected[i])
				}
			}
		})
	}
}

func TestBuildCLIArgs(t *testing.T) {
	temp := 0.7

	tests := []struct {
		name      string
		req       AnthropicRequest
		streaming bool
		contains  []string
		excludes  []string
	}{
		{
			name: "basic non-streaming",
			req: AnthropicRequest{
				Model: "claude-sonnet-4-20250514",
			},
			streaming: false,
			contains:  []string{"-p", "--model", "sonnet", "--output-format", "json"},
			excludes:  []string{"stream-json", "--verbose"},
		},
		{
			name: "basic streaming",
			req: AnthropicRequest{
				Model: "claude-sonnet-4-20250514",
			},
			streaming: true,
			contains:  []string{"-p", "--model", "sonnet", "--output-format", "stream-json", "--verbose"},
			excludes:  []string{},
		},
		{
			name: "with temperature",
			req: AnthropicRequest{
				Model:       "claude-sonnet-4-20250514",
				Temperature: &temp,
			},
			streaming: false,
			contains:  []string{"--temperature", "0.70"},
		},
		{
			name: "with system prompt",
			req: AnthropicRequest{
				Model:  "claude-sonnet-4-20250514",
				System: "You are helpful",
			},
			streaming: false,
			contains:  []string{"--append-system-prompt", "You are helpful"},
		},
		{
			name: "with tools",
			req: AnthropicRequest{
				Model: "claude-sonnet-4-20250514",
				Tools: []Tool{
					{Name: "bash"},
					{Name: "read"},
				},
			},
			streaming: false,
			contains:  []string{"--tools", "Read,Bash"}, // Read always first for vision support
		},
		{
			name: "opus model",
			req: AnthropicRequest{
				Model: "claude-opus-4-5-20251101",
			},
			streaming: false,
			contains:  []string{"--model", "opus"},
		},
		{
			name: "haiku model",
			req: AnthropicRequest{
				Model: "claude-haiku-3-5-20241022",
			},
			streaming: false,
			contains:  []string{"--model", "haiku"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := buildCLIArgs(tt.req, tt.streaming, nil)
			resultStr := joinArgs(result)

			for _, s := range tt.contains {
				if !containsArg(result, s) {
					t.Errorf("buildCLIArgs() = %v, should contain %q", resultStr, s)
				}
			}

			for _, s := range tt.excludes {
				if containsArg(result, s) {
					t.Errorf("buildCLIArgs() = %v, should not contain %q", resultStr, s)
				}
			}
		})
	}
}

// Helper functions for tests
func containsArg(args []string, target string) bool {
	for _, arg := range args {
		if arg == target {
			return true
		}
	}
	return false
}

func joinArgs(args []string) string {
	result := ""
	for i, arg := range args {
		if i > 0 {
			result += " "
		}
		result += arg
	}
	return result
}
