package main

import (
	"os"
	"testing"
)

// Hosts clean the system temp directory on a schedule (systemd-tmpfiles
// removes what has not changed for 10 days). A bridge whose working or
// session directory was removed must recreate it instead of failing every
// request until it is restarted.
func TestRequests_RecreateRemovedTempDirs(t *testing.T) {
	for _, c := range []struct{ name, body string }{
		{"first turn", `{"model":"claude-haiku-5-5","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`},
		{"later turn (session file)", `{"model":"claude-haiku-5-5","max_tokens":100,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"},{"role":"user","content":"more"}]}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeCLI(t, "text.jsonl")
			for _, dir := range []string{f.server.cfg.WorkDir, f.server.cfg.SessionDir} {
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
			}
			resp := f.post(c.body)
			if resp.StatusCode != 200 {
				t.Fatalf("status = %d after the temp directories were removed", resp.StatusCode)
			}
			decodeMessage(t, resp)
			if _, err := os.Stat(f.server.cfg.WorkDir); err != nil {
				t.Errorf("working directory not recreated: %v", err)
			}
		})
	}
}
