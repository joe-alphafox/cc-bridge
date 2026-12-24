package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const parkTools = `"tools":[{"name":"get_weather","description":"Weather","input_schema":{"type":"object","properties":{"location":{"type":"string"}}}}]`

// parkFirst asks for the weather; the fake CLI answers with two tool calls.
const parkFirst = `{"model":"haiku","max_tokens":1000,` + parkTools + `,"messages":[
	{"role":"user","content":[{"type":"text","text":"Weather in Tokyo and Paris?","cache_control":{"type":"ephemeral"}}]}]}`

// parkFollowUp builds the client's next request: the history (with
// firstText as the first user message), the tool calls, then lastBlocks.
func parkFollowUp(stream bool, firstText, lastBlocks string) string {
	return `{"model":"haiku","max_tokens":1000,"stream":` + map[bool]string{true: "true", false: "false"}[stream] + `,` + parkTools + `,"messages":[
	{"role":"user","content":[{"type":"text","text":"` + firstText + `"}]},
	{"role":"assistant","content":[
		{"type":"tool_use","id":"toolu_P1","name":"get_weather","input":{"location":"Tokyo"}},
		{"type":"tool_use","id":"toolu_P2","name":"get_weather","input":{"location":"Paris"}}]},
	{"role":"user","content":[` + lastBlocks + `]}]}`
}

const parkResults = `{"type":"tool_result","tool_use_id":"toolu_P1","content":"sunny","cache_control":{"type":"ephemeral"}},
	{"type":"tool_result","tool_use_id":"toolu_P2","is_error":true,"content":[{"type":"text","text":"rain"},
		{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}`

// newParkCLI is a fake CLI replaying park.jsonl interactively, with parking on.
func newParkCLI(t *testing.T, mods ...func(*Config)) (*fakeCLI, string) {
	t.Helper()
	control := filepath.Join(t.TempDir(), "control.log")
	t.Setenv("FAKE_CLI_CONTROL_LOG", control)
	mods = append([]func(*Config){func(c *Config) { c.ParkMax, c.ParkTTL = 4, time.Minute }}, mods...)
	f := newFakeCLI(t, "park.jsonl", mods...)
	t.Cleanup(f.server.parks.closeAll)
	return f, control
}

func controlReplies(t *testing.T, path string, want int) []map[string]interface{} {
	t.Helper()
	var lines []string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		data, _ := os.ReadFile(path)
		if lines = strings.Split(strings.TrimSpace(string(data)), "\n"); len(data) > 0 && len(lines) >= want {
			break
		}
	}
	if len(lines) != want {
		t.Fatalf("control replies = %d %q, want %d", len(lines), lines, want)
	}
	out := make([]map[string]interface{}, len(lines))
	for i, l := range lines {
		var msg struct {
			Type     string                 `json:"type"`
			Response map[string]interface{} `json:"response"`
		}
		if err := json.Unmarshal([]byte(l), &msg); err != nil || msg.Type != "control_response" {
			t.Fatalf("bad control reply %q: %v", l, err)
		}
		out[i] = msg.Response
	}
	return out
}

func toolCalls(t *testing.T, msg AnthropicResponse) []string {
	t.Helper()
	var ids []string
	for _, b := range msg.Content {
		if b.Type == "tool_use" {
			ids = append(ids, b.ID)
		}
	}
	return ids
}

