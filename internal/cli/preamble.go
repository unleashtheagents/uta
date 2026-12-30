package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/hooks"
	"github.com/unleashtheagents/uta/internal/improve"
	"github.com/unleashtheagents/uta/internal/otel"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/sentinel"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

// orchestrationPreambleConfig bundles the CLI handles and runtime hooks shared
// by uta's orchestration entry points: run, resume, improve, audit, issue,
// mission, shell, pr, verify, discuss, eval, optimize, MCP, and web runs.
type orchestrationPreambleConfig struct {
	Cmd             *cobra.Command
	App             *App
	Bus             *trajectory.Bus
	Recorder        *trajectory.Recorder
	Cancel          context.CancelFunc
	Workdir         string
	BudgetWallClock time.Duration

	// Mode and ModePreloaded allow callers that resolved --mode earlier (for
	// example `uta audit`, which inspects mode.Personas and mode.Tools before
	// building ReflectorRequest) to pass the resolved profile (including nil
	// when --mode was unset) without re-loading profiles from disk.
	Mode          *profile.MissionProfile
	ModePreloaded bool

	// Surface seals the entry surface (cli, shell, mcp, acp, web) onto the
	// target request when not already set, defaulting to principal.SurfaceCLI
	// when empty.
	Surface string

	// PrivacyShield, when non-empty, forwards an explicit privacy shield mode
	// override ("off", "deterministic", "hybrid") onto RunRequest targets.
	PrivacyShield string

	// AutoApprove sets autoApprove=true on the post-profile toolGate (e.g.
	// `uta run -y` or confirmed `uta issue`). Explicit deny rules and
	// profile allowed/denied filtering still apply first.
	AutoApprove bool

	// PreApprove supplies optional extra pre-approve tool patterns for targets
	// that do not carry a PreApproveTools slice (such as MissionRequest from
	// `uta shell`). Always filtered through the target's post-profile
	// AllowedTools/DeniedTools before being handed to ToolGate.
	PreApprove []string

	// Optional overrides for unit tests or specialized callers.
	HITL         hitl.Approver
	ToolGate     provider.ToolGate
	Hooks        *hooks.Manager
	SkipToolGate bool
	Stdin        io.Reader
	ErrOut       io.Writer
}

// orchestrationPreambleResult holds the wired artifacts produced by
// applyOrchestrationPreamble. Callers should `defer res.Close()` so any
// temporary synthesized MCP config file is removed and any active live OTLP
// stream exporter is flushed cleanly when the command exits.
type orchestrationPreambleResult struct {
	Mode           *profile.MissionProfile
	EffectiveMode  string
	Surface        string
	Vibe           string
	HITL           hitl.Approver
	ToolGate       provider.ToolGate
	Hooks          *hooks.Manager
	Sentinel       *sentinel.Sentinel
	RuntimeConfig  config.RuntimeConfig
	FallbackRouter *provider.FallbackRouter
	OTelExporter   *otel.StreamExporter
	MCPConfigPath  string

	closeOnce sync.Once
}

// Close flushes any live OTLP stream exporter and cleans up temporary files
// materialized during preamble setup. Idempotent and safe to call before
// bus.Shutdown().
func (r *orchestrationPreambleResult) Close() {
	if r == nil {
		return
	}
	r.closeOnce.Do(func() {
		if r.OTelExporter != nil {
			flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = r.OTelExporter.Close(flushCtx)
			cancel()
		}
		if r.MCPConfigPath != "" {
			_ = os.Remove(r.MCPConfigPath)
		}
	})
}

// loadResolvedRuntimeConfig loads optional global (~/.uta/config.yaml) and
// project (.uta/config.yaml) runtime configs, overlays workflow-level fallback
// and PII settings, and resolves environment overrides (UTA_FALLBACK_WORKERS,
// UTA_FALLBACK_COOLDOWN_SECONDS, UTA_ZDR, UTA_REDACT_PII).
func loadResolvedRuntimeConfig(
	app *App,
	wfFallback config.FallbackConfig,
	wfRedactPII bool,
	env []string,
	errw io.Writer,
) config.RuntimeConfig {
	if errw == nil {
		errw = io.Discard
	}
	var base config.RuntimeConfig
	loadOne := func(path string) {
		if strings.TrimSpace(path) == "" {
			return
		}
		if _, statErr := os.Stat(path); statErr != nil {
			return
		}
		cfg, err := config.LoadRuntimeConfig(path)
		if err != nil {
			fmt.Fprintf(errw, "warn: runtime config %s: %v\n", path, err)
			return
		}
		if cfg == nil {
			return
		}
		base.Fallback = mergeFallbackConfigs(base.Fallback, cfg.Fallback)
		if cfg.ZDR {
			base.ZDR = true
		}
		if cfg.RedactPII {
			base.RedactPII = true
		}
	}
	if app != nil {
		if strings.TrimSpace(app.GlobalHome) != "" {
			loadOne(filepath.Join(app.GlobalHome, "config.yaml"))
		}
		if strings.TrimSpace(app.StateDir) != "" && app.StateDir != app.GlobalHome {
			loadOne(filepath.Join(app.StateDir, "config.yaml"))
		}
	}
	base.Fallback = mergeFallbackConfigs(base.Fallback, wfFallback)
	if wfRedactPII {
		base.RedactPII = true
	}
	return config.ResolveRuntimeConfig(&base, env)
}

