package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
)

// isDuplicateToolNames reports whether err is the API refusing a request
// whose tool names repeat ("tools: Tool names must be unique."). The client
// tools are unique by then (clientMCPTools), so one of the CLI's own tools
// took a client tool's name.
func isDuplicateToolNames(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Status == 400 && strings.Contains(ae.Message, "Tool names must be unique")
}

// toolNamesForLog lists the request's tools for the log: name, type when
// set, and whether loading was deferred. No descriptions or schemas.
func toolNamesForLog(tools []Tool) string {
	parts := make([]string, len(tools))
	for i, t := range tools {
		parts[i] = t.Name
		if t.Type != "" {
			parts[i] += "[" + t.Type + "]"
		}
		if t.DeferLoading {
			parts[i] += "(deferred)"
		}
	}
	return strings.Join(parts, ",")
}

// repeatedNames returns the names that occur more than once, in order.
func repeatedNames(names []string) []string {
	count := map[string]int{}
	var out []string
	for _, n := range names {
		count[n]++
		if count[n] == 2 {
			out = append(out, n)
		}
	}
	return out
}

// logDuplicateToolNames records what the CLI was given and what it reported
// in its init line when the API refused repeated tool names: the init line
// shows the CLI's own names for some tools (Agent as Task), so a repeat
// there is a lead, not proof.
func logDuplicateToolNames(client []mcpTool, cliTools []string) {
	names := make([]string, len(client))
	for i, t := range client {
		names[i] = t.Name
	}
	log.Printf("Tool names must be unique: %d client tools served to the CLI: %s", len(names), strings.Join(names, ","))
	log.Printf("Tool names must be unique: %d tools in the CLI's init line: %s; repeated there: %s",
		len(cliTools), strings.Join(cliTools, ","), fmt.Sprint(repeatedNames(cliTools)))
}

// Client tools are offered to the model natively: the CLI is started with an
// SDK MCP server ({"type":"sdk"}), whose JSON-RPC messages arrive as
// control_request lines on the CLI's stdout and are answered on its stdin.
// With CLAUDE_AGENT_SDK_MCP_NO_PREFIX the tools keep their own names, so the
// model sees exactly the client's tool list.
//
// Nothing is ever executed on the bridge machine: when the model's message
// ends, the tool_use blocks are returned to the client. The CLI's permission
// request for a call is held; the CLI is either stopped, or parked (park.go)
// until the client sends the results, which are then the tools' output.

// mcpTool is an MCP tool definition.
type mcpTool struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description,omitempty"`
	InputSchema map[string]interface{} `json:"inputSchema"`
	Meta        map[string]interface{} `json:"_meta,omitempty"`
}

// clientToolMeta lifts the CLI's size limit for a tool's results: above it
// the CLI saves a result to a file and shows the model a 2 KB preview, while
// the client's tool output must reach the model as it is.
var clientToolMeta = map[string]interface{}{"anthropic/maxResultSizeChars": 100000000}

// toolUseIDMetaKey carries the tool_use ID in the CLI's tools/call requests.
const toolUseIDMetaKey = "claudecode/toolUseId"

// renamedTools are client tool names the CLI handles itself. A client tool
// called ToolSearch (Claude Code's deferred-tool loader) would be dropped
// from the API request. SendUserFile, SendUserMessage and Brief end the turn
// in the CLI: resuming a conversation whose last message starts with the
// result of one of them, it finds nothing left to answer, sends no request
// and waits forever. Such tools are offered under another name, which is
// mapped back in history and responses.
var renamedTools = map[string]string{
	"ToolSearch":      "ToolSearch_",
	"SendUserFile":    "SendUserFile_",
	"SendUserMessage": "SendUserMessage_",
	"Brief":           "Brief_",
}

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
// returns nil when there are none. A name offered twice keeps its first
// definition: the API refuses a request whose tool names repeat.
func clientMCPTools(tools []Tool) []mcpTool {
	var out []mcpTool
	seen := map[string]bool{}
	for _, t := range describeTools(tools) {
		if t.Name == "" || t.Name == deferredPlaceholder || isServerTool(t) {
			continue
		}
		if seen[cliToolName(t.Name)] {
			log.Printf("Client tool %q is defined twice; keeping the first definition", t.Name)
			continue
		}
		seen[cliToolName(t.Name)] = true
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
		out = append(out, mcpTool{Name: name, Description: desc, InputSchema: schema, Meta: clientToolMeta})
	}
	return out
}

