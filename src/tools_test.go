package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestGenerateToolSystemPrompt(t *testing.T) {
	tests := []struct {
		name           string
		tools          []Tool
		existingSystem string
		toolChoice     *ToolChoice
		wantContains   []string
	}{
		{
			name: "single tool",
			tools: []Tool{
				{
					Name:        "get_weather",
					Description: "Get weather for a location",
					InputSchema: map[string]interface{}{
						"type": "object",
						"properties": map[string]interface{}{
							"location": map[string]interface{}{"type": "string"},
						},
						"required": []string{"location"},
					},
				},
			},
			existingSystem: "",
			toolChoice:     nil,
			wantContains: []string{
				"<tools>",
				"</tools>",
				"get_weather",
				"Get weather for a location",
				`{"type":"tool_use","name":"<TOOL_NAME>","input":{<PARAMETERS>}}`,
				"output ONLY the JSON object",
			},
		},
		{
			name: "with existing system prompt",
			tools: []Tool{
				{Name: "test_tool", Description: "A test tool"},
			},
			existingSystem: "You are a helpful assistant.",
			toolChoice:     nil,
			wantContains: []string{
				"<tools>",
				"test_tool",
				"---",
				"You are a helpful assistant.",
			},
		},
		{
			name:           "multiple tools",
			tools:          []Tool{{Name: "tool_a"}, {Name: "tool_b"}},
			existingSystem: "",
			toolChoice:     nil,
			wantContains:   []string{"tool_a", "tool_b"},
		},
		{
			name:           "tool_choice any",
			tools:          []Tool{{Name: "my_tool"}},
			existingSystem: "",
			toolChoice:     &ToolChoice{Type: "any"},
			wantContains:   []string{"MANDATORY", "MUST call one of these tools"},
		},
		{
			name:           "tool_choice specific tool",
			tools:          []Tool{{Name: "specific_tool"}, {Name: "other_tool"}},
			existingSystem: "",
			toolChoice:     &ToolChoice{Type: "tool", Name: "specific_tool"},
			wantContains:   []string{"MANDATORY", `MUST call the "specific_tool" tool`},
		},
		{
			name:           "tool_choice auto",
			tools:          []Tool{{Name: "my_tool"}},
			existingSystem: "",
			toolChoice:     &ToolChoice{Type: "auto"},
			wantContains:   []string{"If you can answer without tools"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := GenerateToolSystemPrompt(tt.tools, tt.existingSystem, tt.toolChoice)
			for _, want := range tt.wantContains {
				if !strings.Contains(result, want) {
					t.Errorf("GenerateToolSystemPrompt() missing %q\nGot: %s", want, result)
				}
			}
		})
	}
}

func TestParseToolCalls(t *testing.T) {
	tests := []struct {
		name        string
		response    string
		wantCalls   int
		wantIsCall  bool
		wantName    string // First call's name if applicable
	}{
		{
			name:        "single tool call",
			response:    `{"type":"tool_use","name":"get_weather","input":{"location":"Paris"}}`,
			wantCalls:   1,
			wantIsCall:  true,
			wantName:    "get_weather",
		},
		{
			name:        "tool call with whitespace",
			response:    `  {"type":"tool_use","name":"search","input":{"query":"test"}}  `,
			wantCalls:   1,
			wantIsCall:  true,
			wantName:    "search",
		},
		{
			name:        "array of tool calls",
			response:    `[{"type":"tool_use","name":"tool1","input":{}},{"type":"tool_use","name":"tool2","input":{}}]`,
			wantCalls:   2,
			wantIsCall:  true,
			wantName:    "tool1",
		},
		{
			name:        "plain text response",
			response:    "Hello, I'm Claude. How can I help you?",
			wantCalls:   0,
			wantIsCall:  false,
		},
		{
			name:        "text starting with JSON-like but not tool call",
			response:    `{"status":"ok","message":"All good"}`,
			wantCalls:   0,
			wantIsCall:  false,
		},
		{
			name:        "invalid JSON",
			response:    `{"type":"tool_use",invalid json`,
			wantCalls:   0,
			wantIsCall:  false,
		},
		{
			name:        "empty response",
			response:    "",
			wantCalls:   0,
			wantIsCall:  false,
		},
		{
			name:        "tool_use without name",
			response:    `{"type":"tool_use","input":{"x":1}}`,
			wantCalls:   0,
			wantIsCall:  false,
		},
		{
			name:        "wrong type field",
			response:    `{"type":"text","name":"fake"}`,
			wantCalls:   0,
			wantIsCall:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls, _, isCall := ParseToolCalls(tt.response)

			if isCall != tt.wantIsCall {
				t.Errorf("ParseToolCalls() isCall = %v, want %v", isCall, tt.wantIsCall)
			}

			if len(calls) != tt.wantCalls {
				t.Errorf("ParseToolCalls() got %d calls, want %d", len(calls), tt.wantCalls)
			}

			if tt.wantIsCall && len(calls) > 0 {
				if calls[0].Name != tt.wantName {
					t.Errorf("ParseToolCalls() first call name = %q, want %q", calls[0].Name, tt.wantName)
				}
				if calls[0].ID == "" {
					t.Error("ParseToolCalls() tool ID should not be empty")
				}
			}
		})
	}
}