func mergeFallbackConfigs(base, overlay config.FallbackConfig) config.FallbackConfig {
	out := config.FallbackConfig{
		CooldownSeconds:    base.CooldownSeconds,
		MaxCooldownSeconds: base.MaxCooldownSeconds,
	}
	if len(base.Chains) > 0 {
		out.Chains = make(map[string][]string, len(base.Chains))
		for k, v := range base.Chains {
			cp := make([]string, len(v))
			copy(cp, v)
			out.Chains[k] = cp
		}
	}
	if len(overlay.Chains) > 0 {
		if out.Chains == nil {
			out.Chains = make(map[string][]string, len(overlay.Chains))
		}
		for k, v := range overlay.Chains {
			cp := make([]string, len(v))
			copy(cp, v)
			out.Chains[k] = cp
		}
	}
	if overlay.CooldownSeconds > 0 {
		out.CooldownSeconds = overlay.CooldownSeconds
	}
	if overlay.MaxCooldownSeconds > 0 {
		out.MaxCooldownSeconds = overlay.MaxCooldownSeconds
	}
	return out
}

func buildFallbackRouter(app *App, wfFallback config.FallbackConfig, env []string, errw io.Writer) *provider.FallbackRouter {
	if app == nil || app.Registry == nil {
		return nil
	}
	rtCfg := loadResolvedRuntimeConfig(app, wfFallback, false, env, errw)
	return engine.NewFallbackRouter(app.Registry, rtCfg.Fallback, env)
}

func hasEnvKey(env []string, key string) bool {
	prefix := key + "="
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			return true
		}
	}
	return false
}

// applyRuntimeEnvFlags propagates resolved ZDR and PII redaction settings from
// runtime config onto provider env slices without clobbering explicit per-run
// overrides.
func applyRuntimeEnvFlags(env []string, rtCfg config.RuntimeConfig) []string {
	out := env
	if rtCfg.ZDR && !hasEnvKey(out, config.EnvZDR) {
		out = append(append([]string(nil), out...), config.EnvZDR+"=1")
	}
	if rtCfg.RedactPII && !hasEnvKey(out, config.EnvRedactPII) {
		out = append(append([]string(nil), out...), config.EnvRedactPII+"=1")
	}
	return out
}

// startOTelStreamExporter starts a live async OTLP/JSON StreamExporter on bus
// when UTA_OTEL_PRESET or OTEL_EXPORTER_OTLP(_TRACES)_ENDPOINT is set. Returns
// nil with zero goroutines when unset, and logs a clear warning to errw on
// misconfigured presets without failing offline CLI usage.
func startOTelStreamExporter(bus *trajectory.Bus, errw io.Writer) *otel.StreamExporter {
	if bus == nil {
		return nil
	}
	exp, err := otel.StartStreamExporterFromEnv(bus)
	if err != nil {
		if errw != nil {
			fmt.Fprintln(errw, "warn: otel stream exporter:", err)
		}
		return nil
	}
	return exp
}

// preambleTarget adapts each engine/improve request struct to the unified
// orchestration preamble without reflection.
type preambleTarget interface {
	applyProfile(mode *profile.MissionProfile)
	applyMCP(ctx context.Context, mode *profile.MissionProfile, errw io.Writer) string
	setHITL(h hitl.Approver)
	setToolGate(g provider.ToolGate)
	setHooks(h *hooks.Manager)
	setVibe(vibe string)
	setSurface(surface string)
	setPrivacyShield(mode string)
	envSlice() []string
	setEnv(env []string)
	preApproveList() []string
	capabilityRules() (allowed, denied []string)
	workdir() string
}

