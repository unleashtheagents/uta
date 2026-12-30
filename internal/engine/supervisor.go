// Package engine houses the orchestration core. v1 implements only the
// supervisor pattern: a planner provider decomposes the goal into independent
// subtasks, each subtask runs in parallel against a worker provider, and a
// synthesizer provider produces the final answer.
//
// All behavior is library-shaped — no flag parsing, no stdout — so a TUI or
// MCP-server mode can reuse it directly.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/unleashtheagents/uta/internal/budget"
	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/engine/capability"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/hooks"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/privacy"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/verifyguard"
	"github.com/unleashtheagents/uta/internal/whiteboard"
	"github.com/unleashtheagents/uta/internal/workspace"
)

// ErrHITLDenied wraps every error returned when a human denied a HITL
// approval prompt. Callers use errors.Is to detect it.
var ErrHITLDenied = errors.New("hitl denied")

// Deps is the wired infrastructure a Supervisor needs. The CLI (or a TUI)
// constructs this once per process and reuses it across runs.
type Deps struct {
	Store    *store.Store
	Blobs    *store.Blobs
	Recorder *trajectory.Recorder
	Bus      *trajectory.Bus
	Registry *provider.Registry
	// Memory is the institutional-memory layer. Optional — when nil, the
	// supervisor skips fact writes and planner-prompt injection. CLI
	// front-ends wire this from store.DB; tests that don't care about
	// memory leave it nil.
	Memory *memory.Store
	// Whiteboard is the inter-agent shared scratchpad. Optional — when
	// nil, the supervisor skips the planner-prompt "shared notes from
	// other modes" injection. CLI front-ends wire this from store.DB.
	Whiteboard *whiteboard.Store
	// Usage is the user-level spend guard. Optional — when nil, calls are
	// neither limited nor recorded beyond the per-run budget. CLI
	// front-ends wire a limits.Guard backed by ~/.uta/limits.yaml and the
	// usage ledger so daily / monthly caps hold across projects.
	Usage UsageHook
	// FallbackRouter is an optional provider failover router shared across
	// calls made by this Supervisor (can also be set directly on Supervisor
	// or overridden per run via RunRequest.FallbackWorkers / WithFallbackRouter).
	FallbackRouter *provider.FallbackRouter
	// Mailbox is the optional SQLite/in-memory peer mailbox used when
	// RunRequest.EnablePeerMailbox is true. When nil, the supervisor lazily
	// constructs whiteboard.NewMailbox(deps.Store).
	Mailbox *whiteboard.Mailbox
	// Hooks is the optional universal runtime lifecycle hooks manager. When
	// nil, all lifecycle hook points are fast no-ops.
	Hooks *hooks.Manager
}

// UsageHook is consulted around every provider call. BeforeCall returning
// an error aborts the call (the error should wrap provider.ErrQuota so
// failover and retry policy treat it like an upstream quota refusal);
// AfterCall records what the call consumed.
type UsageHook interface {
	BeforeCall(ctx context.Context, providerName string) error
	AfterCall(ctx context.Context, rec UsageRecord)
}

// UsageRecord is what AfterCall receives for one provider call.
type UsageRecord struct {
	Ts        time.Time
	Provider  string
	Role      provider.Role
	SessionID string
	SubtaskID string
	TokensIn  int64
	TokensOut int64
	USDCents  int64
	USD       float64
	Err       error
}

// RunRequest is what the user (via CLI flags or a YAML workflow) is asking
// the supervisor to do.
type RunRequest struct {
	Goal            string
	WorkerName      string        // required: the default worker for every subtask
	PlannerName     string        // optional: defaults to WorkerName
	SynthName       string        // optional: defaults to WorkerName
	MaxParallel     int           // default 4
	SubtaskTimeout  time.Duration // default 10m
	RunTimeout      time.Duration // default 30m
	FailFast        bool
	PreApproveTools []string
	Workdir         string
	MaxSubtasks     int // hard cap passed to the planner prompt (default 8)
	WorkflowPath    string

	// PreSetSubtasks, if non-empty, replaces the planner step entirely. The
	// supervisor fans these subtasks out directly. Used by uta.yaml workflows
	// that specify subtasks explicitly.
	PreSetSubtasks []SubtaskSpec

	// PriorOutcomes carries completed-subtask results recovered from a
	// crashed or cancelled earlier run (see BuildResumeRunRequest). They
	// are NOT re-executed — they're prepended to this run's outcomes
	// before synthesis so the final answer covers the whole original
	// plan, not just the re-run remainder.
	PriorOutcomes []SubtaskOutcome

	// ResumedFromSession, when non-empty, is the session id this run is
	// re-entering. Recorded on the new session's meta_json for
	// provenance ("which crashed run does this continue?").
	ResumedFromSession string

	// SkipSynthesis, if true, joins subtask outputs verbatim instead of
	// calling the synthesizer provider. Used when synthesis.mode=skip in YAML.
	SkipSynthesis bool

	// CompactOutputsOver, when > 0, compacts any subtask result longer than
	// this many characters before synthesis by calling the synthesizer
	// provider in the compact role (on Nebius that is Nemotron 3 Nano), so
	// the expensive synthesis tier reads distilled findings instead of raw
	// worker transcripts. 0 disables. Set by --compact-over or
	// synthesis.compact_over in uta.yaml.
	CompactOutputsOver int

	// Strategy chooses the orchestration shape. "" or "fanout" runs every
	// subtask in parallel (the original v0.1.0 behavior). "dag" honors
	// SubtaskSpec.Needs and SubtaskSpec.Gate.
	Strategy string

	// Env is appended to os.Environ() for every provider invocation made
	// during this run. Used to inject UTA_PROJECT_ROOT / UTA_CONTEXT_DIR
	// when the run is project-scoped.
	Env []string

	// MaxWallSeconds, if > 0, is a hard wall-clock budget enforced in
	// Supervisor.Run via a timer that cancels the run context when
	// exceeded. Sourced from workflow YAML budget.max_wall_seconds.
	MaxWallSeconds int

	// TransportMaxRetries is the maximum number of additional attempts on
	// transport-level errors (ErrTransport) inside callProvider, on top of
	// the initial attempt. 0 or negative means "use default" (1 retry,
	// preserving the original v0.1.0 behavior).
	TransportMaxRetries int

	// FallbackWorkers is an optional ordered fallback provider chain for this
	// run (e.g. ["openrouter", "nebius"]). Overrides global FallbackRouter
	// defaults for this run while still allowing Supervisor.FallbackRouter
	// or context-attached routers when empty.
	FallbackWorkers []string

	// AllowedTools / DeniedTools are the active MissionProfile's capability
	// gate lists. The supervisor's event drainer runs every tool_call event
	// through a Gate built from these and rewrites the event to
	// CapabilityGateDenied when the call matches a deny pattern (or misses
	// a non-empty allow-list). DeniedTools wins over AllowedTools on
	// collision. Empty lists disable enforcement — the call passes through
	// unchanged. Populated by engine.ApplyProfile.
	AllowedTools []string
	DeniedTools  []string

	// OnComplete is the active profile's chained-mode handoff list. The
	// supervisor itself does not chain (that's the caller's job via
	// engine.EvaluateHandoffs / a follow-up Run), but it records the
	// declared targets on session metadata so trajectory consumers can
	// reason about the chain. Populated by engine.ApplyProfile.
	OnComplete []profile.Handoff

	// MaxHandoffDepth caps the chained-mode walk that the caller drives
	// off OnComplete. 0 means "use the orchestrator default"
	// (profile.DefaultMaxHandoffDepth). The supervisor itself does not
	// enforce this — the value rides along so the chaining caller can
	// honor it without re-reading the profile. Populated by
	// engine.ApplyProfile.
	MaxHandoffDepth int

	// HandoffFrom is set on a chained Run to link the new session back to
	// the run that triggered the handoff. The supervisor writes this onto
	// the session's meta_json (as `{"handoff_from": <id>}`) and emits a
	// HandoffCompleted event keyed to the prior session once the chained
	// run terminates.
	HandoffFrom string

	// HandoffTargetMode names the MissionProfile that triggered this
	// chained Run, when HandoffFrom is set. Recorded on meta_json for
	// observability — the supervisor does not use it for any logic.
	HandoffTargetMode string

	// ModeName is the active MissionProfile's name. Persisted on the
	// session row so `uta mode list` and `uta dash` can attribute usage
	// per mode. Empty when the run had no profile attached. Populated by
	// engine.ApplyProfile from the profile's Name field.
	ModeName string

	// Surface identifies the entry surface (cli, shell, mcp, acp, web)
	// sealed into the session's genesis ledger entry. Empty inherits the
	// store's default surface.
	Surface string

	// Vibe carries optional per-mode steering text loaded from
	// <project>/.uta/profiles/<mode>.vibe.md. When non-empty, the
	// supervisor injects a "## Current vibe" section into planner and
	// worker subtask prompts.
	Vibe string

	// MemoryConsolidate, when true, causes the supervisor to write a
	// session_outcome fact to the institutional-memory store after the
	// run completes. The opt-in is sourced from the active profile's
	// `memory.consolidate` field via engine.ApplyProfile. No-op when the
	// supervisor's Memory dep is nil.
	MemoryConsolidate bool

	// MemoryTopK controls how many relevant prior facts are injected into
	// the planner prompt. 0 means "use default" (3). Negative disables
	// injection entirely. Sourced from the profile's `memory.top_k`.
	MemoryTopK int

	// MaxTokens is the cumulative cap on input+output tokens charged to
	// every provider call during this run. 0 disables. Sourced from the
	// active profile's policies.token_budget via engine.ApplyProfile.
	MaxTokens int64

	// MaxUSDCents is the cumulative cap on dollar spend, expressed in U.S.
	// cents (1 = $0.01). 0 disables. Sourced from the active profile's
	// policies.dollar_budget_cents via engine.ApplyProfile.
	MaxUSDCents int64

	// PerCallMaxTokens is the per-provider-call cap on input+output tokens.
	// 0 disables. Sourced from the active profile's policies.per_call_budget
	// via engine.ApplyProfile.
	PerCallMaxTokens int64

	// ToolGate is consulted by providers that execute tools natively
	// (nebius) before and after every tool call. The supervisor wraps it
	// so each request carries the session and subtask ids. Nil keeps the
	// provider's built-in default (read-only tools unless pre-approved).
	// Wired by the CLI from .uta/permissions.yaml; not sourced from the
	// profile.
	ToolGate provider.ToolGate

	// HITL is the human-in-the-loop approver consulted when a tool_call
	// matches HITLTriggers or when cumulative tokens cross
	// HITLTokenThreshold. Nil disables HITL entirely (the gate is a no-op).
	// Wired by the CLI per invocation; not sourced from the profile.
	HITL hitl.Approver

	// HITLTriggers are tool-pattern strings (same grammar as
	// AllowedTools / DeniedTools — e.g. "Bash(* push *)") that, when
	// matched against a provider's tool_call event, raise a HITL
	// approval prompt. Empty list disables tool-triggered HITL.
	// Sourced from the active profile's policies.hitl_triggers via
	// engine.ApplyProfile.
	HITLTriggers []string

	// HITLTokenThreshold is a percent-of-MaxTokens threshold (1-100). Once
	// cumulative token usage crosses this fraction of the budget, the
	// supervisor fires a one-shot HITL prompt asking the human whether to
	// keep going. 0 disables. Has no effect when MaxTokens is also 0.
	// Sourced from the active profile's policies.hitl_token_threshold.
	HITLTokenThreshold int

	// HITLSeverity is the severity tag attached to HITL request events
	// for this run. Sourced from the active profile's
	// policies.hitl_severity (so an "ops" profile can advertise
	// "medium" while an "audit" profile carries "high"). Cosmetic — does
	// not change whether the gate fires.
	HITLSeverity string

	// SuspendOnHITL, when true, causes async HITL gates in DAG/fanout runs to
	// write the pending HITL request, persist a durable suspended_runs
	// checkpoint, and exit cleanly with *ErrRunSuspended instead of holding a
	// live polling goroutine hostage. False preserves the blocking behavior.
	SuspendOnHITL bool

	// HITLStateDir overrides the state directory used when SuspendOnHITL is
	// true. When empty, falls back to gate.StateDir if HITL is a *hitl.Gate.
	HITLStateDir string

	// HITLDeadline optionally bounds how long a suspended HITL request remains
	// valid before timing out on resume. Zero means no deadline.
	HITLDeadline time.Duration

	// ApprovedTriggers carries trigger keys already approved on resume from a
	// suspended session so the resumed subtask proceeds past the approved gate.
	ApprovedTriggers []string

	// SynthesisOnly skips planning and subtask dispatch and runs only final
	// synthesis over PriorOutcomes (used by crash recovery when all subtasks
	// completed before synthesis failed).
	SynthesisOnly bool

	// NodeCacheTTL, when > 0, enables content-addressed DAG/subtask output
	// caching in SQLite node_cache keyed by SHA256(prompt, git_head_or_tree,
	// worker, gate). Zero disables caching.
	NodeCacheTTL time.Duration

	// MCPConfigPath is an absolute path to a synthesized `.mcp.json`-style
	// file describing the MCP servers attached to the active profile.
	// Engine.ApplyMCPBridge populates it after probing succeeds; the
	// supervisor forwards it onto every provider RunOptions so providers
	// with CapMCP can wire their CLI to the same servers uta probed.
	// Empty when the active profile declared no MCP servers or every
	// probe failed.
	MCPConfigPath string

	// Isolation gives subtasks private workspaces instead of the shared
	// Workdir. The zero value keeps the shared directory. Set from
	// --isolate or defaults.isolation in uta.yaml.
	Isolation Isolation

	// GateGuard, when set, watches the files that make up a subtask's
	// checks while its producer retries after a failed gate. A retry that
	// weakens them (deletes or skips a test, adds a lint suppression, edits
	// the CI configuration) is undone where possible and does not count as
	// a pass. Nil switches the guard off.
	GateGuard *verifyguard.Rules

	// PlannerScout grants RolePlanner read-only repository exploration tools
	// (read_file, list_dir, search_files, glob) before emitting the DAG plan.
	PlannerScout bool

	// AvailableSpecialists, when len >= 2, lets the AI Director planner route
	// individual subtasks across distinct available providers.
	AvailableSpecialists []WorkerSpecialist

	// ApprovePlan, when non-nil, gives the interactive AI Director Plan Studio
	// (or Web Control Plane) a two-phase steering checkpoint right after plan
	// proposal and before worker fan-out. Returning an error aborts the run.
	ApprovePlan func(ctx context.Context, plan Plan) (Plan, error)

	// EnablePeerMailbox, when true, starts an ephemeral loopback MCP server
	// (uta_board) for mid-turn peer messaging & atomic task claiming, merges
	// its config into worker RunOptions.MCPConfigPath, appends its allow
	// patterns when AllowedTools is non-empty, and prepends a peer hint block
	// to parallel workers' prompts. Defaults to false so unit test fixtures
	// remain deterministic.
	EnablePeerMailbox bool

	// Hooks optionally overrides Supervisor.Hooks / Deps.Hooks for this run.
	Hooks *hooks.Manager

	// GoalLoop configures evidence-enforced completion verification (`--goal-loop`).
	// When Enabled, Supervisor.Run evaluates EvaluateGoalStop before finalizing
	// and runs bounded revision turns until satisfied or MaxIterations reached.
	GoalLoop *GoalLoopPolicy

	// StatePatches carries operator-supplied counterfactual overrides applied
	// at run start to PriorOutcomes, PreSetSubtasks, and the session whiteboard.
	StatePatches *StatePatches

	// BreakpointGate, when non-nil, pauses execution right before any subtask
	// listed in PauseBefore so Web/CLI operators can inspect state, inject
	// counterfactual StatePatches, continue, or abort cleanly.
	BreakpointGate *BreakpointGate

	// PrivacyShield overrides the local privacy shield mode for this run
	// ("" inherits ~/.uta/privacy.yaml / .uta/privacy.yaml / UTA_PRIVACY_SHIELD;
	// explicit values: "off", "deterministic", or "hybrid").
	PrivacyShield string

	// PrivacyAutoDownload, when true in hybrid mode, allows downloading a
	// missing curated SHA-256-verified Hugging Face GGUF model automatically.
	PrivacyAutoDownload bool

	// PrivacyShieldInstance optionally supplies a pre-built *privacy.Shield
	// for this run (primarily for tests or custom local extractors). When set,
	// Supervisor.Run uses it directly without closing it (caller owns lifecycle).
	PrivacyShieldInstance *privacy.Shield

	// isolated marks a copy of the request whose Workdir is a subtask's
	// private workspace. Set by runInWorkspace, read by callProvider.
	isolated bool

	// resumeProviderSessionID, when non-empty, routes callProvider through
	// provider.Resumable.ResumeHeadless instead of RunHeadless so
	// Supervisor.Resume shares identical budget, usage, capability-gate,
	// HITL, DeniedTools, workdir-checkpoint, and transport-retry enforcement
	// with Supervisor.Run.
	resumeProviderSessionID string
}

