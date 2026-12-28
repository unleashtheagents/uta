// Package proto defines the pure JSON-RPC 2.0 wire types, constants, and
// lightweight message helpers for the Agent Client Protocol (ACP).
//
// This package is intentionally a dependency-free leaf (stdlib only) so both
// the ACP client (imported by providers) and the ACP server (wired to the
// orchestrator engine) can share identical wire definitions without creating
// layer inversions or import cycles.
package proto

import (
	"encoding/json"
	"strings"
)

// DefaultProtocolVersion is the ACP wire protocol version advertised by uta.
const DefaultProtocolVersion = 1

// ProtocolVersion aliases DefaultProtocolVersion for ACP wire callers.
const ProtocolVersion = DefaultProtocolVersion

// Standard JSON-RPC 2.0 error codes.
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
)

// Stop reasons returned by session/prompt.
const (
	StopReasonEndTurn   = "end_turn"
	StopReasonCancelled = "cancelled"
)

// Permission option identifiers used in session/request_permission.
const (
	OptionAllowOnce   = "allow_once"
	OptionAllowAlways = "allow_always"
	OptionRejectOnce  = "reject_once"
)

// SessionUpdate discriminators streamed via session/update notifications.
const (
	UpdateAgentMessageChunk = "agent_message_chunk"
	UpdateAgentThoughtChunk = "agent_thought_chunk"
	UpdatePlan              = "plan"
	UpdateToolCall          = "tool_call"
	UpdateToolCallUpdate    = "tool_call_update"
)

// Message is the JSON-RPC 2.0 message envelope.
type Message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError is the JSON-RPC 2.0 error payload.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// InitializeParams is sent by the IDE client on initialize.
type InitializeParams struct {
	ProtocolVersion    json.RawMessage     `json:"protocolVersion,omitempty"`
	ClientCapabilities map[string]any      `json:"clientCapabilities,omitempty"`
	ClientInfo         *ImplementationInfo `json:"clientInfo,omitempty"`
}

// ImplementationInfo identifies the client or agent implementation.
type ImplementationInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version,omitempty"`
}

// PromptCapabilities describes rich content blocks accepted in session/prompt.
type PromptCapabilities struct {
	Image           bool `json:"image"`
	EmbeddedContext bool `json:"embeddedContext"`
	Audio           bool `json:"audio"`
}

// MCPCapabilities describes MCP server passthrough transports accepted in
// session/new and session/load.
type MCPCapabilities struct {
	HTTP bool `json:"http"`
	SSE  bool `json:"sse"`
}

// AgentCapabilities is advertised by uta in InitializeResult.
type AgentCapabilities struct {
	LoadSession        bool               `json:"loadSession"`
	PromptCapabilities PromptCapabilities `json:"promptCapabilities"`
	MCPCapabilities    MCPCapabilities    `json:"mcpCapabilities"`
}

// InitializeResult is returned from initialize.
type InitializeResult struct {
	ProtocolVersion   int                `json:"protocolVersion"`
	AgentCapabilities AgentCapabilities  `json:"agentCapabilities"`
	AgentInfo         ImplementationInfo `json:"agentInfo"`
}

// NewSessionParams is sent by the client on session/new.
type NewSessionParams struct {
	Cwd        string          `json:"cwd,omitempty"`
	Mode       string          `json:"mode,omitempty"`
	MCPServers json.RawMessage `json:"mcpServers,omitempty"`
}

// NewSessionResult is returned from session/new.
type NewSessionResult struct {
	SessionID string `json:"sessionId"`
}

// LoadSessionParams is sent by the client on session/load.
type LoadSessionParams struct {
	SessionID  string          `json:"sessionId"`
	Cwd        string          `json:"cwd,omitempty"`
	MCPServers json.RawMessage `json:"mcpServers,omitempty"`
}

// LoadSessionResult is returned from session/load.
type LoadSessionResult struct {
	SessionID string `json:"sessionId"`
}

