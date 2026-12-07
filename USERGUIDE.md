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
# Native installer (macOS / Linux / WSL)
curl -fsSL https://claude.ai/install.sh | bash

# Verify installation
claude --version
```

See the [Claude Code setup docs](https://code.claude.com/docs/en/setup) for other platforms and installation methods. CC-Bridge relies on recent CLI flags (`--include-partial-messages`, `--input-format stream-json`, `--safe-mode`, `--effort`), so keep the CLI up to date.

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

If you're building from source, you need Go 1.25 or later:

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
2026/01/09 10:00:00 CC Bridge 0.2.0 starting on 127.0.0.1:8321 (max concurrency 4, auth false)
2026/01/09 10:00:00 Debug mode: false
```

### Command-Line Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--port` | `8321` | Server port |
| `--host` | `127.0.0.1` | Bind address |
| `--api-key` | none | Require this key in `x-api-key` or `Authorization: Bearer` |
| `--allow-unauthenticated` | `false` | Allow a non-loopback `--host` without `--api-key` |
| `--max-concurrency` | `4` | Maximum number of Claude CLI processes at once; extra requests wait |

### Environment Variables

Environment variables are used as fallbacks when flags are not provided.

| Variable | Default | Description |
|----------|---------|-------------|
| `CC_BRIDGE_PORT` | `8321` | Server port |
| `CC_BRIDGE_HOST` | `127.0.0.1` | Bind address |
| `CC_BRIDGE_API_KEY` | none | Same as `--api-key` |
| `CC_BRIDGE_ALLOW_UNAUTHENTICATED` | `false` | Same as `--allow-unauthenticated` |
| `CC_BRIDGE_MAX_CONCURRENCY` | `4` | Same as `--max-concurrency` |
| `CC_BRIDGE_MODEL_MODE` | `passthrough` | `passthrough` sends the exact model ID to the CLI; `alias` maps it to `fable`/`opus`/`sonnet`/`haiku` |
| `CC_BRIDGE_MODELS_TTL` | `10m` | How long the `/v1/models` list is cached |
| `CC_BRIDGE_DEBUG` | `false` | Enable debug logging |
| `CLAUDE_CLI_PATH` | `claude` | Path to Claude CLI |
| `CLAUDE_CLI_TIMEOUT` | none | CLI execution timeout (e.g., `30m`, `1h`) |

### Exposing CC-Bridge on your network

By default CC-Bridge only listens on `127.0.0.1`. To listen on another address you must set an API key (or explicitly opt out with `--allow-unauthenticated`):

```bash
./build/ccbridge --host 0.0.0.0 --api-key "$(openssl rand -hex 24)"
```

Clients then pass that key as their Anthropic API key (the SDKs send it as `x-api-key`).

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
  model: 'claude-sonnet-5-5',
  max_tokens: 1024,
  messages: [{ role: 'user', content: 'Hello!' }],
});
console.log(message.content[0].text);

// Streaming
const stream = await client.messages.create({
  model: 'claude-sonnet-5-5',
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
    model="claude-sonnet-5-5",
    max_tokens=1024,
    messages=[{"role": "user", "content": "Hello!"}]
)
print(message.content[0].text)

# Streaming
with client.messages.stream(
    model="claude-sonnet-5-5",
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
    "model": "claude-sonnet-5-5",
    "max_tokens": 1024,
    "messages": [{"role": "user", "content": "Hello!"}]
  }'

# Streaming
curl -N http://localhost:8321/v1/messages \
  -H "Content-Type: application/json" \
  -d '{
    "model": "claude-sonnet-5-5",
    "max_tokens": 1024,
    "messages": [{"role": "user", "content": "Count to 5"}],
    "stream": true
  }'