// RunResult is what the supervisor returns once a run is done (success or not).
type RunResult struct {
	SessionID   string
	Status      string // "completed" | "failed" | "partial" | "cancelled"
	FinalAnswer string
	Subtasks    []store.Subtask
}

// sessionMeta is the JSON shape persisted into sessions.meta_json. Kept
// open-ended via the json tags' omitempty so future fields can be added
// without breaking existing readers. The "handoff_from" / "handoff_target"
// fields mirror the resumed_from convention used by ResumeRequest so a
// single meta reader can recognize both chain types.
type sessionMeta struct {
	HandoffFrom   string `json:"handoff_from,omitempty"`
	HandoffTarget string `json:"handoff_target,omitempty"`
	// ResumedFromSession links a resume-run re-entry back to the
	// crashed/cancelled session whose plan it continues.
	ResumedFromSession string `json:"resumed_from_session,omitempty"`
}

// Supervisor runs one orchestration at a time. Reuse the same instance across
// many runs — it carries no per-run state.
type Supervisor struct {
	deps Deps
	// FallbackRouter is an optional provider failover router consulted by
	// callProvider when failing over across providers on infrastructure errors.
	FallbackRouter *provider.FallbackRouter
	// Hooks is the optional universal runtime lifecycle hooks manager.
	Hooks *hooks.Manager
}

func New(deps Deps) *Supervisor {
	return &Supervisor{
		deps:           deps,
		FallbackRouter: deps.FallbackRouter,
		Hooks:          deps.Hooks,
	}
}

func (s *Supervisor) effectiveHooks(req RunRequest) *hooks.Manager {
	if req.Hooks != nil {
		return req.Hooks
	}
	if s != nil {
		if s.Hooks != nil {
			return s.Hooks
		}
		if s.deps.Hooks != nil {
			return s.deps.Hooks
		}
	}
	return nil
}

func (s *Supervisor) peerMailbox() *whiteboard.Mailbox {
	if s != nil && s.deps.Mailbox != nil {
		return s.deps.Mailbox
	}
	if s != nil {
		return whiteboard.NewMailbox(s.deps.Store)
	}
	return whiteboard.NewMailbox(nil)
}

type peerMailboxSession struct {
	srv     *PeerMailboxServer
	tmpDir  string
	mcpPath string
}

func (s *Supervisor) startPeerMailboxSession(ctx context.Context, sessionID string, req RunRequest) (*peerMailboxSession, error) {
	mb := s.peerMailbox()
	srv, err := StartPeerMailbox(ctx, mb, sessionID)
	if err != nil {
		return nil, err
	}
	tmpDir, err := os.MkdirTemp("", "uta-peer-mailbox-*")
	if err != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = srv.Close(closeCtx)
		cancel()
		return nil, err
	}
	mcpPath, err := srv.WriteMCPConfigFile(tmpDir, req.MCPConfigPath)
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = srv.Close(closeCtx)
		cancel()
		return nil, err
	}
	return &peerMailboxSession{
		srv:     srv,
		tmpDir:  tmpDir,
		mcpPath: mcpPath,
	}, nil
}

func (p *peerMailboxSession) Close() {
	if p == nil {
		return
	}
	if p.srv != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = p.srv.Close(closeCtx)
		cancel()
	}
	if p.tmpDir != "" {
		_ = os.RemoveAll(p.tmpDir)
	}
}

func (p *peerMailboxSession) applyToRequest(req *RunRequest) {
	if p == nil || req == nil {
		return
	}
	req.MCPConfigPath = p.mcpPath
	patterns := PeerMailboxAllowPatterns()
	req.PreApproveTools = appendUniqueStrings(req.PreApproveTools, patterns...)
	if len(req.AllowedTools) > 0 {
		req.AllowedTools = appendUniqueStrings(req.AllowedTools, patterns...)
	}
}

func appendUniqueStrings(base []string, extra ...string) []string {
	out := append([]string(nil), base...)
	seen := make(map[string]bool, len(out)+len(extra))
	for _, s := range out {
		seen[s] = true
	}
	for _, s := range extra {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func (s *Supervisor) applyWhiteboardPatchKV(sessionID string, kv map[string]string) {
	if len(kv) == 0 || s == nil {
		return
	}
	wb := s.deps.Whiteboard
	if wb == nil && s.deps.Store != nil && s.deps.Store.DB != nil {
		wb = whiteboard.New(s.deps.Store.DB)
	}
	if wb == nil {
		return
	}
	for _, k := range sortedMapKeys(kv) {
		val := strings.TrimSpace(kv[k])
		valJSON := val
		if !json.Valid([]byte(valJSON)) {
			b, err := json.Marshal(kv[k])
			if err != nil {
				continue
			}
			valJSON = string(b)
		}
		if _, err := wb.Set(whiteboard.Entry{
			Key:           k,
			ValueJSON:     valJSON,
			AuthorMode:    "state_patch",
			AuthorSession: sessionID,
			Ts:            time.Now().UTC(),
		}); err != nil {
			s.dbErr(sessionID, "", "whiteboard_state_patch", err)
		}
	}
}

func (s *Supervisor) newPerRunFallbackRouter(workers []string, env []string) *provider.FallbackRouter {
	if len(workers) == 0 {
		return nil
	}
	merged, _ := config.EffectiveFallbackConfig(config.FallbackConfig{}, env)
	return provider.NewFallbackRouter(provider.FallbackRouterConfig{
		Registry:     s.deps.Registry,
		DefaultChain: workers,
		Cooldown:     merged.Cooldown(),
		MaxCooldown:  merged.MaxCooldown(),
	})
}

func (s *Supervisor) effectiveFallbackRouter(ctx context.Context, req RunRequest) *provider.FallbackRouter {
	if r := FallbackRouterFromContext(ctx); r != nil {
		return r
	}
	if len(req.FallbackWorkers) > 0 {
		return s.newPerRunFallbackRouter(req.FallbackWorkers, req.Env)
	}
	if s != nil {
		if s.FallbackRouter != nil {
			return s.FallbackRouter
		}
		if s.deps.FallbackRouter != nil {
			return s.deps.FallbackRouter
		}
	}
	return nil
}

// budgetCtxKey is the context key that carries the per-run *budget.Budget
// from Supervisor.Run down into callProvider. We pin the budget to the run
// context (not to RunRequest) so concurrent subtask goroutines all read the
// same shared accumulator; the underlying Budget owns its own mutex.
type budgetCtxKey struct{}

func budgetFromContext(ctx context.Context) *budget.Budget {
	if ctx == nil {
		return nil
	}
	if b, ok := ctx.Value(budgetCtxKey{}).(*budget.Budget); ok {
		return b
	}
	return nil
}

// withBudget returns a derived context that carries the supplied Budget.
// Used internally by Supervisor.Run to fan the budget out to every
// provider-call goroutine.
func withBudget(ctx context.Context, b *budget.Budget) context.Context {
	return context.WithValue(ctx, budgetCtxKey{}, b)
}

// runCancelKey is the context key that carries the per-run cancel-cause
// hook. publishProviderEvent uses this to abort the run when a HITL
// approval is denied; callProvider uses it on the budget-threshold path
// for the same reason. Pinning the cancel to the context lets HITL
// integration stay invisible to the subtask + DAG strategy code paths.
type runCancelKey struct{}

// hitlStateKey carries the per-run *hitlState. We pin it to the context
// (rather than rebuilding one per callProvider invocation) so the
// budget-threshold one-shot atomic is shared across every concurrent
// subtask: the first subtask to cross the threshold consults the human,
// and the rest see the flag already set and skip the prompt.
type hitlStateKey struct{}

func hitlStateFromContext(ctx context.Context) *hitlState {
	if ctx == nil {
		return nil
	}
	if h, ok := ctx.Value(hitlStateKey{}).(*hitlState); ok {
		return h
	}
	return nil
}

func withHitlState(ctx context.Context, h *hitlState) context.Context {
	return context.WithValue(ctx, hitlStateKey{}, h)
}

// roleCtxKey carries the provider.Role of the call being made. Planner,
// synthesis and judge paths wrap their context with withRole so callProvider
// can stamp RunOptions.Role; anything that does not is a worker call.
type roleCtxKey struct{}

func withRole(ctx context.Context, r provider.Role) context.Context {
	return context.WithValue(ctx, roleCtxKey{}, r)
}

type privacyShieldCtxKey struct{}

func withPrivacyShield(ctx context.Context, sh *privacy.Shield) context.Context {
	if sh == nil {
		return ctx
	}
	return context.WithValue(ctx, privacyShieldCtxKey{}, sh)
}

func privacyShieldFromContext(ctx context.Context) *privacy.Shield {
	if ctx == nil {
		return nil
	}
	if sh, ok := ctx.Value(privacyShieldCtxKey{}).(*privacy.Shield); ok {
		return sh
	}
	return nil
}

func isPrivacyFailClosedErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, privacy.ErrPrivacyCLIUnsupported) || errors.Is(err, privacy.ErrLocalExtractorUnavailable)
}

func privacyFailClosedFromErrOrContext(err error, ctx context.Context) error {
	if isPrivacyFailClosedErr(err) {
		return err
	}
	if ctx != nil {
		if cause := context.Cause(ctx); isPrivacyFailClosedErr(cause) {
			return cause
		}
	}
	return nil
}

type unavailableLocalExtractor struct {
	reason string
}

func (u unavailableLocalExtractor) ExtractSpans(_ context.Context, _ string) ([]privacy.Span, error) {
	return nil, fmt.Errorf("%w: %s", privacy.ErrLocalExtractorUnavailable, u.reason)
}

func envLookupLast(env []string, key string) (string, bool) {
	var val string
	found := false
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && k == key {
			val = v
			found = true
		}
	}
	return val, found
}

func withEnvOverride(env []string, kv string) []string {
	key, _, ok := strings.Cut(kv, "=")
	if !ok {
		return append(append([]string(nil), env...), kv)
	}
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, entry := range env {
		k, _, hasEq := strings.Cut(entry, "=")
		if hasEq && k == key {
			if !replaced {
				out = append(out, kv)
				replaced = true
			}
			continue
		}
		out = append(out, entry)
	}
	if !replaced {
		out = append(out, kv)
	}
	return out
}

func stripOpenAIEndpointSuffix(endpoint string) string {
	s := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	s = strings.TrimSuffix(s, "/chat/completions")
	s = strings.TrimSuffix(s, "/v1")
	return strings.TrimRight(s, "/")
}

func privacyEndpointReachable(ctx context.Context, endpoint string) bool {
	target := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if target == "" {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, target, nil)
	if err != nil {
		return false
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	return true
}

func setupSessionPrivacyShield(ctx context.Context, sessionID string, req RunRequest) (*privacy.Shield, *privacy.ManagedLlamaServer, bool, error) {
	if req.PrivacyShieldInstance != nil {
		return req.PrivacyShieldInstance, nil, false, nil
	}

	utaHome, _ := envLookupLast(req.Env, "UTA_HOME")
	utaHome = strings.TrimSpace(utaHome)
	if utaHome == "" {
		if h, err := paths.Home(); err == nil {
			utaHome = h
		}
	}

	cfg, _, err := privacy.LoadConfig(req.Workdir, utaHome)
	if err != nil {
		return nil, nil, false, fmt.Errorf("load privacy config: %w", err)
	}
	if v, ok := envLookupLast(req.Env, privacy.EnvPrivacyShield); ok && strings.TrimSpace(v) != "" {
		m, merr := privacy.ParseMode(v)
		if merr != nil {
			return nil, nil, false, fmt.Errorf("%s: %w", privacy.EnvPrivacyShield, merr)
		}
		cfg.Mode = m
	}
	if v, ok := envLookupLast(req.Env, privacy.EnvPrivacyModel); ok && strings.TrimSpace(v) != "" {
		cfg.ModelPreset = strings.TrimSpace(v)
	}
	if v, ok := envLookupLast(req.Env, privacy.EnvPrivacyEndpoint); ok && strings.TrimSpace(v) != "" {
		cfg.Endpoint = strings.TrimSpace(v)
	}
	if strings.TrimSpace(req.PrivacyShield) != "" {
		m, merr := privacy.ParseMode(req.PrivacyShield)
		if merr != nil {
			return nil, nil, false, merr
		}
		cfg.Mode = m
	}
	if err := cfg.NormalizeAndValidate(); err != nil {
		return nil, nil, false, fmt.Errorf("validate privacy config: %w", err)
	}
	if !cfg.Mode.Enabled() {
		return nil, nil, false, nil
	}

	if cfg.Mode == privacy.ModeDeterministic {
		sh, serr := privacy.NewShield(sessionID, cfg, nil)
		if serr != nil {
			return nil, nil, false, serr
		}
		return sh, nil, true, nil
	}

	// ModeHybrid: resolve a local OpenAI-compatible SLM extractor (explicit
	// cfg.Endpoint -> Ollama -> managed llama-server on cached verified GGUF,
	// optionally auto-downloading from Hugging Face Hub if requested).
	preset := cfg.EffectiveModelPreset()
	spec, hasCurated := privacy.LookupModel(preset)
	disableThinking := true
	if hasCurated {
		disableThinking = spec.DisableThinking
	}

	if ep := strings.TrimSpace(cfg.Endpoint); ep != "" {
		ollamaBase := stripOpenAIEndpointSuffix(ep)
		ollamaOK, ollamaModels := privacy.ProbeOllama(ctx, ollamaBase)
		if ollamaOK || privacyEndpointReachable(ctx, ep) {
			modelName := preset
			if ollamaOK {
				modelName = privacy.ResolveOllamaModelName(utaHome, preset, ollamaModels)
			}
			localExt := privacy.NewLocalSLMExtractor(privacy.LocalSLMOptions{
				Endpoint:        ep,
				Model:           modelName,
				DisableThinking: privacy.BoolPtr(disableThinking),
			})
			sh, serr := privacy.NewShield(sessionID, cfg, localExt)
			if serr != nil {
				return nil, nil, false, serr
			}
			return sh, nil, true, nil
		}
	}

	rt := privacy.DetectRuntimeStatus(ctx, utaHome, "")
	runtimePref := cfg.EffectiveRuntime()

	findVerifiedGGUF := func(installed []privacy.InstalledModel) (string, string) {
		for _, im := range installed {
			if strings.EqualFold(im.ID, preset) && im.Verified && strings.TrimSpace(im.Path) != "" {
				return im.Path, im.SHA256
			}
		}
		return "", ""
	}
	ollamaHasPreset := func(ollamaModels []string) (string, bool) {
		if len(ollamaModels) == 0 {
			return "", false
		}
		resolved := privacy.ResolveOllamaModelName(utaHome, preset, ollamaModels)
		lowRes := strings.ToLower(strings.TrimSpace(resolved))
		for _, avail := range ollamaModels {
			lowAvail := strings.ToLower(strings.TrimSpace(avail))
			if lowAvail == lowRes || lowAvail == lowRes+":latest" {
				return strings.TrimSpace(avail), true
			}
		}
		return "", false
	}

	var autoDownloadErr error
	ensureLocalGGUF := func() (string, string) {
		if p, sha := findVerifiedGGUF(rt.InstalledModels); p != "" {
			return p, sha
		}
		if !req.PrivacyAutoDownload || !hasCurated || utaHome == "" {
			return "", ""
		}
		dlRes, dlErr := privacy.NewHFDownloader().Download(ctx, spec, utaHome, nil)
		if dlErr != nil {
			autoDownloadErr = dlErr
			return "", ""
		}
		return dlRes.LocalPath, dlRes.SHA256
	}

	if (runtimePref == privacy.RuntimeAuto || runtimePref == privacy.RuntimeOllama) && rt.OllamaAvailable {
		if modelName, ok := ollamaHasPreset(rt.OllamaModels); ok {
			localExt := privacy.NewLocalSLMExtractor(privacy.LocalSLMOptions{
				Endpoint:        rt.OllamaURL + "/v1",
				Model:           modelName,
				DisableThinking: privacy.BoolPtr(disableThinking),
			})
			sh, serr := privacy.NewShield(sessionID, cfg, localExt)
			if serr != nil {
				return nil, nil, false, serr
			}
			return sh, nil, true, nil
		}
		if ggufPath, ggufSHA := ensureLocalGGUF(); ggufPath != "" {
			tagSpec := spec
			if !hasCurated {
				tagSpec = privacy.ModelSpec{ID: preset}
			}
			tag := privacy.OllamaModelTag(tagSpec)
			if ierr := privacy.ImportGGUFToOllama(ctx, rt.OllamaURL, tag, ggufPath, ggufSHA, disableThinking); ierr == nil {
				_ = privacy.UpdateManifestOllamaModel(utaHome, preset, tag)
				localExt := privacy.NewLocalSLMExtractor(privacy.LocalSLMOptions{
					Endpoint:        rt.OllamaURL + "/v1",
					Model:           tag,
					DisableThinking: privacy.BoolPtr(disableThinking),
				})
				sh, serr := privacy.NewShield(sessionID, cfg, localExt)
				if serr != nil {
					return nil, nil, false, serr
				}
				return sh, nil, true, nil
			}
		}
	}

	if (runtimePref == privacy.RuntimeAuto || runtimePref == privacy.RuntimeLlamaServer) && rt.LlamaServerFound {
		if ggufPath, _ := ensureLocalGGUF(); ggufPath != "" {
			srv, serr := privacy.StartLlamaServer(ctx, privacy.LlamaServerOptions{
				BinPath:   rt.LlamaServerPath,
				UTAHome:   utaHome,
				ModelPath: ggufPath,
				Offline:   true,
			})
			if serr == nil {
				localExt := privacy.NewLocalSLMExtractor(privacy.LocalSLMOptions{
					Endpoint:        srv.OpenAIEndpoint(),
					Model:           preset,
					DisableThinking: privacy.BoolPtr(disableThinking),
				})
				sh, shErr := privacy.NewShield(sessionID, cfg, localExt)
				if shErr != nil {
					_ = srv.Close()
					return nil, nil, false, shErr
				}
				return sh, srv, true, nil
			}
		}
	}

	if cfg.IsFailClosed() {
		if autoDownloadErr != nil {
			return nil, nil, false, fmt.Errorf(
				"%w: hybrid privacy shield could not download model %q (%v); run 'uta privacy setup' or pass '--privacy-shield deterministic'",
				privacy.ErrLocalExtractorUnavailable, preset, autoDownloadErr,
			)
		}
		return nil, nil, false, fmt.Errorf(
			"%w: hybrid privacy shield requires a reachable local SLM (Ollama or llama-server with a verified GGUF model for %q); run 'uta privacy setup' or pass '--privacy-shield deterministic'",
			privacy.ErrLocalExtractorUnavailable, preset,
		)
	}

	// Explicit fail-open: degrade to deterministic mode cleanly without blocking.
	sh, serr := privacy.NewShield(sessionID, cfg, unavailableLocalExtractor{reason: "no reachable local SLM runtime"})
	if serr != nil {
		return nil, nil, false, serr
	}
	return sh, nil, true, nil
}

func roleFromContext(ctx context.Context) provider.Role {
	if ctx == nil {
		return provider.RoleWorker
	}
	if r, ok := ctx.Value(roleCtxKey{}).(provider.Role); ok && r != "" {
		return r
	}
	return provider.RoleWorker
}

func runCancelFromContext(ctx context.Context) context.CancelCauseFunc {
	if ctx == nil {
		return nil
	}
	if c, ok := ctx.Value(runCancelKey{}).(context.CancelCauseFunc); ok {
		return c
	}
	return nil
}

func withRunCancel(ctx context.Context, c context.CancelCauseFunc) context.Context {
	return context.WithValue(ctx, runCancelKey{}, c)
}

// subtaskSpecIDKey carries the stable spec identifier (e.g. "s2",
// "iter:1:critic:c1", "iter:1:reviser") so HITL suspension can build a
// deterministic trigger key that survives resume.
type subtaskSpecIDKey struct{}

func withSubtaskSpecID(ctx context.Context, specID string) context.Context {
	return context.WithValue(ctx, subtaskSpecIDKey{}, specID)
}

func subtaskSpecIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if id, ok := ctx.Value(subtaskSpecIDKey{}).(string); ok {
		return id
	}
	return ""
}

