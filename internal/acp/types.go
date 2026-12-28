// Package acp implements an Agent Client Protocol (ACP) server and client over
// newline-delimited JSON-RPC 2.0 stdio, exposing uta's supervisor, workers,
// trajectories, file checkpoints, and permission gates to ACP-compatible IDEs
// (Zed, JetBrains, Neovim, VS Code) and enabling uta to drive external ACP agents.
package acp

import (
	"context"
	"encoding/json"

	"github.com/unleashtheagents/uta/internal/trajectory"
)

// DefaultProtocolVersion is the ACP wire protocol version advertised by uta.
const DefaultProtocolVersion = 1

// ProtocolVersion is an alias for DefaultProtocolVersion kept for compatibility
// with ACP client and runner-mode callers.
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

// PromptRunRequest describes one IDE turn delegated via a RunnerFunc callback.
type PromptRunRequest struct {
	ACPSessionID   string
	PriorSessionID string
	Cwd            string
	Goal           string
	Mode           string
}

// PromptRunResult is returned by RunnerFunc when a turn finishes.
type PromptRunResult struct {
	EngineSessionID string
	FinalAnswer     string
	StreamedText    bool
}

// RunnerFunc executes a goal and publishes trajectory events onto bus while running.
type RunnerFunc func(ctx context.Context, req PromptRunRequest, bus *trajectory.Bus) (PromptRunResult, error)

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

// contentBlock aliases ContentBlock for internal ACP client compatibility.
type contentBlock = ContentBlock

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