func TestParseToolCalls_UniqueIDs(t *testing.T) {
	// Test that multiple calls to ParseToolCalls generate unique IDs
	response := `{"type":"tool_use","name":"test","input":{}}`

	calls1, _, _ := ParseToolCalls(response)
	calls2, _, _ := ParseToolCalls(response)

	if calls1[0].ID == calls2[0].ID {
		t.Errorf("ParseToolCalls() should generate unique IDs, got same ID: %s", calls1[0].ID)
	}
}

func TestFormatToolUseResponse(t *testing.T) {
	calls := []ParsedToolCall{
		{
			Type:  "tool_use",
			Name:  "get_weather",
			Input: map[string]interface{}{"location": "Tokyo"},
			ID:    "toolu_123",
		},
	}

	req := AnthropicRequest{
		Model: "claude-sonnet-4-20250514",
	}

	usage := Usage{InputTokens: 100, OutputTokens: 50}

	resp := FormatToolUseResponse(calls, req, usage)

	if resp.Type != "message" {
		t.Errorf("Type = %q, want %q", resp.Type, "message")
	}

	if resp.Role != "assistant" {
		t.Errorf("Role = %q, want %q", resp.Role, "assistant")
	}

	if resp.StopReason != "tool_use" {
		t.Errorf("StopReason = %q, want %q", resp.StopReason, "tool_use")
	}

	if len(resp.Content) != 1 {
		t.Fatalf("Content length = %d, want 1", len(resp.Content))
	}

	block := resp.Content[0]
	if block.Type != "tool_use" {
		t.Errorf("Content[0].Type = %q, want %q", block.Type, "tool_use")
	}
	if block.Name != "get_weather" {
		t.Errorf("Content[0].Name = %q, want %q", block.Name, "get_weather")
	}
	if block.ID != "toolu_123" {
		t.Errorf("Content[0].ID = %q, want %q", block.ID, "toolu_123")
	}

	// Check input is preserved
	inputMap, ok := block.Input.(map[string]interface{})
	if !ok {
		t.Fatal("Content[0].Input should be map[string]interface{}")
	}
	if inputMap["location"] != "Tokyo" {
		t.Errorf("Content[0].Input[location] = %v, want Tokyo", inputMap["location"])
	}

	// Check usage
	if resp.Usage.InputTokens != 100 || resp.Usage.OutputTokens != 50 {
		t.Errorf("Usage = %+v, want {InputTokens:100, OutputTokens:50}", resp.Usage)
	}

	// Check ID is generated
	if resp.ID == "" || !strings.HasPrefix(resp.ID, "msg_") {
		t.Errorf("ID = %q, should start with msg_", resp.ID)
	}
}

