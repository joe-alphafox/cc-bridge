# CLAUDE.md - CC-Bridge Development Guide

## Project Overview

**CC-Bridge** is a small Go HTTP server that exposes an Anthropic Messages API (`POST /v1/messages`) and answers each request by running the official Claude Code CLI in print mode (`claude -p`). The CLI handles authentication.

## Quick Start

Prerequisites: an authenticated, up-to-date Claude Code CLI (`curl -fsSL https://claude.ai/install.sh | bash`, then `claude`) and Go 1.25+.

```bash
make build                         # → build/ccbridge
./build/ccbridge                   # 127.0.0.1:8321
CC_BRIDGE_DEBUG=true ./build/ccbridge

curl http://localhost:8321/v1/messages \
  -H "Content-Type: application/json" \
  -d '{"model":"claude-haiku-5-5","max_tokens":256,"messages":[{"role":"user","content":"Hello"}]}'
```

## Architecture

```
Client (Anthropic SDK)
  ↓ POST /v1/messages
handler.go    validate → build stdin turn → pick model/effort/schema → run CLI
  ↓ one JSON line on stdin (--input-format stream-json)
claude -p     isolated, no tools, stream-json output with partial messages
  ↓ stream_event lines (raw Messages API events), assistant/user/result lines
relay.go      filter + renumber blocks → eventSink (SSE live, or collector)
```

One request = one CLI process = one assistant message. The bridge stops the CLI as soon as the first API call's message ends (the CLI would otherwise auto-continue after `max_tokens`, or take extra turns).

### Files

| File | Purpose |
|------|---------|
| `src/main.go` | Flags/env, bind-address safety check, server setup |
| `src/handler.go` | `/v1/messages`, auth, concurrency limit, `run`/`runOnce` driver loop |
| `src/cli.go` | CLI arguments, model and effort resolution, process lifecycle, error mapping |
| `src/content.go` | API messages → content blocks of a single user turn (multi-turn becomes a transcript; images/PDFs stay native blocks) |
| `src/relay.go` | Relays upstream stream events; `collector` builds a full response; `emitFullMessage` replays one as SSE |
| `src/streaming.go` | `sseSink` (lazy headers, so pre-output errors are normal HTTP errors) and `toolStreamer` |
| `src/tools.go` | Tool-use emulation prompt, tool-call parsing, IDs |
| `src/models.go` | `/v1/models` from the CLI's `initialize` control response (cached, paginated) |
| `src/types.go` | Request/response types |

### Key behaviours

- **CLI flags** (`buildCLIArgs`): `--input-format stream-json --output-format stream-json --verbose --include-partial-messages --system-prompt <client system> --tools "" --setting-sources "" --strict-mcp-config --disable-slash-commands --safe-mode --no-session-persistence --permission-mode dontAsk`, plus `--effort` and `--json-schema` when needed. `max_tokens` is passed as `CLAUDE_CODE_MAX_OUTPUT_TOKENS`. The process runs in an empty temp dir. Never add `--dangerously-skip-permissions` or real tools: client tools must never run on the bridge machine. Do not use `--bare`: it ignores OAuth logins.
- **Models** (`resolveModel`): exact `claude-*` IDs pass through; on a 404 `not_found_error` before any output, retry once with the family alias (`fable`/`opus`/`sonnet`/`haiku`). `CC_BRIDGE_MODEL_MODE=alias` restores old alias-only mapping.
- **Thinking**: `thinking.budget_tokens` / `output_config.effort` → `--effort`. Thinking blocks are forwarded only if the client enabled thinking. The CLI omits thinking text (empty `thinking`, real `signature`).
- **Structured output** (`schemaMode`): the CLI implements `--json-schema` with an internal `StructuredOutput` tool. The relay turns that tool call into a text block, buffers per attempt, and commits once the CLI's `tool_result` says it was accepted. If the model answers in plain text first, the CLI re-prompts it; the bridge waits.
- **Tool emulation**: tool definitions go into the system prompt; the model replies with `{"type":"tool_use",...}` JSON, converted to `tool_use` blocks (`applyToolEmulation`). `tool_choice` `any`/`tool` add a JSON schema. If the model calls a client tool natively, the relay forwards it as `tool_use` and stops the CLI. Replies may be `text + tool call JSON` (one call per line): `extractToolCalls` splits them into text and `tool_use` blocks. When streaming, `toolStreamer` streams text live, holds back anything that could start a tool call (`{`, `[`, backtick) until it is clear, and captures the rest of the block once a `"type":"tool_use"` marker appears.
- **Claude Code clients**: `system`-role messages inside `messages` are merged into the system prompt (`splitSystemMessages`). The CLI always injects its own environment (cwd, platform, date, account email) even with `--system-prompt`; `relayNotice` (prepended to every stdin turn) tells the model these describe the bridge host.
- **Models API**: `GET /v1/models[/{id}]` sends the SDK `initialize` control request (`{"type":"control_request","request":{"subtype":"initialize"}}`) to the CLI and maps `response.models` (one entry per `resolvedModel`, picker values become `aliases`). No model call is made. The response also contains account details; never expose them.
- **Security**: default bind `127.0.0.1`; non-loopback requires `--api-key` unless `--allow-unauthenticated`. Request bodies are capped at 100 MB. At most `--max-concurrency` CLI processes run; the CLI is tied to the request context and is terminated when the client disconnects.

## Testing

```bash
make test               # unit tests; uses src/testdata/fake-claude.sh, no CLI or quota needed
make test-integration   # real CLI, spends a little quota (CC_BRIDGE_TEST_MODEL, default haiku)
```

Unit tests replay real CLI output captured in `src/testdata/*.jsonl` through a fake CLI script that also records arguments, stdin and the max-tokens env var. When CLI output formats change, capture a fresh fixture with:

```bash
echo '{"type":"user","message":{"role":"user","content":[{"type":"text","text":"hi"}]}}' | \
  claude -p --model haiku --input-format stream-json --output-format stream-json --verbose \
  --include-partial-messages --tools "" --setting-sources "" --strict-mcp-config \
  --disable-slash-commands --safe-mode --no-session-persistence --permission-mode dontAsk
```

## Configuration

| Flag / env | Default | Description |
|------------|---------|-------------|
| `--port` / `CC_BRIDGE_PORT` | `8321` | Server port |
| `--host` / `CC_BRIDGE_HOST` | `127.0.0.1` | Bind address |
| `--api-key` / `CC_BRIDGE_API_KEY` | none | Required `x-api-key` / Bearer token |
| `--allow-unauthenticated` / `CC_BRIDGE_ALLOW_UNAUTHENTICATED` | `false` | Allow non-loopback bind without a key |
| `--max-concurrency` / `CC_BRIDGE_MAX_CONCURRENCY` | `4` | Concurrent CLI processes |
| `CC_BRIDGE_MODEL_MODE` | `passthrough` | `passthrough` or `alias` |
| `CC_BRIDGE_MODELS_TTL` | `10m` | `/v1/models` cache lifetime |
| `CC_BRIDGE_DEBUG` | `false` | Debug logging |
| `CLAUDE_CLI_PATH` | `claude` | CLI path |
| `CLAUDE_CLI_TIMEOUT` | none | Per-request CLI timeout (e.g. `10m`) |

## Known Limitations

1. `temperature`, `top_p`, `top_k`, `stop_sequences` are accepted but ignored (no CLI flags).
2. Tool use is emulated through prompting; earlier thinking blocks in the history are not replayed.
3. Every request starts a new CLI process (about a second of overhead).