// hitlState bundles the per-run HITL machinery: the configured approver,
// the parsed trigger gate (built from RunRequest.HITLTriggers using the
// capability-pattern grammar), and the one-shot "we already fired the
// budget threshold for this run" flag. Built once per Run; the same value
// is consulted by every event-drain goroutine and every callProvider
// budget check, so concurrent access goes through atomic/mutex fields.
type hitlState struct {
	approver       hitl.Approver
	triggers       *capability.Gate
	severity       string
	tokenThreshold int   // percent of MaxTokens; 0 disables
	maxTokens      int64 // copied so the threshold check is lockless
	budgetFired    atomic.Bool

	// Zero-process durable suspension state (active when suspendOnHITL is true).
	suspendOnHITL      bool
	stateDir           string
	kind               string        // "dag" | "reflector"
	deadline           time.Duration // optional deadline for suspended HITL request
	approved           map[string]bool
	mu                 sync.Mutex
	suspended          *ErrRunSuspended
	suspendedTrigger   string
	suspendedSubtaskID string
	suspendedSpecID    string
}

func (h *hitlState) enabled() bool {
	if h == nil {
		return false
	}
	return h.approver != nil || (h.suspendOnHITL && strings.TrimSpace(h.stateDir) != "")
}

func (h *hitlState) shouldSuspend() bool {
	if h == nil || !h.suspendOnHITL || strings.TrimSpace(h.stateDir) == "" {
		return false
	}
	if h.approver == nil {
		return true
	}
	_, isGate := h.approver.(*hitl.Gate)
	return isGate
}

