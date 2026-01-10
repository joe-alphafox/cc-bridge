# CC-Bridge User Guide

A complete guide to setting up and using CC-Bridge.

---

## Important Notice

> **Use at Your Own Risk**
>
> CC-Bridge is a personal tool that wraps the official Claude Code CLI. While it works reliably from a technical standpoint, **the risk is not technical—it's about terms of service**.
>
> By using CC-Bridge, you are routing API requests through the Claude Code CLI, which uses your Claude subscription or API credentials. Anthropic's terms of service may change, and using the CLI in ways not explicitly intended could potentially violate those terms.
>
> **You are solely responsible for:**
> - Ensuring your usage complies with Anthropic's Terms of Service
> - Any consequences resulting from your use of this tool
> - Understanding that this is an unofficial wrapper, not endorsed by Anthropic
>
> We recommend reviewing [Anthropic's Terms of Service](https://www.anthropic.com/legal/consumer-terms) and [Acceptable Use Policy](https://www.anthropic.com/legal/aup) before using this tool.

---

## Prerequisites

### 1. Install Claude Code CLI

CC-Bridge requires the official Claude Code CLI to be installed and authenticated.

```bash
# Install via npm
npm install -g @anthropic-ai/claude-code

# Verify installation
claude --version
```

If you don't have npm, install Node.js first from [nodejs.org](https://nodejs.org/).

### 2. Authenticate Claude Code

The CLI needs to be authenticated with your Anthropic account:

```bash
# Start authentication
claude

# Follow the prompts to:
# - Sign in with your Anthropic account (OAuth), OR
# - Provide an API key
```

After authentication, verify it works:

```bash
echo "Hello" | claude -p --model haiku --output-format json
```

You should see a JSON response with the model's reply.

### 3. Install Go (for building from source)

If you're building from source, you need Go 1.21 or later:

```bash
# Check if Go is installed
go version

# If not, install from https://go.dev/dl/
```

---

## Installation

### Option A: Build from Source

```bash
# Clone the repository
git clone https://github.com/ranaroussi/cc-bridge.git
cd cc-bridge

# Build
make build

# Verify
./build/ccbridge --help
```

### Option B: Download Binary

Download a pre-built binary from the [Releases](https://github.com/ranaroussi/cc-bridge/releases) page (if available).

---

## Running CC-Bridge

### Basic Usage

```bash
# Start the server (default port 8321)
./build/ccbridge

# Or with custom port via flag
./build/ccbridge --port 9000

# Or with custom port via environment variable
CC_BRIDGE_PORT=3000 ./build/ccbridge

# With debug logging
CC_BRIDGE_DEBUG=true ./build/ccbridge
```

You should see:
```
2024/01/09 10:00:00 CC-Bridge starting on 0.0.0.0:8321
2024/01/09 10:00:00 Debug mode: false
```

### Command-Line Flags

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
| `CLAUDE_CLI_TIMEOUT` | none | CLI execution timeout (e.g., `30m`, `1h`) |

---

## Using with Anthropic SDKs

CC-Bridge is 100% compatible with official Anthropic SDKs. Just change the `baseURL`:

### JavaScript/TypeScript

```javascript
import Anthropic from '@anthropic-ai/sdk';

const client = new Anthropic({
  apiKey: 'dummy',  // Required by SDK but ignored by CC-Bridge
  baseURL: 'http://localhost:8321',
});

// Non-streaming
const message = await client.messages.create({
  model: 'claude-sonnet-4-20250514',
  max_tokens: 1024,
  messages: [{ role: 'user', content: 'Hello!' }],
});
console.log(message.content[0].text);

// Streaming
const stream = await client.messages.create({
  model: 'claude-sonnet-4-20250514',
  max_tokens: 1024,
  messages: [{ role: 'user', content: 'Count to 5' }],
  stream: true,
});

for await (const event of stream) {
  if (event.type === 'content_block_delta') {
    process.stdout.write(event.delta.text);
  }
}
```

### Python

```python
import anthropic

client = anthropic.Anthropic(
    api_key="dummy",  # Required but ignored
    base_url="http://localhost:8321"
)

# Non-streaming
message = client.messages.create(
    model="claude-sonnet-4-20250514",
    max_tokens=1024,
    messages=[{"role": "user", "content": "Hello!"}]
)
print(message.content[0].text)

# Streaming
with client.messages.stream(
    model="claude-sonnet-4-20250514",
    max_tokens=1024,
    messages=[{"role": "user", "content": "Count to 5"}]
) as stream:
    for text in stream.text_stream:
        print(text, end="", flush=True)
```

### cURL

```bash
# Non-streaming
curl -X POST http://localhost:8321/v1/messages \
  -H "Content-Type: application/json" \
  -d '{
    "model": "claude-sonnet-4-20250514",
    "max_tokens": 1024,
    "messages": [{"role": "user", "content": "Hello!"}]
  }'

# Streaming
curl -N http://localhost:8321/v1/messages \
  -H "Content-Type: application/json" \
  -d '{
    "model": "claude-sonnet-4-20250514",
    "max_tokens": 1024,
    "messages": [{"role": "user", "content": "Count to 5"}],
    "stream": true
  }'
```

---

## Supported Features

### Models

| Model | API Name | Notes |
|-------|----------|-------|
| Claude Opus 4.5 | `claude-opus-4-5-20251101` | Most capable |
| Claude Sonnet 4 | `claude-sonnet-4-20250514` | Balanced |
| Claude Haiku 3.5 | `claude-haiku-3-5-20241022` | Fastest |

### Request Parameters

| Parameter | Supported | Notes |
|-----------|-----------|-------|
| `model` | ✅ | Required |
| `messages` | ✅ | Required, including vision (images) and documents (PDF) |
| `system` | ✅ | System prompt |
| `stream` | ✅ | SSE streaming |
| `tools` | ✅ | Emulated via prompt engineering |
| `tool_choice` | ✅ | `auto`, `any`, `tool` - enforced via JSON schema |
| `output_format` | ✅ | JSON schema for structured output |
| `thinking` | ✅ Simulated | Works via prompt engineering |
| `max_tokens` | ⚠️ | Accepted but ignored (CLI limitation) |
| `temperature` | ⚠️ | Accepted but ignored (CLI limitation) |
| `top_p` | ⚠️ | Accepted but ignored (CLI limitation) |
| `top_k` | ⚠️ | Accepted but ignored (CLI limitation) |
| `stop_sequences` | ⚠️ | Accepted but ignored (CLI limitation) |

**Note:** Sampling parameters (temperature, top_p, top_k, max_tokens, stop_sequences) are accepted for SDK compatibility but have no effect because the Claude CLI doesn't expose these flags. Claude uses its default sampling behavior.

### Vision Support

CC-Bridge supports sending images via the standard Anthropic API format:

```json
{
  "model": "claude-sonnet-4-20250514",
  "messages": [{
    "role": "user",
    "content": [
      {"type": "text", "text": "What's in this image?"},
      {
        "type": "image",
        "source": {
          "type": "base64",
          "media_type": "image/png",
          "data": "iVBORw0KGgo..."
        }
      }
    ]
  }]
}
```

Images are automatically extracted to temporary files and processed by the CLI's Read tool. Both base64-encoded images and URL images are supported.

### Document Support (PDF)

CC-Bridge supports PDF documents via the standard Anthropic API format:

```json
{
  "model": "claude-sonnet-4-20250514",
  "messages": [{
    "role": "user",
    "content": [
      {"type": "text", "text": "Summarize this document"},
      {
        "type": "document",
        "source": {
          "type": "base64",
          "media_type": "application/pdf",
          "data": "JVBERi0xLjQK..."
        }
      }
    ]
  }]
}
```

### Structured Output

Request JSON-formatted responses using the `output_format` parameter:

```python
message = client.messages.create(
    model="claude-sonnet-4-20250514",
    max_tokens=1024,
    messages=[{"role": "user", "content": "Extract name and email from: John Smith, john@example.com"}],
    output_format={
        "type": "json_schema",
        "schema": {
            "type": "object",
            "properties": {
                "name": {"type": "string"},
                "email": {"type": "string"}
            },
            "required": ["name", "email"]
        }
    }
)
# Returns: {"name": "John Smith", "email": "john@example.com"}
```

### Endpoints

| Endpoint | Method | Description |
|----------|--------|-------------|
| `/v1/messages` | POST | Create message (streaming/non-streaming) |
| `/health` | GET | Health check |

### Tool Use Support

CC-Bridge fully supports Anthropic's tool use API through emulation. Your existing code works unchanged:

```javascript
const message = await client.messages.create({
  model: 'claude-sonnet-4-20250514',
  max_tokens: 1024,
  tools: [{
    name: 'get_weather',
    description: 'Get current weather for a location',
    input_schema: {
      type: 'object',
      properties: {
        location: { type: 'string', description: 'City name' }
      },
      required: ['location']
    }
  }],
  messages: [{ role: 'user', content: "What's the weather in Paris?" }]
});

// If Claude wants to use a tool:
// message.stop_reason === 'tool_use'
// message.content[0].type === 'tool_use'
// message.content[0].name === 'get_weather'
// message.content[0].input === { location: 'Paris' }

// Execute your tool, then send the result back:
const result = await client.messages.create({
  model: 'claude-sonnet-4-20250514',
  max_tokens: 1024,
  tools: [...],
  messages: [
    { role: 'user', content: "What's the weather in Paris?" },
    { role: 'assistant', content: message.content },
    { role: 'user', content: [{
      type: 'tool_result',
      tool_use_id: message.content[0].id,
      content: '22°C, sunny'
    }]}
  ]
});
```

**How it works:** CC-Bridge injects your tool schemas into the system prompt and instructs Claude to output tool calls in Anthropic's native JSON format. This works reliably because Claude is already trained on this format.

**Note:** Each tool call round-trip requires a separate CLI invocation (~100-200ms overhead).

---

## Troubleshooting

### "claude: command not found"

The Claude CLI is not in your PATH. Either:

1. Install it: `npm install -g @anthropic-ai/claude-code`
2. Or set the full path: `CLAUDE_CLI_PATH=/path/to/claude ./cc-bridge`

### "CLI execution failed: authentication required"

The Claude CLI is not authenticated. Run:

```bash
claude
# Follow the authentication prompts
```

### Requests are slow

Each request spawns a new CLI process, which has overhead. This is expected behavior. For faster responses:

- Use Haiku model for quick tasks
- Keep prompts concise
- Consider the streaming endpoint for perceived speed

### Streaming not working

Ensure your HTTP client supports Server-Sent Events (SSE). Some HTTP libraries don't handle SSE well. Test with curl:

```bash
curl -N http://localhost:8321/v1/messages \
  -H "Content-Type: application/json" \
  -d '{"model":"claude-haiku-3-5-20241022","messages":[{"role":"user","content":"Hi"}],"stream":true}'
```

### Debug mode

Enable debug logging to see what's happening:

```bash
CC_BRIDGE_DEBUG=true ./build/ccbridge
```

This will log:
- Incoming requests
- CLI commands being executed
- CLI output
- Any errors

---

## Running as a Service

### systemd (Linux)

Create `/etc/systemd/system/cc-bridge.service`:

```ini
[Unit]
Description=CC-Bridge Anthropic API Bridge
After=network.target

[Service]
Type=simple
User=youruser
WorkingDirectory=/path/to/cc-bridge
ExecStart=/path/to/cc-bridge/build/ccbridge
Restart=always
RestartSec=5
Environment=CC_BRIDGE_PORT=8321

[Install]
WantedBy=multi-user.target
```

Then:

```bash
sudo systemctl daemon-reload
sudo systemctl enable cc-bridge
sudo systemctl start cc-bridge
```

### launchd (macOS)

Create `~/Library/LaunchAgents/com.ccbridge.plist`:

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>com.ccbridge</string>
    <key>ProgramArguments</key>
    <array>
        <string>/path/to/cc-bridge/build/ccbridge</string>
    </array>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>EnvironmentVariables</key>
    <dict>
        <key>CC_BRIDGE_PORT</key>
        <string>8321</string>
    </dict>
</dict>
</plist>
```

Then:

```bash
launchctl load ~/Library/LaunchAgents/com.ccbridge.plist
```

---

## Security Considerations

1. **Local use only**: CC-Bridge binds to `0.0.0.0` by default. For local-only access, set `CC_BRIDGE_HOST=127.0.0.1`.

2. **No authentication**: CC-Bridge doesn't validate API keys. Anyone who can reach the server can use it.

3. **Credential storage**: Your Claude credentials are managed by the Claude CLI, stored in `~/.claude/`.

4. **Network exposure**: Don't expose CC-Bridge to the public internet without additional authentication.

---

## Running Tests

```bash
# Unit tests (fast, no CLI needed)
make test

# Integration tests (requires authenticated Claude CLI)
make test-integration
```

---

## Getting Help

- **Issues**: [GitHub Issues](https://github.com/ranaroussi/cc-bridge/issues)
- **Claude CLI docs**: [code.claude.com](https://code.claude.com)
- **Anthropic API docs**: [docs.anthropic.com](https://docs.anthropic.com)

---

## License

MIT License - see [LICENSE](LICENSE) for details.
