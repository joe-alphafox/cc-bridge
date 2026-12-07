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
		writeErrorResponse(s.w, ae.Status, ae.Type, ae.Message)
		return
	}
	s.send("error", map[string]interface{}{
		"type":  "error",
		"error": map[string]interface{}{"type": ae.Type, "message": ae.Message},
	})
}

// toolGate streams a tool-enabled response live as long as it is plain text.
// It holds events back until the first non-whitespace character of the reply
// is known: if it looks like an emulated tool call ("{", "[" or a code fence)
// the whole reply is collected and converted afterwards; otherwise the held
// events are flushed and the rest streams through.
type toolGate struct {
	out         *sseSink
	col         *collector
	held        []heldEvent
	decided     bool
	passthrough bool
	leading     strings.Builder
}

type heldEvent struct {
	name string
	p    map[string]interface{}
}

func newToolGate(out *sseSink) *toolGate {
	return &toolGate{out: out, col: newCollector()}
}

func (g *toolGate) send(event string, p map[string]interface{}) error {
	g.col.send(event, p)
	if g.decided {
		if g.passthrough {
			return g.out.send(event, p)
		}
		return nil
	}
	g.held = append(g.held, heldEvent{event, p})

	if event == "content_block_delta" {
		if d, ok := p["delta"].(map[string]interface{}); ok && d["type"] == "text_delta" {
			s, _ := d["text"].(string)
			g.leading.WriteString(s)
			if trimmed := strings.TrimSpace(g.leading.String()); trimmed != "" {
				g.decided = true
				g.passthrough = !looksLikeToolCall(trimmed)
				if g.passthrough {
					return g.flush()
				}
			}
		}
	}
	return nil
}

func (g *toolGate) flush() error {
	for _, e := range g.held {
		if err := g.out.send(e.name, e.p); err != nil {
			return err
		}
	}
	g.held = nil
	return nil
}

func looksLikeToolCall(s string) bool {
	return strings.HasPrefix(s, "{") || strings.HasPrefix(s, "[") || strings.HasPrefix(s, "`")
}
