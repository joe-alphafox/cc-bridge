package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

var debugMode = os.Getenv("CC_BRIDGE_DEBUG") == "true"

// maxBodyBytes bounds request bodies (base64 images and PDFs included).
const maxBodyBytes = 100 << 20

// debugLog prints debug messages if debug mode is enabled.
func debugLog(format string, args ...interface{}) {
	if debugMode {
		log.Printf("[DEBUG] "+format, args...)
	}
}

type server struct {
	cfg     Config
	sem     chan struct{}
	catalog modelCatalog
	stats   *serverStats
	usage   *usageTracker
	trace   traceState
}

func newServer(cfg Config) *server {
	if cfg.MaxConcurrency <= 0 {
		cfg.MaxConcurrency = 8
	}
	if cfg.ModelsTTL <= 0 {
		cfg.ModelsTTL = 10 * time.Minute
	}
	if cfg.SessionDir == "" {
		cfg.SessionDir = os.TempDir()
	}
	if cfg.QueueTimeout <= 0 {
		cfg.QueueTimeout = 60 * time.Second
	}
	return &server{cfg: cfg, sem: make(chan struct{}, cfg.MaxConcurrency), stats: newServerStats(), usage: newUsageTracker()}
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/v1/messages", s.requireAuth(http.HandlerFunc(s.handleMessages)))
	mux.Handle("/v1/models", s.requireAuth(http.HandlerFunc(s.handleModels)))
	mux.Handle("/v1/models/", s.requireAuth(http.HandlerFunc(s.handleModels)))
	// Some clients append /models to a base URL without /v1.
	mux.Handle("/models", s.requireAuth(http.HandlerFunc(s.handleModels)))
	mux.Handle("/models/", s.requireAuth(http.HandlerFunc(s.handleModels)))
	mux.Handle("/stats", s.requireAuth(http.HandlerFunc(s.handleStats)))
	mux.Handle("/usage", s.requireAuth(http.HandlerFunc(s.handleUsage)))
	mux.HandleFunc("/health", s.handleHealth)
	return mux
}

