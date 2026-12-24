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
Client (Anthropic SDK, Claude Code)
  ↓ POST /v1/messages
handler.go    validate → pick mode (native / legacy / web search) → run CLI
  ↓ every run: initialize control request on stdin first (system prompt, JSON schema)
  ↓ native: the CLI's own transcript of the previous request, or the history as a session file, + --resume; new user message on stdin; client tools via SDK MCP (control requests on stdin/stdout)
  ↓ legacy: one stream-json user turn on stdin (transcript + emulated tools)
claude -p     isolated, stream-json output with partial messages
  ↓ stream_event lines (raw Messages API events), assistant/user/result lines
relay.go      filter + renumber blocks → eventSink (SSE live, or collector)
```

One request = one CLI process = one assistant message. The bridge stops (SIGKILL) the CLI as soon as the model's message ends: at `message_delta` with a final stop reason, or at `message_stop` after a client tool call. Otherwise the CLI would auto-continue after `max_tokens`, take extra turns, or send background requests (post-turn summaries). With transcript reuse, a CLI whose reply ended a turn (`end_turn`, `stop_sequence`, `refusal`, or client tool calls) is stopped once its transcript holds the reply, in the background; the response is not delayed.

### Files

| File | Purpose |
|------|---------|
| `src/main.go` | Flags/env, bind-address safety check, server setup |
| `src/handler.go` | `/v1/messages`, auth, concurrency limit, `run`/`runOnce`/`drive` driver loop, `respondParked` |
| `src/cli.go` | CLI arguments, model and effort resolution, process lifecycle, error mapping |
| `src/session.go` | Native mode: API messages → Claude Code session file (resumed with `--resume`) |
| `src/mcp.go` | Client tools as an SDK MCP server (answers the CLI's `control_request`s); tool renames; held permissions and delivered results |
| `src/transcripts.go` | Transcript reuse: store of the CLI's transcripts by `conversationKey`, flush wait (`awaitTranscript`, `replyScan`), tool results appended to a transcript |
| `src/park.go` | Parked CLIs between an agent's tool calls: pool, follow-up matching (`parkKey`, `toolFollowUp`), tool_result → MCP result |
| `src/websearch.go` | Web search server tool via the CLI's own WebSearch tool |
| `src/selfcheck.go` | Periodic check: CLI version, required flags (the hidden `--thinking-display` is probed with an invalid value), login (`/health` 503 while failing) |
| `src/env.go` | Environment for CLI processes (inherited Claude Code variables removed) |
| `src/usage.go` | `/usage` (CLI `get_usage`), rate-limit events, CLI error mapping |
| `src/trace.go` | `CC_BRIDGE_TRACE` request structure log (hashes only): per-message hashes, a shape line (top-level keys, output format, client `cache_control` positions, per-block hash and text length of the last message) and why the client prefix cache marker was or was not added |
| `src/sandbox.go` | `CC_BRIDGE_SANDBOX=bwrap` (default on Linux): bubblewrap command line for CLI processes |
| `install.sh` | Linux installer: packages (bubblewrap), Go, CLI, build, `--check`, systemd user service, Cloudflare Tunnel (`--tunnel`: `quick` by default, a hostname on your domain, or `none`; `--tunnel-token-file` runs an existing tunnel with its token), summary with URLs and API key |
| `deploy/deploy-fleet.py` | Fleet deployment (Python stdlib + ssh): per machine, a Cloudflare tunnel, route and DNS record via the API, its token copied over ssh, `install.sh` run there, public URL checked. Never overwrites a DNS record that is not the machine's tunnel; checks ssh and DNS before creating anything |
| `src/stats.go` | Per-request usage log line, totals on `/stats` (`meter` sink records usage) |
| `src/tempdirs.go` | Shared CLI cwd `$TMPDIR/ccbridge-<uid>/work`, per-process session dirs `<pid>-*`; dead instances cleaned at start. `startProcess` and `writeSessionFile` recreate their directory, since systemd-tmpfiles removes `/tmp` entries unchanged for 10 days |
| `src/content.go` | Legacy mode: messages → one user turn (transcript); relay notice; system messages |
| `src/relay.go` | Relays upstream stream events; `collector` builds a full response; `emitFullMessage` replays one as SSE |
| `src/streaming.go` | `sseSink` (lazy headers, so pre-output errors are normal HTTP errors) and `toolStreamer` (legacy) |
| `src/tools.go` | Legacy tool-use emulation prompt, tool-call parsing, IDs |
| `src/models.go` | `/v1/models` from the CLI's `initialize` control response (cached, paginated) |
| `src/types.go` | Request/response types |

### Key behaviours

- **CLI flags** (`buildCLIArgs`): `--input-format stream-json --output-format stream-json --verbose --include-partial-messages --await-initialize --name cc-bridge --tools "" --setting-sources "" --strict-mcp-config --disable-slash-commands`, plus `--no-session-persistence` when transcript reuse is off (or for structured output and legacy runs) and `--effort` when needed. The system prompt (client system + relay notice; replaces Claude Code's own) and the JSON schema go in the `initialize` control request, the first stdin line (`initRequest`), as the Agent SDK sends them: never pass them as arguments (Linux refuses any single argument over 128 KiB, "argument list too long", and client system prompts can be larger). `--await-initialize` makes the CLI read that request before anything else (without it, a resumed turn starts with Claude Code's default prompt); `--name` stops the CLI from asking the model for a session title (an extra billed request) in new sessions. Without client tools: `--safe-mode --permission-mode dontAsk`. With client tools: `--mcp-config` (SDK server `client`) `--permission-mode default --permission-prompt-tool stdio` (safe mode would disable MCP; a `can_use_tool` request is held, so nothing runs and no extra API call starts, until the client has sent that call's result, see Parking). `max_tokens` is passed as `CLAUDE_CODE_MAX_OUTPUT_TOKENS`. The process runs in an empty temp dir. Never add `--dangerously-skip-permissions`, never grant a `can_use_tool` request before the client has sent that call's result, never answer `tools/call` with anything but the client's result, never give the CLI real built-in tools other than WebSearch: client tools must never run on the bridge machine. Do not use `--bare` (ignores OAuth logins).
- **Native mode** (default, `session.go`, `prepareSession`): like the Agent SDK with a resumed session, the history is written as a Claude Code session file (`<uuid>.jsonl` in `SessionDir`, none for a first message) resumed with `--resume <file>`, and the new user message is sent on stdin after the initialize request. Exception: a last user message with tool results stays in the file and the CLI answers it with `CLAUDE_CODE_RESUME_INTERRUPTED_TURN=1` (`runSpec.Continue`; after tool results the CLI then adds "Continue from where you left off."), because a resumed session ending in tool calls gets "interrupted" placeholder results, and a file ending in a user message gets a "No response requested." reply, before anything sent on stdin. Thinking blocks are dropped from the file (the CLI would drop them anyway, see Thinking); tool blocks stay native when the run has client tools, else become text. The final user message gets a host note (the CLI appends its own environment section right after it). When the conversation is a single user message and the run cannot call the API twice (no client tools, no structured output, not web search), the last block the client marked with `cache_control` (else its last block) gets a cache breakpoint (`clientPrefixMarker`, with the CLI's ttl), see Prompt cache. Do not set `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC`: it also removes the cache breakpoint the CLI puts on the last assistant message of a resumed conversation.
- **Parking** (`park.go`, `CC_BRIDGE_PARK_MAX` default 8, `0` off; `CC_BRIDGE_PARK_TTL` default 10m): when a native run's message ends with client tool calls (`stop_reason` `tool_use`), `drive` parks the CLI instead of stopping it, keyed by the call IDs and `parkKey` (model, effort, max_tokens, system, tools, thinking options and the conversation the run answered, `cache_control` stripped and a string content equal to its text block: Claude Code sends the latest user message as a block with `cache_control`, then as a string). A request whose last message holds only `tool_result` blocks for exactly the previous assistant message's calls (`toolFollowUp`), with the same `parkKey` for the history before them, takes the run (`respondParked`): `deliver` grants the held `can_use_tool` requests, `tools/call` (matched by `_meta["claudecode/toolUseId"]`) gets the client's result, and the CLI continues the same turn, so it never adds "Continue from where you left off." for these steps. Anything else falls back to the session file; so does a run whose CLI died (write error, or no output before it ended). Full pool: the oldest run is stopped. Parked runs hold no concurrency slot; `closeAll` stops them on shutdown. CLI processes start with `context.Background()` and whoever drives one cancels it with `context.AfterFunc(requestCtx, p.cancel)`.
- **Transcript reuse** (`transcripts.go`, `CC_BRIDGE_TRANSCRIPT_MAX` default 64, `0` off; `CC_BRIDGE_TRANSCRIPT_TTL` default 1h): native runs keep session persistence, and the CLI's own transcript of each run (with the context attachments it recorded) is registered under `conversationKey(model, native tools, request messages + the reply sent)`. `conversationKey` uses `canonicalContent`: no `cache_control`, no empty text blocks, a string equal to its text block, thinking identified by its signature only (clients may drop the summary). A request whose history (all but the last message) has a registered key resumes that transcript instead of writing a session file (`resumeTranscript`, log `mode=transcript`): a new user message goes on stdin; tool results are appended to the transcript as a user entry after its last assistant entry and answered with `CLAUDE_CODE_RESUME_INTERRUPTED_TURN=1`. That is the point: on resume the CLI keeps earlier thinking only after context it recorded itself, so a bridge-written file loses it and the history after it misses the prompt cache (about 5k cache-written tokens per new turn with Claude Code, against a few hundred with reuse). The CLI writes the reply to its transcript after printing it: `keepTranscript` registers the entry at once and waits in the background (`awaitTranscript`, up to `Config.TranscriptFlush`, 5 s, by `message.id` and `apiBlockIndex`) before stopping the CLI. `replyScan` reads only what was appended since its previous poll, starting at the file's size before the run: a long session's transcript is tens of MB, and reading it from the start every 25 ms cost about 10 ms of CPU and 35 MB of allocations per poll on the fleet's machines; a follow-up waits for that. First-message transcripts are moved from the CLI's projects dir into `SessionDir`. A run that does not hand its transcript over (error, `max_tokens`, unkeyable reply) removes it (`transcriptTicket.release`); a model retry truncates it back (`rewind`). A parked CLI's transcript is registered too: the parked follow-up takes it along; any other follow-up stops the parked CLI first. `appendToolResults` refuses a transcript in which the calls already have results (a CLI ended gracefully while waiting for permission records an aborted result the model would see) and the request falls back to a session file. Anything that does not match (edited history, another bridge process, expired, evicted) falls back to a session file, whose run is registered in turn. `/stats` reports `transcripts` (`stored`, `reused`, `missed`, `unflushed`, `expired`, `evicted`).
- **Client tools** (`mcp.go`): `CLAUDE_AGENT_SDK_MCP_NO_PREFIX=1` keeps the original names; `ENABLE_TOOL_SEARCH=false` and `CLAUDE_CODE_MAX_MCP_DESCRIPTION_LENGTH` keep them all, in full; the `_meta` `anthropic/maxResultSizeChars` and `MAX_MCP_OUTPUT_TOKENS` keep their results in full (otherwise large results become a file reference with a 2 KB preview), and `DISABLE_AUTO_COMPACT=1` keeps a parked CLI from compacting the client's conversation. The CLI drops a tool named `ToolSearch`, so it is offered as `ToolSearch_` (`renamedTools`) and mapped back; so are `SendUserFile`, `SendUserMessage` and `Brief`, which end the turn in the CLI: resumed on a last message whose first block is the result of one of them, it sends no request and waits forever (seen with 2.1.325 to 2.1.346; after a CLI update that hangs again, look for new names in the set the CLI checks next to `SendUserMessage`). `watchSilence` (`CC_BRIDGE_SILENCE_TIMEOUT`) is the backstop: a CLI that prints nothing before the first stream event is killed and answered with 504, which relays fail over on. `DeferredToolPlaceholder` and server tools are skipped. A name defined twice keeps its first definition. If the API still refuses the run with `tools: Tool names must be unique.` before any output, `respond` returns without writing and the request is answered again in legacy mode (no tool definitions reach the API); the log lists the client tools, the tools served and the CLI's init-line tools (`logDuplicateToolNames`).
- **Legacy mode** (assistant prefill, `tool_choice` any/tool, or `CC_BRIDGE_TOOL_MODE=emulate`): one stream-json user turn (multi-turn becomes a transcript) and prompt-based tool emulation.
- **Web search** (`websearch.go`): a request whose only tool is `web_search_*` runs with `--tools WebSearch --allowedTools WebSearch`; the CLI's `tool_use_result` (query, titles, URLs) becomes `server_tool_use` + `web_search_tool_result` blocks.
- **Models** (`resolveModel`): exact `claude-*` IDs pass through; on a 404 `not_found_error` before any output, retry once with the family alias (`fable`/`opus`/`sonnet`/`haiku`). `CC_BRIDGE_MODEL_MODE=alias` restores old alias-only mapping.
- **Thinking**: `thinking.budget_tokens` / `output_config.effort` → `--effort`; `thinking.display` `summarized`, `omitted` or `highlights` → `--thinking-display` (`thinkingDisplay`; the flag is hidden from `--help`). Thinking blocks are forwarded only if the client enabled thinking. Without a display the CLI omits thinking text (empty `thinking`, real `signature`). Replaying earlier thinking from the client's messages does not work: on resume, the CLI drops every thinking block that follows a context it did not record itself (its own context attachments: environment, model, tool and skill listings, date), so thinking written into a bridge session file never reaches the API. Measured with 2.1.341: input tokens are identical with and without the blocks. Transcript reuse keeps it: the CLI's own transcript carries its context attachments.
- **Structured output** (`schemaMode`): the CLI implements the JSON schema (`jsonSchema` in the initialize request) with an internal `StructuredOutput` tool. The relay turns that tool call into a text block, buffers per attempt, and commits once the CLI's `tool_result` says it was accepted. If the model answers in plain text first, the CLI re-prompts it; the bridge waits.
- **Tool emulation** (legacy): tool definitions go into the system prompt; the model replies with `{"type":"tool_use",...}` JSON, converted to `tool_use` blocks (`applyToolEmulation`). `tool_choice` `any`/`tool` add a JSON schema. If the model calls a client tool natively, the relay forwards it as `tool_use` and stops the CLI. Replies may be `text + tool call JSON` (one call per line): `extractToolCalls` splits them into text and `tool_use` blocks. When streaming, `toolStreamer` streams text live, holds back anything that could start a tool call (`{`, `[`, backtick) until it is clear, and captures the rest of the block once a `"type":"tool_use"` marker appears.
- **Prompt cache**: the system prompt passed to the CLI always starts with `relayMarker` (`x-anthropic-billing-header:`). Without it the CLI 2.1.33x sends `"thread":{"type":"create"}` to the first-party API and no cache breakpoint on the last assistant message, so every request rewrites the history (one CLI process per request never continues the thread). The CLI's cwd is a fixed path because it is part of the prompt. The CLI puts its breakpoints on the system prompt (two), the last assistant message and the end of the conversation, after the host note and its environment section: an entry it writes is a prefix of a later request only if that request adds messages. Claude Code's auto-mode classifier instead resends one user message (its rules, then the conversation so far) with blocks appended, once per tool call, and rewrote all of it every time (measured: 13k read and 13k written per request, against 26k read and 850 written with the marker). The marker goes on the last block the client marked with `cache_control` (`sessionMessage.markEnd`; the client's own markers are dropped), else on its last block: the classifier ends its message with fixed closing blocks and inserts new ones before them, so an entry ending after the closing blocks is never a prefix of the next request (measured on the real shape: nothing read past the system prompt). The entry at the client's mark is found by the next request within the API's 20-block lookback. The API refuses a fifth breakpoint ("A maximum of 4 blocks with cache_control may be provided"), and a request with an assistant message already has four: the marker goes only into runs that make a single API call, and `keepTranscript` removes it from the kept transcript (`unmarkTranscript`) before a follow-up can resume it. Test cache behaviour with a clean environment (`env -i`): a bridge started from a Claude Code shell inherits `CLAUDE_CODE_*` variables that change the CLI's requests.
- **Thinking stream**: the CLI streams thinking as `thinking_delta` updates with empty text and `estimated_tokens`. They are forwarded when the client asked for `thinking.display: "updates"`; otherwise the relay sends `ping` (at most every 2 s, `keepAlive`) for every event it drops, so the client never sees a silent stream.
- **Claude Code clients**: `system`-role messages inside `messages` stay in place (`foldSystemMessages`): each is appended to the user message before it as a `<client_system_message>` block (before the first user message: into that one). Claude Code puts content that changes during a session there; merging it into the system prompt changed the cached prefix and rewrote the whole history to the cache. The client's own `x-anthropic-billing-header:` line is removed from the system prompt (it carries per-prompt fields such as `cc_prompt_index` and `cch`); only the bare marker is kept. The CLI always injects its own environment (cwd, scratchpad, platform, account email) even with `--system-prompt`; `relayNotice` (end of the system prompt) and the host note (end of the last user message) tell the model these describe the bridge host.
- **Models API**: `GET /v1/models[/{id}]` sends the SDK `initialize` control request (`{"type":"control_request","request":{"subtype":"initialize"}}`) to the CLI and maps `response.models` (one entry per `resolvedModel`, picker values become `aliases`). No model call is made. The response also contains account details; never expose them.
- **Sandbox** (`sandbox.go`, `CC_BRIDGE_SANDBOX`, default `bwrap` on Linux and `off` elsewhere, `sandboxMode`): each CLI process runs under `bwrap --unshare-pid --as-pid-1 --die-with-parent --unshare-ipc --unshare-uts` with `/usr` and `/etc` read-only, the CLI binary (resolved again for every run, so updates are picked up) at `/opt/claude/claude`, cwd `/work`, `HOME=/home/user` (a per-instance directory holding a copy of `~/.claude.json` without `projects`; the real file is never written), the Claude config dir read-write at `/home/user/.claude` (the login must stay shared: refresh tokens rotate) with history/project/plugin subdirectories hidden by tmpfs, a private `/tmp`, and the session dir read-write at `/sessions` (`--resume` paths are mapped; the CLI appends to resumed transcripts), with `<session dir>/projects` bound over the config dir's `projects` (`sandbox.projectsDir`), so the CLI writes new transcripts per instance and never into the shared config dir. Session files and the host note use `/work` as cwd (`Config.cliWorkDir`). The paths are fixed, so the prompt cache is kept across restarts and machines. The CLI is PID 1 of its namespace and bwrap reports its PID on `--json-status-fd`: cancelling sends SIGTERM to the CLI itself, and `stop` SIGKILLs the CLI itself before bwrap: killing bwrap alone leaves the CLI running, and the SIGTERM of the cancel then lets it end gracefully, which writes an aborted result for a pending permission request into its transcript. `newSandbox` runs `claude --version` in the sandbox at startup and the bridge exits if it fails (never falls back to no sandbox). `--check` does only that and exits; `install.sh` runs it on a new build before replacing the installed binary.
- **CLI environment** (`env.go`): the CLI gets the bridge's environment without `CLAUDE*`, `ANTHROPIC_*` and `CC_BRIDGE_*` (except `CLAUDE_CONFIG_DIR` and `CC_BRIDGE_CLI_ENV_KEEP`), plus `NO_COLOR`, `DISABLE_ERROR_REPORTING`, `CLAUDE_CODE_DISABLE_CRON` and `CLAUDE_CODE_PROMPT_CACHE_TTL` (`CC_BRIDGE_CACHE_TTL`, default `1h`).
- **Stop details**: the upstream `stop_details` (a refusal's usage-policy category) go to the client unchanged, in the stream's `message_delta` and in a full response, whenever the stop reason sent is the upstream one; a stop reason the bridge chose (`tool_use`, `end_turn`) gets `null`. Never rewrite `refusal` into another stop reason: a relay in front of the bridge decides how to treat the customer by the refusal and its category.
- **Usage and errors** (`usage.go`): `GET /usage` sends `initialize` + `get_usage` (`skip_behaviors`) control requests and passes on only the usage windows (never account details). `rate_limit_event` lines are recorded; CLI errors without a useful status are mapped by the assistant line's `error` kind or the message (rate limit → 429 with `Retry-After` from a rejected window, prompt too long → 400, overloaded → 529, authentication → 401).
- **Operations**: every request ends with a `Request ok|error|cancelled|overloaded` log line (mode, model, client session prefix, stop, input/cache read/cache write/output tokens, `refusal=<category|none>` for a refusal, duration) and is added to the `/stats` totals. `acquire` waits at most `QueueTimeout`, then returns `errOverloaded` (529). The self-check runs at start and every `CC_BRIDGE_SELFCHECK_INTERVAL`; it bypasses the slot limit and the models cache. Removing a dead instance also removes the CLI's scratch dir for its cwd (`$TMPDIR/claude-<uid>/<sanitized cwd>`).
- **Security**: default bind `127.0.0.1`; non-loopback requires `--api-key` unless `--allow-unauthenticated`. Request bodies are capped at 100 MB. At most `--max-concurrency` CLI processes run; the CLI is cancelled (SIGTERM) when the client of the request driving it disconnects.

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
| `--max-concurrency` / `CC_BRIDGE_MAX_CONCURRENCY` | `8` | Concurrent CLI processes |
| `CC_BRIDGE_MODEL_MODE` | `passthrough` | `passthrough` or `alias` |
| `CC_BRIDGE_TOOL_MODE` | `native` | `native` or `emulate` (prompt-based tools for every request) |
| `CC_BRIDGE_MODELS_TTL` | `10m` | `/v1/models` cache lifetime |
| `CC_BRIDGE_QUEUE_TIMEOUT` | `60s` | Max wait for a CLI slot, then 529 `overloaded_error` |
| `CC_BRIDGE_SILENCE_TIMEOUT` | `2m` | Longest a CLI may print nothing before its reply starts; then it is killed and the request gets `504 timeout_error` (`0`: no limit) |
| `CC_BRIDGE_CACHE_TTL` | `1h` | `CLAUDE_CODE_PROMPT_CACHE_TTL` for the CLI (`1h`, `5m`, `auto`) |
| `CC_BRIDGE_CLI_ENV_KEEP` | none | Variables passed to the CLI despite the environment filter |
| `CC_BRIDGE_SHUTDOWN_TIMEOUT` | `2m` | Drain time for running requests on stop |
| `CC_BRIDGE_TRACE` | `false` | Per-request structure log (hashes only) |
| `--sandbox` / `CC_BRIDGE_SANDBOX` | `bwrap` on Linux, `off` elsewhere | `bwrap`: run each CLI process in a bubblewrap sandbox; `off`: run the CLI directly |
| `--check` | | Check that the CLI runs (in the sandbox, if enabled) and exit (used by `install.sh`) |
| `CC_BRIDGE_SELFCHECK_INTERVAL` | `1h` | Self-check period (`0`: startup only) |
| `CC_BRIDGE_DEBUG` | `false` | Debug logging |
| `CLAUDE_CLI_PATH` | `claude` | CLI path |
| `CLAUDE_CLI_TIMEOUT` | none | CLI process timeout (e.g. `10m`), parked time included |
| `CC_BRIDGE_PARK_MAX` | `8` | Most CLIs parked between an agent's tool calls (`0`: parking off) |
| `CC_BRIDGE_PARK_TTL` | `10m` | How long a parked CLI waits for the tool results |
| `CC_BRIDGE_TRANSCRIPT_MAX` | `64` | Most CLI transcripts kept for the next request of their conversation (`0`: transcript reuse off, `--no-session-persistence`) |
| `CC_BRIDGE_TRANSCRIPT_TTL` | `1h` | How long a kept transcript waits for that request |

## Known Limitations

1. `temperature`, `top_p`, `top_k`, `stop_sequences` are accepted but ignored (no CLI flags).
2. Earlier thinking blocks in the history reach the model only when the bridge resumes its own transcript of the conversation (Transcript reuse) or a parked run continues; after an edited history, a restart or another bridge process, the CLI drops them (see Thinking). Forced `tool_choice` and prefill use prompt-based emulation.
3. Every request starts a new CLI process (about a second of overhead).
