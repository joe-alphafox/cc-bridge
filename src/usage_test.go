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
		"PATH=/usr/bin", "HOME=/home/u", "CLAUDECODE=1", "CLAUDE_CODE_ENTRYPOINT=sdk-cli",
		"CLAUDE_CODE_SESSION_ID=abc", "CLAUDE_EFFORT=high", "ANTHROPIC_BASE_URL=http://x", "ANTHROPIC_API_KEY=k",
		"CC_BRIDGE_API_KEY=secret", "CLAUDE_CONFIG_DIR=/cfg", "HTTPS_PROXY=http://p",
	}
	got := strings.Join(cliBaseEnv(in, []string{"ANTHROPIC_BASE_URL", "CLAUDE_CODE_ENTRYPOINT", " "}), "\n")
	for _, want := range []string{"PATH=/usr/bin", "HOME=/home/u", "CLAUDE_CONFIG_DIR=/cfg", "HTTPS_PROXY=http://p", "ANTHROPIC_BASE_URL=http://x", "NO_COLOR=1", "CLAUDE_CODE_ENTRYPOINT=claude-desktop"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in\n%s", want, got)
		}
	}
	for _, bad := range []string{"CLAUDECODE", "sdk-cli", "SESSION_ID", "CLAUDE_EFFORT", "ANTHROPIC_API_KEY", "secret"} {
		if strings.Contains(got, bad) {
			t.Errorf("%s leaked into\n%s", bad, got)
		}
	}
}

// The CLI process gets the filtered environment.
func TestCLIEnv_StripsInheritedClaudeVars(t *testing.T) {
	t.Setenv("CLAUDE_CODE_ENTRYPOINT", "sdk-cli")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "leaked")
	f := newFakeCLI(t, "text.jsonl")
	resp := f.post(`{"model":"claude-haiku-5-5","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
	io.Copy(io.Discard, resp.Body)
	env, _ := os.ReadFile(f.envAll)
	if strings.Contains(string(env), "sdk-cli") || strings.Contains(string(env), "leaked") {
		t.Errorf("inherited Claude Code variables reached the CLI:\n%s", env)
	}
	if !strings.Contains(string(env), "CLAUDE_CODE_ENTRYPOINT=claude-desktop") {
		t.Errorf("CLI identity missing:\n%s", env)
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
	if fable, _ := limits["seven_day_fable"].(map[string]interface{}); fable["utilization"] != float64(17) {
		t.Errorf("seven_day_fable not passed on: %v", limits)
	}
	if _, ok := limits["seven_day_opus"]; ok {
		t.Errorf("null windows should be omitted: %v", limits)
	}
	get() // served from cache
	if n := len(f.calls()); n != 1 {
		t.Errorf("CLI ran %d times, want 1 (cached)", n)
	}
}

func TestSDKHandleUsage(t *testing.T) {
	f := newFakeSDK(t, "none")
	resp, err := http.Get(f.srv.URL + "/usage")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	var out struct {
		SubscriptionType    string                     `json:"subscription_type"`
		RateLimitsAvailable bool                       `json:"rate_limits_available"`
		RateLimits          map[string]json.RawMessage `json:"rate_limits"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	if out.SubscriptionType != "team" || !out.RateLimitsAvailable || out.RateLimits["five_hour"] == nil {
		t.Errorf("unexpected /usage: %s", body)
	}
	if _, ok := out.RateLimits["seven_day"]; ok {
		t.Errorf("a missing weekly window must stay omitted: %s", body)
	}
	if strings.Contains(string(body), "account_email") || strings.Contains(string(body), "someone@example.com") {
		t.Errorf("account details leaked: %s", body)
	}
}