type runPreambleTarget struct{ req *engine.RunRequest }

func forRunRequest(req *engine.RunRequest) preambleTarget { return &runPreambleTarget{req: req} }

func (t *runPreambleTarget) applyProfile(mode *profile.MissionProfile) {
	engine.ApplyProfile(t.req, mode)
}

func (t *runPreambleTarget) applyMCP(ctx context.Context, mode *profile.MissionProfile, errw io.Writer) string {
	probes := engine.ApplyMCPBridge(ctx, t.req, mode)
	warnMCPProbes(errw, probes)
	return t.req.MCPConfigPath
}

func (t *runPreambleTarget) setHITL(h hitl.Approver) {
	if t.req.HITL == nil {
		t.req.HITL = h
	}
}

func (t *runPreambleTarget) setToolGate(g provider.ToolGate) {
	if t.req.ToolGate == nil {
		t.req.ToolGate = g
	}
}

func (t *runPreambleTarget) setHooks(h *hooks.Manager) {
	if t.req.Hooks == nil {
		t.req.Hooks = h
	}
}

func (t *runPreambleTarget) setVibe(vibe string) { t.req.Vibe = vibe }

func (t *runPreambleTarget) setSurface(surface string) {
	if t.req.Surface == "" && surface != "" {
		t.req.Surface = surface
	}
}

func (t *runPreambleTarget) setPrivacyShield(mode string) {
	if mode != "" {
		t.req.PrivacyShield = mode
	}
}

func (t *runPreambleTarget) envSlice() []string       { return t.req.Env }
func (t *runPreambleTarget) setEnv(env []string)      { t.req.Env = env }
func (t *runPreambleTarget) preApproveList() []string { return t.req.PreApproveTools }

func (t *runPreambleTarget) capabilityRules() (allowed, denied []string) {
	return t.req.AllowedTools, t.req.DeniedTools
}

func (t *runPreambleTarget) workdir() string { return t.req.Workdir }

type resumePreambleTarget struct{ req *engine.ResumeRequest }

func forResumeRequest(req *engine.ResumeRequest) preambleTarget {
	return &resumePreambleTarget{req: req}
}

func (t *resumePreambleTarget) applyProfile(mode *profile.MissionProfile) {
	engine.ApplyProfileToResume(t.req, mode)
}

func (t *resumePreambleTarget) applyMCP(ctx context.Context, mode *profile.MissionProfile, errw io.Writer) string {
	probes := engine.ApplyMCPBridgeToResume(ctx, t.req, mode)
	warnMCPProbes(errw, probes)
	return t.req.MCPConfigPath
}

func (t *resumePreambleTarget) setHITL(h hitl.Approver) {
	if t.req.HITL == nil {
		t.req.HITL = h
	}
}

func (t *resumePreambleTarget) setToolGate(g provider.ToolGate) {
	if t.req.ToolGate == nil {
		t.req.ToolGate = g
	}
}

func (t *resumePreambleTarget) setHooks(*hooks.Manager) {}

func (t *resumePreambleTarget) setVibe(vibe string) { t.req.Vibe = vibe }

func (t *resumePreambleTarget) setSurface(surface string) {
	if t.req.Surface == "" && surface != "" {
		t.req.Surface = surface
	}
}

func (t *resumePreambleTarget) setPrivacyShield(string) {}

func (t *resumePreambleTarget) envSlice() []string       { return t.req.Env }
func (t *resumePreambleTarget) setEnv(env []string)      { t.req.Env = env }
func (t *resumePreambleTarget) preApproveList() []string { return t.req.PreApproveTools }

func (t *resumePreambleTarget) capabilityRules() (allowed, denied []string) {
	return t.req.AllowedTools, t.req.DeniedTools
}

func (t *resumePreambleTarget) workdir() string { return t.req.Workdir }

type improvePreambleTarget struct{ req *improve.LoopRequest }

func forImproveRequest(req *improve.LoopRequest) preambleTarget {
	return &improvePreambleTarget{req: req}
}

func (t *improvePreambleTarget) applyProfile(mode *profile.MissionProfile) {
	improve.ApplyProfile(t.req, mode)
}

func (t *improvePreambleTarget) applyMCP(ctx context.Context, mode *profile.MissionProfile, errw io.Writer) string {
	cfgPath, patterns, probes := engine.ProbeAndWriteMCPConfig(ctx, mode)
	warnMCPProbes(errw, probes)
	t.req.MCPConfigPath = cfgPath
	t.req.PreApproveTools = append(t.req.PreApproveTools, patterns...)
	return cfgPath
}

