package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/improve"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/sentinel"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

// orchestrationPreambleConfig bundles the CLI handles and runtime hooks shared
// by uta's orchestration entry points: run, resume, improve, audit, issue,
// MCP, and web runs.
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
	// target request when non-empty and not already set.
	Surface string

	// AutoApprove sets autoApprove=true on the post-profile toolGate (e.g.
	// `uta run -y` or confirmed `uta issue`). Explicit deny rules and
	// profile allowed/denied filtering still apply first.
	AutoApprove bool

	// Optional overrides for unit tests or specialized callers.
	HITL         hitl.Approver
	ToolGate     provider.ToolGate
	SkipToolGate bool
	Stdin        io.Reader
	ErrOut       io.Writer
}

// orchestrationPreambleResult holds the wired artifacts produced by
// applyOrchestrationPreamble. Callers should `defer res.Close()` so any
// temporary synthesized MCP config file is removed when the command exits.
type orchestrationPreambleResult struct {
	Mode          *profile.MissionProfile
	EffectiveMode string
	Vibe          string
	HITL          hitl.Approver
	ToolGate      provider.ToolGate
	Sentinel      *sentinel.Sentinel
	MCPConfigPath string
}

// Close cleans up temporary files materialized during preamble setup.
func (r *orchestrationPreambleResult) Close() {
	if r != nil && r.MCPConfigPath != "" {
		_ = os.Remove(r.MCPConfigPath)
	}
}

// preambleTarget adapts each engine/improve request struct to the unified
// orchestration preamble without reflection.
type preambleTarget interface {
	applyProfile(mode *profile.MissionProfile)
	applyMCP(ctx context.Context, mode *profile.MissionProfile, errw io.Writer) string
	setHITL(h hitl.Approver)
	setToolGate(g provider.ToolGate)
	setVibe(vibe string)
	setSurface(surface string)
	preApproveList() []string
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

func (t *runPreambleTarget) setVibe(vibe string) { t.req.Vibe = vibe }

func (t *runPreambleTarget) setSurface(surface string) {
	if t.req.Surface == "" && surface != "" {
		t.req.Surface = surface
	}
}

func (t *runPreambleTarget) preApproveList() []string { return t.req.PreApproveTools }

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

func (t *resumePreambleTarget) setVibe(vibe string) { t.req.Vibe = vibe }

func (t *resumePreambleTarget) setSurface(surface string) {
	if t.req.Surface == "" && surface != "" {
		t.req.Surface = surface
	}
}

func (t *resumePreambleTarget) preApproveList() []string { return t.req.PreApproveTools }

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

func (t *improvePreambleTarget) setVibe(vibe string) { t.req.Vibe = vibe }

func (t *improvePreambleTarget) setSurface(surface string) {
	if t.req.Surface == "" && surface != "" {
		t.req.Surface = surface
	}
}

func (t *improvePreambleTarget) preApproveList() []string { return t.req.PreApproveTools }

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

func (t *auditPreambleTarget) preApproveList() []string { return t.req.PreApproveTools }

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

	var tg provider.ToolGate
	if cfg.ToolGate != nil {
		tg = cfg.ToolGate
	} else if cfg.App != nil && !cfg.SkipToolGate {
		var preApprove []string
		if target != nil {
			preApprove = target.preApproveList()
		}
		built, err := newToolGate(cfg.App, cfg.Workdir, preApprove, stdin, errw)
		if err != nil {
			if mcpConfigPath != "" {
				_ = os.Remove(mcpConfigPath)
			}
			return nil, fmt.Errorf("permissions: %w", err)
		}
		if cfg.AutoApprove {
			built.autoApprove = true
		}
		tg = built
	}
	if target != nil && tg != nil {
		target.setToolGate(tg)
	}

	if target != nil && cfg.Surface != "" {
		target.setSurface(cfg.Surface)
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

	var sent *sentinel.Sentinel
	if cfg.Bus != nil {
		sent = sentinel.NewSentinel(sentinel.Config{
			BudgetWallClock: cfg.BudgetWallClock,
			PublishOnBus:    cfg.Bus,
			Recorder:        cfg.Recorder,
			Cancel:          cfg.Cancel,
		})
		go sent.Watch(ctx, cfg.Bus)
	}

	return &orchestrationPreambleResult{
		Mode:          mode,
		EffectiveMode: effMode,
		Vibe:          vibe,
		HITL:          hitlApprover,
		ToolGate:      tg,
		Sentinel:      sent,
		MCPConfigPath: mcpConfigPath,
	}, nil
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
