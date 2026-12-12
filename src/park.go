package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"strings"
	"sync"
	"time"
)

// Parking keeps the CLI running across an agent's tool calls, the way Claude
// Code itself runs tools: when the model calls client tools, the bridge
// returns the calls to the client as usual, but instead of stopping the CLI
// it leaves it waiting on its permission request for the first call. When
// the client's next request carries the results of exactly those calls for
// the same conversation, the results are handed to the waiting CLI as the
// tools' output and the CLI continues the same turn.
//
// Without parking, every agent step resumes the conversation from a session
// file as an interrupted turn, and the CLI then adds "Continue from where you
// left off." after the tool results, which makes models narrate that they
// are resuming and re-check their state. Parking also saves starting the CLI
// and loading the session for every step.
//
// Anything that does not match (another conversation, edited history, text
// next to the tool results, a restarted bridge, an expired or evicted run)
// falls back to the session file, so parking never changes what the model
// sees beyond that line.

// parkedRun is a CLI waiting for the results of its client tool calls.
type parkedRun struct {
	p       *cliProcess
	key     string // parkKey of the conversation the run answered
	calls   string // the client tool call IDs it waits for, in order, joined by ","
	timer   *time.Timer
	created time.Time
}

// parkPool holds parked runs. A zero max disables parking.
type parkPool struct {
	mu   sync.Mutex
	max  int
	ttl  time.Duration
	runs map[string]*parkedRun // by calls

	parked, resumed, missed, expired, evicted int64
}

func newParkPool(max int, ttl time.Duration) *parkPool {
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	return &parkPool{max: max, ttl: ttl, runs: map[string]*parkedRun{}}
}

func (pp *parkPool) enabled() bool { return pp != nil && pp.max > 0 }

// park keeps p waiting for the results of calls. It evicts the oldest run
// when the pool is full.
func (pp *parkPool) park(p *cliProcess, key string, calls []string) {
	run := &parkedRun{p: p, key: key, calls: strings.Join(calls, ","), created: time.Now()}
	var evict []*parkedRun
	pp.mu.Lock()
	if old := pp.runs[run.calls]; old != nil { // cannot happen: call IDs are unique
		delete(pp.runs, old.calls)
		evict = append(evict, old)
	}
	for len(pp.runs) >= pp.max {
		var oldest *parkedRun
		for _, r := range pp.runs {
			if oldest == nil || r.created.Before(oldest.created) {
				oldest = r
			}
		}
		delete(pp.runs, oldest.calls)
		evict = append(evict, oldest)
		pp.evicted++
	}
	pp.runs[run.calls] = run
	pp.parked++
	run.timer = time.AfterFunc(pp.ttl, func() {
		pp.mu.Lock()
		current := pp.runs[run.calls] == run
		if current {
			delete(pp.runs, run.calls)
			pp.expired++
		}
		pp.mu.Unlock()
		if current {
			debugLog("Parked CLI for %s expired", run.calls)
			run.p.stop()
		}
	})
	pp.mu.Unlock()
	for _, r := range evict {
		r.timer.Stop()
		debugLog("Evicting parked CLI for %s (pool full)", r.calls)
		r.p.stop()
	}
	debugLog("Parked CLI waiting for the results of %s", run.calls)
}

// take removes and returns the run waiting for calls if it answered the
// conversation key. A run whose conversation changed is stopped.
func (pp *parkPool) take(calls []string, key string) *parkedRun {
	id := strings.Join(calls, ",")
	pp.mu.Lock()
	run := pp.runs[id]
	if run != nil {
		delete(pp.runs, id)
		run.timer.Stop()
	}
	if run == nil || run.key != key {
		pp.missed++
	} else {
		pp.resumed++
	}
	pp.mu.Unlock()
	if run != nil && run.key != key {
		log.Printf("Parked CLI for %s not used: the conversation changed", id)
		run.p.stop()
		return nil
	}
	return run
}

// cancel stops the run waiting for calls, if any (its transcript is resumed
// instead).
func (pp *parkPool) cancel(calls string) {
	pp.mu.Lock()
	run := pp.runs[calls]
	if run != nil {
		delete(pp.runs, calls)
		run.timer.Stop()
	}
	pp.mu.Unlock()
	if run != nil {
		debugLog("Stopping parked CLI for %s: its transcript is resumed", calls)
		run.p.stop()
	}
}

// closeAll stops every parked run (shutdown).
func (pp *parkPool) closeAll() {
	if pp == nil {
		return
	}
	pp.mu.Lock()
	runs := pp.runs
	pp.runs = map[string]*parkedRun{}
	pp.mu.Unlock()
	for _, r := range runs {
		r.timer.Stop()
		r.p.stop()
	}
}

