package main

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
)

var debugMode = os.Getenv("CC_BRIDGE_DEBUG") == "true"

// debugLog prints debug messages if debug mode is enabled
func debugLog(format string, args ...interface{}) {
	if debugMode {
		log.Printf("[DEBUG] "+format, args...)
	}
}

// handleMessages handles POST /v1/messages
func handleMessages(w http.ResponseWriter, r *http.Request) {
	// Only accept POST
	if r.Method != http.MethodPost {
		writeErrorResponse(w, http.StatusMethodNotAllowed, "invalid_request_error", "Method not allowed")
		return
	}

	// Parse request body
	var req AnthropicRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorResponse(w, http.StatusBadRequest, "invalid_request_error", "Invalid JSON: "+err.Error())
		return
	}

	debugLog("Received request: model=%s, messages=%d, stream=%v", req.Model, len(req.Messages), req.Stream)

	// Validate required fields
	if req.Model == "" {
		writeErrorResponse(w, http.StatusBadRequest, "invalid_request_error", "model: field required")
		return
	}
	if len(req.Messages) == 0 {
		writeErrorResponse(w, http.StatusBadRequest, "invalid_request_error", "messages: field required")
		return
	}

	// Create vision context for image handling
	visionCtx := NewVisionContext()
	defer visionCtx.Cleanup()

	// Process messages for images (extracts base64 to temp files)
	processedMessages, err := visionCtx.ProcessMessages(req.Messages)
	if err != nil {
		debugLog("Vision processing error: %v", err)
		writeErrorResponse(w, http.StatusInternalServerError, "api_error", "Failed to process images: "+err.Error())
		return
	}

	// Get image directories for CLI permissions
	imageDirs := visionCtx.GetImageDirs()
	if visionCtx.HasImages() {
		debugLog("Processed %d images, temp dir: %s", len(visionCtx.Images), visionCtx.TempDir)
	}

	// Check if request has tools (tool use emulation)
	hasTools := HasToolsInRequest(req)

	// Build prompt - use tool-aware conversion if tools present
	var prompt string
	modifiedReq := req

	if hasTools {
		debugLog("Tool use detected: %d tools", len(req.Tools))
		// Inject tool instructions into system prompt
		modifiedReq.System = GenerateToolSystemPrompt(req.Tools, req.System)
		// Convert messages handling tool_use and tool_result blocks
		prompt = ConvertMessagesWithTools(processedMessages)
	} else {
		prompt = buildPrompt(processedMessages)
	}

	// Route to streaming or non-streaming handler
	if req.Stream {
		handleStreamingRequest(w, modifiedReq, prompt, imageDirs, hasTools)
		return
	}

	// Execute CLI
	cliResp, err := executeCLI(modifiedReq, prompt, imageDirs)
	if err != nil {
		debugLog("CLI error: %v", err)
		writeErrorResponse(w, http.StatusInternalServerError, "api_error", err.Error())
		return
	}

	// Check for tool calls in response
	if hasTools {
		toolCalls, _, isToolCall := ParseToolCalls(cliResp.Result)
		if isToolCall {
			debugLog("Detected %d tool call(s) in response", len(toolCalls))
			resp := FormatToolUseResponse(toolCalls, req, Usage{
				InputTokens:  cliResp.Usage.InputTokens,
				OutputTokens: cliResp.Usage.OutputTokens,
			})
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(resp); err != nil {
				log.Printf("Error encoding tool use response: %v", err)
			}
			return
		}
	}

	// Format normal response
	resp := formatAnthropicResponse(cliResp, req)

	// Return JSON response
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		log.Printf("Error encoding response: %v", err)
	}
}

// handleHealth handles GET /health
func handleHealth(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("OK"))
}

// writeErrorResponse writes an Anthropic-formatted error response
func writeErrorResponse(w http.ResponseWriter, statusCode int, errorType, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)

	resp := ErrorResponse{
		Type: "error",
		Error: ErrorDetail{
			Type:    errorType,
			Message: message,
		},
	}

	if err := json.NewEncoder(w).Encode(resp); err != nil {
		log.Printf("Error encoding error response: %v", err)
	}
}
