# PRD: Claude Code Bridge Service

**Version:** 1.0
**Date:** 2026-01-09
**Status:** Ready for Implementation
**Priority:** URGENT - Anthropic shutting down OAuth workarounds

---

## Executive Summary

Build a Go-based HTTP service that provides a 100% Anthropic API-compatible interface while using the official Claude Code CLI (`claude -p`) under the hood. This preserves OAuth access legitimately without authentication hacks.

**Key Insight:** Anthropic is shutting down third-party OAuth access. Apps using OAuth tokens directly get:
```
LLM request rejected: This credential is only authorized for use with
Claude Code and cannot be used for other API requests.
```

**Solution:** Wrap the official Claude CLI instead of fighting OAuth restrictions.

---

## Problem Statement

### Current Situation

1. **OAuth workarounds dying:** System prompt hacks ("You are Claude Code") being shut down
2. **Account suspension risk:** Anthropic may ban accounts using workarounds
3. **Vendor lock-in:** Apps tightly coupled to Anthropic SDK can't easily switch
4. **No legitimate path:** Can't use subscription credits outside official Claude Code

### User Impact

- **Immediate:** OAuth tokens stop working, apps break
- **Cost:** Forced to use API keys (pay per token vs subscription)
- **Risk:** Possible account bans for using auth hacks
- **Migration pain:** Need to rewrite apps to use different auth

---

## Goals

### Primary Goal

**100% Anthropic API compatibility** - clients only change base URL, zero code changes:

```typescript
// Before (direct Anthropic):
const client = new Anthropic({
  apiKey: "sk-ant-...",
  baseURL: "https://api.anthropic.com"
});

// After (cc-bridge):
const client = new Anthropic({
  apiKey: "dummy-ignored",              // Bridge discards this
  baseURL: "http://localhost:8080"      // Point to bridge
});

// Everything else identical - no code changes!
await client.messages.create({ model, messages, ... });
```

### Success Criteria

- [ ] Anthropic SDK works with zero code changes (just baseURL swap)
- [ ] OAuth preserved via legitimate Claude CLI usage
- [ ] Supports streaming (SSE) and non-streaming
- [ ] Tool use works (function calling)
- [ ] All Anthropic SDK examples work unchanged
- [ ] Performance acceptable (<200ms overhead vs direct API)

### Non-Goals (Defer)

- Multi-user auth/API keys (single-user bridge initially)
- Rate limiting / quotas
- Request logging / analytics
- Multi-model support (OpenAI, Gemini) - just Claude for now
- WebSocket support - SSE only

---

## Solution: HTTP Bridge to Claude CLI

### Architecture

```
┌─────────────────────────────────────────────────────────────┐
│                    Client Application                         │
│                 (Anthropic SDK, any language)                 │
│                                                               │
│   const client = new Anthropic({                             │
│     apiKey: "dummy",                                          │
│     baseURL: "http://localhost:8080"                          │
│   });                                                         │
└────────────────────────┬──────────────────────────────────────┘
                         │ HTTP POST /v1/messages
                         │ (Anthropic API format)
                         ▼
┌─────────────────────────────────────────────────────────────┐
│               CC-Bridge (Go HTTP Server)                      │
│                                                               │
│  1. Parse Anthropic request                                  │
│  2. Map to claude -p flags                                   │
│  3. Spawn CLI process                                        │
│  4. Parse CLI output                                         │
│  5. Return Anthropic response                                │
└────────────────────────┬──────────────────────────────────────┘
                         │ spawn process
                         │ claude -p --output-format json
                         ▼
┌─────────────────────────────────────────────────────────────┐
│                Claude Code CLI (official)                     │
│                                                               │
│  Handles OAuth/API key authentication                        │
│  Uses user's Claude Pro/Max subscription                     │
│  100% legitimate, no hacks                                   │
└────────────────────────┬──────────────────────────────────────┘
                         │ OAuth or API key
                         ▼
                  Anthropic API (official)
```

### Request Flow

**1. Non-Streaming Request:**
```
Client → POST /v1/messages
       {
         "model": "claude-sonnet-4-20250514",
         "messages": [{"role": "user", "content": "Hello"}],
         "max_tokens": 1024
       }

Bridge → claude -p --model sonnet \
               --output-format json \
               --max-tokens 1024 \
         < "Hello"

CLI → {"result": "Hello! How can I help?",
       "usage": {"input_tokens": 10, "output_tokens": 8}}

Bridge → HTTP 200
         {
           "id": "msg_abc123",
           "type": "message",
           "role": "assistant",
           "content": [{"type": "text", "text": "Hello! How can I help?"}],
           "usage": {"input_tokens": 10, "output_tokens": 8}
         }
```

