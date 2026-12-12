package main

import (
	"encoding/json"
	"strings"
)

// AnthropicRequest represents an incoming Anthropic Messages API request.
type AnthropicRequest struct {
	Model         string                 `json:"model"`
	Messages      []Message              `json:"messages"`
	System        json.RawMessage        `json:"system,omitempty"` // string or array of text blocks
	MaxTokens     int                    `json:"max_tokens,omitempty"`
	Temperature   *float64               `json:"temperature,omitempty"` // accepted, not supported by the CLI
	TopP          *float64               `json:"top_p,omitempty"`       // accepted, not supported by the CLI
	TopK          *int                   `json:"top_k,omitempty"`       // accepted, not supported by the CLI
	Tools         []Tool                 `json:"tools,omitempty"`
	ToolChoice    *ToolChoice            `json:"tool_choice,omitempty"`
	Stream        bool                   `json:"stream,omitempty"`
	StopSequences []string               `json:"stop_sequences,omitempty"` // accepted, not supported by the CLI
	OutputFormat  *OutputFormat          `json:"output_format,omitempty"`  // legacy structured-output field
	OutputConfig  *OutputConfig          `json:"output_config,omitempty"`
	Metadata      map[string]interface{} `json:"metadata,omitempty"` // accepted, ignored
	Thinking      *ThinkingConfig        `json:"thinking,omitempty"`
}

// OutputFormat specifies structured output format.
type OutputFormat struct {
	Type   string                 `json:"type"`             // "json_schema"
	Schema map[string]interface{} `json:"schema,omitempty"` // JSON Schema
}

// OutputConfig is the current home of effort and structured output settings.
type OutputConfig struct {
	Effort string        `json:"effort,omitempty"`
	Format *OutputFormat `json:"format,omitempty"`
}

// ThinkingConfig controls extended thinking.
type ThinkingConfig struct {
	Type         string `json:"type"`                    // "enabled", "adaptive" or "disabled"
	BudgetTokens int    `json:"budget_tokens,omitempty"` // token budget for "enabled"
	Display      string `json:"display,omitempty"`       // "summarized", "omitted", "updates"
}

// ToolChoice controls how Claude uses tools.
type ToolChoice struct {
	Type string `json:"type"`           // "auto", "any", "tool" or "none"
	Name string `json:"name,omitempty"` // required when type is "tool"
}

// Message represents a conversation message.
type Message struct {
	Role    string      `json:"role"`
	Content interface{} `json:"content"` // string or []content block
}

// Tool represents a tool definition.
type Tool struct {
	Type         string                 `json:"type,omitempty"` // Anthropic-defined tools, e.g. "bash_20250124"
	Name         string                 `json:"name"`
	Description  string                 `json:"description,omitempty"`
	InputSchema  map[string]interface{} `json:"input_schema,omitempty"`
	DeferLoading bool                   `json:"defer_loading,omitempty"`
	// Web search server tool options.
	AllowedDomains []string `json:"allowed_domains,omitempty"`
	BlockedDomains []string `json:"blocked_domains,omitempty"`
}

