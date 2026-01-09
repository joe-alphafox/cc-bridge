//go:build integration

package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Integration tests require the Claude CLI to be installed and authenticated.
// Run with: go test -tags=integration -v ./...

func TestIntegration_HealthEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(handleHealth))
	defer server.Close()

	resp, err := http.Get(server.URL + "/health")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}

	body, _ := io.ReadAll(resp.Body)
	if string(body) != "OK" {
		t.Errorf("body = %q, want %q", string(body), "OK")
	}
}

func TestIntegration_NonStreamingRequest(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	server := httptest.NewServer(http.HandlerFunc(handleMessages))
	defer server.Close()

	reqBody := `{
		"model": "claude-haiku-3-5-20241022",
		"messages": [{"role": "user", "content": "Say exactly: Hello Test"}],
		"max_tokens": 50
	}`

	resp, err := http.Post(
		server.URL+"/v1/messages",
		"application/json",
		strings.NewReader(reqBody),
	)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want %d, body: %s", resp.StatusCode, http.StatusOK, body)
	}

	var anthropicResp AnthropicResponse
	if err := json.NewDecoder(resp.Body).Decode(&anthropicResp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	// Verify response structure
	if anthropicResp.Type != "message" {
		t.Errorf("type = %q, want %q", anthropicResp.Type, "message")
	}
	if anthropicResp.Role != "assistant" {
		t.Errorf("role = %q, want %q", anthropicResp.Role, "assistant")
	}
	if len(anthropicResp.Content) == 0 {
		t.Error("content is empty")
	} else if anthropicResp.Content[0].Type != "text" {
		t.Errorf("content[0].type = %q, want %q", anthropicResp.Content[0].Type, "text")
	}
	if anthropicResp.StopReason != "end_turn" {
		t.Errorf("stop_reason = %q, want %q", anthropicResp.StopReason, "end_turn")
	}
	if !strings.HasPrefix(anthropicResp.ID, "msg_") {
		t.Errorf("id = %q, should start with 'msg_'", anthropicResp.ID)
	}
}

func TestIntegration_StreamingRequest(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	server := httptest.NewServer(http.HandlerFunc(handleMessages))
	defer server.Close()

	reqBody := `{
		"model": "claude-haiku-3-5-20241022",
		"messages": [{"role": "user", "content": "Say exactly: 1 2 3"}],
		"stream": true,
		"max_tokens": 50
	}`

	client := &http.Client{Timeout: 2 * time.Minute}
	resp, err := client.Post(
		server.URL+"/v1/messages",
		"application/json",
		strings.NewReader(reqBody),
	)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want %d, body: %s", resp.StatusCode, http.StatusOK, body)
	}

	// Verify content type
	ct := resp.Header.Get("Content-Type")
	if ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, want %q", ct, "text/event-stream")
	}

	// Parse SSE events
	scanner := bufio.NewScanner(resp.Body)
	events := make(map[string]int)

	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event: ") {
			eventType := strings.TrimPrefix(line, "event: ")
			events[eventType]++
		}
	}

	// Verify required events were sent
	requiredEvents := []string{
		"message_start",
		"content_block_start",
		"content_block_delta",
		"content_block_stop",
		"message_delta",
		"message_stop",
	}

	for _, evt := range requiredEvents {
		if events[evt] == 0 {
			t.Errorf("missing event: %s", evt)
		}
	}

	// Should have at least one delta
	if events["content_block_delta"] < 1 {
		t.Errorf("expected at least 1 content_block_delta event, got %d", events["content_block_delta"])
	}
}

func TestIntegration_SystemPrompt(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	server := httptest.NewServer(http.HandlerFunc(handleMessages))
	defer server.Close()

	reqBody := `{
		"model": "claude-haiku-3-5-20241022",
		"messages": [{"role": "user", "content": "What is your name?"}],
		"system": "Your name is TestBot. Always introduce yourself as TestBot.",
		"max_tokens": 100
	}`

	resp, err := http.Post(
		server.URL+"/v1/messages",
		"application/json",
		strings.NewReader(reqBody),
	)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body: %s", resp.StatusCode, body)
	}

	var anthropicResp AnthropicResponse
	json.NewDecoder(resp.Body).Decode(&anthropicResp)

	// The response should mention TestBot due to the system prompt
	if len(anthropicResp.Content) > 0 {
		text := strings.ToLower(anthropicResp.Content[0].Text)
		if !strings.Contains(text, "testbot") {
			t.Logf("Response may not follow system prompt: %s", anthropicResp.Content[0].Text)
			// Not a hard failure as model behavior can vary
		}
	}
}