func TestConvertMessagesWithTools(t *testing.T) {
	tests := []struct {
		name         string
		messages     []Message
		wantContains []string
	}{
		{
			name: "plain text messages",
			messages: []Message{
				{Role: "user", Content: "Hello"},
				{Role: "assistant", Content: "Hi there!"},
			},
			wantContains: []string{"User: Hello", "Assistant: Hi there!"},
		},
		{
			name: "message with tool_use block",
			messages: []Message{
				{Role: "user", Content: "What's the weather?"},
				{
					Role: "assistant",
					Content: []interface{}{
						map[string]interface{}{
							"type":  "tool_use",
							"name":  "get_weather",
							"input": map[string]interface{}{"location": "NYC"},
						},
					},
				},
			},
			wantContains: []string{
				"User: What's the weather?",
				"Assistant: {",
				`"type":"tool_use"`,
				`"name":"get_weather"`,
			},
		},
		{
			name: "message with tool_result block",
			messages: []Message{
				{
					Role: "user",
					Content: []interface{}{
						map[string]interface{}{
							"type":        "tool_result",
							"tool_use_id": "toolu_123",
							"content":     "72°F and sunny",
						},
					},
				},
			},
			wantContains: []string{
				"[Tool Result for toolu_123]: 72°F and sunny",
			},
		},
		{
			name: "mixed content blocks",
			messages: []Message{
				{
					Role: "user",
					Content: []interface{}{
						map[string]interface{}{
							"type": "text",
							"text": "Here's the result:",
						},
						map[string]interface{}{
							"type":        "tool_result",
							"tool_use_id": "toolu_456",
							"content":     "Success!",
						},
					},
				},
			},
			wantContains: []string{
				"User: Here's the result:",
				"[Tool Result for toolu_456]: Success!",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ConvertMessagesWithTools(tt.messages)
			for _, want := range tt.wantContains {
				if !strings.Contains(result, want) {
					t.Errorf("ConvertMessagesWithTools() missing %q\nGot: %s", want, result)
				}
			}
		})
	}
}

