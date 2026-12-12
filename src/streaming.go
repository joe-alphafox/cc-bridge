package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// sseSink writes events to the client as Server-Sent Events. Headers are
// only sent with the first event, so errors that happen before any output
// can still be returned as a normal HTTP error response.
type sseSink struct {
	w       http.ResponseWriter
	flusher http.Flusher
	started bool
}

func newSSESink(w http.ResponseWriter) *sseSink {
	f, _ := w.(http.Flusher)
	return &sseSink{w: w, flusher: f}
}

func (s *sseSink) send(event string, payload map[string]interface{}) error {
	if !s.started {
		s.started = true
		h := s.w.Header()
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-cache")
		h.Set("Connection", "keep-alive")
		h.Set("X-Accel-Buffering", "no")
		s.w.WriteHeader(http.StatusOK)
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", event, data); err != nil {
		return err
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
	return nil
}

// fail reports err to the client: as an HTTP error if nothing was streamed
// yet, otherwise as an SSE error event.
func (s *sseSink) fail(err error) {
	ae := asAPIError(err)
	if !s.started {
		writeAPIError(s.w, ae)
		return
	}
	payload := map[string]interface{}{
		"type":  "error",
		"error": map[string]interface{}{"type": ae.Type, "message": ae.Message},
	}
	if id := s.w.Header().Get("request-id"); id != "" {
		payload["request_id"] = id
	}
	s.send("error", payload)
}

// toolStreamer streams a tool-enabled reply live while it is ordinary text.
// Text is held back from the first point where an emulated tool call could
// start ("{", "[" or a code fence). If a tool call is confirmed, the rest of
// the text block is held and, when the block ends, converted into tool_use
// blocks; otherwise the held text is released. Block indexes are renumbered
// because text blocks are opened lazily and tool_use blocks are inserted.
type toolStreamer struct {
	out eventSink

	next      int         // next downstream index
	index     map[int]int // upstream index -> downstream index (non-text blocks, opened text blocks)
	textBlock map[int]*textState
	toolCalls bool // tool_use blocks were sent
}

type textState struct {
	pending string // received but not yet sent
	capture bool   // a tool call was detected; hold the rest of the block
	opened  bool   // content_block_start sent downstream
	index   int
}

func newToolStreamer(out eventSink) *toolStreamer {
	return &toolStreamer{out: out, index: map[int]int{}, textBlock: map[int]*textState{}}
}

func (t *toolStreamer) send(event string, p map[string]interface{}) error {
	switch event {
	case "content_block_start":
		up := toInt(p["index"])
		if b, _ := p["content_block"].(map[string]interface{}); b["type"] == "text" {
			t.textBlock[up] = &textState{}
			return nil // opened lazily on first text
		} else if b["type"] == "tool_use" {
			t.toolCalls = true
		}
		return t.forward(event, p, up, true)

	case "content_block_delta":
		up := toInt(p["index"])
		if ts := t.textBlock[up]; ts != nil {
			d, _ := p["delta"].(map[string]interface{})
			text, _ := d["text"].(string)
			ts.pending += text
			return t.release(ts, false)
		}
		return t.forward(event, p, up, false)

	case "content_block_stop":
		up := toInt(p["index"])
		if ts := t.textBlock[up]; ts != nil {
			delete(t.textBlock, up)
			return t.finishText(ts)
		}
		return t.forward(event, p, up, false)

	case "message_delta":
		if t.toolCalls {
			// A refusal stays a refusal, so the client and any relay in front
			// of the bridge still see that the upstream refused.
			if d, ok := p["delta"].(map[string]interface{}); ok && d["stop_reason"] != "max_tokens" && d["stop_reason"] != "refusal" {
				d["stop_reason"] = "tool_use"
				d["stop_details"] = nil
			}
		}
	}
	return t.out.send(event, p)
}

// forward sends a non-text block event with a renumbered index.
func (t *toolStreamer) forward(event string, p map[string]interface{}, up int, start bool) error {
	if start {
		t.index[up] = t.next
		t.next++
	}
	idx, ok := t.index[up]
	if !ok {
		return nil
	}
	q := make(map[string]interface{}, len(p))
	for k, v := range p {
		q[k] = v
	}
	q["index"] = idx
	return t.out.send(event, q)
}

// release sends as much pending text as is safe.
func (t *toolStreamer) release(ts *textState, final bool) error {
	if ts.capture {
		return nil
	}
	n := len(ts.pending)
	if !final {
		var capture bool
		n, capture = safeTextPrefix(ts.pending)
		ts.capture = capture
	}
	if n == 0 {
		return nil
	}
	if !ts.opened && strings.TrimSpace(ts.pending[:n]) == "" {
		// Don't open a text block for leading whitespace alone.
		if final {
			ts.pending = ""
		}
		return nil
	}
	chunk := ts.pending[:n]
	ts.pending = ts.pending[n:]
	return t.emitText(ts, chunk)
}

func (t *toolStreamer) emitText(ts *textState, text string) error {
	if text == "" {
		return nil
	}
	if !ts.opened {
		ts.opened = true
		ts.index = t.next
		t.next++
		if err := t.out.send("content_block_start", map[string]interface{}{
			"type": "content_block_start", "index": ts.index, "content_block": map[string]interface{}{"type": "text", "text": ""},
		}); err != nil {
			return err
		}
	}
	return t.out.send("content_block_delta", map[string]interface{}{
		"type": "content_block_delta", "index": ts.index, "delta": map[string]interface{}{"type": "text_delta", "text": text},
	})
}

// finishText resolves held text at the end of a text block.
func (t *toolStreamer) finishText(ts *textState) error {
	var calls []ParsedToolCall
	if ts.capture {
		before, parsed, after, ok := extractToolCalls(ts.pending)
		if ok {
			calls = parsed
			text := strings.TrimRight(before, " \t\r\n")
			if rest := strings.TrimSpace(after); rest != "" {
				text += "\n\n" + rest
			}
			ts.pending = text
		}
		ts.capture = false
	}
	if err := t.release(ts, true); err != nil {
		return err
	}
	if ts.opened {
		if err := t.out.send("content_block_stop", map[string]interface{}{"type": "content_block_stop", "index": ts.index}); err != nil {
			return err
		}
	}
	for _, c := range calls {
		t.toolCalls = true
		idx := t.next
		t.next++
		input, _ := json.Marshal(c.Input)
		for _, e := range []struct {
			name string
			p    map[string]interface{}
		}{
			{"content_block_start", map[string]interface{}{"type": "content_block_start", "index": idx,
				"content_block": map[string]interface{}{"type": "tool_use", "id": c.ID, "name": c.Name, "input": map[string]interface{}{}}}},
			{"content_block_delta", map[string]interface{}{"type": "content_block_delta", "index": idx,
				"delta": map[string]interface{}{"type": "input_json_delta", "partial_json": string(input)}}},
			{"content_block_stop", map[string]interface{}{"type": "content_block_stop", "index": idx}},
		} {
			if err := t.out.send(e.name, e.p); err != nil {
				return err
			}
		}
	}
	return nil
}

// safeTextPrefix returns how many bytes of s can be streamed now, and
// whether a tool call starts right after them.
func safeTextPrefix(s string) (int, bool) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '{' && c != '[' && c != '`' {
			continue
		}
		switch classifyToolStart(s[i:]) {
		case startYes:
			return i, true
		case startMaybe:
			return i, false
		}
	}
	return len(s), false
}

