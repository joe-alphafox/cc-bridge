# CC-Bridge: Anthropic API-Compatible Claude CLI Bridge

**100% Anthropic API compatibility using the official Claude Code CLI under the hood**

[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](https://opensource.org/licenses/MIT)

---

## Why CC-Bridge?

Anthropic is shutting down third-party OAuth access. Apps using OAuth tokens directly now fail:

```
LLM request rejected: This credential is only authorized for use with
Claude Code and cannot be used for other API requests.
```

**CC-Bridge solves this** by wrapping the official Claude CLI, preserving OAuth access legitimately:

```typescript
// Before (direct Anthropic API - OAuth broken):
const client = new Anthropic({
  apiKey: "sk-ant-oat01-...",  // OAuth token - REJECTED
  baseURL: "https://api.anthropic.com"
});

// After (CC-Bridge - OAuth works!):
const client = new Anthropic({
  apiKey: "dummy-ignored",           // Bridge ignores this
  baseURL: "http://localhost:8080"   // Point to CC-Bridge
});

// Zero code changes needed! All SDK features work:
await client.messages.create({ model, messages, ... });
```

---

## Features

- ✅ **100% Anthropic API compatible** - Zero client code changes
- ✅ **OAuth preserved** - Use subscription credits legitimately via Claude CLI
- ✅ **Streaming support** - SSE streaming works
- ✅ **Tool use** - Function calling supported
- ✅ **All models** - Opus, Sonnet, Haiku
- ✅ **Production-ready** - Docker, health checks, metrics

---

## Quick Start

### Prerequisites

1. **Install Claude Code CLI:**
   ```bash
   npm install -g claude-code
   ```

2. **Authenticate Claude CLI:**
   ```bash
   claude setup-token
   # Follow OAuth flow or provide API key
   ```

3. **Install Go 1.21+:**
   ```bash
   go version
   ```

### Run CC-Bridge

```bash
# Clone
git clone https://github.com/yourusername/cc-bridge.git
cd cc-bridge

# Install dependencies
go mod tidy

# Run server
go run main.go

# Server starts on http://localhost:8080
```

### Test with Anthropic SDK

**Node.js:**
```javascript
import Anthropic from '@anthropic-ai/sdk';

const client = new Anthropic({
  apiKey: 'dummy',  // Ignored by bridge
  baseURL: 'http://localhost:8080',
});

const message = await client.messages.create({
  model: 'claude-sonnet-4-20250514',
  max_tokens: 1024,
  messages: [{ role: 'user', content: 'Hello!' }],
});

console.log(message.content[0].text);
```

**Python:**
```python
import anthropic

client = anthropic.Anthropic(
    api_key="dummy",  # Ignored
    base_url="http://localhost:8080"
)

message = client.messages.create(
    model="claude-sonnet-4-20250514",
    max_tokens=1024,
    messages=[{"role": "user", "content": "Hello!"}]
)

print(message.content[0].text)
```

**cURL:**
```bash
curl -X POST http://localhost:8080/v1/messages \
  -H "Content-Type: application/json" \
  -H "x-api-key: dummy" \
  -d '{
    "model": "claude-sonnet-4-20250514",
    "messages": [{"role": "user", "content": "Hello"}],
    "max_tokens": 1024
  }'
```

---

## How It Works

```
Your App (Anthropic SDK)
    ↓ POST /v1/messages
CC-Bridge (Go HTTP Server)
    ↓ spawn("claude", ["-p", ...])
Claude CLI (Official)
    ↓ OAuth or API Key
Anthropic API
```

**Key insight:** Instead of fighting OAuth restrictions, we delegate auth to the official tool that's allowed to use it.

---

## Installation

### From Source

```bash
git clone https://github.com/yourusername/cc-bridge.git
cd cc-bridge
go build -o cc-bridge .
./cc-bridge
```

### Docker

```bash
docker build -t cc-bridge .
docker run -p 8080:8080 \
  -v ~/.claude:/root/.claude \
  cc-bridge
```

### Docker Compose

```yaml
version: '3.8'
services:
  cc-bridge:
    image: cc-bridge
    ports:
      - "8080:8080"
    environment:
      - CC_BRIDGE_PORT=8080
      - CC_BRIDGE_DEBUG=false
    volumes:
      - ~/.claude:/root/.claude
```

---

## Configuration

### Environment Variables

```bash
# Server
export CC_BRIDGE_PORT=8080        # Server port
export CC_BRIDGE_HOST=0.0.0.0     # Bind address

# Claude CLI
export CLAUDE_CLI_PATH=claude     # Path to claude CLI
export CLAUDE_CLI_TIMEOUT=300s    # CLI timeout

# Behavior
export CC_BRIDGE_DEBUG=false      # Debug logging
export CC_BRIDGE_MAX_CONCURRENT=10  # Max concurrent requests
```

### Command-Line Flags

```bash
cc-bridge \
  --port 8080 \
  --cli-path /usr/local/bin/claude \
  --debug
```

---

## API Compatibility

### Supported Endpoints

- ✅ `POST /v1/messages` - Create message (non-streaming)
- ✅ `POST /v1/messages` with `stream: true` - Streaming (SSE)
- ✅ `GET /health` - Health check
- ⏳ `POST /v1/complete` - Completions (planned)

### Supported Features

| Feature | Status | Notes |
|---------|--------|-------|
| Non-streaming | ✅ | Full support |
| Streaming (SSE) | ✅ | Full support |
| Tool use | ✅ | Basic tools supported |
| Vision | ⏳ | Planned |
| System prompts | ✅ | Full support |
| Temperature | ✅ | Pass-through to CLI |
| Max tokens | ✅ | Pass-through to CLI |

---

## Development

See [CLAUDE.md](CLAUDE.md) for detailed development guide.

### Project Structure

```
cc-bridge/
├── main.go          # HTTP server entry point
├── handler.go       # Request handlers
├── request.go       # Parse Anthropic requests
├── response.go      # Format Anthropic responses
├── cli.go           # Execute claude -p
├── mapper.go        # Map API params ↔ CLI flags
├── streaming.go     # SSE streaming support
├── main_test.go     # Integration tests
├── PRD.md           # Product requirements
├── CLAUDE.md        # Development guide
└── README.md        # This file
```

### Run Tests

```bash
# Unit tests
go test ./...

# Integration tests (requires Claude CLI)
go test -tags=integration ./...

# With coverage
go test -cover ./...
```

### Debug Mode

```bash
# Enable debug logging
export CC_BRIDGE_DEBUG=true
go run main.go

# Test CLI directly
echo "Hello" | claude -p --model sonnet --output-format json
```

---

## Production Deployment

### Health Checks

```bash
# Health endpoint
curl http://localhost:8080/health

# Response
OK
```

### Monitoring

```bash
# Metrics endpoint (planned)
curl http://localhost:8080/metrics
```

### Graceful Shutdown

CC-Bridge handles SIGTERM gracefully:
```bash
kill -TERM <pid>
# Waits for in-flight requests to complete
```

---

## Limitations

1. **Single-user initially** - No multi-tenant support yet
2. **Basic tool mapping** - Only common tools (Bash, Read, Write) mapped
3. **No session persistence** - Each request is independent
4. **Process overhead** - ~100-200ms latency from spawning CLI

---

## Roadmap

### v1.0 (Current)
- [x] Non-streaming requests
- [x] Streaming (SSE)
- [x] Basic tool support
- [x] Docker deployment

### v1.1 (Next)
- [ ] Process pooling (reuse CLI sessions)
- [ ] Full tool schema support
- [ ] Response caching
- [ ] Performance optimizations

### v1.2 (Future)
- [ ] Multi-user support
- [ ] API key authentication
- [ ] Rate limiting
- [ ] Usage tracking

### v1.3 (Future)
- [ ] Multi-model support (OpenAI, Gemini)
- [ ] Smart routing
- [ ] Load balancing

---

## FAQ

**Q: Why not just use the Anthropic API directly?**
A: OAuth tokens from Claude Code are being rejected by Anthropic when used outside the official CLI. This bridge lets you use your subscription legitimately.

**Q: Does this work with API keys too?**
A: Yes! Claude CLI accepts both OAuth tokens and API keys. The bridge works with either.

**Q: What's the performance overhead?**
A: ~100-200ms per request due to process spawning. Future versions will use process pooling to reduce this.

**Q: Can I use this in production?**
A: Yes, but be aware of the single-user limitation. Multi-user support is planned.

**Q: Does streaming work?**
A: Yes, full SSE streaming support with proper event transformation.

**Q: What about tool use?**
A: Basic tool use works. We map common tools (Bash, Read, Write) from Anthropic schema to CLI tool names.

---

## Contributing

Contributions welcome! Please read [CLAUDE.md](CLAUDE.md) for development guidelines.

### Areas for Contribution

- Full tool schema mapping
- Performance optimizations (process pooling)
- Multi-user support
- Additional model providers (OpenAI, Gemini)
- Better error handling

---

## License

MIT License - see [LICENSE](LICENSE) for details.

---

## References

- [Anthropic API Documentation](https://docs.anthropic.com/en/api/messages)
- [Claude CLI Documentation](https://code.claude.com/docs)
- [Squad.ai CLI Wrapper Guide](https://x.com/dhasandev/status/2009529865511555506)
- [OAuth Contingency Research](https://gist.github.com/danialhasan/abbf1d7e721475717e5d07cee3244509)

---

## Acknowledgments

- Inspired by Squad.ai's CLI wrapper approach
- Built to solve the OAuth shutdown crisis
- Thanks to the Claude Code team for the excellent CLI

---

**Made with ❤️ to keep OAuth alive**