func (t *improvePreambleTarget) setHITL(h hitl.Approver) {
	if t.req.HITL == nil {
		t.req.HITL = h
	}
}

func (t *improvePreambleTarget) setToolGate(g provider.ToolGate) {
	if t.req.ToolGate == nil {
		t.req.ToolGate = g
	}
}

func (t *improvePreambleTarget) setHooks(*hooks.Manager) {}

func (t *improvePreambleTarget) setVibe(vibe string) { t.req.Vibe = vibe }

func (t *improvePreambleTarget) setSurface(surface string) {
	if t.req.Surface == "" && surface != "" {
		t.req.Surface = surface
	}
}

func (t *improvePreambleTarget) setPrivacyShield(string) {}

func (t *improvePreambleTarget) envSlice() []string       { return t.req.Env }
func (t *improvePreambleTarget) setEnv(env []string)      { t.req.Env = env }
func (t *improvePreambleTarget) preApproveList() []string { return t.req.PreApproveTools }

func (t *improvePreambleTarget) capabilityRules() (allowed, denied []string) {
	return t.req.AllowedTools, t.req.DeniedTools
}

func (t *improvePreambleTarget) workdir() string { return t.req.Workdir }

type auditPreambleTarget struct{ req *engine.ReflectorRequest }

func forAuditRequest(req *engine.ReflectorRequest) preambleTarget {
	return &auditPreambleTarget{req: req}
}

func (t *auditPreambleTarget) applyProfile(mode *profile.MissionProfile) {
	engine.ApplyProfileToReflector(t.req, mode)
}

func (t *auditPreambleTarget) applyMCP(ctx context.Context, mode *profile.MissionProfile, errw io.Writer) string {
	probes := engine.ApplyMCPBridgeToReflector(ctx, t.req, mode)
	warnMCPProbes(errw, probes)
	return t.req.MCPConfigPath
}

func (t *auditPreambleTarget) setHITL(h hitl.Approver) {
	if t.req.HITL == nil {
		t.req.HITL = h
	}
}

func (t *auditPreambleTarget) setToolGate(g provider.ToolGate) {
	if t.req.ToolGate == nil {
		t.req.ToolGate = g
	}
}

func (t *auditPreambleTarget) setHooks(*hooks.Manager) {}

func (t *auditPreambleTarget) setVibe(vibe string) {
	t.req.Vibe = vibe
	section := profile.VibePromptSection(vibe)
	if section == "" || len(t.req.Critics) == 0 {
		return
	}
	out := make([]engine.CriticSpec, len(t.req.Critics))
	for i, c := range t.req.Critics {
		if !strings.Contains(c.Prompt, "## Current vibe") {
			c.Prompt = strings.TrimRight(c.Prompt, "\n") + "\n\n" + section
		}
		out[i] = c
	}
	t.req.Critics = out
}

func (t *auditPreambleTarget) setSurface(surface string) {
	if t.req.Surface == "" && surface != "" {
		t.req.Surface = surface
	}
}

func (t *auditPreambleTarget) setPrivacyShield(string) {}

func (t *auditPreambleTarget) envSlice() []string       { return t.req.Env }
func (t *auditPreambleTarget) setEnv(env []string)      { t.req.Env = env }
func (t *auditPreambleTarget) preApproveList() []string { return t.req.PreApproveTools }

func (t *auditPreambleTarget) capabilityRules() (allowed, denied []string) {
	return t.req.AllowedTools, t.req.DeniedTools
}

func (t *auditPreambleTarget) workdir() string { return t.req.Workdir }

type missionPreambleTarget struct {
	req         *engine.MissionRequest
	modeAllowed []string
	modeDenied  []string
	mcpPatterns []string
}

// forMissionRequest adapts engine.MissionRequest to applyOrchestrationPreamble.
// A mission's own budget declaration stays authoritative (mode token/USD caps
// are not overlaid), while --mode env, trajectory attribution, MCP servers,
// capability rules, ToolGate, Surface, and Sentinel are uniformly wired.
func forMissionRequest(req *engine.MissionRequest) preambleTarget {
	return &missionPreambleTarget{req: req}
}

func (t *missionPreambleTarget) applyProfile(mode *profile.MissionProfile) {
	if t.req == nil || mode == nil {
		return
	}
	t.req.Env = engine.MergeProfileEnv(t.req.Env, mode.Env)
	t.req.ModeName = mode.Name
	t.modeAllowed = append([]string(nil), mode.AllowedTools...)
	t.modeDenied = append([]string(nil), mode.DeniedTools...)
}

