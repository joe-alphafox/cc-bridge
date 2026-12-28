package main

import (
	"encoding/json"
	"strings"
	"time"
)

// The CLI (with --include-partial-messages) emits the raw Messages API stream
// events of each API call it makes, wrapped as {"type":"stream_event","event":...}.
// relay forwards the events of a single API call to an eventSink, after
// filtering out blocks the client did not ask for and renumbering indexes.

type eventSink interface {
	send(event string, payload map[string]interface{}) error
}

// structuredOutputTool is the CLI's internal tool used for --json-schema.
const structuredOutputTool = "StructuredOutput"

type relayOptions struct {
	includeThinking bool // forward thinking / redacted_thinking blocks
	thinkingUpdates bool // forward thinking progress updates (empty deltas with estimated_tokens)
	schemaMode      bool // convert the StructuredOutput tool call into a text block
	// clientTools maps the tool names the model sees to the client's tool
	// names. When the model calls one of them natively, the call is passed
	// to the client as tool_use.
	clientTools map[string]string
}

type relay struct {
	sink eventSink
	opts relayOptions

	started  bool // message_start sent downstream
	finished bool // message_stop sent downstream
	hasBlock bool // at least one content block sent downstream

	index map[int]int    // upstream index -> downstream index
	kind  map[int]string // downstream index -> "text", "thinking", "redacted", "structured"
	next  int

	messageID string
	// upstreamBlocks counts the upstream message's content blocks, internal
	// ones included (the CLI writes one transcript entry per block).
	upstreamBlocks int
	model          string
	startUsage     Usage
	cur            Usage // usage of the current upstream message
	total          Usage // usage of all completed upstream messages

	stopReason    string
	stopSequence  *string
	stopDetails   interface{} // stop_details of the current upstream message: a refusal's category
	sawStructure  bool        // a StructuredOutput call was seen in the current message
	sawClientTool bool        // a native call to a client tool was seen
	clientCalls   []string    // IDs of the client tool calls, in order

	lastPing time.Time
}

// pingInterval limits keep-alive pings. The CLI streams thinking as progress
// updates without text, and internal blocks are not forwarded: without pings
// the client would see a silent stream for minutes while the model thinks,
// and Claude Code gives up on silent streams (then retries without streaming).
const pingInterval = 2 * time.Second

// keepAlive sends a ping for an upstream event that is not forwarded.
func (r *relay) keepAlive() error {
	if !r.started || r.finished || time.Since(r.lastPing) < pingInterval {
		return nil
	}
	r.lastPing = time.Now()
	return r.sink.send("ping", map[string]interface{}{"type": "ping"})
}

func newRelay(sink eventSink, opts relayOptions) *relay {
	return &relay{sink: sink, opts: opts, index: map[int]int{}, kind: map[int]string{}}
}

// reset forgets the current downstream message (used when the CLI retries a
// structured-output call) while keeping accumulated usage.
func (r *relay) reset(sink eventSink) {
	r.sink = sink
	r.started, r.finished, r.hasBlock = false, false, false
	r.index, r.kind, r.next, r.upstreamBlocks = map[int]int{}, map[int]string{}, 0, 0
	r.stopReason, r.stopSequence, r.stopDetails, r.sawStructure, r.sawClientTool = "", nil, nil, false, false
	r.clientCalls = nil
}

// finalStop are stop reasons after which the model is done; tool_use and
// pause_turn are not (the CLI or the client continues).
var finalStop = map[string]bool{"end_turn": true, "max_tokens": true, "stop_sequence": true, "refusal": true, "model_context_window_exceeded": true}

// cutOffStop are the final stop reasons after which the CLI goes on by
// itself, with another API request (CUT_OFF in sdk-host/host.mjs).
var cutOffStop = map[string]bool{"max_tokens": true, "model_context_window_exceeded": true}

type upstreamEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message *struct {
		ID    string `json:"id"`
		Model string `json:"model"`
		Usage Usage  `json:"usage"`
	} `json:"message"`
	ContentBlock map[string]interface{} `json:"content_block"`
	Delta        map[string]interface{} `json:"delta"`
	Usage        *Usage                 `json:"usage"`
}

