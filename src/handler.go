package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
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
	parks   *parkPool
	// transcripts are the CLI's own transcripts kept for reuse.
	transcripts *transcriptStore
	// residents are SDK sessions kept alive between user turns.
	residents *residentPool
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
	if cfg.SDK == nil || cfg.TranscriptMax <= 0 {
		cfg.ResidentMax = 0 // a session is recognised by its transcript's key
	}
	return &server{cfg: cfg, sem: make(chan struct{}, cfg.MaxConcurrency), stats: newServerStats(), usage: newUsageTracker(),
		parks: newParkPool(cfg.ParkMax, cfg.ParkTTL), transcripts: newTranscriptStore(cfg.TranscriptMax, cfg.TranscriptTTL),
		residents: newResidentPool(cfg.ResidentMax, cfg.ResidentTTL)}
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/v1/messages", s.requireAuth(http.HandlerFunc(s.handleMessages)))
	mux.Handle("/v1/messages/count_tokens", s.requireAuth(http.HandlerFunc(s.handleCountTokens)))
	mux.Handle("/v1/models", s.requireAuth(http.HandlerFunc(s.handleModels)))
	mux.Handle("/v1/models/", s.requireAuth(http.HandlerFunc(s.handleModels)))
	// Some clients append /models to a base URL without /v1.
	mux.Handle("/models", s.requireAuth(http.HandlerFunc(s.handleModels)))
	mux.Handle("/models/", s.requireAuth(http.HandlerFunc(s.handleModels)))
	mux.Handle("/stats", s.requireAuth(http.HandlerFunc(s.handleStats)))
	mux.Handle("/usage", s.requireAuth(http.HandlerFunc(s.handleUsage)))
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/", handleNotFound)
	return withRequestID(mux)
}

