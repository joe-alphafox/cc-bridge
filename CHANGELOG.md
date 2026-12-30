# Changelog

## Unreleased

### Added
- SDK backend (`--backend sdk`): Claude Code is run by the official Claude Agent SDK instead of `claude -p`. The bridge's API is the same; the CLI backend stays the default.
- The SDK backend keeps Claude Code's own system prompt and appends the client's, as Cindy does. `--system-prompt client` gives the model the client's prompt only; the CLI backend still does that by default.
- The SDK backend runs the machine's Claude Code CLI, like the CLI backend and Cindy: `CLAUDE_CLI_PATH` when set, else `claude` on PATH, then `~/.local/bin/claude` and the other usual install directories; it never uses the CLI bundled with the Agent SDK. Both backends therefore run the same CLI version on a machine.
- The SDK backend logs in with the machine's Claude Code subscription login (the same login as the CLI backend) and identifies as Claude Desktop (`CLAUDE_CODE_ENTRYPOINT=claude-desktop`), as Cindy does. It does not read or pass API-key credentials or third-party provider settings (`ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN`, API-key helpers, Bedrock/Vertex/Foundry, ...), even through `CC_BRIDGE_CLI_ENV_KEEP`, and it stops a session whose init line reports an API-key login instead of running it as Claude Desktop. A `claude setup-token` subscription token, or another API endpoint, can be passed through that variable.
- The SDK backend runs in the same Linux bubblewrap sandbox as the CLI backend: the SDK host and all its Claude Code sessions share one neutral namespace (working directory `/work`, home `/home/user`, hostname `bridge`, private `/tmp`, only the shared Claude login and the bridge transcripts). `CC_BRIDGE_SANDBOX=off` remains only for development without bubblewrap.
- The SDK backend serves `GET /usage` from the Agent SDK's structured usage API, so usage-window probes work with `--backend sdk` as they do with the CLI backend. It makes no model call and passes on only the usage windows.
- With the SDK backend, a conversation keeps its Claude Code process between user messages (`CC_BRIDGE_RESIDENT_MAX`, default 16, `0` off; `CC_BRIDGE_RESIDENT_TTL`, default 30m; `mode=resident` in the log, `resident` on `/stats`). The defaults mirror the idle limits Cindy applies to remote-agent sessions (16 per device, 30m idle). A request goes to that process only when its history, system prompt, tools, `max_tokens` and effort are what the process holds; anything else resumes the transcript or a session file in a new process.
- `install.sh --backend sdk` installs the SDK backend: Node 20+ (downloads a checksum-verified Node 22.22.1 if needed), `sdk-host` with its npm dependencies under `~/.local/share/cc-bridge/sdk-host`, and writes `CC_BRIDGE_BACKEND`, `CC_BRIDGE_SDK_HOST` and `CC_BRIDGE_NODE` to the service env file.

### Changed
- Both backends identify Claude Code as Claude Desktop (`CLAUDE_CODE_ENTRYPOINT=claude-desktop`). The SDK backend already did; the CLI backend left Claude Code's `sdk-cli` default in place. The CLI backend now sets the identity for every CLI process itself, and `CC_BRIDGE_CLI_ENV_KEEP` cannot change it.