type mcpRequest struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method"`
	Params struct {
		ProtocolVersion string                 `json:"protocolVersion"`
		Meta            map[string]interface{} `json:"_meta"`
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
		Subtype    string                 `json:"subtype"`
		ServerName string                 `json:"server_name"`
		Message    json.RawMessage        `json:"message"`
		ToolUseID  string                 `json:"tool_use_id"`
		Input      map[string]interface{} `json:"input"`
	}
	json.Unmarshal(line.Request, &req)

	var response map[string]interface{}
	switch {
	case req.Subtype == "can_use_tool":
		if _, ok := p.results[req.ToolUseID]; !ok {
			// Held: the call goes back to the client, and the CLI is
			// stopped or parked until the client sends the result.
			debugLog("Holding CLI permission request for %s", req.ToolUseID)
			p.held = append(p.held, heldPermission{requestID: line.RequestID, toolUseID: req.ToolUseID, input: req.Input})
			return
		}
		response = allowResponse(line.RequestID, req.Input)
	case req.Subtype == "mcp_message" && p.tools != nil:
		response = map[string]interface{}{
			"subtype": "success", "request_id": line.RequestID,
			"response": map[string]interface{}{"mcp_response": p.mcpReply(req.Message)},
		}
	default:
		debugLog("Rejecting CLI control request %q", req.Subtype)
		response = map[string]interface{}{
			"subtype": "error", "request_id": line.RequestID,
			"error": "not supported by the bridge: " + req.Subtype,
		}
	}
	p.writeControl(response)
}

// heldPermission is a CLI permission request for a client tool call that
// waits for the call's result.
type heldPermission struct {
	requestID string
	toolUseID string
	input     map[string]interface{}
}

func allowResponse(requestID string, input map[string]interface{}) map[string]interface{} {
	if input == nil {
		input = map[string]interface{}{}
	}
	return map[string]interface{}{
		"subtype": "success", "request_id": requestID,
		"response": map[string]interface{}{"behavior": "allow", "updatedInput": input},
	}
}

// mcpReply answers an MCP message, with the client's result for a tools/call
// whose result has been delivered.
func (p *cliProcess) mcpReply(raw json.RawMessage) map[string]interface{} {
	var req mcpRequest
	if json.Unmarshal(raw, &req) == nil && req.Method == "tools/call" {
		id, _ := req.Params.Meta[toolUseIDMetaKey].(string)
		if res, ok := p.results[id]; ok && res != nil {
			delete(p.results, id)
			reply := map[string]interface{}{"jsonrpc": "2.0", "result": res}
			if len(req.ID) > 0 {
				reply["id"] = req.ID
			}
			return reply
		}
	}
	return mcpReply(p.tools, raw)
}

// deliver hands the client's tool results to a parked CLI: held permission
// requests for them are granted, and the following tools/call requests are
// answered with them.
func (p *cliProcess) deliver(results map[string]map[string]interface{}) error {
	if p.sdk != nil {
		return p.sdk.deliver(results) // the SDK host holds the requests
	}
	p.results = results
	held := p.held[:0]
	for _, h := range p.held {
		if _, ok := results[h.toolUseID]; !ok {
			held = append(held, h)
			continue
		}
		if err := p.writeControl(allowResponse(h.requestID, h.input)); err != nil {
			return err
		}
	}
	p.held = held
	return nil
}

// writeControl sends a control_response to the CLI.
func (p *cliProcess) writeControl(response map[string]interface{}) error {
	if p.stdin == nil {
		return io.ErrClosedPipe
	}
	msg, _ := json.Marshal(map[string]interface{}{"type": "control_response", "response": response})
	if _, err := p.stdin.Write(append(msg, '\n')); err != nil {
		debugLog("Writing control response failed: %v", err)
		return err
	}
	return nil
}