type startVerdict int

const (
	startNo startVerdict = iota
	startMaybe
	startYes
)

// maxToolProbe bounds how much text is held while deciding.
const maxToolProbe = 400

// classifyToolStart decides whether t (starting with '{', '[' or '`')
// begins an emulated tool call.
func classifyToolStart(t string) startVerdict {
	switch {
	case strings.HasPrefix(t, "```"):
		nl := strings.IndexByte(t, '\n')
		if nl < 0 {
			if len(t) < 20 {
				return startMaybe
			}
			return startNo
		}
		rest := strings.TrimLeft(t[nl+1:], " \t\r\n")
		if rest == "" {
			return startMaybe
		}
		if rest[0] != '{' && rest[0] != '[' {
			return startNo
		}
		return classifyToolStart(rest)
	case t[0] == '`':
		if len(t) < 3 && strings.Trim(t, "`") == "" {
			return startMaybe // could become a fence
		}
		return startNo
	case t[0] == '[':
		rest := strings.TrimLeft(t[1:], " \t\r\n")
		if rest == "" {
			return startMaybe
		}
		if rest[0] != '{' {
			return startNo
		}
		return classifyToolStart(rest)
	}
	// t[0] == '{'
	probe := t
	if len(probe) > maxToolProbe {
		probe = probe[:maxToolProbe]
	}
	if toolUseMarker.MatchString(probe) {
		return startYes
	}
	rest := strings.TrimLeft(t[1:], " \t\r\n")
	if rest != "" && rest[0] != '"' {
		return startNo // not a JSON object with keys
	}
	if len(t) >= maxToolProbe {
		return startNo
	}
	return startMaybe
}
