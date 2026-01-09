package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandleHealth(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	w := httptest.NewRecorder()

	handleHealth(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("handleHealth() status = %d, want %d", resp.StatusCode, http.StatusOK)
	}

	body := w.Body.String()
	if body != "OK" {
		t.Errorf("handleHealth() body = %q, want %q", body, "OK")
	}
}

func TestHandleMessages_MethodNotAllowed(t *testing.T) {
	methods := []string{http.MethodGet, http.MethodPut, http.MethodDelete, http.MethodPatch}

	for _, method := range methods {
		t.Run(method, func(t *testing.T) {
			req := httptest.NewRequest(method, "/v1/messages", nil)
			w := httptest.NewRecorder()

			handleMessages(w, req)

			resp := w.Result()
			if resp.StatusCode != http.StatusMethodNotAllowed {
				t.Errorf("handleMessages(%s) status = %d, want %d", method, resp.StatusCode, http.StatusMethodNotAllowed)
			}

			var errResp ErrorResponse
			json.NewDecoder(resp.Body).Decode(&errResp)
			if errResp.Error.Type != "invalid_request_error" {
				t.Errorf("error type = %q, want %q", errResp.Error.Type, "invalid_request_error")
			}
		})
	}
}

func TestHandleMessages_InvalidJSON(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader("not json"))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handleMessages(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusBadRequest)
	}

	var errResp ErrorResponse
	json.NewDecoder(resp.Body).Decode(&errResp)
	if errResp.Error.Type != "invalid_request_error" {
		t.Errorf("error type = %q, want %q", errResp.Error.Type, "invalid_request_error")
	}
	if !strings.Contains(errResp.Error.Message, "Invalid JSON") {
		t.Errorf("error message = %q, should contain 'Invalid JSON'", errResp.Error.Message)
	}
}

func TestHandleMessages_MissingModel(t *testing.T) {
	body := `{"messages": [{"role": "user", "content": "Hello"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handleMessages(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusBadRequest)
	}

	var errResp ErrorResponse
	json.NewDecoder(resp.Body).Decode(&errResp)
	if !strings.Contains(errResp.Error.Message, "model") {
		t.Errorf("error message = %q, should mention 'model'", errResp.Error.Message)
	}
}

func TestHandleMessages_MissingMessages(t *testing.T) {
	body := `{"model": "claude-sonnet-4-20250514"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handleMessages(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusBadRequest)
	}

	var errResp ErrorResponse
	json.NewDecoder(resp.Body).Decode(&errResp)
	if !strings.Contains(errResp.Error.Message, "messages") {
		t.Errorf("error message = %q, should mention 'messages'", errResp.Error.Message)
	}
}

