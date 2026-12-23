package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Subscription usage. GET /usage asks the CLI for the account's rate-limit
// windows (the SDK get_usage control request; no model call), and every
// request's rate_limit_event lines are remembered. A rejected window gives
// 429 errors a Retry-After.

const usageRequest = `{"type":"control_request","request_id":"ccbridge_init","request":{"subtype":"initialize"}}` + "\n" +
	`{"type":"control_request","request_id":"ccbridge_usage","request":{"subtype":"get_usage","skip_behaviors":true}}` + "\n"

// usageTTL is how long a /usage answer is reused.
const usageTTL = time.Minute

// usageRateLimitFields are the rate_limits fields passed on by /usage: the
// usage windows and extra-usage state, nothing that identifies the account.
var usageRateLimitFields = []string{
	"five_hour", "seven_day", "seven_day_opus", "seven_day_sonnet", "seven_day_fable", "seven_day_oauth_apps",
	"limits", "model_scoped", "extra_usage",
}

// rateLimitInfo is the part of a rate_limit_event the bridge uses.
type rateLimitInfo struct {
	Status        string   `json:"status"` // allowed, allowed_warning, rejected
	RateLimitType string   `json:"rateLimitType"`
	ResetsAt      int64    `json:"resetsAt"` // Unix seconds
	Utilization   *float64 `json:"utilization,omitempty"`
}

type rateLimitSeen struct {
	rateLimitInfo
	SeenAt time.Time `json:"seen_at"`
}

// usageTracker holds the latest rate-limit state.
type usageTracker struct {
	mu      sync.Mutex
	events  map[string]rateLimitSeen // by rateLimitType
	cached  map[string]interface{}
	fetched time.Time
	fetchMu sync.Mutex // one get_usage at a time
}

func newUsageTracker() *usageTracker {
	return &usageTracker{events: map[string]rateLimitSeen{}}
}

// noteRateLimit records a rate_limit_event and logs status changes.
func (u *usageTracker) noteRateLimit(raw json.RawMessage) {
	var info rateLimitInfo
	if len(raw) == 0 || json.Unmarshal(raw, &info) != nil || info.Status == "" {
		return
	}
	key := firstNonEmpty(info.RateLimitType, "unknown")
	u.mu.Lock()
	prev, had := u.events[key]
	u.events[key] = rateLimitSeen{rateLimitInfo: info, SeenAt: time.Now()}
	u.mu.Unlock()
	if (!had && info.Status != "allowed") || (had && prev.Status != info.Status) {
		log.Printf("Rate limit %s: %s (resets %s)", key, info.Status, formatUnix(info.ResetsAt))
	}
}

// retryAfter returns the seconds until the latest rejected window resets,
// or 0 when none is known.
func (u *usageTracker) retryAfter() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	now := time.Now().Unix()
	best := int64(0)
	for _, e := range u.events {
		if e.Status == "rejected" && e.ResetsAt > now && (best == 0 || e.ResetsAt < best) {
			best = e.ResetsAt
		}
	}
	if best == 0 {
		return 0
	}
	return int(best - now)
}

// recentEvents returns the recorded events whose window has not reset yet.
func (u *usageTracker) recentEvents() map[string]rateLimitSeen {
	u.mu.Lock()
	defer u.mu.Unlock()
	now := time.Now().Unix()
	out := make(map[string]rateLimitSeen, len(u.events))
	for k, v := range u.events {
		if v.ResetsAt > 0 && v.ResetsAt <= now {
			continue // that window has reset
		}
		out[k] = v
	}
	return out
}

func formatUnix(t int64) string {
	if t <= 0 {
		return "unknown"
	}
	return time.Unix(t, 0).UTC().Format(time.RFC3339)
}

// fetchCLIUsage asks the CLI for the account's usage and returns the
// filtered answer.
func fetchCLIUsage(ctx context.Context, cfg Config) (map[string]interface{}, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	p, err := startProcess(ctx, cfg, append([]string{"-p"}, baseCLIArgs()...), nil, []byte(usageRequest), false)
	if err != nil {
		return nil, err
	}
	defer p.stop()

	for {
		line, err := p.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if line.Type != "control_response" {
			continue
		}
		var resp struct {
			Subtype   string `json:"subtype"`
			RequestID string `json:"request_id"`
			Error     string `json:"error"`
			Response  struct {
				SubscriptionType    string                     `json:"subscription_type"`
				RateLimitsAvailable *bool                      `json:"rate_limits_available"`
				RateLimits          map[string]json.RawMessage `json:"rate_limits"`
			} `json:"response"`
		}
		if err := json.Unmarshal(line.Response, &resp); err != nil {
			return nil, newAPIError(502, "api_error", "unexpected Claude CLI get_usage response: "+err.Error())
		}
		if resp.RequestID != "ccbridge_usage" {
			continue
		}
		if resp.Subtype != "success" {
			return nil, newAPIError(502, "api_error", "Claude CLI get_usage failed: "+resp.Error)
		}
		limits := map[string]json.RawMessage{}
		for _, f := range usageRateLimitFields {
			if v, ok := resp.Response.RateLimits[f]; ok && string(v) != "null" {
				limits[f] = v
			}
		}
		out := map[string]interface{}{
			"subscription_type": resp.Response.SubscriptionType,
			"rate_limits":       limits,
		}
		if resp.Response.RateLimitsAvailable != nil {
			out["rate_limits_available"] = *resp.Response.RateLimitsAvailable
		}
		return out, nil
	}
	if ctx.Err() != nil {
		return nil, newAPIError(504, "api_error", "Claude CLI did not answer get_usage in time")
	}
	return nil, p.exitError()
}

