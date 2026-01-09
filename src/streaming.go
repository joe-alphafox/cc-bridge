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
func handleStreamingRequest(w http.ResponseWriter, req AnthropicRequest, prompt string, imageDirs []string) {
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

	// Track state
	contentBlockIndex := 0
	sentBlockStart := false
	sentText := ""
	var inputTokens, outputTokens int

	// Use a larger buffer for scanner to handle long lines
	scanner := bufio.NewScanner(stdout)
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 1024*1024) // 1MB max line size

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
