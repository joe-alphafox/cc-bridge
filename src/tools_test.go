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
				"Stop immediately after the last JSON object",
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
		name       string
		response   string
		wantCalls  int
		wantIsCall bool
		wantName   string // First call's name if applicable
	}{
		{
			name:       "single tool call",
			response:   `{"type":"tool_use","name":"get_weather","input":{"location":"Paris"}}`,
			wantCalls:  1,
			wantIsCall: true,
			wantName:   "get_weather",
		},
		{
			name:       "tool call with whitespace",
			response:   `  {"type":"tool_use","name":"search","input":{"query":"test"}}  `,
			wantCalls:  1,
			wantIsCall: true,
			wantName:   "search",
		},
		{
			name:       "array of tool calls",
			response:   `[{"type":"tool_use","name":"tool1","input":{}},{"type":"tool_use","name":"tool2","input":{}}]`,
			wantCalls:  2,
			wantIsCall: true,
			wantName:   "tool1",
		},
		{
			name:       "plain text response",
			response:   "Hello, I'm Claude. How can I help you?",
			wantCalls:  0,
			wantIsCall: false,
		},
		{
			name:       "text starting with JSON-like but not tool call",
			response:   `{"status":"ok","message":"All good"}`,
			wantCalls:  0,
			wantIsCall: false,
		},
		{
			name:       "invalid JSON",
			response:   `{"type":"tool_use",invalid json`,
			wantCalls:  0,
			wantIsCall: false,
		},
		{
			name:       "empty response",
			response:   "",
			wantCalls:  0,
			wantIsCall: false,
		},
		{
			name:       "tool_use without name",
			response:   `{"type":"tool_use","input":{"x":1}}`,
			wantCalls:  0,
			wantIsCall: false,
		},
		{
			name:       "wrong type field",
			response:   `{"type":"text","name":"fake"}`,
			wantCalls:  0,
			wantIsCall: false,
		},
		{
			name:       "fenced tool call",
			response:   "```json\n{\"type\":\"tool_use\",\"name\":\"get_weather\",\"input\":{\"location\":\"Paris\"}}\n```",
			wantCalls:  1,
			wantIsCall: true,
			wantName:   "get_weather",
		},
		{
			name:       "one call per line",
			response:   "{\"type\":\"tool_use\",\"name\":\"a\",\"input\":{}}\n{\"type\":\"tool_use\",\"name\":\"b\",\"input\":{}}",
			wantCalls:  2,
			wantIsCall: true,
			wantName:   "a",
		},
		{
			name:       "tool call followed by prose",
			response:   `{"type":"tool_use","name":"a","input":{}} and then some text`,
			wantCalls:  0,
			wantIsCall: false,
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
		{
			name: "tool_choice none",
			req: AnthropicRequest{
				Model:      "claude-sonnet-4-20250514",
				Tools:      []Tool{{Name: "test"}},
				ToolChoice: &ToolChoice{Type: "none"},
			},
			want: false,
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

func TestToolCallJSON_Serialization(t *testing.T) {
	// Test that the tool use response serializes correctly for SDK consumption
	resp := applyToolEmulation(&AnthropicResponse{
		ID: "msg_test", Type: "message", Role: "assistant", Model: "claude-sonnet-4-20250514", StopReason: "end_turn",
		Content: []ContentBlock{{Type: "text", Text: `{"type":"tool_use","name":"calculate","input":{"expression":"2+2"}}`}},
		Usage:   Usage{InputTokens: 10, OutputTokens: 5},
	})
	resp.Content[0].ID = "toolu_test"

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

func TestDescribeTools_BuiltinTypes(t *testing.T) {
	tools := describeTools([]Tool{
		{Type: "bash_20250124", Name: "bash"},
		{Type: "text_editor_20250728", Name: "str_replace_based_edit_tool"},
		{Name: "custom", InputSchema: map[string]interface{}{"type": "object"}},
	})
	if tools[0].InputSchema == nil || tools[0].Description == "" {
		t.Errorf("bash tool not described: %+v", tools[0])
	}
	if tools[1].InputSchema["required"] == nil {
		t.Errorf("text editor tool schema missing: %+v", tools[1])
	}
	if tools[2].Description != "" {
		t.Errorf("custom tool should be untouched: %+v", tools[2])
	}
}

func TestApplyToolEmulation(t *testing.T) {
	resp := &AnthropicResponse{
		ID: "msg_1", StopReason: "end_turn",
		Content: []ContentBlock{
			{Type: "thinking", Signature: "sig"},
			{Type: "text", Text: `{"type":"tool_use","name":"get_weather","input":{"location":"Paris"}}`},
		},
	}
	out := applyToolEmulation(resp)
	if out.StopReason != "tool_use" {
		t.Errorf("stop_reason = %q, want tool_use", out.StopReason)
	}
	if len(out.Content) != 2 || out.Content[0].Type != "thinking" || out.Content[1].Type != "tool_use" {
		t.Fatalf("unexpected content: %+v", out.Content)
	}
	if !strings.HasPrefix(out.Content[1].ID, "toolu_") {
		t.Errorf("tool id = %q", out.Content[1].ID)
	}

	plain := &AnthropicResponse{StopReason: "end_turn", Content: []ContentBlock{{Type: "text", Text: "hi"}}}
	if got := applyToolEmulation(plain); got != plain {
		t.Error("plain text response should be returned unchanged")
	}
}
