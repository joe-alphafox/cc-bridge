//go:build integration

package main

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Integration tests run against the real, authenticated Claude CLI and use a
// small amount of quota. Run with: make test-integration
// Override the model with CC_BRIDGE_TEST_MODEL (default: haiku).

func newRealServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(newServer(Config{
		CLIPath:        getEnvOrDefault("CLAUDE_CLI_PATH", "claude"),
		CLITimeout:     3 * time.Minute,
		WorkDir:        t.TempDir(),
		MaxConcurrency: 4,
		ModelMode:      "passthrough",
	}).routes())
	t.Cleanup(srv.Close)
	return srv
}

func testModel() string { return getEnvOrDefault("CC_BRIDGE_TEST_MODEL", "haiku") }

func postJSON(t *testing.T, srv *httptest.Server, body map[string]interface{}) *http.Response {
	t.Helper()
	data, _ := json.Marshal(body)
	resp, err := http.Post(srv.URL+"/v1/messages", "application/json", bytes.NewReader(data))
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func userMsg(content interface{}) []interface{} {
	return []interface{}{map[string]interface{}{"role": "user", "content": content}}
}

func TestIntegration_Text(t *testing.T) {
	srv := newRealServer(t)
	msg := decodeMessage(t, postJSON(t, srv, map[string]interface{}{
		"model": testModel(), "max_tokens": 200,
		"system":   "Reply with exactly the requested text and nothing else.",
		"messages": userMsg("Say exactly: 你好，世界"),
	}))
	if len(msg.Content) == 0 || !strings.Contains(msg.Content[len(msg.Content)-1].Text, "你好") {
		t.Errorf("content = %+v", msg.Content)
	}
	if msg.StopReason != "end_turn" || msg.Usage.OutputTokens == 0 {
		t.Errorf("stop/usage = %q %+v", msg.StopReason, msg.Usage)
	}
}

func TestIntegration_Streaming(t *testing.T) {
	srv := newRealServer(t)
	events := readSSE(t, postJSON(t, srv, map[string]interface{}{
		"model": testModel(), "max_tokens": 300, "stream": true,
		"messages": userMsg("用中文从一数到十，用逗号分隔。"),
	}))
	var text strings.Builder
	deltas := 0
	for _, e := range events {
		if e.name == "content_block_delta" {
			if d := e.data["delta"].(map[string]interface{}); d["type"] == "text_delta" {
				text.WriteString(d["text"].(string))
				deltas++
			}
		}
	}
	if strings.Contains(text.String(), "�") || !strings.Contains(text.String(), "十") {
		t.Errorf("streamed text = %q", text.String())
	}
	names := eventNames(events)
	if names[0] != "message_start" || names[len(names)-1] != "message_stop" {
		t.Errorf("events = %v", names)
	}
	t.Logf("%d text deltas: %q", deltas, text.String())
}

func TestIntegration_MultiTurn(t *testing.T) {
	srv := newRealServer(t)
	msg := decodeMessage(t, postJSON(t, srv, map[string]interface{}{
		"model": testModel(), "max_tokens": 100,
		"messages": []interface{}{
			map[string]interface{}{"role": "user", "content": "My secret number is 4817. Just say OK."},
			map[string]interface{}{"role": "assistant", "content": "OK."},
			map[string]interface{}{"role": "user", "content": "What is my secret number? Reply with digits only."},
		},
	}))
	if !strings.Contains(msg.Content[len(msg.Content)-1].Text, "4817") {
		t.Errorf("content = %+v", msg.Content)
	}
}

func TestIntegration_ImageAndPDF(t *testing.T) {
	srv := newRealServer(t)
	msg := decodeMessage(t, postJSON(t, srv, map[string]interface{}{
		"model": testModel(), "max_tokens": 200,
		"messages": userMsg([]interface{}{
			map[string]interface{}{"type": "image", "source": map[string]interface{}{
				"type": "base64", "media_type": "image/png", "data": base64.StdEncoding.EncodeToString(solidPNG(64, 64, 255, 0, 0))}},
			map[string]interface{}{"type": "document", "source": map[string]interface{}{
				"type": "base64", "media_type": "application/pdf", "data": base64.StdEncoding.EncodeToString(tinyPDF("Secret word BANANA42"))}},
			map[string]interface{}{"type": "text", "text": "What colour is the image and what is the secret word in the PDF? One line."},
		}),
	}))
	out := strings.ToLower(msg.Content[len(msg.Content)-1].Text)
	if !strings.Contains(out, "red") || !strings.Contains(out, "banana42") {
		t.Errorf("content = %q", out)
	}
}

func TestIntegration_StructuredOutput(t *testing.T) {
	srv := newRealServer(t)
	msg := decodeMessage(t, postJSON(t, srv, map[string]interface{}{
		"model": testModel(), "max_tokens": 300,
		"messages": userMsg("Name the capital of France."),
		"output_config": map[string]interface{}{"format": map[string]interface{}{
			"type": "json_schema",
			"schema": map[string]interface{}{
				"type": "object", "properties": map[string]interface{}{"city": map[string]interface{}{"type": "string"}},
				"required": []string{"city"}, "additionalProperties": false,
			},
		}},
	}))
	var out struct{ City string }
	if err := json.Unmarshal([]byte(msg.Content[0].Text), &out); err != nil || out.City != "Paris" {
		t.Errorf("content = %+v (err %v)", msg.Content, err)
	}
}

var weatherTool = map[string]interface{}{
	"name": "get_weather", "description": "Get the current weather for a city",
	"input_schema": map[string]interface{}{
		"type": "object", "properties": map[string]interface{}{"location": map[string]interface{}{"type": "string"}},
		"required": []string{"location"},
	},
}

func TestIntegration_ToolUseForced(t *testing.T) {
	srv := newRealServer(t)
	msg := decodeMessage(t, postJSON(t, srv, map[string]interface{}{
		"model": testModel(), "max_tokens": 300,
		"messages":    userMsg("What's the weather in Tokyo?"),
		"tools":       []interface{}{weatherTool},
		"tool_choice": map[string]interface{}{"type": "any"},
	}))
	if msg.StopReason != "tool_use" || msg.Content[len(msg.Content)-1].Name != "get_weather" {
		t.Fatalf("response = %+v", msg)
	}
}

func TestIntegration_ToolUseStreamingRoundTrip(t *testing.T) {
	srv := newRealServer(t)
	events := readSSE(t, postJSON(t, srv, map[string]interface{}{
		"model": testModel(), "max_tokens": 300, "stream": true,
		"messages": userMsg("What's the weather in Tokyo? Use the tool."),
		"tools":    []interface{}{weatherTool},
	}))
	var id string
	for _, e := range events {
		if e.name == "content_block_start" {
			if cb := e.data["content_block"].(map[string]interface{}); cb["type"] == "tool_use" {
				id = cb["id"].(string)
			}
		}
	}
	if id == "" {
		t.Fatalf("no tool_use block: %v", eventNames(events))
	}

	msg := decodeMessage(t, postJSON(t, srv, map[string]interface{}{
		"model": testModel(), "max_tokens": 300,
		"tools": []interface{}{weatherTool},
		"messages": []interface{}{
			map[string]interface{}{"role": "user", "content": "What's the weather in Tokyo? Use the tool."},
			map[string]interface{}{"role": "assistant", "content": []interface{}{map[string]interface{}{
				"type": "tool_use", "id": id, "name": "get_weather", "input": map[string]interface{}{"location": "Tokyo"}}}},
			map[string]interface{}{"role": "user", "content": []interface{}{map[string]interface{}{
				"type": "tool_result", "tool_use_id": id, "content": "Heavy snow, -3°C"}}},
		},
	}))
	if msg.StopReason != "end_turn" || !strings.Contains(strings.ToLower(msg.Content[len(msg.Content)-1].Text), "snow") {
		t.Errorf("final answer = %+v", msg)
	}
}

func TestIntegration_MaxTokens(t *testing.T) {
	srv := newRealServer(t)
	start := time.Now()
	msg := decodeMessage(t, postJSON(t, srv, map[string]interface{}{
		"model": testModel(), "max_tokens": 30,
		"messages": userMsg("Count from 1 to 500, separated by spaces."),
	}))
	if msg.StopReason != "max_tokens" {
		t.Errorf("stop_reason = %q, content = %+v", msg.StopReason, msg.Content)
	}
	t.Logf("max_tokens reply in %v", time.Since(start))
}

func TestIntegration_RetiredModelFallsBack(t *testing.T) {
	srv := newRealServer(t)
	msg := decodeMessage(t, postJSON(t, srv, map[string]interface{}{
		"model": "claude-3-5-haiku-20241022", "max_tokens": 50,
		"messages": userMsg("Say OK."),
	}))
	if !strings.Contains(msg.Model, "haiku") {
		t.Errorf("model = %q", msg.Model)
	}
}

func TestIntegration_UnknownModel(t *testing.T) {
	srv := newRealServer(t)
	resp := postJSON(t, srv, map[string]interface{}{
		"model": "claude-nonexistent-9", "max_tokens": 50, "messages": userMsg("hi"),
	})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d", resp.StatusCode)
	}
}