func TestFoldSystemMessages(t *testing.T) {
	in := []Message{
		{Role: "system", Content: "first"},
		{Role: "user", Content: "hello"},
		{Role: "assistant", Content: "hi"},
		{Role: "system", Content: []interface{}{map[string]interface{}{"type": "text", "text": "middle"}}},
		{Role: "user", Content: []interface{}{map[string]interface{}{"type": "tool_result", "tool_use_id": "t1", "content": "ok"}, map[string]interface{}{"type": "text", "text": "go on"}}},
		{Role: "system", Content: "last"},
		{Role: "system", Content: "  "},
	}
	out, left := foldSystemMessages(in)
	if len(out) != 3 || len(left) != 0 {
		t.Fatalf("out=%v left=%v", out, left)
	}
	texts := func(m Message) []string {
		var s []string
		for _, b := range m.Content.([]interface{}) {
			bm := b.(map[string]interface{})
			if bm["type"] == "text" {
				s = append(s, bm["text"].(string))
			} else {
				s = append(s, bm["type"].(string))
			}
		}
		return s
	}
	want := [][]string{
		{"<client_system_message>\nfirst\n</client_system_message>", "hello", "<client_system_message>\nmiddle\n</client_system_message>"},
		nil,
		{"tool_result", "go on", "<client_system_message>\nlast\n</client_system_message>"},
	}
	for i, w := range want {
		if w == nil {
			continue
		}
		if got := texts(out[i]); strings.Join(got, "|") != strings.Join(w, "|") {
			t.Errorf("message %d = %q, want %q", i, got, w)
		}
	}
	// A trailing system message stays with its user message as the
	// conversation grows, so earlier messages do not change.
	turn1, _ := foldSystemMessages([]Message{{Role: "user", Content: "q1"}, {Role: "system", Content: "s1"}})
	turn2, _ := foldSystemMessages([]Message{{Role: "user", Content: "q1"}, {Role: "system", Content: "s1"}, {Role: "assistant", Content: "a1"}, {Role: "user", Content: "q2"}, {Role: "system", Content: "s2"}})
	if shortHash(turn1[0].Content) != shortHash(turn2[0].Content) {
		t.Errorf("first message changed: %v vs %v", turn1[0].Content, turn2[0].Content)
	}
	// The input is not modified (requests may be retried).
	if s, _ := in[1].Content.(string); s != "hello" {
		t.Errorf("input modified: %v", in[1].Content)
	}
	if _, left := foldSystemMessages([]Message{{Role: "system", Content: "only"}}); len(left) != 1 {
		t.Errorf("leftover = %v", left)
	}
}

func TestRecentEvents_DropsResetWindows(t *testing.T) {
	u := newUsageTracker()
	u.noteRateLimit(json.RawMessage(`{"status":"rejected","rateLimitType":"five_hour","resetsAt":1000}`))
	u.noteRateLimit(json.RawMessage(`{"status":"allowed_warning","rateLimitType":"seven_day","resetsAt":4102444800}`))
	ev := u.recentEvents()
	if _, ok := ev["five_hour"]; ok || ev["seven_day"].Status != "allowed_warning" {
		t.Errorf("events = %+v", ev)
	}
	if u.retryAfter() != 0 {
		t.Errorf("a reset window must not give a Retry-After")
	}
}

func TestTraceRequest_HashesIgnoreCacheControl(t *testing.T) {
	a := []interface{}{map[string]interface{}{"type": "text", "text": "x", "cache_control": map[string]interface{}{"type": "ephemeral"}}}
	b := []interface{}{map[string]interface{}{"type": "text", "text": "x"}}
	if shortHash(withoutKey(a, "cache_control")) != shortHash(withoutKey(b, "cache_control")) {
		t.Error("cache_control changes the hash")
	}
}

func TestSystemSectionsDiff(t *testing.T) {
	a := systemSections("x-anthropic-billing-header:\n\nIntro.\n# Tone\nBe nice.\n# Environment\ncwd: /a\n")
	b := systemSections("x-anthropic-billing-header:\n\nIntro.\n# Tone\nBe nice.\n# Environment\ncwd: /a/b\n## Deferred tools\nfoo\n")
	got := diffSections(a, b)
	if !strings.Contains(got, `~"# Environment"`) || !strings.Contains(got, `+"## Deferred tools"`) || strings.Contains(got, "Tone") || strings.Contains(got, "cwd") {
		t.Errorf("diff = %s", got)
	}
	if diffSections(a, a) != "" {
		t.Error("identical prompts must not differ")
	}
}

func TestBlockTypes(t *testing.T) {
	c := []interface{}{
		map[string]interface{}{"type": "tool_result", "content": []interface{}{map[string]interface{}{"type": "image"}}},
		map[string]interface{}{"type": "text"}, map[string]interface{}{"type": "image"},
	}
	if got := blockTypes(c); got != "(r:i,t,i)" {
		t.Errorf("blockTypes = %s", got)
	}
	if blockTypes("hi") != "(t)" {
		t.Error("string content")
	}
}