func (h *hitlState) isApproved(triggerKey string) bool {
	if h == nil || triggerKey == "" {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.approved[triggerKey]
}

func (h *hitlState) suspendedErr() *ErrRunSuspended {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.suspended
}

func (h *hitlState) suspendedMeta() (triggerKey, subtaskID, specID string) {
	if h == nil {
		return "", "", ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.suspendedTrigger, h.suspendedSubtaskID, h.suspendedSpecID
}

func (h *hitlState) toolTriggersEnabled() bool {
	return h.enabled() && h.triggers != nil && !h.triggers.Empty()
}

func (h *hitlState) budgetThresholdEnabled() bool {
	return h.enabled() && h.tokenThreshold > 0 && h.maxTokens > 0
}

func resolveHITLStateDir(explicit string, approver hitl.Approver) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	if g, ok := approver.(*hitl.Gate); ok && g != nil {
		return strings.TrimSpace(g.StateDir)
	}
	return ""
}

func approvedTriggerSet(list []string) map[string]bool {
	if len(list) == 0 {
		return nil
	}
	m := make(map[string]bool, len(list))
	for _, k := range list {
		if k = strings.TrimSpace(k); k != "" {
			m[k] = true
		}
	}
	return m
}

func hitlTriggerKey(specID, action, pattern string) string {
	return strings.TrimSpace(specID) + "|" + strings.TrimSpace(action) + "|" + strings.TrimSpace(pattern)
}

func suspendedFromErrOrContext(err error, ctx context.Context) *ErrRunSuspended {
	var susp *ErrRunSuspended
	if err != nil && errors.As(err, &susp) {
		return susp
	}
	if ctx != nil {
		if cause := context.Cause(ctx); cause != nil && errors.As(cause, &susp) {
			return susp
		}
		if h := hitlStateFromContext(ctx); h != nil {
			if hs := h.suspendedErr(); hs != nil {
				return hs
			}
		}
	}
	return nil
}

// validateRunRequest performs all pre-flight checks on a RunRequest before
// any database session is created. Centralizing them here prevents "zombie"
// sessions that get persisted and immediately fail because of a configuration
// error that could have been caught up front — most notably a pre-set
// subtask whose Worker override refers to a provider that isn't in the
// registry (which runFanout/runDAG would otherwise silently paper over by
// falling back to the default worker).
func (s *Supervisor) validateRunRequest(req RunRequest) error {
	if strings.TrimSpace(req.Goal) == "" {
		return errors.New("goal is empty")
	}
	if req.WorkerName == "" {
		return errors.New("worker is required")
	}
	if _, ok := s.deps.Registry.Get(req.WorkerName); !ok {
		return fmt.Errorf("worker %q not registered", req.WorkerName)
	}
	plannerName := firstNonEmpty(req.PlannerName, req.WorkerName)
	if _, ok := s.deps.Registry.Get(plannerName); !ok {
		return fmt.Errorf("planner %q not registered", plannerName)
	}
	synthName := firstNonEmpty(req.SynthName, req.WorkerName)
	if _, ok := s.deps.Registry.Get(synthName); !ok {
		return fmt.Errorf("synthesizer %q not registered", synthName)
	}
	for i, spec := range req.PreSetSubtasks {
		if !validSubtaskIsolation(spec.Isolation) {
			return fmt.Errorf("pre-set subtask %d (%q): unknown isolation %q (expected %q or %q)", i, spec.ID, spec.Isolation, IsolationNone, IsolationWorktree)
		}
		if spec.Worker == "" {
			continue
		}
		if _, ok := s.deps.Registry.Get(spec.Worker); !ok {
			return fmt.Errorf("pre-set subtask %d (%q): worker %q not registered", i, spec.ID, spec.Worker)
		}
	}
	if err := req.Isolation.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(req.PrivacyShield) != "" {
		if _, err := privacy.ParseMode(req.PrivacyShield); err != nil {
			return err
		}
	}
	if req.StatePatches != nil && !req.StatePatches.IsEmpty() {
		if err := req.StatePatches.Validate(); err != nil {
			return err
		}
	}
	// Fail before a session exists when isolation was asked for on a
	// machine that cannot provide it.
	if req.Isolation.Enabled() || isolationNeeded(req, Plan{Subtasks: req.PreSetSubtasks}) {
		if err := workspace.CheckGit(context.Background()); err != nil {
			return err
		}
	}
	return nil
}

// Run executes the request end-to-end and persists everything to SQLite.
func (s *Supervisor) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	if err := s.validateRunRequest(req); err != nil {
		return RunResult{}, err
	}
	plannerName := firstNonEmpty(req.PlannerName, req.WorkerName)
	planner, _ := s.deps.Registry.Get(plannerName)
	synthName := firstNonEmpty(req.SynthName, req.WorkerName)
	synth, _ := s.deps.Registry.Get(synthName)

	if req.MaxParallel <= 0 {
		req.MaxParallel = 4
	}
	if req.SubtaskTimeout <= 0 {
		req.SubtaskTimeout = 10 * time.Minute
	}
	if req.RunTimeout <= 0 {
		req.RunTimeout = 30 * time.Minute
	}
	if req.MaxSubtasks <= 0 {
		req.MaxSubtasks = 8
	}

	ctx, cancel := context.WithTimeout(ctx, req.RunTimeout)
	defer cancel()

	// Wrap with a cancel-cause hook so deep call sites (event-drain
	// goroutines, budget-threshold checks) can abort the run with a
	// specific sentinel error (ErrHITLDenied today; future hooks can
	// reuse the same channel).
	hitlCtx, hitlCancel := context.WithCancelCause(ctx)
	defer hitlCancel(nil)
	ctx = withRunCancel(hitlCtx, hitlCancel)

	// Per-run resource budget: any of the three caps non-zero installs a
	// shared accumulator on the run context. callProvider pre-flights each
	// call against the cumulative total, charges the call's reported usage
	// back to the budget, and aborts the run with ErrBudgetExceeded when a
	// cap is reached. The budget is intentionally separate from the
	// wall-clock guard below — both can be active.
	runBudget := &budget.Budget{
		MaxTokens:        req.MaxTokens,
		MaxUSDCents:      req.MaxUSDCents,
		PerCallMaxTokens: req.PerCallMaxTokens,
	}
	ctx = withBudget(ctx, runBudget)
	if len(req.FallbackWorkers) > 0 {
		ctx = WithFallbackRouter(ctx, s.newPerRunFallbackRouter(req.FallbackWorkers, req.Env))
	}

	// Per-run HITL state: trigger gate built from profile patterns +
	// shared one-shot atomic for the budget-threshold prompt. Stored on
	// the context (rather than re-derived per callProvider invocation)
	// so concurrent subtasks observe the same "we already asked the
	// human" flag.
	hitlStateDir := resolveHITLStateDir(req.HITLStateDir, req.HITL)
	var resumedApprovedActionID string
	if req.ResumedFromSession != "" && s.deps.Store != nil {
		dec, derr := resolveSuspendedHITLDecision(s.deps.Store, hitlStateDir, req.ResumedFromSession)
		if derr != nil {
			return RunResult{}, fmt.Errorf("resolve suspended run %s: %w", req.ResumedFromSession, derr)
		}
		switch dec.kind {
		case suspendedDecisionPending:
			var dl time.Time
			if dec.row.DeadlineAt != nil {
				dl = *dec.row.DeadlineAt
			}
			return RunResult{SessionID: req.ResumedFromSession, Status: "awaiting_signature"}, &ErrRunSuspended{
				SessionID: req.ResumedFromSession,
				ActionID:  dec.row.ActionID,
				Kind:      dec.row.Kind,
				Deadline:  dl,
				Reason:    "still awaiting human approval",
			}
		case suspendedDecisionDenied:
			s.emit(req.ResumedFromSession, "", trajectory.HITLDenied, map[string]any{
				"action_id": dec.row.ActionID,
				"approver":  "async",
				"reason":    dec.reason,
			})
			return s.terminateHITLDenied(req.ResumedFromSession, fmt.Errorf("%s: %w", dec.reason, ErrHITLDenied))
		case suspendedDecisionExpired:
			s.emit(req.ResumedFromSession, "", trajectory.HITLDenied, map[string]any{
				"action_id": dec.row.ActionID,
				"approver":  "async",
				"reason":    dec.reason,
			})
			return s.terminateHITLDenied(req.ResumedFromSession, fmt.Errorf("%s: %w: %w", dec.reason, ErrHITLDeadlineExpired, ErrHITLDenied))
		case suspendedDecisionApproved:
			resumedApprovedActionID = dec.row.ActionID
			if dec.triggerKey != "" {
				req.ApprovedTriggers = append(append([]string(nil), req.ApprovedTriggers...), dec.triggerKey)
			}
		}
	}

	runHITL := &hitlState{
		approver:       req.HITL,
		triggers:       capability.NewGate(nil, req.HITLTriggers),
		severity:       req.HITLSeverity,
		tokenThreshold: req.HITLTokenThreshold,
		maxTokens:      req.MaxTokens,
		suspendOnHITL:  req.SuspendOnHITL,
		stateDir:       hitlStateDir,
		kind:           "dag",
		deadline:       req.HITLDeadline,
		approved:       approvedTriggerSet(req.ApprovedTriggers),
	}
	ctx = withHitlState(ctx, runHITL)

	synthesisOnly := req.SynthesisOnly
	if synthesisOnly && len(req.PriorOutcomes) == 0 {
		return RunResult{}, errors.New("synthesis-only resume requires at least one prior outcome")
	}

	sessionID := uuid.NewString()

	// Session-scoped Local Privacy Shield: resolve config, optional local SLM
	// runtime (Ollama / llama-server / auto-download), and fail closed before
	// creating a session if hybrid mode is unreachable.
	sessionShield, llamaSrv, ownsShield, privErr := setupSessionPrivacyShield(ctx, sessionID, req)
	if privErr != nil {
		return RunResult{}, privErr
	}
	if llamaSrv != nil {
		defer func() { _ = llamaSrv.Close() }()
	}
	if ownsShield && sessionShield != nil {
		defer func() { _ = sessionShield.Close() }()
	}
	if sessionShield != nil {
		ctx = withPrivacyShield(ctx, sessionShield)
	}

	now := time.Now()
	metaJSON := ""
	if req.HandoffFrom != "" || req.ResumedFromSession != "" {
		mb, _ := json.Marshal(sessionMeta{
			HandoffFrom:        req.HandoffFrom,
			HandoffTarget:      req.HandoffTargetMode,
			ResumedFromSession: req.ResumedFromSession,
		})
		metaJSON = string(mb)
	}
	if err := s.deps.Store.CreateSession(store.Session{
		ID:           sessionID,
		Goal:         req.Goal,
		Worker:       req.WorkerName,
		Planner:      plannerName,
		Status:       "running",
		CreatedAt:    now,
		WorkflowPath: req.WorkflowPath,
		MetaJSON:     metaJSON,
		ModeName:     req.ModeName,
		Surface:      req.Surface,
	}); err != nil {
		return RunResult{}, fmt.Errorf("create session: %w", err)
	}

	// Emit zero-leak privacy audit summary (category counts ONLY, never raw
	// values) on session exit — registered after sessionShield.Close() so LIFO
	// defer order captures counts before vault zeroization.
	if sessionShield != nil {
		defer func() {
			summary := sessionShield.AuditSummary()
			counts := summary.CategoryCounts
			if counts == nil {
				counts = map[string]int{}
			}
			s.emit(sessionID, "", trajectory.SubtaskStdout, map[string]any{
				"type":            "privacy_audit_summary",
				"mode":            string(sessionShield.Config().Mode),
				"total_vaulted":   summary.TotalVaulted,
				"total_one_way":   summary.TotalOneWay,
				"category_counts": counts,
			})
		}()
	}

	// Hard wall-clock budget: when the workflow specifies budget.max_wall_seconds,
	// a timer cancels the run context once the budget elapses. This is a
	// safety ceiling distinct from RunTimeout — it can be shorter (e.g.
	// 30m RunTimeout, 10m budget) to bound resource use independent of
	// the per-call timeout.
	if req.MaxWallSeconds > 0 {
		budgetDuration := time.Duration(req.MaxWallSeconds) * time.Second
		timer := time.AfterFunc(budgetDuration, func() {
			s.emit(sessionID, "", trajectory.SentinelAlert, map[string]any{
				"rule":           "budget_exhausted",
				"severity":       "critical",
				"message":        fmt.Sprintf("wall-clock budget of %ds exceeded — cancelling run", req.MaxWallSeconds),
				"budget_seconds": req.MaxWallSeconds,
			})
			cancel()
		})
		defer timer.Stop()
	}

	goalPayload := map[string]any{
		"goal": req.Goal, "worker": req.WorkerName, "planner": plannerName, "synth": synthName,
		"max_parallel": req.MaxParallel, "strategy": pickStrategy(req.Strategy, Plan{Subtasks: req.PreSetSubtasks}),
	}
	if req.Isolation.Enabled() {
		goalPayload["isolation"] = req.Isolation.Mode
	}
	if sessionShield != nil {
		goalPayload["privacy_shield"] = string(sessionShield.Config().Mode)
	}
	if req.HandoffFrom != "" {
		goalPayload["handoff_from"] = req.HandoffFrom
		if req.HandoffTargetMode != "" {
			goalPayload["handoff_target_mode"] = req.HandoffTargetMode
		}
	}
	s.emit(sessionID, "", trajectory.GoalReceived, goalPayload)
	if resumedApprovedActionID != "" {
		s.emit(sessionID, "", trajectory.HITLApproved, map[string]any{
			"action_id":      resumedApprovedActionID,
			"approver":       "async",
			"recovered":      true,
			"recovered_from": req.ResumedFromSession,
		})
	}

	// Counterfactual state_patches: apply overrides to PriorOutcomes,
	// PreSetSubtasks, and session whiteboard before planning/dispatch.
	if req.StatePatches != nil && !req.StatePatches.IsEmpty() {
		var blobPut BlobPutFunc
		if s.deps.Blobs != nil {
			blobPut = s.deps.Blobs.Put
		}
		if len(req.StatePatches.SubtaskOutputs) > 0 {
			patchedOutcomes, _, perr := req.StatePatches.ApplyToOutcomeSlice(req.PriorOutcomes, blobPut)
			if perr != nil {
				s.emit(sessionID, "", trajectory.RunFailed, map[string]any{"reason": perr.Error()})
				s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, "failed", ""))
				return RunResult{SessionID: sessionID, Status: "failed"}, perr
			}
			req.PriorOutcomes = patchedOutcomes
		}
		if len(req.StatePatches.SubtaskPrompts) > 0 && len(req.PreSetSubtasks) > 0 {
			req.PreSetSubtasks = req.StatePatches.ApplyToSubtasks(req.PreSetSubtasks)
		}
		if len(req.StatePatches.WhiteboardKV) > 0 {
			s.applyWhiteboardPatchKV(sessionID, req.StatePatches.WhiteboardKV)
		}
	}

	// Universal lifecycle hook: SessionStart (nil-safe when Hooks == nil).
	hookMgr := s.effectiveHooks(req)
	if hookMgr != nil {
		startRes := hookMgr.Fire(ctx, hooks.EventSessionStart, hooks.HookPayload{
			Event:     hooks.EventSessionStart,
			SessionID: sessionID,
			Workdir:   req.Workdir,
			Metadata: map[string]any{
				"goal":     req.Goal,
				"worker":   req.WorkerName,
				"planner":  plannerName,
				"mode":     req.ModeName,
				"strategy": pickStrategy(req.Strategy, Plan{Subtasks: req.PreSetSubtasks}),
			},
		})
		if startRes.Decision == hooks.DecisionDeny {
			reason := firstNonEmpty(strings.TrimSpace(startRes.Reason), "denied by SessionStart hook")
			s.emit(sessionID, "", trajectory.RunFailed, map[string]any{"reason": reason})
			s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, "failed", ""))
			return RunResult{SessionID: sessionID, Status: "failed"}, fmt.Errorf("session_start hook denied: %s", reason)
		}
	}

	// Snapshot verifyguard baseline before work begins when GoalLoop is active.
	var goalGuard *verifyguard.Guard
	if req.GoalLoop != nil && req.GoalLoop.Enabled && req.GateGuard != nil && strings.TrimSpace(req.Workdir) != "" {
		g := verifyguard.New(req.GateGuard, req.Workdir)
		if serr := g.Snapshot(); serr == nil {
			goalGuard = g
		}
	}

	var (
		plan      Plan
		outcomes  []SubtaskOutcome
		anyFailed bool
		abortedFF bool
		stratErr  error
	)

	if synthesisOnly {
		// Crash recovery after all subtasks completed: skip planning, isolation,
		// and subtask execution and go directly to final synthesis over PriorOutcomes.
		outcomes = append([]SubtaskOutcome(nil), req.PriorOutcomes...)
	} else {
		// ----- Planning -----
		planFell := false
		if len(req.PreSetSubtasks) > 0 {
			plan = Plan{Subtasks: req.PreSetSubtasks}
			source := "workflow-yaml"
			if len(req.PreSetSubtasks) == 1 && req.PreSetSubtasks[0].ID == "direct" && req.SkipSynthesis {
				source = "direct"
				// Direct-mode workers bypass runPlanner, so inject institutional
				// memory and inter-agent whiteboard context directly into the turn.
				var directCtx string
				if mem := s.relevantMemoryBlock(sessionID, req.Goal, req.MemoryTopK); mem != "" {
					directCtx += mem
				}
				if wb := s.whiteboardBlock(sessionID); wb != "" {
					directCtx += wb
				}
				if directCtx != "" {
					cloned := append([]SubtaskSpec(nil), plan.Subtasks...)
					cloned[0].Prompt = directCtx + cloned[0].Prompt
					plan.Subtasks = cloned
				}
			}
			if req.ApprovePlan != nil {
				approved, aerr := req.ApprovePlan(ctx, plan)
				if aerr != nil {
					s.emit(sessionID, "", trajectory.RunCancelled, map[string]any{"reason": aerr.Error()})
					s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, "cancelled", ""))
					return RunResult{SessionID: sessionID, Status: "cancelled"}, aerr
				}
				plan = approved
			}
			s.emit(sessionID, "", trajectory.PlanProposed, map[string]any{
				"subtasks": plan.Subtasks,
				"source":   source,
			})
		} else {
			var planErr error
			plan, planErr = s.runPlanner(withSubtaskSpecID(ctx, "planner"), sessionID, planner, req)
			if planErr != nil {
				if susp := suspendedFromErrOrContext(planErr, ctx); susp != nil {
					return s.terminateRunSuspended(sessionID, req, susp, runHITL)
				}
				// Budget exhaustion is not a "the planner refused, fall back to
				// the goal" situation — the run has hit its hard ceiling, so we
				// surface it as a terminal failure instead of synthesizing more
				// requests we know will be rejected by CheckPreCall.
				if errors.Is(planErr, budget.ErrBudgetExceeded) {
					return s.terminateBudgetExhausted(sessionID, planErr)
				}
				if errors.Is(planErr, ErrHITLDenied) || errors.Is(context.Cause(ctx), ErrHITLDenied) {
					return s.terminateHITLDenied(sessionID, planErr)
				}
				if pErr := privacyFailClosedFromErrOrContext(planErr, ctx); pErr != nil {
					return s.terminatePrivacyFailed(sessionID, pErr)
				}
				s.emit(sessionID, "", trajectory.PlanFallback, map[string]any{"error": planErr.Error()})
				plan = FallbackPlan(req.Goal)
				planFell = true
			}
			if req.ApprovePlan != nil {
				approved, aerr := req.ApprovePlan(ctx, plan)
				if aerr != nil {
					s.emit(sessionID, "", trajectory.RunCancelled, map[string]any{"reason": aerr.Error()})
					s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, "cancelled", ""))
					return RunResult{SessionID: sessionID, Status: "cancelled"}, aerr
				}
				plan = approved
			}
			s.emit(sessionID, "", trajectory.PlanProposed, map[string]any{
				"subtasks":      plan.Subtasks,
				"used_fallback": planFell,
			})
		}

		// Apply any remaining counterfactual SubtaskPrompts patches to the
		// resolved plan (including dynamically planned subtasks).
		if req.StatePatches != nil && len(req.StatePatches.SubtaskPrompts) > 0 && len(plan.Subtasks) > 0 {
			plan.Subtasks = req.StatePatches.ApplyToSubtasks(plan.Subtasks)
		}

		// ----- Workspace isolation -----
		// Opened once the plan is known: a run whose subtasks all share the
		// working directory never touches git.
		if isolationNeeded(req, plan) {
			iso, isoErr := s.openIsolation(ctx, sessionID, req)
			if isoErr != nil {
				s.emit(sessionID, "", trajectory.RunFailed, map[string]any{"reason": isoErr.Error()})
				s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, "failed", ""))
				return RunResult{SessionID: sessionID, Status: "failed"}, isoErr
			}
			defer iso.mgr.Close()
			ctx = withIsolation(ctx, iso)
		}

		// ----- Strategy dispatch -----
		strategy := pickStrategy(req.Strategy, plan)
		if strategy == "fanout" && req.Strategy == "" && req.BreakpointGate != nil {
			strategy = "dag"
		}
		switch strategy {
		case "dag":
			outcomes, anyFailed, abortedFF, stratErr = s.runDAG(ctx, sessionID, plan, req)
		case "race":
			outcomes, anyFailed, abortedFF, stratErr = s.runRace(ctx, sessionID, plan, req)
		default:
			outcomes, anyFailed, abortedFF, stratErr = s.runFanout(ctx, sessionID, plan, req)
		}

		if susp := suspendedFromErrOrContext(stratErr, ctx); susp != nil {
			return s.terminateRunSuspended(sessionID, req, susp, runHITL)
		}

		if stratErr != nil {
			if errors.Is(stratErr, budget.ErrBudgetExceeded) {
				return s.terminateBudgetExhausted(sessionID, stratErr)
			}
			if errors.Is(stratErr, ErrHITLDenied) || errors.Is(context.Cause(ctx), ErrHITLDenied) {
				return s.terminateHITLDenied(sessionID, stratErr)
			}
			if pErr := privacyFailClosedFromErrOrContext(stratErr, ctx); pErr != nil {
				return s.terminatePrivacyFailed(sessionID, pErr)
			}
			if errors.Is(stratErr, ErrBreakpointAborted) {
				s.emit(sessionID, "", trajectory.RunCancelled, map[string]any{"reason": stratErr.Error()})
				s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, "cancelled", ""))
				subs, listErr := s.deps.Store.SubtaskListBySession(sessionID, 0, 0)
				s.dbErr(sessionID, "", "subtask_list", listErr)
				return RunResult{SessionID: sessionID, Status: "cancelled", Subtasks: subs}, stratErr
			}
			s.emit(sessionID, "", trajectory.RunFailed, map[string]any{"reason": stratErr.Error()})
			s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, "failed", ""))
			subs, listErr := s.deps.Store.SubtaskListBySession(sessionID, 0, 0)
			s.dbErr(sessionID, "", "subtask_list", listErr)
			return RunResult{SessionID: sessionID, Status: "failed", Subtasks: subs}, stratErr
		}

		// Post-dispatch budget check: when subtasks were dispatched and one
		// (or several) tripped the cap, the strategy layer surfaces each one
		// as a failed outcome but does not propagate the sentinel. Examine the
		// budget directly — if any cumulative cap has been reached, terminate
		// the run with budget_exhausted status rather than letting it degrade
		// into a partial/completed result that hides the resource breach.
		if be := runBudget.CheckPreCall(); be != nil {
			return s.terminateBudgetExhausted(sessionID, be)
		}

		// Post-dispatch HITL check: a denied tool-call prompt cancels the
		// run via the context's cancel-cause hook. Detect it before the
		// generic cancellation branch below so the session is marked
		// "hitl_denied" rather than "cancelled".
		if cause := context.Cause(ctx); cause != nil && errors.Is(cause, ErrHITLDenied) {
			return s.terminateHITLDenied(sessionID, cause)
		}
		if pErr := privacyFailClosedFromErrOrContext(nil, ctx); pErr != nil {
			return s.terminatePrivacyFailed(sessionID, pErr)
		}

		// Cancellation detection: distinguish user/timeout cancel from clean finish.
		if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(ctxErr, context.DeadlineExceeded) && !req.FailFast {
			s.emit(sessionID, "", trajectory.RunCancelled, map[string]any{"reason": ctxErr.Error()})
			s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, "cancelled", ""))
			return RunResult{SessionID: sessionID, Status: "cancelled"}, ctxErr
		}

		if anyFailed && (req.FailFast || abortedFF) {
			s.emit(sessionID, "", trajectory.RunFailed, map[string]any{"reason": "fail-fast: a subtask failed"})
			s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, "failed", ""))
			subs, listErr := s.deps.Store.SubtaskListBySession(sessionID, 0, 0)
			s.dbErr(sessionID, "", "subtask_list", listErr)
			return RunResult{SessionID: sessionID, Status: "failed", Subtasks: subs}, errors.New("a subtask failed (fail-fast)")
		}

		// Prepend recovered prior outcomes (resume-run path) so synthesis —
		// and the joined fallback — see the whole original plan's results,
		// not just the re-run remainder.
		if len(req.PriorOutcomes) > 0 {
			outcomes = append(append([]SubtaskOutcome(nil), req.PriorOutcomes...), outcomes...)
		}
	}

	// ----- Synthesis -----
	finalText := ""
	finalRef := ""
	if req.SkipSynthesis {
		finalText = joinOutcomes(outcomes)
		ref, _ := s.deps.Blobs.Put([]byte(finalText), "txt")
		finalRef = ref
		s.emit(sessionID, "", trajectory.SynthesisCompleted, map[string]any{"mode": "skip", "chars": len(finalText)})
	} else {
		outcomes = s.compactOutcomes(ctx, sessionID, synth, outcomes, req)
		s.emit(sessionID, "", trajectory.SynthesisStarted, map[string]any{"synth": synthName})
		synthPrompt := RenderSynthPrompt(req.Goal, outcomes)
		synthCtx, synthCancel := context.WithTimeout(withSubtaskSpecID(withRole(ctx, provider.RoleSynthesis), "synthesis"), req.SubtaskTimeout)
		final, synthErr := s.callProvider(synthCtx, sessionID, "", synth, synthPrompt, req)
		synthCancel()
		if susp := suspendedFromErrOrContext(synthErr, ctx); susp != nil {
			return s.terminateRunSuspended(sessionID, req, susp, runHITL)
		}
		if synthErr == nil {
			finalText = final.FinalText
			ref, _ := s.deps.Blobs.Put([]byte(finalText), "txt")
			finalRef = ref
			s.emit(sessionID, "", trajectory.SynthesisCompleted, map[string]any{"chars": len(finalText)})
		} else if errors.Is(synthErr, budget.ErrBudgetExceeded) {
			return s.terminateBudgetExhausted(sessionID, synthErr)
		} else if errors.Is(synthErr, ErrHITLDenied) || errors.Is(context.Cause(ctx), ErrHITLDenied) {
			cause := synthErr
			if c := context.Cause(ctx); c != nil && errors.Is(c, ErrHITLDenied) {
				cause = c
			}
			return s.terminateHITLDenied(sessionID, cause)
		} else if pErr := privacyFailClosedFromErrOrContext(synthErr, ctx); pErr != nil {
			return s.terminatePrivacyFailed(sessionID, pErr)
		} else {
			finalText = joinOutcomes(outcomes)
			ref, _ := s.deps.Blobs.Put([]byte(finalText), "txt")
			finalRef = ref
			s.emit(sessionID, "", trajectory.SynthesisCompleted, map[string]any{"error": synthErr.Error(), "fallback": "joined"})
		}
	}

	// Universal Stop hooks & --goal-loop evidence gate: evaluate before
	// finalizing and run bounded revision turns until allowed or MaxIterations.
	if hookMgr != nil || (req.GoalLoop != nil && req.GoalLoop.Enabled) {
		var stopErr error
		finalText, finalRef, anyFailed, stopErr = s.runStopAndGoalLoop(ctx, sessionID, req, hookMgr, goalGuard, finalText, finalRef, anyFailed, len(plan.Subtasks))
		if stopErr != nil {
			if susp := suspendedFromErrOrContext(stopErr, ctx); susp != nil {
				return s.terminateRunSuspended(sessionID, req, susp, runHITL)
			}
			if errors.Is(stopErr, budget.ErrBudgetExceeded) {
				return s.terminateBudgetExhausted(sessionID, stopErr)
			}
			if errors.Is(stopErr, ErrHITLDenied) || errors.Is(context.Cause(ctx), ErrHITLDenied) {
				return s.terminateHITLDenied(sessionID, stopErr)
			}
		}
	}

	status := "completed"
	if anyFailed {
		status = "partial"
	}
	s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, status, finalRef))
	s.emit(sessionID, "", trajectory.RunCompleted, map[string]any{"status": status, "subtasks": len(plan.Subtasks)})

	subs, listErr := s.deps.Store.SubtaskListBySession(sessionID, 0, 0)
	s.dbErr(sessionID, "", "subtask_list", listErr)
	result := RunResult{SessionID: sessionID, Status: status, FinalAnswer: finalText, Subtasks: subs}
	if req.MemoryConsolidate {
		s.consolidateRunOutcome(sessionID, req, &result)
	}
	return result, nil
}