// handle processes one upstream event. It returns true when the upstream
// API call ended (message_stop); the caller decides whether to finish.
func (r *relay) handle(raw json.RawMessage) (bool, error) {
	var ev upstreamEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		debugLog("Skipping unparsable stream event: %v", err)
		return false, nil
	}

	switch ev.Type {
	case "message_start":
		r.cur = Usage{}
		r.stopReason, r.stopSequence, r.stopDetails = "", nil, nil
		if ev.Message != nil {
			r.cur = ev.Message.Usage
			if r.messageID == "" {
				r.messageID = ev.Message.ID
				r.model = ev.Message.Model
			}
		}
		if !r.started {
			r.startUsage = r.cur
			r.started = true
			return false, r.sink.send("message_start", map[string]interface{}{
				"type": "message_start",
				"message": map[string]interface{}{
					"id":            r.id(),
					"type":          "message",
					"role":          "assistant",
					"content":       []interface{}{},
					"model":         r.model,
					"stop_reason":   nil,
					"stop_sequence": nil,
					"usage":         usageMap(r.startUsage),
				},
			})
		}

	case "content_block_start":
		if ev.Index+1 > r.upstreamBlocks {
			r.upstreamBlocks = ev.Index + 1
		}
		block, kind := r.translateBlockStart(ev.ContentBlock)
		if block == nil {
			return false, r.keepAlive()
		}
		idx := r.next
		r.next++
		r.index[ev.Index] = idx
		r.kind[idx] = kind
		r.hasBlock = true
		return false, r.sink.send("content_block_start", map[string]interface{}{
			"type": "content_block_start", "index": idx, "content_block": block,
		})

	case "ping":
		return false, r.keepAlive()

	case "content_block_delta":
		idx, ok := r.index[ev.Index]
		if !ok {
			return false, r.keepAlive()
		}
		if r.kind[idx] == "thinking" && r.opts.thinkingUpdates {
			if update := thinkingUpdate(ev.Delta); update != nil {
				return false, r.sink.send("content_block_delta", map[string]interface{}{
					"type": "content_block_delta", "index": idx, "delta": update,
				})
			}
		}
		delta := translateDelta(r.kind[idx], ev.Delta)
		if delta == nil {
			return false, r.keepAlive()
		}
		return false, r.sink.send("content_block_delta", map[string]interface{}{
			"type": "content_block_delta", "index": idx, "delta": delta,
		})

	case "content_block_stop":
		idx, ok := r.index[ev.Index]
		if !ok {
			return false, nil
		}
		delete(r.index, ev.Index)
		return false, r.sink.send("content_block_stop", map[string]interface{}{
			"type": "content_block_stop", "index": idx,
		})

	case "message_delta":
		if s, ok := ev.Delta["stop_reason"].(string); ok {
			r.stopReason = s
		}
		if s, ok := ev.Delta["stop_sequence"].(string); ok {
			r.stopSequence = &s
		}
		if d, ok := ev.Delta["stop_details"]; ok {
			r.stopDetails = d
		}
		if ev.Usage != nil {
			mergeUsage(&r.cur, *ev.Usage)
		}
		// A final stop reason ends the message here: once the CLI sees
		// message_stop it may start follow-up requests (e.g. a post-turn
		// summary), so the caller stops it without waiting for that event.
		// With structured output only a cut-off reply ends here: otherwise the
		// CLI still has to accept the output.
		if finalStop[r.stopReason] && (!r.opts.schemaMode || cutOffStop[r.stopReason]) {
			return true, nil
		}

	case "message_stop":
		r.total.add(r.cur)
		r.cur = Usage{}
		return true, nil
	}
	return false, nil
}

func (r *relay) id() string {
	if r.messageID == "" {
		r.messageID = generateMessageID()
	}
	return r.messageID
}

// translateBlockStart decides whether an upstream block is forwarded, and how.
func (r *relay) translateBlockStart(b map[string]interface{}) (map[string]interface{}, string) {
	typ, _ := b["type"].(string)
	switch typ {
	case "text":
		if r.opts.schemaMode {
			return nil, "" // only the structured output is returned
		}
		return map[string]interface{}{"type": "text", "text": ""}, "text"
	case "thinking":
		if !r.opts.includeThinking {
			return nil, ""
		}
		return map[string]interface{}{"type": "thinking", "thinking": "", "signature": ""}, "thinking"
	case "redacted_thinking":
		if !r.opts.includeThinking {
			return nil, ""
		}
		data, _ := b["data"].(string)
		return map[string]interface{}{"type": "redacted_thinking", "data": data}, "redacted"
	case "tool_use":
		name, _ := b["name"].(string)
		if r.opts.schemaMode && name == structuredOutputTool {
			r.sawStructure = true
			return map[string]interface{}{"type": "text", "text": ""}, "structured"
		}
		if clientName, ok := r.opts.clientTools[name]; ok {
			r.sawClientTool = true
			name = clientName
			id, _ := b["id"].(string)
			if id == "" {
				id = generateToolID()
			}
			r.clientCalls = append(r.clientCalls, id)
			return map[string]interface{}{"type": "tool_use", "id": id, "name": name, "input": map[string]interface{}{}}, "tool"
		}
	}
	return nil, "" // internal tools, server tools, etc.
}