func (t *missionPreambleTarget) applyMCP(ctx context.Context, mode *profile.MissionProfile, errw io.Writer) string {
	if t.req == nil {
		return ""
	}
	cfgPath, patterns, probes := engine.ProbeAndWriteMCPConfig(ctx, mode)
	warnMCPProbes(errw, probes)
	t.req.MCPConfigPath = cfgPath
	t.mcpPatterns = patterns
	return cfgPath
}

func (t *missionPreambleTarget) setHITL(h hitl.Approver) {
	if t.req == nil || h == nil {
		return
	}
	// Missions keep HITL nil by default so `gate human` suspends with
	// ErrMissionSuspended under HITLStateDir instead of blocking on stdin.
	// Populate HITLStateDir from the default *hitl.Gate when unset, and only
	// attach non-*hitl.Gate approvers (e.g. explicit StaticApprover in tests).
	if g, ok := h.(*hitl.Gate); ok {
		if t.req.HITLStateDir == "" && g.StateDir != "" {
			t.req.HITLStateDir = g.StateDir
		}
		return
	}
	if t.req.HITL == nil {
		t.req.HITL = h
	}
}

func (t *missionPreambleTarget) setToolGate(g provider.ToolGate) {
	if t.req != nil && t.req.ToolGate == nil {
		t.req.ToolGate = g
	}
}

func (t *missionPreambleTarget) setHooks(*hooks.Manager) {}

func (t *missionPreambleTarget) setVibe(string) {}

func (t *missionPreambleTarget) setSurface(surface string) {
	if t.req != nil && t.req.Surface == "" && surface != "" {
		t.req.Surface = surface
	}
}

func (t *missionPreambleTarget) setPrivacyShield(string) {}

func (t *missionPreambleTarget) envSlice() []string {
	if t.req == nil {
		return nil
	}
	return t.req.Env
}

func (t *missionPreambleTarget) setEnv(env []string) {
	if t.req != nil {
		t.req.Env = env
	}
}

func (t *missionPreambleTarget) preApproveList() []string { return t.mcpPatterns }

func (t *missionPreambleTarget) capabilityRules() (allowed, denied []string) {
	if t.req == nil {
		return nil, nil
	}
	var polAllowed, polDenied []string
	if t.req.Policy != nil {
		polAllowed = append([]string(nil), t.req.Policy.AllowedTools...)
		if len(polAllowed) > 0 && t.req.Program != nil && t.req.Program.Mission != nil {
			for _, ws := range t.req.Program.Mission.CapRaises() {
				if ws != nil && strings.TrimSpace(ws.Cap) != "" {
					polAllowed = append(polAllowed, ws.Cap)
				}
			}
		}
		polDenied = append([]string(nil), t.req.Policy.DeniedTools...)
	}

	// Deny always unions both the mission's declared policy and any active --mode.
	denied = make([]string, 0, len(polDenied)+len(t.modeDenied))
	denied = append(denied, polDenied...)
	denied = append(denied, t.modeDenied...)

	switch {
	case len(polAllowed) > 0 && len(t.modeAllowed) > 0:
		allowed = engine.IntersectAllowedTools(polAllowed, t.modeAllowed)
		if len(allowed) == 0 {
			// Disjoint allow-lists must fail closed instead of opening all tools.
			allowed = []string{"__uta_no_tools_allowed__"}
		}
	case len(polAllowed) > 0:
		allowed = polAllowed
	case len(t.modeAllowed) > 0:
		allowed = append([]string(nil), t.modeAllowed...)
	}
	return allowed, denied
}

func (t *missionPreambleTarget) workdir() string {
	if t.req == nil {
		return ""
	}
	return t.req.Workdir
}

type discussionPreambleTarget struct{ req *engine.DiscussionRequest }

// forDiscussionRequest adapts engine.DiscussionRequest to
// applyOrchestrationPreamble, applying --mode env, token/USD budgets,
// capability rules, Surface, ToolGate validation, and Sentinel supervision.
func forDiscussionRequest(req *engine.DiscussionRequest) preambleTarget {
	return &discussionPreambleTarget{req: req}
}