// handleUsage serves GET /usage. ?refresh=1 bypasses the one-minute cache.
func (s *server) handleUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErrorResponse(w, http.StatusMethodNotAllowed, "invalid_request_error", "Method not allowed")
		return
	}
	if s.cfg.SDK != nil {
		// Usage windows belong to a Claude subscription.
		writeErrorResponse(w, http.StatusNotFound, "not_found_error", "The SDK backend uses an API key, which has no subscription usage windows")
		return
	}
	u := s.usage
	u.fetchMu.Lock()
	defer u.fetchMu.Unlock()

	u.mu.Lock()
	cached, fetched := u.cached, u.fetched
	u.mu.Unlock()
	if cached == nil || time.Since(fetched) > usageTTL || r.URL.Query().Get("refresh") != "" {
		fresh, err := fetchCLIUsage(r.Context(), s.cfg)
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			writeAPIError(w, asAPIError(err))
			return
		}
		cached, fetched = fresh, time.Now()
		u.mu.Lock()
		u.cached, u.fetched = cached, fetched
		u.mu.Unlock()
	}
	out := map[string]interface{}{}
	for k, v := range cached {
		out[k] = v
	}
	out["fetched_at"] = fetched.UTC().Format(time.RFC3339)
	out["recent_rate_limit_events"] = u.recentEvents()
	writeJSON(w, out)
}

// CLI error mapping. The CLI reports API errors on its result line, usually
// with api_error_status; the assistant line before it carries an error kind
// (rate_limit, authentication_failed, ...). Errors without a status default
// to 500, which clients retry; these rules give them the right status.

var (
	promptTooLongRe = regexp.MustCompile(`(?i)prompt is too long`)
	overloadedRe    = regexp.MustCompile(`(?i)overloaded`)
	rateLimitRe     = regexp.MustCompile(`(?i)(usage limit|rate limit|hit your limit|limit reached)`)
)

var errorKindStatus = map[string]int{
	"rate_limit":            429,
	"authentication_failed": 401,
	"billing_error":         400,
	"invalid_request":       400,
	"model_not_found":       404,
	"overloaded":            529,
}

// classifyCLIError adjusts an error from the CLI's result line. kind is the
// error field of the last assistant line ("" if none); retryAfter is the
// tracker's wait for a rejected window.
func classifyCLIError(ae *apiError, kind string, retryAfter int) *apiError {
	out := *ae
	switch {
	case promptTooLongRe.MatchString(out.Message):
		// Clients compact the conversation on this error.
		out.Status, out.Type = 400, "invalid_request_error"
	case out.Status == 500 || out.Status == 0:
		if st, ok := errorKindStatus[kind]; ok {
			out.Status = st
		} else if overloadedRe.MatchString(out.Message) {
			out.Status = 529
		} else if rateLimitRe.MatchString(out.Message) {
			out.Status = 429
		}
		if out.Status != ae.Status {
			out.Type = statusErrorTypes[out.Status]
		}
	}
	if out.Status == 429 && out.RetryAfter == 0 {
		out.RetryAfter = retryAfter
	}
	return &out
}

// assistantErrorKind returns the error kind of a CLI assistant line.
func assistantErrorKind(l cliLine) string {
	if l.Type != "assistant" || len(l.Error) == 0 {
		return ""
	}
	var kind string
	if json.Unmarshal(l.Error, &kind) == nil {
		return strings.TrimSpace(kind)
	}
	return ""
}

// observe handles the CLI lines that carry rate-limit and error state. It
// updates *kind with the error kind of an assistant line.
func (u *usageTracker) observe(l cliLine, kind *string) {
	switch l.Type {
	case "rate_limit_event":
		u.noteRateLimit(l.RateLimitInfo)
	case "assistant":
		if k := assistantErrorKind(l); k != "" {
			*kind = k
		}
	case "system":
		if l.Subtype == "api_retry" {
			log.Printf("Claude CLI is retrying an API call: %s", truncate(string(l.raw), 300))
		}
	}
}

// resultError is line.resultError with the bridge's error mapping.
func (u *usageTracker) resultError(l cliLine, kind string) *apiError {
	return classifyCLIError(l.resultError(), kind, u.retryAfter())
}