func TestPark_ContinuesTheSameCLI(t *testing.T) {
	f, control := newParkCLI(t)
	first := decodeMessage(t, f.post(parkFirst))
	if first.StopReason != "tool_use" || strings.Join(toolCalls(t, first), ",") != "toolu_P1,toolu_P2" {
		t.Fatalf("first response = %+v", first)
	}
	if st := f.server.parks.stats(); st.Waiting != 1 || st.Parked != 1 {
		t.Fatalf("after the tool calls: %+v", st)
	}

	events := readSSE(t, f.post(parkFollowUp(true, "Weather in Tokyo and Paris?", parkResults)))
	var text string
	for _, e := range events {
		if e.name == "content_block_delta" {
			text += e.data["delta"].(map[string]interface{})["text"].(string)
		}
	}
	if text != "Tokyo is sunny; Paris is rainy." || events[len(events)-1].name != "message_stop" {
		t.Fatalf("follow-up events = %+v", events)
	}
	if calls := f.calls(); len(calls) != 1 {
		t.Fatalf("CLI started %d times, want once: %q", len(calls), calls)
	}
	if st := f.server.parks.stats(); st.Waiting != 0 || st.Resumed != 1 || st.Missed != 0 {
		t.Errorf("after the follow-up: %+v", st)
	}

	r := controlReplies(t, control, 4)
	// Permission for the first call, granted once its result arrived.
	if r[0]["request_id"] != "perm_1" || r[0]["subtype"] != "success" {
		t.Errorf("reply 1 = %v", r[0])
	}
	allow := r[0]["response"].(map[string]interface{})
	if allow["behavior"] != "allow" || allow["updatedInput"].(map[string]interface{})["location"] != "Tokyo" {
		t.Errorf("permission = %v", allow)
	}
	mcp := func(i int) map[string]interface{} {
		return r[i]["response"].(map[string]interface{})["mcp_response"].(map[string]interface{})
	}
	if m := mcp(1); r[1]["request_id"] != "call_1" || m["id"].(float64) != 11 {
		t.Errorf("reply 2 = %v", r[1])
	} else if got, _ := json.Marshal(m["result"]); string(got) != `{"content":[{"text":"sunny","type":"text"}]}` {
		t.Errorf("result 1 = %s", got)
	}
	if r[2]["request_id"] != "perm_2" {
		t.Errorf("reply 3 = %v", r[2])
	}
	if got, _ := json.Marshal(mcp(3)["result"]); string(got) != `{"content":[{"text":"rain","type":"text"},{"data":"iVBORw0KGgo=","mimeType":"image/png","type":"image"}],"isError":true}` {
		t.Errorf("result 2 = %s", got)
	}
}

func TestPark_FallsBackToTheSessionFile(t *testing.T) {
	cases := []struct {
		name     string
		mods     []func(*Config)
		prepare  func(*fakeCLI)
		followUp string
		missed   int64
		resumed  int64
	}{
		{name: "history changed", followUp: parkFollowUp(false, "Weather in Rome?", parkResults), missed: 1},
		{name: "text next to the results", followUp: parkFollowUp(false, "Weather in Tokyo and Paris?",
			parkResults+`,{"type":"text","text":"also, hurry"}`)},
		{name: "expired", mods: []func(*Config){func(c *Config) { c.ParkTTL = 100 * time.Millisecond }},
			prepare:  func(*fakeCLI) { time.Sleep(400 * time.Millisecond) },
			followUp: parkFollowUp(false, "Weather in Tokyo and Paris?", parkResults), missed: 1},
		{name: "CLI died while parked", prepare: func(f *fakeCLI) {
			pp := f.server.parks
			pp.mu.Lock()
			for _, run := range pp.runs {
				run.p.cmd.Process.Kill()
				run.p.wait()
			}
			pp.mu.Unlock()
		}, followUp: parkFollowUp(false, "Weather in Tokyo and Paris?", parkResults), resumed: 1},
		{name: "parking off", mods: []func(*Config){func(c *Config) { c.ParkMax = 0 }},
			followUp: parkFollowUp(false, "Weather in Tokyo and Paris?", parkResults)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newParkCLI(t, tc.mods...)
			decodeMessage(t, f.post(parkFirst))
			if tc.prepare != nil {
				tc.prepare(f)
			}
			// The fallback resumes the session file: a new CLI answers
			// (the fake replays the same tool calls).
			msg := decodeMessage(t, f.post(tc.followUp))
			if strings.Join(toolCalls(t, msg), ",") != "toolu_P1,toolu_P2" {
				t.Fatalf("fallback response = %+v", msg)
			}
			calls := f.calls()
			if len(calls) != 2 || !strings.Contains(calls[1], "--resume ") {
				t.Fatalf("CLI calls = %q", calls)
			}
			if st := f.server.parks.stats(); st.Missed != tc.missed || st.Resumed != tc.resumed {
				t.Errorf("stats = %+v", st)
			}
			roles, _ := f.sessionContent()
			if strings.Join(roles, ",") != "user,assistant,user" {
				t.Errorf("session roles = %v", roles)
			}
		})
	}
}

func TestPark_CloseAllStopsParkedCLIs(t *testing.T) {
	f, _ := newParkCLI(t)
	decodeMessage(t, f.post(parkFirst))
	var run *parkedRun
	for _, r := range f.server.parks.runs {
		run = r
	}
	if run == nil {
		t.Fatal("nothing parked")
	}
	f.server.parks.closeAll()
	if run.p.cmd.ProcessState == nil {
		t.Fatal("parked CLI still running after closeAll")
	}
	if st := f.server.parks.stats(); st.Waiting != 0 {
		t.Errorf("stats = %+v", st)
	}
}