### Fixed
- After a reply cut off by `max_tokens` or the context window, Claude Code could still send its next request, paid for but never returned, before the bridge stopped it: on a busy machine, with a client slow to read the end of the reply, or with structured output. The bridge now stops Claude Code before it writes the end of such a reply, structured output included, and the SDK host stops it as soon as Claude Code reports the cut-off, without waiting for the bridge.
- With the SDK backend and a recent Claude Code (seen with 2.1.358), the model was told "You have no tools that can run commands or read or write files" whenever tool results were answered by a new process instead of the waiting one, usually because the client sent text next to the results (a hook's, or a system message). The request did carry the tools, but the model mostly ended its turn, telling the user that its tools were unavailable. The SDK names the client's tool server only after Claude Code has started, too late for the turn it resumes; the bridge now also names it on the command line, as the CLI backend always did.
- A Claude Code client already sends Claude Code's official system prompt. With the SDK backend's default `claude_code` prompt mode, the bridge appended that prompt after Claude Code's own preset, sending the official instructions twice; it now uses the client's Claude Code prompt alone. Generic API clients still get the preset with their system prompt appended.
- The SDK backend now recreates the shared work directory before opening a session. Like the CLI path fixed in 0.13.4, a missing directory after `/tmp` cleanup used to fail every request until the bridge restarted.
- The SDK backend's self-check now requires a subscription login (`claude.ai` or `oauth_token`) instead of accepting an API-key login that its sessions strip, and it checks the same required Claude CLI flags as the CLI backend. A CLI upgrade missing a flag or an API-key-only setup no longer leaves `/health` at 200 while requests fail.
- The Agent SDK also put a structured-output JSON schema on the command line as one `--json-schema` argument. The SDK backend now drops that copy and keeps the schema in the initialize request, so a large schema no longer hits Linux's 128 KiB argument limit.
- The SDK backend's self-check and `/health` now verify `claude auth status --json`: initializing the SDK reports models without an API call, so an expired or missing subscription login used to leave `/health` at 200 and fail only real messages.
- Two simultaneous requests for the same resident conversation can no longer both resume and write the same transcript. Only the request that removes the resident run may use its transcript; a request that lost the claim falls back to a session file.
- A failed `install.sh --backend sdk` upgrade no longer deletes the working SDK host or switches the service env to SDK before the new binary passes `-check`: `sdk-host` is staged and swapped after `npm ci`, and the backend values are written only after the check succeeds. `--backend sdk --no-service` now fails before doing any work.

## 0.13.5

### Fixed
- The model could lose the beginning of a conversation, without any error. When a new conversation's first reply called client tools and the bridge dropped its transcript while the CLI waited for the results (more than `CC_BRIDGE_TRANSCRIPT_MAX` kept, or expired), the CLI wrote on in a new file that began with the tool results, and the next user message resumed that file. The bridge no longer keeps such a file: it is removed when the CLI ends, and the next message is answered from the client's full history. In a later turn of a conversation the same case cost no history but up to 5 s before the next message, because the bridge waited for a reply in a file it did not find.
- On Linux with the sandbox (the default), a bridge that had served no conversation for 10 days could fail every request until it was restarted, as in 0.13.4's first entry: the sandbox also mounts a private home and a `projects` directory from `/tmp`, and bubblewrap refuses to start when either is missing. They are now created again before each CLI start, with the private copy of `~/.claude.json`.

## 0.13.4

### Fixed
- Every request failed with `failed to start Claude CLI (claude): chdir <tmp>/ccbridge-<uid>/work: no such file or directory` ten days after the bridge was installed, until it was restarted. systemd-tmpfiles removes entries of `/tmp` unchanged for 10 days, and the CLI's shared working directory never changes; `/health` stayed 200, so a relay kept sending requests. On a five-host pool set up within three days, the hosts failed one after another at their daily cleanup and the whole pool stopped serving for about four and a half hours. The working directory and the session directory are now created before use.
- 0.13.3 did not help Claude Code's auto-mode permission check: on the fleet its requests still read only the system prompt. The check ends its message with fixed closing blocks and inserts each new part of the conversation before them, so the breakpoint on the last block ended an entry no later request shares. The breakpoint now goes on the last block the client marked with `cache_control` (the check marks the end of the conversation), else on the last block. Measured with the real shape through the CLI: about 19k tokens read and 930 written per request, against nothing read and 20k written.

### Changed
- `CC_BRIDGE_TRACE` also logs, without content, each request's top-level fields, its output format, where the client put `cache_control`, a hash and text length per block of the last message, and whether the bridge added its cache breakpoint (or which condition stopped it).

## 0.13.3

### Fixed
- Claude Code's auto-mode permission check rewrote the whole conversation to the prompt cache on every tool call. It sends one request per tool call, each with the conversation so far as a single user message that only grows. The CLI's cache breakpoint sat after the bridge's host note and the CLI's environment section, so no entry was ever a prefix of the next request, and only the system prompt was read. On the fleet these requests read about half of their prompt from the cache, against over 90% for the conversations they check. The bridge now puts a breakpoint on the last block the client sent when the conversation is a single user message and the CLI makes one API call for it (no client tools, no structured output, no web search); the next request reads everything up to it. Measured with a classifier-shaped series: 26k tokens read and about 850 written per request, against 13k read and 13k written. The breakpoint is removed from the CLI's kept transcript before a later request resumes it, since that request already carries the four breakpoints the API allows.

### Fixed
- A request could hang without any response, and every retry of the same conversation with it, until the client started a new session. When the last message began with the result of a client tool named `SendUserFile`, `SendUserMessage` or `Brief` and was answered from a session file or a kept transcript (Claude's desktop app adds a reminder after the result, so its waiting CLI is not used), the CLI took the turn as finished, sent nothing to the API and waited forever. These tools are now offered to the CLI under another name (`SendUserFile_`, ...) and mapped back, as `ToolSearch` already was.

### Added
- `CC_BRIDGE_SILENCE_TIMEOUT` (default `2m`, `0` off): a CLI that prints nothing before its reply starts is killed and the request gets `504 timeout_error`, so that a relay can fail over and the client can retry.

## 0.13.1

### Changed
- Waiting for the CLI to write a reply to its transcript reads only what was appended since the previous check. Each check, every 25 ms for up to 5 s, read the whole transcript: on an 18 MB transcript of a long session that took 10 ms of CPU and 35 MB of allocations on an Intel N150, about 1.2 s of CPU for a tool step. It now takes about 20 µs.

## 0.13.0

### Added
- `thinking.display` reaches the CLI as `--thinking-display`. With `"summarized"` a thinking block carries the API's summary of the thinking instead of an empty `thinking` field, as the Messages API returns it; `"omitted"`, `"updates"` and no display keep the empty field. The self-check requires a CLI with the flag (it is hidden from `--help`, so it is probed with an invalid value).
- Transcript reuse: the bridge keeps the CLI's own transcript of each reply, and resumes it when the next request's history is the previous request's messages plus that reply, as Claude Code sends it (`mode=transcript` in the log, `transcripts` on `/stats`). The model then sees its earlier thinking, which the CLI drops from a session file written from the client's messages, and a new turn writes a few hundred tokens to the prompt cache instead of about 5k. Anything else falls back to the session file. `CC_BRIDGE_TRANSCRIPT_MAX` (default 64, `0` off) and `CC_BRIDGE_TRANSCRIPT_TTL` (default 1h). The CLI now runs with session persistence; in the sandbox its transcripts stay in the instance directory.

### Fixed
- The first tool step after a new user message from Claude Code was never continued by its waiting CLI: Claude Code sends the newest user message as a text block and, in the next request, as a string, and the two did not match. The step fell back to a session file and the CLI added "Continue from where you left off.".
- Stopping a sandboxed CLI killed only bwrap; the CLI kept running until the SIGTERM that followed and then ended gracefully. It is killed at once.

## 0.12.0

### Changed
- A model name that is not a Claude model and names no family (e.g. `gpt-4o`) gets `404 not_found_error`, as the API answers it. It used to run on `sonnet`, so the answer and the logged usage named a model the client never asked for. `CC_BRIDGE_MODEL_MODE=alias` keeps the old mapping.
- A CLI that fails without a result answers `500 Internal server error`; its stderr, which can name local paths and settings, goes to the log only. A rejected `initialize` request still reaches the client with its reason.
- Message and tool use IDs the bridge makes up take the API's form, `msg_…` and `toolu_…`, without `bridge_`.

### Added
- `POST /v1/messages/count_tokens` estimates input tokens locally, without a model call. Clients such as Claude Code size their context with it; before, they got a plain-text 404.
- The `context-1m` beta header selects the CLI's `[1m]` model.
- Every response has a `request-id` header, and every error body a `request_id` field, as the API's do. Any other path answers with the API's JSON `404 not_found_error`.

## 0.11.2

### Fixed
- A refusal reached the client without its `stop_details`, so the usage-policy category the API named (`cyber`, `reasoning_extraction`, ...) was lost. A relay in front of the bridge that decides by that category saw every refusal from the bridge as uncategorized. The `message_delta` of a stream and a full response now carry `stop_details` as the API sent them; a stop reason the bridge chose itself (`tool_use` for a client tool call, `end_turn`) carries `null`.
- With emulated tools, a refusal after a tool call was reported as `tool_use`, hiding that the API refused. It stays `refusal`.
- A web search whose last API call was refused was reported as `end_turn`. It is reported as `refusal`, with its `stop_details`.

### Added
- The request log line of a refusal ends with `refusal=<category>`, or `refusal=none` when the API named no category.

## 0.11.1

### Fixed
- Some Claude Code sessions failed on every request with `API Error: 400 tools: Tool names must be unique.` The API saw one tool name twice in the request the CLI built from the client's tools, while the client's own list had no repeat. A request whose native run is refused this way, before anything is sent to the client, is now answered again in legacy mode: the tools are described in the system prompt and the API gets no tool definitions. The client gets an answer instead of the 400.
- A client tool defined twice is offered to the CLI once (the first definition).

### Added
- When the API refuses repeated tool names, the log shows the client's tools (name, type, deferred), the tools served to the CLI, and the tools in the CLI's init line with any name repeated there, so the colliding name can be found.

## 0.11.0

### Fixed
- A system prompt over 128 KiB made every request fail with `failed to start Claude CLI (claude): fork/exec /usr/bin/bwrap: argument list too long` (a 500 error). The prompt was passed to the CLI as one command-line argument, and Linux refuses to start a process with any single argument over 128 KiB.

### Changed
- The bridge now starts the CLI the way the Agent SDK does (and so Cindy):
  - The system prompt and the JSON schema of structured output go in the CLI's `initialize` request on stdin, not on the command line, so they can be any size. `--await-initialize` makes the CLI read that request before it does anything else.
  - The new user message is sent on stdin. The session file passed with `--resume` now holds only the conversation before it (no session file for a first message). A last message with tool results still goes in the session file, as before: a resumed session that ends with tool calls would otherwise get placeholder "interrupted" results.
  - Every run is named (`--name cc-bridge`), so the CLI does not ask the model for a session title in new sessions (an extra, billed request).
- What the model receives is unchanged: compared request by request against 0.10.1 through the real CLI (first messages, history, client tools with and without parking, structured output, assistant prefill, streaming).
- Needs a Claude CLI with `--await-initialize` (2.1.341 has it).

## 0.10.1

- `/usage` also passes on `seven_day_fable`, the weekly window of the Fable models (as Cindy reads it), when the CLI reports one. The current CLI reports per-model weekly windows in `model_scoped`, which was already passed on.

## 0.10.0

### Deploy to many machines, one subdomain each
- New `deploy/deploy-fleet.py` (Python 3 standard library and ssh, run from any machine). For each machine in a hosts file (`t1 user@10.0.0.11`, ...) it:
  - creates or reuses, through the Cloudflare API, the tunnel `cc-bridge-NAME`, its route `NAME.DOMAIN -> http://localhost:8321` and the DNS record `NAME.DOMAIN`;
  - copies that tunnel's token to the machine and runs `install.sh` there over ssh;
  - checks from outside that `https://NAME.DOMAIN/health` answers and that requests without the API key are refused.
- Machines run in parallel. The URLs and API keys go to a results file and the logs to a directory that only you can read. Machines that fail are listed and do not stop the others.
- Running it again upgrades the machines and changes nothing in Cloudflare that is already right.
- Safety:
  - The machine and the DNS name are checked before anything is created.
  - An existing DNS record of another kind is never overwritten.
  - `--dry-run` shows what would change.
  - `--remove` stops a machine's tunnel and deletes its DNS record and tunnel.
- A new subdomain often does not resolve yet on the machine running the script (its resolver may even have cached it as missing). The public URL check then gets the address from Cloudflare's resolver (1.1.1.1 over HTTPS) and says so.
- The Cloudflare API token (Tunnel Edit, DNS Edit, Zone Read) stays on the machine running the script. Each machine gets only the token of its own tunnel, so it can run that tunnel and nothing else: no `cloudflared` login and no `cert.pem` on the machines.

### Installer: run an existing tunnel with its token
- `install.sh --tunnel HOSTNAME --tunnel-token-file FILE` runs a tunnel that already exists in Cloudflare (created in the dashboard or by `deploy-fleet.py`) with its token, instead of the `cloudflared` login and tunnel creation.
- The config files of the quick tunnel and of token mode now hold `no-autoupdate: true` instead of only a comment, which cloudflared logged as an error ("Configuration file ... was empty").
- The token is kept in `~/.config/cc-bridge/tunnel-token` (mode 600) and used again on later runs with the same hostname. It is removed when you switch to another tunnel or to `none`.

## 0.9.1

### Installer: anonymous tunnel by default
- Without `--tunnel` (and with no earlier choice or tunnel service), `install.sh` now sets up an anonymous Cloudflare quick tunnel: a public `trycloudflare.com` URL with no Cloudflare account. It no longer asks interactively. `--tunnel bridge.example.com` still sets up a named tunnel with a fixed URL on your domain, `--tunnel none` turns the tunnel off, and the choice is remembered (`CC_BRIDGE_TUNNEL` in the env file), so existing installs keep their tunnel.
- Cloudflare documents quick tunnels as for testing: no Server-Sent Events (streaming requests may fail), no uptime guarantee, at most 200 in-flight requests, and a new URL whenever the tunnel restarts. The installer says so at the end and shows how to switch to a domain.
- The quick tunnel runs with an empty config file of its own (`~/.config/cc-bridge/cloudflared-quick.yml`). Without it cloudflared also loaded `~/.cloudflared/config.yml` when one existed (e.g. from a named tunnel set up by hand), and its ingress rules answered every request to the quick tunnel with 404.
- Running the installer again keeps a running quick tunnel whose settings did not change, so its URL stays. A quick tunnel's service retries every 60 s (Cloudflare rate-limits new quick tunnels with HTTP 429), and the installer explains a 429 instead of a generic "not connected".

## 0.9.0

### Parked CLIs: agent steps continue the same turn
- When the model calls client tools, the bridge no longer stops the CLI. It returns the calls to the client as before and keeps the CLI waiting on its permission request for the first call ("parked"). When the client's next request carries the results of exactly those calls for the same conversation, the bridge grants the waiting permission requests and answers the CLI's `tools/call` requests with the client's results: the CLI continues the same turn, the way Claude Code runs its own tools. This is what Cindy does with the tools of external clients.
- The CLI no longer resumes the conversation from a session file for every agent step, so the "Continue from where you left off." line it adds after resumed tool results (which made agents announce that they were picking up where they left off and re-check their state) is gone for these steps, and the earlier history is no longer rewritten each step. Checked against the requests the CLI sends to the API.
- Matching is strict: the same model, effort, `max_tokens`, system prompt, tools and thinking settings, the same history up to the tool calls (`cache_control` ignored), the same call IDs, and a last message holding only their `tool_result` blocks (text, base64 images). Anything else (edited history, text or a system message next to the results, documents in results, a restarted bridge) falls back to the session file as before, so the worst case is the old behaviour. A parked CLI that died is detected and the request falls back too.
- `CC_BRIDGE_PARK_MAX` (default `8`, `0` turns parking off) limits parked CLIs (the oldest is stopped when the pool is full); `CC_BRIDGE_PARK_TTL` (default `10m`) is how long one waits for its results. A parked CLI does not take a `--max-concurrency` slot; it uses the memory of one Claude CLI process. `/stats` shows `parking` counters and request log lines say `mode=parked`.
- Client tool results reach the model in full: client tools carry the MCP meta `anthropic/maxResultSizeChars` (without it the CLI saves large results to a file and shows the model a 2 KB preview; seen with a 450 KB result) and the CLI gets `MAX_MCP_OUTPUT_TOKENS`. Runs with client tools set `DISABLE_AUTO_COMPACT=1`: the client owns the conversation, and a parked CLI must not compact it behind the client's back.
- CLI processes are no longer started with the request context; the request cancels the CLI (SIGTERM, as before) through `context.AfterFunc`, so a parked CLI can outlive the request that started it. `CLAUDE_CLI_TIMEOUT` now bounds a CLI process's whole life, parked time included.

## 0.8.0

### Sandbox on by default
- On Linux the CLI sandbox is now on by default (`CC_BRIDGE_SANDBOX` defaults to `bwrap`; other systems default to `off`). Without a working bubblewrap the bridge does not start; install it (`install.sh` does) or set `CC_BRIDGE_SANDBOX=off`.
- New `--check`: checks that the Claude CLI runs (in the sandbox, if enabled), prints the result and exits.

### Agents no longer think every tool call was interrupted
- In native mode the CLI resumes the conversation as an interrupted turn and, whenever the last message carries tool results (every step of an agent loop), adds "Continue from where you left off." after them. Claude Code uses that line when a session was interrupted, restarted or moved, so long-running agents started each step with "Picking up where I left off", re-checked their working directory and repeated summaries. The relay note at the end of such a message now says the line comes from the bridge and means nothing happened in between. (Sending the tool results as new input instead is not possible: the CLI then replaces them with a synthetic "[Tool call interrupted]" result.)

### One-line installer
- `install.sh` (Linux) installs or upgrades everything: system packages (bubblewrap, git, curl, tar, ca-certificates), a Go toolchain if needed (checksum verified), the Claude Code CLI and its login, the build (checked with `--check` before anything is replaced; the previous binary is kept as `ccbridge.prev`), the env file with a random API key, the systemd user service with start at boot, and a health check. `curl -fsSL https://raw.githubusercontent.com/joe-alphafox/cc-bridge/main/install.sh | bash`
- New installs listen on `0.0.0.0` (with the API key) so the bridge is reachable on the LAN; `--host 127.0.0.1` keeps it local.
- Cloudflare Tunnel (`--tunnel bridge.example.com`, `quick` or `none`): installs `cloudflared` if needed, authorizes it once, creates or reuses the named tunnel and its DNS record (never overwriting another record), writes `~/.config/cc-bridge/cloudflared.yml` and runs it as the `cc-bridge-tunnel` user service; the API key is enforced whenever a tunnel is on. The choice is remembered (`CC_BRIDGE_TUNNEL` in the env file) and an existing `cc-bridge-tunnel` service is picked up.
- The installer ends with the local, LAN and tunnel URLs, the API key and a ready-to-run `curl` example.

## 0.7.0

### Sandbox
- New `CC_BRIDGE_SANDBOX=bwrap` (`--sandbox bwrap`, Linux, needs bubblewrap): every Claude CLI process runs in a sandbox. The CLI adds details about the machine it runs on to every request (working directory, scratchpad, hostname); in the sandbox they are fixed, neutral values (`/work`, `/home/user`, `bridge`), the same on every machine and after every restart, so they reveal nothing about the host and the prompt cache is kept. The CLI sees no host files besides the system directories and the Claude login, no host processes, and gets its own `/tmp`.
- The sandbox gets a private copy of `~/.claude.json` without the per-project history; the bridge never writes the user's own file.
- Cancelled requests still end the CLI with SIGTERM (sent to the CLI inside the sandbox).
- Off by default. Platform, kernel version and the account email are still sent: the kernel cannot be hidden and the email comes from the login.

## 0.6.1

### Diagnostics
- The request trace (`CC_BRIDGE_TRACE=true`) shows each message's block types (`t` text, `i` image, `d` document, `u` tool_use, `r` tool_result, `r:i` tool result with an image, `k` thinking).
- When a session's system prompt changes, the trace logs which sections changed (Markdown heading and old/new size; no content), e.g. `system prompt changed: ~"# Environment" (822→824)`.

## 0.6.0

### Prompt cache
- Mid-conversation `system` messages from Claude Code stay where they are in the conversation (appended to the user message before them as `<client_system_message>`) instead of being merged into the system prompt. Claude Code puts content that changes during a session there, and each change used to rewrite the whole history to the cache.
- The CLI requests the 1-hour prompt cache explicitly (`CC_BRIDGE_CACHE_TTL`, default `1h`), so the cache also survives breaks longer than 5 minutes. Cache writes kept for an hour are counted on `/stats` (`cache_creation_1h`); a request that wrote to the 5-minute cache shows `cache_write_5m` in its log line.
- `CC_BRIDGE_TRACE=true` logs each request's structure (hashes of system prompt, tools and messages, no content), to see what changed when a request misses the cache.

### Operations
- Restarts let running requests finish: the service unit uses `KillMode=mixed` (the CLI processes are no longer killed at once) and the bridge waits up to `CC_BRIDGE_SHUTDOWN_TIMEOUT` (2 minutes). Reinstall the unit with `make install-service`.
- `/usage` no longer lists rate-limit events whose window has already reset.

## 0.5.0

### Prompt cache
- The client's own attribution line (`x-anthropic-billing-header: ...`, with per-prompt fields such as `cc_prompt_index` and `cch`) is removed from the system prompt; when it changed, the whole history was written to the cache again.

### Subscription usage and errors
- New `GET /usage` (API key required): the bridge account's 5-hour and 7-day windows, per-model windows and extra usage, from the CLI (no model call, cached for a minute).
- Rate-limit events from the CLI are recorded. CLI errors get the right status: usage limit → `429` with `Retry-After`, prompt too long → `400` (Claude Code compacts), overloaded → `529`, login problems → `401`.

### CLI environment
- The CLI no longer inherits `CLAUDE*`, `ANTHROPIC_*` or `CC_BRIDGE_*` variables (a bridge started from a Claude Code shell used to pass on that session's settings, and the bridge's API key). `CLAUDE_CONFIG_DIR` is kept; `CC_BRIDGE_CLI_ENV_KEEP` keeps others.

## 0.4.1

### Speed and prompt cache
- Thinking no longer leaves the stream silent. The CLI streams thinking as progress updates without text, which the relay dropped: during long thinking (60–120 s at high effort) Claude Code received nothing, sometimes gave up on the stream and repeated the request without streaming. Updates are now forwarded when the client asked for `display: "updates"`, otherwise `ping` events keep the stream alive (upstream pings are forwarded too).
- Conversation history stays in the prompt cache. Unless the system prompt starts with an attribution line (as Claude Code's does), the CLI uses a server-side conversation thread instead of a cache breakpoint on the last assistant message; since every request is a new CLI process, the whole history was written to the cache again (seen as `cache_read` stuck at the size of tools + system prompt). The bridge now always starts the system prompt with that line.
- The CLI's working directory is a fixed path (`$TMPDIR/ccbridge-<uid>/work`), so restarting the bridge no longer invalidates the prompt cache of every conversation.

## 0.4.0

### Operations
- Every request is logged when it finishes with its mode, model, Claude Code session, stop reason, token usage (input, cache read, cache write, output) and duration.
- New `GET /stats` (API key required): request counts, token totals, prompt cache hit ratio, per-model usage, CLI slots in use and queued, latest self-check.
- The self-check repeats every hour (`CC_BRIDGE_SELFCHECK_INTERVAL`) and always asks the CLI afresh; `/health` returns 503 while it fails.
- Requests wait at most `CC_BRIDGE_QUEUE_TIMEOUT` (60s) for a free CLI slot, then get `529 overloaded_error`, which clients retry.
- Temporary files are kept per process in `$TMPDIR/ccbridge-<uid>/<pid>-*`; files left by a killed process (and the CLI's scratch directory for it) are removed at the next start.

### Verified with Claude Code
- Agent subagents, `/compact`, reading images, `[1m]` model names and the client's own MCP servers (`mcp__server__tool`) work through the bridge.

## 0.3.0

### Native tool calls and multi-turn
- Client tools are real tools: the bridge serves them to the CLI as an in-process (SDK) MCP server with their original names, so Claude calls them natively (parallel calls, text before calls). Calls are returned as `tool_use` and never executed on the bridge: the CLI's permission request is never granted, so no extra API call is made either.
- Conversations are passed as a resumed Claude Code session file instead of a text transcript: tool calls and results keep their structure, and the prompt cache now reuses earlier turns (only the newest turn is processed again).
- Prompt-based tool emulation remains for forced `tool_choice` and assistant prefill, or for everything with `CC_BRIDGE_TOOL_MODE=emulate`.
- Claude Code's `ToolSearch` works (offered to the CLI as `ToolSearch_`, which it would otherwise drop); `DeferredToolPlaceholder` is skipped.

### Web search
- Requests with the `web_search_*` server tool are answered through the CLI's WebSearch tool, returning `server_tool_use`, `web_search_tool_result` and text blocks. Claude Code's WebSearch now works through the bridge.

### Operations
- `make install-service` installs a systemd user service (`deploy/cc-bridge.service`, settings in `~/.config/cc-bridge/env`) that restarts on failure.
- Startup self-check: CLI version, required flags and login are checked and logged (`Self-check OK` / `SELF-CHECK FAILED`).
- Default `--max-concurrency` raised from 4 to 8 (Claude Code sends parallel requests).
- The CLI is killed as soon as the model's message ends, before it can send background requests (post-turn summaries).
- The relay notice moved to the system prompt, and the last user message notes that the CLI's environment section describes the bridge host.

## 0.2.0

Reworked for current Claude Code CLI releases.

### Security
- Bind to `127.0.0.1` by default; refuse non-loopback addresses without `--api-key` (override with `--allow-unauthenticated`).
- Optional API key auth (`x-api-key` or `Authorization: Bearer`).
- The CLI no longer runs with `--dangerously-skip-permissions` / `bypassPermissions`, and client tool names are no longer mapped to real CLI tools (Bash, Write, Edit...). The CLI runs with no built-in tools and `--permission-mode dontAsk`.
- The CLI runs in an empty temp directory with `--safe-mode`, `--setting-sources ""`, `--strict-mcp-config` and `--disable-slash-commands`, so host CLAUDE.md files, hooks, plugins and MCP servers do not leak into requests.
- Request bodies capped at 100 MB; concurrent CLI processes capped (`--max-concurrency`, default 4).

### Fixes
- Streaming no longer splits multi-byte UTF-8 characters (Chinese, emoji) into `�`.
- The CLI process is terminated when the client disconnects or the response is complete.
- CLI errors are reported in streaming mode too, with the API's status code and error type (e.g. 404 `not_found_error`, 429 `rate_limit_error`).
- No line-length limit on CLI output.
- Message and tool IDs use `crypto/rand`.
- `system` accepts an array of text blocks.

### Changes
- Real token-by-token streaming via `--include-partial-messages`; upstream events are relayed as-is.
- Requests are sent as one stream-json user turn: images and PDFs are native content blocks (no temp files, no Read tool round trip).
- `--system-prompt` replaces Claude Code's system prompt instead of appending to it.
- Exact model IDs are passed to the CLI (supports `fable` and any current model); unknown IDs retry once with the family alias. `CC_BRIDGE_MODEL_MODE=alias` restores alias-only mapping.
- `max_tokens` is enforced and yields `stop_reason: "max_tokens"`.
- `thinking` / `output_config.effort` map to `--effort`; real thinking blocks are returned when requested (simulated `<thinking>` prompting removed).
- `output_config.format` supported alongside `output_format`; structured output waits for the CLI's validation.
- New `GET /v1/models` and `GET /v1/models/{id}` (Models API format, paginated): the models the logged-in account can pick, read from the CLI without a model call, cached for `CC_BRIDGE_MODELS_TTL` (10m). `default` is accepted as a model alias.
- Native calls to client tools are passed through as `tool_use`; tool-enabled streams send plain-text replies live.
- Works as the API backend of Claude Code: replies with a message followed by tool calls (one or several) become `text` + `tool_use` blocks, also when streaming; `system`-role messages inside `messages` are merged into the system prompt instead of failing with 400.
- Every turn tells the model that environment details injected by the bridge's CLI (working directory, platform, account email) belong to the bridge host, so it uses the client's environment instead.
- `/models` and `/models/{id}` also work without the `/v1` prefix. Error responses are logged.
- Usage includes `cache_creation_input_tokens` and `cache_read_input_tokens`; `stop_reason` reflects the real value.
- Unit tests use a fake CLI that replays captured CLI output; integration tests cover text, streaming, images/PDF, structured output, tools, max_tokens, model fallback and thinking.

## 0.1.1 - 0.1.7

Testing GitHub Actions release workflow and auto-update for the macOS app.

## 0.1.0

Initial release.
