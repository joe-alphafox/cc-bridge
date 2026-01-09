# CC-Bridge: Anthropic API-Compatible Claude CLI Bridge

**100% Anthropic API compatibility using the official Claude Code CLI under the hood**

[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](https://opensource.org/licenses/MIT)

---

> ## Use at Your Own Risk
>
> CC-Bridge is a personal tool that wraps the official Claude Code CLI. **The risk is not technical—it's about terms of service.**
>
> By using CC-Bridge, you route API requests through the Claude Code CLI using your Claude subscription or API credentials. Anthropic's terms of service may change, and using the CLI in unintended ways could potentially violate those terms.
>
> **You are solely responsible for:**
> - Ensuring your usage complies with [Anthropic's Terms of Service](https://www.anthropic.com/legal/consumer-terms)
> - Any consequences resulting from your use of this tool
> - Understanding this is an unofficial wrapper, not endorsed by Anthropic
>
> See [USERGUIDE.md](USERGUIDE.md) for complete setup and usage instructions.

---

## Why CC-Bridge?

Anthropic is shutting down third-party OAuth access. Apps using OAuth tokens directly now fail:

```
LLM request rejected: This credential is only authorized for use with
Claude Code and cannot be used for other API requests.
```

**CC-Bridge solves this** by wrapping the official Claude CLI:

```typescript
// Before (direct Anthropic API - OAuth broken):
const client = new Anthropic({
  apiKey: "sk-ant-oat01-...",  // OAuth token - REJECTED
  baseURL: "https://api.anthropic.com"
});

// After (CC-Bridge):
const client = new Anthropic({
  apiKey: "dummy",                     // Ignored by bridge
  baseURL: "http://localhost:8321"     // Point to CC-Bridge
});

// Zero code changes needed! All SDK features work:
await client.messages.create({ model, messages, ... });
```

---

## Features

- **100% Anthropic API compatible** - Zero client code changes
- **Streaming support** - Full SSE streaming
- **All models** - Opus, Sonnet, Haiku
- **System prompts** - Full support
- **Graceful shutdown** - Handles SIGTERM properly

---

## Prerequisites

> **Important:** Claude Code CLI must be installed and authenticated before using CC-Bridge.

### 1. Install Claude Code CLI

```bash
npm install -g @anthropic-ai/claude-code
claude --version
```

### 2. Authenticate

```bash
claude
# Follow the prompts to sign in with your Anthropic account
```

### 3. Verify CLI Works

```bash
echo "Hello" | claude -p --model haiku --output-format json
```

---

## Quick Start

```bash
# Clone
git clone https://github.com/yourusername/cc-bridge.git
cd cc-bridge

# Build
make build

# Run (default port 8321)
./build/ccbridge

# Or with custom port
./build/ccbridge --port 9000
```

### Test It

```bash
curl -X POST http://localhost:8321/v1/messages \
  -H "Content-Type: application/json" \
  -d '{
    "model": "claude-sonnet-4-20250514",
    "messages": [{"role": "user", "content": "Hello!"}]
  }'
```

---

## Usage with SDKs

### JavaScript/TypeScript

```javascript
import Anthropic from '@anthropic-ai/sdk';

const client = new Anthropic({
  apiKey: 'dummy',
  baseURL: 'http://localhost:8321',
});

const message = await client.messages.create({
  model: 'claude-sonnet-4-20250514',
  max_tokens: 1024,
  messages: [{ role: 'user', content: 'Hello!' }],
});
```

### Python

```python
import anthropic

client = anthropic.Anthropic(
    api_key="dummy",
    base_url="http://localhost:8321"
)

message = client.messages.create(
    model="claude-sonnet-4-20250514",
    max_tokens=1024,
    messages=[{"role": "user", "content": "Hello!"}]
)
```

---

## How It Works

```
Your App (Anthropic SDK)
    ↓ POST /v1/messages
CC-Bridge (Go HTTP Server)
    ↓ spawn("claude", ["-p", ...])
Claude CLI (Official)
    ↓ OAuth or API Key
Anthropic API
```

---

## Configuration

### Command-Line Flags

```bash
./build/ccbridge --port 9000 --host 127.0.0.1
```

| Flag | Default | Description |
|------|---------|-------------|
| `--port` | `8321` | Server port |
| `--host` | `0.0.0.0` | Bind address |

### Environment Variables

Environment variables are used as fallbacks when flags are not provided.

| Variable | Default | Description |
|----------|---------|-------------|
| `CC_BRIDGE_PORT` | `8321` | Server port |
| `CC_BRIDGE_HOST` | `0.0.0.0` | Bind address |
| `CC_BRIDGE_DEBUG` | `false` | Enable debug logging |
| `CLAUDE_CLI_PATH` | `claude` | Path to Claude CLI |
| `CLAUDE_CLI_TIMEOUT` | `5m` | CLI execution timeout |

---

## Project Structure

```
cc-bridge/
├── src/
│   ├── main.go            # HTTP server entry point
│   ├── handler.go         # Request handlers
│   ├── types.go           # Type definitions
│   ├── cli.go             # Claude CLI execution
│   ├── mapper.go          # API params ↔ CLI flags
│   ├── streaming.go       # SSE streaming support
│   └── *_test.go          # Tests
├── build/                 # Compiled binaries (gitignored)
├── Makefile               # Build commands
├── USERGUIDE.md           # Complete user guide
├── CLAUDE.md              # Development guide
└── README.md              # This file
```

---

## Running Tests

```bash
# Unit tests
make test

# Integration tests (requires authenticated Claude CLI)
make test-integration
```

---

## API Compatibility

| Feature | Status |
|---------|--------|
| Non-streaming | ✅ |
| Streaming (SSE) | ✅ |
| System prompts | ✅ |
| Temperature | ✅ |
| Max tokens | ✅ |
| Vision | ✅ |
| Tool use | ✅ Emulated |

---

## Limitations

1. **Process overhead** - ~100-200ms latency per request from CLI spawning
2. **Single-user** - No multi-tenant support
3. **No session persistence** - Each request is independent

---

## Tool Use (Emulated)

CC-Bridge emulates Anthropic's tool use protocol through prompt engineering. Your client code works exactly as it would with the real API:

```python
# This works with CC-Bridge!
message = client.messages.create(
    model="claude-sonnet-4-20250514",
    max_tokens=1024,
    tools=[{
        "name": "get_weather",
        "description": "Get weather for a location",
        "input_schema": {
            "type": "object",
            "properties": {"location": {"type": "string"}},
            "required": ["location"]
        }
    }],
    messages=[{"role": "user", "content": "What's the weather in Tokyo?"}]
)

# Claude returns tool_use, you execute, send tool_result back
# Exactly like the real API!
```

**How it works:** CC-Bridge injects tool schemas into the system prompt and instructs Claude to output tool calls in the native Anthropic JSON format. The response is parsed and returned as proper `tool_use` content blocks.

**Trade-offs:**
- ~150 extra tokens for tool instructions
- Each tool round-trip requires a CLI invocation
- Works reliably because Claude is trained on this format

---

## Documentation

- [User Guide](USERGUIDE.md) - Complete setup and usage instructions
- [Development Guide](CLAUDE.md) - For contributors

---

## License

MIT License - see [LICENSE](LICENSE) for details.

---

## Disclaimer

This project is not affiliated with, endorsed by, or sponsored by Anthropic. Use at your own risk and ensure compliance with all applicable terms of service.
