// Package provider defines the AgentProvider interface — the seam between uta's
// orchestrator and the agent CLIs it drives (Claude Code, Gemini CLI, etc).
//
// A provider is a thin adapter over a CLI: it knows how to detect the binary on
// PATH, how to run a single headless turn, how to parse that CLI's streamed
// output into uta's normalized Event stream, and (optionally) how to resume a
// prior session. New providers can be added by writing one Go file that
// implements AgentProvider, or by dropping a YAML descriptor into
// ~/.uta/providers/: `kind: cli` wraps another agent CLI, `kind: openai`
// points uta's own agent loop at an OpenAI-compatible model endpoint.
package provider

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/unleashtheagents/uta/internal/privacy"
)

// Capability is a free-form tag a provider advertises. The supervisor and CLI
// inspect these to decide what's safe to ask of a given provider.
type Capability string

const (
	CapResume         Capability = "resume"
	CapStreamJSON     Capability = "stream-json"
	CapToolPreApprove Capability = "tool-preapprove"
	CapMCP            Capability = "mcp"
)

// Detection is what Detect() returns. Available=false means the binary isn't
// on PATH or isn't usable; Notes carries human-readable hints (auth missing,
// version too old, etc). Err carries the underlying error when detection
// failed for an actionable reason (e.g., binary execution failure, permission
// denied, detection timed out) so callers like `uta doctor` can surface
// programmatic detail beyond the human-readable Notes string.
type Detection struct {
	Available    bool
	BinaryPath   string
	Version      string
	Capabilities []Capability
	Notes        string
	Err          error
}

// RunOptions controls a single headless invocation.
type RunOptions struct {
	Workdir         string
	Env             []string      // appended to os.Environ()
	Timeout         time.Duration // 0 = inherit ctx
	PreApproveTools []string      // best-effort; ignored if provider lacks CapToolPreApprove
	AllowedTools    []string      // profile allow-list enforced synchronously before tool execution (empty = unrestricted)
	DeniedTools     []string      // pre-execution deny patterns enforced natively and forwarded to CLIs supporting disallowedTools
	ExtraArgs       []string      // escape hatch

	// MaxRetries is the maximum number of additional attempts on transport
	// errors (ErrTransport), on top of the initial attempt. A value of 0
	// disables retries (single attempt). Honored by the orchestrator's
	// retry wrapper; providers themselves typically do not act on this.
	MaxRetries int

	// MCPConfigPath is an absolute path to a `.mcp.json`-shaped file the
	// engine has materialized for this run. Providers that advertise
	// CapMCP translate it into their own CLI flag (claude:
	// `--mcp-config <path>`); providers without CapMCP ignore it. Empty
	// means "no MCP servers attached to this run".
	MCPConfigPath string

	// ToolGate, when non-nil, is consulted before a provider that executes
	// tools natively (nebius, any `kind: openai` provider) runs each tool call, and again after the call
	// returns. It is how the CLI applies .uta/permissions.yaml allow/ask/deny
	// rules, interactive approval, pre/post hooks and file checkpoints
	// without the provider knowing any of those exist. Providers that drive
	// an external CLI ignore it; a nil gate keeps the provider's built-in
	// default (read-only tools unless PreApproveTools is set).
	ToolGate ToolGate

	// Role names the orchestration role this call plays (RolePlanner,
	// RoleWorker, RoleSynthesis, RoleJudge, RoleCompact, RoleSentinel). The
	// engine sets it on every call so multi-tier providers can pick a model
	// per role (the Nebius provider maps planner/synthesis/judge to
	// Nemotron Ultra, workers to Super, compaction to Nano, sentinel checks
	// to Lightning) without the prompt author spelling out a model. Empty
	// is treated as RoleWorker. Providers that drive a single CLI ignore it.
	Role Role

	// PrivacyShield, when non-nil, enables wire-boundary reversible
	// anonymization on outbound API calls and streaming/JSON restoration on
	// inbound responses for cloud OpenAI-compatible providers.
	PrivacyShield *privacy.Shield
}