// runStopAndGoalLoop evaluates EventStop hooks and (when enabled) GoalLoopPolicy
// via EvaluateGoalStop before finalizing Supervisor.Run. Whenever Continue is
// requested and iter < maxIter, it runs a bounded revision turn with the
// concrete FeedbackPrompt and re-evaluates until allowed or MaxIterations.
func (s *Supervisor) runStopAndGoalLoop(
	ctx context.Context,
	sessionID string,
	req RunRequest,
	hookMgr *hooks.Manager,
	goalGuard *verifyguard.Guard,
	finalText, finalRef string,
	anyFailed bool,
	baseOrd int,
) (string, string, bool, error) {
	maxIter := DefaultGoalLoopMaxIterations
	if req.GoalLoop != nil && req.GoalLoop.Enabled {
		maxIter = req.GoalLoop.EffectiveMaxIterations()
	}

	workerProv, _ := s.deps.Registry.Get(req.WorkerName)
	for iter := 1; ; iter++ {
		if ctx.Err() != nil {
			return finalText, finalRef, anyFailed, ctx.Err()
		}

		needContinue := false
		var feedbackParts []string
		goalLoopHandledByHook := false

		if hookMgr != nil {
			stopRes := hookMgr.Fire(ctx, hooks.EventStop, hooks.HookPayload{
				Event:     hooks.EventStop,
				SessionID: sessionID,
				Workdir:   req.Workdir,
				Summary:   finalText,
				Iteration: iter,
				Metadata: map[string]any{
					"goal":       req.Goal,
					"any_failed": anyFailed,
				},
			})
			for _, o := range stopRes.Outcomes {
				if o.EvaluatorName == "goal-loop" {
					goalLoopHandledByHook = true
					break
				}
			}
			if stopRes.Decision == hooks.DecisionContinue && iter < maxIter {
				needContinue = true
				if r := strings.TrimSpace(stopRes.Reason); r != "" {
					feedbackParts = append(feedbackParts, r)
				}
			}
		}

		if req.GoalLoop != nil && req.GoalLoop.Enabled && !goalLoopHandledByHook {
			verdict := EvaluateGoalStop(ctx, GoalStopInput{
				Goal:            req.Goal,
				SessionID:       sessionID,
				Workdir:         req.Workdir,
				Env:             req.Env,
				Iteration:       iter,
				EvidenceSummary: finalText,
				VerifyGuard:     goalGuard,
				Policy:          *req.GoalLoop,
			})
			s.emit(sessionID, "", trajectory.SubtaskStdout, map[string]any{
				"type":                   "goal_loop",
				"iteration":              verdict.Iteration,
				"max_iterations":         verdict.MaxIterations,
				"complete":               verdict.Complete,
				"continue":               verdict.Continue,
				"max_iterations_reached": verdict.MaxIterationsReached,
				"verify_ran":             verdict.VerifyRan,
				"verify_passed":          verdict.VerifyPassed,
				"stop_reason":            verdict.StopReason,
			})
			if verdict.Continue {
				needContinue = true
				if fb := strings.TrimSpace(verdict.FeedbackPrompt); fb != "" {
					feedbackParts = append(feedbackParts, fb)
				}
			} else if verdict.Complete {
				anyFailed = false
			} else if verdict.MaxIterationsReached {
				anyFailed = true
			}
		}

		if !needContinue || iter >= maxIter || workerProv == nil {
			return finalText, finalRef, anyFailed, nil
		}

		feedback := strings.Join(feedbackParts, "\n\n")
		if strings.TrimSpace(feedback) == "" {
			feedback = "Completion was blocked by a Stop hook. Fix the remaining issues and provide an updated summary."
		}
		revPrompt := fmt.Sprintf(
			"Your previous attempt to complete the goal was not accepted.\n\nOriginal goal:\n%s\n\nPrevious summary:\n%s\n\nRequired fixes:\n%s\n\nApply the required fixes now and return an updated, concrete completion summary.",
			req.Goal, Truncate(finalText, 4000), feedback,
		)

		revSpec := SubtaskSpec{
			ID:     fmt.Sprintf("goal-loop-rev-%d", iter),
			Title:  fmt.Sprintf("Goal-loop revision %d", iter),
			Prompt: revPrompt,
			Worker: req.WorkerName,
		}
		revSubID := uuid.NewString()
		var promptRef string
		if s.deps.Blobs != nil {
			promptRef, _ = s.deps.Blobs.Put([]byte(revPrompt), "txt")
		}
		s.dbErr(sessionID, revSubID, "create_subtask", s.deps.Store.CreateSubtask(store.Subtask{
			ID: revSubID, SessionID: sessionID, Ord: baseOrd + iter - 1, SpecID: revSpec.ID,
			Title: revSpec.Title, PromptRef: promptRef, Worker: req.WorkerName, Status: "pending",
		}))

		revReq := req
		revReq.Isolation = Isolation{}
		revReq.EnablePeerMailbox = false
		revReq.BreakpointGate = nil
		revOutcome := s.runSubtask(ctx, sessionID, revSubID, revSpec, workerProv, req.WorkerName, revReq)
		if susp := suspendedFromErrOrContext(nil, ctx); susp != nil {
			return finalText, finalRef, anyFailed, susp
		}
		if runBudget := budgetFromContext(ctx); runBudget != nil {
			if be := runBudget.CheckPreCall(); be != nil {
				return finalText, finalRef, anyFailed, be
			}
		}
		if cause := context.Cause(ctx); cause != nil && errors.Is(cause, ErrHITLDenied) {
			return finalText, finalRef, anyFailed, cause
		}
		if !revOutcome.Failed && strings.TrimSpace(revOutcome.Result) != "" {
			finalText = revOutcome.Result
			if s.deps.Blobs != nil {
				if ref, perr := s.deps.Blobs.Put([]byte(finalText), "txt"); perr == nil {
					finalRef = ref
				}
			}
		} else if revOutcome.Failed {
			anyFailed = true
		}
	}
}

// runPlanner calls the planner and parses its output into a Plan.
func (s *Supervisor) runPlanner(ctx context.Context, sessionID string, planner provider.AgentProvider, req RunRequest) (Plan, error) {
	repoMap := BuildRepoMap(req.Workdir, 100)
	prompt := RenderDirectorPlannerPrompt(req.Goal, req.MaxSubtasks, req.Strategy, repoMap, req.AvailableSpecialists)
	prompt = prependPlannerVibeBlock(prompt, req.Vibe)
	if mem := s.relevantMemoryBlock(sessionID, req.Goal, req.MemoryTopK); mem != "" {
		prompt = mem + prompt
	}
	if wb := s.whiteboardBlock(sessionID); wb != "" {
		prompt = wb + prompt
	}
	s.emit(sessionID, "", trajectory.PlanRequested, map[string]any{"planner": planner.Name(), "chars": len(prompt)})

	plannerReq := req
	if req.PlannerScout {
		upper := strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(planner.Name()))
		plannerReq.Env = append(append([]string(nil), req.Env...), "UTA_"+upper+"_PLANNER_TOOLS=1")
	}

	plannerCtx, cancel := context.WithTimeout(withRole(ctx, provider.RolePlanner), req.SubtaskTimeout)
	defer cancel()

	result, err := s.callProvider(plannerCtx, sessionID, "", planner, prompt, plannerReq)
	if err != nil {
		return Plan{}, err
	}
	plan, err := ParsePlan(result.FinalText)
	if err != nil {
		return Plan{}, err
	}
	allowedSpecialists := map[string]bool{}
	for _, sp := range req.AvailableSpecialists {
		allowedSpecialists[sp.Name] = true
	}
	for i := range plan.Subtasks {
		w := strings.TrimSpace(plan.Subtasks[i].Worker)
		if w == "" {
			continue
		}
		if len(allowedSpecialists) > 0 && !allowedSpecialists[w] {
			plan.Subtasks[i].Worker = ""
			continue
		}
		if _, ok := s.deps.Registry.Get(w); !ok {
			plan.Subtasks[i].Worker = ""
		}
	}
	return plan, nil
}

// runSubtask runs one subtask and returns its SubtaskOutcome. It records all
// trajectory events and updates the subtask row.
func (s *Supervisor) runSubtask(ctx context.Context, sessionID, subtaskID string, spec SubtaskSpec, prov provider.AgentProvider, workerName string, req RunRequest) SubtaskOutcome {
	startedAt := time.Now()
	if prov == nil {
		// Defensive: the dispatcher (runFanout/runDAG) couldn't resolve a
		// provider for this subtask. Fail the subtask explicitly rather
		// than panicking on prov.RunHeadless().
		errMsg := fmt.Sprintf("worker %q not registered", workerName)
		s.emit(sessionID, subtaskID, trajectory.SubtaskFailed, map[string]any{
			"spec_id": spec.ID, "error": errMsg, "kind": "config",
		})
		s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
			ID:          subtaskID,
			Status:      "failed",
			StartedAt:   &startedAt,
			CompletedAt: &startedAt,
			Error:       errMsg,
			ErrorKind:   "config",
		}))
		return SubtaskOutcome{
			ID:     spec.ID,
			Title:  spec.Title,
			Worker: workerName,
			Result: "subtask failed (config): " + errMsg,
			Failed: true,
		}
	}
	s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
		ID:        subtaskID,
		Status:    "running",
		StartedAt: &startedAt,
	}))
	s.emit(sessionID, subtaskID, trajectory.SubtaskStarted, map[string]any{
		"spec_id": spec.ID, "title": spec.Title, "worker": workerName,
	})

	renderedPrompt := appendVibePrompt(spec.Prompt, req.Vibe)
	var cacheKey string
	if req.NodeCacheTTL > 0 {
		cacheKey = ComputeNodeCacheKey(ctx, req.Workdir, renderedPrompt, workerName, spec.Gate)
		if cachedText, blobRef, hit := s.lookupNodeCache(cacheKey); hit {
			completedAt := time.Now()
			s.emit(sessionID, subtaskID, trajectory.SubtaskCompleted, map[string]any{
				"spec_id": spec.ID, "chars": len(cachedText), "result_ref": blobRef,
				"cache_hit": true, "cache_key": cacheKey,
			})
			s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
				ID: subtaskID, Status: "completed", StartedAt: &startedAt, CompletedAt: &completedAt,
				ResultText: Truncate(cachedText, 8000),
				MetaJSON:   subtaskFullMeta(spec, 0, 0, 0, 0, blobRef),
			}))
			return SubtaskOutcome{ID: spec.ID, Title: spec.Title, Worker: workerName, Result: cachedText}
		}
	}

	result, err := s.runInWorkspace(ctx, sessionID, subtaskID, spec, req, func(wreq RunRequest, note string) (provider.RunResult, error) {
		subCtx, cancel := context.WithTimeout(withSubtaskSpecID(ctx, spec.ID), subtaskTimeout(spec, wreq))
		defer cancel()
		return s.callProvider(subCtx, sessionID, subtaskID, prov, appendVibePrompt(spec.Prompt, wreq.Vibe)+note, wreq)
	})
	completedAt := time.Now()

	rawRef := ""
	if len(result.RawOutput) > 0 {
		if ref, perr := s.deps.Blobs.Put(result.RawOutput, providerBlobExt(workerName)); perr == nil {
			rawRef = ref
		}
	}

	if err != nil {
		if susp := suspendedFromErrOrContext(err, ctx); susp != nil {
			s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
				ID:                subtaskID,
				ProviderSessionID: result.SessionID,
				Status:            "awaiting_signature",
				StartedAt:         &startedAt,
				CompletedAt:       &completedAt,
				ResultText:        Truncate(result.FinalText, 8000),
				RawOutputRef:      rawRef,
				Error:             susp.Error(),
				ErrorKind:         "suspended",
			}))
			return SubtaskOutcome{
				ID:     spec.ID,
				Title:  spec.Title,
				Worker: workerName,
				Result: susp.Error(),
			}
		}
		kind := classifyError(err, ctx)
		s.emit(sessionID, subtaskID, trajectory.SubtaskFailed, map[string]any{
			"spec_id": spec.ID, "error": err.Error(), "kind": kind,
		})
		s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
			ID:                subtaskID,
			ProviderSessionID: result.SessionID,
			Status:            "failed",
			StartedAt:         &startedAt,
			CompletedAt:       &completedAt,
			ResultText:        Truncate(result.FinalText, 8000),
			RawOutputRef:      rawRef,
			Error:             err.Error(),
			ErrorKind:         kind,
		}))
		outcome := SubtaskOutcome{
			ID:     spec.ID,
			Title:  spec.Title,
			Worker: workerName,
			Result: fmt.Sprintf("subtask failed (%s): %v", kind, err),
			Failed: true,
		}
		s.fireTaskCompletedHook(ctx, sessionID, subtaskID, spec, workerName, req, outcome)
		return outcome
	}

	resultRef := ""
	if s.deps.Blobs != nil && (result.FinalText != "" || req.NodeCacheTTL > 0) {
		if ref, perr := s.deps.Blobs.Put([]byte(result.FinalText), "txt"); perr == nil {
			resultRef = ref
		}
	}
	if req.NodeCacheTTL > 0 && cacheKey != "" && resultRef != "" {
		s.storeNodeCache(cacheKey, resultRef, workerName, "", req.NodeCacheTTL)
	}
	completed := map[string]any{
		"spec_id": spec.ID, "chars": len(result.FinalText), "provider_session_id": result.SessionID,
		"tokens_in": result.TokensIn, "tokens_out": result.TokensOut, "usd_cents": result.ApproxUSDCents,
		"exact_usd": result.ExactUSD,
	}
	if resultRef != "" {
		completed["result_ref"] = resultRef
	}
	if result.Sandbox != "" {
		// How the provider's CLI ran, for the record (docs/sandbox.md).
		completed["sandbox"] = result.Sandbox
	}
	s.emit(sessionID, subtaskID, trajectory.SubtaskCompleted, completed)
	s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
		ID:                subtaskID,
		ProviderSessionID: result.SessionID,
		Status:            "completed",
		StartedAt:         &startedAt,
		CompletedAt:       &completedAt,
		ResultText:        Truncate(result.FinalText, 8000),
		RawOutputRef:      rawRef,
		MetaJSON:          subtaskFullMeta(spec, result.TokensIn, result.TokensOut, result.ApproxUSDCents, result.ExactUSD, resultRef),
	}))
	outcome := SubtaskOutcome{
		ID:     spec.ID,
		Title:  spec.Title,
		Worker: workerName,
		Result: result.FinalText,
	}
	s.fireTaskCompletedHook(ctx, sessionID, subtaskID, spec, workerName, req, outcome)
	return outcome
}

