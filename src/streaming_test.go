package main

import (
	"encoding/json"
	"testing"
)

func TestChunkText(t *testing.T) {
	tests := []struct {
		name      string
		text      string
		chunkSize int
		expected  []string
	}{
		{
			name:      "short text",
			text:      "Hello",
			chunkSize: 10,
			expected:  []string{"Hello"},
		},
		{
			name:      "exact chunk size",
			text:      "Hello",
			chunkSize: 5,
			expected:  []string{"Hello"},
		},
		{
			name:      "multiple chunks",
			text:      "Hello World",
			chunkSize: 5,
			expected:  []string{"Hello", " Worl", "d"},
		},
		{
			name:      "empty string",
			text:      "",
			chunkSize: 10,
			expected:  []string{""},
		},
		{
			name:      "single char chunks",
			text:      "ABC",
			chunkSize: 1,
			expected:  []string{"A", "B", "C"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := chunkText(tt.text, tt.chunkSize)

			if len(result) != len(tt.expected) {
				t.Errorf("chunkText() returned %d chunks, want %d", len(result), len(tt.expected))
				t.Errorf("got: %v", result)
				t.Errorf("want: %v", tt.expected)
				return
			}

			for i, chunk := range result {
				if chunk != tt.expected[i] {
					t.Errorf("chunkText()[%d] = %q, want %q", i, chunk, tt.expected[i])
				}
			}
		})
	}
}

func TestChunkText_Reassembly(t *testing.T) {
	// Test that chunked text can be reassembled correctly
	texts := []string{
		"Hello, World!",
		"The quick brown fox jumps over the lazy dog.",
		"1234567890",
		"",
		"A",
		"Testing with newlines\nand\ttabs",
	}

	chunkSizes := []int{1, 3, 5, 10, 50, 100}

	for _, text := range texts {
		for _, size := range chunkSizes {
			chunks := chunkText(text, size)

			// Reassemble
			reassembled := ""
			for _, chunk := range chunks {
				reassembled += chunk
			}

			if reassembled != text {
				t.Errorf("chunkText(%q, %d) reassembled to %q", text, size, reassembled)
			}
		}
	}
}

func TestCLIAssistantEventParsing(t *testing.T) {
	// Test parsing of CLI assistant events
	jsonData := `{"type":"assistant","message":{"content":[{"type":"text","text":"Hello, world!"}]}}`

	var event CLIAssistantEvent
	err := json.Unmarshal([]byte(jsonData), &event)

	if err != nil {
		t.Fatalf("failed to parse: %v", err)
	}

	if event.Type != "assistant" {
		t.Errorf("type = %q, want %q", event.Type, "assistant")
	}

	if len(event.Message.Content) != 1 {
		t.Fatalf("content length = %d, want 1", len(event.Message.Content))
	}

	if event.Message.Content[0].Type != "text" {
		t.Errorf("content[0].type = %q, want %q", event.Message.Content[0].Type, "text")
	}

	if event.Message.Content[0].Text != "Hello, world!" {
		t.Errorf("content[0].text = %q, want %q", event.Message.Content[0].Text, "Hello, world!")
	}
}

func TestCLIAssistantEventWithThinking(t *testing.T) {
	// Test that thinking blocks are handled (they should be skipped)
	jsonData := `{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"Let me think..."},{"type":"text","text":"The answer is 42"}]}}`

	var event CLIAssistantEvent
	err := json.Unmarshal([]byte(jsonData), &event)

	if err != nil {
		t.Fatalf("failed to parse: %v", err)
	}

	if len(event.Message.Content) != 2 {
		t.Fatalf("content length = %d, want 2", len(event.Message.Content))
	}

	// First content is thinking (should be skipped in actual use)
	if event.Message.Content[0].Type != "thinking" {
		t.Errorf("content[0].type = %q, want %q", event.Message.Content[0].Type, "thinking")
	}

	// Second content is text (should be used)
	if event.Message.Content[1].Type != "text" {
		t.Errorf("content[1].type = %q, want %q", event.Message.Content[1].Type, "text")
	}
	if event.Message.Content[1].Text != "The answer is 42" {
		t.Errorf("content[1].text = %q, want %q", event.Message.Content[1].Text, "The answer is 42")
	}
}