func TestHandleMessages_EmptyMessages(t *testing.T) {
	body := `{"model": "claude-sonnet-4-20250514", "messages": []}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handleMessages(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusBadRequest)
	}
}

func TestWriteErrorResponse(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		errorType  string
		message    string
	}{
		{"bad request", http.StatusBadRequest, "invalid_request_error", "Bad request"},
		{"internal error", http.StatusInternalServerError, "api_error", "Something went wrong"},
		{"rate limit", http.StatusTooManyRequests, "rate_limit_error", "Too many requests"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			writeErrorResponse(w, tt.statusCode, tt.errorType, tt.message)

			resp := w.Result()
			if resp.StatusCode != tt.statusCode {
				t.Errorf("status = %d, want %d", resp.StatusCode, tt.statusCode)
			}

			if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q, want %q", ct, "application/json")
			}

			var errResp ErrorResponse
			json.NewDecoder(resp.Body).Decode(&errResp)
			if errResp.Type != "error" {
				t.Errorf("type = %q, want %q", errResp.Type, "error")
			}
			if errResp.Error.Type != tt.errorType {
				t.Errorf("error.type = %q, want %q", errResp.Error.Type, tt.errorType)
			}
			if errResp.Error.Message != tt.message {
				t.Errorf("error.message = %q, want %q", errResp.Error.Message, tt.message)
			}
		})
	}
}

func TestLoggingMiddleware(t *testing.T) {
	// Create a simple handler that returns 200
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("OK"))
	})

	// Wrap with logging middleware
	logged := loggingMiddleware(handler)

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	w := httptest.NewRecorder()

	logged.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
}

func TestResponseWriter_Flush(t *testing.T) {
	w := httptest.NewRecorder()
	wrapped := &responseWriter{ResponseWriter: w, statusCode: http.StatusOK}

	// Should not panic
	wrapped.Flush()

	// Verify it still works as a ResponseWriter
	wrapped.WriteHeader(http.StatusCreated)
	if wrapped.statusCode != http.StatusCreated {
		t.Errorf("statusCode = %d, want %d", wrapped.statusCode, http.StatusCreated)
	}
}

func TestFormatAnthropicResponse(t *testing.T) {
	cliResp := &CLIResponse{
		Type:      "result",
		Subtype:   "success",
		Result:    "Hello, world!",
		SessionID: "test-session",
		Usage: CLIUsage{
			InputTokens:  10,
			OutputTokens: 5,
		},
	}

	req := AnthropicRequest{
		Model: "claude-sonnet-4-20250514",
	}

	resp := formatAnthropicResponse(cliResp, req)

	if resp.Type != "message" {
		t.Errorf("type = %q, want %q", resp.Type, "message")
	}
	if resp.Role != "assistant" {
		t.Errorf("role = %q, want %q", resp.Role, "assistant")
	}
	if resp.Model != req.Model {
		t.Errorf("model = %q, want %q", resp.Model, req.Model)
	}
	if resp.StopReason != "end_turn" {
		t.Errorf("stop_reason = %q, want %q", resp.StopReason, "end_turn")
	}
	if len(resp.Content) != 1 {
		t.Fatalf("content length = %d, want 1", len(resp.Content))
	}
	if resp.Content[0].Type != "text" {
		t.Errorf("content[0].type = %q, want %q", resp.Content[0].Type, "text")
	}
	if resp.Content[0].Text != "Hello, world!" {
		t.Errorf("content[0].text = %q, want %q", resp.Content[0].Text, "Hello, world!")
	}
	if resp.Usage.InputTokens != 10 {
		t.Errorf("usage.input_tokens = %d, want %d", resp.Usage.InputTokens, 10)
	}
	if resp.Usage.OutputTokens != 5 {
		t.Errorf("usage.output_tokens = %d, want %d", resp.Usage.OutputTokens, 5)
	}
	if !strings.HasPrefix(resp.ID, "msg_") {
		t.Errorf("id = %q, should start with 'msg_'", resp.ID)
	}
}

func TestGenerateMessageID(t *testing.T) {
	id1 := generateMessageID()
	id2 := generateMessageID()

	if !strings.HasPrefix(id1, "msg_") {
		t.Errorf("id = %q, should start with 'msg_'", id1)
	}

	if len(id1) < 10 {
		t.Errorf("id length = %d, should be at least 10", len(id1))
	}

	// IDs should be unique (with high probability)
	if id1 == id2 {
		t.Errorf("generated IDs should be unique: %q == %q", id1, id2)
	}
}

// Test request parsing with various content formats
func TestRequestParsing(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{
			name:    "simple request",
			body:    `{"model": "claude-sonnet-4", "messages": [{"role": "user", "content": "Hello"}]}`,
			wantErr: false,
		},
		{
			name:    "with system prompt",
			body:    `{"model": "claude-sonnet-4", "messages": [{"role": "user", "content": "Hello"}], "system": "Be helpful"}`,
			wantErr: false,
		},
		{
			name:    "with temperature",
			body:    `{"model": "claude-sonnet-4", "messages": [{"role": "user", "content": "Hello"}], "temperature": 0.7}`,
			wantErr: false,
		},
		{
			name:    "with max_tokens",
			body:    `{"model": "claude-sonnet-4", "messages": [{"role": "user", "content": "Hello"}], "max_tokens": 1024}`,
			wantErr: false,
		},
		{
			name:    "content as array",
			body:    `{"model": "claude-sonnet-4", "messages": [{"role": "user", "content": [{"type": "text", "text": "Hello"}]}]}`,
			wantErr: false,
		},
		{
			name:    "with stream true",
			body:    `{"model": "claude-sonnet-4", "messages": [{"role": "user", "content": "Hello"}], "stream": true}`,
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var req AnthropicRequest
			err := json.NewDecoder(bytes.NewReader([]byte(tt.body))).Decode(&req)

			if (err != nil) != tt.wantErr {
				t.Errorf("parse error = %v, wantErr = %v", err, tt.wantErr)
			}
		})
	}
}
