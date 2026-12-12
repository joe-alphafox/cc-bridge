package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// refusal.jsonl is not a capture: a refusal cannot be asked for. It follows
// text.jsonl, with the message_delta of a refusal as the Messages API sends
// it: stop_reason "refusal" and stop_details naming the usage-policy category.
// A relay in front of the bridge reads that category to decide how to treat
// the customer, so it has to reach the client unchanged.

func stopDetailsCategory(t *testing.T, details interface{}) interface{} {
	t.Helper()
	m, ok := details.(map[string]interface{})
	if !ok {
		t.Fatalf("stop_details = %#v, want an object", details)
	}
	return m["category"]
}

func TestMessages_RefusalKeepsStopDetails(t *testing.T) {
	f := newFakeCLI(t, "refusal.jsonl")
	t.Setenv("FAKE_CLI_HANG", "1") // a refusal ends the message: the CLI must be stopped
	msg := decodeMessage(t, f.post(`{"model":"claude-sonnet-5-5","max_tokens":100,"messages":[{"role":"user","content":"Hi"}]}`))
	if msg.StopReason != "refusal" {
		t.Fatalf("stop_reason = %q, want refusal", msg.StopReason)
	}
	if c := stopDetailsCategory(t, msg.StopDetails); c != "cyber" {
		t.Errorf("stop_details.category = %v, want cyber", c)
	}
	if len(msg.Content) != 1 || msg.Content[0].Text != "I can" {
		t.Errorf("content = %+v", msg.Content)
	}
}

func TestMessages_RefusalKeepsStopDetailsStreaming(t *testing.T) {
	f := newFakeCLI(t, "refusal.jsonl")
	t.Setenv("FAKE_CLI_HANG", "1")
	events := readSSE(t, f.post(`{"model":"claude-sonnet-5-5","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"Hi"}]}`))
	var delta map[string]interface{}
	for _, e := range events {
		if e.name == "message_delta" {
			delta = e.data["delta"].(map[string]interface{})
		}
	}
	if delta == nil || delta["stop_reason"] != "refusal" {
		t.Fatalf("message_delta = %v (events %v)", delta, eventNames(events))
	}
	if c := stopDetailsCategory(t, delta["stop_details"]); c != "cyber" {
		t.Errorf("stop_details.category = %v, want cyber", c)
	}
}

func TestMessages_RefusalKeepsStopDetailsWithEmulatedTools(t *testing.T) {
	f := newFakeCLI(t, "refusal.jsonl", emulateTools)
	t.Setenv("FAKE_CLI_HANG", "1")
	body := `{"model":"claude-sonnet-5-5","max_tokens":100,"messages":[{"role":"user","content":"Hi"}],
		"tools":[{"name":"get_weather","input_schema":{"type":"object"}}]}`
	msg := decodeMessage(t, f.post(body))
	if msg.StopReason != "refusal" {
		t.Fatalf("stop_reason = %q, want refusal", msg.StopReason)
	}
	if c := stopDetailsCategory(t, msg.StopDetails); c != "cyber" {
		t.Errorf("stop_details.category = %v, want cyber", c)
	}
}

func TestMessages_WebSearchRefusal(t *testing.T) {
	f := newFakeCLI(t, "refusal.jsonl")
	t.Setenv("FAKE_CLI_HANG", "1")
	msg := decodeMessage(t, f.post(`{"model":"claude-sonnet-5-5","max_tokens":100,
		"messages":[{"role":"user","content":"Search for it"}],
		"tools":[{"type":"web_search_20250305","name":"web_search"}]}`))
	if msg.StopReason != "refusal" {
		t.Fatalf("stop_reason = %q, want refusal", msg.StopReason)
	}
	if c := stopDetailsCategory(t, msg.StopDetails); c != "cyber" {
		t.Errorf("stop_details.category = %v, want cyber", c)
	}
}