// EmbeddedResource represents an inline file/context attachment in ACP prompts.
type EmbeddedResource struct {
	URI      string `json:"uri,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
}

// ContentBlock is one item in a prompt or session/update payload.
type ContentBlock struct {
	Type     string            `json:"type"`
	Text     string            `json:"text,omitempty"`
	MIMEType string            `json:"mimeType,omitempty"`
	Data     string            `json:"data,omitempty"`
	URI      string            `json:"uri,omitempty"`
	Name     string            `json:"name,omitempty"`
	Resource *EmbeddedResource `json:"resource,omitempty"`
}

// PromptParams is sent by the client on session/prompt.
type PromptParams struct {
	SessionID string          `json:"sessionId"`
	Prompt    json.RawMessage `json:"prompt"`
}

// PromptResult is returned from session/prompt when the turn finishes.
type PromptResult struct {
	StopReason string `json:"stopReason"`
}

// CancelParams is sent by the client on session/cancel.
type CancelParams struct {
	SessionID string `json:"sessionId"`
}

// PlanEntry is one item inside a plan session/update notification.
type PlanEntry struct {
	ID       string `json:"id,omitempty"`
	Content  string `json:"content"`
	Priority string `json:"priority"`
	Status   string `json:"status"`
}

// ToolCallContent is an output or diff block attached to a tool_call_update.
type ToolCallContent struct {
	Type        string        `json:"type"`
	Content     *ContentBlock `json:"content,omitempty"`
	Path        string        `json:"path,omitempty"`
	OldText     string        `json:"oldText,omitempty"`
	NewText     string        `json:"newText,omitempty"`
	UnifiedDiff string        `json:"unifiedDiff,omitempty"`
}

// SessionUpdate is the discriminated union body inside session/update.
type SessionUpdate struct {
	SessionUpdate string      `json:"sessionUpdate"`
	Content       any         `json:"content,omitempty"`
	Entries       []PlanEntry `json:"entries,omitempty"`
	ToolCallID    string      `json:"toolCallId,omitempty"`
	Title         string      `json:"title,omitempty"`
	Kind          string      `json:"kind,omitempty"`
	Status        string      `json:"status,omitempty"`
	RawInput      any         `json:"rawInput,omitempty"`
}

// SessionUpdateParams is the params envelope of a session/update notification.
type SessionUpdateParams struct {
	SessionID string        `json:"sessionId"`
	Update    SessionUpdate `json:"update"`
}

// PermissionToolCall summarizes the pending action in session/request_permission.
type PermissionToolCall struct {
	ToolCallID string `json:"toolCallId"`
	Title      string `json:"title,omitempty"`
	Kind       string `json:"kind,omitempty"`
	Status     string `json:"status,omitempty"`
	RawInput   any    `json:"rawInput,omitempty"`
}

// PermissionOption is one button presented to the user in the IDE.
type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

// PermissionParams is sent from the server to the IDE client via
// session/request_permission.
type PermissionParams struct {
	SessionID string             `json:"sessionId"`
	ToolCall  PermissionToolCall `json:"toolCall"`
	Options   []PermissionOption `json:"options"`
}

// PermissionOutcome carries the user's choice ("selected" or "cancelled").
type PermissionOutcome struct {
	Outcome  string `json:"outcome"`
	OptionID string `json:"optionId,omitempty"`
}

// PermissionResult is returned by the IDE client for session/request_permission.
type PermissionResult struct {
	Outcome  PermissionOutcome `json:"outcome"`
	OptionID string            `json:"optionId,omitempty"`
}

// OKResponse builds a JSON-RPC 2.0 success response for id with marshaled result.
func OKResponse(id json.RawMessage, result any) *Message {
	b, err := json.Marshal(result)
	if err != nil {
		return ErrorResponse(id, CodeInternalError, err.Error())
	}
	return &Message{JSONRPC: "2.0", ID: id, Result: b}
}

// ErrorResponse builds a JSON-RPC 2.0 error response for id.
func ErrorResponse(id json.RawMessage, code int, message string) *Message {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return &Message{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &RPCError{Code: code, Message: message},
	}
}

// IDKey normalizes a JSON-RPC 2.0 request/response id into a comparable map key,
// unquoting string ids and returning "" for absent or null ids.
func IDKey(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var unq string
		if json.Unmarshal(raw, &unq) == nil {
			return unq
		}
		return s[1 : len(s)-1]
	}
	return s
}
