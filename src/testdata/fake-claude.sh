#!/bin/sh
# Fake Claude CLI for unit tests: records its arguments, environment and
# stdin, then replays a captured stream-json fixture.
#   FAKE_CLI_LOG       file to append one line of arguments per call
#   FAKE_CLI_STDIN     file that receives stdin (with --await-initialize: the
#                      user message line after the initialize request)
#   FAKE_CLI_INIT      file that receives the initialize request line
#                      (--await-initialize)
#   FAKE_CLI_INIT_ERROR  reject the initialize request with this message
#   FAKE_CLI_ENV       file that receives CLAUDE_CODE_MAX_OUTPUT_TOKENS
#   FAKE_CLI_FIXTURE   fixture to replay
#   FAKE_CLI_BAD_MODEL model value that replays FAKE_CLI_BAD_FIXTURE instead
#   FAKE_CLI_MCP_FIXTURE  with --mcp-config (client tools): replay this
#                      fixture instead and exit 1
#   FAKE_CLI_HANG      if set, keep running after the fixture (until killed)
#   FAKE_CLI_STDERR    write this to stderr and exit 1 without output
#   FAKE_CLI_SESSION   file that receives a copy of the --resume session file
#   FAKE_CLI_ENVALL    file that receives the CLAUDE_*/ENABLE_* environment
#   FAKE_CLI_MCP_OUT   with --mcp-config: send an MCP tools/list control
#                      request and save the bridge's reply here
#   FAKE_CLI_CONTROL_LOG  replay the fixture interactively: at each "#WAIT"
#                      line, read one line from stdin (a control response)
#                      and append it here; then wait to be killed. The rest
#                      of a "#RECORD" line is appended to the transcript
#                      (FAKE_CLI_PROJECTS), as the CLI writes it while running
#   FAKE_CLI_PROJECTS  without --no-session-persistence: print an init line
#                      with the session ID, then after the fixture write the
#                      transcript like the CLI (the resumed file, or
#                      <dir>/proj/<id>.jsonl for a new session): one assistant
#                      entry per content block of the fixture's message
model=""
resume=""
await=""
mcp=""
persist=1
prev=""
for a in "$@"; do
  [ "$prev" = "--model" ] && model="$a"
  [ "$prev" = "--resume" ] && resume="$a"
  [ "$a" = "--await-initialize" ] && await=1
  [ "$a" = "--mcp-config" ] && mcp=1
  [ "$a" = "--no-session-persistence" ] && persist=""
  prev="$a"
done
transcript=""
if [ -n "$persist" ] && [ -n "$FAKE_CLI_PROJECTS" ]; then
  if [ -n "$resume" ]; then
    sid=$(basename "$resume" .jsonl)
    transcript="$resume"
  else
    sid="fake-$$-$(date +%s)"
    mkdir -p "$FAKE_CLI_PROJECTS/proj"
    transcript="$FAKE_CLI_PROJECTS/proj/$sid.jsonl"
  fi
fi
# write_transcript appends the fixture's message to the transcript, one
# assistant entry per content block, after a short delay (the CLI writes its
# transcript after printing the reply). With FAKE_CLI_RECORD_USER, the user
# message read from stdin is recorded first, as it was sent, as the CLI does.
write_transcript() {
  [ -n "$transcript" ] || return 0
  sleep 0.2
  [ -n "$FAKE_CLI_RECORD_USER" ] && [ -n "$msg" ] && printf '%s\n' "$msg" >> "$transcript"
  id=$(grep -o '"id":"msg_[^"]*"' "$FAKE_CLI_FIXTURE" | head -1 | cut -d'"' -f4)
  n=$(grep -o '"type":"content_block_start","index":[0-9]*' "$FAKE_CLI_FIXTURE" | sed 's/.*://' | sort -n | tail -1)
  i=0
  while [ "$i" -le "${n:-0}" ]; do
    printf '{"type":"assistant","uuid":"u-%s-%s","sessionId":"%s","cwd":"/work","apiBlockIndex":%s,"message":{"id":"%s","role":"assistant","content":[]}}\n' "$$" "$i" "$sid" "$i" "$id" >> "$transcript"
    i=$((i + 1))
  done
}
if [ -n "$FAKE_CLI_LOG" ]; then
  printf '%s' "$*" | tr '\n' ' ' >> "$FAKE_CLI_LOG"
  printf '\n' >> "$FAKE_CLI_LOG"