// thinkingUpdate returns a thinking progress update (a thinking_delta without
// text) for clients that asked for display "updates".
func thinkingUpdate(d map[string]interface{}) map[string]interface{} {
	if typ, _ := d["type"].(string); typ != "thinking_delta" {
		return nil
	}
	if text, _ := d["thinking"].(string); text != "" {
		return nil
	}
	out := map[string]interface{}{"type": "thinking_delta", "thinking": ""}
	if n, ok := d["estimated_tokens"].(float64); ok {
		out["estimated_tokens"] = n
	}
	return out
}

// translateDelta keeps only standard delta fields for the block kind.
func translateDelta(kind string, d map[string]interface{}) map[string]interface{} {
	typ, _ := d["type"].(string)
	switch {
	case kind == "text" && typ == "text_delta":
		text, _ := d["text"].(string)
		return map[string]interface{}{"type": "text_delta", "text": text}
	case kind == "thinking" && typ == "thinking_delta":
		thinking, _ := d["thinking"].(string)
		if thinking == "" {
			return nil
		}
		return map[string]interface{}{"type": "thinking_delta", "thinking": thinking}
	case kind == "thinking" && typ == "signature_delta":
		sig, _ := d["signature"].(string)
		return map[string]interface{}{"type": "signature_delta", "signature": sig}
	case kind == "tool" && typ == "input_json_delta":
		partial, _ := d["partial_json"].(string)
		return map[string]interface{}{"type": "input_json_delta", "partial_json": partial}
	case kind == "structured" && typ == "input_json_delta":
		partial, _ := d["partial_json"].(string)
		if partial == "" {
			return nil
		}
		return map[string]interface{}{"type": "text_delta", "text": partial}
	}
	return nil
}

// synthesizeText emits a complete text block, for when the CLI produced a
// result without stream events.
func (r *relay) synthesizeText(text string) error {
	if !r.started {
		r.started = true
		if err := r.sink.send("message_start", map[string]interface{}{
			"type": "message_start",
			"message": map[string]interface{}{
				"id": r.id(), "type": "message", "role": "assistant", "content": []interface{}{},
				"model": r.model, "stop_reason": nil, "stop_sequence": nil, "usage": usageMap(Usage{}),
			},
		}); err != nil {
			return err
		}
	}
	idx := r.next
	r.next++
	r.hasBlock = true
	if err := r.sink.send("content_block_start", map[string]interface{}{
		"type": "content_block_start", "index": idx, "content_block": map[string]interface{}{"type": "text", "text": ""},
	}); err != nil {
		return err
	}
	if text != "" {
		if err := r.sink.send("content_block_delta", map[string]interface{}{
			"type": "content_block_delta", "index": idx, "delta": map[string]interface{}{"type": "text_delta", "text": text},
		}); err != nil {
			return err
		}
	}
	return r.sink.send("content_block_stop", map[string]interface{}{"type": "content_block_stop", "index": idx})
}

// finish closes any open blocks and ends the downstream message.
func (r *relay) finish(stopReason string) error {
	if r.finished {
		return nil
	}
	r.finished = true
	if !r.started {
		if err := r.synthesizeText(""); err != nil {
			return err
		}
	}
	for _, idx := range r.index { // blocks still open (e.g. cut off)
		if err := r.sink.send("content_block_stop", map[string]interface{}{"type": "content_block_stop", "index": idx}); err != nil {
			return err
		}
	}
	r.index = map[int]int{}

	if stopReason == "" {
		stopReason = r.stopReason
	}
	if r.sawClientTool {
		stopReason = "tool_use"
	} else if stopReason == "" || stopReason == "tool_use" {
		stopReason = "end_turn" // internal tool calls are never exposed
	}
	// stop_details belong to the upstream stop reason; a refusal's category is
	// how the client (or a relay in front of the bridge) tells why it was
	// refused. A stop reason the bridge chose has none.
	var stopDetails interface{}
	if stopReason == r.stopReason {
		stopDetails = r.stopDetails
	}
	usage := r.total
	usage.add(r.cur)
	var stopSeq interface{}
	if r.stopSequence != nil {
		stopSeq = *r.stopSequence
	}
	if err := r.sink.send("message_delta", map[string]interface{}{
		"type":  "message_delta",
		"delta": map[string]interface{}{"stop_reason": stopReason, "stop_sequence": stopSeq, "stop_details": stopDetails},
		"usage": usageMap(usage),
	}); err != nil {
		return err
	}
	return r.sink.send("message_stop", map[string]interface{}{"type": "message_stop"})
}

