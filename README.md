# CC Bridge

<p align="center">
  <img src="assets/icon.webp" width="128" height="128" alt="CC Bridge Icon">
</p>

<h2 align="center">
Local Claude Code CLI bridge
</h2>

<p align="center">
  <a href="https://github.com/ranaroussi/cc-bridge/blob/main/LICENSE"><img alt="MIT License" src="https://img.shields.io/badge/License-MIT-28a745" style="max-width: 100%;"></a>
  <a href="http://x.com/intent/follow?screen_name=aroussi" rel="nofollow"><img alt="Follow on 𝕏" src="https://img.shields.io/badge/Follow-%F0%9D%95%8F/@aroussi-1c9bf0" style="max-width: 100%;"></a>
  <a href="https://github.com/ranaroussi/cc-bridge"><img alt="Star this repo" src="https://img.shields.io/github/stars/ranaroussi/cc-bridge.svg?style=social&amp;label=Star%20this%20repo&amp;maxAge=60" style="max-width: 100%;"></a>
</p>

<p align="center"><strong>An experiment that uses Claude Code CLI (`claude -p`) and returns the output in Antropic API compatible format</strong></p>

> [!CAUTION]
> ## Experimental - use at your own risk
>
> **CC Bridge is a personal exploration project.** It is an unofficial wrapper around the **Claude Code CLI** intended for local experimentation, developer ergonomics, and integration testing.
>
> - This project is **not affiliated with, endorsed by, or sponsored by Anthropic**.
> - Anthropic’s terms, policies, and product behavior can change - you are responsible for ensuring your usage complies with the applicable terms and policies.
> - If you need stable, supported programmatic access, use the official Anthropic API and credentials.
>
> See [USERGUIDE.md](USERGUIDE.md) for complete setup and usage instructions.

---

## Why this exists

I wanted a tiny sandbox to explore:

- Using `claude -p` in automated developer workflows (pipes, scripts, CI-style steps)
- Request/response shaping, streaming output, and robustness
- Logging, retries, timeouts, and failure modes
- How various developer tools behave when pointed at a local endpoint

This repo is best thought of as **a fun experiment / prototype** - not a recommended integration pattern, and not a production system.

---


## The Drama That Started It All

<p align="center">
  <img src="assets/tweet.webp" alt="The tweet that started it all" width="500"/>
</p>

One fateful day, developers everywhere woke up to find their OAuth tokens had been... *grounded*.

```
LLM request rejected: This credential is only authorized for use with
Claude Code and cannot be used for other API requests.
```

The internet panicked. Coffee was spilled. Slack channels burned. Someone probably flipped a table.

So I did what any reasonable developer would do: **I asked Claude to hack itself.**

And it worked. From the ashes of broken OAuth tokens rose **CC-Bridge** — a scrappy little Go server that said:

> "Fine. You want me to use Claude Code? I'll use Claude Code. *Maliciously compliantly.*"

**CC-Bridge solves this** by wrapping the official Claude CLI:

```typescript
// Before (direct Anthropic API - OAuth broken):
const client = new Anthropic({
  apiKey: "sk-ant-oat01-...",  // OAuth token - REJECTED 💀
  baseURL: "https://api.anthropic.com"
});

// After (CC-Bridge - the smooth operator):
const client = new Anthropic({
  apiKey: "dummy",                     // Put whatever you want here, we don't care
  baseURL: "http://localhost:8321"     // Point to CC-Bridge
});

// Zero code changes needed! Your app doesn't even know the difference:
await client.messages.create({ model, messages, ... });  // Just works™
```

---

## Features

What does this little bridge do? *Everything.*

- **100% Anthropic API compatible** - Your existing code doesn't need to change a single character
- **Streaming support** - Full SSE streaming, tokens arriving faster than you can read them
- **All models** - Opus (for when you need big brain), Sonnet (the daily driver), Haiku (speed demon)
- **Tool use** - Full tool use cycle with emulation that *actually works*
- **Vision & PDFs** - Send images and documents, Claude sees all
- **System prompts** - Full support, whisper sweet instructions to your AI
- **Graceful shutdown** - Handles SIGTERM like a responsible adult

