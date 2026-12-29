// Package hooks implements UTA's universal runtime lifecycle hooks engine,
// composable blocking and parallel tripwire middleware, and native CLI hook
// compilation helpers (such as projecting PreToolUse rules to Claude Code).
//
// Hook configurations are loaded from:
//   - User-level: ~/.uta/hooks.json (always trusted)
//   - Repo-local: <repo>/.uta/hooks.json, <repo>/.agents/hooks.json, and
//     <repo>/.claude/settings.json ("hooks" section) — STRICTLY gated by
//     sandbox.IsRepoTrusted(repoDir, utaHome). Untrusted repositories NEVER
//     execute repo-local command or HTTP hooks; a blocked/untrusted audit
//     notice is recorded instead.
package hooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Event identifies a runtime lifecycle hook point.
type Event string

const (
	EventSessionStart       Event = "SessionStart"
	EventPreToolUse         Event = "PreToolUse"
	EventPostToolUse        Event = "PostToolUse"
	EventPostToolUseFailure Event = "PostToolUseFailure"
	EventWaveComplete       Event = "WaveComplete"
	EventTaskCompleted      Event = "TaskCompleted"
	EventStop               Event = "Stop"
)

// AllEvents returns the canonical list of supported lifecycle events in order.
func AllEvents() []Event {
	return []Event{
		EventSessionStart,
		EventPreToolUse,
		EventPostToolUse,
		EventPostToolUseFailure,
		EventWaveComplete,
		EventTaskCompleted,
		EventStop,
	}
}

// IsValidEvent reports whether ev is one of the canonical lifecycle events.
func IsValidEvent(ev Event) bool {
	switch ev {
	case EventSessionStart,
		EventPreToolUse,
		EventPostToolUse,
		EventPostToolUseFailure,
		EventWaveComplete,
		EventTaskCompleted,
		EventStop:
		return true
	}
	return false
}

// ParseEvent normalizes an event name (PascalCase, lowercase, or snake_case)
// into a canonical Event.
func ParseEvent(raw string) (Event, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	if IsValidEvent(Event(s)) {
		return Event(s), true
	}
	norm := strings.ToLower(strings.NewReplacer("_", "", "-", "", " ", "").Replace(s))
	switch norm {
	case "sessionstart":
		return EventSessionStart, true
	case "pretooluse", "pretool":
		return EventPreToolUse, true
	case "posttooluse", "posttool":
		return EventPostToolUse, true
	case "posttoolusefailure", "posttoolfailure":
		return EventPostToolUseFailure, true
	case "wavecomplete":
		return EventWaveComplete, true
	case "taskcompleted", "taskcomplete":
		return EventTaskCompleted, true
	case "stop":
		return EventStop, true
	default:
		return "", false
	}
}

// HandlerType distinguishes command hooks from HTTP webhook hooks.
type HandlerType string

const (
	HandlerCommand HandlerType = "command"
	HandlerHTTP    HandlerType = "http"
)

// Mode controls whether a hook executes synchronously before proceeding or
// concurrently as an async tripwire.
type Mode string

const (
	ModeBlocking Mode = "blocking"
	ModeParallel Mode = "parallel"
)

// Scope identifies whether a hook came from user-level or repository config.
type Scope string

const (
	ScopeUser Scope = "user"
	ScopeRepo Scope = "repo"
)

// Decision is the normalized verdict emitted by a hook or middleware.
type Decision string

const (
	DecisionAllow    Decision = "allow"
	DecisionDeny     Decision = "deny"
	DecisionContinue Decision = "continue"
)

// ParseDecision normalizes a decision token (empty defaults to allow; "block"
// aliases "deny").
func ParseDecision(raw string) (Decision, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "allow", "approve", "ok", "pass":
		return DecisionAllow, true
	case "deny", "block", "reject", "abort":
		return DecisionDeny, true
	case "continue":
		return DecisionContinue, true
	default:
		return "", false
	}
}

// Default and hard upper bounds on hook execution timeout.
const (
	DefaultTimeoutMS = 10_000
	MaxTimeoutMS     = 60_000
	DefaultTimeout   = 10 * time.Second
	MaxTimeout       = 60 * time.Second
)

// NormalizeTimeoutMS clamps timeoutMS into [DefaultTimeoutMS, MaxTimeoutMS].
func NormalizeTimeoutMS(timeoutMS int) int {
	if timeoutMS <= 0 {
		return DefaultTimeoutMS
	}
	if timeoutMS > MaxTimeoutMS {
		return MaxTimeoutMS
	}
	return timeoutMS
}

