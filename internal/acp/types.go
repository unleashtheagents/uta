// Package acp implements the Agent Client Protocol (ACP) server over
// newline-delimited JSON-RPC 2.0 stdio, exposing uta's supervisor, workers,
// trajectories, file checkpoints, and permission gates to ACP-compatible IDEs
// (Zed, JetBrains, Neovim, VS Code).
//
// Pure JSON-RPC 2.0 wire types live in internal/acp/proto and the external-agent
// ACP client lives in internal/acp/client so provider packages never import the
// orchestrator engine. The constants and type aliases below re-export proto
// symbols for server callers.
package acp

import "github.com/unleashtheagents/uta/internal/acp/proto"

// DefaultProtocolVersion is the ACP wire protocol version advertised by uta.
const DefaultProtocolVersion = proto.DefaultProtocolVersion

// ProtocolVersion aliases DefaultProtocolVersion.
const ProtocolVersion = proto.ProtocolVersion

// Standard JSON-RPC 2.0 error codes.
const (
	CodeParseError     = proto.CodeParseError
	CodeInvalidRequest = proto.CodeInvalidRequest
	CodeMethodNotFound = proto.CodeMethodNotFound
	CodeInvalidParams  = proto.CodeInvalidParams
	CodeInternalError  = proto.CodeInternalError
)

// Stop reasons returned by session/prompt.
const (
	StopReasonEndTurn   = proto.StopReasonEndTurn
	StopReasonCancelled = proto.StopReasonCancelled
)

// Permission option identifiers used in session/request_permission.
const (
	OptionAllowOnce   = proto.OptionAllowOnce
	OptionAllowAlways = proto.OptionAllowAlways
	OptionRejectOnce  = proto.OptionRejectOnce
)

// SessionUpdate discriminators streamed via session/update notifications.
const (
	UpdateAgentMessageChunk = proto.UpdateAgentMessageChunk
	UpdateAgentThoughtChunk = proto.UpdateAgentThoughtChunk
	UpdatePlan              = proto.UpdatePlan
	UpdateToolCall          = proto.UpdateToolCall
	UpdateToolCallUpdate    = proto.UpdateToolCallUpdate
)

// Wire type aliases re-exported from internal/acp/proto.
type (
	Message             = proto.Message
	RPCError            = proto.RPCError
	InitializeParams    = proto.InitializeParams
	ImplementationInfo  = proto.ImplementationInfo
	PromptCapabilities  = proto.PromptCapabilities
	MCPCapabilities     = proto.MCPCapabilities
	AgentCapabilities   = proto.AgentCapabilities
	InitializeResult    = proto.InitializeResult
	NewSessionParams    = proto.NewSessionParams
	NewSessionResult    = proto.NewSessionResult
	LoadSessionParams   = proto.LoadSessionParams
	LoadSessionResult   = proto.LoadSessionResult
	EmbeddedResource    = proto.EmbeddedResource
	ContentBlock        = proto.ContentBlock
	PromptParams        = proto.PromptParams
	PromptResult        = proto.PromptResult
	CancelParams        = proto.CancelParams
	PlanEntry           = proto.PlanEntry
	ToolCallContent     = proto.ToolCallContent
	SessionUpdate       = proto.SessionUpdate
	SessionUpdateParams = proto.SessionUpdateParams
	PermissionToolCall  = proto.PermissionToolCall
	PermissionOption    = proto.PermissionOption
	PermissionParams    = proto.PermissionParams
	PermissionOutcome   = proto.PermissionOutcome
	PermissionResult    = proto.PermissionResult
)
