package main

// AnthropicRequest represents an incoming Anthropic API request
type AnthropicRequest struct {
	Model         string                 `json:"model"`
	Messages      []Message              `json:"messages"`
	System        string                 `json:"system,omitempty"`
	MaxTokens     int                    `json:"max_tokens,omitempty"`
	Temperature   *float64               `json:"temperature,omitempty"`
	TopP          *float64               `json:"top_p,omitempty"`
	TopK          *int                   `json:"top_k,omitempty"`
	Tools         []Tool                 `json:"tools,omitempty"`
	ToolChoice    *ToolChoice            `json:"tool_choice,omitempty"`
	Stream        bool                   `json:"stream,omitempty"`
	StopSequences []string               `json:"stop_sequences,omitempty"`
	OutputFormat  *OutputFormat          `json:"output_format,omitempty"`
	Metadata      map[string]interface{} `json:"metadata,omitempty"` // Accepted but ignored
	Thinking      *ThinkingConfig        `json:"thinking,omitempty"` // Extended thinking config
}

// OutputFormat specifies structured output format
type OutputFormat struct {
	Type   string                 `json:"type"`             // "json_schema"
	Schema map[string]interface{} `json:"schema,omitempty"` // JSON Schema
}

// ThinkingConfig controls extended thinking
type ThinkingConfig struct {
	Type         string `json:"type"`                    // "enabled" or "disabled"
	BudgetTokens int    `json:"budget_tokens,omitempty"` // Token budget for thinking
}

// ToolChoice controls how Claude uses tools
type ToolChoice struct {
	Type string `json:"type"`           // "auto", "any", or "tool"
	Name string `json:"name,omitempty"` // Required when type is "tool"
}

// Message represents a conversation message
type Message struct {
	Role    string      `json:"role"`
	Content interface{} `json:"content"` // Can be string or []ContentBlock
}

// ContentBlock represents a content block in a message
type ContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ID       string `json:"id,omitempty"`
	Name     string `json:"name,omitempty"`
	Input    any    `json:"input,omitempty"`
	Thinking string `json:"thinking,omitempty"` // For thinking blocks
}

// Tool represents a tool definition
type Tool struct {
	Type        string                 `json:"type,omitempty"`        // For Anthropic built-in tools (e.g., "bash_20250124")
	Name        string                 `json:"name"`
	Description string                 `json:"description,omitempty"`
	InputSchema map[string]interface{} `json:"input_schema,omitempty"`
}

// AnthropicResponse represents the API response
type AnthropicResponse struct {
	ID           string         `json:"id"`
	Type         string         `json:"type"`
	Role         string         `json:"role"`
	Content      []ContentBlock `json:"content"`
	Model        string         `json:"model"`
	StopReason   string         `json:"stop_reason"`
	StopSequence *string        `json:"stop_sequence"`
	Usage        Usage          `json:"usage"`
}

// Usage represents token usage statistics
type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// ErrorResponse represents an API error
type ErrorResponse struct {
	Type  string     `json:"type"`
	Error ErrorDetail `json:"error"`
}

// ErrorDetail contains error details
type ErrorDetail struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// CLIResponse represents the JSON output from claude -p
type CLIResponse struct {
	Type       string     `json:"type"`
	Subtype    string     `json:"subtype"`
	IsError    bool       `json:"is_error"`
	DurationMs int        `json:"duration_ms"`
	NumTurns   int        `json:"num_turns"`
	Result     string     `json:"result"`
	SessionID  string     `json:"session_id"`
	TotalCost  float64    `json:"total_cost_usd"`
	Usage      CLIUsage   `json:"usage"`
	ModelUsage map[string]ModelUsageDetail `json:"modelUsage"`
}

// CLIUsage represents CLI usage statistics
type CLIUsage struct {
	InputTokens          int `json:"input_tokens"`
	OutputTokens         int `json:"output_tokens"`
	CacheReadInputTokens int `json:"cache_read_input_tokens"`
}

// ModelUsageDetail represents per-model usage
type ModelUsageDetail struct {
	InputTokens  int     `json:"inputTokens"`
	OutputTokens int     `json:"outputTokens"`
	CostUSD      float64 `json:"costUSD"`
}

// SSE Event Types for streaming

// MessageStartEvent is sent at the start of a message
type MessageStartEvent struct {
	Type    string              `json:"type"`
	Message MessageStartMessage `json:"message"`
}

// MessageStartMessage contains the initial message data
type MessageStartMessage struct {
	ID           string         `json:"id"`
	Type         string         `json:"type"`
	Role         string         `json:"role"`
	Content      []ContentBlock `json:"content"`
	Model        string         `json:"model"`
	StopReason   *string        `json:"stop_reason"`
	StopSequence *string        `json:"stop_sequence"`
	Usage        Usage          `json:"usage"`
}

// ContentBlockStartEvent signals the start of a content block
type ContentBlockStartEvent struct {
	Type         string       `json:"type"`
	Index        int          `json:"index"`
	ContentBlock ContentBlock `json:"content_block"`
}

// ContentBlockDeltaEvent contains incremental content
type ContentBlockDeltaEvent struct {
	Type  string     `json:"type"`
	Index int        `json:"index"`
	Delta TextDelta  `json:"delta"`
}

// TextDelta represents a text content delta
type TextDelta struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ContentBlockStopEvent signals the end of a content block
type ContentBlockStopEvent struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
}

// MessageDeltaEvent contains message-level updates
type MessageDeltaEvent struct {
	Type  string           `json:"type"`
	Delta MessageDeltaData `json:"delta"`
	Usage MessageDeltaUsage `json:"usage"`
}

// MessageDeltaData contains the delta data
type MessageDeltaData struct {
	StopReason   string  `json:"stop_reason"`
	StopSequence *string `json:"stop_sequence"`
}

// MessageDeltaUsage contains usage at message end
type MessageDeltaUsage struct {
	OutputTokens int `json:"output_tokens"`
}

// MessageStopEvent signals the end of the message
type MessageStopEvent struct {
	Type string `json:"type"`
}

// CLI Stream Event types

// CLIStreamEvent represents a streaming event from the CLI
type CLIStreamEvent struct {
	Type    string          `json:"type"`
	Subtype string          `json:"subtype,omitempty"`
	Event   *CLIEventDetail `json:"event,omitempty"`
}

// CLIEventDetail contains stream event details
type CLIEventDetail struct {
	Type  string        `json:"type"`
	Delta CLIDeltaData  `json:"delta,omitempty"`
}

// CLIDeltaData contains delta text from CLI
type CLIDeltaData struct {
	Text string `json:"text"`
}