func TestIntegration_Thinking(t *testing.T) {
	srv := newRealServer(t)
	msg := decodeMessage(t, postJSON(t, srv, map[string]interface{}{
		"model": getEnvOrDefault("CC_BRIDGE_TEST_THINKING_MODEL", "sonnet"), "max_tokens": 4000,
		"thinking": map[string]interface{}{"type": "enabled", "budget_tokens": 2000},
		"messages": userMsg("Is 391 prime? Answer briefly."),
	}))
	var types []string
	for _, b := range msg.Content {
		types = append(types, b.Type)
	}
	if !strings.Contains(strings.Join(types, ","), "text") {
		t.Errorf("content types = %v", types)
	}
	t.Logf("content types: %v", types)
}

// solidPNG returns a w×h PNG of a single colour.
func solidPNG(w, h int, r, g, b byte) []byte {
	var raw bytes.Buffer
	for y := 0; y < h; y++ {
		raw.WriteByte(0)
		for x := 0; x < w; x++ {
			raw.Write([]byte{r, g, b})
		}
	}
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	zw.Write(raw.Bytes())
	zw.Close()
	chunk := func(typ string, data []byte) []byte {
		var c bytes.Buffer
		binary.Write(&c, binary.BigEndian, uint32(len(data)))
		c.WriteString(typ)
		c.Write(data)
		binary.Write(&c, binary.BigEndian, crc32.ChecksumIEEE(append([]byte(typ), data...)))
		return c.Bytes()
	}
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], uint32(w))
	binary.BigEndian.PutUint32(ihdr[4:], uint32(h))
	ihdr[8], ihdr[9] = 8, 2
	var out bytes.Buffer
	out.WriteString("\x89PNG\r\n\x1a\n")
	out.Write(chunk("IHDR", ihdr))
	out.Write(chunk("IDAT", z.Bytes()))
	out.Write(chunk("IEND", nil))
	return out.Bytes()
}