// Role is the orchestration role of one provider call. See RunOptions.Role.
type Role string

const (
	RolePlanner   Role = "planner"
	RoleWorker    Role = "worker"
	RoleSynthesis Role = "synthesis"
	RoleJudge     Role = "judge"
	RoleCompact   Role = "compact"
	RoleSentinel  Role = "sentinel"
)

// RunResult is the terminal value of one RunHeadless call. RawOutput holds
// the entire raw stdout the provider emitted (line-delimited JSON for stream
// modes); the supervisor is responsible for persisting it to blob storage and
// recording the resulting path.
//
// TokensIn / TokensOut / ApproxUSDCents are best-effort accounting fields the
// supervisor charges to the run's budget. Providers fill them in when the
// underlying CLI streams usage events (claude reports per-message and
// per-result usage); when the CLI does not, providers may estimate from
// stream byte counts or leave the fields zero. ApproxUSDCents is expressed
// in U.S. cents (1 = $0.01) to keep budget comparisons exact.
//
// Where the rates live:
//
//   - claude:  USD cost arrives on the stream-json `result` envelope's
//     `total_cost_usd` field — the claude CLI computes it from whatever
//     model the operator has configured. We forward the value verbatim; uta
//     does not maintain a separate rate table.
//   - gemini:  USD cost is computed from operator-supplied per-1k-token
//     cent rates (UTA_GEMINI_{INPUT,OUTPUT}_CENTS_PER_KTOK env vars) and
//     the per-call token estimate. Both rates default to 0, which suppresses
//     USD accounting for gemini — the operator must declare model pricing
//     for a dollar budget cap to trip on gemini calls.
//   - declarative (YAML providers): no usage reporting yet; the budget's
//     token + USD dimensions are inert for them.
//
// Usage captures normalized token accounting for a single provider call,
// including optional prompt-cache read/write token breakdowns when reported
// by the upstream API or CLI.
type Usage struct {
	TokensIn         int64 `json:"tokens_in,omitempty"`
	TokensOut        int64 `json:"tokens_out,omitempty"`
	CacheReadTokens  int64 `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64 `json:"cache_write_tokens,omitempty"`
}

type RunResult struct {
	SessionID        string
	FinalText        string
	RawOutput        []byte
	ExitCode         int
	TokensIn         int64
	TokensOut        int64
	CacheReadTokens  int64 `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64 `json:"cache_write_tokens,omitempty"`
	ApproxUSDCents   int64
	// ExactUSD carries unrounded sub-cent dollar spend when the provider has
	// exact model pricing (e.g. $0.00023), preventing 1-cent ceiling rounding
	// from inflating daily spend caps and session cost footers by 10x-50x.
	ExactUSD float64
	// Sandbox says how a provider that is a CLI of its own ran: the name of
	// what confined it ("seatbelt", "bwrap"), "unconfined" when the sandbox
	// is on but did not confine it, and "" when the sandbox is off or the
	// provider is not a CLI.
	Sandbox string
}

// Usage returns the normalized token-accounting breakdown for this call.
func (r RunResult) Usage() Usage {
	return Usage{
		TokensIn:         r.TokensIn,
		TokensOut:        r.TokensOut,
		CacheReadTokens:  r.CacheReadTokens,
		CacheWriteTokens: r.CacheWriteTokens,
	}
}

// Event is one normalized event drained from a running provider. Providers
// stream these on the channel passed to RunHeadless; the supervisor publishes
// them onto the trajectory bus.
//
// Payload is provider-specific JSON. We do not normalize the inner shape here —
// the trajectory recorder stores it raw so we can rev the schema later without
// losing fidelity.
type Event struct {
	Kind      EventKind
	Timestamp time.Time
	Payload   json.RawMessage
}

// EventKind enumerates the normalized event types every provider must emit.
type EventKind string