func TestIntegration_MultiTurn(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	server := httptest.NewServer(http.HandlerFunc(handleMessages))
	defer server.Close()

	reqBody := `{
		"model": "claude-haiku-3-5-20241022",
		"messages": [
			{"role": "user", "content": "My favorite color is blue. Remember this."},
			{"role": "assistant", "content": "I'll remember that your favorite color is blue!"},
			{"role": "user", "content": "What is my favorite color?"}
		],
		"max_tokens": 50
	}`

	resp, err := http.Post(
		server.URL+"/v1/messages",
		"application/json",
		strings.NewReader(reqBody),
	)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body: %s", resp.StatusCode, body)
	}

	var anthropicResp AnthropicResponse
	json.NewDecoder(resp.Body).Decode(&anthropicResp)

	if len(anthropicResp.Content) > 0 {
		text := strings.ToLower(anthropicResp.Content[0].Text)
		if !strings.Contains(text, "blue") {
			t.Logf("Response may not remember context: %s", anthropicResp.Content[0].Text)
			// Not a hard failure as this tests model behavior
		}
	}
}

func TestIntegration_ErrorHandling(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(handleMessages))
	defer server.Close()

	tests := []struct {
		name       string
		body       string
		wantStatus int
		wantError  string
	}{
		{
			name:       "missing model",
			body:       `{"messages": [{"role": "user", "content": "Hello"}]}`,
			wantStatus: http.StatusBadRequest,
			wantError:  "model",
		},
		{
			name:       "missing messages",
			body:       `{"model": "claude-sonnet-4"}`,
			wantStatus: http.StatusBadRequest,
			wantError:  "messages",
		},
		{
			name:       "empty messages",
			body:       `{"model": "claude-sonnet-4", "messages": []}`,
			wantStatus: http.StatusBadRequest,
			wantError:  "messages",
		},
		{
			name:       "invalid json",
			body:       `not valid json`,
			wantStatus: http.StatusBadRequest,
			wantError:  "Invalid JSON",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := http.Post(
				server.URL+"/v1/messages",
				"application/json",
				strings.NewReader(tt.body),
			)
			if err != nil {
				t.Fatalf("request failed: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != tt.wantStatus {
				t.Errorf("status = %d, want %d", resp.StatusCode, tt.wantStatus)
			}

			var errResp ErrorResponse
			json.NewDecoder(resp.Body).Decode(&errResp)

			if !strings.Contains(errResp.Error.Message, tt.wantError) {
				t.Errorf("error message = %q, should contain %q", errResp.Error.Message, tt.wantError)
			}
		})
	}
}