func (t *discussionPreambleTarget) applyProfile(mode *profile.MissionProfile) {
	if t.req == nil || mode == nil {
		return
	}
	t.req.Env = engine.MergeProfileEnv(t.req.Env, mode.Env)
	t.req.ModeName = mode.Name
	t.req.MaxTokens = int64(mode.Policies.TokenBudget)
	t.req.MaxUSDCents = int64(mode.Policies.DollarBudgetCents)
	t.req.PerCallMaxTokens = int64(mode.Policies.PerCallBudget)
	t.req.AllowedTools = append([]string(nil), mode.AllowedTools...)
	t.req.DeniedTools = append([]string(nil), mode.DeniedTools...)
}

func (t *discussionPreambleTarget) applyMCP(context.Context, *profile.MissionProfile, io.Writer) string {
	return ""
}

func (t *discussionPreambleTarget) setHITL(hitl.Approver) {}

func (t *discussionPreambleTarget) setToolGate(provider.ToolGate) {}

func (t *discussionPreambleTarget) setHooks(*hooks.Manager) {}

func (t *discussionPreambleTarget) setVibe(string) {}

func (t *discussionPreambleTarget) setSurface(surface string) {
	if t.req != nil && t.req.Surface == "" && surface != "" {
		t.req.Surface = surface
	}
}

func (t *discussionPreambleTarget) setPrivacyShield(string) {}

func (t *discussionPreambleTarget) envSlice() []string {
	if t.req == nil {
		return nil
	}
	return t.req.Env
}

func (t *discussionPreambleTarget) setEnv(env []string) {
	if t.req != nil {
		t.req.Env = env
	}
}

func (t *discussionPreambleTarget) preApproveList() []string { return nil }

func (t *discussionPreambleTarget) capabilityRules() (allowed, denied []string) {
	if t.req == nil {
		return nil, nil
	}
	return t.req.AllowedTools, t.req.DeniedTools
}

func (t *discussionPreambleTarget) workdir() string {
	if t.req == nil {
		return ""
	}
	return t.req.Workdir
}

// effectiveModeName returns mode.Name when a profile is active, or
// profile.DefaultProfileName ("default") when running in the implicit default
// mode (--mode unset).
func effectiveModeName(mode *profile.MissionProfile) string {
	if mode != nil && strings.TrimSpace(mode.Name) != "" {
		return mode.Name
	}
	return profile.DefaultProfileName
}