// tinyPDF returns a one-page PDF showing text.
func tinyPDF(text string) []byte {
	stream := fmt.Sprintf("BT /F1 24 Tf 20 40 Td (%s) Tj ET", text)
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 400 100] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	}
	var out bytes.Buffer
	out.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs))
	for i, o := range objs {
		offsets[i] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, off := range offsets {
		fmt.Fprintf(&out, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return out.Bytes()
}

func TestIntegration_Models(t *testing.T) {
	srv := newRealServer(t)
	resp, err := http.Get(srv.URL + "/v1/models?limit=100")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var list struct {
		Data []ModelInfo `json:"data"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&list) != nil || len(list.Data) == 0 {
		t.Fatalf("status %d, models %v", resp.StatusCode, list.Data)
	}
	for _, m := range list.Data {
		t.Logf("%-28s %-12s aliases=%v", m.ID, m.DisplayName, m.Aliases)
	}
	if _, ok := findModel(list.Data, "haiku"); !ok {
		t.Error("haiku alias not listed")
	}
}

func TestIntegration_WebSearch(t *testing.T) {
	srv := newRealServer(t)
	msg := decodeMessage(t, postJSON(t, srv, map[string]interface{}{
		"model": testModel(), "max_tokens": 2000,
		"messages": userMsg("Perform a web search for the query: Go 1.25 release notes"),
		"tools":    []interface{}{map[string]interface{}{"type": "web_search_20250305", "name": "web_search", "max_uses": 3}},
	}))
	var sawResult bool
	for _, b := range msg.Content {
		if b.Type == "web_search_tool_result" {
			sawResult = true
		}
	}
	if !sawResult || msg.Content[len(msg.Content)-1].Type != "text" || msg.StopReason != "end_turn" {
		t.Errorf("response = %+v", msg)
	}
}

func TestIntegration_ParallelNativeTools(t *testing.T) {
	srv := newRealServer(t)
	msg := decodeMessage(t, postJSON(t, srv, map[string]interface{}{
		"model": testModel(), "max_tokens": 1000,
		"messages": userMsg("Get the weather in Tokyo and in Paris. Call the tool for both cities at once."),
		"tools":    []interface{}{weatherTool},
	}))
	calls := 0
	for _, b := range msg.Content {
		if b.Type == "tool_use" && b.Name == "get_weather" {
			calls++
		}
	}
	if msg.StopReason != "tool_use" || calls < 2 {
		t.Errorf("want two parallel calls, got %+v", msg)
	}
}