// requireAuth checks x-api-key or Authorization: Bearer when a key is configured.
func (s *server) requireAuth(next http.Handler) http.Handler {
	if s.cfg.APIKey == "" {
		return next
	}
	want := []byte(s.cfg.APIKey)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("x-api-key")
		if got == "" {
			if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
				got = strings.TrimPrefix(auth, "Bearer ")
			}
		}
		if subtle.ConstantTimeCompare([]byte(got), want) != 1 {
			writeErrorResponse(w, http.StatusUnauthorized, "authentication_error", "invalid x-api-key")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// errOverloaded is returned when no CLI slot frees up within QueueTimeout.
var errOverloaded = newAPIError(529, "overloaded_error", "The bridge is busy: all Claude CLI slots are in use. Try again shortly.")

// acquire waits for a free CLI slot, at most QueueTimeout (then
// errOverloaded, so clients retry instead of hanging) or until the client
// gives up.
func (s *server) acquire(ctx context.Context) error {
	select {
	case s.sem <- struct{}{}:
		return nil
	default:
	}
	s.stats.mu.Lock()
	s.stats.queued++
	s.stats.mu.Unlock()
	defer func() {
		s.stats.mu.Lock()
		s.stats.queued--
		s.stats.mu.Unlock()
	}()
	timer := time.NewTimer(s.cfg.QueueTimeout)
	defer timer.Stop()
	select {
	case s.sem <- struct{}{}:
		return nil
	case <-timer.C:
		return errOverloaded
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *server) release() { <-s.sem }

// handleMessages handles POST /v1/messages.
func (s *server) handleMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErrorResponse(w, http.StatusMethodNotAllowed, "invalid_request_error", "Method not allowed")
		return
	}

	var req AnthropicRequest
	body := http.MaxBytesReader(w, r.Body, maxBodyBytes)
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeErrorResponse(w, http.StatusRequestEntityTooLarge, "request_too_large", "Request body too large")
			return
		}
		writeErrorResponse(w, http.StatusBadRequest, "invalid_request_error", "Invalid JSON: "+err.Error())
		return
	}
	debugLog("Received request: model=%s, messages=%d, stream=%v, tools=%d", req.Model, len(req.Messages), req.Stream, len(req.Tools))

	if req.Model == "" {
		writeErrorResponse(w, http.StatusBadRequest, "invalid_request_error", "model: field required")
		return
	}
	if len(req.Messages) == 0 {
		writeErrorResponse(w, http.StatusBadRequest, "invalid_request_error", "messages: field required")
		return
	}

	messages, systemMessages := foldSystemMessages(req.Messages)
	if len(messages) == 0 {
		writeErrorResponse(w, http.StatusBadRequest, "invalid_request_error", "messages: at least one user or assistant message is required")
		return
	}
	system := strings.TrimSpace(strings.Join(append([]string{req.SystemText()}, systemMessages...), "\n\n"))
	if s.cfg.Trace {
		s.traceRequest(r, req, messages, withRelayNotice(system), countRole(req.Messages, "system"))
	}
	primary, fallback := resolveModel(req.Model, s.cfg.ModelMode)
	spec := runSpec{Model: primary, Effort: resolveEffort(req), MaxTokens: req.MaxTokens}
	opts := relayOptions{includeThinking: wantsThinking(req), thinkingUpdates: wantsThinkingUpdates(req)}

	if webSearchTool(req.Tools) != nil {
		s.handleWebSearch(w, r, req, messages, system, spec, fallback)
		return
	}

	toolsMode := HasToolsInRequest(req)
	forcedTool := toolsMode && ShouldUseToolSchema(req.ToolChoice)
	native := canUseSession(messages) && !forcedTool && !(toolsMode && s.cfg.ToolMode == "emulate")
	if !native {
		s.handleLegacy(w, r, req, messages, system, spec, fallback, opts)
		return
	}

	// Native mode: the conversation becomes a session file; client tools are
	// real tools served by the bridge's in-process MCP server.
	var tools []mcpTool
	if toolsMode {
		tools = clientMCPTools(req.Tools)
	}
	msgs, err := sessionMessages(messages, tools != nil)
	if err != nil {
		writeErrorResponse(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	path, err := writeSessionFile(s.cfg.SessionDir, s.cfg.cliWorkDir(), primary, msgs)
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, "api_error", "writing session file: "+err.Error())
		return
	}
	defer os.Remove(path)

	spec.Resume = path
	spec.ClientTools = tools
	spec.System = withRelayNotice(system)
	spec.Schema = req.JSONSchema()
	opts.schemaMode = spec.Schema != nil
	if tools != nil {
		opts.clientTools = map[string]string{}
		for _, t := range tools {
			opts.clientTools[t.Name] = clientToolName(t.Name)
		}
	}
	s.respond(w, r, req, spec, fallback, opts, false)
}