func TestParkPool_EvictsAndStops(t *testing.T) {
	start := func() *cliProcess {
		cmd := exec.Command("sleep", "30")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return &cliProcess{cmd: cmd, cancel: func() {}, ctx: context.Background()}
	}
	exited := func(p *cliProcess) bool { return p.cmd.ProcessState != nil }

	pp := newParkPool(1, time.Minute)
	a, b := start(), start()
	pp.park(a, "k1", []string{"toolu_a"})
	time.Sleep(5 * time.Millisecond)
	pp.park(b, "k2", []string{"toolu_b"})
	if !exited(a) || exited(b) {
		t.Fatalf("oldest run must be evicted: a=%v b=%v", exited(a), exited(b))
	}
	if run := pp.take([]string{"toolu_b"}, "other"); run != nil || !exited(b) {
		t.Fatalf("a changed conversation must stop the run (run=%v)", run)
	}
	c := start()
	pp.park(c, "k3", []string{"toolu_c", "toolu_d"})
	if run := pp.take([]string{"toolu_c"}, "k3"); run != nil {
		t.Fatal("must match all calls")
	}
	if exited(c) {
		t.Fatal("unknown calls must not stop other runs")
	}
	if run := pp.take([]string{"toolu_c", "toolu_d"}, "k3"); run == nil || run.p != c {
		t.Fatal("matching follow-up not found")
	}
	st := pp.stats()
	if st.Parked != 3 || st.Evicted != 1 || st.Missed != 2 || st.Resumed != 1 || st.Waiting != 0 {
		t.Errorf("stats = %+v", st)
	}
	c.stop()
}

func TestToolFollowUp(t *testing.T) {
	parse := func(s string) []Message {
		var req AnthropicRequest
		if err := json.Unmarshal([]byte(s), &req); err != nil {
			t.Fatal(err)
		}
		return req.Messages
	}
	msgs := parse(parkFollowUp(false, "hi", parkResults))
	calls, results, prefix, ok := toolFollowUp(msgs)
	if !ok || strings.Join(calls, ",") != "toolu_P1,toolu_P2" || len(prefix) != 1 || len(results) != 2 {
		t.Fatalf("toolFollowUp = %v %v %v %v", calls, results, prefix, ok)
	}
	for name, last := range map[string]string{
		"missing result": `{"type":"tool_result","tool_use_id":"toolu_P1","content":"x"}`,
		"unknown call":   `{"type":"tool_result","tool_use_id":"toolu_P1","content":"x"},{"type":"tool_result","tool_use_id":"toolu_X","content":"y"}`,
		"duplicate":      `{"type":"tool_result","tool_use_id":"toolu_P1","content":"x"},{"type":"tool_result","tool_use_id":"toolu_P1","content":"y"}`,
		"document":       `{"type":"tool_result","tool_use_id":"toolu_P1","content":"x"},{"type":"tool_result","tool_use_id":"toolu_P2","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBE"}}]}`,
		"image by URL":   `{"type":"tool_result","tool_use_id":"toolu_P1","content":"x"},{"type":"tool_result","tool_use_id":"toolu_P2","content":[{"type":"image","source":{"type":"url","url":"https://example.com/a.png"}}]}`,
	} {
		if _, _, _, ok := toolFollowUp(parse(parkFollowUp(false, "hi", last))); ok {
			t.Errorf("%s: must not continue a parked run", name)
		}
	}
	if _, _, _, ok := toolFollowUp(parse(parkFirst)); ok {
		t.Error("a plain user turn is not a follow-up")
	}
}

func TestMCPToolResult(t *testing.T) {
	for in, want := range map[string]string{
		`{"content":"ok"}`: `{"content":[{"text":"ok","type":"text"}]}`,
		`{"content":""}`:   `{"content":[]}`,
		`{}`:               `{"content":[]}`,
		`{"content":[{"type":"text","text":"  "},{"type":"tool_reference","tool_name":"WebFetch"}],"is_error":true}`: `{"content":[{"text":"Tool loaded: WebFetch","type":"text"}],"isError":true}`,
		`{"content":[{"type":"search_result","title":"t"}]}`:                                                         `{"content":[{"text":"{\"title\":\"t\",\"type\":\"search_result\"}","type":"text"}]}`,
	} {
		var b map[string]interface{}
		json.Unmarshal([]byte(in), &b)
		res, ok := mcpToolResult(b)
		got, _ := json.Marshal(res)
		if !ok || string(got) != want {
			t.Errorf("mcpToolResult(%s) = %s %v, want %s", in, got, ok, want)
		}
	}
}

