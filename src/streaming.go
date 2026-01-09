package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
)

// CLIAssistantEvent represents an assistant message from CLI stream
type CLIAssistantEvent struct {
	Type    string `json:"type"`
	Message struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text,omitempty"`
		} `json:"content"`
	} `json:"message"`
}

// CLIResultEvent represents the final result from CLI stream
type CLIResultEvent struct {
	Type   string `json:"type"`
	Result string `json:"result"`
	Usage  struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}

// handleStreamingRequest handles streaming SSE responses
func handleStreamingRequest(w http.ResponseWriter, req AnthropicRequest, prompt string, imageDirs []string, hasTools bool) {
	// Set SSE headers
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // Disable nginx buffering

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErrorResponse(w, http.StatusInternalServerError, "api_error", "Streaming not supported")
		return
	}

	// Build command arguments for streaming
	args := buildCLIArgs(req, true, imageDirs)

	// Create context with timeout
	ctx, cancel := context.WithTimeout(context.Background(), CLITimeout)
	defer cancel()

	// Create command
	cmd := exec.CommandContext(ctx, CLIPath, args...)
	cmd.Stdin = strings.NewReader(prompt)

	debugLog("Streaming CLI: %s %v", CLIPath, args)

	// Get stdout pipe
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		writeSSEError(w, flusher, "Failed to create stdout pipe: "+err.Error())
		return
	}

	// Start the command
	if err := cmd.Start(); err != nil {
		writeSSEError(w, flusher, "Failed to start CLI: "+err.Error())
		return
	}

	// Generate message ID
	messageID := generateMessageID()

	// Track state
	var fullResult string
	var inputTokens, outputTokens int

	// Use a larger buffer for scanner to handle long lines
	scanner := bufio.NewScanner(stdout)
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 1024*1024) // 1MB max line size

	// For tool use, we need to buffer the response to check for tool calls
	// For non-tool requests, we stream immediately
	if hasTools {
		// Buffer mode: collect full response, then decide
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				continue
			}

			var baseEvent struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal([]byte(line), &baseEvent); err != nil {
				continue
			}

			if baseEvent.Type == "result" {
				var resultEvent CLIResultEvent
				if json.Unmarshal([]byte(line), &resultEvent) == nil {
					fullResult = resultEvent.Result
					inputTokens = resultEvent.Usage.InputTokens
					outputTokens = resultEvent.Usage.OutputTokens
				}
			}
		}

		cmd.Wait()

		// Check if response is a tool call
		toolCalls, _, isToolCall := ParseToolCalls(fullResult)
		if isToolCall {
			// Emit tool_use SSE events
			emitToolUseSSE(w, flusher, messageID, toolCalls, req.Model, outputTokens)
			return
		}

		// Not a tool call - emit as normal text
		emitTextSSE(w, flusher, messageID, fullResult, req.Model, outputTokens)
		return
	}

	// Normal streaming mode (no tools)
	// Send message_start event
	messageStart := MessageStartEvent{
		Type: "message_start",
		Message: MessageStartMessage{
			ID:           messageID,
			Type:         "message",
			Role:         "assistant",
			Content:      []ContentBlock{},
			Model:        req.Model,
			StopReason:   nil,
			StopSequence: nil,
			Usage:        Usage{InputTokens: 0, OutputTokens: 0},
		},
	}
	writeSSEEvent(w, flusher, "message_start", messageStart)

	contentBlockIndex := 0
	sentBlockStart := false
	sentText := ""

	// Read and process stream
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}

		debugLog("CLI stream line: %s", truncate(line, 200))

		// First, determine the event type
		var baseEvent struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(line), &baseEvent); err != nil {
			debugLog("Failed to parse base event: %v", err)
			continue
		}

		switch baseEvent.Type {
		case "assistant":
			// Parse assistant message
			var assistantEvent CLIAssistantEvent
			if err := json.Unmarshal([]byte(line), &assistantEvent); err != nil {
				debugLog("Failed to parse assistant event: %v", err)
				continue
			}

			// Extract text content (skip thinking blocks)
			for _, content := range assistantEvent.Message.Content {
				if content.Type == "text" && content.Text != "" {
					// Only send new text (CLI may send cumulative content)
					newText := content.Text
					if len(newText) > len(sentText) && strings.HasPrefix(newText, sentText) {
						// This is cumulative - extract only new part
						newText = newText[len(sentText):]
					} else if newText == sentText {
						// Same text, skip
						continue
					}

					// Send content_block_start if not sent yet
					if !sentBlockStart {
						blockStart := ContentBlockStartEvent{
							Type:  "content_block_start",
							Index: contentBlockIndex,
							ContentBlock: ContentBlock{
								Type: "text",
								Text: "",
							},
						}
						writeSSEEvent(w, flusher, "content_block_start", blockStart)
						sentBlockStart = true
					}

					// Send content_block_delta with the text
					// For better streaming simulation, send in chunks
					for _, chunk := range chunkText(newText, 50) {
						delta := ContentBlockDeltaEvent{
							Type:  "content_block_delta",
							Index: contentBlockIndex,
							Delta: TextDelta{
								Type: "text_delta",
								Text: chunk,
							},
						}
						writeSSEEvent(w, flusher, "content_block_delta", delta)
					}

					sentText = content.Text
				}
			}

		case "result":
			// Parse result for usage stats
			var resultEvent CLIResultEvent
			if err := json.Unmarshal([]byte(line), &resultEvent); err != nil {
				debugLog("Failed to parse result event: %v", err)
				continue
			}
			inputTokens = resultEvent.Usage.InputTokens
			outputTokens = resultEvent.Usage.OutputTokens

			// If we haven't sent any text yet, use the result
			if !sentBlockStart && resultEvent.Result != "" {
				blockStart := ContentBlockStartEvent{
					Type:  "content_block_start",
					Index: contentBlockIndex,
					ContentBlock: ContentBlock{
						Type: "text",
						Text: "",
					},
				}
				writeSSEEvent(w, flusher, "content_block_start", blockStart)
				sentBlockStart = true

				for _, chunk := range chunkText(resultEvent.Result, 50) {
					delta := ContentBlockDeltaEvent{
						Type:  "content_block_delta",
						Index: contentBlockIndex,
						Delta: TextDelta{
							Type: "text_delta",
							Text: chunk,
						},
					}
					writeSSEEvent(w, flusher, "content_block_delta", delta)
				}
			}
		}
	}

	// Wait for command to finish
	cmd.Wait()

	// Send final events
	if sentBlockStart {
		// content_block_stop
		blockStop := ContentBlockStopEvent{
			Type:  "content_block_stop",
			Index: contentBlockIndex,
		}
		writeSSEEvent(w, flusher, "content_block_stop", blockStop)
	}

	// message_delta with final usage
	messageDelta := MessageDeltaEvent{
		Type: "message_delta",
		Delta: MessageDeltaData{
			StopReason:   "end_turn",
			StopSequence: nil,
		},
		Usage: MessageDeltaUsage{
			OutputTokens: outputTokens,
		},
	}
	writeSSEEvent(w, flusher, "message_delta", messageDelta)

	// message_stop
	messageStop := MessageStopEvent{
		Type: "message_stop",
	}
	writeSSEEvent(w, flusher, "message_stop", messageStop)

	_ = inputTokens // We have this but don't use it in the final event per Anthropic spec
}

