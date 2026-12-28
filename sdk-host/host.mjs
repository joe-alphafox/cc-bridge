// Runs Claude Agent SDK sessions for the bridge's SDK backend (src/sdkhost.go).
//
// The bridge starts one host process and talks to it in JSON lines. It writes
// commands to stdin:
//
//   {op:"open", id, spec}         start a session (spec: see sessionOptions)
//   {op:"user", id, message}      send the next user message to a session
//   {op:"results", id, results}   tool results by tool_use ID, as MCP results
//   {op:"close", id}              kill the session's Claude Code process
//   {op:"init", id, spec}         report the initialize response, then close
//   {op:"usage", id, spec}        report the account's usage windows, then close
//
// and reads from stdout {id, line} for every SDK message, and one final
// {id, closed:true, error?, stderr?} per session.
//
// Client tools never run here. The model's calls wait in canUseTool until the
// bridge delivers the client's results, which are then the tools' output.

import { spawn } from 'node:child_process';
import { createInterface } from 'node:readline';
import { Transform } from 'node:stream';
import { query } from '@anthropic-ai/claude-agent-sdk';
import { Server } from '@modelcontextprotocol/sdk/server/index.js';
import { CallToolRequestSchema, ListToolsRequestSchema } from '@modelcontextprotocol/sdk/types.js';

const CLIENT_SERVER = 'client';
const TOOL_USE_ID = 'claudecode/toolUseId';
const STDERR_TAIL = 8 * 1024;

// stdout carries the protocol: nothing else may write to it.
for (const level of ['log', 'info', 'debug']) console[level] = console.error;

const sessions = new Map();

function send(message) {
  process.stdout.write(JSON.stringify(message) + '\n');
}

// InputQueue is the session's prompt: an async iterable that stays open, so
// the Claude Code process keeps waiting for the next user message.
class InputQueue {
  #items = [];
  #wake = null;
  #ended = false;

  push(item) {
    this.#items.push(item);
    this.#wake?.();
  }

  end() {
    this.#ended = true;
    this.#wake?.();
  }

