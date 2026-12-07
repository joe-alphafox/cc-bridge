package main

import (
	"encoding/json"
	"strings"
)

// Client tools are offered to the model natively: the CLI is started with an
// SDK MCP server ({"type":"sdk"}), whose JSON-RPC messages arrive as
// control_request lines on the CLI's stdout and are answered on its stdin.
// With CLAUDE_AGENT_SDK_MCP_NO_PREFIX the tools keep their own names, so the
// model sees exactly the client's tool list.
//
// Nothing is ever executed on the bridge machine: the bridge stops the CLI as
// soon as the model's message ends and returns the tool_use blocks to the
// client. The CLI's permission request for the call is never answered, and
// tools/call would only return an error.

// mcpTool is an MCP tool definition.
type mcpTool struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description,omitempty"`
	InputSchema map[string]interface{} `json:"inputSchema"`
}

// renamedTools are client tool names the CLI handles itself: a client tool
// called ToolSearch (Claude Code's deferred-tool loader) would be dropped
// from the API request. Such tools are offered under another name, which is
// mapped back in history and responses.
var renamedTools = map[string]string{"ToolSearch": "ToolSearch_"}

// cliToolName is the name the model sees for a client tool.
func cliToolName(name string) string {
	if n, ok := renamedTools[name]; ok {
		return n
	}
	return name
}

// clientToolName maps a name the model used back to the client's name.
func clientToolName(name string) string {
	for client, cli := range renamedTools {
		if cli == name {
			return client
		}
	}
	return name
}

// deferredPlaceholder is a client-side marker tool (Claude Code) that must
// never be called.
const deferredPlaceholder = "DeferredToolPlaceholder"

// isServerTool reports whether t is an Anthropic server tool (run by the API,
// not by the client), e.g. web_search_20250305.
func isServerTool(t Tool) bool {
	for _, prefix := range []string{"web_search_", "web_fetch_", "code_execution_", "tool_search_tool_", "mcp_toolset"} {
		if strings.HasPrefix(t.Type, prefix) {
			return true
		}
	}
	return false
}

// clientMCPTools converts the request's client tools into MCP tools. It
// returns nil when there are none.
func clientMCPTools(tools []Tool) []mcpTool {
	var out []mcpTool
	for _, t := range describeTools(tools) {
		if t.Name == "" || t.Name == deferredPlaceholder || isServerTool(t) {
			continue
		}
		schema := t.InputSchema
		if schema == nil {
			if t.Type != "" && t.Type != "custom" {
				continue // an Anthropic-defined tool we cannot describe
			}
			schema = map[string]interface{}{"type": "object", "properties": map[string]interface{}{}}
		}
		name, desc := t.Name, t.Description
		if renamed := cliToolName(name); renamed != name {
			desc = "This is the " + name + " tool; instructions that mention " + name + " refer to it.\n\n" + desc
			name = renamed
		}
		out = append(out, mcpTool{Name: name, Description: desc, InputSchema: schema})
	}
	return out
}

type mcpRequest struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method"`
	Params struct {
		ProtocolVersion string `json:"protocolVersion"`
	} `json:"params"`
}

// mcpReply answers one JSON-RPC message for the client tool server.
func mcpReply(tools []mcpTool, raw json.RawMessage) map[string]interface{} {
	var req mcpRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return map[string]interface{}{"jsonrpc": "2.0", "id": nil, "error": map[string]interface{}{"code": -32700, "message": "parse error"}}
	}
	reply := map[string]interface{}{"jsonrpc": "2.0"}
	if len(req.ID) > 0 {
		reply["id"] = req.ID
	}
	switch req.Method {
	case "initialize":
		version := req.Params.ProtocolVersion
		if version == "" {
			version = "2025-06-18"
		}
		reply["result"] = map[string]interface{}{
			"protocolVersion": version,
			"capabilities":    map[string]interface{}{"tools": map[string]interface{}{}},
			"serverInfo":      map[string]interface{}{"name": "client", "version": Version},
		}
	case "tools/list":
		list := tools
		if list == nil {
			list = []mcpTool{}
		}
		reply["result"] = map[string]interface{}{"tools": list}
	case "tools/call":
		reply["result"] = map[string]interface{}{
			"isError": true,
			"content": []interface{}{map[string]interface{}{"type": "text", "text": "Client tools run on the API client, not on the bridge."}},
		}
	default:
		if len(req.ID) == 0 {
			reply["result"] = map[string]interface{}{} // notification
		} else if req.Method == "ping" {
			reply["result"] = map[string]interface{}{}
		} else {
			reply["error"] = map[string]interface{}{"code": -32601, "message": "method not found: " + req.Method}
		}
	}
	return reply
}

// answerControl replies to a control_request from the CLI.
func (p *cliProcess) answerControl(line cliLine) {
	var req struct {
		Subtype    string          `json:"subtype"`
		ServerName string          `json:"server_name"`
		Message    json.RawMessage `json:"message"`
	}
	json.Unmarshal(line.Request, &req)

	var response map[string]interface{}
	if req.Subtype == "can_use_tool" {
		// Never answered: the call goes back to the client and the CLI is
		// stopped when the model's message ends.
		debugLog("Holding CLI permission request for a client tool")
		return
	}
	if req.Subtype == "mcp_message" && p.tools != nil {
		response = map[string]interface{}{
			"subtype": "success", "request_id": line.RequestID,
			"response": map[string]interface{}{"mcp_response": mcpReply(p.tools, req.Message)},
		}
	} else {
		debugLog("Rejecting CLI control request %q", req.Subtype)
		response = map[string]interface{}{
			"subtype": "error", "request_id": line.RequestID,
			"error": "not supported by the bridge: " + req.Subtype,
		}
	}
	if p.stdin == nil {
		return
	}
	msg, _ := json.Marshal(map[string]interface{}{"type": "control_response", "response": response})
	if _, err := p.stdin.Write(append(msg, '\n')); err != nil {
		debugLog("Writing control response failed: %v", err)
	}
}