func (s *Supervisor) fireTaskCompletedHook(ctx context.Context, sessionID, subtaskID string, spec SubtaskSpec, workerName string, req RunRequest, outcome SubtaskOutcome) {
	hookMgr := s.effectiveHooks(req)
	if hookMgr == nil {
		return
	}
	_ = hookMgr.Fire(ctx, hooks.EventTaskCompleted, hooks.HookPayload{
		Event:     hooks.EventTaskCompleted,
		SessionID: sessionID,
		SubtaskID: subtaskID,
		Workdir:   req.Workdir,
		Result:    outcome.Result,
		IsError:   outcome.Failed,
		Summary:   Truncate(outcome.Result, 4000),
		Metadata: map[string]any{
			"spec_id": spec.ID,
			"title":   spec.Title,
			"worker":  workerName,
			"failed":  outcome.Failed,
			"skipped": outcome.Skipped,
		},
	})
}

func subtaskSpecMeta(spec SubtaskSpec) string {
	meta := map[string]any{}
	if len(spec.Needs) > 0 {
		meta["needs"] = spec.Needs
	}
	if len(spec.FilesTouched) > 0 {
		meta["files_touched"] = spec.FilesTouched
	}
	if spec.Gate != nil {
		meta["gate"] = spec.Gate
	}
	if spec.Isolation != "" {
		meta["isolation"] = spec.Isolation
	}
	if spec.Timeout > 0 {
		meta["timeout_ns"] = int64(spec.Timeout)
	}
	if len(meta) == 0 {
		return "{}"
	}
	b, err := json.Marshal(meta)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func subtaskFullMeta(spec SubtaskSpec, tokensIn, tokensOut, usdCents int64, exactUSD float64, resultRef string) string {
	meta := map[string]any{
		"tokens_in":  tokensIn,
		"tokens_out": tokensOut,
		"usd_cents":  usdCents,
	}
	if exactUSD > 0 {
		meta["usd"] = exactUSD
	}
	if resultRef != "" {
		meta["result_ref"] = resultRef
	}
	if len(spec.Needs) > 0 {
		meta["needs"] = spec.Needs
	}
	if len(spec.FilesTouched) > 0 {
		meta["files_touched"] = spec.FilesTouched
	}
	if spec.Gate != nil {
		meta["gate"] = spec.Gate
	}
	if spec.Isolation != "" {
		meta["isolation"] = spec.Isolation
	}
	if spec.Timeout > 0 {
		meta["timeout_ns"] = int64(spec.Timeout)
	}
	b, err := json.Marshal(meta)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// subtaskUsageMeta encodes per-call usage into the subtask meta_json so
// post-hoc analysis (`uta perf --cost`, `uta dash` cost panes) can
// aggregate it without re-reading provider raw output. Zero-valued
// counts still get persisted so a downstream count-distinct query can
// tell "we recorded zero" apart from "we never recorded."
func subtaskUsageMeta(tokensIn, tokensOut, usdCents int64) string {
	meta := map[string]any{
		"tokens_in":  tokensIn,
		"tokens_out": tokensOut,
		"usd_cents":  usdCents,
	}
	b, err := json.Marshal(meta)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// callProvider runs a provider with optional ordered failover (when a
// FallbackRouter or RunRequest.FallbackWorkers is configured) and retries on
// ErrTransport when running against a single provider without a fallback chain.
// The retry budget comes from req.TransportMaxRetries (default 1, preserving
// original behavior); the value is also propagated onto RunOptions so
// providers can observe it if they choose to. Retries use exponential backoff
// (transportBackoff) so a rate-limited or flapping upstream gets progressively
// more breathing room. While the call is in flight, an internal goroutine
// drains the provider's event channel into uta's trajectory bus, tagging each
// event with the current session_id / subtask_id.
func (s *Supervisor) callProvider(ctx context.Context, sessionID, subtaskID string, prov provider.AgentProvider, prompt string, req RunRequest) (provider.RunResult, error) {
	runBudget := budgetFromContext(ctx)
	if err := runBudget.CheckPreCall(); err != nil {
		s.emitBudgetExhausted(sessionID, subtaskID, runBudget, err)
		return provider.RunResult{}, err
	}
	maxRetries := req.TransportMaxRetries
	if maxRetries <= 0 {
		maxRetries = 1
	}
	opts := provider.RunOptions{
		Workdir:         req.Workdir,
		Env:             req.Env,
		Timeout:         req.SubtaskTimeout,
		PreApproveTools: req.PreApproveTools,
		AllowedTools:    req.AllowedTools,
		DeniedTools:     req.DeniedTools,
		MaxRetries:      maxRetries,
		MCPConfigPath:   req.MCPConfigPath,
		Role:            roleFromContext(ctx),
		ToolGate:        WrapToolGateWithHooks(req.ToolGate, s.effectiveHooks(req), sessionID, subtaskID, req.Workdir, req.isolated),
	}
	gate := capability.NewGate(req.AllowedTools, req.DeniedTools)
	hState := hitlStateFromContext(ctx)
	if hState == nil {
		// Defensive fallback for callers that don't go through Supervisor.Run
		// (e.g. Supervisor.Resume) — keep the gate inert.
		hState = &hitlState{triggers: capability.NewGate(nil, nil)}
	}

	// Route through FallbackRouter when a fallback chain is configured and we
	// are not resuming a provider-specific session ID (sessions are not
	// portable across distinct backends).
	router := s.effectiveFallbackRouter(ctx, req)
	if router != nil && req.resumeProviderSessionID == "" && prov != nil && router.HasFallback(prov.Name()) {
		res, _, err := s.CallWithFallback(ctx, router, sessionID, subtaskID, prov, func(cctx context.Context, cand provider.AgentProvider) (provider.RunResult, error) {
			if preErr := runBudget.CheckPreCall(); preErr != nil {
				s.emitBudgetExhausted(sessionID, subtaskID, runBudget, preErr)
				return provider.RunResult{}, preErr
			}
			return s.callSingleProviderAttempt(cctx, sessionID, subtaskID, cand, prompt, req, opts, gate, hState, runBudget)
		})
		return res, err
	}

	for attempt := 0; attempt <= maxRetries; attempt++ {
		result, err := s.callSingleProviderAttempt(ctx, sessionID, subtaskID, prov, prompt, req, opts, gate, hState, runBudget)
		if err == nil {
			return result, nil
		}
		if susp := suspendedFromErrOrContext(err, ctx); susp != nil {
			return result, susp
		}
		if errors.Is(err, budget.ErrBudgetExceeded) || errors.Is(err, ErrHITLDenied) || isPrivacyFailClosedErr(err) {
			return result, err
		}
		if errors.Is(err, provider.ErrTransport) && attempt < maxRetries {
			delay := transportBackoff(attempt)
			s.emit(sessionID, subtaskID, trajectory.SubtaskStdout, map[string]any{
				"retry_after_transport_error": err.Error(),
				"retry_delay_ms":              delay.Milliseconds(),
				"retry_attempt":               attempt + 1,
			})
			select {
			case <-ctx.Done():
				return result, ctx.Err()
			case <-time.After(delay):
			}
			continue
		}
		return result, err
	}
	return provider.RunResult{}, errors.New("unreachable: retry loop exited without result")
}

func (s *Supervisor) callSingleProviderAttempt(
	ctx context.Context,
	sessionID, subtaskID string,
	prov provider.AgentProvider,
	prompt string,
	req RunRequest,
	opts provider.RunOptions,
	gate *capability.Gate,
	hState *hitlState,
	runBudget *budget.Budget,
) (provider.RunResult, error) {
	if s.deps.Usage != nil {
		if limitErr := s.deps.Usage.BeforeCall(ctx, prov.Name()); limitErr != nil {
			s.emit(sessionID, subtaskID, trajectory.BudgetExhausted, map[string]any{
				"scope":    "provider_limit",
				"provider": prov.Name(),
				"error":    limitErr.Error(),
			})
			return provider.RunResult{}, limitErr
		}
	}

	// Local Privacy Shield routing:
	//  - Built-in API providers receive opts.PrivacyShield for direct wire-boundary masking.
	//  - External CLI providers (claude, codex, gemini, agy) MUST pass API-key
	//    eligibility checks and run behind a loopback VendorProxy; OAuth/proprietary
	//    CLIs fail closed with ErrPrivacyCLIUnsupported so disk files never leak.
	if shield := privacyShieldFromContext(ctx); shield != nil {
		if isExternalCLIProvider(prov.Name()) {
			effectiveCLIEnv := append(os.Environ(), opts.Env...)
			spec, eligErr := privacy.CheckCLIProxyEligibility(prov.Name(), effectiveCLIEnv)
			if eligErr != nil {
				if cancelFn := runCancelFromContext(ctx); cancelFn != nil {
					cancelFn(eligErr)
				}
				return provider.RunResult{}, eligErr
			}
			proxy, proxyErr := privacy.StartVendorProxy(spec, shield)
			if proxyErr != nil {
				return provider.RunResult{}, fmt.Errorf("start privacy proxy for %s: %w", prov.Name(), proxyErr)
			}
			defer func() {
				closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = proxy.Close(closeCtx)
			}()
			opts.Env = withEnvOverride(opts.Env, proxy.EnvOverride())
		} else {
			opts.PrivacyShield = shield
		}
	}
	events := make(chan provider.Event, 64)
	drainDone := make(chan struct{})
	go func() {
		for ev := range events {
			s.publishProviderEvent(ctx, sessionID, subtaskID, ev, gate, hState)
		}
		close(drainDone)
	}()

	var beforeSnap workdirSnapshot
	if !req.isolated && req.Workdir != "" && req.ToolGate == nil || (!req.isolated && req.Workdir != "" && isExternalCLIProvider(prov.Name())) {
		beforeSnap = captureWorkdirSnapshot(req.Workdir)
	}

	var (
		result provider.RunResult
		err    error
	)
	if req.resumeProviderSessionID != "" {
		resumable, ok := prov.(provider.Resumable)
		if !ok {
			close(events)
			<-drainDone
			return provider.RunResult{}, fmt.Errorf("provider %q does not support resume", prov.Name())
		}
		result, err = resumable.ResumeHeadless(ctx, req.resumeProviderSessionID, prompt, opts, events)
	} else {
		result, err = prov.RunHeadless(ctx, prompt, opts, events)
	}
	close(events)
	<-drainDone
	if beforeSnap != nil {
		s.recordWorkdirDiffCheckpoints(sessionID, subtaskID, prov.Name(), req.Workdir, beforeSnap)
	}
	if s.deps.Usage != nil && (result.TokensIn > 0 || result.TokensOut > 0 || result.ApproxUSDCents > 0 || result.ExactUSD > 0) {
		s.deps.Usage.AfterCall(ctx, UsageRecord{
			Ts: time.Now(), Provider: prov.Name(), Role: opts.Role,
			SessionID: sessionID, SubtaskID: subtaskID,
			TokensIn: result.TokensIn, TokensOut: result.TokensOut,
			USDCents: result.ApproxUSDCents, USD: result.ExactUSD, Err: err,
		})
	}

	// Charge usage to the budget regardless of err — the provider may
	// have racked up tokens even on a partial failure. AddOutcome
	// returns the trip signals; we surface them as trajectory events
	// and (on cap-exceeded) replace the call's error with the budget
	// sentinel so the supervisor short-circuits the run.
	if runBudget != nil {
		warn, capErr := runBudget.AddOutcome(budget.Usage{
			TokensIn:       result.TokensIn,
			TokensOut:      result.TokensOut,
			ApproxUSDCents: result.ApproxUSDCents,
		})
		if warn != nil {
			s.emitBudgetWarning(sessionID, subtaskID, runBudget, warn)
		}
		if capErr != nil {
			s.emitBudgetExhausted(sessionID, subtaskID, runBudget, capErr)
			return result, capErr
		}
	}

	// HITL token-threshold check: one-shot per run. When cumulative
	// usage crosses the configured fraction of the budget we pause
	// and ask the human whether to keep spending. Denial cancels
	// the run with ErrHITLDenied; approval proceeds normally.
	if hState.budgetThresholdEnabled() && runBudget != nil && !hState.budgetFired.Load() {
		used := runBudget.TotalTokens()
		trip := hState.maxTokens * int64(hState.tokenThreshold) / 100
		if trip > 0 && used >= trip {
			if hState.budgetFired.CompareAndSwap(false, true) {
				if denyErr := s.askHITL(ctx, sessionID, subtaskID, hState, hitl.Request{
					SessionID:  sessionID,
					SubtaskID:  subtaskID,
					Action:     "budget_threshold",
					Severity:   hState.severity,
					PromptText: fmt.Sprintf("Token budget %d%% consumed (used=%d, cap=%d). Continue?", hState.tokenThreshold, used, hState.maxTokens),
					Detail: map[string]any{
						"used_tokens":    used,
						"max_tokens":     hState.maxTokens,
						"percent_of_cap": hState.tokenThreshold,
					},
				}); denyErr != nil {
					return result, denyErr
				}
			}
		}
	}

	if susp := suspendedFromErrOrContext(err, ctx); susp != nil {
		return result, susp
	}
	if isPrivacyFailClosedErr(err) {
		if cancelFn := runCancelFromContext(ctx); cancelFn != nil {
			cancelFn(err)
		}
		return result, err
	}
	if cause := context.Cause(ctx); cause != nil && errors.Is(cause, ErrHITLDenied) {
		return result, cause
	}
	return result, err
}

// terminateRunSuspended persists a durable DAGSuspendedState checkpoint into
// suspended_runs, closes the session row as "awaiting_signature", and returns
// *ErrRunSuspended so the process exits cleanly without holding a polling loop.
func (s *Supervisor) terminateRunSuspended(sessionID string, req RunRequest, susp *ErrRunSuspended, hState *hitlState) (RunResult, error) {
	trigKey, subID, specID := hState.suspendedMeta()
	now := time.Now().UTC()
	state := DAGSuspendedState{
		SessionID:          sessionID,
		ActionID:           susp.ActionID,
		TriggerKey:         trigKey,
		SubtaskID:          subID,
		SubtaskSpecID:      specID,
		Goal:               req.Goal,
		WorkerName:         req.WorkerName,
		PlannerName:        req.PlannerName,
		SynthName:          req.SynthName,
		Strategy:           req.Strategy,
		ModeName:           req.ModeName,
		Workdir:            req.Workdir,
		WorkflowPath:       req.WorkflowPath,
		SkipSynthesis:      req.SkipSynthesis,
		CompactOutputsOver: req.CompactOutputsOver,
		FailFast:           req.FailFast,
		MaxParallel:        req.MaxParallel,
		MaxSubtasks:        req.MaxSubtasks,
		PreApproveTools:    append([]string(nil), req.PreApproveTools...),
		AllowedTools:       append([]string(nil), req.AllowedTools...),
		DeniedTools:        append([]string(nil), req.DeniedTools...),
		HITLTriggers:       append([]string(nil), req.HITLTriggers...),
		HITLTokenThreshold: req.HITLTokenThreshold,
		HITLSeverity:       req.HITLSeverity,
		HITLStateDir:       resolveHITLStateDir(req.HITLStateDir, req.HITL),
		MaxTokens:          req.MaxTokens,
		PerCallMaxTokens:   req.PerCallMaxTokens,
		MaxUSDCents:        req.MaxUSDCents,
		ApprovedTriggers:   append([]string(nil), req.ApprovedTriggers...),
	}
	stateBytes, _ := json.Marshal(state)
	var deadlinePtr *time.Time
	if !susp.Deadline.IsZero() {
		dl := susp.Deadline.UTC()
		deadlinePtr = &dl
	}
	if s.deps.Store != nil {
		s.dbErr(sessionID, "", "save_suspended_run", s.deps.Store.SaveSuspendedRun(store.SuspendedRun{
			SessionID:  sessionID,
			Kind:       "dag",
			ActionID:   susp.ActionID,
			StateJSON:  string(stateBytes),
			DeadlineAt: deadlinePtr,
			CreatedAt:  now,
			UpdatedAt:  now,
		}))
		s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, "awaiting_signature", ""))
	}
	subs, listErr := s.deps.Store.SubtaskListBySession(sessionID, 0, 0)
	s.dbErr(sessionID, "", "subtask_list", listErr)
	return RunResult{SessionID: sessionID, Status: "awaiting_signature", Subtasks: subs}, susp
}

func (s *Supervisor) lookupNodeCache(cacheKey string) (string, string, bool) {
	if s.deps.Store == nil || s.deps.Blobs == nil || strings.TrimSpace(cacheKey) == "" {
		return "", "", false
	}
	entry, hit, err := s.deps.Store.GetNodeCache(cacheKey, time.Now().UTC())
	if err != nil || !hit {
		return "", "", false
	}
	text, berr := readPromptBlob(s.deps.Blobs, entry.OutputBlobID)
	if berr != nil {
		return "", "", false
	}
	return text, entry.OutputBlobID, true
}

func (s *Supervisor) storeNodeCache(cacheKey, blobRef, providerName, model string, ttl time.Duration) {
	if s.deps.Store == nil || strings.TrimSpace(cacheKey) == "" || strings.TrimSpace(blobRef) == "" || ttl <= 0 {
		return
	}
	now := time.Now().UTC()
	_ = s.deps.Store.PutNodeCache(store.NodeCacheEntry{
		CacheKey:     cacheKey,
		OutputBlobID: blobRef,
		Provider:     providerName,
		Model:        model,
		ExpiresAt:    now.Add(ttl),
		CreatedAt:    now,
	})
}

// terminateHITLDenied finalizes a run that was cancelled by a human
// denying a HITL approval prompt. The session row is marked
// "hitl_denied" (a distinct terminal state from "failed"/"cancelled" so
// dashboards can highlight it), a run_failed trajectory event captures
// the reason, and the error wrapped in ErrHITLDenied is returned verbatim
// so callers can errors.Is(err, ErrHITLDenied).
func (s *Supervisor) terminateHITLDenied(sessionID string, cause error) (RunResult, error) {
	reason := "human denied approval"
	if cause != nil {
		reason = cause.Error()
	}
	s.emit(sessionID, "", trajectory.RunFailed, map[string]any{
		"reason": "hitl denied",
		"error":  reason,
	})
	s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, "hitl_denied", ""))
	subs, listErr := s.deps.Store.SubtaskListBySession(sessionID, 0, 0)
	s.dbErr(sessionID, "", "subtask_list", listErr)
	if cause == nil {
		cause = ErrHITLDenied
	}
	return RunResult{SessionID: sessionID, Status: "hitl_denied", Subtasks: subs}, cause
}