---

## Prerequisites

> **Important:** Claude Code CLI must be installed and authenticated before using CC-Bridge.

### 1. Install Claude Code CLI

```bash
curl -fsSL https://claude.ai/install.sh | bash
claude --version
```

Keep the CLI up to date: CC-Bridge relies on recent flags such as `--include-partial-messages`, `--input-format stream-json`, `--safe-mode` and `--effort`.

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

## Installation

### Linux: one-line install (recommended)

```bash
# with an anonymous Cloudflare quick tunnel (temporary public URL, for testing):
curl -fsSL https://raw.githubusercontent.com/joe-alphafox/cc-bridge/main/install.sh | bash
# with a fixed public HTTPS URL on your Cloudflare domain:
curl -fsSL https://raw.githubusercontent.com/joe-alphafox/cc-bridge/main/install.sh | bash -s -- --tunnel bridge.example.com
```

The installer sets up everything as a systemd user service, with the CLI sandbox on, and ends by printing the local, LAN and tunnel URLs and the API key:

1. installs missing system packages (`bubblewrap`, `git`, `curl`, `tar`, `ca-certificates`; asks for `sudo`) and checks that bubblewrap can create its sandbox
2. clones this repository to `~/.local/share/cc-bridge/src` (or builds the checkout it is run from: `./install.sh`)
3. downloads the Go version from `go.mod` to `~/.local/share/cc-bridge/go` if none is installed (checksum verified)
4. builds CC-Bridge and checks that the new binary runs the Claude CLI in the sandbox before replacing anything
5. installs the Claude Code CLI with the official installer if missing, and starts `claude auth login` when it is logged out
6. installs `~/.local/bin/ccbridge` (the previous one is kept as `ccbridge.prev`), creates `~/.config/cc-bridge/env` (listening on `0.0.0.0` with a random API key), installs the service unit, enables start at boot (`loginctl enable-linger`), restarts the service and waits for `/health`
7. Cloudflare Tunnel, as a second user service (`cc-bridge-tunnel`), installing `cloudflared` if needed:
   - `--tunnel quick` (the default): an anonymous `trycloudflare.com` URL, no Cloudflare account needed. Cloudflare documents quick tunnels as for testing: **Server-Sent Events are not supported, so streaming requests (Claude Code, most agents) may break**, no uptime guarantee, at most 200 in-flight requests, and a new URL whenever the tunnel restarts (`cc-bridge-url` prints the current one; running the installer again keeps a running quick tunnel). Cloudflare also rate-limits new quick tunnels (HTTP 429); the service then retries every minute.
   - `--tunnel bridge.example.com`: a named tunnel with a fixed URL on a domain in your Cloudflare account, with streaming. The first run opens the cloudflared authorization (a link to open in any browser; pick the domain). The tunnel (`--tunnel-name`, default `cc-bridge`) and the DNS record are created, or reused when they exist; an existing DNS record of another kind is never overwritten.
   - `--tunnel bridge.example.com --tunnel-token-file FILE`: a tunnel that already exists in Cloudflare (created in the dashboard, or by `deploy/deploy-fleet.py` below), run with its token: no Cloudflare login on this machine, and the machine can only run that tunnel. Its route (hostname to `http://localhost:8321`) is set in Cloudflare.
   - `--tunnel none`: no tunnel (removes one this script set up).

   Without `--tunnel`, the previous choice (`CC_BRIDGE_TUNNEL` in the env file) or an existing tunnel service is kept; otherwise it is `quick`.

   With a tunnel the bridge is public: the API key is always required (one is added if missing). Consider [Cloudflare Access](https://developers.cloudflare.com/cloudflare-one/applications/) in front of it as well.

Run it again to upgrade. Other options: `--host ADDR` and `--port N` (written to the env file), `--ref BRANCH`, `--backend sdk` (install the SDK backend and its `sdk-host`), `--no-service` (binary only; not with `--backend sdk`), `--skip-packages`, `--no-login`, `--prefix DIR`; see `./install.sh --help`. With `--backend sdk`, the installer downloads a checksum-verified Node 22.22.1 when Node 20+ is missing (override with `CC_BRIDGE_NODE_VERSION`), runs `npm ci` for `sdk-host` under `~/.local/share/cc-bridge/sdk-host`, and writes `CC_BRIDGE_BACKEND`, `CC_BRIDGE_SDK_HOST` and `CC_BRIDGE_NODE` to `~/.config/cc-bridge/env`.

### Linux: many machines, one subdomain each

`deploy/deploy-fleet.py` installs CC-Bridge on several machines over ssh and gives each its own tunnel and fixed URL: `t1.example.com`, `t2.example.com`, ... It runs from any machine with Python 3 and ssh (your laptop, or one of the servers).

1. Create a Cloudflare API token (dashboard: My Profile → API Tokens → Create Token → Custom token) with:
   - **Account** · Cloudflare Tunnel · Edit
   - **Zone** · DNS · Edit
   - **Zone** · Zone · Read

   Limit the zone permissions to your domain. Save the token on the machine that runs the script:
   ```bash
   install -m 600 /dev/null ~/.config/cc-bridge/cf-api-token && nano ~/.config/cc-bridge/cf-api-token
   ```
2. List the machines, one per line: the name (which becomes the subdomain) and the ssh target. ssh must log in without a password (key or agent). The installer needs `sudo` without a password for missing packages; with `--skip-packages` it only checks that bubblewrap, git, curl and tar are installed. The Claude CLI must already be logged in on each machine.
   ```
   # hosts.txt
   t1  ubuntu@10.0.0.11
   t2  gpu-box-2        # an alias from ~/.ssh/config works too
   ```
3. Run it, first as a dry run:
   ```bash
   deploy/deploy-fleet.py --domain example.com --hosts hosts.txt --dry-run
   deploy/deploy-fleet.py --domain example.com --hosts hosts.txt
   ```

For each machine it:
- creates (or reuses) the tunnel `cc-bridge-t1`, its route `t1.example.com → http://localhost:8321` and the DNS record;
- copies that tunnel's token to the machine and runs `install.sh --tunnel t1.example.com --tunnel-token-file …` there;
- checks `https://t1.example.com/health`, and that requests without the API key get 401.

Machines run in parallel (`--jobs`, default 5). URLs and API keys are written to `fleet-out/results.tsv` and logs to `fleet-out/NAME.log`; only you can read them.

Run it again to upgrade all machines (or `--only t3,t7`). `--verify-only` repeats the checks, and `--remove --only t9` stops t9's tunnel and deletes its DNS record and tunnel; add `--dry-run` to see either first. An existing DNS record that is not the machine's tunnel is never changed. The Cloudflare API token never leaves the machine running the script; each machine only holds its own tunnel's token. See `deploy/deploy-fleet.py --help` for all options.

### Option 1: macOS Menu Bar App (Recommended for macOS)

Download the latest DMG from [Releases](https://github.com/ranaroussi/cc-bridge/releases):

1. Download `CC-Bridge.dmg`
2. Open the DMG and drag CC Bridge to Applications
3. Launch CC Bridge from Applications
4. The server starts automatically in the menu bar (port 8321)

The app is **signed and notarized** by Apple, so it runs without security warnings. Auto-updates are built-in via Sparkle.

### Option 2: Pre-built Binaries

Download binaries for your platform from [Releases](https://github.com/ranaroussi/cc-bridge/releases):

| Platform | Architecture | File |
|----------|--------------|------|
| macOS | Intel (x64) | `ccbridge-darwin-amd64` |
| macOS | Apple Silicon | `ccbridge-darwin-arm64` |
| Linux | x64 | `ccbridge-linux-amd64` |
| Linux | ARM64 | `ccbridge-linux-arm64` |
| Windows | x64 | `ccbridge-windows-amd64.exe` |

```bash
# Example: macOS Apple Silicon
curl -L -o ccbridge https://github.com/ranaroussi/cc-bridge/releases/latest/download/ccbridge-darwin-arm64
chmod +x ccbridge
./ccbridge
```

### Option 3: Build from Source

```bash
# Clone
git clone https://github.com/ranaroussi/cc-bridge.git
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
    "model": "claude-sonnet-5-5",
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
  model: 'claude-sonnet-5-5',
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
    model="claude-sonnet-5-5",
    max_tokens=1024,
    messages=[{"role": "user", "content": "Hello!"}]
)
```

---

## How It Works

The secret sauce? We're just a very polite middleman.

```
Your App (Anthropic SDK)
    │
    │  "Hey Anthropic, here's my request!"
    ↓
CC-Bridge (Go HTTP Server)
    │
    │  "Interesting... let me rephrase that for you"
    ↓  spawn("claude", ["-p", ...])
Claude CLI (Official, Blessed, Allowed™)
    │
    │  "One moment please..."
    ↓
Anthropic API
    │
    │  "Here's your response!"
    ↓
    🎉 Works perfectly
```

**Key insight:** We're not fighting OAuth — we're letting the official CLI do what it's allowed to do.

---

## Configuration

### Command-Line Flags

```bash
./build/ccbridge --port 9000 --host 127.0.0.1
```

| Flag | Default | Description |
|------|---------|-------------|
| `--port` | `8321` | Server port |
| `--host` | `127.0.0.1` | Bind address (non-loopback requires `--api-key`) |
| `--api-key` | none | Require this key in `x-api-key` or `Authorization: Bearer` |
| `--allow-unauthenticated` | `false` | Allow a non-loopback `--host` without a key |
| `--max-concurrency` | `8` | Maximum concurrent Claude CLI processes |
| `--sandbox` | `bwrap` on Linux, `off` elsewhere | CLI sandbox: `bwrap` or `off` (see `CC_BRIDGE_SANDBOX`) |
| `--backend` | `cli` | How Claude Code runs: `cli` (the Claude CLI) or `sdk` (the Claude Agent SDK); both use the machine's Claude Code subscription login and identify as Claude Desktop (see [SDK backend](#sdk-backend)) |
| `--system-prompt` | `claude_code` (SDK) | SDK backend: `claude_code` keeps Claude Code's own system prompt and appends a generic client prompt; when the client already sends Claude Code's official prompt, it uses that prompt once. `client` gives the client's only. The CLI backend always uses the client's |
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
| `CC_BRIDGE_MODEL_MODE` | `passthrough` | `passthrough` (exact model IDs, alias fallback) or `alias` |
| `CC_BRIDGE_TOOL_MODE` | `native` | `native` (client tools as real tools) or `emulate` (prompt-based tool emulation for every request) |
| `CC_BRIDGE_MODELS_TTL` | `10m` | Cache lifetime of the `/v1/models` list |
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
| `CC_BRIDGE_TRACE` | `false` | Log each request's structure (hashes of system prompt, tools and messages, block types, the headings of system prompt sections that changed, the request's top-level fields, where the client put `cache_control`, a hash and length per block of the last message, and whether the bridge added its cache breakpoint; no content) to diagnose prompt cache misses |
| `CC_BRIDGE_BACKEND` | `cli` | `cli`: run the Claude CLI; `sdk`: run Claude Code through the Claude Agent SDK. Both use the machine's Claude Code subscription login |
| `CC_BRIDGE_SYSTEM_PROMPT` | `claude_code` (SDK) | SDK backend: `claude_code` (Claude Code's own prompt, then the client's) or `client` (the client's only); the CLI backend always uses the client's. `ANTHROPIC_API_KEY` and `ANTHROPIC_AUTH_TOKEN` never reach a session; `CLAUDE_CODE_OAUTH_TOKEN` and `ANTHROPIC_BASE_URL` may pass through `CC_BRIDGE_CLI_ENV_KEEP` |
| `CC_BRIDGE_RESIDENT_MAX` | `16` | SDK backend: most Claude Code processes kept between user messages (`0`: off), about 200 MB of memory each |
| `CC_BRIDGE_RESIDENT_TTL` | `30m` | SDK backend: how long such a process waits for the next message |
| `CC_BRIDGE_SDK_HOST` | `sdk-host/host.mjs` | SDK backend: the host script, searched next to the binary, one directory above it and in the working directory |
| `CC_BRIDGE_NODE` | `node` | SDK backend: the Node executable (20 or later) |
| `CC_BRIDGE_SANDBOX` | `bwrap` on Linux, `off` elsewhere | `bwrap` (Linux, needs [bubblewrap](https://github.com/containers/bubblewrap), installed by `install.sh`): run each CLI process in a sandbox that shows it a neutral machine (working directory `/work`, home `/home/user`, its own `/tmp`, hostname `bridge`, no host processes; only the Claude login is shared). The environment details the CLI adds to every request then say nothing about the host. Platform, kernel version and the account email are still sent. The bridge refuses to start if the sandbox does not work; `off` runs the CLI directly |
| `CC_BRIDGE_DEBUG` | `false` | Enable debug logging |
| `CLAUDE_CLI_PATH` | `claude` on PATH, then `~/.local/bin/claude`, `~/.npm-global/bin/claude`, `~/.npm/bin/claude`, `/usr/local/bin/claude`, `/usr/bin/claude` | Path to the machine's Claude Code CLI; both backends run this one (never the SDK's bundled copy) |
| `CLAUDE_CLI_TIMEOUT` | none | CLI execution timeout (e.g., `30m`, `1h`), including time spent waiting for tool results. On the SDK backend it limits one reply turn only; a resident session waiting for the next message or for client tool results does not count |

---

### SDK backend

By default the bridge runs the Claude CLI. With `--backend sdk` it runs Claude Code through the official [Claude Agent SDK](https://code.claude.com/docs/en/agent-sdk/overview) instead, with the same Claude Code subscription login and the same API for clients.

```bash
make build sdk-host        # install the Agent SDK and its Node dependencies (Node 20+)
./build/ccbridge --backend sdk

# or install it as a systemd user service (with Node and sdk-host managed by the installer)
./install.sh --backend sdk --tunnel none
```

Log in with the Claude Code CLI first (`claude auth login`, as `install.sh` does). Both backends use that login from `~/.claude` (or `CLAUDE_CONFIG_DIR`) and identify Claude Code as Claude Desktop (`CLAUDE_CODE_ENTRYPOINT=claude-desktop`), as Cindy does. Both run the machine's Claude Code CLI — `CLAUDE_CLI_PATH` when set, else `claude` on PATH, then `~/.local/bin/claude`, `~/.npm-global/bin/claude`, `~/.npm/bin/claude`, `/usr/local/bin/claude`, `/usr/bin/claude` (the same search Cindy does on Linux). The SDK backend never falls back to the Claude Code copy bundled with the Agent SDK, so the bridge and Cindy run the same CLI version on a machine. No API key is read or passed: `ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN` and the other non-subscription credentials (API-key helpers, Bedrock/Vertex/Foundry) are stripped even when named in `CC_BRIDGE_CLI_ENV_KEEP`. If the machine's Claude Code login is an API key rather than a subscription, the SDK session is stopped (its init line reports an API-key `apiKeySource`) instead of running as Claude Desktop. A long-lived subscription token from `claude setup-token` can be used instead, through `CC_BRIDGE_CLI_ENV_KEEP=CLAUDE_CODE_OAUTH_TOKEN` (and `ANTHROPIC_BASE_URL` may be passed the same way to use another endpoint).

| | `cli` | `sdk` |
|---|---|---|
| Billing | the machine's Claude subscription login | the same login |
| Identity | Claude Desktop (`CLAUDE_CODE_ENTRYPOINT=claude-desktop`) | Claude Desktop (`CLAUDE_CODE_ENTRYPOINT=claude-desktop`) |
| Tool calls between turns | the same process | the same process |
| Next message of a conversation | a new process resumes the transcript | the same process continues |
| System prompt | the client's | Claude Code's own, then a generic client prompt (a client that already sends Claude Code's official prompt is used once); `--system-prompt client` gives the client's only |
| Sandbox on Linux | yes | yes (the SDK host and all its sessions run in one bwrap sandbox) |
| `/usage` | the subscription's usage windows | the subscription's usage windows |

A conversation continues in its process only when the request's history is exactly what that process holds and the system prompt, tools, `max_tokens` and effort are the same. Edited conversations and changed settings get a new process, so a client never sees another history than the one it sent. The machine's Claude Code settings and `CLAUDE.md` files are not used (`settingSources` is off). The memory section of Claude Code's prompt is left out, because it would have the model write files to the bridge machine's paths with the client's tools.

Both backends run in bubblewrap on Linux (`CC_BRIDGE_SANDBOX=bwrap`, the default): the CLI backend sandboxes each `claude` process, while the SDK backend sandboxes the SDK host (Node) and every Claude Code session it starts (one namespace). In both, Claude Code sees a neutral machine (`/work`, `/home/user`, hostname `bridge`, its own `/tmp`), only the Claude login and the bridge's transcript directory are shared, and host paths, home and hostname do not reach the prompt. The SDK host is started with node (`/opt/node`), the read-only sdk-host directory (`/sdk-host`) and the machine CLI (`/opt/claude/claude`) mounted; its sessions inherit the namespace. `CC_BRIDGE_SANDBOX=off` exists only for development machines without bubblewrap (e.g. macOS). Cindy does not sandbox Claude Code — it runs the machine's CLI as the user and relies on Claude Code's permission modes and its `canUseTool` approvals — but the bridge is an API relay on a shared host, so it keeps the sandbox.

## Project Structure

```
cc-bridge/
├── src/                   # Go HTTP server source
│   ├── main.go            # HTTP server entry point
│   ├── handler.go         # Request handlers
│   ├── types.go           # Type definitions
│   ├── cli.go             # CLI flags, model/effort mapping, process handling
│   ├── session.go         # API messages → resumed Claude Code session (native mode)
│   ├── mcp.go             # Client tools served to the CLI as an in-process MCP server
│   ├── sdkhost.go         # SDK backend: the Agent SDK host process
│   ├── resident.go        # SDK backend: processes kept between user messages
│   ├── websearch.go       # Web search server tool via the CLI's WebSearch
│   ├── selfcheck.go       # Startup check of the CLI
│   ├── content.go         # Legacy mode: API messages → one stream-json user turn
│   ├── relay.go           # CLI stream events → API events / responses
│   ├── streaming.go       # SSE output and (legacy) tool-call stream gating
│   ├── tools.go           # Legacy tool use emulation
│   ├── testdata/          # Fake CLI + captured CLI output for unit tests
│   └── *_test.go          # Tests
├── sdk-host/              # SDK backend: Node script running the Claude Agent SDK
├── deploy/cc-bridge.service  # systemd user service (make install-service)
├── deploy/deploy-fleet.py # install on many machines over ssh, one Cloudflare tunnel + subdomain each
├── app/macos/             # macOS menu bar app (Swift)
│   ├── Sources/           # Swift source files
│   ├── Package.swift      # Swift package manifest
│   └── create-app-bundle.sh  # App bundle creation script
├── build/                 # Compiled binaries (gitignored)
├── appcast.xml            # Sparkle auto-update feed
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

# SDK backend: the real SDK against a local stand-in for the API (no account, no cost)
make sdk-host test-sdk
```

---

## API Compatibility

### Parity Summary

| Category | Parity | Notes |
|----------|--------|-------|
| **SDK Compatibility** | 100% | All parameters accepted, code runs without changes |
| **Content Types** | 100% | text, image, document, tool_use, tool_result |
| **Tools & Structured Output** | 100% | Full tool use cycle, JSON schema |
| **Streaming** | 100% | All 6 SSE event types |
| **Sampling Parameters** | 0% | CLI limitation (see below) |

### 100% Supported Features

| Feature | Status | Notes |
|---------|--------|-------|
| Non-streaming | ✅ | Full support |
| Streaming (SSE) | ✅ | All events: message_start, content_block_*, message_delta, message_stop |
| Streaming latency | ✅ | Real token-by-token streaming (`--include-partial-messages`) |
| System prompts | ✅ | Replaces Claude Code's own prompt (sent in the CLI's initialize request, any size); string or text-block array |
| Vision (images) | ✅ | Base64 and URL, sent to the CLI as native image blocks |
| Documents (PDF) | ✅ | Base64 and URL, sent as native document blocks |
| Tool use | ✅ | Full cycle: definitions → tool_use → tool_result (native tool calls, never executed on the bridge) |
| Tool choice | ✅ | `auto`, `none`; `any` / `tool` via emulation with JSON schema enforcement |
| Web search (`web_search_*`) | ✅ | Run by the CLI's WebSearch; returns `server_tool_use` + `web_search_tool_result` + text |
| Structured output | ✅ | `output_config.format` / `output_format` via the CLI's JSON schema support |
| Extended thinking | ✅ | Real thinking blocks (text is omitted by the CLI); effort via `--effort` |
| `max_tokens` | ✅ | Enforced, returns `stop_reason: "max_tokens"` |
| All models | ✅ | Exact model IDs passed through, alias fallback for retired IDs |
| Models API | ✅ | `GET /v1/models` and `/v1/models/{id}`: the models your login can pick, from the CLI |

### CLI Limitation: Sampling Parameters

The Claude CLI **does not expose flags** for these parameters. CC-Bridge accepts them for SDK compatibility, but they have no effect:

| Parameter | Status | Why |
|-----------|--------|-----|
| `temperature` | ⚠️ Accepted, ignored | No `--temperature` flag exists |
| `top_p` | ⚠️ Accepted, ignored | No `--top-p` flag exists |
| `top_k` | ⚠️ Accepted, ignored | No `--top-k` flag exists |
| `stop_sequences` | ⚠️ Accepted, ignored | No `--stop-sequences` flag exists |

**This is a CLI limitation, not a CC-Bridge limitation.** Claude uses its default sampling behavior. For most use cases, this works fine. If you need precise control over sampling, you'll need direct API access.

### Beta Features

| Feature | Status | Notes |
|---------|--------|-------|
| `bash_20250124` | ✅ | Offered with its standard schema, returned to the client as `tool_use`; never run on the bridge |
| `text_editor_20250124` / `_20250728` | ✅ | Offered with its standard schema, returned to the client as `tool_use`; never run on the bridge |
| Computer use (mouse/keyboard) | ❌ | Requires `anthropic-beta` header |
| Prompt caching | ⚠️ Automatic | `cache_control` is ignored, but the CLI caches the system prompt, tools and earlier turns (1 h) |
| Batch API | ❌ | Different endpoint (`/v1/messages/batches`) |

### Not Available (Requires Direct API)

| Feature | Status | Reason |
|---------|--------|--------|
| Thinking text | ⚠️ With `display` | Empty unless the request sets `thinking.display: "summarized"` |
| Beta headers | ⚠️ `context-1m` only | `context-1m` selects the CLI's `[1m]` model; the CLI blocks other custom `anthropic-beta` headers |

---

## CLI Optimizations

CC-Bridge uses these CLI flags for optimal performance:

| Flag | Purpose |
|------|---------|
| `--resume <transcript>` | The conversation so far is the CLI's own transcript of the previous request, or a temporary session file written from the messages: native multi-turn history, earlier thinking kept (transcripts only), prompt cache reuse across turns |
| `--input-format stream-json --await-initialize` | Like the Agent SDK: an initialize request (your system prompt and JSON schema) and then your new message on stdin, followed by control messages |
| `--output-format stream-json --include-partial-messages` | Raw API stream events, relayed as they arrive |
| `--name cc-bridge` | No extra model request to name the session |
| `--tools ""` + `--mcp-config` (SDK server) | No built-in tools; your tools are served by the bridge itself and never run on the bridge machine |
| `--setting-sources "" --strict-mcp-config --disable-slash-commands` (+ `--safe-mode` without tools) | Your CLAUDE.md, hooks, plugins, skills and MCP servers stay out of requests |
| `--permission-mode dontAsk`, or `--permission-prompt-tool stdio` with tools | Nothing is ever allowed to run; tool calls go back to the client |
| `--no-session-persistence` | Only with `CC_BRIDGE_TRANSCRIPT_MAX=0`: no transcript is written |

The CLI runs in an empty temporary directory, is stopped as soon as the model's message is complete (or the client disconnects), and at most `--max-concurrency` CLI processes run at once.

---

## Limitations

Nothing's perfect (except maybe Claude). Here's the fine print:

1. **Process overhead** - a second or so of latency per request from CLI startup (a small price for freedom)
2. **Single-user** - No multi-tenant support (it's a bridge, not a highway)
3. **Transcripts per process** - the CLI's transcript of a reply is kept in memory of one bridge process; after a restart, or behind a load balancer, the next request resumes from its messages and loses earlier thinking
4. **Sampling parameters ignored** - Temperature, top_p, top_k use Claude defaults (the CLI doesn't expose these knobs)

---

## Structured Output

CC-Bridge supports structured output through the CLI's JSON schema support (the same as its `--json-schema` flag):

```python
message = client.messages.create(
    model="claude-sonnet-5-5",
    max_tokens=1024,
    messages=[{"role": "user", "content": "Extract the name and email"}],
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
```

---

## Extended Thinking

Thinking blocks are returned only when the request enables `thinking`; `budget_tokens` (or `output_config.effort`) sets the CLI's `--effort` level:

```python
message = client.messages.create(
    model="claude-sonnet-5-5",
    max_tokens=8000,
    messages=[{"role": "user", "content": "What is 127 * 43?"}],
    thinking={"type": "enabled", "budget_tokens": 5000, "display": "summarized"}   # → --effort medium --thinking-display summarized
)

# content may include a thinking block before the answer:
# content[0].type == "thinking"   (summarized thinking text, signature present)
# content[-1].type == "text"
```

With `display: "summarized"` the thinking block carries the API's summary of the thinking, as the Messages API returns it. Without it (or with `"omitted"`), `thinking` is empty and only the signature is returned. Earlier thinking reaches the model on the next turn when the bridge resumes its own transcript of the conversation (see the User Guide). The model decides whether to think at all at lower effort levels.

---

## Tool Use

Your client code works exactly as it would with the real API:

```python
# This works with CC-Bridge!
message = client.messages.create(
    model="claude-sonnet-5-5",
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

**How it works:** the bridge serves your tools to the CLI through an in-process MCP server, with their original names and schemas, so Claude calls them natively (parallel calls included). When Claude calls one, the bridge returns the `tool_use` blocks; the call is never executed on the bridge machine. The CLI is kept waiting for the results: when your next request sends them for the same conversation, they become the tools' output and the CLI continues the same turn, exactly as Claude Code runs its own tools (`CC_BRIDGE_PARK_MAX`, `CC_BRIDGE_PARK_TTL`). Otherwise (edited history, a restart, a long pause) the conversation is passed as a resumed Claude Code session, so tool calls and results keep their real structure and earlier turns come from the prompt cache. Forced `tool_choice` (`any` / `tool`) and assistant prefill fall back to prompt-based emulation.

This also makes CC-Bridge usable as the API behind Claude Code on another machine (`ANTHROPIC_BASE_URL` + `ANTHROPIC_AUTH_TOKEN`), including ToolSearch-loaded tools and WebSearch.

---

## Documentation

- [User Guide](USERGUIDE.md) - Complete setup and usage instructions
- [Development Guide](CLAUDE.md) - For contributors

---

## License

MIT License - see [LICENSE](LICENSE) for details.

---

## Disclaimer

This project is not affiliated with, endorsed by, or sponsored by Anthropic. We're just some developers who needed their OAuth tokens to work again and found a creative solution.

Use at your own risk and ensure compliance with all applicable terms of service. We built this bridge, but you're the one crossing it.

---

*Built with ☕ and mild frustration. May your tokens flow freely.* ✨