// withRequestID gives every response a request-id header, as the Messages API
// does, so a client's error report names the request in the bridge's log.
// Error bodies repeat it as request_id (writeErrorResponse, sseSink.fail).
func withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("request-id", "req_"+randomID(24))
		next.ServeHTTP(w, r)
	})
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
	var body io.Reader = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	var raw []byte
	if s.cfg.Trace {
		var err error
		if raw, err = io.ReadAll(body); err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				writeErrorResponse(w, http.StatusRequestEntityTooLarge, "request_too_large", "Request body too large")
				return
			}
			writeErrorResponse(w, http.StatusBadRequest, "invalid_request_error", "Reading body: "+err.Error())
			return
		}
		body = bytes.NewReader(raw)
	}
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
		traceShape(r, raw)
	}
	primary, fallback := resolveModel(req.Model, s.cfg.ModelMode)
	if primary == "" {
		writeErrorResponse(w, http.StatusNotFound, "not_found_error", "model: "+req.Model)
		return
	}
	if wantsContext1M(r.Header) {
		primary, fallback = with1MContext(primary), with1MContext(fallback)
	}
	spec := runSpec{Model: primary, Effort: resolveEffort(req), ThinkingDisplay: thinkingDisplay(req), MaxTokens: req.MaxTokens,
		ClientClaudeCode: hasClaudeCodeSystemPrompt(req.SystemText())}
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
	// real tools served by the bridge's in-process MCP server. The spec and
	// options as they are now answer the request in legacy mode if the API
	// refuses the native run's tool names (see respond).
	legacySpec, legacyOpts := spec, opts
	var tools []mcpTool
	if toolsMode {
		tools = clientMCPTools(req.Tools)
	}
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

	// The CLI's transcript of this run is kept for the conversation's next
	// request (transcripts.go). reuseKey is the key the previous request
	// registered if this history is its messages plus its reply.
	var tr *transcriptTicket
	reuseKey := ""
	if s.transcripts.enabled() && !opts.schemaMode {
		tr = &transcriptTicket{model: spec.Model, nativeTools: tools != nil, messages: messages}
		if s.cfg.SDK != nil {
			// The prompt mode decides what the session records as its system
			// prompt, so a conversation in another mode is another one.
			tr.system = s.cfg.SDK.systemPromptMode(spec) + "\x00" + spec.System
		}
		spec.Persist = true
		if n := len(messages); n >= 2 && messages[n-2].Role == "assistant" {
			reuseKey = tr.key(messages[:n-1])
		}
		defer tr.release(s.cfg.ProjectsDir)
	}
	resident := tr != nil && s.residents.enabled()
	// takeTranscript claims the previous request's transcript, stopping a
	// parked CLI or resident session still attached to it.
	takeTranscript := func() string {
		if reuseKey == "" {
			return ""
		}
		e := s.transcripts.take(reuseKey)
		if e == nil {
			return ""
		}
		if e.parkCalls != "" {
			s.parks.cancel(e.parkCalls)
		}
		ok := e.wait(r.Context().Done())
		// A resident run can be claimed by another request after takeTranscript
		// looked it up: s.residents.take may have removed it in between. Only
		// the request that actually removes the run may use its transcript;
		// otherwise two processes would resume and write the same path. An
		// expired run was not claimed, so its transcript is still safe to use.
		if e.resident != nil && !s.residents.release(e.resident) && s.residents.taken(e.resident) {
			return ""
		}
		if !ok {
			return ""
		}
		return e.path
	}
	// followTranscript lets a CLI that is still running (parked or resident)
	// write on in the transcript kept for it.
	followTranscript := func() {
		if tr == nil {
			return
		}
		tr.lost = true
		if reuseKey == "" {
			return
		}
		if e := s.transcripts.take(reuseKey); e != nil && e.wait(r.Context().Done()) {
			// The CLI writes its next reply only once it has the client's
			// message: it follows what the file holds now.
			if fi, err := os.Stat(e.path); err == nil {
				tr.path, tr.size, tr.lost = e.path, fi.Size(), false
			}
		}
	}

	// A follow-up with the results of a parked run's tool calls continues
	// that run; the conversation is then handed over in full only when
	// nothing is waiting for it.
	var park *parkTicket
	if tools != nil && !opts.schemaMode && s.parks.enabled() {
		if calls, results, prefix, ok := toolFollowUp(messages); ok {
			if run := s.parks.take(calls, parkKey(spec, opts, prefix)); run != nil {
				next := &parkTicket{key: parkKey(spec, opts, messages), transcript: tr, resident: resident}
				followTranscript()
				if s.respondParked(w, r, req, run, results, opts, next) {
					return
				}
				if tr != nil {
					tr.lost = false // the next process writes its own
				}
			}
		}
		park = &parkTicket{key: parkKey(spec, opts, messages)}
	}
	if tr != nil {
		if park == nil {
			park = &parkTicket{} // no parking, transcript only
		}
		park.transcript = tr
		park.resident = resident
	}

	msgs, err := sessionMessages(messages, tools != nil)
	if err != nil {
		writeErrorResponse(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	last := msgs[len(msgs)-1]
	// A new user message for a session that still runs goes to that session.
	if resident && reuseKey != "" && !hasToolResult(last.content) {
		if run := s.residents.take(reuseKey, residentSettings(spec), r.Context().Done()); run != nil {
			followTranscript()
			if s.respondResident(w, r, req, run, last.content, opts, park) {
				return
			}
			// What the session recorded of this message must not be resumed.
			tr.rewind()
			tr.lost = false // the next process writes its own
		}
	}
	if tr != nil && tr.path == "" {
		tr.path = takeTranscript()
	}
	if tr != nil && tr.path != "" {
		if err := s.resumeTranscript(&spec, tr.path, last); err != nil {
			log.Printf("Transcript %s not resumed (%v), writing the session file", filepath.Base(tr.path), err)
			removeTranscript(tr.path)
			tr.path = ""
		}
	}
	if spec.Resume == "" {
		// The cache marker may only reach a single API call: client tools
		// (parking) and structured output can make the CLI call again.
		var marker map[string]interface{}
		if tools == nil && !opts.schemaMode && (!resident || len(last.content) > 1) {
			marker = clientPrefixMarker(s.cfg.CacheTTL)
		}
		path, marked, err := prepareSession(&spec, s.cfg.SessionDir, s.cfg.cliWorkDir(), msgs, marker)
		if err != nil {
			writeErrorResponse(w, http.StatusInternalServerError, "api_error", "writing session file: "+err.Error())
			return
		}
		if s.cfg.Trace {
			traceMarker(r, marked, tools != nil, opts.schemaMode, marker == nil, msgs)
		}
		if tr != nil {
			tr.marked = marked
			tr.path = path // the CLI's transcript of this run
			if marked {
				// A session's second request would carry the marker as a
				// fifth breakpoint, so this one ends with its reply. Only a
				// message of several blocks can grow by blocks and use the
				// marker: a chat's first message stays resident.
				park.resident = false
			}
		} else if path != "" {
			defer os.Remove(path)
		}
	}
	if tr != nil && tr.path != "" {
		if fi, err := os.Stat(tr.path); err == nil {
			tr.size = fi.Size()
		}
	}
	if s.respond(w, r, req, spec, fallback, opts, false, park) {
		log.Printf("Tool names must be unique: answering in legacy mode; request tools (%d): %s", len(req.Tools), toolNamesForLog(req.Tools))
		s.handleLegacy(w, r, req, messages, system, legacySpec, fallback, legacyOpts)
	}
}

// resumeTranscript sets spec up to answer the last message on the CLI's own
// transcript at path: a user message goes on stdin; tool results are
// appended to the transcript and answered as an interrupted turn (as with a
// session file whose last message carries tool results).
func (s *server) resumeTranscript(spec *runSpec, path string, last sessionMessage) error {
	if last.role != "user" {
		return errors.New("the last message is not a user message")
	}
	if hasToolResult(last.content) {
		content := append(append([]map[string]interface{}{}, last.content...), hostNote(s.cfg.cliWorkDir(), true))
		if err := appendToolResults(path, content); err != nil {
			return err
		}
		spec.Continue = true
	} else {
		stdin, err := buildStdinMessage(append(append([]map[string]interface{}{}, last.content...), hostNote(s.cfg.cliWorkDir(), false)))
		if err != nil {
			return err
		}
		spec.Stdin = stdin
	}
	spec.Resume, spec.FromTranscript = path, true
	return nil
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
	spec.legacy = true
	opts.schemaMode = schema != nil
	s.respond(w, r, req, spec, fallback, opts, toolsMode, nil)
}

// respond runs the CLI and writes the response. emulatedTools converts tool
// call JSON in the reply into tool_use blocks. With park, a run that ends
// with client tool calls is parked instead of stopped.
//
// It returns true, having written nothing, when a native run with client
// tools was refused for repeated tool names: the caller answers the request
// in legacy mode, which sends the API no tool definitions.
func (s *server) respond(w http.ResponseWriter, r *http.Request, req AnthropicRequest, spec runSpec, fallback string, opts relayOptions, emulatedTools bool, park *parkTicket) (retryLegacy bool) {
	ctx := r.Context()
	rec := newRequestRecord(r, req)
	rec.mode = "native"
	if spec.legacy {
		rec.mode = "legacy"
	} else if spec.FromTranscript {
		rec.mode = "transcript"
	}
	var err error
	defer func() { s.finishRequest(ctx, rec, err) }()

	if err = s.acquire(ctx); err != nil {
		s.writeAcquireError(w, ctx, err)
		return false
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
		if err = s.run(ctx, spec, fallback, opts, &meter{out: sink, rec: rec}, park); err != nil {
			s.logRunError(ctx, err)
			if !sse.started && canRetryInLegacy(ctx, spec, err) {
				return true
			}
			sse.fail(err)
		}
		return false
	}

	// Everything else is collected first.
	col := newCollector()
	if err = s.run(ctx, spec, fallback, opts, col, park); err != nil {
		s.logRunError(ctx, err)
		if canRetryInLegacy(ctx, spec, err) {
			return true
		}
		writeAPIError(w, asAPIError(err))
		return false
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
		return false
	}
	writeJSON(w, resp)
	return false
}

// canRetryInLegacy reports whether a failed run is answered again in legacy
// mode: a native run with client tools whose tool names the API refused.
func canRetryInLegacy(ctx context.Context, spec runSpec, err error) bool {
	return ctx.Err() == nil && !spec.legacy && spec.ClientTools != nil && isDuplicateToolNames(err)
}

// respondParked continues a parked run with the client's tool results. It
// returns false, having written nothing, when the run cannot continue (e.g.
// the CLI died while parked): the request is then answered from the session
// file.
func (s *server) respondParked(w http.ResponseWriter, r *http.Request, req AnthropicRequest, run *parkedRun, results map[string]map[string]interface{}, opts relayOptions, next *parkTicket) bool {
	return s.respondWaiting(w, r, req, run.p, "parked", "Parked CLI for "+run.calls, func() error { return run.p.deliver(results) }, opts, next)
}

// respondResident sends the client's new message to the session that holds
// its conversation. Like respondParked, it returns false, having written
// nothing, when the session cannot continue.
func (s *server) respondResident(w http.ResponseWriter, r *http.Request, req AnthropicRequest, run *residentRun, content []map[string]interface{}, opts relayOptions, next *parkTicket) bool {
	// No host note: the session got it with its first message.
	return s.respondWaiting(w, r, req, run.p, "resident", "Resident session", func() error {
		message, err := buildStdinMessage(content)
		if err != nil {
			return err
		}
		return run.say(message)
	}, opts, next)
}

// respondWaiting answers a request with a CLI that is already running: send
// gives it the client's message. what names it in the log.
func (s *server) respondWaiting(w http.ResponseWriter, r *http.Request, req AnthropicRequest, p *cliProcess, mode, what string, send func() error, opts relayOptions, next *parkTicket) bool {
	ctx := r.Context()
	if next.transcript != nil && next.transcript.lost {
		p.afterExit = func() {
			removeTranscript(findProjectTranscript(s.cfg.ProjectsDir, p.sessionID))
			removeTranscript(filepath.Join(s.cfg.SessionDir, p.sessionID+".jsonl"))
		}
	}
	rec := newRequestRecord(r, req)
	rec.mode = mode
	if err := s.acquire(ctx); err != nil {
		// Waiting again for a slot to resume from the session file would
		// not help: answer like any request that got no slot.
		p.stop()
		s.finishRequest(ctx, rec, err)
		s.writeAcquireError(w, ctx, err)
		return true
	}
	defer s.release()
	if err := send(); err != nil {
		log.Printf("%s is gone (%v), resuming from the session file", what, err)
		p.stop()
		return false
	}
	debugLog("Continuing: %s", what)
	var sse *sseSink
	var sink eventSink
	col := newCollector()
	if req.Stream {
		sse = newSSESink(w)
		sink = &meter{out: sse, rec: rec}
	} else {
		sink = col
	}
	before := p.progress
	_, err := s.drive(ctx, p, opts, sink, next)
	if err != nil && ctx.Err() == nil && p.progress == before && (sse == nil || !sse.started) {
		log.Printf("%s ended without output (%v), resuming from the session file", what, err)
		p.stop() // the next process will resume the same transcript; no second writer
		return false
	}
	defer func() { s.finishRequest(ctx, rec, err) }()
	if err != nil {
		s.logRunError(ctx, err)
		if sse != nil {
			sse.fail(err)
		} else {
			writeAPIError(w, asAPIError(err))
		}
		return true
	}
	if sse == nil {
		resp := col.response()
		rec.observeResponse(resp)
		writeJSON(w, resp)
	}
	return true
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
func (s *server) run(ctx context.Context, spec runSpec, fallback string, opts relayOptions, sink eventSink, park *parkTicket) error {
	emitted, err := s.runOnce(ctx, spec, opts, sink, park)
	if err != nil && !emitted && fallback != "" && fallback != spec.Model && isModelNotFound(err) {
		log.Printf("Model %q not available, retrying with %q", spec.Model, fallback)
		spec.Model = fallback
		if park != nil && park.transcript != nil {
			park.transcript.rewind()
		}
		_, err = s.runOnce(ctx, spec, opts, sink, park)
	}
	return err
}

// parkTicket allows a run to be parked when it ends with client tool calls
// (key set), and to keep the CLI's transcript for the next request
// (transcript set).
type parkTicket struct {
	key        string // parkKey of the conversation the run answers, "" for no parking
	transcript *transcriptTicket
	resident   bool // keep an SDK session for the next user message
}

// runOnce runs the CLI once and relays a single assistant message to sink.
// It reports whether anything was sent to sink.
func (s *server) runOnce(ctx context.Context, spec runSpec, opts relayOptions, sink eventSink, park *parkTicket) (bool, error) {
	p, err := startCLI(s.cfg, spec)
	if err != nil {
		return false, err
	}
	emitted, err := s.drive(ctx, p, opts, sink, park)
	if isDuplicateToolNames(err) {
		logDuplicateToolNames(spec.ClientTools, p.initTools)
	}
	return emitted, err
}

// drive relays the CLI's next assistant message to sink, then stops the CLI,
// or parks it when the message ends with client tool calls and park allows
// it. It reports whether anything was sent to sink.
func (s *server) drive(ctx context.Context, p *cliProcess, opts relayOptions, sink eventSink, park *parkTicket) (bool, error) {
	// The CLI goes when the client does.
	detach := context.AfterFunc(ctx, p.cancel)
	parked := false
	var tr *transcriptTicket
	if park != nil {
		tr = park.transcript
	}
	var keep func() // keeps the run's transcript (and stops the CLI once it is written)
	defer func() {
		detach()
		if tr != nil {
			tr.noteSession(p.sessionID)
		}
		if keep != nil {
			keep()
			return
		}
		if !parked {
			// Stop the CLI as soon as we are done with it. The CLI would
			// otherwise keep going (e.g. auto-continue after max_tokens),
			// spending quota.
			p.stop()
		}
	}()

	// In schema mode the reply is buffered per attempt, because the CLI may
	// reject the structured output and let the model try again.
	attemptSink := sink
	var attempt *collector
	if opts.schemaMode {
		attempt = newCollector()
		attemptSink = attempt
	}
	// The reply as the client gets it, for the key of the transcript.
	var reply *collector
	if tr != nil && !opts.schemaMode {
		reply = newCollector()
		attemptSink = teeSink{sink, reply}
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

	watch := p.watchSilence(s.cfg.SilenceTimeout)
	defer watch.stop()
	defer p.limitTurn(s.cfg.CLITimeout)()
	errKind := "" // error kind of the last assistant line
	for {
		line, err := p.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return emitted(), newAPIError(500, "api_error", "reading Claude CLI output: "+err.Error())
		}
		watch.observe(line)
		s.usage.observe(line, &errKind)
		if line.Type == "stream_event" || line.Type == "result" {
			p.progress++
		}

		switch line.Type {
		case "stream_event":
			ended, err := rl.handle(line.Event)
			if err != nil {
				return emitted(), err // client write failed
			}
			if !ended {
				continue
			}
			if cutOffStop[rl.stopReason] {
				// Before the end of the reply is written: a slow client must
				// not give the CLI time for its next request. Nothing reuses
				// the process or its transcript after such a reply.
				p.kill()
			}
			if rl.sawClientTool {
				// The model called a client tool natively; hand it over.
				// The CLI waits for permission to run it: park it until the
				// client sends the results, if allowed.
				done, err := commit("tool_use")
				if err == nil && park != nil && park.key != "" && rl.stopReason == "tool_use" && len(rl.clientCalls) > 0 && detach() {
					s.parks.park(p, park.key, rl.clientCalls)
					parked = true
				}
				if err == nil && reply != nil && rl.stopReason == "tool_use" && len(rl.clientCalls) > 0 {
					calls := ""
					if parked {
						calls = strings.Join(rl.clientCalls, ",")
					}
					keep = s.keepTranscript(p, tr, reply, rl, !parked, calls, nil)
				}
				return done, err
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
			done, err := commit("")
			if err == nil && reply != nil && reusableStop[rl.stopReason] {
				// After a refusal the session would go on from it: a new
				// process starts from the transcript instead.
				if park.resident && rl.stopReason != "refusal" && detach() {
					keep = s.keepResident(p, tr, reply, rl)
				}
				if keep == nil {
					keep = s.keepTranscript(p, tr, reply, rl, true, "", nil)
				}
			}
			return done, err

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

// reusableStop are the stop reasons after which the CLI's transcript can be
// resumed. After max_tokens the CLI would continue on its own: it is
// stopped at once.
var reusableStop = map[string]bool{"end_turn": true, "stop_sequence": true, "refusal": true}

// teeSink sends every event to both sinks; errors are those of the first.
type teeSink struct{ a, b eventSink }

func (t teeSink) send(event string, p map[string]interface{}) error {
	t.b.send(event, p)
	return t.a.send(event, p)
}

// keepResident keeps the SDK session p for the conversation's next user
// message, along with its transcript, which is resumed if the session is gone
// by then or was started with other settings. It returns nil when the reply
// cannot be keyed.
func (s *server) keepResident(p *cliProcess, t *transcriptTicket, reply *collector, rl *relay) func() {
	msg, err := replyMessage(reply.response())
	if err != nil {
		return nil
	}
	p.turns++
	run := &residentRun{p: p, key: t.key(append(append([]Message{}, t.messages...), msg)), settings: p.settings, turns: p.turns}
	s.residents.add(run)
	keep := s.keepTranscript(p, t, reply, rl, false, "", run)
	return func() {
		go s.residents.settle(run)
		if keep != nil {
			keep()
		}
	}
}

// keepTranscript registers the CLI's transcript of this run for the
// conversation's next request, and returns what drive runs instead of
// stopping the CLI: in the background, wait until the transcript holds the
// reply, then stop the CLI (stop is false for a parked CLI or a resident
// session, which keeps running). It returns nil when the reply cannot be
// keyed.
func (s *server) keepTranscript(p *cliProcess, t *transcriptTicket, reply *collector, rl *relay, stop bool, parkCalls string, resident *residentRun) func() {
	msg, err := replyMessage(reply.response())
	if err != nil || rl.messageID == "" || rl.upstreamBlocks == 0 || t.lost {
		return nil
	}
	key := t.key(append(append([]Message{}, t.messages...), msg))
	t.handOver()
	e := s.transcripts.add(key, parkCalls, resident)
	path, size, sessionID, msgID, blocks, marked := t.path, t.size, p.sessionID, rl.messageID, rl.upstreamBlocks, t.marked
	flush := s.cfg.TranscriptFlush
	if flush <= 0 {
		flush = defaultTranscriptFlush
	}
	return func() {
		go func() {
			got, ok := awaitTranscript(path, size, s.cfg.ProjectsDir, s.cfg.SessionDir, sessionID, msgID, blocks, flush)
			if stop {
				p.stop()
			}
			if !ok {
				debugLog("Transcript of session %s does not hold reply %s, not kept", sessionID, msgID)
			}
			// The marker would be a fifth breakpoint once the conversation
			// has an assistant message. A marked run is never parked, so the
			// CLI has stopped writing; a parked one would still use it.
			if ok && marked {
				if !stop {
					ok = false
				} else if err := unmarkTranscript(got); err != nil {
					log.Printf("Transcript %s not kept: removing the cache marker failed: %v", filepath.Base(got), err)
					ok = false
				}
			}
			s.transcripts.resolve(e, got, ok)
		}()
	}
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
	resp := ErrorResponse{Type: "error", Error: ErrorDetail{Type: errorType, Message: message}, RequestID: w.Header().Get("request-id")}
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		log.Printf("Error encoding error response: %v", err)
	}
}