// SystemText returns the system prompt as plain text. The API accepts either
// a string or an array of text blocks (often carrying cache_control).
func (r AnthropicRequest) SystemText() string {
	if len(r.System) == 0 || string(r.System) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(r.System, &s); err == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(r.System, &blocks); err == nil {
		var parts []string
		for _, b := range blocks {
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
		return strings.Join(parts, "\n\n")
	}
	return ""
}

// JSONSchema returns the requested structured-output schema, if any.
func (r AnthropicRequest) JSONSchema() map[string]interface{} {
	if r.OutputConfig != nil && r.OutputConfig.Format != nil &&
		r.OutputConfig.Format.Type == "json_schema" && r.OutputConfig.Format.Schema != nil {
		return r.OutputConfig.Format.Schema
	}
	if r.OutputFormat != nil && r.OutputFormat.Type == "json_schema" && r.OutputFormat.Schema != nil {
		return r.OutputFormat.Schema
	}
	return nil
}

// ContentBlock is a response content block. It marshals only the fields that
// belong to its type, so empty strings are still emitted where the API
// requires them (e.g. "text":"").
type ContentBlock struct {
	Type      string
	Text      string
	ID        string
	Name      string
	Input     interface{}
	Thinking  string
	Signature string
	Data      string
	ToolUseID string      // web_search_tool_result
	Content   interface{} // web_search_tool_result
}

// MarshalJSON implements json.Marshaler.
func (b ContentBlock) MarshalJSON() ([]byte, error) {
	m := map[string]interface{}{"type": b.Type}
	switch b.Type {
	case "text":
		m["text"] = b.Text
	case "thinking":
		m["thinking"] = b.Thinking
		m["signature"] = b.Signature
	case "redacted_thinking":
		m["data"] = b.Data
	case "tool_use", "server_tool_use":
		m["id"] = b.ID
		m["name"] = b.Name
		input := b.Input
		if input == nil {
			input = map[string]interface{}{}
		}
		m["input"] = input
	case "web_search_tool_result":
		m["tool_use_id"] = b.ToolUseID
		m["content"] = b.Content
	}
	return json.Marshal(m)
}

// UnmarshalJSON implements json.Unmarshaler (used by tests and clients).
func (b *ContentBlock) UnmarshalJSON(data []byte) error {
	var raw struct {
		Type      string      `json:"type"`
		Text      string      `json:"text"`
		ID        string      `json:"id"`
		Name      string      `json:"name"`
		Input     interface{} `json:"input"`
		Thinking  string      `json:"thinking"`
		Signature string      `json:"signature"`
		Data      string      `json:"data"`
		ToolUseID string      `json:"tool_use_id"`
		Content   interface{} `json:"content"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*b = ContentBlock{raw.Type, raw.Text, raw.ID, raw.Name, raw.Input, raw.Thinking, raw.Signature, raw.Data, raw.ToolUseID, raw.Content}
	return nil
}

// AnthropicResponse represents a Messages API response.
type AnthropicResponse struct {
	ID           string         `json:"id"`
	Type         string         `json:"type"`
	Role         string         `json:"role"`
	Content      []ContentBlock `json:"content"`
	Model        string         `json:"model"`
	StopReason   string         `json:"stop_reason"`
	StopSequence *string        `json:"stop_sequence"`
	// StopDetails is the upstream's stop_details, passed on as received. A
	// refusal names its usage-policy category here; null otherwise.
	StopDetails interface{} `json:"stop_details"`
	Usage       Usage       `json:"usage"`
}

// Usage represents token usage statistics.
type Usage struct {
	InputTokens              int `json:"input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	// CacheCreation splits cache writes by lifetime (5 minutes / 1 hour).
	CacheCreation *CacheCreation `json:"cache_creation,omitempty"`
}

// CacheCreation is the usage.cache_creation breakdown.
type CacheCreation struct {
	Ephemeral5m int `json:"ephemeral_5m_input_tokens"`
	Ephemeral1h int `json:"ephemeral_1h_input_tokens"`
}

// add accumulates usage across several upstream API calls.
func (u *Usage) add(o Usage) {
	u.InputTokens += o.InputTokens
	u.CacheCreationInputTokens += o.CacheCreationInputTokens
	u.CacheReadInputTokens += o.CacheReadInputTokens
	u.OutputTokens += o.OutputTokens
	if o.CacheCreation != nil {
		if u.CacheCreation == nil {
			u.CacheCreation = &CacheCreation{}
		}
		u.CacheCreation.Ephemeral5m += o.CacheCreation.Ephemeral5m
		u.CacheCreation.Ephemeral1h += o.CacheCreation.Ephemeral1h
	}
}

// ErrorResponse represents an API error.
type ErrorResponse struct {
	Type      string      `json:"type"`
	Error     ErrorDetail `json:"error"`
	RequestID string      `json:"request_id,omitempty"`
}

// ErrorDetail contains error details.
type ErrorDetail struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}
