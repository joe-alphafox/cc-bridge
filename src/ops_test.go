package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func getStats(t *testing.T, f *fakeCLI, key string) (int, map[string]interface{}) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, f.srv.URL+"/stats", nil)
	if key != "" {
		req.Header.Set("x-api-key", key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]interface{}
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestStats_CountsUsage(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl", func(c *Config) { c.APIKey = "k" })
	if code, _ := getStats(t, f, ""); code != http.StatusUnauthorized {
		t.Errorf("/stats without key = %d", code)
	}
	body := `{"model":"claude-haiku-5-5","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`
	want := decodeMessage(t, f.post(body, "x-api-key", "k")).Usage
	readSSE(t, f.post(strings.Replace(body, `"max_tokens"`, `"stream":true,"max_tokens"`, 1), "x-api-key", "k"))

	code, st := getStats(t, f, "k")
	if code != http.StatusOK {
		t.Fatalf("/stats = %d", code)
	}
	reqs := st["requests"].(map[string]interface{})
	if reqs["total"].(float64) != 2 || reqs["ok"].(float64) != 2 {
		t.Errorf("requests = %v", reqs)
	}
	tok := st["tokens"].(map[string]interface{})
	if int(tok["output"].(float64)) != 2*want.OutputTokens || int(tok["cache_read"].(float64)) != 2*want.CacheReadInputTokens {
		t.Errorf("tokens = %v, per request %+v", tok, want)
	}
	if len(st["models"].(map[string]interface{})) != 1 || st["max_concurrency"].(float64) != 2 {
		t.Errorf("stats = %v", st)
	}
}

func TestAcquire_QueueTimeoutReturns529(t *testing.T) {
	f := newFakeCLI(t, "text.jsonl", func(c *Config) { c.MaxConcurrency = 1; c.QueueTimeout = 200 * time.Millisecond })
	f.server.sem <- struct{}{} // the only slot is busy
	resp := f.post(`{"model":"claude-haiku-5-5","messages":[{"role":"user","content":"hi"}]}`)
	var e ErrorResponse
	json.NewDecoder(resp.Body).Decode(&e)
	if resp.StatusCode != 529 || e.Error.Type != "overloaded_error" {
		t.Errorf("busy = %d %+v", resp.StatusCode, e)
	}
	if _, st := getStats(t, f, ""); st["requests"].(map[string]interface{})["overloaded"].(float64) != 1 {
		t.Errorf("overloaded not counted: %v", st["requests"])
	}
	<-f.server.sem
	if resp := f.post(`{"model":"claude-haiku-5-5","messages":[{"role":"user","content":"hi"}]}`); resp.StatusCode != http.StatusOK {
		t.Errorf("free slot = %d", resp.StatusCode)
	}
}

func TestSelfCheckLoop_StoresResult(t *testing.T) {
	s := newServer(Config{CLIPath: filepath.Join(t.TempDir(), "missing-claude")})
	s.selfCheckLoop(context.Background(), 0)
	c := s.lastCheck()
	if c == nil || c.OK || !strings.Contains(c.Error, "--version") {
		t.Errorf("check = %+v", c)
	}
}

func TestInstanceDirs_CleansDeadInstances(t *testing.T) {
	base := t.TempDir()
	// A dead process: a PID far above any real one.
	dead := filepath.Join(base, "999999999-123")
	alive := filepath.Join(base, strconv.Itoa(os.Getppid())+"-456")
	other := filepath.Join(base, "notapid")
	for _, d := range []string{dead, alive, other} {
		os.MkdirAll(filepath.Join(d, "sessions"), 0o700)
	}
	instance, work, sessions, err := instanceDirs(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dead); !os.IsNotExist(err) {
		t.Errorf("dead instance dir kept")
	}
	if work != filepath.Join(base, "work") {
		t.Errorf("work = %s, want a fixed path", work)
	}
	for _, d := range []string{alive, other, work, sessions} {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("%s removed: %v", d, err)
		}
	}
	if !strings.HasPrefix(filepath.Base(instance), strconv.Itoa(os.Getpid())+"-") {
		t.Errorf("instance = %s", instance)
	}
	removeInstance(instance)
	if _, err := os.Stat(instance); !os.IsNotExist(err) {
		t.Errorf("instance not removed")
	}
	if _, err := os.Stat(work); err != nil {
		t.Errorf("shared work dir removed: %v", err)
	}
}

func TestCLIScratchDir(t *testing.T) {
	got := cliScratchDir("/tmp/ccbridge-1001/42-7/work")
	if !strings.HasSuffix(got, "/claude-"+strconv.Itoa(os.Getuid())+"/-tmp-ccbridge-1001-42-7-work") {
		t.Errorf("scratch = %s", got)
	}
}