func TestParkKey(t *testing.T) {
	spec := runSpec{Model: "haiku", System: "sys", ClientTools: []mcpTool{{Name: "a"}}}
	msgs := func(cc bool) []Message {
		block := map[string]interface{}{"type": "text", "text": "hi"}
		if cc {
			block["cache_control"] = map[string]interface{}{"type": "ephemeral"}
		}
		return []Message{{Role: "user", Content: []interface{}{block}}}
	}
	base := parkKey(spec, relayOptions{}, msgs(false))
	if parkKey(spec, relayOptions{}, msgs(true)) != base {
		t.Error("cache_control must not change the key")
	}
	if parkKey(spec, relayOptions{}, []Message{{Role: "user", Content: "hi"}}) != base {
		t.Error("a string must have the key of its text block (Claude Code sends both)")
	}
	other := spec
	other.System = "changed"
	if parkKey(other, relayOptions{}, msgs(false)) == base {
		t.Error("system prompt must change the key")
	}
	other = spec
	other.Effort = "high"
	if parkKey(other, relayOptions{}, msgs(false)) == base {
		t.Error("effort must change the key")
	}
	if parkKey(spec, relayOptions{includeThinking: true}, msgs(false)) == base {
		t.Error("thinking must change the key")
	}
}

func TestClientMCPTools_LiftResultSizeLimit(t *testing.T) {
	tools := clientMCPTools([]Tool{{Name: "Bash", InputSchema: map[string]interface{}{"type": "object"}}})
	data, _ := json.Marshal(tools)
	if !strings.Contains(string(data), `"_meta":{"anthropic/maxResultSizeChars":100000000}`) {
		t.Errorf("tools = %s", data)
	}
}

// A parked CLI outlives its transcript when the store evicts it or its TTL
// ends. The CLI then writes on in a new file without the conversation's
// beginning, which must neither be resumed nor stay on disk.
func TestPark_LostTranscriptIsNotResumed(t *testing.T) {
	const question = "Weather in Tokyo and Paris?"
	const reply = "Tokyo is sunny; Paris is rainy."
	text := func(role, s string) string {
		return `{"role":"` + role + `","content":[{"type":"text","text":"` + s + `"}]},`
	}
	for name, earlier := range map[string]string{
		"new session":     "",                                            // the CLI's file is in ProjectsDir
		"resumed session": text("user", "hi") + text("assistant", "hey"), // in SessionDir
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := newParkCLI(t, func(c *Config) {
				// As in the sandbox: transcripts stay inside the session directory.
				c.ProjectsDir = filepath.Join(c.SessionDir, "projects")
				c.TranscriptMax, c.TranscriptTTL = 1, time.Minute
				t.Setenv("FAKE_CLI_PROJECTS", c.ProjectsDir)
			})
			files := func() []string {
				a, _ := filepath.Glob(filepath.Join(f.server.cfg.SessionDir, "*.jsonl"))
				b, _ := filepath.Glob(filepath.Join(f.server.cfg.ProjectsDir, "*", "*.jsonl"))
				return append(a, b...)
			}
			waitNoFiles := func(when string) {
				t.Helper()
				for deadline := time.Now().Add(5 * time.Second); len(files()) > 0; time.Sleep(20 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Errorf("%s: transcripts left: %v", when, files())
						return
					}
				}
			}
			request := func(body string) string {
				return strings.Replace(body, `"messages":[`, `"messages":[`+earlier, 1)
			}

			decodeMessage(t, f.post(request(parkFirst)))
			waitStored(t, f, 1)
			f.server.transcripts.add("another conversation", "", nil) // evicts it
			waitNoFiles("after the eviction")

			followUp := request(parkFollowUp(false, question, parkResults))
			if got := decodeMessage(t, f.post(followUp)); got.Content[0].Text != reply {
				t.Fatalf("follow-up = %+v", got)
			}
			if st := f.server.parks.stats(); st.Resumed != 1 {
				t.Fatalf("park stats = %+v, want the parked CLI used", st)
			}
			waitNoFiles("after the parked CLI ended")

			next := strings.TrimSuffix(followUp, "]}") + `,` + text("assistant", reply) + `{"role":"user","content":"Thanks"}]}`
			f.post(next).Body.Close()
			_, contents := f.sessionContent()
			data, _ := json.Marshal(contents)
			for _, want := range []string{question, "toolu_P1", "sunny", "toolu_P2", reply, "Thanks"} {
				if !strings.Contains(string(data), want) {
					t.Errorf("the CLI was not given %q: %s", want, data)
				}
			}
		})
	}
}
