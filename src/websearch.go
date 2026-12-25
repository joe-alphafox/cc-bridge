package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
)

// The web search server tool (web_search_*) runs on Anthropic's side, so a
// client such as Claude Code's WebSearch tool only gets results if the API
// performs the search. The bridge lets the CLI do it with its own WebSearch
// tool, which only talks to the API (nothing runs on the bridge machine), and
// returns the searches as server_tool_use + web_search_tool_result blocks
// followed by the model's answer, like the API does.

// webSearchTool returns the request's web search server tool, if it is the
// only kind of tool in the request.
func webSearchTool(tools []Tool) *Tool {
	var found *Tool
	for i, t := range tools {
		if strings.HasPrefix(t.Type, "web_search_") {
			found = &tools[i]
		}
	}
	if found == nil || clientMCPTools(tools) != nil {
		return nil
	}
	return found
}

// webSearchInstructions passes the tool's domain filters on to the model.
func webSearchInstructions(t Tool) string {
	var parts []string
	if len(t.AllowedDomains) > 0 {
		parts = append(parts, "Only search these domains (pass them as allowed_domains): "+strings.Join(t.AllowedDomains, ", ")+".")
	}
	if len(t.BlockedDomains) > 0 {
		parts = append(parts, "Never search these domains (pass them as blocked_domains): "+strings.Join(t.BlockedDomains, ", ")+".")
	}
	return strings.Join(parts, " ")
}

// handleWebSearch answers a request whose only tool is the web search server tool.
func (s *server) handleWebSearch(w http.ResponseWriter, r *http.Request, req AnthropicRequest, messages []Message, system string, spec runSpec, fallback string) {
	if !canUseSession(messages) {
		writeErrorResponse(w, http.StatusBadRequest, "invalid_request_error", "web search requests must end with a user message")
		return
	}
	msgs, err := sessionMessages(messages, false)
	if err != nil {
		writeErrorResponse(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	// No cache marker: the search is a second API call in the same CLI.
	path, _, err := prepareSession(&spec, s.cfg.SessionDir, s.cfg.cliWorkDir(), msgs, nil)
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, "api_error", "writing session file: "+err.Error())
		return
	}
	if path != "" {
		defer os.Remove(path)
	}

	if extra := webSearchInstructions(*webSearchTool(req.Tools)); extra != "" {
		system = strings.TrimSpace(system + "\n\n" + extra)
	}
	spec.System = withRelayNotice(system)
	spec.BuiltinTools = []string{"WebSearch"}

	ctx := r.Context()
	rec := newRequestRecord(r, req)
	rec.mode = "websearch"
	defer func() { s.finishRequest(ctx, rec, err) }()

	if err = s.acquire(ctx); err != nil {
		s.writeAcquireError(w, ctx, err)
		return
	}
	defer s.release()

	var resp *AnthropicResponse
	resp, err = runWebSearch(ctx, s.cfg, s.usage, spec)
	if err != nil && fallback != "" && fallback != spec.Model && isModelNotFound(err) {
		log.Printf("Model %q not available, retrying with %q", spec.Model, fallback)
		spec.Model = fallback
		resp, err = runWebSearch(ctx, s.cfg, s.usage, spec)
	}
	if err != nil {
		s.logRunError(ctx, err)
		if ctx.Err() == nil {
			writeAPIError(w, asAPIError(err))
		}
		return
	}
	rec.observeResponse(resp)
	if req.Stream {
		if err = emitFullMessage(newSSESink(w), resp); err != nil {
			s.logRunError(ctx, err)
		}
		return
	}
	writeJSON(w, resp)
}

// webSearchToolResult is the CLI's structured WebSearch result.
type webSearchToolResult struct {
	Query   string            `json:"query"`
	Results []json.RawMessage `json:"results"` // result groups or commentary strings
}