// refusalCategory is the usage-policy category named by a refusal's
// stop_details, or "none" when the upstream named none.
func refusalCategory(details interface{}) string {
	if m, ok := details.(map[string]interface{}); ok {
		if c, ok := m["category"].(string); ok && c != "" {
			return c
		}
	}
	return "none"
}

func usageMap(u Usage) map[string]interface{} {
	m := map[string]interface{}{
		"input_tokens":                u.InputTokens,
		"cache_creation_input_tokens": u.CacheCreationInputTokens,
		"cache_read_input_tokens":     u.CacheReadInputTokens,
		"output_tokens":               u.OutputTokens,
	}
	if c := u.CacheCreation; c != nil {
		m["cache_creation"] = map[string]interface{}{
			"ephemeral_5m_input_tokens": c.Ephemeral5m,
			"ephemeral_1h_input_tokens": c.Ephemeral1h,
		}
	}
	return m
}

// mergeUsage overwrites fields that message_delta reports (cumulative values).
func mergeUsage(dst *Usage, src Usage) {
	if src.InputTokens > 0 {
		dst.InputTokens = src.InputTokens
	}
	if src.CacheCreationInputTokens > 0 {
		dst.CacheCreationInputTokens = src.CacheCreationInputTokens
	}
	if src.CacheReadInputTokens > 0 {
		dst.CacheReadInputTokens = src.CacheReadInputTokens
	}
	if src.OutputTokens > 0 {
		dst.OutputTokens = src.OutputTokens
	}
	if src.CacheCreation != nil {
		dst.CacheCreation = src.CacheCreation
	}
}

// collector is an eventSink that assembles a complete AnthropicResponse.
type collector struct {
	resp     AnthropicResponse
	partials map[int]*strings.Builder // input_json_delta accumulation
}

func newCollector() *collector {
	return &collector{
		resp:     AnthropicResponse{Type: "message", Role: "assistant", Content: []ContentBlock{}},
		partials: map[int]*strings.Builder{},
	}
}

func (c *collector) send(event string, p map[string]interface{}) error {
	switch event {
	case "message_start":
		m, _ := p["message"].(map[string]interface{})
		c.resp.ID, _ = m["id"].(string)
		c.resp.Model, _ = m["model"].(string)
		if u, ok := m["usage"].(map[string]interface{}); ok {
			c.resp.Usage = usageFromMap(u)
		}
	case "content_block_start":
		b, _ := p["content_block"].(map[string]interface{})
		blk := ContentBlock{}
		blk.Type, _ = b["type"].(string)
		blk.ID, _ = b["id"].(string)
		blk.Name, _ = b["name"].(string)
		blk.Data, _ = b["data"].(string)
		blk.Text, _ = b["text"].(string)
		c.resp.Content = append(c.resp.Content, blk)
	case "content_block_delta":
		idx := toInt(p["index"])
		if idx < 0 || idx >= len(c.resp.Content) {
			return nil
		}
		d, _ := p["delta"].(map[string]interface{})
		blk := &c.resp.Content[idx]
		switch d["type"] {
		case "text_delta":
			s, _ := d["text"].(string)
			blk.Text += s
		case "thinking_delta":
			s, _ := d["thinking"].(string)
			blk.Thinking += s
		case "signature_delta":
			s, _ := d["signature"].(string)
			blk.Signature += s
		case "input_json_delta":
			if c.partials[idx] == nil {
				c.partials[idx] = &strings.Builder{}
			}
			s, _ := d["partial_json"].(string)
			c.partials[idx].WriteString(s)
		}
	case "content_block_stop":
		idx := toInt(p["index"])
		if sb := c.partials[idx]; sb != nil && idx < len(c.resp.Content) {
			var input interface{}
			if json.Unmarshal([]byte(sb.String()), &input) == nil {
				c.resp.Content[idx].Input = input
			}
		}
	case "message_delta":
		d, _ := p["delta"].(map[string]interface{})
		c.resp.StopReason, _ = d["stop_reason"].(string)
		c.resp.StopDetails = d["stop_details"]
		if s, ok := d["stop_sequence"].(string); ok {
			c.resp.StopSequence = &s
		}
		if u, ok := p["usage"].(map[string]interface{}); ok {
			c.resp.Usage = usageFromMap(u)
		}
	}
	return nil
}