// handleLegacy answers requests the CLI cannot take as a session (assistant
// prefill) and forced tool_choice: the conversation is sent as a single user
// turn (a transcript) and tool use is emulated through the system prompt.
func (s *server) handleLegacy(w http.ResponseWriter, r *http.Request, req AnthropicRequest, messages []Message, system string, spec runSpec, fallback string, opts relayOptions) {
	content, err := buildUserContent(messages)
	if err != nil {
		writeErrorResponse(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	stdin, err := buildStdinMessage(content)
	if err != nil {
		writeErrorResponse(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	toolsMode := HasToolsInRequest(req)
	schema := req.JSONSchema()
	if toolsMode {
		system = GenerateToolSystemPrompt(req.Tools, system, req.ToolChoice)
		if schema == nil && ShouldUseToolSchema(req.ToolChoice) {
			schema = GenerateToolUseSchema(req.Tools, req.ToolChoice)
			system += "\n\n---\n\nDeliver the tool call JSON object by calling the StructuredOutput tool."
		}
		opts.clientTools = map[string]string{}
		for _, t := range req.Tools {
			opts.clientTools[t.Name] = t.Name
		}
	}
	spec.System = withRelayNotice(system)
	spec.Schema = schema
	spec.Stdin = stdin
	opts.schemaMode = schema != nil
	s.respond(w, r, req, spec, fallback, opts, toolsMode)
}

// respond runs the CLI and writes the response. emulatedTools converts tool
// call JSON in the reply into tool_use blocks.
func (s *server) respond(w http.ResponseWriter, r *http.Request, req AnthropicRequest, spec runSpec, fallback string, opts relayOptions, emulatedTools bool) {
	ctx := r.Context()
	rec := newRequestRecord(r, req)
	rec.mode = "native"
	if spec.Resume == "" {
		rec.mode = "legacy"
	}
	var err error
	defer func() { s.finishRequest(ctx, rec, err) }()

	if err = s.acquire(ctx); err != nil {
		s.writeAcquireError(w, ctx, err)
		return
	}
	defer s.release()

	// Streaming: relay events live. Emulated tool calls are converted as
	// soon as their text block ends.
	if req.Stream && !opts.schemaMode {
		sse := newSSESink(w)
		var sink eventSink = sse
		if emulatedTools {
			sink = newToolStreamer(sse)
		}
		if err = s.run(ctx, spec, fallback, opts, &meter{out: sink, rec: rec}); err != nil {
			s.logRunError(ctx, err)
			sse.fail(err)
		}
		return
	}

	// Everything else is collected first.
	col := newCollector()
	if err = s.run(ctx, spec, fallback, opts, col); err != nil {
		s.logRunError(ctx, err)
		writeAPIError(w, asAPIError(err))
		return
	}
	resp := col.response()
	if emulatedTools {
		resp = applyToolEmulation(resp)
	}
	rec.observeResponse(resp)
	if req.Stream {
		if err = emitFullMessage(newSSESink(w), resp); err != nil {
			s.logRunError(ctx, err)
		}
		return
	}
	writeJSON(w, resp)
}

// writeAcquireError answers a request that got no CLI slot.
func (s *server) writeAcquireError(w http.ResponseWriter, ctx context.Context, err error) {
	if ctx.Err() != nil {
		return // client went away while queued
	}
	writeAPIError(w, asAPIError(err))
}

func (s *server) logRunError(ctx context.Context, err error) {
	if ctx.Err() != nil {
		debugLog("Request cancelled by client: %v", err)
		return
	}
	log.Printf("Request failed: %v", err)
}

// run executes the request, retrying once with the family alias when the
// exact model ID is unknown to the CLI and nothing has been sent yet.
func (s *server) run(ctx context.Context, spec runSpec, fallback string, opts relayOptions, sink eventSink) error {
	emitted, err := s.runOnce(ctx, spec, opts, sink)
	if err != nil && !emitted && fallback != "" && fallback != spec.Model && isModelNotFound(err) {
		log.Printf("Model %q not available, retrying with %q", spec.Model, fallback)
		spec.Model = fallback
		_, err = s.runOnce(ctx, spec, opts, sink)
	}
	return err
}

// runOnce runs the CLI once and relays a single assistant message to sink.
// It reports whether anything was sent to sink.
func (s *server) runOnce(ctx context.Context, spec runSpec, opts relayOptions, sink eventSink) (bool, error) {
	p, err := startCLI(ctx, s.cfg, spec)
	if err != nil {
		return false, err
	}
	// Stop the CLI as soon as we are done with it. The CLI would otherwise
	// keep going (e.g. auto-continue after max_tokens), spending quota.
	defer p.stop()

	// In schema mode the reply is buffered per attempt, because the CLI may
	// reject the structured output and let the model try again.
	attemptSink := sink
	var attempt *collector
	if opts.schemaMode {
		attempt = newCollector()
		attemptSink = attempt
	}
	rl := newRelay(attemptSink, opts)
	emitted := func() bool { return !opts.schemaMode && rl.started }

	commit := func(stop string) (bool, error) {
		if err := rl.finish(stop); err != nil {
			return true, err
		}
		if attempt != nil {
			return true, emitFullMessage(sink, attempt.response())
		}
		return true, nil
	}

	// Schema mode bookkeeping: the CLI reports whether it accepted the
	// structured output (a "user" tool_result line) around the end of the
	// API call that produced it; act once both are known.
	var verdict *bool        // CLI verdict on the latest structured output
	awaitingVerdict := false // message ended with the structured output call
	resolve := func(ok bool) (done, final bool, err error) {
		if ok {
			done, err := commit("end_turn")
			return done, true, err
		}
		debugLog("Structured output rejected by the CLI, waiting for a retry")
		attempt = newCollector()
		rl.reset(attempt)
		verdict, awaitingVerdict = nil, false
		return false, false, nil
	}

	errKind := "" // error kind of the last assistant line
	for {
		line, err := p.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return emitted(), newAPIError(500, "api_error", "reading Claude CLI output: "+err.Error())
		}
		s.usage.observe(line, &errKind)

		switch line.Type {
		case "stream_event":
			ended, err := rl.handle(line.Event)
			if err != nil {
				return emitted(), err // client write failed
			}
			if !ended {
				continue
			}
			if rl.sawClientTool {
				// The model called a client tool natively; hand it over
				// before the CLI reports it as unknown.
				return commit("tool_use")
			}
			if opts.schemaMode && !rl.sawStructure && (rl.stopReason == "end_turn" || rl.stopReason == "") {
				// The model answered in plain text; the CLI will ask it again
				// to use the StructuredOutput tool.
				debugLog("No structured output yet, waiting for the CLI to enforce it")
				attempt = newCollector()
				rl.reset(attempt)
				verdict, awaitingVerdict = nil, false
				continue
			}
			if opts.schemaMode && rl.stopReason == "tool_use" && rl.sawStructure {
				if verdict != nil {
					if done, fin, err := resolve(*verdict); fin {
						return done, err
					}
					continue
				}
				awaitingVerdict = true
				continue
			}
			return commit("")

		case "user":
			if !opts.schemaMode {
				continue
			}
			ok, isResult := structuredToolResult(line.Message)
			if !isResult {
				continue
			}
			if awaitingVerdict {
				if done, fin, err := resolve(ok); fin {
					return done, err
				}
				continue
			}
			verdict = &ok

		case "result":
			if line.IsError {
				return emitted(), s.usage.resultError(line, errKind)
			}
			if !rl.hasBlock {
				text := line.Result
				if opts.schemaMode && len(line.StructuredOutput) > 0 && string(line.StructuredOutput) != "null" {
					text = string(line.StructuredOutput)
				}
				if err := rl.synthesizeText(text); err != nil {
					return emitted(), err
				}
			}
			stop := line.StopReason
			if opts.schemaMode {
				stop = "end_turn"
			}
			return commit(stop)
		}
	}

	if ctx.Err() != nil {
		return emitted(), ctx.Err()
	}
	return emitted(), p.exitError()
}

// structuredToolResult inspects a CLI "user" line for the result of the
// StructuredOutput tool. ok is false when the CLI rejected the output.
func structuredToolResult(raw json.RawMessage) (ok bool, isResult bool) {
	var msg struct {
		Content []struct {
			Type    string `json:"type"`
			IsError bool   `json:"is_error"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &msg) != nil {
		return false, false
	}
	for _, c := range msg.Content {
		if c.Type == "tool_result" {
			return !c.IsError, true
		}
	}
	return false, false
}

// handleHealth handles GET /health: 503 when the latest self-check failed
// (details on /stats, which requires the API key).
func (s *server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if c := s.lastCheck(); c != nil && !c.OK {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte("UNHEALTHY: self-check failed at " + c.CheckedAt.UTC().Format(time.RFC3339)))
		return
	}
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("OK"))
}

// writeErrorResponse writes an Anthropic-formatted error response.
// writeAPIError writes ae as an Anthropic error response.
func writeAPIError(w http.ResponseWriter, ae *apiError) {
	if ae.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(ae.RetryAfter))
	}
	writeErrorResponse(w, ae.Status, ae.Type, ae.Message)
}

func writeErrorResponse(w http.ResponseWriter, statusCode int, errorType, message string) {
	if statusCode != http.StatusUnauthorized {
		log.Printf("Responding %d %s: %s", statusCode, errorType, truncate(message, 300))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	resp := ErrorResponse{Type: "error", Error: ErrorDetail{Type: errorType, Message: message}}
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		log.Printf("Error encoding error response: %v", err)
	}
}