// Sentinel errors returned by the hooks package.
var (
	ErrUntrustedRepo   = errors.New("hooks: refusing to execute repo-local hook in untrusted repository")
	ErrSSRFBlocked     = errors.New("hooks: HTTP hook destination blocked by SSRF policy")
	ErrHostNotAllowed  = errors.New("hooks: HTTP hook host not in allowlist")
	ErrTripwireAborted = errors.New("hooks: aborted by parallel tripwire")
)

// HookSpec is one normalized lifecycle hook definition.
type HookSpec struct {
	ID         string            `json:"id,omitempty"`
	Name       string            `json:"name,omitempty"`
	Event      Event             `json:"event"`
	Matcher    string            `json:"matcher,omitempty"`
	Type       HandlerType       `json:"type"`
	Command    string            `json:"command,omitempty"`
	URL        string            `json:"url,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	TimeoutMS  int               `json:"timeout_ms"`
	Mode       Mode              `json:"mode"`
	FailClosed bool              `json:"fail_closed,omitempty"`

	// Provenance & trust metadata.
	Scope     Scope  `json:"scope"`
	Ecosystem string `json:"ecosystem"` // "uta", "agy", "claude"
	Source    string `json:"source"`
	Trusted   bool   `json:"trusted"`

	// compiledMatcher caches the matcher for fast runtime checks.
	compiledMatcher *Matcher
}

// EffectiveTimeout returns the hook's bounded execution timeout.
func (h HookSpec) EffectiveTimeout() time.Duration {
	return time.Duration(NormalizeTimeoutMS(h.TimeoutMS)) * time.Millisecond
}

// EffectiveMode returns ModeBlocking when Mode is unset.
func (h HookSpec) EffectiveMode() Mode {
	if h.Mode == ModeParallel {
		return ModeParallel
	}
	return ModeBlocking
}

// TargetSummary returns the command or URL for human-readable listings.
func (h HookSpec) TargetSummary() string {
	switch h.Type {
	case HandlerCommand:
		return h.Command
	case HandlerHTTP:
		return h.URL
	default:
		return ""
	}
}

// HookPayload is the structured JSON object passed to command hooks via stdin
// and to HTTP hooks via POST request body.
type HookPayload struct {
	Event     Event           `json:"event"`
	SessionID string          `json:"session_id,omitempty"`
	SubtaskID string          `json:"subtask_id,omitempty"`
	Workdir   string          `json:"workdir,omitempty"`
	Tool      string          `json:"tool,omitempty"`
	ToolName  string          `json:"tool_name,omitempty"` // Claude compatibility alias
	Input     json.RawMessage `json:"input,omitempty"`
	ToolInput json.RawMessage `json:"tool_input,omitempty"` // Claude compatibility alias
	Result    string          `json:"result,omitempty"`
	Error     string          `json:"error,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
	Wave      int             `json:"wave,omitempty"`
	Summary   string          `json:"summary,omitempty"`
	Iteration int             `json:"iteration,omitempty"`
	Metadata  map[string]any  `json:"metadata,omitempty"`
	Timestamp time.Time       `json:"timestamp"`
}

// normalized returns a shallow copy with canonical compatibility fields filled.
func (p HookPayload) normalized(ev Event) HookPayload {
	if p.Event == "" {
		p.Event = ev
	}
	if p.Tool == "" && p.ToolName != "" {
		p.Tool = p.ToolName
	}
	if p.ToolName == "" && p.Tool != "" {
		p.ToolName = p.Tool
	}
	if len(p.Input) == 0 && len(p.ToolInput) > 0 {
		p.Input = p.ToolInput
	}
	if len(p.ToolInput) == 0 && len(p.Input) > 0 {
		p.ToolInput = p.Input
	}
	if p.Timestamp.IsZero() {
		p.Timestamp = time.Now().UTC()
	}
	return p
}

// HookResponse is the structured JSON response a command or HTTP hook may emit.
type HookResponse struct {
	Decision           Decision        `json:"decision,omitempty"`
	Reason             string          `json:"reason,omitempty"`
	Overwrite          json.RawMessage `json:"overwrite,omitempty"`
	OverwriteResult    string          `json:"overwriteResult,omitempty"`
	HasOverwriteResult bool            `json:"-"`
}