  async *[Symbol.asyncIterator]() {
    for (;;) {
      while (this.#items.length > 0) yield this.#items.shift();
      if (this.#ended) return;
      await new Promise((resolve) => { this.#wake = resolve; });
      this.#wake = null;
    }
  }
}

// Results holds the client's tool results until Claude Code asks for them.
class Results {
  #values = new Map();
  #waiting = new Map();

  deliver(results) {
    for (const [id, result] of Object.entries(results)) {
      this.#values.set(id, result);
      this.#waiting.get(id)?.();
      this.#waiting.delete(id);
    }
  }

  // arrived resolves once the result of call id is here.
  arrived(id, signal) {
    if (this.#values.has(id)) return Promise.resolve();
    return new Promise((resolve, reject) => {
      this.#waiting.set(id, resolve);
      signal?.addEventListener('abort', () => {
        this.#waiting.delete(id);
        reject(new Error('aborted'));
      }, { once: true });
    });
  }

  take(id) {
    const result = this.#values.get(id);
    this.#values.delete(id);
    return result;
  }
}

// clientToolServer offers the client's tools with their JSON schemas as they
// are (the SDK's tool() helper only takes Zod shapes).
function clientToolServer(tools, results) {
  const server = new Server({ name: CLIENT_SERVER, version: '1.0.0' }, { capabilities: { tools: {} } });
  server.setRequestHandler(ListToolsRequestSchema, async () => ({ tools }));
  server.setRequestHandler(CallToolRequestSchema, async (request) => {
    const result = results.take(request.params._meta?.[TOOL_USE_ID]);
    return result ?? {
      isError: true,
      content: [{ type: 'text', text: 'Client tools run on the API client, not on the bridge.' }],
    };
  });
  return server;
}

// The Agent SDK sends the structured-output schema in its initialize request
// and also as a --json-schema argv element. Linux limits one argv string to
// 128 KiB, so keep the schema in initialize only, as the CLI backend does.
function withoutJSONSchemaArgument(args) {
  const filtered = [];
  for (let i = 0; i < args.length; i++) {
    if (args[i].startsWith('--json-schema=')) continue;
    if (args[i] === '--json-schema') { i++; continue; }
    filtered.push(args[i]);
  }
  return filtered;
}

// Stop reasons after which Claude Code goes on by itself, with another API
// request, while the bridge's reply ends there.
const CUT_OFF = ['max_tokens', 'model_context_window_exceeded'];
const CUT_OFF_LINE_MAX = 64 * 1024; // a message_delta line is far smaller

function isCutOff(line) {
  if (!line.includes('"message_delta"') || !CUT_OFF.some((r) => line.includes(`"${r}"`))) return false;
  try {
    const { type, event } = JSON.parse(line);
    return type === 'stream_event' && event?.type === 'message_delta' && CUT_OFF.includes(event.delta?.stop_reason);
  } catch {
    return false;
  }
}

// watchCutOff passes Claude Code's output on and calls stop as soon as it
// says that the reply was cut off. Waiting for the bridge to read that line
// and send a close command leaves Claude Code time to send its next request.
function watchCutOff(stop) {
  let parts = []; // the line being received; null once it is too long
  let size = 0;
  return new Transform({
    transform(chunk, _encoding, done) {
      let start = 0;
      for (let end; (end = chunk.indexOf(10, start)) >= 0; start = end + 1) {
        if (parts && size + end - start <= CUT_OFF_LINE_MAX) {
          parts.push(chunk.subarray(start, end));
          if (isCutOff(Buffer.concat(parts).toString())) stop();
        }
        parts = [];
        size = 0;
      }
      size += chunk.length - start;
      if (size > CUT_OFF_LINE_MAX) parts = null;
      else parts?.push(chunk.subarray(start));
      done(null, chunk);
    },
  });
}

function sessionOptions(session, spec) {
  // Always the machine's Claude Code CLI (the bridge resolves it and passes
  // its path). Never the copy bundled with the Agent SDK: Cindy runs the
  // machine's CLI too, and both sides of a comparison must use the same one.
  if (!spec.executable) throw new Error('the SDK backend needs the machine Claude Code CLI (CLAUDE_CLI_PATH)');
  const clientTools = spec.tools ?? null;
  const names = new Set((clientTools ?? []).map((t) => t.name));
  const options = {
    model: spec.model,
    cwd: spec.cwd,
    env: spec.env,
    includePartialMessages: true,
    // Nothing on this machine configures a session.
    settingSources: [],
    strictMcpConfig: true,
    // Built-in tools stay off unless the run needs one (web search).
    tools: spec.builtinTools ?? [],
    allowedTools: spec.builtinTools ?? [],
    permissionMode: clientTools ? 'default' : 'dontAsk',
    persistSession: spec.persist === true,
    // Client text is data: "@path" must not attach a file of this machine and
    // "/name" must not run a command.
    verbatimPrompts: spec.verbatim !== false,
    // Without a title Claude Code asks the model for one (a billed request).
    title: 'cc-bridge',
    extraArgs: { 'disable-slash-commands': null },
    systemPrompt: spec.systemMode === 'claude_code'
      ? { type: 'preset', preset: 'claude_code', append: spec.system }
      : spec.system,
    stderr: (data) => { session.stderr = (session.stderr + data).slice(-STDERR_TAIL); },
    pathToClaudeCodeExecutable: spec.executable,
    spawnClaudeCodeProcess: ({ command, args, cwd, env }) => {
      const child = spawn(command, withoutJSONSchemaArgument(args), { cwd, env, stdio: ['pipe', 'pipe', 'pipe'], windowsHide: true });
      child.stderr.on('data', (data) => options.stderr(String(data)));
      session.child = child;
      // A web search may need the request that follows: src/websearch.go
      // decides when it ends.
      if (!spec.builtinTools?.length) child.stdout = child.stdout.pipe(watchCutOff(() => child.kill('SIGKILL')));
      if (session.closed) child.kill('SIGKILL');
      return child;
    },
  };
  if (spec.effort) options.effort = spec.effort;
  if (spec.thinkingDisplay) options.extraArgs['thinking-display'] = spec.thinkingDisplay;
  if (spec.schema) options.outputFormat = { type: 'json_schema', schema: spec.schema };
  if (spec.resume) options.resume = spec.resume;
  if (clientTools) {
    // The SDK names its in-process servers only in the initialize request.
    // Claude Code (seen with 2.1.358) re-runs an interrupted turn (tool
    // results in a resumed session) before it has their tools, and tells the
    // model "You have no tools that can run commands or read or write files",
    // although the request carries them. Declared at start, as the CLI
    // backend does, the server's tools are there for that turn.
    options.extraArgs['mcp-config'] = JSON.stringify({
      mcpServers: { [CLIENT_SERVER]: { type: 'sdk', name: CLIENT_SERVER } },
    });
    options.mcpServers = {
      [CLIENT_SERVER]: { type: 'sdk', name: CLIENT_SERVER, instance: clientToolServer(clientTools, session.results) },
    };
    options.canUseTool = async (name, input, { toolUseID, signal }) => {
      if (!names.has(name)) return { behavior: 'deny', message: 'Not a client tool.' };
      await session.results.arrived(toolUseID, signal);
      return { behavior: 'allow', updatedInput: input };
    };
  }
  return options;
}

function open(id, spec) {
  const session = { input: new InputQueue(), results: new Results(), child: null, closed: false, stderr: '', query: null };
  sessions.set(id, session);
  if (spec.message) session.input.push(spec.message);
  session.query = query({ prompt: session.input, options: sessionOptions(session, spec) });
  return session;
}

// usage asks the SDK for the same structured /usage data as the CLI backend,
// without a model call. The bridge filters it and sends the usual CLI-shaped
// control response to its clients.
async function reportUsage(id, spec) {
  let session = null;
  let error;
  try {
    session = open(id, spec);
    const response = await session.query.usage_EXPERIMENTAL_MAY_CHANGE_DO_NOT_RELY_ON_THIS_API_YET({ skipBehaviors: true });
    send({
      id,
      line: {
        type: 'control_response',
        response: { subtype: 'success', request_id: 'ccbridge_usage', response },
      },
    });
  } catch (e) {
    error = String(e?.message ?? e);
  }
  const current = session ?? sessions.get(id) ?? null;
  if (current) {
    close(current);
    sessions.delete(id);
  }
  send({ id, closed: true, error, stderr: current?.stderr || undefined });
}

async function pump(id, session) {
  let error;
  try {
    for await (const line of session.query) send({ id, line });
  } catch (e) {
    error = String(e?.message ?? e);
  }
  close(session);
  sessions.delete(id);
  send({ id, closed: true, error, stderr: session.stderr || undefined });
}

// close kills Claude Code outright: ending gracefully, it could still send
// background requests, and it would record an aborted result for a tool call
// that waits for the client.
function close(session) {
  if (session.closed) return;
  session.closed = true;
  session.child?.kill('SIGKILL');
  session.input.end();
  try {
    session.query?.close();
  } catch (e) {
    console.error('closing session:', e);
  }
}

async function reportInit(id, session) {
  let error;
  try {
    const response = await session.query.initializationResult();
    send({ id, line: { type: 'control_response', response: { subtype: 'success', response } } });
  } catch (e) {
    error = String(e?.message ?? e);
  }
  close(session);
  sessions.delete(id);
  send({ id, closed: true, error, stderr: session.stderr || undefined });
}

function handle({ op, id, spec, message, results }) {
  if (op === 'usage') {
    reportUsage(id, spec);
    return;
  }
  if (op === 'open' || op === 'init') {
    let session;
    try {
      session = open(id, spec);
    } catch (e) {
      sessions.delete(id);
      send({ id, closed: true, error: String(e?.message ?? e) });
      return;
    }
    (op === 'open' ? pump : reportInit)(id, session);
    return;
  }
  const session = sessions.get(id);
  if (!session) return; // ended meanwhile; the bridge got its closed message
  if (op === 'user') session.input.push(message);
  else if (op === 'results') session.results.deliver(results);
  else if (op === 'close') close(session);
}

function shutdown() {
  for (const session of sessions.values()) session.child?.kill('SIGKILL');
  process.exit(0);
}

// A failed session must not take the others with it.
process.on('unhandledRejection', (e) => console.error('unhandled rejection:', e));
process.on('SIGTERM', shutdown);
process.on('SIGINT', shutdown);

const commands = createInterface({ input: process.stdin, crlfDelay: Infinity });
commands.on('line', (line) => {
  if (line.trim() === '') return;
  try {
    handle(JSON.parse(line));
  } catch (e) {
    console.error('bad command:', e);
  }
});
commands.on('close', shutdown); // the bridge is gone

send({ ready: true });