func TestCLIResultEventParsing(t *testing.T) {
	jsonData := `{"type":"result","result":"Hello","usage":{"input_tokens":10,"output_tokens":5}}`

	var event CLIResultEvent
	err := json.Unmarshal([]byte(jsonData), &event)

	if err != nil {
		t.Fatalf("failed to parse: %v", err)
	}

	if event.Type != "result" {
		t.Errorf("type = %q, want %q", event.Type, "result")
	}
	if event.Result != "Hello" {
		t.Errorf("result = %q, want %q", event.Result, "Hello")
	}
	if event.Usage.InputTokens != 10 {
		t.Errorf("usage.input_tokens = %d, want %d", event.Usage.InputTokens, 10)
	}
	if event.Usage.OutputTokens != 5 {
		t.Errorf("usage.output_tokens = %d, want %d", event.Usage.OutputTokens, 5)
	}
}

func TestSSEEventTypes(t *testing.T) {
	// Test that all SSE event types serialize correctly

	t.Run("MessageStartEvent", func(t *testing.T) {
		event := MessageStartEvent{
			Type: "message_start",
			Message: MessageStartMessage{
				ID:      "msg_123",
				Type:    "message",
				Role:    "assistant",
				Content: []ContentBlock{},
				Model:   "claude-sonnet-4",
			},
		}

		data, err := json.Marshal(event)
		if err != nil {
			t.Fatalf("marshal error: %v", err)
		}

		var parsed map[string]interface{}
		json.Unmarshal(data, &parsed)

		if parsed["type"] != "message_start" {
			t.Errorf("type = %v, want %q", parsed["type"], "message_start")
		}
	})

	t.Run("ContentBlockStartEvent", func(t *testing.T) {
		event := ContentBlockStartEvent{
			Type:  "content_block_start",
			Index: 0,
			ContentBlock: ContentBlock{
				Type: "text",
				Text: "",
			},
		}

		data, err := json.Marshal(event)
		if err != nil {
			t.Fatalf("marshal error: %v", err)
		}

		var parsed map[string]interface{}
		json.Unmarshal(data, &parsed)

		if parsed["type"] != "content_block_start" {
			t.Errorf("type = %v, want %q", parsed["type"], "content_block_start")
		}
		if parsed["index"] != float64(0) {
			t.Errorf("index = %v, want %v", parsed["index"], 0)
		}
	})

	t.Run("ContentBlockDeltaEvent", func(t *testing.T) {
		event := ContentBlockDeltaEvent{
			Type:  "content_block_delta",
			Index: 0,
			Delta: TextDelta{
				Type: "text_delta",
				Text: "Hello",
			},
		}

		data, err := json.Marshal(event)
		if err != nil {
			t.Fatalf("marshal error: %v", err)
		}

		var parsed map[string]interface{}
		json.Unmarshal(data, &parsed)

		if parsed["type"] != "content_block_delta" {
			t.Errorf("type = %v, want %q", parsed["type"], "content_block_delta")
		}

		delta := parsed["delta"].(map[string]interface{})
		if delta["type"] != "text_delta" {
			t.Errorf("delta.type = %v, want %q", delta["type"], "text_delta")
		}
		if delta["text"] != "Hello" {
			t.Errorf("delta.text = %v, want %q", delta["text"], "Hello")
		}
	})

	t.Run("MessageDeltaEvent", func(t *testing.T) {
		event := MessageDeltaEvent{
			Type: "message_delta",
			Delta: MessageDeltaData{
				StopReason: "end_turn",
			},
			Usage: MessageDeltaUsage{
				OutputTokens: 10,
			},
		}

		data, err := json.Marshal(event)
		if err != nil {
			t.Fatalf("marshal error: %v", err)
		}

		var parsed map[string]interface{}
		json.Unmarshal(data, &parsed)

		if parsed["type"] != "message_delta" {
			t.Errorf("type = %v, want %q", parsed["type"], "message_delta")
		}
	})

	t.Run("MessageStopEvent", func(t *testing.T) {
		event := MessageStopEvent{
			Type: "message_stop",
		}

		data, err := json.Marshal(event)
		if err != nil {
			t.Fatalf("marshal error: %v", err)
		}

		var parsed map[string]interface{}
		json.Unmarshal(data, &parsed)

		if parsed["type"] != "message_stop" {
			t.Errorf("type = %v, want %q", parsed["type"], "message_stop")
		}
	})
}
