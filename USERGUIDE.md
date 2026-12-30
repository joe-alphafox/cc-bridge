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

### Linux: one-line install (recommended)

```bash
curl -fsSL https://raw.githubusercontent.com/joe-alphafox/cc-bridge/main/install.sh | bash
```

Installs bubblewrap and the other system packages, Go (if needed), the Claude Code CLI (if missing, then asks you to log in), builds CC-Bridge, checks it in the sandbox, and runs it as a systemd user service that starts at boot, listening on `0.0.0.0` with a random API key in `~/.config/cc-bridge/env`. It also sets up a Cloudflare Tunnel for a public HTTPS URL: by default an anonymous quick tunnel (`trycloudflare.com`, no account; for testing: no streaming/SSE, no uptime guarantee, the URL changes when the tunnel restarts), or with `--tunnel bridge.example.com` (a hostname on your Cloudflare domain) a fixed URL with streaming; `--tunnel none` for no tunnel. The choice is remembered. It ends by printing the local, LAN and tunnel URLs and the API key. Run it again to upgrade; `./install.sh --help` lists all options.

For several machines, each with its own subdomain (`t1.example.com`, `t2.example.com`, ...), `deploy/deploy-fleet.py` does this over ssh and sets up each machine's Cloudflare tunnel and DNS record through the Cloudflare API, with no Cloudflare login on the machines. See "Linux: many machines, one subdomain each" in the README.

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
| `--max-concurrency` | `8` | Maximum number of Claude CLI processes at once; extra requests wait |
| `--sandbox` | `bwrap` on Linux, `off` elsewhere | CLI sandbox: `bwrap` or `off` (see `CC_BRIDGE_SANDBOX`) |
| `--backend` | `cli` | How Claude Code runs: `cli` or `sdk` (see [SDK backend](README.md#sdk-backend)) |
| `--system-prompt` | `claude_code` (SDK) | SDK backend: `claude_code` (Claude Code's own prompt, then a generic client prompt; default), or `client` (the client's only). A client that already sends Claude Code's official prompt uses that prompt once. The CLI backend always uses the client's |
| `--check` | | Check that the Claude CLI runs (in the sandbox, if enabled), print the result and exit |

### Environment Variables

Environment variables are used as fallbacks when flags are not provided.

| Variable | Default | Description |
|----------|---------|-------------|
| `CC_BRIDGE_PORT` | `8321` | Server port |
| `CC_BRIDGE_HOST` | `127.0.0.1` | Bind address |
| `CC_BRIDGE_API_KEY` | none | Same as `--api-key` |
| `CC_BRIDGE_ALLOW_UNAUTHENTICATED` | `false` | Same as `--allow-unauthenticated` |
| `CC_BRIDGE_MAX_CONCURRENCY` | `8` | Same as `--max-concurrency` |
| `CC_BRIDGE_MODEL_MODE` | `passthrough` | `passthrough` sends the exact model ID to the CLI; `alias` maps it to `fable`/`opus`/`sonnet`/`haiku` |
| `CC_BRIDGE_MODELS_TTL` | `10m` | How long the `/v1/models` list is cached |
| `CC_BRIDGE_QUEUE_TIMEOUT` | `60s` | Longest wait for a free CLI slot; then `529 overloaded_error` (clients retry) |
| `CC_BRIDGE_SILENCE_TIMEOUT` | `2m` | Longest a CLI may print nothing before its reply starts; then it is killed and the request gets `504 timeout_error` (`0`: no limit) |
| `CC_BRIDGE_SELFCHECK_INTERVAL` | `1h` | How often the self-check runs (`0`: only at startup); `/health` returns 503 while it fails |
| `CC_BRIDGE_CACHE_TTL` | `1h` | Prompt cache lifetime the CLI requests: `1h` (survives breaks up to an hour), `5m`, or `auto` (the CLI decides) |
| `CC_BRIDGE_CLI_ENV_KEEP` | none | Comma-separated variables passed to the CLI although the bridge normally removes them (`CLAUDE*`, `ANTHROPIC_*`, `CC_BRIDGE_*`), e.g. `ANTHROPIC_BASE_URL`. The bridge always sets `CLAUDE_CODE_ENTRYPOINT=claude-desktop`, as it does for the SDK backend; keeping this variable cannot change the identity |
| `CC_BRIDGE_SHUTDOWN_TIMEOUT` | `2m` | On stop or restart, how long running requests may finish |
| `CC_BRIDGE_PARK_MAX` | `8` | Most Claude CLI processes kept waiting between an agent's tool calls (see Tool Use); `0` turns this off and every step resumes the conversation from a session file. Each waiting CLI is one Claude CLI process (memory, no concurrency slot); when the limit is reached the oldest one is stopped |
| `CC_BRIDGE_PARK_TTL` | `10m` | How long a waiting CLI keeps waiting for the client's tool results before it is stopped (the next step then resumes from a session file) |
| `CC_BRIDGE_TRANSCRIPT_MAX` | `64` | Most Claude CLI transcripts kept for the next request of their conversation (see Extended thinking); `0` turns transcript reuse off and every request resumes from a session file written from its messages |
| `CC_BRIDGE_TRANSCRIPT_TTL` | `1h` | How long a kept transcript waits for the conversation's next request |
| `CC_BRIDGE_BACKEND` | `cli` | `cli`: run the Claude CLI; `sdk`: run Claude Code through the Claude Agent SDK. Both use the machine's Claude Code subscription login |
| `CC_BRIDGE_SYSTEM_PROMPT` | `claude_code` (SDK) | SDK backend: `claude_code` (Claude Code's own prompt, then the client's) or `client` (the client's only); the CLI backend always uses the client's. `ANTHROPIC_API_KEY` and `ANTHROPIC_AUTH_TOKEN` never reach a session; `CLAUDE_CODE_OAUTH_TOKEN` and `ANTHROPIC_BASE_URL` may pass through `CC_BRIDGE_CLI_ENV_KEEP` |
| `CC_BRIDGE_RESIDENT_MAX` | `16` | SDK backend: most Claude Code processes kept between user messages (`0`: off), about 200 MB of memory each |
| `CC_BRIDGE_RESIDENT_TTL` | `30m` | SDK backend: how long such a process waits for the next message |
| `CC_BRIDGE_SDK_HOST` | `sdk-host/host.mjs` | SDK backend: the host script, searched next to the binary, one directory above it and in the working directory |
| `CC_BRIDGE_NODE` | `node` | SDK backend: the Node executable (20 or later) |
| `CC_BRIDGE_TRACE` | `false` | Log each request's structure (hashes of system prompt, tools and messages, block types, and the headings of system prompt sections that changed; no content) to diagnose prompt cache misses |
| `CC_BRIDGE_SANDBOX` | `bwrap` on Linux, `off` elsewhere | `bwrap` (Linux, needs [bubblewrap](https://github.com/containers/bubblewrap), installed by `install.sh`): run each CLI process in a sandbox that shows it a neutral machine (working directory `/work`, home `/home/user`, its own `/tmp`, hostname `bridge`, no host processes; only the Claude login is shared). The environment details the CLI adds to every request then say nothing about the host. Platform, kernel version and the account email are still sent. The bridge refuses to start if the sandbox does not work; `off` runs the CLI directly |
| `CC_BRIDGE_DEBUG` | `false` | Enable debug logging |
| `CLAUDE_CLI_PATH` | `claude` on PATH, then `~/.local/bin/claude`, `~/.npm-global/bin/claude`, `~/.npm/bin/claude`, `/usr/local/bin/claude`, `/usr/bin/claude` | Path to the machine's Claude Code CLI; both backends run this one (never the SDK's bundled copy) |
| `CLAUDE_CLI_TIMEOUT` | none | CLI execution timeout (e.g., `30m`, `1h`), including time spent waiting for tool results. On the SDK backend it limits one reply turn only; a resident session waiting for the next message or for client tool results does not count |

### SDK backend (`--backend sdk`)

`--backend sdk` runs Claude Code through the official Claude Agent SDK instead of `claude -p`; the API is the same. Log in with the Claude Code CLI first (as above). Both backends use that subscription login from `~/.claude` (or `CLAUDE_CONFIG_DIR`) and identify Claude Code as Claude Desktop (`CLAUDE_CODE_ENTRYPOINT=claude-desktop`), as Cindy does. No Anthropic API key is used; if the Claude Code login is an API key rather than a subscription, the session is refused. Both backends run the machine's Claude Code CLI (`CLAUDE_CLI_PATH`, else `claude` on PATH, then `~/.local/bin/claude` and the other usual install directories — the same search Cindy does); the SDK's bundled CLI is never used.

- **System prompt:** by default Claude Code's own system prompt is kept and a generic client prompt is appended (`--system-prompt claude_code`); a client that already sends Claude Code's official prompt uses that prompt once, without a second copy. `--system-prompt client` gives the client's only, as the CLI backend always does.
- **Conversation:** the next user message goes to the same Claude Code process, as do tool results; an edited history or changed settings gets a new process (from the transcript).
- **Requirements:** Node 20+, `make sdk-host` (or `./install.sh --backend sdk`, which installs Node when needed and manages `sdk-host`) and, on Linux, bubblewrap (the SDK backend uses the same bwrap sandbox as the CLI backend: the SDK host and all its sessions share one neutral namespace — `/work`, `/home/user`, hostname `bridge`). `CC_BRIDGE_SANDBOX=off` is only for development without bubblewrap.
- **Subscription token:** a long-lived token from `claude setup-token` can be given instead of the config-dir login via `CC_BRIDGE_CLI_ENV_KEEP=CLAUDE_CODE_OAUTH_TOKEN`; `ANTHROPIC_BASE_URL` can be passed the same way to use another endpoint.

See the [SDK backend section](README.md#sdk-backend) for the full comparison.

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

If the CLI does not know an ID (for example a retired model such as `claude-3-5-haiku-20241022`), CC-Bridge retries once with the alias of the same family. A name that is not a Claude model ID but names a family (`opus-latest`) runs on that family. Any other name (e.g. `gpt-4o`) gets `404 not_found_error`, as the API answers it. Set `CC_BRIDGE_MODEL_MODE=alias` to map every name to a family alias, `sonnet` when it names none, as older versions did.

The `context-1m` beta (`anthropic-beta: context-1m-2025-08-07`) selects the model's 1M-context window, the CLI's `[1m]` model name. Your Claude Code login must have 1M context for that model.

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

Thinking blocks are only returned when the request sets `thinking` (`enabled` or `adaptive`); otherwise they are filtered out. A `budget_tokens` value is mapped to the CLI's effort level (< 4k → `low`, < 16k → `medium`, < 32k → `high`, < 64k → `xhigh`, otherwise `max`); `output_config.effort` takes precedence. `thinking.display` is passed to the CLI as `--thinking-display`: `"summarized"` returns the API's summary of the thinking in the `thinking` field, `"omitted"` or no `display` returns an empty `thinking` field and a valid `signature`. `"updates"` streams progress updates without text.

Earlier thinking reaches the model when the bridge can resume its own transcript of the conversation. The CLI keeps the thinking of a resumed conversation only after context it recorded itself, so the bridge keeps the CLI's transcript of each reply (`CC_BRIDGE_TRANSCRIPT_MAX`, `CC_BRIDGE_TRANSCRIPT_TTL`). When the next request's history is exactly the previous request's messages plus that reply, as Claude Code sends it, the bridge resumes that transcript (`mode=transcript` in the log). Otherwise (an edited history, a restarted bridge, another bridge behind a load balancer) it writes the history from the client's messages, and the earlier thinking is dropped. Reuse also keeps the prompt cache: a new turn writes a few hundred tokens to the cache instead of everything after the system prompt.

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
| `/v1/messages/count_tokens` | POST | Estimate the input tokens of a request, without a model call: about four characters a token for ASCII text, one per character otherwise, 1600 per image or document |
| `/v1/models` | GET | List the models your Claude Code login can use (`limit`, `after_id`, `before_id`) |
| `/v1/models/{model_id}` | GET | Get one model by ID or alias (e.g. `opus`, `haiku`) |
| `/models`, `/models/{model_id}` | GET | Same as above, without the `/v1` prefix |
| `/health` | GET | Health check: `OK`, or `503` while the latest self-check fails (no key needed) |
| `/stats` | GET | Usage since start: requests, token totals, cache hit ratio, per-model counts, slots in use and queued, latest self-check (needs the API key) |
| `/usage` | GET | Subscription usage of the bridge's Claude account: 5-hour and 7-day windows (percent used, reset time), per-model windows, extra usage, and recent rate-limit events. Asked from the CLI, no model call; cached for a minute (`?refresh=1` to bypass). Needs the API key |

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

**How it works:** your tools are given to Claude as real tools. The bridge serves them to the CLI through an in-process MCP server with their original names and schemas, so Claude calls them natively: parallel calls, a message before the calls, and tool results with images all work as with the API. When Claude calls one of your tools, the bridge stops the CLI and returns the `tool_use` blocks (with `stop_reason: "tool_use"`). Tools are never executed on the bridge machine: the CLI has no built-in tools, its permission request for the call is never granted, and the MCP server cannot run anything. Anthropic-defined tools such as `bash_20250124` or `text_editor_20250728` are offered with their standard schema.

Each request is sent to the CLI as a resumed conversation (the CLI's own transcript of the previous request, or a temporary Claude Code session file), so the model sees the real message structure, and the API's prompt cache reuses the previous turns: in a long agent session only the newest turn is processed again.

Two cases use the older emulation (tool definitions in the system prompt, JSON replies converted to `tool_use`): `tool_choice` `any` / `tool` (enforced with a JSON schema), and requests whose last message is an assistant prefill. Set `CC_BRIDGE_TOOL_MODE=emulate` to use emulation for all tool requests.

#### Web search

Requests with the web search server tool (`web_search_20250305` and later) are answered by letting the CLI search with its own WebSearch tool, which only talks to the API. The response has the usual `server_tool_use`, `web_search_tool_result` (title and URL of each result) and `text` blocks. `allowed_domains` / `blocked_domains` are passed on to the model; `max_uses`, `user_location` and citations are not supported. This is what Claude Code's WebSearch tool uses; WebFetch works without it (Claude Code fetches pages itself).

#### Using CC-Bridge as the backend of Claude Code

Claude Code on another machine can use CC-Bridge as its API:

```bash
export ANTHROPIC_BASE_URL=http://<bridge-host>:8321
export ANTHROPIC_AUTH_TOKEN=<bridge api key>
claude
```

Claude Code's tools (Bash, Read, Edit, Write, ...) run on the client machine, as with the real API, and deferred tools load through ToolSearch as usual. `system`-role messages that Claude Code sends inside `messages` are merged into the system prompt.

The Claude CLI on the bridge machine adds a few details about its own environment to every request (working directory, scratchpad, platform, and the bridge account's email address). CC-Bridge cannot remove them, so it tells the model that these describe the bridge host and must not be used or revealed; the client's own environment (from Claude Code's system prompt) applies. Treat the bridge account's email as visible to the model.

**Note:** Each request starts a CLI process (a second or two of overhead).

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

`make install-service` installs CC-Bridge as a systemd **user** service, so it runs as your user (whose Claude Code login it uses), starts again if it crashes, and survives reboots:

```bash
make install-service
```

It installs the binary to `~/.local/bin/ccbridge` and the unit `deploy/cc-bridge.service` to `~/.config/systemd/user/`. Settings live in `~/.config/cc-bridge/env`, which is created on first install with a random API key:

```bash
CC_BRIDGE_HOST=127.0.0.1      # 0.0.0.0 to accept connections from your network
CC_BRIDGE_PORT=8321
CC_BRIDGE_API_KEY=...
```

After editing it, run `systemctl --user restart cc-bridge`. Logs: `journalctl --user -u cc-bridge -f`. At startup the bridge checks that the Claude CLI is installed, supports the flags it needs and is logged in, and logs `Self-check OK` or `SELF-CHECK FAILED` with the reason. The check repeats every hour (`CC_BRIDGE_SELFCHECK_INTERVAL`), so a Claude Code update that breaks the bridge, or an expired login, shows up without a restart: `/health` then returns 503 and `/stats` shows the reason.

Every request is logged when it finishes, with its token usage:

```
Request ok: mode=native model=claude-opus-5-5 stream=true session=0f0d1c98 stop=tool_use in=2 cache_read=45120 cache_write=1530 out=210 dur=3.4s
```

`session` is the start of Claude Code's session ID, so the requests of one Claude Code session can be followed. `cache_read` growing turn by turn while `cache_write` stays small means the prompt cache is working. Totals are on `/stats`:

```bash
curl -s http://localhost:8321/stats -H "x-api-key: $KEY"
```

Remaining subscription quota (the same 5-hour and 7-day windows Claude shows):

```bash
curl -s http://localhost:8321/usage -H "x-api-key: $KEY"
```

When the account hits a limit, requests get `429 rate_limit_error` with a `Retry-After` header (seconds until the window resets) instead of an error that clients would retry at once. A prompt that is too long gets `400 invalid_request_error`, so Claude Code compacts the conversation.

Restarting the service (`systemctl --user restart cc-bridge`) lets running requests finish first (up to `CC_BRIDGE_SHUTDOWN_TIMEOUT`, 2 minutes); new connections are refused meanwhile and retried by the clients.

When all `--max-concurrency` CLI slots stay busy for `CC_BRIDGE_QUEUE_TIMEOUT` (60s), further requests get `529 overloaded_error`, which Claude Code and the SDKs retry automatically.

The CLI runs in the empty directory `$TMPDIR/ccbridge-<uid>/work` (a fixed path, so restarts keep the prompt cache). Per-request session files and the kept CLI transcripts live in `$TMPDIR/ccbridge-<uid>/<pid>-*` and are removed on exit; those of a process that was killed are removed at the next start.

User services normally run only while you are logged in. To start the bridge at boot:

```bash
loginctl enable-linger $USER
```

To update, pull and run `make install-service` again.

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