// terminatePrivacyFailed finalizes a run that failed closed due to a privacy
// shield constraint (e.g., an unsupported OAuth external CLI or an unreachable
// local SLM extractor in hybrid fail-closed mode).
func (s *Supervisor) terminatePrivacyFailed(sessionID string, cause error) (RunResult, error) {
	reason := "privacy shield fail-closed"
	if cause != nil {
		reason = cause.Error()
	}
	s.emit(sessionID, "", trajectory.RunFailed, map[string]any{
		"reason": "privacy shield fail-closed",
		"error":  reason,
	})
	s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, "failed", ""))
	subs, listErr := s.deps.Store.SubtaskListBySession(sessionID, 0, 0)
	s.dbErr(sessionID, "", "subtask_list", listErr)
	return RunResult{SessionID: sessionID, Status: "failed", Subtasks: subs}, cause
}

// terminateBudgetExhausted finalizes a run that has hit a resource cap.
// The session row is marked with status="budget_exhausted" (a terminal
// state distinct from "failed" so dashboards can call it out separately),
// a run_failed trajectory event is emitted with the budget-specific
// reason, and the strategy error is returned verbatim so callers can
// errors.Is(err, budget.ErrBudgetExceeded). The caller must not have
// already marked the session.
func (s *Supervisor) terminateBudgetExhausted(sessionID string, cause error) (RunResult, error) {
	s.emit(sessionID, "", trajectory.RunFailed, map[string]any{
		"reason": "budget exhausted",
		"error":  cause.Error(),
	})
	s.dbErr(sessionID, "", "mark_session", s.deps.Store.MarkSession(sessionID, "budget_exhausted", ""))
	subs, listErr := s.deps.Store.SubtaskListBySession(sessionID, 0, 0)
	s.dbErr(sessionID, "", "subtask_list", listErr)
	return RunResult{SessionID: sessionID, Status: "budget_exhausted", Subtasks: subs}, cause
}

// emitBudgetWarning records a budget_warning trajectory event when the
// cumulative usage crosses 80% of a cap. Fired at most once per dimension
// per run by the underlying Budget.
func (s *Supervisor) emitBudgetWarning(sessionID, subtaskID string, b *budget.Budget, w *budget.WarnSignal) {
	if b == nil || w == nil {
		return
	}
	s.emit(sessionID, subtaskID, trajectory.BudgetWarning, map[string]any{
		"dimension":       w.Kind,
		"used":            w.Used,
		"cap":             w.Cap,
		"total_tokens":    b.TotalTokens(),
		"total_usd_cents": b.TotalUSDCents(),
		"percent_of_cap":  80,
		"message":         fmt.Sprintf("%s budget 80%% consumed (used=%d, cap=%d)", w.Kind, w.Used, w.Cap),
	})
}

// emitBudgetExhausted records a budget_exhausted trajectory event when a
// cap trips. Used both by the pre-call check (cumulative cap already past
// when the call would have started) and the post-call AddOutcome path
// (per-call or cumulative cap reached by this call's usage).
func (s *Supervisor) emitBudgetExhausted(sessionID, subtaskID string, b *budget.Budget, err error) {
	info, _ := budget.InfoFromError(err)
	payload := map[string]any{
		"dimension": info.Kind,
		"used":      info.Used,
		"cap":       info.Cap,
		"message":   err.Error(),
	}
	if b != nil {
		payload["total_tokens"] = b.TotalTokens()
		payload["total_usd_cents"] = b.TotalUSDCents()
	}
	s.emit(sessionID, subtaskID, trajectory.BudgetExhausted, payload)
}

func (s *Supervisor) publishProviderEvent(ctx context.Context, sessionID, subtaskID string, ev provider.Event, gate *capability.Gate, hState *hitlState) {
	// Capability gate: rewrite tool_call events that match a profile
	// deny-pattern (or miss a non-empty allow-list) into
	// capability_gate_denied trajectory events. The underlying provider
	// has typically already invoked the tool by the time we see this
	// event — v1's role is to record + surface the denial so the worker
	// can react (and the sentinel can fire on repeated probes).
	if ev.Kind == provider.EventToolCall && !gate.Empty() {
		toolName, input := capability.ExtractToolNameAndInput(ev.Payload)
		decision, matched := gate.Inspect(toolName, input)
		if decision == capability.Deny {
			reason := "tool call not on profile allow-list"
			if matched != "" {
				reason = "matched profile deny pattern: " + matched
			}
			payload := map[string]any{
				"tool":    toolName,
				"input":   json.RawMessage(input),
				"pattern": matched,
				"reason":  reason,
			}
			s.emit(sessionID, subtaskID, trajectory.CapabilityGateDenied, payload)
			return
		}
	}
	// HITL trigger gate: tool_call events whose name/args match a profile
	// hitl_trigger pattern (e.g. "Bash(* push *)") raise an approval
	// prompt. We treat the trigger gate as a *deny*-style allow-list
	// (capability.Gate with no allow patterns + the triggers as denies),
	// so a match means "ask the human." Approval forwards the event
	// normally; denial cancels the run via the per-run cancel hook.
	if ev.Kind == provider.EventToolCall && hState.toolTriggersEnabled() {
		toolName, input := capability.ExtractToolNameAndInput(ev.Payload)
		decision, matched := hState.triggers.Inspect(toolName, input)
		if decision == capability.Deny {
			if denyErr := s.askHITL(ctx, sessionID, subtaskID, hState, hitl.Request{
				SessionID:  sessionID,
				SubtaskID:  subtaskID,
				Action:     "tool_call",
				Severity:   hState.severity,
				PromptText: fmt.Sprintf("Tool %q matched HITL trigger %q. Approve?", toolName, matched),
				Detail: map[string]any{
					"tool":    toolName,
					"input":   json.RawMessage(input),
					"pattern": matched,
				},
			}); denyErr != nil {
				return // run cancellation handles the rest
			}
		}
	}
	kind := mapProviderEventKind(ev.Kind)
	if kind == "" {
		if ev.Kind == provider.EventSessionID && strings.Contains(string(ev.Payload), `"routing"`) {
			s.emit(sessionID, subtaskID, trajectory.SubtaskStdout, json.RawMessage(ev.Payload))
		}
		return
	}
	if ev.Kind == provider.EventToolCall {
		toolName, input := capability.ExtractToolNameAndInput(ev.Payload)
		s.observeWhiteboardToolCall(sessionID, subtaskID, toolName, input)
	}
	s.emit(sessionID, subtaskID, kind, json.RawMessage(ev.Payload))
}

// askHITL emits hitl_requested, invokes the configured Approver, and
// translates the decision into trajectory events (hitl_approved /
// hitl_denied). On denial it pulls the per-run cancel hook out of context
// and trips it with ErrHITLDenied so the supervisor's strategy and
// synthesis layers short-circuit. Returns nil on approval (the caller
// proceeds), or a non-nil error on denial / context cancellation so
// call sites that have a meaningful error-return path (callProvider)
// can surface it.
func (s *Supervisor) askHITL(ctx context.Context, sessionID, subtaskID string, hState *hitlState, r hitl.Request) error {
	if !hState.enabled() {
		return nil
	}
	pattern := ""
	if dm, ok := r.Detail.(map[string]any); ok {
		if pat, ok := dm["pattern"].(string); ok {
			pattern = pat
		}
	}
	specID := subtaskSpecIDFromContext(ctx)
	trigKey := hitlTriggerKey(specID, r.Action, pattern)
	if hState.isApproved(trigKey) {
		s.emit(sessionID, subtaskID, trajectory.HITLApproved, map[string]any{
			"approver":  "async",
			"action":    r.Action,
			"recovered": true,
		})
		return nil
	}

	if hState.shouldSuspend() {
		hState.mu.Lock()
		if hState.suspended != nil {
			existing := hState.suspended
			hState.mu.Unlock()
			return existing
		}
		actionID := uuid.NewString()
		now := time.Now().UTC()
		var (
			deadlineTime time.Time
			deadlineStr  string
		)
		if hState.deadline > 0 {
			deadlineTime = now.Add(hState.deadline)
			deadlineStr = deadlineTime.Format(time.RFC3339)
		}
		var detailRaw json.RawMessage
		if r.Detail != nil {
			if raw, merr := json.Marshal(r.Detail); merr == nil {
				detailRaw = raw
			}
		}
		pending := hitl.Pending{
			ActionID:    actionID,
			SessionID:   sessionID,
			SubtaskID:   subtaskID,
			Action:      r.Action,
			Severity:    r.Severity,
			Prompt:      r.PromptText,
			Detail:      detailRaw,
			RequestedAt: now.Format(time.RFC3339),
			Deadline:    deadlineStr,
			Options:     r.Options,
		}
		if werr := hitl.WritePending(hitl.SessionDir(hState.stateDir, sessionID), pending); werr != nil {
			hState.mu.Unlock()
			if cancelFn := runCancelFromContext(ctx); cancelFn != nil {
				cancelFn(werr)
			}
			return werr
		}
		kind := hState.kind
		if kind == "" {
			kind = "dag"
		}
		suspErr := &ErrRunSuspended{
			SessionID: sessionID,
			ActionID:  actionID,
			Kind:      kind,
			Deadline:  deadlineTime,
			Reason:    r.PromptText,
		}
		hState.suspended = suspErr
		hState.suspendedTrigger = trigKey
		hState.suspendedSubtaskID = subtaskID
		hState.suspendedSpecID = specID
		hState.mu.Unlock()

		evPayload := map[string]any{
			"action_id": actionID,
			"action":    r.Action,
			"severity":  r.Severity,
			"prompt":    r.PromptText,
			"detail":    r.Detail,
			"suspended": true,
		}
		if deadlineStr != "" {
			evPayload["deadline"] = deadlineStr
		}
		s.emit(sessionID, subtaskID, trajectory.HITLRequested, evPayload)
		if cancelFn := runCancelFromContext(ctx); cancelFn != nil {
			cancelFn(suspErr)
		}
		return suspErr
	}

	s.emit(sessionID, subtaskID, trajectory.HITLRequested, map[string]any{
		"action":   r.Action,
		"severity": r.Severity,
		"prompt":   r.PromptText,
		"detail":   r.Detail,
	})
	decision, err := hState.approver.Request(ctx, r)
	if err != nil && !decision.Approved {
		// Treat ctx.Err()-shaped failures as denial without an explicit
		// hitl_denied event — the supervisor will record the cancel
		// reason on its own.
		if cancelFn := runCancelFromContext(ctx); cancelFn != nil {
			cancelFn(fmt.Errorf("hitl approver error: %w", err))
		}
		return err
	}
	if decision.Approved {
		s.emit(sessionID, subtaskID, trajectory.HITLApproved, map[string]any{
			"action_id": decision.ActionID,
			"approver":  decision.Approver,
			"action":    r.Action,
		})
		return nil
	}
	s.emit(sessionID, subtaskID, trajectory.HITLDenied, map[string]any{
		"action_id": decision.ActionID,
		"approver":  decision.Approver,
		"action":    r.Action,
		"reason":    decision.Reason,
	})
	denyErr := fmt.Errorf("%s: %w", decision.Reason, ErrHITLDenied)
	if cancelFn := runCancelFromContext(ctx); cancelFn != nil {
		cancelFn(denyErr)
	}
	return denyErr
}

func mapProviderEventKind(k provider.EventKind) trajectory.Kind {
	switch k {
	case provider.EventAssistantText:
		return trajectory.SubtaskAssistantText
	case provider.EventToolCall:
		return trajectory.SubtaskToolCall
	case provider.EventToolResult:
		return trajectory.SubtaskToolResult
	case provider.EventStdoutChunk:
		return trajectory.SubtaskStdout
	case provider.EventError:
		return trajectory.SubtaskStdout
	case provider.EventSentinelAlert:
		return trajectory.SentinelAlert
	case provider.EventToolDenied:
		return trajectory.CapabilityGateDenied
	case provider.EventSessionID:
		// Persist routing/role proof when present (e.g. Nebius/OpenAI tier routing);
		// plain CLI session_id init events remain captured on subtasks.provider_session_id.
		return ""
	}
	return ""
}

// emit persists a trajectory event synchronously via the recorder and also
// publishes it on the bus for any optional live subscribers.
func (s *Supervisor) emit(sessionID, subtaskID string, kind trajectory.Kind, payload any) {
	var raw json.RawMessage
	switch v := payload.(type) {
	case nil:
		raw = json.RawMessage("{}")
	case json.RawMessage:
		raw = v
	case []byte:
		raw = json.RawMessage(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			b = []byte(`{"_marshal_error":true}`)
		}
		raw = json.RawMessage(b)
	}
	seq := s.deps.Recorder.AllocSeq(sessionID)
	ev := trajectory.Event{
		SessionID: sessionID,
		SubtaskID: subtaskID,
		Seq:       seq,
		Ts:        time.Now(),
		Kind:      kind,
		Payload:   raw,
	}
	s.deps.Recorder.PersistSync(ev)
	if s.deps.Bus != nil {
		s.deps.Bus.Publish(ev)
	}
}