// emitToolUseSSE emits SSE events for a tool use response
func emitToolUseSSE(w http.ResponseWriter, flusher http.Flusher, messageID string, calls []ParsedToolCall, model string, outputTokens int) {
	// message_start
	messageStart := MessageStartEvent{
		Type: "message_start",
		Message: MessageStartMessage{
			ID:           messageID,
			Type:         "message",
			Role:         "assistant",
			Content:      []ContentBlock{},
			Model:        model,
			StopReason:   nil,
			StopSequence: nil,
			Usage:        Usage{InputTokens: 0, OutputTokens: 0},
		},
	}
	writeSSEEvent(w, flusher, "message_start", messageStart)

	// Emit each tool call as a content block
	for i, call := range calls {
		// content_block_start for tool_use
		blockStart := map[string]interface{}{
			"type":  "content_block_start",
			"index": i,
			"content_block": map[string]interface{}{
				"type":  "tool_use",
				"id":    call.ID,
				"name":  call.Name,
				"input": map[string]interface{}{},
			},
		}
		writeSSEEvent(w, flusher, "content_block_start", blockStart)

		// content_block_delta with input
		inputJSON, _ := json.Marshal(call.Input)
		blockDelta := map[string]interface{}{
			"type":  "content_block_delta",
			"index": i,
			"delta": map[string]interface{}{
				"type":          "input_json_delta",
				"partial_json": string(inputJSON),
			},
		}
		writeSSEEvent(w, flusher, "content_block_delta", blockDelta)

		// content_block_stop
		blockStop := ContentBlockStopEvent{
			Type:  "content_block_stop",
			Index: i,
		}
		writeSSEEvent(w, flusher, "content_block_stop", blockStop)
	}

	// message_delta with stop_reason
	messageDelta := MessageDeltaEvent{
		Type: "message_delta",
		Delta: MessageDeltaData{
			StopReason:   "tool_use",
			StopSequence: nil,
		},
		Usage: MessageDeltaUsage{
			OutputTokens: outputTokens,
		},
	}
	writeSSEEvent(w, flusher, "message_delta", messageDelta)

	// message_stop
	messageStop := MessageStopEvent{
		Type: "message_stop",
	}
	writeSSEEvent(w, flusher, "message_stop", messageStop)
}