// relayStop runs one upstream message ending with finalDelta through a relay
// into a collector, as the streaming and non-streaming paths both do.
func relayStop(t *testing.T, sink eventSink, opts relayOptions, text, finalDelta string) {
	t.Helper()
	r := newRelay(sink, opts)
	quoted, _ := json.Marshal(text)
	events := []string{
		`{"type":"message_start","message":{"id":"msg_t","model":"m","usage":{"input_tokens":3}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":` + string(quoted) + `}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":` + finalDelta + `,"usage":{"output_tokens":9}}`,
	}
	for _, e := range events {
		if _, err := r.handle(json.RawMessage(e)); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.finish(""); err != nil {
		t.Fatal(err)
	}
}

func TestRelay_UncategorizedRefusalStaysARefusal(t *testing.T) {
	col := newCollector()
	relayStop(t, col, relayOptions{}, "No", `{"stop_reason":"refusal","stop_details":{"type":"refusal","category":null}}`)
	resp := col.response()
	if resp.StopReason != "refusal" {
		t.Fatalf("stop_reason = %q", resp.StopReason)
	}
	if m, ok := resp.StopDetails.(map[string]interface{}); !ok || m["type"] != "refusal" || m["category"] != nil {
		t.Errorf("stop_details = %#v, want the upstream object with a null category", resp.StopDetails)
	}
	if got := refusalCategory(resp.StopDetails); got != "none" {
		t.Errorf("refusalCategory = %q, want none", got)
	}
}

func TestRelay_StopReasonChosenByTheBridgeHasNoStopDetails(t *testing.T) {
	// Without a stop reason from upstream the bridge reports end_turn; any
	// stop_details it saw do not belong to that.
	col := newCollector()
	relayStop(t, col, relayOptions{}, "Hi", `{"stop_details":{"type":"refusal","category":"cyber"}}`)
	if resp := col.response(); resp.StopReason != "end_turn" || resp.StopDetails != nil {
		t.Errorf("stop = %q details = %#v, want end_turn without details", resp.StopReason, resp.StopDetails)
	}
}

func TestToolStreamer_RefusalAfterAToolCallStaysARefusal(t *testing.T) {
	rec := &recordingSink{col: newCollector()}
	call := `{"type":"tool_use","name":"Bash","input":{"command":"ls"}}`
	relayStop(t, newToolStreamer(rec), relayOptions{clientTools: map[string]string{"Bash": "Bash"}},
		call, `{"stop_reason":"refusal","stop_details":{"type":"refusal","category":"cyber"}}`)
	resp := rec.col.response()
	if resp.StopReason != "refusal" || refusalCategory(resp.StopDetails) != "cyber" {
		t.Errorf("stop = %q details = %#v, want the refusal with its category", resp.StopReason, resp.StopDetails)
	}

	rec = &recordingSink{col: newCollector()}
	relayStop(t, newToolStreamer(rec), relayOptions{clientTools: map[string]string{"Bash": "Bash"}},
		call, `{"stop_reason":"end_turn","stop_details":null}`)
	if resp := rec.col.response(); resp.StopReason != "tool_use" || resp.StopDetails != nil {
		t.Errorf("stop = %q details = %#v, want tool_use", resp.StopReason, resp.StopDetails)
	}
}

func TestApplyToolEmulation_RefusalStaysARefusal(t *testing.T) {
	details := map[string]interface{}{"type": "refusal", "category": "cyber"}
	resp := &AnthropicResponse{StopReason: "refusal", StopDetails: details,
		Content: []ContentBlock{{Type: "text", Text: `{"type":"tool_use","name":"get_weather","input":{}}`}}}
	out := applyToolEmulation(resp)
	if out.StopReason != "refusal" || refusalCategory(out.StopDetails) != "cyber" {
		t.Errorf("stop = %q details = %#v, want the refusal with its category", out.StopReason, out.StopDetails)
	}
	if !strings.Contains(string(mustJSON(t, out.Content)), `"tool_use"`) {
		t.Errorf("content = %+v", out.Content)
	}
}

func mustJSON(t *testing.T, v interface{}) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
