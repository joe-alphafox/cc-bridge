package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"
)

// Usage accounting: every /v1/messages request is logged on completion with
// its token usage (cache reads and writes included), and totals are served on
// GET /stats.

// requestRecord follows one /v1/messages request.
type requestRecord struct {
	start   time.Time
	mode    string // native, transcript, parked, resident, legacy, websearch
	model   string // requested model
	stream  bool
	session string // client session ID prefix (Claude Code sends one)

	respModel string
	stop      string
	refusal   string // category of a refusal (stop_details), "none" if it named none
	usage     Usage
	gotUsage  bool
}

func newRequestRecord(r *http.Request, req AnthropicRequest) *requestRecord {
	session := r.Header.Get("X-Claude-Code-Session-Id")
	if len(session) > 8 {
		session = session[:8]
	}
	return &requestRecord{start: time.Now(), model: req.Model, stream: req.Stream, session: session}
}

// observe records the model, stop reason and usage from a response event.
func (rec *requestRecord) observe(event string, p map[string]interface{}) {
	switch event {
	case "message_start":
		if m, ok := p["message"].(map[string]interface{}); ok {
			if model, _ := m["model"].(string); model != "" {
				rec.respModel = model
			}
		}
	case "message_delta":
		if d, ok := p["delta"].(map[string]interface{}); ok {
			rec.stop, _ = d["stop_reason"].(string)
			rec.refusal = ""
			if rec.stop == "refusal" {
				rec.refusal = refusalCategory(d["stop_details"])
			}
		}
		if u, ok := p["usage"].(map[string]interface{}); ok {
			rec.usage = usageFromMap(u)
			rec.gotUsage = true
		}
	}
}

// observeResponse records a complete response.
func (rec *requestRecord) observeResponse(resp *AnthropicResponse) {
	if resp == nil {
		return
	}
	if resp.Model != "" {
		rec.respModel = resp.Model
	}
	rec.stop = resp.StopReason
	rec.refusal = ""
	if rec.stop == "refusal" {
		rec.refusal = refusalCategory(resp.StopDetails)
	}
	rec.usage = resp.Usage
	rec.gotUsage = true
}

// meter is an eventSink that records usage on its way to the real sink.
type meter struct {
	out eventSink
	rec *requestRecord
}

func (m *meter) send(event string, p map[string]interface{}) error {
	m.rec.observe(event, p)
	return m.out.send(event, p)
}

type tokenTotals struct {
	Input         int64 `json:"input"`
	CacheRead     int64 `json:"cache_read"`
	CacheCreation int64 `json:"cache_creation"`
	CacheWrite1h  int64 `json:"cache_creation_1h"` // part of CacheCreation kept for 1 hour
	Output        int64 `json:"output"`
}

func (t *tokenTotals) add(u Usage) {
	t.Input += int64(max(u.InputTokens, 0))
	t.CacheRead += int64(max(u.CacheReadInputTokens, 0))
	t.CacheCreation += int64(max(u.CacheCreationInputTokens, 0))
	t.Output += int64(max(u.OutputTokens, 0))
	if u.CacheCreation != nil {
		t.CacheWrite1h += int64(u.CacheCreation.Ephemeral1h)
	}
}

// cacheHitRatio is the share of input tokens read from the prompt cache.
func (t tokenTotals) cacheHitRatio() float64 {
	in := t.Input + t.CacheRead + t.CacheCreation
	if in == 0 {
		return 0
	}
	return float64(t.CacheRead) / float64(in)
}

type modelStats struct {
	Requests int64       `json:"requests"`
	Tokens   tokenTotals `json:"tokens"`
}