```

---

## Supported Features

### Models

Any model your Claude Code login can use works. The exact model ID you send (for example `claude-fable-5-2`, `claude-opus-5-5`, `claude-sonnet-5-5`, `claude-haiku-5-5`) is passed to the CLI as-is, and the response reports the model that actually answered. You can also send the CLI aliases `fable`, `opus`, `sonnet` and `haiku`.

To see which models are available, call `GET /v1/models` (works with `client.models.list()` in the SDKs). The list comes from the Claude Code CLI's own model picker for your login, so it shows exactly what you can select; listing makes no model call and uses no quota. Besides the standard fields (`id`, `display_name`, `created_at`), each entry has `description`, `aliases` and `supported_effort_levels`. The CLI does not report release dates, so `created_at` is taken from dated IDs (e.g. `…-20251001`) and is `1970-01-01T00:00:00Z` otherwise.

```bash
curl http://localhost:8321/v1/models -H "x-api-key: $KEY"
```

If the CLI does not know an ID (for example a retired model such as `claude-3-5-haiku-20241022`), CC-Bridge retries once with the alias of the same family. Names that are not Claude model IDs (e.g. `gpt-4o`) are mapped to `sonnet`. Set `CC_BRIDGE_MODEL_MODE=alias` to always map to family aliases, as older versions did.

### Request Parameters

| Parameter | Supported | Notes |
|-----------|-----------|-------|
| `model` | ✅ | Required |
| `messages` | ✅ | Required, including vision (images) and documents (PDF) |
| `system` | ✅ | System prompt |
| `stream` | ✅ | SSE streaming |
| `system` | ✅ | String or array of text blocks (`cache_control` is ignored) |
| `tools` | ✅ | Emulated; never executed on the bridge machine |
| `tool_choice` | ✅ | `auto`, `any`, `tool`, `none` (`any`/`tool` enforced via JSON schema) |
| `output_config.format` / `output_format` | ✅ | JSON schema for structured output, validated by the CLI |
| `output_config.effort` | ✅ | Passed to the CLI as `--effort` |
| `thinking` | ✅ | `budget_tokens` is mapped to `--effort`; real thinking blocks are returned when requested (see below) |
| `max_tokens` | ✅ | Enforced; the response stops with `stop_reason: "max_tokens"` |
| `temperature` | ⚠️ | Accepted but ignored (CLI limitation) |
| `top_p` | ⚠️ | Accepted but ignored (CLI limitation) |
| `top_k` | ⚠️ | Accepted but ignored (CLI limitation) |
| `stop_sequences` | ⚠️ | Accepted but ignored (CLI limitation) |

**Note:** Sampling parameters (temperature, top_p, top_k, stop_sequences) are accepted for SDK compatibility but have no effect because the Claude CLI doesn't expose them.

**Usage:** `usage` reports `input_tokens`, `cache_creation_input_tokens`, `cache_read_input_tokens` and `output_tokens` as returned by the API.

### Extended thinking

Thinking blocks are only returned when the request sets `thinking` (`enabled` or `adaptive`); otherwise they are filtered out. A `budget_tokens` value is mapped to the CLI's effort level (< 4k → `low`, < 16k → `medium`, < 32k → `high`, < 64k → `xhigh`, otherwise `max`); `output_config.effort` takes precedence. The CLI does not expose the thinking text itself, so thinking blocks carry an empty `thinking` field and a valid `signature`.

### Vision Support

CC-Bridge supports sending images via the standard Anthropic API format:

```json
{
  "model": "claude-sonnet-5-5",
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

Images and documents are passed to the CLI as native content blocks (no temporary files, no extra tool round trip). Both base64 and URL sources are supported.

### Document Support (PDF)

CC-Bridge supports PDF documents via the standard Anthropic API format:

```json
{
  "model": "claude-sonnet-5-5",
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

Request JSON-formatted responses using `output_config.format` (or the older `output_format` parameter):

```python
message = client.messages.create(
    model="claude-sonnet-5-5",
    max_tokens=1024,
    messages=[{"role": "user", "content": "Extract name and email from: John Smith, john@example.com"}],
    output_config={"format": {
        "type": "json_schema",
        "schema": {
            "type": "object",
            "properties": {
                "name": {"type": "string"},
                "email": {"type": "string"}
            },
            "required": ["name", "email"]
        }
    }}
)
# Returns: {"name": "John Smith", "email": "john@example.com"}
```

### Endpoints

| Endpoint | Method | Description |
|----------|--------|-------------|
| `/v1/messages` | POST | Create message (streaming/non-streaming) |
| `/v1/models` | GET | List the models your Claude Code login can use (`limit`, `after_id`, `before_id`) |
| `/v1/models/{model_id}` | GET | Get one model by ID or alias (e.g. `opus`, `haiku`) |
| `/models`, `/models/{model_id}` | GET | Same as above, without the `/v1` prefix |
| `/health` | GET | Health check |

### Tool Use Support

CC-Bridge fully supports Anthropic's tool use API through emulation. Your existing code works unchanged:

```javascript
const message = await client.messages.create({
  model: 'claude-sonnet-5-5',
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
  model: 'claude-sonnet-5-5',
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

**How it works:** CC-Bridge injects your tool schemas into the system prompt and instructs Claude to output tool calls in Anthropic's native JSON format. If Claude calls one of your tools natively instead, that call is passed through as a `tool_use` block too. Tools are never executed on the bridge machine: the CLI runs with no built-in tools at all, and Anthropic-defined tools such as `bash_20250124` or `text_editor_20250728` are emulated like any other client tool.

A reply may contain a short message followed by one or more tool calls; the message becomes a `text` block and each call a `tool_use` block. When streaming, text is streamed as it is generated; once a tool call starts, it is collected and sent as `tool_use` blocks.

#### Using CC-Bridge as the backend of Claude Code

Claude Code on another machine can use CC-Bridge as its API:

```bash
export ANTHROPIC_BASE_URL=http://<bridge-host>:8321
export ANTHROPIC_AUTH_TOKEN=<bridge api key>
claude
```

Claude Code's tools (Bash, Read, Edit, Write, ...) run on the client machine, as with the real API. `system`-role messages that Claude Code sends inside `messages` are merged into the system prompt.

The Claude CLI on the bridge machine adds a few details about its own environment to every request (working directory, platform, date, and the bridge account's email address). CC-Bridge cannot remove them, so it tells the model that these describe the bridge host and must not be used or revealed; the client's own environment (from Claude Code's system prompt) applies. Treat the bridge account's email as visible to the model.

**Note:** Each tool call round-trip requires a separate CLI invocation (a second or two of overhead).

---

## Troubleshooting

### "claude: command not found"

The Claude CLI is not in your PATH. Either:

1. Install it: `curl -fsSL https://claude.ai/install.sh | bash`
2. Or set the full path: `CLAUDE_CLI_PATH=/path/to/claude ./cc-bridge`

### "CLI execution failed: authentication required"

The Claude CLI is not authenticated. Run:

```bash
claude
# Follow the authentication prompts
```

### Requests are slow

Each request spawns a new CLI process, which has overhead, and at most `--max-concurrency` processes run at once (others wait). For faster responses:

- Use Haiku model for quick tasks
- Keep prompts concise
- Consider the streaming endpoint for perceived speed

### Streaming not working

Ensure your HTTP client supports Server-Sent Events (SSE). Some HTTP libraries don't handle SSE well. Test with curl:

```bash
curl -N http://localhost:8321/v1/messages \
  -H "Content-Type: application/json" \
  -d '{"model":"claude-haiku-5-5","max_tokens":256,"messages":[{"role":"user","content":"Hi"}],"stream":true}'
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

1. **Local by default**: CC-Bridge binds to `127.0.0.1`. It refuses to listen on any other address unless `--api-key` is set (or you pass `--allow-unauthenticated`).

2. **Authentication**: with `--api-key`, requests must send the key as `x-api-key` or `Authorization: Bearer`. `/health` stays open.

3. **No local execution**: the CLI runs with no built-in tools, `--permission-mode dontAsk`, and without permission bypass flags. Client tools are emulated and never run on the bridge machine.

4. **Isolation**: the CLI runs in an empty temporary directory with `--safe-mode`, `--setting-sources ""`, `--strict-mcp-config` and `--disable-slash-commands`, so your CLAUDE.md files, hooks, plugins, skills and MCP servers are not loaded into requests.

5. **Credential storage**: Your Claude credentials are managed by the Claude CLI.

6. **Network exposure**: Don't expose CC-Bridge to the public internet.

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