// dbErr surfaces a non-fatal database error on the trajectory bus. These
// writes are best-effort — a locked or wedged DB shouldn't fail the run —
// but silently swallowing the error hides real corruption from operators.
func (s *Supervisor) dbErr(sessionID, subtaskID, op string, err error) {
	if err == nil {
		return
	}
	s.emit(sessionID, subtaskID, trajectory.SubtaskStdout, map[string]any{
		"db_error": err.Error(),
		"op":       op,
	})
}

// transportBackoff returns the delay to wait before the (attempt+1)-th retry
// of an ErrTransport failure. It doubles from a 1s base — 1s, 2s, 4s, 8s …
// capped at 30s — so a struggling upstream gets progressively more breathing
// room without making the run wait forever.
func transportBackoff(attempt int) time.Duration {
	const (
		base    = 1 * time.Second
		ceiling = 30 * time.Second
	)
	if attempt < 0 {
		attempt = 0
	}
	if attempt >= 30 {
		return ceiling
	}
	d := base << attempt
	if d <= 0 || d > ceiling {
		return ceiling
	}
	return d
}

// classifyError maps a callProvider error to a short telemetry tag stored
// on the subtask row and emitted in trajectory events. runCtx is the
// per-run context — when non-nil and itself past its deadline, a
// context.DeadlineExceeded from the call is attributed to the run-wide
// timeout ("run_timeout") rather than the per-subtask one ("timeout").
// provider.ErrTimeout always maps to "timeout" because the provider
// reports it from its own SubtaskTimeout, never from the run context.
func classifyError(err error, runCtx context.Context) string {
	switch {
	case errors.Is(err, provider.ErrAuth):
		return "auth"
	case errors.Is(err, provider.ErrQuota):
		return "quota"
	case errors.Is(err, provider.ErrTimeout):
		return "timeout"
	case errors.Is(err, provider.ErrTransport):
		return "transport"
	case errors.Is(err, provider.ErrWorkerFailed):
		return "worker"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		if runCtx != nil && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return "run_timeout"
		}
		return "timeout"
	case errors.Is(err, errRaceLost):
		return "cancelled"
	case errors.Is(err, ErrWorkspaceConflict):
		return "conflict"
	case errors.Is(err, ErrWorkspace):
		return "workspace"
	case isPrivacyFailClosedErr(err):
		return "privacy"
	}
	return "unknown"
}

func isExternalCLIProvider(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "claude", "agy", "codex", "gemini":
		return true
	}
	return false
}

func providerBlobExt(workerName string) string {
	switch workerName {
	case "claude", "gemini", "agy", "nebius":
		return workerName + ".jsonl"
	}
	return "txt"
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// subtaskTimeout returns the effective per-subtask timeout: the spec's
// explicit override when set, otherwise the run-wide default. Lets mixed
// workloads (a fast LLM call alongside a long-running security scan) coexist
// in one DAG without having to widen the global timeout.
func subtaskTimeout(spec SubtaskSpec, req RunRequest) time.Duration {
	if spec.Timeout > 0 {
		return spec.Timeout
	}
	return req.SubtaskTimeout
}

// pickStrategy resolves the orchestration strategy. Explicit value wins; on
// "" we auto-detect: any subtask with Needs or Gate triggers "dag", else
// "fanout".
func pickStrategy(explicit string, plan Plan) string {
	if explicit != "" {
		return explicit
	}
	for _, s := range plan.Subtasks {
		if len(s.Needs) > 0 || s.Gate != nil {
			return "dag"
		}
	}
	return "fanout"
}

// runRace runs subtasks speculatively in parallel and cancels remaining workers as soon as the first succeeds.
func (s *Supervisor) runRace(ctx context.Context, sessionID string, plan Plan, req RunRequest) ([]SubtaskOutcome, bool, bool, error) {
	outcomes := make([]SubtaskOutcome, len(plan.Subtasks))
	sem := make(chan struct{}, req.MaxParallel)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var winner *SubtaskOutcome
	anyFailed := false
	var merging atomic.Bool

	subCtx, cancelSubs := context.WithCancelCause(ctx)
	defer cancelSubs(nil)

	for i, spec := range plan.Subtasks {
		i, spec := i, spec
		subtaskWorkerName := req.WorkerName
		var subtaskWorker provider.AgentProvider
		if spec.Worker != "" {
			if p, ok := s.deps.Registry.Get(spec.Worker); ok {
				subtaskWorker = p
				subtaskWorkerName = spec.Worker
			}
		}
		if subtaskWorker == nil {
			subtaskWorker, _ = s.deps.Registry.Get(subtaskWorkerName)
		}

		subtaskID := uuid.NewString()
		promptRef, err := s.deps.Blobs.Put([]byte(spec.Prompt), "txt")
		if err != nil {
			promptRef = ""
		}
		if err := s.deps.Store.CreateSubtask(store.Subtask{
			ID:        subtaskID,
			SessionID: sessionID,
			Ord:       i,
			SpecID:    spec.ID,
			Title:     spec.Title,
			PromptRef: promptRef,
			Worker:    subtaskWorkerName,
			Status:    "pending",
			MetaJSON:  subtaskSpecMeta(spec),
		}); err != nil {
			outcomes[i] = SubtaskOutcome{ID: spec.ID, Title: spec.Title, Worker: subtaskWorkerName, Result: "subtask create failed: " + err.Error(), Failed: true}
			anyFailed = true
			continue
		}

		// With isolated workspaces only one racer may reach the working
		// directory: the first to finish claims the merge, the rest are
		// turned away even if they finish before the cancellation lands.
		claimed := false
		racerCtx := withIntegrationAdmit(subCtx, func() bool {
			if !claimed {
				claimed = merging.CompareAndSwap(false, true)
			}
			return claimed
		})

		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-subCtx.Done():
				now := time.Now()
				s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
					ID: subtaskID, Status: "skipped", CompletedAt: &now, Error: "race lost before start", ErrorKind: "cancelled",
				}))
				mu.Lock()
				outcomes[i] = SubtaskOutcome{ID: spec.ID, Title: spec.Title, Worker: subtaskWorkerName, Result: "skipped: race won by sibling", Skipped: true}
				mu.Unlock()
				return
			}
			defer func() { <-sem }()

			outcome := s.runSubtask(racerCtx, sessionID, subtaskID, spec, subtaskWorker, subtaskWorkerName, req)
			mu.Lock()
			outcomes[i] = outcome
			if !outcome.Failed && outcome.Result != "" && winner == nil {
				oc := outcome
				winner = &oc
				cancelSubs(fmt.Errorf("%w by subtask %s", errRaceWon, spec.ID))
			} else if outcome.Failed {
				anyFailed = true
			}
			mu.Unlock()
		}()
	}
	wg.Wait()

	if susp := suspendedFromErrOrContext(nil, ctx); susp != nil {
		return outcomes, anyFailed, false, susp
	}
	if winner != nil {
		return []SubtaskOutcome{*winner}, false, false, nil
	}
	return outcomes, anyFailed, false, nil
}

// runFanout is the v0.1.0 supervisor pattern: every subtask runs in parallel
// under MaxParallel. No deps, no gates. Returns (outcomes, anyFailed,
// abortedByFailFast, err) like runDAG.
func (s *Supervisor) runFanout(ctx context.Context, sessionID string, plan Plan, req RunRequest) ([]SubtaskOutcome, bool, bool, error) {
	outcomes := make([]SubtaskOutcome, len(plan.Subtasks))
	sem := make(chan struct{}, req.MaxParallel)
	var wg sync.WaitGroup
	anyFailed := false
	var mu sync.Mutex
	var bpAbortErr error

	workerReq := req
	var peerIDs []string
	var pmSess *peerMailboxSession
	if req.EnablePeerMailbox && len(plan.Subtasks) >= 2 {
		pm, pmErr := s.startPeerMailboxSession(ctx, sessionID, req)
		if pmErr == nil {
			pmSess = pm
			defer pmSess.Close()
			pmSess.applyToRequest(&workerReq)
			peerIDs = make([]string, len(plan.Subtasks))
			for i, sp := range plan.Subtasks {
				peerIDs[i] = sp.ID
			}
		}
	}

	subCtx, cancelSubs := context.WithCancelCause(ctx)
	defer cancelSubs(nil)

	for i, spec := range plan.Subtasks {
		i, spec := i, spec
		subtaskWorkerName := req.WorkerName
		var subtaskWorker provider.AgentProvider
		if spec.Worker != "" {
			if p, ok := s.deps.Registry.Get(spec.Worker); ok {
				subtaskWorker = p
				subtaskWorkerName = spec.Worker
			}
		}
		if subtaskWorker == nil {
			subtaskWorker, _ = s.deps.Registry.Get(subtaskWorkerName)
		}

		subtaskID := uuid.NewString()
		promptRef, err := s.deps.Blobs.Put([]byte(spec.Prompt), "txt")
		if err != nil {
			promptRef = ""
		}
		if err := s.deps.Store.CreateSubtask(store.Subtask{
			ID:        subtaskID,
			SessionID: sessionID,
			Ord:       i,
			SpecID:    spec.ID,
			Title:     spec.Title,
			PromptRef: promptRef,
			Worker:    subtaskWorkerName,
			Status:    "pending",
			MetaJSON:  subtaskSpecMeta(spec),
		}); err != nil {
			outcomes[i] = SubtaskOutcome{ID: spec.ID, Title: spec.Title, Worker: subtaskWorkerName, Result: "subtask create failed: " + err.Error(), Failed: true}
			continue
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-subCtx.Done():
				result := "cancelled before start"
				if cause := context.Cause(subCtx); cause != nil && !errors.Is(cause, context.Canceled) && !errors.Is(cause, context.DeadlineExceeded) {
					result = "cancelled before start: " + cause.Error()
				}
				outcomes[i] = SubtaskOutcome{ID: spec.ID, Title: spec.Title, Worker: subtaskWorkerName, Result: result, Failed: true}
				return
			}
			defer func() { <-sem }()

			runSpec := spec
			if workerReq.BreakpointGate != nil && workerReq.BreakpointGate.ShouldPause(runSpec.ID) {
				dec, berr := workerReq.BreakpointGate.WaitIfNeeded(subCtx, BreakpointSnapshot{
					SessionID:     sessionID,
					SpecID:        runSpec.ID,
					Title:         runSpec.Title,
					Worker:        subtaskWorkerName,
					Prompt:        runSpec.Prompt,
					PriorOutcomes: append([]SubtaskOutcome(nil), workerReq.PriorOutcomes...),
					PausedAt:      time.Now().UTC(),
				})
				if berr != nil || dec.Action == BreakpointAbort {
					abortErr := berr
					if abortErr == nil {
						abortErr = ErrBreakpointAborted
					}
					now := time.Now()
					s.dbErr(sessionID, subtaskID, "update_subtask", s.deps.Store.UpdateSubtask(store.Subtask{
						ID: subtaskID, Status: "cancelled", CompletedAt: &now,
						Error: abortErr.Error(), ErrorKind: "cancelled",
					}))
					mu.Lock()
					outcomes[i] = SubtaskOutcome{ID: runSpec.ID, Title: runSpec.Title, Worker: subtaskWorkerName, Result: "cancelled: " + abortErr.Error(), Failed: true}
					anyFailed = true
					if bpAbortErr == nil {
						bpAbortErr = abortErr
					}
					mu.Unlock()
					cancelSubs(abortErr)
					return
				}
				if !dec.StatePatches.IsEmpty() {
					if patched, ok := dec.StatePatches.SubtaskPrompts[runSpec.ID]; ok && strings.TrimSpace(patched) != "" {
						runSpec.Prompt = patched
					}
					if len(dec.StatePatches.WhiteboardKV) > 0 {
						s.applyWhiteboardPatchKV(sessionID, dec.StatePatches.WhiteboardKV)
					}
				}
			}

			if pmSess != nil {
				runSpec.Prompt = PeerMailboxPromptHint(runSpec.ID, peerIDs) + "\n" + runSpec.Prompt
			}

			outcome := s.runSubtask(subCtx, sessionID, subtaskID, runSpec, subtaskWorker, subtaskWorkerName, workerReq)
			mu.Lock()
			outcomes[i] = outcome
			if outcome.Failed {
				anyFailed = true
				if req.FailFast {
					cancelSubs(fmt.Errorf("fail-fast: subtask %q failed: %s", spec.ID, outcome.Result))
				}
			}
			mu.Unlock()
		}()
	}
	wg.Wait()

	if susp := suspendedFromErrOrContext(nil, ctx); susp != nil {
		return outcomes, anyFailed, false, susp
	}
	if bpAbortErr != nil {
		return outcomes, anyFailed, false, bpAbortErr
	}
	abortedByFailFast := anyFailed && req.FailFast && subCtx.Err() != nil
	return outcomes, anyFailed, abortedByFailFast, nil
}

// compactPromptHeader asks the compact-tier model for a faithful digest.
const compactPromptHeader = `You are the compaction step of an agent orchestrator called uta. A worker produced the output below for the subtask named in the first line. Rewrite it as a compact digest for the synthesizer: keep every concrete finding, decision, file path, identifier, command, number and open issue; drop repetition, narration and filler. Preserve code blocks that carry results verbatim. Do not add anything that is not in the source. Target at most %d characters.

`

// compactOutcomes shortens oversized subtask results via the compact role
// before synthesis. A compaction failure leaves the original result in
// place, so synthesis still has the full picture.
func (s *Supervisor) compactOutcomes(ctx context.Context, sessionID string, prov provider.AgentProvider, outcomes []SubtaskOutcome, req RunRequest) []SubtaskOutcome {
	limit := req.CompactOutputsOver
	if limit <= 0 || prov == nil {
		return outcomes
	}
	target := limit / 2
	if target < 400 {
		target = 400
	}
	out := make([]SubtaskOutcome, len(outcomes))
	copy(out, outcomes)
	for i := range out {
		o := out[i]
		if o.Failed || o.Skipped || len(o.Result) <= limit {
			continue
		}
		prompt := fmt.Sprintf(compactPromptHeader, target) + "Subtask: " + o.Title + "\n\n" + o.Result
		cctx, cancel := context.WithTimeout(withRole(ctx, provider.RoleCompact), req.SubtaskTimeout)
		res, err := s.callProvider(cctx, sessionID, o.ID, prov, prompt, req)
		cancel()
		if err != nil || strings.TrimSpace(res.FinalText) == "" {
			msg := "empty result"
			if err != nil {
				msg = err.Error()
			}
			s.emit(sessionID, o.ID, trajectory.OutputCompacted, map[string]any{
				"subtask": o.ID, "chars_before": len(o.Result), "error": msg, "kept": "original",
			})
			continue
		}
		s.emit(sessionID, o.ID, trajectory.OutputCompacted, map[string]any{
			"subtask": o.ID, "chars_before": len(o.Result), "chars_after": len(res.FinalText),
			"tokens_in": res.TokensIn, "tokens_out": res.TokensOut, "usd_cents": res.ApproxUSDCents,
		})
		out[i].Result = strings.TrimSpace(res.FinalText)
	}
	return out
}

// scopedToolGate stamps the session and subtask ids onto every request
// before handing it to the caller's gate, so checkpoints and prompts can
// name the run they belong to.
type scopedToolGate struct {
	inner     provider.ToolGate
	sessionID string
	subtaskID string
	// isolated: the calls run in a subtask's private workspace.
	isolated bool
}

func scopeToolGate(g provider.ToolGate, sessionID, subtaskID string, isolated bool) provider.ToolGate {
	if g == nil {
		return nil
	}
	return &scopedToolGate{inner: g, sessionID: sessionID, subtaskID: subtaskID, isolated: isolated}
}

func (g *scopedToolGate) stamp(req provider.ToolRequest) provider.ToolRequest {
	if req.SessionID == "" {
		req.SessionID = g.sessionID
	}
	if req.SubtaskID == "" {
		req.SubtaskID = g.subtaskID
	}
	if g.isolated {
		req.Isolated = true
	}
	return req
}

func (g *scopedToolGate) Check(ctx context.Context, req provider.ToolRequest) (provider.ToolDecision, error) {
	return g.inner.Check(ctx, g.stamp(req))
}

func (g *scopedToolGate) After(ctx context.Context, req provider.ToolRequest, output string, isErr bool) string {
	return g.inner.After(ctx, g.stamp(req), output, isErr)
}