// runWebSearch lets the CLI run its whole search loop and collects the result.
func runWebSearch(ctx context.Context, cfg Config, u *usageTracker, spec runSpec) (*AnthropicResponse, error) {
	p, err := startCLI(cfg, spec)
	if err != nil {
		return nil, err
	}
	defer p.stop()
	defer context.AfterFunc(ctx, p.cancel)()

	resp := &AnthropicResponse{ID: generateMessageID(), Type: "message", Role: "assistant", Content: []ContentBlock{}}
	var searches []ContentBlock
	var lastText []ContentBlock
	var cur, total Usage
	// The stop reason and stop_details of the model's last API call: the run
	// is reported as refused when that call was.
	var lastStop string
	var lastDetails interface{}
	done := func() *AnthropicResponse {
		resp.Content = append(append(resp.Content, searches...), lastText...)
		resp.StopReason = "end_turn"
		if lastStop == "refusal" {
			resp.StopReason, resp.StopDetails = lastStop, lastDetails
		}
		resp.Usage = total
		if resp.Model == "" {
			resp.Model = spec.Model
		}
		return resp
	}
	watch := p.watchSilence(cfg.SilenceTimeout)
	defer watch.stop()
	defer p.limitTurn(cfg.CLITimeout)()
	errKind := "" // error kind of the last assistant line
	for {
		line, err := p.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, newAPIError(500, "api_error", "reading Claude CLI output: "+err.Error())
		}
		watch.observe(line)
		u.observe(line, &errKind)
		switch line.Type {
		case "stream_event":
			// Usage is summed over the model's API calls. The run ends at the
			// final message_delta: after message_stop the CLI would start
			// background requests (a post-turn summary).
			var ev upstreamEvent
			if json.Unmarshal(line.Event, &ev) != nil {
				continue
			}
			switch ev.Type {
			case "message_start":
				cur = Usage{}
				if ev.Message != nil {
					cur = ev.Message.Usage
				}
			case "message_delta":
				if ev.Usage != nil {
					mergeUsage(&cur, *ev.Usage)
				}
				if stop, _ := ev.Delta["stop_reason"].(string); finalStop[stop] {
					lastStop, lastDetails = stop, ev.Delta["stop_details"]
					total.add(cur)
					if len(lastText) > 0 {
						return done(), nil
					}
					cur = Usage{}
				}
			case "message_stop":
				total.add(cur)
				cur = Usage{}
			}
		case "assistant":
			var msg struct {
				Model   string `json:"model"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			}
			if json.Unmarshal(line.Message, &msg) != nil {
				continue
			}
			if msg.Model != "" {
				resp.Model = msg.Model
			}
			for _, c := range msg.Content {
				if c.Type == "text" && c.Text != "" {
					lastText = append(lastText, ContentBlock{Type: "text", Text: c.Text})
				}
				if c.Type == "tool_use" {
					lastText = nil // only the text after the last search is the answer
				}
			}
		case "user":
			var res webSearchToolResult
			if len(line.ToolUseResult) == 0 || json.Unmarshal(line.ToolUseResult, &res) != nil {
				continue
			}
			searches = append(searches, webSearchBlocks(res)...)
		case "result":
			if line.IsError {
				return nil, u.resultError(line, errKind)
			}
			if line.Usage != nil {
				total = *line.Usage
			}
			if len(lastText) == 0 && line.Result != "" {
				lastText = []ContentBlock{{Type: "text", Text: line.Result}}
			}
			return done(), nil
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, p.exitError()
}

// webSearchBlocks converts one CLI WebSearch result into API blocks.
func webSearchBlocks(res webSearchToolResult) []ContentBlock {
	var out []ContentBlock
	for _, raw := range res.Results {
		var group struct {
			ToolUseID string `json:"tool_use_id"`
			Content   []struct {
				Title string `json:"title"`
				URL   string `json:"url"`
			} `json:"content"`
		}
		if json.Unmarshal(raw, &group) != nil || group.ToolUseID == "" {
			continue // commentary text
		}
		results := []interface{}{}
		for _, c := range group.Content {
			results = append(results, map[string]interface{}{
				"type": "web_search_result", "title": c.Title, "url": c.URL,
				"encrypted_content": "", "page_age": nil,
			})
		}
		out = append(out,
			ContentBlock{Type: "server_tool_use", ID: group.ToolUseID, Name: "web_search", Input: map[string]interface{}{"query": res.Query}},
			ContentBlock{Type: "web_search_tool_result", ToolUseID: group.ToolUseID, Content: results},
		)
	}
	return out
}
