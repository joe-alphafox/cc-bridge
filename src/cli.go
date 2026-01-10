package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

var (
	// CLIPath is the path to the claude CLI executable
	CLIPath = getEnvOrDefault("CLAUDE_CLI_PATH", "claude")

	// CLITimeout is the maximum time to wait for CLI execution (0 = no timeout)
	CLITimeout = getEnvDuration("CLAUDE_CLI_TIMEOUT", 0)
)

// getEnvOrDefault returns the environment variable value or a default
func getEnvOrDefault(key, defaultVal string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return defaultVal
}

// getEnvDuration returns the environment variable as duration or default
func getEnvDuration(key string, defaultVal time.Duration) time.Duration {
	if val := os.Getenv(key); val != "" {
		if d, err := time.ParseDuration(val); err == nil {
			return d
		}
	}
	return defaultVal
}

// getCLIContext returns a context with optional timeout (0 = no timeout)
func getCLIContext() (context.Context, context.CancelFunc) {
	if CLITimeout > 0 {
		return context.WithTimeout(context.Background(), CLITimeout)
	}
	return context.WithCancel(context.Background())
}

// executeCLI runs the claude CLI and returns the response
func executeCLI(req AnthropicRequest, prompt string, imageDirs []string) (*CLIResponse, error) {
	// Build command arguments
	args := buildCLIArgs(req, false, imageDirs)

	// Create context (with optional timeout)
	ctx, cancel := getCLIContext()
	defer cancel()

	// Create command
	cmd := exec.CommandContext(ctx, CLIPath, args...)
	cmd.Stdin = strings.NewReader(prompt)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	debugLog("Executing CLI: %s %v", CLIPath, args)
	debugLog("Prompt: %s", truncate(prompt, 200))

	// Execute
	if err := cmd.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("CLI timeout after %v", CLITimeout)
		}
		// Include stderr in error message
		errMsg := stderr.String()
		if errMsg == "" {
			errMsg = err.Error()
		}
		return nil, fmt.Errorf("CLI execution failed: %s", errMsg)
	}

	debugLog("CLI stdout: %s", truncate(stdout.String(), 500))

	// Parse JSON output
	var cliResp CLIResponse
	if err := json.Unmarshal(stdout.Bytes(), &cliResp); err != nil {
		return nil, fmt.Errorf("failed to parse CLI output: %w (output: %s)", err, truncate(stdout.String(), 200))
	}

	// Check for CLI-level errors
	if cliResp.IsError {
		return nil, fmt.Errorf("CLI returned error: %s", cliResp.Result)
	}

	return &cliResp, nil
}

// formatAnthropicResponse converts CLI response to Anthropic API format
func formatAnthropicResponse(cliResp *CLIResponse, req AnthropicRequest) *AnthropicResponse {
	return &AnthropicResponse{
		ID:         generateMessageID(),
		Type:       "message",
		Role:       "assistant",
		Content:    []ContentBlock{{Type: "text", Text: cliResp.Result}},
		Model:      req.Model,
		StopReason: "end_turn",
		Usage: Usage{
			InputTokens:  cliResp.Usage.InputTokens,
			OutputTokens: cliResp.Usage.OutputTokens,
		},
	}
}

// generateMessageID creates a unique message ID
func generateMessageID() string {
	return fmt.Sprintf("msg_%s", randomString(24))
}

// randomString generates a random alphanumeric string
func randomString(n int) string {
	const charset = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b := make([]byte, n)
	for i := range b {
		b[i] = charset[time.Now().UnixNano()%int64(len(charset))]
		time.Sleep(time.Nanosecond) // Add entropy
	}
	return string(b)
}

// truncate shortens a string for logging
func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
