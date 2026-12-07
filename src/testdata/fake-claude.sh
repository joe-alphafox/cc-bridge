#!/bin/sh
# Fake Claude CLI for unit tests: records its arguments, environment and
# stdin, then replays a captured stream-json fixture.
#   FAKE_CLI_LOG       file to append one line of arguments per call
#   FAKE_CLI_STDIN     file that receives stdin
#   FAKE_CLI_ENV       file that receives CLAUDE_CODE_MAX_OUTPUT_TOKENS
#   FAKE_CLI_FIXTURE   fixture to replay
#   FAKE_CLI_BAD_MODEL model value that replays FAKE_CLI_BAD_FIXTURE instead
#   FAKE_CLI_HANG      if set, keep running after the fixture (until killed)
model=""
prev=""
for a in "$@"; do
  [ "$prev" = "--model" ] && model="$a"
  prev="$a"
done
if [ -n "$FAKE_CLI_LOG" ]; then
  printf '%s' "$*" | tr '\n' ' ' >> "$FAKE_CLI_LOG"
  printf '\n' >> "$FAKE_CLI_LOG"
fi
if [ -n "$FAKE_CLI_STDIN" ]; then cat > "$FAKE_CLI_STDIN"; else cat > /dev/null; fi
[ -n "$FAKE_CLI_ENV" ] && printf '%s' "$CLAUDE_CODE_MAX_OUTPUT_TOKENS" > "$FAKE_CLI_ENV"
if [ -n "$FAKE_CLI_BAD_MODEL" ] && [ "$model" = "$FAKE_CLI_BAD_MODEL" ]; then
  cat "$FAKE_CLI_BAD_FIXTURE"
  exit 1
fi
cat "$FAKE_CLI_FIXTURE"
[ -n "$FAKE_CLI_HANG" ] && exec sleep 30
exit 0