fi
[ -n "$transcript" ] && printf '{"type":"system","subtype":"init","session_id":"%s"}\n' "$sid"
if [ -n "$await" ]; then
  # A model run: stdin starts with the initialize request, then the user
  # message unless the session file's last message is to be answered. Stdin
  # may stay open for control responses: do not wait for EOF.
  for f in "$FAKE_CLI_SESSION" "$FAKE_CLI_STDIN"; do [ -n "$f" ] && rm -f "$f"; done
  IFS= read -r init || exit 1
  [ -n "$FAKE_CLI_INIT" ] && printf '%s\n' "$init" > "$FAKE_CLI_INIT"
  if [ -n "$FAKE_CLI_INIT_ERROR" ]; then
    printf '{"type":"control_response","response":{"subtype":"error","request_id":"ccbridge_run","error":"%s"}}\n' "$FAKE_CLI_INIT_ERROR"
    exit 1
  fi
  echo '{"type":"control_response","response":{"subtype":"success","request_id":"ccbridge_run","response":{"commands":[]}}}'
  if [ "$CLAUDE_CODE_RESUME_INTERRUPTED_TURN" != 1 ]; then
    IFS= read -r msg || exit 1
    [ -n "$FAKE_CLI_STDIN" ] && printf '%s\n' "$msg" > "$FAKE_CLI_STDIN"
  fi
  [ -n "$resume" ] && [ -n "$FAKE_CLI_SESSION" ] && cp "$resume" "$FAKE_CLI_SESSION"
  if [ -n "$mcp" ] && [ -n "$FAKE_CLI_MCP_OUT" ]; then
    echo '{"type":"control_request","request_id":"req_1","request":{"subtype":"mcp_message","server_name":"client","message":{"jsonrpc":"2.0","id":1,"method":"tools/list"}}}'
    IFS= read -r reply
    printf '%s\n' "$reply" > "$FAKE_CLI_MCP_OUT"
  fi
elif [ -n "$FAKE_CLI_STDIN" ]; then cat > "$FAKE_CLI_STDIN"; else cat > /dev/null; fi
[ -n "$FAKE_CLI_ENVALL" ] && env | grep -E '^(CLAUDE_|ENABLE_)' | sort > "$FAKE_CLI_ENVALL"
[ -n "$FAKE_CLI_ENV" ] && printf '%s' "$CLAUDE_CODE_MAX_OUTPUT_TOKENS" > "$FAKE_CLI_ENV"
if [ -n "$FAKE_CLI_STDERR" ]; then
  printf '%s\n' "$FAKE_CLI_STDERR" >&2
  exit 1
fi
if [ -n "$FAKE_CLI_BAD_MODEL" ] && [ "$model" = "$FAKE_CLI_BAD_MODEL" ]; then
  cat "$FAKE_CLI_BAD_FIXTURE"
  exit 1
fi
if [ -n "$mcp" ] && [ -n "$FAKE_CLI_MCP_FIXTURE" ]; then
  cat "$FAKE_CLI_MCP_FIXTURE"
  exit 1
fi
if [ -n "$FAKE_CLI_CONTROL_LOG" ]; then
  while IFS= read -r line <&3; do
    if [ "$line" = "#WAIT" ]; then
      IFS= read -r reply || exit 1
      printf '%s\n' "$reply" >> "$FAKE_CLI_CONTROL_LOG"
    elif [ "${line#\#RECORD }" != "$line" ]; then
      [ -n "$transcript" ] && printf '%s\n' "${line#\#RECORD }" >> "$transcript"
    else
      printf '%s\n' "$line"
    fi
  done 3< "$FAKE_CLI_FIXTURE"
  exec sleep 30
fi
cat "$FAKE_CLI_FIXTURE"
write_transcript
[ -n "$FAKE_CLI_HANG" ] && exec sleep 30
exit 0