func TestHasToolsInRequest(t *testing.T) {
	tests := []struct {
		name string
		req  AnthropicRequest
		want bool
	}{
		{
			name: "no tools",
			req:  AnthropicRequest{Model: "claude-sonnet-4-20250514"},
			want: false,
		},
		{
			name: "empty tools array",
			req:  AnthropicRequest{Model: "claude-sonnet-4-20250514", Tools: []Tool{}},
			want: false,
		},
		{
			name: "with tools",
			req: AnthropicRequest{
				Model: "claude-sonnet-4-20250514",
				Tools: []Tool{{Name: "test"}},
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := HasToolsInRequest(tt.req); got != tt.want {
				t.Errorf("HasToolsInRequest() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHasToolResultInMessages(t *testing.T) {
	tests := []struct {
		name     string
		messages []Message
		want     bool
	}{
		{
			name: "no tool results",
			messages: []Message{
				{Role: "user", Content: "Hello"},
			},
			want: false,
		},
		{
			name: "with tool_result",
			messages: []Message{
				{
					Role: "user",
					Content: []interface{}{
						map[string]interface{}{
							"type":        "tool_result",
							"tool_use_id": "toolu_123",
							"content":     "result",
						},
					},
				},
			},
			want: true,
		},
		{
			name: "text blocks only",
			messages: []Message{
				{
					Role: "user",
					Content: []interface{}{
						map[string]interface{}{
							"type": "text",
							"text": "Hello",
						},
					},
				},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := HasToolResultInMessages(tt.messages); got != tt.want {
				t.Errorf("HasToolResultInMessages() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGenerateThinkingPrompt(t *testing.T) {
	tests := []struct {
		name         string
		thinking     *ThinkingConfig
		existing     string
		wantContains []string
		wantEmpty    bool
	}{
		{
			name:      "nil thinking config",
			thinking:  nil,
			existing:  "Be helpful",
			wantEmpty: false,
		},
		{
			name:     "disabled thinking",
			thinking: &ThinkingConfig{Type: "disabled"},
			existing: "Be helpful",
		},
		{
			name:     "enabled thinking",
			thinking: &ThinkingConfig{Type: "enabled", BudgetTokens: 5000},
			existing: "",
			wantContains: []string{
				"<thinking>",
				"reasoning",
				"MUST show",
			},
		},
		{
			name:     "enabled with existing system",
			thinking: &ThinkingConfig{Type: "enabled"},
			existing: "You are a math tutor",
			wantContains: []string{
				"<thinking>",
				"---",
				"You are a math tutor",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := GenerateThinkingPrompt(tt.thinking, tt.existing)

			if tt.thinking == nil || tt.thinking.Type != "enabled" {
				// Should return existing system unchanged
				if result != tt.existing {
					t.Errorf("GenerateThinkingPrompt() = %q, want %q", result, tt.existing)
				}
				return
			}

			for _, want := range tt.wantContains {
				if !strings.Contains(result, want) {
					t.Errorf("GenerateThinkingPrompt() missing %q\nGot: %s", want, result)
				}
			}
		})
	}
}

func TestParseThinkingBlocks(t *testing.T) {
	tests := []struct {
		name         string
		response     string
		wantThinking string
		wantAnswer   string
		wantFound    bool
	}{
		{
			name:         "with thinking block",
			response:     "<thinking>\nLet me analyze this...\n</thinking>\n\nThe answer is 42.",
			wantThinking: "Let me analyze this...",
			wantAnswer:   "The answer is 42.",
			wantFound:    true,
		},
		{
			name:         "no thinking block",
			response:     "The answer is simply 42.",
			wantThinking: "",
			wantAnswer:   "The answer is simply 42.",
			wantFound:    false,
		},
		{
			name:         "incomplete thinking block",
			response:     "<thinking>Started but never closed",
			wantThinking: "",
			wantAnswer:   "<thinking>Started but never closed",
			wantFound:    false,
		},
		{
			name:         "empty thinking block",
			response:     "<thinking></thinking>Final answer here",
			wantThinking: "",
			wantAnswer:   "Final answer here",
			wantFound:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			thinking, answer, found := ParseThinkingBlocks(tt.response)

			if found != tt.wantFound {
				t.Errorf("ParseThinkingBlocks() found = %v, want %v", found, tt.wantFound)
			}

			if thinking != tt.wantThinking {
				t.Errorf("ParseThinkingBlocks() thinking = %q, want %q", thinking, tt.wantThinking)
			}

			if answer != tt.wantAnswer {
				t.Errorf("ParseThinkingBlocks() answer = %q, want %q", answer, tt.wantAnswer)
			}
		})
	}
}

func TestHasThinkingEnabled(t *testing.T) {
	tests := []struct {
		name string
		req  AnthropicRequest
		want bool
	}{
		{
			name: "no thinking config",
			req:  AnthropicRequest{Model: "claude-sonnet-4-20250514"},
			want: false,
		},
		{
			name: "thinking disabled",
			req: AnthropicRequest{
				Model:    "claude-sonnet-4-20250514",
				Thinking: &ThinkingConfig{Type: "disabled"},
			},
			want: false,
		},
		{
			name: "thinking enabled",
			req: AnthropicRequest{
				Model:    "claude-sonnet-4-20250514",
				Thinking: &ThinkingConfig{Type: "enabled", BudgetTokens: 10000},
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := HasThinkingEnabled(tt.req); got != tt.want {
				t.Errorf("HasThinkingEnabled() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestToolCallJSON_Serialization(t *testing.T) {
	// Test that the tool use response serializes correctly for SDK consumption
	calls := []ParsedToolCall{
		{
			Type:  "tool_use",
			Name:  "calculate",
			Input: map[string]interface{}{"expression": "2+2"},
			ID:    "toolu_test",
		},
	}

	req := AnthropicRequest{Model: "claude-sonnet-4-20250514"}
	resp := FormatToolUseResponse(calls, req, Usage{InputTokens: 10, OutputTokens: 5})

	// Serialize to JSON
	jsonBytes, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("Failed to marshal response: %v", err)
	}

	jsonStr := string(jsonBytes)

	// Check required fields are present in JSON
	requiredFields := []string{
		`"type":"message"`,
		`"role":"assistant"`,
		`"stop_reason":"tool_use"`,
		`"type":"tool_use"`,
		`"id":"toolu_test"`,
		`"name":"calculate"`,
	}

	for _, field := range requiredFields {
		if !strings.Contains(jsonStr, field) {
			t.Errorf("JSON missing required field: %s\nGot: %s", field, jsonStr)
		}
	}
}

func TestShouldUseToolSchema(t *testing.T) {
	tests := []struct {
		name       string
		toolChoice *ToolChoice
		want       bool
	}{
		{
			name:       "nil tool choice",
			toolChoice: nil,
			want:       false,
		},
		{
			name:       "auto tool choice",
			toolChoice: &ToolChoice{Type: "auto"},
			want:       false,
		},
		{
			name:       "any tool choice",
			toolChoice: &ToolChoice{Type: "any"},
			want:       true,
		},
		{
			name:       "specific tool choice",
			toolChoice: &ToolChoice{Type: "tool", Name: "get_weather"},
			want:       true,
		},
		{
			name:       "empty type",
			toolChoice: &ToolChoice{Type: ""},
			want:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ShouldUseToolSchema(tt.toolChoice); got != tt.want {
				t.Errorf("ShouldUseToolSchema() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGenerateToolUseSchema(t *testing.T) {
	tests := []struct {
		name       string
		tools      []Tool
		toolChoice *ToolChoice
		wantNames  []string // Expected tool names in enum
	}{
		{
			name: "multiple tools with any choice",
			tools: []Tool{
				{Name: "get_weather"},
				{Name: "calculate"},
			},
			toolChoice: &ToolChoice{Type: "any"},
			wantNames:  []string{"get_weather", "calculate"},
		},
		{
			name: "specific tool choice",
			tools: []Tool{
				{Name: "get_weather"},
				{Name: "calculate"},
				{Name: "search"},
			},
			toolChoice: &ToolChoice{Type: "tool", Name: "calculate"},
			wantNames:  []string{"calculate"}, // Only the specific tool
		},
		{
			name: "nil tool choice (fallback to all)",
			tools: []Tool{
				{Name: "tool_a"},
				{Name: "tool_b"},
			},
			toolChoice: nil,
			wantNames:  []string{"tool_a", "tool_b"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			schema := GenerateToolUseSchema(tt.tools, tt.toolChoice)

			// Verify schema structure
			if schema["type"] != "object" {
				t.Errorf("schema type = %v, want 'object'", schema["type"])
			}

			props, ok := schema["properties"].(map[string]interface{})
			if !ok {
				t.Fatal("schema properties should be a map")
			}

			// Check type property
			typeProps, ok := props["type"].(map[string]interface{})
			if !ok {
				t.Fatal("type property should be a map")
			}
			typeEnum, ok := typeProps["enum"].([]string)
			if !ok || len(typeEnum) != 1 || typeEnum[0] != "tool_use" {
				t.Errorf("type enum = %v, want ['tool_use']", typeEnum)
			}

			// Check name property
			nameProps, ok := props["name"].(map[string]interface{})
			if !ok {
				t.Fatal("name property should be a map")
			}
			nameEnum, ok := nameProps["enum"].([]interface{})
			if !ok {
				t.Fatalf("name enum should be []interface{}, got %T", nameProps["enum"])
			}

			// Verify tool names in enum
			if len(nameEnum) != len(tt.wantNames) {
				t.Errorf("name enum length = %d, want %d", len(nameEnum), len(tt.wantNames))
			}

			for i, wantName := range tt.wantNames {
				if i < len(nameEnum) && nameEnum[i] != wantName {
					t.Errorf("name enum[%d] = %v, want %v", i, nameEnum[i], wantName)
				}
			}

			// Check required fields
			required, ok := schema["required"].([]string)
			if !ok {
				t.Fatal("required should be []string")
			}
			if len(required) != 3 {
				t.Errorf("required length = %d, want 3", len(required))
			}

			// Check additionalProperties
			if schema["additionalProperties"] != false {
				t.Error("additionalProperties should be false")
			}
		})
	}
}

func TestGenerateToolUseSchema_JSONOutput(t *testing.T) {
	// Test that the schema serializes to valid JSON
	tools := []Tool{
		{Name: "my_tool", Description: "A test tool"},
	}
	toolChoice := &ToolChoice{Type: "any"}

	schema := GenerateToolUseSchema(tools, toolChoice)

	jsonBytes, err := json.Marshal(schema)
	if err != nil {
		t.Fatalf("Failed to marshal schema: %v", err)
	}

	jsonStr := string(jsonBytes)

	// Verify key parts of the JSON
	expectedParts := []string{
		`"type":"object"`,
		`"tool_use"`,
		`"my_tool"`,
		`"additionalProperties":false`,
	}

	for _, part := range expectedParts {
		if !strings.Contains(jsonStr, part) {
			t.Errorf("JSON missing %q\nGot: %s", part, jsonStr)
		}
	}
}