func (c *collector) response() *AnthropicResponse {
	r := c.resp
	if r.ID == "" {
		r.ID = generateMessageID()
	}
	return &r
}

func usageFromMap(m map[string]interface{}) Usage {
	u := Usage{
		InputTokens:              toInt(m["input_tokens"]),
		CacheCreationInputTokens: toInt(m["cache_creation_input_tokens"]),
		CacheReadInputTokens:     toInt(m["cache_read_input_tokens"]),
		OutputTokens:             toInt(m["output_tokens"]),
	}
	if c, ok := m["cache_creation"].(map[string]interface{}); ok {
		u.CacheCreation = &CacheCreation{Ephemeral5m: max(toInt(c["ephemeral_5m_input_tokens"]), 0), Ephemeral1h: max(toInt(c["ephemeral_1h_input_tokens"]), 0)}
	}
	return u
}

func toInt(v interface{}) int {
	switch n := v.(type) {
	case int:
		return n
	case float64:
		return int(n)
	}
	return -1
}

// emitFullMessage streams an already-complete response as SSE events.
func emitFullMessage(sink eventSink, resp *AnthropicResponse) error {
	start := resp.Usage
	start.OutputTokens = 0
	events := []struct {
		name string
		p    map[string]interface{}
	}{{"message_start", map[string]interface{}{
		"type": "message_start",
		"message": map[string]interface{}{
			"id": resp.ID, "type": "message", "role": "assistant", "content": []interface{}{},
			"model": resp.Model, "stop_reason": nil, "stop_sequence": nil, "usage": usageMap(start),
		},
	}}}
	add := func(name string, p map[string]interface{}) {
		events = append(events, struct {
			name string
			p    map[string]interface{}
		}{name, p})
	}
	for i, b := range resp.Content {
		var startBlock map[string]interface{}
		var deltas []map[string]interface{}
		switch b.Type {
		case "text":
			startBlock = map[string]interface{}{"type": "text", "text": ""}
			if b.Text != "" {
				deltas = append(deltas, map[string]interface{}{"type": "text_delta", "text": b.Text})
			}
		case "thinking":
			startBlock = map[string]interface{}{"type": "thinking", "thinking": "", "signature": ""}
			if b.Thinking != "" {
				deltas = append(deltas, map[string]interface{}{"type": "thinking_delta", "thinking": b.Thinking})
			}
			if b.Signature != "" {
				deltas = append(deltas, map[string]interface{}{"type": "signature_delta", "signature": b.Signature})
			}
		case "redacted_thinking":
			startBlock = map[string]interface{}{"type": "redacted_thinking", "data": b.Data}
		case "web_search_tool_result":
			startBlock = map[string]interface{}{"type": b.Type, "tool_use_id": b.ToolUseID, "content": b.Content}
		case "tool_use", "server_tool_use":
			startBlock = map[string]interface{}{"type": b.Type, "id": b.ID, "name": b.Name, "input": map[string]interface{}{}}
			input := b.Input
			if input == nil {
				input = map[string]interface{}{}
			}
			inputJSON, _ := json.Marshal(input)
			deltas = append(deltas, map[string]interface{}{"type": "input_json_delta", "partial_json": string(inputJSON)})
		default:
			continue
		}
		add("content_block_start", map[string]interface{}{"type": "content_block_start", "index": i, "content_block": startBlock})
		for _, d := range deltas {
			add("content_block_delta", map[string]interface{}{"type": "content_block_delta", "index": i, "delta": d})
		}
		add("content_block_stop", map[string]interface{}{"type": "content_block_stop", "index": i})
	}
	var stopSeq interface{}
	if resp.StopSequence != nil {
		stopSeq = *resp.StopSequence
	}
	add("message_delta", map[string]interface{}{
		"type":  "message_delta",
		"delta": map[string]interface{}{"stop_reason": resp.StopReason, "stop_sequence": stopSeq, "stop_details": resp.StopDetails},
		"usage": usageMap(resp.Usage),
	})
	add("message_stop", map[string]interface{}{"type": "message_stop"})

	for _, e := range events {
		if err := sink.send(e.name, e.p); err != nil {
			return err
		}
	}
	return nil
}