**2. Streaming Request:**
```
Client → POST /v1/messages
       {
         "model": "claude-sonnet-4-20250514",
         "messages": [{"role": "user", "content": "Count to 5"}],
         "stream": true
       }

Bridge → claude -p --model sonnet \
               --output-format stream-json \
               --verbose \
         < "Count to 5"

CLI → (line-by-line JSON events)
      {"type":"stream_event","event":{"type":"content_block_delta","delta":{"text":"1"}}}
      {"type":"stream_event","event":{"type":"content_block_delta","delta":{"text"," 2"}}}
      ...

Bridge → HTTP 200 (SSE stream)
         event: content_block_delta
         data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"1"}}

         event: content_block_delta
         data: {"type":"content_block_delta","delta":{"type":"text_delta","text":" 2"}}
         ...
```

---

## API Specification

### 1. POST /v1/messages (Non-Streaming)

**Request:**
```json
{
  "model": "claude-sonnet-4-20250514",
  "messages": [
    {"role": "user", "content": "Hello"},
    {"role": "assistant", "content": "Hi there!"},
    {"role": "user", "content": "What's 2+2?"}
  ],
  "system": "You are a helpful math tutor",
  "max_tokens": 1024,
  "temperature": 0.7,
  "tools": [
    {
      "name": "calculator",
      "description": "Perform arithmetic",
      "input_schema": {
        "type": "object",
        "properties": {
          "expression": {"type": "string"}
        }
      }
    }
  ],
  "stream": false
}
```

**Response:**
```json
{
  "id": "msg_01XYZ...",
  "type": "message",
  "role": "assistant",
  "content": [
    {
      "type": "text",
      "text": "2 + 2 equals 4."
    }
  ],
  "model": "claude-sonnet-4-20250514",
  "stop_reason": "end_turn",
  "stop_sequence": null,
  "usage": {
    "input_tokens": 25,
    "output_tokens": 10
  }
}
```

**Tool Use Response:**
```json
{
  "content": [
    {
      "type": "text",
      "text": "Let me calculate that."
    },
    {
      "type": "tool_use",
      "id": "toolu_01ABC...",
      "name": "calculator",
      "input": {"expression": "2+2"}
    }
  ],
  "stop_reason": "tool_use"
}
```

### 2. POST /v1/messages (Streaming)

**Request:** Same as non-streaming, with `"stream": true`

**Response:** Server-Sent Events (SSE) stream

```
event: message_start
data: {"type":"message_start","message":{"id":"msg_01XYZ","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-20250514","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":25,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"2"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" +"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" 2"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":10}}

event: message_stop
data: {"type":"message_stop"}
```

### 3. Error Responses

**Match Anthropic error format:**
```json
{
  "type": "error",
  "error": {
    "type": "invalid_request_error",
    "message": "max_tokens: Field required"
  }
}
```

**Error types to support:**
- `invalid_request_error` - Bad request format
- `authentication_error` - Auth issues (though we ignore API key)
- `permission_error` - Model access issues
- `not_found_error` - Invalid endpoint
- `rate_limit_error` - Too many requests
- `api_error` - Internal errors
- `overloaded_error` - Service overloaded

---

## Claude CLI Integration

### Model Name Mapping

```
Anthropic API          → Claude CLI
claude-opus-4-5-...    → --model opus
claude-sonnet-4-...    → --model sonnet
claude-haiku-3-5-...   → --model haiku
```

### Parameter Mapping

| Anthropic API | Claude CLI Flag | Notes |
|---------------|-----------------|-------|
| `model` | `--model <name>` | Map to short names (opus/sonnet/haiku) |
| `max_tokens` | (default behavior) | CLI uses reasonable defaults |
| `temperature` | `--temperature <n>` | Pass through directly |
| `system` | `--append-system-prompt "<text>"` | Use append to preserve CLI defaults |
| `tools` | `--tools "Bash,Read,Write"` | Map tool schemas → CLI tool names |
| `stream: false` | `--output-format json` | Non-streaming JSON |
| `stream: true` | `--output-format stream-json --verbose` | SSE streaming |

### CLI Command Examples

**Non-streaming:**
```bash
echo "What is 2+2?" | claude -p \
  --model sonnet \
  --output-format json \
  --temperature 0.7 \
  --append-system-prompt "You are a math tutor"
```

**Streaming:**
```bash
echo "Count to 5" | claude -p \
  --model haiku \
  --output-format stream-json \
  --verbose
```

**With tools:**
```bash
echo "List files" | claude -p \
  --model sonnet \
  --tools "Bash,Read,Glob,Grep" \
  --output-format json
```

### CLI Output Format