// UnmarshalJSON accepts standard HookResponse JSON as well as snake_case
// overwrite_result, non-string overwriteResult JSON values, and Claude-style
// {"continue": false, "stopReason": "..."} responses.
func (r *HookResponse) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*r = HookResponse{}

	if v, ok := raw["decision"]; ok {
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return fmt.Errorf("invalid decision field: %w", err)
		}
		dec, valid := ParseDecision(s)
		if !valid {
			return fmt.Errorf("unknown hook decision %q", s)
		}
		r.Decision = dec
	}
	if v, ok := raw["reason"]; ok {
		_ = json.Unmarshal(v, &r.Reason)
	}
	if r.Reason == "" {
		if v, ok := raw["stopReason"]; ok {
			_ = json.Unmarshal(v, &r.Reason)
		}
	}
	if v, ok := raw["continue"]; ok && r.Decision == "" {
		var cont bool
		if err := json.Unmarshal(v, &cont); err == nil {
			if !cont {
				r.Decision = DecisionDeny
			} else {
				r.Decision = DecisionContinue
			}
		}
	}
	if v, ok := raw["overwrite"]; ok && string(v) != "null" {
		r.Overwrite = append(json.RawMessage(nil), v...)
	}
	for _, key := range []string{"overwriteResult", "overwrite_result"} {
		if v, ok := raw[key]; ok && string(v) != "null" {
			var s string
			if err := json.Unmarshal(v, &s); err == nil {
				r.OverwriteResult = s
			} else {
				r.OverwriteResult = strings.TrimSpace(string(v))
			}
			r.HasOverwriteResult = true
			break
		}
	}
	if r.Decision == "" {
		r.Decision = DecisionAllow
	}
	return nil
}

// HookOutcome captures the execution result of a single hook or evaluator.
type HookOutcome struct {
	Hook               HookSpec        `json:"hook"`
	EvaluatorName      string          `json:"evaluator_name,omitempty"`
	Status             string          `json:"status"` // "executed" | "blocked_untrusted" | "dry_run" | "error" | "timeout"
	Decision           Decision        `json:"decision"`
	Reason             string          `json:"reason,omitempty"`
	Overwrite          json.RawMessage `json:"overwrite,omitempty"`
	OverwriteResult    string          `json:"overwrite_result,omitempty"`
	HasOverwriteResult bool            `json:"has_overwrite_result,omitempty"`
	ExitCode           int             `json:"exit_code,omitempty"`
	HTTPStatus         int             `json:"http_status,omitempty"`
	Stdout             string          `json:"stdout,omitempty"`
	Stderr             string          `json:"stderr,omitempty"`
	DurationMS         int64           `json:"duration_ms"`
	BlockedUntrusted   bool            `json:"blocked_untrusted,omitempty"`
	TimedOut           bool            `json:"timed_out,omitempty"`
	Error              string          `json:"error,omitempty"`
}

// AuditRecord records security-relevant hook events (especially blocked
// untrusted repo hooks, SSRF refusals, denials, and tripwire aborts).
type AuditRecord struct {
	Timestamp time.Time `json:"timestamp"`
	Event     Event     `json:"event"`
	HookName  string    `json:"hook_name,omitempty"`
	Source    string    `json:"source,omitempty"`
	Scope     Scope     `json:"scope,omitempty"`
	Status    string    `json:"status"` // "blocked_untrusted" | "ssrf_blocked" | "denied" | "tripwire_aborted" | "continue" | "allowed" | "error"
	Untrusted bool      `json:"untrusted,omitempty"`
	Tool      string    `json:"tool,omitempty"`
	Reason    string    `json:"reason,omitempty"`
}

// SourceInfo summarizes one discovered hook configuration source file.
type SourceInfo struct {
	Path      string `json:"path"`
	Scope     Scope  `json:"scope"`
	Ecosystem string `json:"ecosystem"`
	Trusted   bool   `json:"trusted"`
	HookCount int    `json:"hook_count"`
	Error     string `json:"error,omitempty"`
}

// FireResult is the aggregated result of firing all matching hooks for an event.
type FireResult struct {
	Event              Event           `json:"event"`
	Decision           Decision        `json:"decision"`
	Reason             string          `json:"reason,omitempty"`
	Tripped            bool            `json:"tripped,omitempty"`
	Overwrite          json.RawMessage `json:"overwrite,omitempty"`
	OverwriteResult    string          `json:"overwrite_result,omitempty"`
	HasOverwriteResult bool            `json:"has_overwrite_result,omitempty"`
	Outcomes           []HookOutcome   `json:"outcomes,omitempty"`
	AuditNotices       []AuditRecord   `json:"audit_notices,omitempty"`
	DurationMS         int64           `json:"duration_ms"`
}