// applyOrchestrationPreamble executes the shared orchestration setup across
// `uta run`, `uta resume`, `uta improve`, `uta audit`, `uta issue`, MCP, and
// web runs:
//  1. Resolves the active MissionProfile from `--mode` (unless preloaded).
//  2. Applies profile env, capability gates, pre-approve intersection/deny
//     filtering, token/USD/per-call budget caps, HITL triggers, and memory
//     consolidation settings onto target.
//  3. Probes profile MCP servers and materializes a `.mcp.json` bridge file.
//  4. Installs the HITL signature gate and constructs `.uta/permissions.yaml`
//     ToolGate AFTER ApplyProfile + ApplyMCP so profile-denied or non-allowed
//     tools never leak into pre-approve.
//  5. Sets Surface (if provided) and loads per-mode Vibe steering
//     (`<mode>.vibe.md`, falling back to `default.vibe.md` when `--mode` is
//     unset inside a project).
//  6. Starts the Sentinel watcher on the trajectory bus (enforcing the
//     3-in-10 capability_gate_denied rule, loop detection, error spikes, and
//     optional wall-clock budget).
func applyOrchestrationPreamble(
	ctx context.Context,
	cfg orchestrationPreambleConfig,
	target preambleTarget,
) (*orchestrationPreambleResult, error) {
	errw := io.Discard
	var stdin io.Reader
	if cfg.Cmd != nil {
		errw = cfg.Cmd.ErrOrStderr()
		stdin = cfg.Cmd.InOrStdin()
	}
	if cfg.ErrOut != nil {
		errw = cfg.ErrOut
	}
	if cfg.Stdin != nil {
		stdin = cfg.Stdin
	}
	if stdin == nil {
		stdin = strings.NewReader("")
	}

	mode := cfg.Mode
	if !cfg.ModePreloaded && mode == nil && cfg.Cmd != nil && cfg.App != nil {
		var err error
		mode, err = resolveActiveMode(cfg.Cmd, cfg.App)
		if err != nil {
			return nil, err
		}
	}

	if target != nil {
		target.applyProfile(mode)
	}

	var mcpConfigPath string
	if mode != nil && len(mode.MCPServers) > 0 && target != nil {
		mcpConfigPath = target.applyMCP(ctx, mode, errw)
	}

	var hitlApprover hitl.Approver
	if cfg.HITL != nil {
		hitlApprover = cfg.HITL
	} else if cfg.App != nil {
		hitlApprover = &hitl.Gate{
			StateDir: cfg.App.StateDir,
			Stdin:    stdin,
			Stderr:   errw,
		}
	}
	if target != nil && hitlApprover != nil {
		target.setHITL(hitlApprover)
	}

	var allowedTools, deniedTools []string
	if target != nil {
		allowedTools, deniedTools = target.capabilityRules()
	}

	workdir := cfg.Workdir
	if strings.TrimSpace(workdir) == "" && target != nil {
		workdir = target.workdir()
	}

	var tg provider.ToolGate
	if cfg.ToolGate != nil {
		tg = cfg.ToolGate
	} else if cfg.App != nil && !cfg.SkipToolGate {
		var preApprove []string
		if target != nil {
			preApprove = append(preApprove, target.preApproveList()...)
		}
		if len(cfg.PreApprove) > 0 {
			filtered := engine.IntersectAllowedTools(cfg.PreApprove, allowedTools)
			filtered = engine.SubtractDeniedTools(filtered, deniedTools)
			preApprove = append(preApprove, filtered...)
		}
		built, err := newToolGate(cfg.App, workdir, preApprove, stdin, errw)
		if err != nil {
			if mcpConfigPath != "" {
				_ = os.Remove(mcpConfigPath)
			}
			return nil, fmt.Errorf("permissions: %w", err)
		}
		built.SetCapabilityRules(allowedTools, deniedTools)
		if cfg.AutoApprove {
			built.autoApprove = true
		}
		tg = built
	}
	if target != nil && tg != nil {
		target.setToolGate(tg)
	}

	hookMgr := cfg.Hooks
	if hookMgr == nil && cfg.App != nil {
		hookMgr = newHooksManager(cfg.App, workdir, errw)
	}
	if target != nil && hookMgr != nil {
		target.setHooks(hookMgr)
	}

	surface := strings.TrimSpace(cfg.Surface)
	if surface == "" {
		surface = principal.SurfaceCLI
	}
	if target != nil {
		target.setSurface(surface)
		if ps := strings.TrimSpace(cfg.PrivacyShield); ps != "" {
			target.setPrivacyShield(ps)
		}
	}

	effMode := effectiveModeName(mode)
	var vibe string
	if cfg.App != nil && cfg.App.InProject() {
		v, err := profile.ReadVibe(cfg.App.ProjectRoot, effMode)
		if err != nil {
			if mcpConfigPath != "" {
				_ = os.Remove(mcpConfigPath)
			}
			return nil, err
		}
		vibe = v
	}
	if target != nil && vibe != "" {
		target.setVibe(vibe)
	}

	var targetEnv []string
	if target != nil {
		targetEnv = target.envSlice()
	}
	rtCfg := loadResolvedRuntimeConfig(cfg.App, config.FallbackConfig{}, false, targetEnv, errw)
	if target != nil {
		updatedEnv := applyRuntimeEnvFlags(targetEnv, rtCfg)
		target.setEnv(updatedEnv)
		targetEnv = updatedEnv
	}
	var fallbackRouter *provider.FallbackRouter
	if cfg.App != nil && cfg.App.Registry != nil {
		fallbackRouter = engine.NewFallbackRouter(cfg.App.Registry, rtCfg.Fallback, targetEnv)
	}

	var sent *sentinel.Sentinel
	var otelExp *otel.StreamExporter
	if cfg.Bus != nil {
		otelExp = startOTelStreamExporter(cfg.Bus, errw)
		sent = sentinel.NewSentinel(sentinel.Config{
			BudgetWallClock: cfg.BudgetWallClock,
			PublishOnBus:    cfg.Bus,
			Recorder:        cfg.Recorder,
			Cancel:          cfg.Cancel,
		})
		go sent.Watch(ctx, cfg.Bus)
	}

	return &orchestrationPreambleResult{
		Mode:           mode,
		EffectiveMode:  effMode,
		Surface:        surface,
		Vibe:           vibe,
		HITL:           hitlApprover,
		ToolGate:       tg,
		Hooks:          hookMgr,
		Sentinel:       sent,
		RuntimeConfig:  rtCfg,
		FallbackRouter: fallbackRouter,
		OTelExporter:   otelExp,
		MCPConfigPath:  mcpConfigPath,
	}, nil
}

