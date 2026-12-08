package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestCLIBaseEnv(t *testing.T) {
	in := []string{
		"PATH=/usr/bin", "HOME=/home/u", "CLAUDECODE=1", "CLAUDE_CODE_ENTRYPOINT=claude-desktop",
		"CLAUDE_CODE_SESSION_ID=abc", "CLAUDE_EFFORT=high", "ANTHROPIC_BASE_URL=http://x", "ANTHROPIC_API_KEY=k",
		"CC_BRIDGE_API_KEY=secret", "CLAUDE_CONFIG_DIR=/cfg", "HTTPS_PROXY=http://p",
	}
	got := strings.Join(cliBaseEnv(in, []string{"ANTHROPIC_BASE_URL", " "}), "\n")
	for _, want := range []string{"PATH=/usr/bin", "HOME=/home/u", "CLAUDE_CONFIG_DIR=/cfg", "HTTPS_PROXY=http://p", "ANTHROPIC_BASE_URL=http://x", "NO_COLOR=1"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in\n%s", want, got)
		}
	}
	for _, bad := range []string{"CLAUDECODE", "ENTRYPOINT", "SESSION_ID", "CLAUDE_EFFORT", "ANTHROPIC_API_KEY", "secret"} {
		if strings.Contains(got, bad) {
			t.Errorf("%s leaked into\n%s", bad, got)
		}
	}
}

// The CLI process gets the filtered environment.
func TestCLIEnv_StripsInheritedClaudeVars(t *testing.T) {
	t.Setenv("CLAUDE_CODE_ENTRYPOINT", "claude-desktop")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "leaked")
	f := newFakeCLI(t, "text.jsonl")
	resp := f.post(`{"model":"claude-haiku-5-5","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
	io.Copy(io.Discard, resp.Body)
	env, _ := os.ReadFile(f.envAll)
	if strings.Contains(string(env), "claude-desktop") || strings.Contains(string(env), "leaked") {
		t.Errorf("inherited Claude Code variables reached the CLI:\n%s", env)
	}
	if !strings.Contains(string(env), "CLAUDE_CODE_DISABLE_CRON=1") {
		t.Errorf("fixed variables missing:\n%s", env)
	}
}

func TestClassifyCLIError(t *testing.T) {
	cases := []struct {
		in         apiError
		kind       string
		wantStatus int
		wantType   string
	}{
		{apiError{500, "api_error", "Prompt is too long", 0}, "", 400, "invalid_request_error"},
		{apiError{500, "api_error", "You've hit your limit · resets 3pm", 0}, "", 429, "rate_limit_error"},
		{apiError{500, "api_error", "something", 0}, "rate_limit", 429, "rate_limit_error"},
		{apiError{500, "api_error", "something", 0}, "authentication_failed", 401, "authentication_error"},
		{apiError{500, "api_error", "API Error: Overloaded", 0}, "", 529, "overloaded_error"},
		{apiError{500, "api_error", "boom", 0}, "unknown", 500, "api_error"},
		{apiError{404, "not_found_error", "no model", 0}, "rate_limit", 404, "not_found_error"},
	}
	for _, c := range cases {
		got := classifyCLIError(&c.in, c.kind, 0)
		if got.Status != c.wantStatus || got.Type != c.wantType {
			t.Errorf("%q/%q: got %d %s, want %d %s", c.in.Message, c.kind, got.Status, got.Type, c.wantStatus, c.wantType)
		}
	}
	if got := classifyCLIError(&apiError{Status: 429, Type: "rate_limit_error"}, "", 90); got.RetryAfter != 90 {
		t.Errorf("RetryAfter = %d, want 90", got.RetryAfter)
	}
}

// A rejected rate-limit window becomes a 429 with Retry-After.
func TestRateLimitedRequest(t *testing.T) {
	f := newFakeCLI(t, "ratelimited.jsonl")
	resp := f.post(`{"model":"claude-haiku-5-5","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 429 || !strings.Contains(string(body), "rate_limit_error") {
		t.Fatalf("got %d %s", resp.StatusCode, body)
	}
	ra, err := strconv.Atoi(resp.Header.Get("Retry-After"))
	if err != nil || ra <= 0 {
		t.Errorf("Retry-After = %q", resp.Header.Get("Retry-After"))
	}
	if ev := f.server.usage.recentEvents()["five_hour"]; ev.Status != "rejected" {
		t.Errorf("rate limit event not recorded: %+v", ev)
	}
}

func TestHandleUsage(t *testing.T) {
	f := newFakeCLI(t, "usage.jsonl")
	get := func() map[string]interface{} {
		resp, err := http.Get(f.srv.URL + "/usage")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("status %d: %s", resp.StatusCode, body)
		}
		if strings.Contains(string(body), "example.com") || strings.Contains(string(body), "member_dashboard") {
			t.Errorf("account details leaked: %s", body)
		}
		var out map[string]interface{}
		json.Unmarshal(body, &out)
		return out
	}
	out := get()
	limits, _ := out["rate_limits"].(map[string]interface{})
	if out["subscription_type"] != "team" || limits["five_hour"] == nil || limits["model_scoped"] == nil {
		t.Errorf("unexpected /usage: %v", out)
	}
	if _, ok := limits["seven_day_opus"]; ok {
		t.Errorf("null windows should be omitted: %v", limits)
	}
	get() // served from cache
	if n := len(f.calls()); n != 1 {
		t.Errorf("CLI ran %d times, want 1 (cached)", n)
	}
}