// parkStats is the pool's state for /stats.
type parkStats struct {
	Enabled bool  `json:"enabled"`
	Waiting int   `json:"waiting"`
	Parked  int64 `json:"parked"`
	Resumed int64 `json:"resumed"`
	Missed  int64 `json:"missed"`
	Expired int64 `json:"expired"`
	Evicted int64 `json:"evicted"`
}

func (pp *parkPool) stats() parkStats {
	if pp == nil {
		return parkStats{}
	}
	pp.mu.Lock()
	defer pp.mu.Unlock()
	return parkStats{Enabled: pp.max > 0, Waiting: len(pp.runs), Parked: pp.parked, Resumed: pp.resumed,
		Missed: pp.missed, Expired: pp.expired, Evicted: pp.evicted}
}

// parkKey identifies a run's settings and the conversation it answered: a
// follow-up request may continue a parked run only if everything the CLI was
// started with is unchanged and its history up to the tool calls is the
// conversation the run answered. cache_control is ignored (it moves every
// turn), and so is the form of a text-only message: Claude Code sends the
// latest user message as a text block carrying cache_control, and the same
// message as a string in the next request.
func parkKey(spec runSpec, opts relayOptions, messages []Message) string {
	norm := make([]interface{}, len(messages))
	for i, m := range messages {
		content := m.Content
		if s, ok := content.(string); ok {
			content = []interface{}{map[string]interface{}{"type": "text", "text": s}}
		}
		norm[i] = []interface{}{m.Role, withoutKey(content, "cache_control")}
	}
	data, _ := json.Marshal(map[string]interface{}{
		"model": spec.Model, "effort": spec.Effort, "max_tokens": spec.MaxTokens, "system": spec.System,
		"tools": spec.ClientTools, "thinking": opts.includeThinking, "updates": opts.thinkingUpdates,
		"messages": norm,
	})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// toolFollowUp checks whether messages continue a conversation with the
// results of the client tool calls in the second-to-last (assistant)
// message, and nothing else. It returns the call IDs in order, the results
// as MCP tool results by call ID, and the conversation before the calls.
func toolFollowUp(messages []Message) (calls []string, results map[string]map[string]interface{}, prefix []Message, ok bool) {
	n := len(messages)
	if n < 3 || messages[n-1].Role != "user" || messages[n-2].Role != "assistant" {
		return nil, nil, nil, false
	}
	asst, _ := messages[n-2].Content.([]interface{})
	for _, item := range asst {
		if b, _ := item.(map[string]interface{}); b != nil && b["type"] == "tool_use" {
			id, _ := b["id"].(string)
			if id == "" {
				return nil, nil, nil, false
			}
			calls = append(calls, id)
		}
	}
	blocks, _ := messages[n-1].Content.([]interface{})
	if len(calls) == 0 || len(blocks) != len(calls) {
		return nil, nil, nil, false
	}
	results = map[string]map[string]interface{}{}
	for _, item := range blocks {
		b, _ := item.(map[string]interface{})
		if b == nil || b["type"] != "tool_result" {
			return nil, nil, nil, false
		}
		id, _ := b["tool_use_id"].(string)
		res, convertible := mcpToolResult(b)
		if !convertible || results[id] != nil {
			return nil, nil, nil, false
		}
		results[id] = res
	}
	for _, id := range calls {
		if results[id] == nil {
			return nil, nil, nil, false
		}
	}
	return calls, results, messages[:n-2], true
}

// mcpToolResult converts a tool_result block into an MCP tools/call result,
// with the same content conversions as nativeToolResult. ok is false for
// content an MCP result cannot carry (documents, images by URL).
func mcpToolResult(b map[string]interface{}) (map[string]interface{}, bool) {
	content := []interface{}{}
	text := func(s string) { content = append(content, map[string]interface{}{"type": "text", "text": s}) }
	switch c := b["content"].(type) {
	case nil:
	case string:
		if c != "" {
			text(c)
		}
	case []interface{}:
		for _, item := range c {
			ib, _ := item.(map[string]interface{})
			if ib == nil {
				continue
			}
			switch t, _ := ib["type"].(string); t {
			case "text":
				if s, _ := ib["text"].(string); strings.TrimSpace(s) != "" {
					text(s)
				}
			case "image":
				src, _ := ib["source"].(map[string]interface{})
				data, _ := src["data"].(string)
				mime, _ := src["media_type"].(string)
				if src == nil || src["type"] != "base64" || data == "" || mime == "" {
					return nil, false
				}
				content = append(content, map[string]interface{}{"type": "image", "data": data, "mimeType": mime})
			case "document":
				return nil, false
			case "tool_reference":
				name, _ := ib["tool_name"].(string)
				text("Tool loaded: " + name)
			default:
				raw, _ := json.Marshal(ib)
				text(string(raw))
			}
		}
	default:
		return nil, false
	}
	res := map[string]interface{}{"content": content}
	if isErr, _ := b["is_error"].(bool); isErr {
		res["isError"] = true
	}
	return res, true
}