// newHooksManager initializes a trust-gated universal hooks manager for
// workdir and app.GlobalHome. Fast and side-effect-free when no hook config
// files exist; repo-local hooks strictly respect sandbox.IsRepoTrusted.
func newHooksManager(app *App, workdir string, errw io.Writer) *hooks.Manager {
	if app == nil {
		return nil
	}
	repoDir := strings.TrimSpace(workdir)
	if repoDir == "" {
		repoDir = app.EffectiveWorkdir("")
	}
	mgr, err := hooks.NewManager(hooks.ManagerOptions{
		RepoDir: repoDir,
		UTAHome: app.GlobalHome,
	})
	if err != nil {
		if errw != nil {
			fmt.Fprintln(errw, "warn: hooks:", err)
		}
		return nil
	}
	return mgr
}

// retrospectiveConfig configures a post-session retrospective cadence check.
type retrospectiveConfig struct {
	App            *App
	Recorder       *trajectory.Recorder
	Bus            *trajectory.Bus
	Mode           *profile.MissionProfile
	WorkerName     string
	Workdir        string
	Env            []string
	Timeout        time.Duration
	PriorSessionID string
	ErrOut         io.Writer
}

// runRetrospectiveCheck invokes improve.MaybeRetrospective when inside a
// project and the active profile sets retrospective_every > 0. Runs regardless
// of whether the triggering session succeeded or failed, as long as a session
// was recorded (PriorSessionID != ""). When WorkerName is empty (e.g.
// `uta resume` inheriting the prior session's worker or `uta audit --tools-only`),
// it resolves a concrete provider from the recorded session or detected
// registry so synthesis does not fail with an empty provider name.
func runRetrospectiveCheck(ctx context.Context, cfg retrospectiveConfig) {
	if cfg.App == nil || !cfg.App.InProject() || cfg.Mode == nil || cfg.Mode.RetrospectiveEvery <= 0 || cfg.PriorSessionID == "" {
		return
	}
	errw := cfg.ErrOut
	if errw == nil {
		errw = io.Discard
	}
	workerName := strings.TrimSpace(cfg.WorkerName)
	if workerName == "" && cfg.App.Store != nil {
		if sess, err := cfg.App.Store.GetSession(cfg.PriorSessionID); err == nil && sess.Worker != "" {
			workerName = sess.Worker
		}
	}
	if workerName == "" && cfg.App.Registry != nil {
		dets := cfg.App.Registry.DetectAll(ctx)
		if avail := availableProviders(cfg.App.Registry.Names(), dets); len(avail) > 0 {
			workerName = defaultWorker(avail)
		}
	}

	res, err := improve.MaybeRetrospective(ctx, improve.RetroDeps{
		Store:    cfg.App.Store,
		Registry: cfg.App.Registry,
		Recorder: cfg.Recorder,
		Bus:      cfg.Bus,
		Usage:    cfg.App.Usage,
	}, improve.RetroRequest{
		ModeName:       cfg.Mode.Name,
		ProjectRoot:    cfg.App.ProjectRoot,
		WorkerName:     workerName,
		Every:          cfg.Mode.RetrospectiveEvery,
		PromptTemplate: cfg.Mode.RetrospectivePrompt,
		Workdir:        cfg.Workdir,
		Env:            cfg.Env,
		Timeout:        cfg.Timeout,
		PriorSessionID: cfg.PriorSessionID,
	})
	if err != nil {
		fmt.Fprintln(errw, "warn: retrospective:", err)
		return
	}
	if res != nil && res.Triggered && res.Path != "" {
		fmt.Fprintf(errw,
			"[uta] retrospective for %q written to %s (after %d sessions)\n",
			cfg.Mode.Name, res.Path, res.SessionCount)
	}
}

// maybeWriteRetrospective preserves the RunRequest-shaped helper signature
// while delegating to runRetrospectiveCheck.
func maybeWriteRetrospective(
	ctx context.Context,
	cmd *cobra.Command,
	app *App,
	recorder *trajectory.Recorder,
	bus *trajectory.Bus,
	mode *profile.MissionProfile,
	req engine.RunRequest,
	result engine.RunResult,
) {
	var errw io.Writer
	if cmd != nil {
		errw = cmd.ErrOrStderr()
	}
	runRetrospectiveCheck(ctx, retrospectiveConfig{
		App:            app,
		Recorder:       recorder,
		Bus:            bus,
		Mode:           mode,
		WorkerName:     req.WorkerName,
		Workdir:        req.Workdir,
		Env:            req.Env,
		Timeout:        req.SubtaskTimeout,
		PriorSessionID: result.SessionID,
		ErrOut:         errw,
	})
}