**Non-streaming JSON:**
```json
{
  "type": "result",
  "subtype": "success",
  "is_error": false,
  "duration_ms": 1234,
  "num_turns": 1,
  "result": "2 + 2 equals 4.",
  "session_id": "uuid-here",
  "total_cost_usd": 0.0123,
  "usage": {
    "input_tokens": 25,
    "output_tokens": 10,
    "cache_read_input_tokens": 0
  },
  "modelUsage": {
    "claude-sonnet-4-20250514": {
      "inputTokens": 25,
      "outputTokens": 10,
      "costUSD": 0.0123
    }
  }
}
```

**Streaming events (line-by-line JSON):**
```json
{"type":"system","subtype":"init","session_id":"...","tools":[...],"model":"..."}
{"type":"stream_event","event":{"type":"content_block_delta","delta":{"text":"2"}}}
{"type":"stream_event","event":{"type":"content_block_delta","delta":{"text":" +"}}}
{"type":"assistant","message":{...}}
{"type":"result","subtype":"success","total_cost_usd":0.01,...}
```

---

## Implementation Plan

### Phase 1: MVP (10-12 hours)

**Goal:** Non-streaming requests work with Anthropic SDK

**Tasks:**
1. **HTTP Server Setup** (2h)
   - Go HTTP server (stdlib or Gin)
   - POST /v1/messages endpoint
   - Health check endpoint
   - Request/response logging

2. **Request Parsing** (2h)
   - Parse Anthropic request JSON
   - Validate required fields
   - Map model names (opus/sonnet/haiku)
   - Extract messages, system, parameters

3. **CLI Execution** (3h)
   - Build `claude -p` command with flags
   - Handle stdin (pipe messages as prompt)
   - Capture stdout/stderr
   - Parse JSON output
   - Handle errors (non-zero exit codes)

4. **Response Formatting** (2h)
   - Map CLI JSON → Anthropic response format
   - Generate message IDs
   - Extract usage stats
   - Format content blocks (text, tool_use)

5. **Testing** (1-2h)
   - Unit tests for request/response mapping
   - Integration tests with real Claude CLI
   - Test with Anthropic SDK (Node.js)

**Deliverables:**
- [ ] Working HTTP server
- [ ] Non-streaming requests work
- [ ] Anthropic SDK connects successfully
- [ ] Basic error handling

### Phase 2: Streaming Support (8-10 hours)

**Goal:** SSE streaming works with Anthropic SDK

**Tasks:**
1. **SSE Response Writer** (2h)
   - Implement SSE event formatting
   - Handle `event:` and `data:` lines
   - Flush events immediately

2. **Stream Parser** (3h)
   - Parse line-by-line JSON from CLI
   - Detect event types (content_block_delta, etc.)
   - Buffer partial JSON lines
   - Handle malformed events

3. **Event Transformation** (2h)
   - Map CLI stream events → Anthropic SSE events
   - Generate event IDs
   - Track content block indices
   - Emit message_start, content_block_start, etc.

4. **Testing** (1-2h)
   - Test streaming with Anthropic SDK
   - Verify event order
   - Test error handling mid-stream

**Deliverables:**
- [ ] Streaming requests work
- [ ] SSE events match Anthropic format
- [ ] Anthropic SDK streaming examples work

### Phase 3: Production Polish (4-6 hours)

**Goal:** Production-ready service

**Tasks:**
1. **Reliability** (2h)
   - Request timeouts
   - Retry logic for CLI failures
   - Graceful shutdown
   - Resource cleanup (kill orphaned processes)

2. **Observability** (2h)
   - Structured logging (JSON)
   - Metrics (request count, latency, errors)
   - Health/readiness endpoints
   - Debug mode

3. **Deployment** (2h)
   - Dockerfile
   - docker-compose.yml
   - Configuration via env vars
   - README with setup instructions

**Deliverables:**
- [ ] Docker image
- [ ] Health checks
- [ ] Metrics endpoint
- [ ] Production-ready logging

---

## Technical Decisions

### Go vs Other Languages

**Why Go:**
- Fast process spawning (better than Node/Python for `exec`)
- Low overhead (runs alongside Claude CLI efficiently)
- Easy deployment (single binary, no runtime)
- Good stdlib (http, json, exec built-in)
- Excellent error handling

### Libraries

**Minimal dependencies:**
- `net/http` - HTTP server (stdlib)
- `encoding/json` - JSON parsing (stdlib)
- `os/exec` - Process spawning (stdlib)
- Optional: `github.com/gin-gonic/gin` - HTTP framework (if needed)

### Configuration