// emitTextSSE emits SSE events for a text response (used when tool mode but no tool call)
func emitTextSSE(w http.ResponseWriter, flusher http.Flusher, messageID string, text string, model string, outputTokens int) {
	// message_start
	messageStart := MessageStartEvent{
		Type: "message_start",
		Message: MessageStartMessage{
			ID:           messageID,
			Type:         "message",
			Role:         "assistant",
			Content:      []ContentBlock{},
			Model:        model,
			StopReason:   nil,
			StopSequence: nil,
			Usage:        Usage{InputTokens: 0, OutputTokens: 0},
		},
	}
	writeSSEEvent(w, flusher, "message_start", messageStart)

	// content_block_start
	blockStart := ContentBlockStartEvent{
		Type:  "content_block_start",
		Index: 0,
		ContentBlock: ContentBlock{
			Type: "text",
			Text: "",
		},
	}
	writeSSEEvent(w, flusher, "content_block_start", blockStart)

	// Stream text in chunks
	for _, chunk := range chunkText(text, 50) {
		delta := ContentBlockDeltaEvent{
			Type:  "content_block_delta",
			Index: 0,
			Delta: TextDelta{
				Type: "text_delta",
				Text: chunk,
			},
		}
		writeSSEEvent(w, flusher, "content_block_delta", delta)
	}

	// content_block_stop
	blockStop := ContentBlockStopEvent{
		Type:  "content_block_stop",
		Index: 0,
	}
	writeSSEEvent(w, flusher, "content_block_stop", blockStop)

	// message_delta
	messageDelta := MessageDeltaEvent{
		Type: "message_delta",
		Delta: MessageDeltaData{
			StopReason:   "end_turn",
			StopSequence: nil,
		},
		Usage: MessageDeltaUsage{
			OutputTokens: outputTokens,
		},
	}
	writeSSEEvent(w, flusher, "message_delta", messageDelta)

	// message_stop
	messageStop := MessageStopEvent{
		Type: "message_stop",
	}
	writeSSEEvent(w, flusher, "message_stop", messageStop)
}

// chunkText splits text into chunks for streaming simulation
func chunkText(text string, maxChunkSize int) []string {
	if len(text) <= maxChunkSize {
		return []string{text}
	}

	var chunks []string
	for len(text) > 0 {
		chunkSize := maxChunkSize
		if chunkSize > len(text) {
			chunkSize = len(text)
		}
		chunks = append(chunks, text[:chunkSize])
		text = text[chunkSize:]
	}
	return chunks
}

// writeSSEEvent writes a single SSE event
func writeSSEEvent(w http.ResponseWriter, flusher http.Flusher, eventType string, data interface{}) {
	jsonData, err := json.Marshal(data)
	if err != nil {
		debugLog("Failed to marshal SSE event: %v", err)
		return
	}

	fmt.Fprintf(w, "event: %s\n", eventType)
	fmt.Fprintf(w, "data: %s\n\n", jsonData)
	flusher.Flush()
}

// writeSSEError writes an error as SSE event
func writeSSEError(w http.ResponseWriter, flusher http.Flusher, message string) {
	errorEvent := ErrorResponse{
		Type: "error",
		Error: ErrorDetail{
			Type:    "api_error",
			Message: message,
		},
	}
	writeSSEEvent(w, flusher, "error", errorEvent)
}