type checkResult struct {
	OK        bool      `json:"ok"`
	Summary   string    `json:"summary,omitempty"`
	Error     string    `json:"error,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
}

type serverStats struct {
	mu         sync.Mutex
	started    time.Time
	requests   int64
	failed     int64
	cancelled  int64
	overloaded int64
	tokens     tokenTotals
	byModel    map[string]*modelStats
	queued     int64
	check      *checkResult
}

func newServerStats() *serverStats {
	return &serverStats{started: time.Now(), byModel: map[string]*modelStats{}}
}

// finishRequest logs a completed request and adds it to the totals.
func (s *server) finishRequest(ctx context.Context, rec *requestRecord, err error) {
	st := s.stats
	st.mu.Lock()
	st.requests++
	outcome := "ok"
	switch {
	case err == nil:
	case errors.Is(err, errOverloaded):
		st.overloaded++
		outcome = "overloaded"
	case ctx.Err() != nil:
		st.cancelled++
		outcome = "cancelled"
	default:
		st.failed++
		outcome = "error"
	}
	if rec.gotUsage {
		st.tokens.add(rec.usage)
		model := firstNonEmpty(rec.respModel, rec.model)
		ms := st.byModel[model]
		if ms == nil {
			ms = &modelStats{}
			st.byModel[model] = ms
		}
		ms.Requests++
		ms.Tokens.add(rec.usage)
	}
	st.mu.Unlock()

	line := fmt.Sprintf("Request %s: mode=%s model=%s stream=%v", outcome, rec.mode, firstNonEmpty(rec.respModel, rec.model), rec.stream)
	if rec.session != "" {
		line += " session=" + rec.session
	}
	if rec.gotUsage {
		u := rec.usage
		line += fmt.Sprintf(" stop=%s in=%d cache_read=%d cache_write=%d out=%d",
			rec.stop, max(u.InputTokens, 0), max(u.CacheReadInputTokens, 0), max(u.CacheCreationInputTokens, 0), max(u.OutputTokens, 0))
		if c := u.CacheCreation; c != nil && c.Ephemeral5m > 0 {
			line += fmt.Sprintf(" cache_write_5m=%d", c.Ephemeral5m)
		}
		if rec.refusal != "" {
			line += " refusal=" + rec.refusal
		}
	}
	line += fmt.Sprintf(" dur=%.1fs", time.Since(rec.start).Seconds())
	log.Print(line)
}

// setCheck stores the latest self-check result.
func (s *server) setCheck(res checkResult) {
	s.stats.mu.Lock()
	s.stats.check = &res
	s.stats.mu.Unlock()
}

// lastCheck returns the latest self-check result, or nil before the first.
func (s *server) lastCheck() *checkResult {
	s.stats.mu.Lock()
	defer s.stats.mu.Unlock()
	if s.stats.check == nil {
		return nil
	}
	c := *s.stats.check
	return &c
}

// handleStats serves GET /stats.
func (s *server) handleStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErrorResponse(w, http.StatusMethodNotAllowed, "invalid_request_error", "Method not allowed")
		return
	}
	st := s.stats
	st.mu.Lock()
	models := map[string]modelStats{}
	for k, v := range st.byModel {
		models[k] = *v
	}
	out := map[string]interface{}{
		"version":        Version,
		"started_at":     st.started.UTC().Format(time.RFC3339),
		"uptime_seconds": int64(time.Since(st.started).Seconds()),
		"parking":        s.parks.stats(),
		"transcripts":    s.transcripts.stats(),
		"resident":       s.residents.stats(),
		"backend":        s.cfg.backend(),
		"requests": map[string]int64{
			"total": st.requests, "ok": st.requests - st.failed - st.cancelled - st.overloaded,
			"failed": st.failed, "cancelled": st.cancelled, "overloaded": st.overloaded,
		},
		"in_flight":       len(s.sem),
		"queued":          st.queued,
		"max_concurrency": cap(s.sem),
		"tokens":          st.tokens,
		"cache_hit_ratio": st.tokens.cacheHitRatio(),
		"models":          models,
		"self_check":      st.check,
	}
	st.mu.Unlock()
	writeJSON(w, out)
}