**Environment variables:**
```bash
# Server
CC_BRIDGE_PORT=8080
CC_BRIDGE_HOST=0.0.0.0

# Claude CLI
CLAUDE_CLI_PATH=/usr/local/bin/claude
CLAUDE_CLI_TIMEOUT=300s

# Behavior
CC_BRIDGE_DEBUG=false
CC_BRIDGE_MAX_CONCURRENT=10
```

---

## Testing Strategy

### Unit Tests

**Request parsing:**
```go
func TestParseRequest(t *testing.T) {
    json := `{"model": "claude-sonnet-4", "messages": [...]}`
    req, err := parseAnthropicRequest(json)
    assert.NoError(t, err)
    assert.Equal(t, "sonnet", req.Model)
}
```

**Response formatting:**
```go
func TestFormatResponse(t *testing.T) {
    cliOutput := `{"result": "Hello", "usage": {...}}`
    resp := formatAnthropicResponse(cliOutput)
    assert.Equal(t, "message", resp.Type)
    assert.Equal(t, "Hello", resp.Content[0].Text)
}
```

### Integration Tests

**End-to-end with real CLI:**
```go
func TestNonStreamingRequest(t *testing.T) {
    // Start server
    server := startTestServer()
    defer server.Close()

    // Use Anthropic SDK
    client := anthropic.NewClient(
        anthropic.WithBaseURL(server.URL),
        anthropic.WithAPIKey("dummy"),
    )

    resp, err := client.Messages.New(ctx, anthropic.MessageNewParams{
        Model: "claude-sonnet-4-20250514",
        Messages: []anthropic.MessageParam{
            {Role: "user", Content: "Hello"},
        },
    })

    assert.NoError(t, err)
    assert.Equal(t, "assistant", resp.Role)
}
```

### Manual Testing

**Test with curl:**
```bash
curl -X POST http://localhost:8080/v1/messages \
  -H "Content-Type: application/json" \
  -H "x-api-key: dummy" \
  -d '{
    "model": "claude-sonnet-4-20250514",
    "messages": [{"role": "user", "content": "Hello"}],
    "max_tokens": 1024
  }'
```

**Test streaming:**
```bash
curl -N http://localhost:8080/v1/messages \
  -H "Content-Type: application/json" \
  -H "x-api-key: dummy" \
  -d '{
    "model": "claude-haiku-3-5-20241022",
    "messages": [{"role": "user", "content": "Count to 5"}],
    "stream": true
  }'
```

---

## Success Metrics

### Functionality
- [ ] All Anthropic SDK examples work unchanged
- [ ] Streaming and non-streaming both work
- [ ] Tool use works correctly
- [ ] Error handling matches Anthropic API

### Performance
- [ ] <200ms overhead vs direct API (for simple prompts)
- [ ] Stream events arrive with <50ms delay
- [ ] Handle 10+ concurrent requests

### Reliability
- [ ] No memory leaks (24h stress test)
- [ ] Graceful handling of CLI crashes
- [ ] Proper resource cleanup

---

## References

### Anthropic API Documentation
- Messages API: https://docs.anthropic.com/en/api/messages
- Streaming: https://docs.anthropic.com/en/api/messages-streaming
- Tool Use: https://docs.anthropic.com/en/docs/build-with-claude/tool-use

### Claude CLI Documentation
- Print mode: https://code.claude.com/docs (flag reference)
- Article: [How to Wrap the Claude CLI](https://x.com/dhasandev/status/2009529865511555506)
- Squad.ai experiments: https://gist.github.com/danialhasan/abbf1d7e721475717e5d07cee3244509

### Key CLI Gotchas (from Squad.ai)
- Stream-json output REQUIRES `--verbose` flag
- Stream-json input REQUIRES stream-json output (can't mix)
- Use `--append-system-prompt` not `--system-prompt` (preserves CLI defaults)
- Context caching adds ~35k tokens overhead initially
- MCP tools load by default unless `--strict-mcp-config` used

---

## Risks & Mitigations

| Risk | Impact | Mitigation |
|------|--------|------------|
| CLI output format changes | High | Version detection, fallback parsing |
| Performance overhead | Medium | Benchmark, optimize hot paths |
| Process spawning limits | Medium | Connection pooling, process reuse |
| CLI crashes/hangs | High | Timeouts, health checks, auto-restart |
| API compatibility drift | High | Comprehensive test suite, version matrix |

---

## Future Enhancements (Post-MVP)

### v1.1: Performance
- Process pooling (reuse claude sessions)
- Request batching
- Response caching

### v1.2: Multi-User
- API key authentication
- Per-user rate limits
- Usage tracking

### v1.3: Multi-Model
- OpenAI API compatibility
- Gemini API compatibility
- Smart routing

---

**Ready to implement!** 🚀