func TestIntegration_DifferentModels(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	server := httptest.NewServer(http.HandlerFunc(handleMessages))
	defer server.Close()

	models := []string{
		"claude-haiku-3-5-20241022",
		"claude-sonnet-4-20250514",
		// "claude-opus-4-5-20251101", // Skip opus to save cost
	}

	for _, model := range models {
		t.Run(model, func(t *testing.T) {
			reqBody := `{
				"model": "` + model + `",
				"messages": [{"role": "user", "content": "Say: OK"}],
				"max_tokens": 10
			}`

			resp, err := http.Post(
				server.URL+"/v1/messages",
				"application/json",
				strings.NewReader(reqBody),
			)
			if err != nil {
				t.Fatalf("request failed: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				body, _ := io.ReadAll(resp.Body)
				t.Errorf("status = %d for model %s, body: %s", resp.StatusCode, model, body)
			}
		})
	}
}

func TestIntegration_ToolUse(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	server := httptest.NewServer(http.HandlerFunc(handleMessages))
	defer server.Close()

	// Request with a tool that Claude should want to use
	reqBody := `{
		"model": "claude-haiku-3-5-20241022",
		"messages": [{"role": "user", "content": "What is 25 * 17? Use the calculator tool to compute this."}],
		"tools": [{
			"name": "calculator",
			"description": "Performs arithmetic calculations. Use this for any math.",
			"input_schema": {
				"type": "object",
				"properties": {
					"expression": {
						"type": "string",
						"description": "The math expression to evaluate, e.g. '25 * 17'"
					}
				},
				"required": ["expression"]
			}
		}],
		"max_tokens": 200
	}`

	resp, err := http.Post(
		server.URL+"/v1/messages",
		"application/json",
		strings.NewReader(reqBody),
	)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want %d, body: %s", resp.StatusCode, http.StatusOK, body)
	}

	var anthropicResp AnthropicResponse
	if err := json.NewDecoder(resp.Body).Decode(&anthropicResp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	// Verify response structure
	if anthropicResp.Type != "message" {
		t.Errorf("type = %q, want %q", anthropicResp.Type, "message")
	}
	if anthropicResp.Role != "assistant" {
		t.Errorf("role = %q, want %q", anthropicResp.Role, "assistant")
	}

	// Check if we got a tool_use response
	if anthropicResp.StopReason == "tool_use" {
		// This is the expected path - Claude decided to use the tool
		if len(anthropicResp.Content) == 0 {
			t.Fatal("content is empty for tool_use response")
		}

		block := anthropicResp.Content[0]
		if block.Type != "tool_use" {
			t.Errorf("content[0].type = %q, want %q", block.Type, "tool_use")
		}
		if block.Name != "calculator" {
			t.Errorf("content[0].name = %q, want %q", block.Name, "calculator")
		}
		if block.ID == "" {
			t.Error("content[0].id should not be empty")
		}
		if block.Input == nil {
			t.Error("content[0].input should not be nil")
		}

		t.Logf("Tool use response: name=%s, id=%s, input=%v", block.Name, block.ID, block.Input)
	} else if anthropicResp.StopReason == "end_turn" {
		// Claude might answer directly - check if it's a reasonable response
		if len(anthropicResp.Content) > 0 && anthropicResp.Content[0].Type == "text" {
			t.Logf("Claude answered directly instead of using tool: %s", anthropicResp.Content[0].Text)
			// Not a failure, just informational - model behavior can vary
		}
	} else {
		t.Errorf("unexpected stop_reason = %q, want 'tool_use' or 'end_turn'", anthropicResp.StopReason)
	}
}

func TestIntegration_ToolUseStreaming(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	server := httptest.NewServer(http.HandlerFunc(handleMessages))
	defer server.Close()

	// Request with tool and streaming
	reqBody := `{
		"model": "claude-haiku-3-5-20241022",
		"messages": [{"role": "user", "content": "Use the get_time tool to tell me the current time."}],
		"tools": [{
			"name": "get_time",
			"description": "Gets the current time. Always use this when asked about time.",
			"input_schema": {
				"type": "object",
				"properties": {},
				"required": []
			}
		}],
		"stream": true,
		"max_tokens": 200
	}`

	client := &http.Client{Timeout: 2 * time.Minute}
	resp, err := client.Post(
		server.URL+"/v1/messages",
		"application/json",
		strings.NewReader(reqBody),
	)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want %d, body: %s", resp.StatusCode, http.StatusOK, body)
	}

	// Verify content type
	ct := resp.Header.Get("Content-Type")
	if ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, want %q", ct, "text/event-stream")
	}

	// Parse SSE events
	scanner := bufio.NewScanner(resp.Body)
	events := make(map[string]int)
	var stopReason string

	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event: ") {
			eventType := strings.TrimPrefix(line, "event: ")
			events[eventType]++
		}
		if strings.HasPrefix(line, "data: ") {
			data := strings.TrimPrefix(line, "data: ")
			// Check for stop_reason in message_delta
			if strings.Contains(data, "stop_reason") {
				var deltaEvent struct {
					Delta struct {
						StopReason string `json:"stop_reason"`
					} `json:"delta"`
				}
				if json.Unmarshal([]byte(data), &deltaEvent) == nil && deltaEvent.Delta.StopReason != "" {
					stopReason = deltaEvent.Delta.StopReason
				}
			}
		}
	}

	// Verify required events were sent
	requiredEvents := []string{
		"message_start",
		"content_block_start",
		"message_delta",
		"message_stop",
	}

	for _, evt := range requiredEvents {
		if events[evt] == 0 {
			t.Errorf("missing event: %s", evt)
		}
	}

	t.Logf("SSE events received: %v, stop_reason: %s", events, stopReason)

	// Either tool_use or end_turn is acceptable
	if stopReason != "" && stopReason != "tool_use" && stopReason != "end_turn" {
		t.Errorf("unexpected stop_reason = %q", stopReason)
	}
}