const (
	EventSessionID     EventKind = "session_id"
	EventStdoutChunk   EventKind = "stdout_chunk"
	EventAssistantText EventKind = "assistant_text"
	EventToolCall      EventKind = "tool_call"
	EventToolResult    EventKind = "tool_result"
	EventError         EventKind = "error"
	// EventSentinelAlert is emitted by providers that run an in-loop
	// guardrail (the Nebius provider's Nemotron Lightning sentinel) when a
	// tool call is blocked. Payload carries rule, severity, message, tool,
	// model and latency_ms; the engine persists it as a sentinel_alert
	// trajectory event so uta dash lists it beside budget alerts.
	EventSentinelAlert EventKind = "sentinel_alert"
	// EventToolDenied is emitted when RunOptions.ToolGate refused a tool
	// call. Payload: {"tool","arguments","reason","source"}.
	EventToolDenied EventKind = "tool_denied"
)

// AgentProvider is the mandatory contract for every backend.
type AgentProvider interface {
	Name() string
	Detect(ctx context.Context) Detection
	RunHeadless(ctx context.Context, prompt string, opts RunOptions, events chan<- Event) (RunResult, error)
}

// Resumable is an optional capability interface. Providers that advertise
// CapResume must implement it.
type Resumable interface {
	ResumeHeadless(ctx context.Context, sessionID, prompt string, opts RunOptions, events chan<- Event) (RunResult, error)
}

// ModelSelector is an optional capability interface for providers whose
// model is chosen through one environment variable. It lets callers offer
// model selection (the shell's /model, for instance) for a provider they
// know nothing else about.
type ModelSelector interface {
	// ModelEnvVar names the variable, e.g. NEBIUS_MODEL.
	ModelEnvVar() string
	// ResolveModel expands a provider-specific alias to a model id and
	// returns any other name unchanged.
	ResolveModel(spec string) string
}

// KeyHolder is an optional capability interface for providers that
// authenticate with an API key read from the environment.
type KeyHolder interface {
	// APIKeyEnvVar names the variable that holds the key.
	APIKeyEnvVar() string
}

// Error sentinels. Wrap with fmt.Errorf("...: %w", ErrXxx) so errors.Is works.
var (
	ErrAuth         = errors.New("provider auth failure")
	ErrTransport    = errors.New("provider transport failure")
	ErrWorkerFailed = errors.New("worker reported failure")
	ErrTimeout      = errors.New("provider timed out")
	ErrUnsupported  = errors.New("capability unsupported")
	ErrQuota        = errors.New("provider quota exceeded")
)

// ToolRequest describes one native tool call a provider is about to run.
type ToolRequest struct {
	SessionID string // filled in by the engine; empty for direct callers
	SubtaskID string
	Tool      string // tool name as advertised to the model (run_command, write_file, ...)
	Arguments string // raw JSON arguments the model produced
	Summary   string // the one string that matters for rules: the command, the path, the query
	Workdir   string
	// Isolated is true when the tool runs in a per-subtask workspace
	// (Workdir) instead of the run's working directory. The engine sets it;
	// gates use it to act on the workspace, and to leave undo points to the
	// engine, which records them when the workspace is merged back.
	Isolated bool
}

// ToolDecision is the gate's answer to a ToolRequest.
type ToolDecision struct {
	Allow  bool
	Reason string // why it was denied, or which rule allowed it
	Source string // "pre-approve" | "policy" | "prompt" | "hook" | "default"
}

// ToolGate decides whether a native tool call may run and observes its
// result. Implementations must be safe for concurrent use: fan-out workers
// call it from several goroutines at once.
type ToolGate interface {
	// Check runs before the tool executes. A returned error aborts the
	// provider call; a Deny decision is reported back to the model as the
	// tool's output so it can choose another route.
	Check(ctx context.Context, req ToolRequest) (ToolDecision, error)
	// After runs once the tool returned. Whatever it returns is appended to
	// the output the model sees (hook feedback, for instance); empty adds
	// nothing.
	After(ctx context.Context, req ToolRequest, output string, isErr bool) string
}
