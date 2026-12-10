#!/bin/sh
# Fake Claude CLI for unit tests: records its arguments, environment and
# stdin, then replays a captured stream-json fixture.
#   FAKE_CLI_LOG       file to append one line of arguments per call
#   FAKE_CLI_STDIN     file that receives stdin
#   FAKE_CLI_ENV       file that receives CLAUDE_CODE_MAX_OUTPUT_TOKENS
#   FAKE_CLI_FIXTURE   fixture to replay
#   FAKE_CLI_BAD_MODEL model value that replays FAKE_CLI_BAD_FIXTURE instead
#   FAKE_CLI_HANG      if set, keep running after the fixture (until killed)
#   FAKE_CLI_SESSION   file that receives a copy of the --resume session file
#   FAKE_CLI_ENVALL    file that receives the CLAUDE_*/ENABLE_* environment
#   FAKE_CLI_MCP_OUT   with --resume: send an MCP tools/list control request
#                      and save the bridge's reply here
#   FAKE_CLI_CONTROL_LOG  replay the fixture interactively: at each "#WAIT"
#                      line, read one line from stdin (a control response)
#                      and append it here; then wait to be killed
model=""
resume=""
prev=""
for a in "$@"; do
  [ "$prev" = "--model" ] && model="$a"
  [ "$prev" = "--resume" ] && resume="$a"
  prev="$a"
done
if [ -n "$FAKE_CLI_LOG" ]; then
  printf '%s' "$*" | tr '\n' ' ' >> "$FAKE_CLI_LOG"
  printf '\n' >> "$FAKE_CLI_LOG"
fi
if [ -n "$resume" ]; then
  # Native mode: stdin stays open for control responses; do not wait for EOF.
  [ -n "$FAKE_CLI_SESSION" ] && cp "$resume" "$FAKE_CLI_SESSION"
  if [ -n "$FAKE_CLI_MCP_OUT" ]; then
    echo '{"type":"control_request","request_id":"req_1","request":{"subtype":"mcp_message","server_name":"client","message":{"jsonrpc":"2.0","id":1,"method":"tools/list"}}}'
    IFS= read -r reply
    printf '%s\n' "$reply" > "$FAKE_CLI_MCP_OUT"
  fi
elif [ -n "$FAKE_CLI_STDIN" ]; then cat > "$FAKE_CLI_STDIN"; else cat > /dev/null; fi
[ -n "$FAKE_CLI_ENVALL" ] && env | grep -E '^(CLAUDE_|ENABLE_)' | sort > "$FAKE_CLI_ENVALL"
[ -n "$FAKE_CLI_ENV" ] && printf '%s' "$CLAUDE_CODE_MAX_OUTPUT_TOKENS" > "$FAKE_CLI_ENV"
if [ -n "$FAKE_CLI_BAD_MODEL" ] && [ "$model" = "$FAKE_CLI_BAD_MODEL" ]; then
  cat "$FAKE_CLI_BAD_FIXTURE"
  exit 1
fi
if [ -n "$FAKE_CLI_CONTROL_LOG" ]; then
  while IFS= read -r line <&3; do
    if [ "$line" = "#WAIT" ]; then
      IFS= read -r reply || exit 1
      printf '%s\n' "$reply" >> "$FAKE_CLI_CONTROL_LOG"
    else
      printf '%s\n' "$line"
    fi
  done 3< "$FAKE_CLI_FIXTURE"
  exec sleep 30
fi
cat "$FAKE_CLI_FIXTURE"
[ -n "$FAKE_CLI_HANG" ] && exec sleep 30
exit 0
