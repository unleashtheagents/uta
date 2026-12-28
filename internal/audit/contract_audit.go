// Package audit provides the library-level smart-contract and codebase audit
// request builder wrapping engine.Supervisor.RunReflector. Keeping target
// resolution, persona selection, tool-adapter wiring (slither, aderyn,
// mythril, forge-test), MissionProfile policy application, and per-mode vibe
// steering here allows non-CLI callers and tests to assemble identical
// Reflector audits without importing internal/cli.
package audit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/profile"
)

// DefaultCritics is the baseline pair of auditor personas used when neither
// Options.Critics nor an active MissionProfile specifies personas.
var DefaultCritics = []string{"trail-of-bits", "openzeppelin-style"}

// DefaultReviserPrompt is the surgical repair charter attached when Fix is
// enabled and ReviserPrompt is not overridden.
const DefaultReviserPrompt = `Be surgical. For each finding, apply the minimal fix that addresses the root
cause without changing public API or unrelated behavior. After every batch
of edits, prefer to keep the codebase compiling and passing existing tests.`

// Options configures BuildReflectorRequest.
type Options struct {
	// TargetPath is the directory or contract file to audit (defaults to ".").
	TargetPath string

	// ProjectRoot, when set, enables project-scoped env vars and per-mode
	// vibe loading from <ProjectRoot>/.uta/profiles/<mode>.vibe.md.
	ProjectRoot string
	ProjectName string
	ContextDir  string

	// Workdir overrides the working directory exposed to critics, tools, and
	// the reviser. Defaults to ProjectRoot when set, otherwise the target dir.
	Workdir string

	// Profile is the active MissionProfile (e.g. "audit"). When nil, policies
	// stay at their zero values and vibe lookup falls back to ModeName (or
	// profile.DefaultProfileName, "default").
	Profile  *profile.MissionProfile
	ModeName string

	// Critics selects persona IDs. Falls back to Profile.Personas when empty,
	// then DefaultCritics.
	Critics      []string
	UserPersonas []*config.Persona

	// ExtraTools lists external tool specs ("slither", "aderyn", "id=cmd").
	// Profile.Tools are appended after ExtraTools.
	ExtraTools []string
	ToolsOnly  bool

	// Fix enables the Reflector reviser loop; PostGate optionally runs a
	// verification command after each reviser pass.
	Fix           bool
	ReviserPrompt string
	PostGate      string

	MaxIterations int
	StopWhen      engine.StopCondition
	DefaultWorker string

	CriticTimeout time.Duration
	ToolTimeout   time.Duration
	ReviseTimeout time.Duration
	RunTimeout    time.Duration

	PreApproveTools []string
	Env             []string
	WorkflowPath    string
	HITL            hitl.Approver
}

// BuildReflectorRequest constructs a fully-wired engine.ReflectorRequest from
// opts, resolving critic personas, loading and appending the active mode's
// `.vibe.md` (including `default.vibe.md` when no profile is attached),
// resolving external tool adapters, and applying MissionProfile policies.
func BuildReflectorRequest(opts Options) (engine.ReflectorRequest, error) {
	target := strings.TrimSpace(opts.TargetPath)
	if target == "" {
		target = "."
	}
	absPath, err := filepath.Abs(target)
	if err != nil {
		return engine.ReflectorRequest{}, err
	}
	st, err := os.Stat(absPath)
	if err != nil {
		return engine.ReflectorRequest{}, fmt.Errorf("audit target: %w", err)
	}

	targetDir := absPath
	isFileTarget := !st.IsDir()
	if isFileTarget {
		targetDir = filepath.Dir(absPath)
	}

	criticIDs := opts.Critics
	if len(criticIDs) == 0 && opts.Profile != nil && len(opts.Profile.Personas) > 0 {
		criticIDs = opts.Profile.Personas
	}
	selected, err := ResolveCritics(criticIDs, opts.UserPersonas)
	if err != nil {
		return engine.ReflectorRequest{}, err
	}
	if opts.ToolsOnly {
		selected = nil
	}

	vibeMode := strings.TrimSpace(opts.ModeName)
	if opts.Profile != nil && strings.TrimSpace(opts.Profile.Name) != "" {
		vibeMode = opts.Profile.Name
	}
	if vibeMode == "" {
		vibeMode = profile.DefaultProfileName
	}
	var vibeSection string
	if opts.ProjectRoot != "" {
		vibeBody, verr := profile.ReadVibe(opts.ProjectRoot, vibeMode)
		if verr != nil {
			return engine.ReflectorRequest{}, verr
		}
		vibeSection = profile.VibePromptSection(vibeBody)
		if len(selected) > 0 && vibeSection != "" {
			selected = applyVibeSection(selected, vibeSection)
		}
	}

	tools := BuildToolSpecs(opts.ExtraTools, opts.ToolTimeout)
	if opts.Profile != nil && len(opts.Profile.Tools) > 0 {
		tools = append(tools, BuildToolSpecs(opts.Profile.Tools, opts.ToolTimeout)...)
	}

	if !opts.ToolsOnly && len(selected) == 0 && len(tools) == 0 {
		return engine.ReflectorRequest{}, errors.New("audit: nothing to run: configure critics, tools, or disable ToolsOnly")
	}
	if opts.ToolsOnly && len(tools) == 0 {
		return engine.ReflectorRequest{}, errors.New("audit: ToolsOnly requires at least one tool")
	}

	var reviser *engine.ReviserSpec
	if opts.Fix {
		prompt := strings.TrimSpace(opts.ReviserPrompt)
		if prompt == "" {
			prompt = DefaultReviserPrompt
		}
		if vibeSection != "" && !strings.Contains(prompt, "## Current vibe") {
			prompt = strings.TrimRight(prompt, "\n") + "\n\n" + vibeSection
		}
		reviser = &engine.ReviserSpec{Prompt: prompt}
		if strings.TrimSpace(opts.PostGate) != "" {
			reviser.Gate = &engine.Gate{Cmd: opts.PostGate, Timeout: opts.ToolTimeout}
		}
	}

	workdir := opts.Workdir
	if workdir == "" {
		if opts.ProjectRoot != "" {
			workdir = opts.ProjectRoot
		} else {
			workdir = targetDir
		}
	}

	env := make([]string, 0, len(opts.Env)+5)
	env = append(env, "UTA_AUDIT_TARGET="+absPath)
	if isFileTarget {
		env = append(env, "UTA_AUDIT_FILE="+absPath)
	}
	if opts.ProjectRoot != "" {
		env = append(env, "UTA_PROJECT_ROOT="+opts.ProjectRoot)
		ctxDir := opts.ContextDir
		if ctxDir == "" {
			ctxDir = filepath.Join(opts.ProjectRoot, ".uta", "context")
		}
		env = append(env,
			"UTA_CONTEXT_DIR="+ctxDir,
			"UTA_PROJECT_NAME="+opts.ProjectName,
		)
	}
	env = append(env, opts.Env...)

	maxIter := opts.MaxIterations
	if maxIter <= 0 {
		maxIter = 3
	}
	stopWhen := opts.StopWhen
	if stopWhen == "" {
		stopWhen = engine.StopAtNoHigh
	}

	inputSummary := "the codebase rooted at " + absPath
	if isFileTarget {
		inputSummary = "the contract at " + absPath
	}

	ctxDir := opts.ContextDir
	if ctxDir == "" && opts.ProjectRoot != "" {
		ctxDir = filepath.Join(opts.ProjectRoot, ".uta", "context")
	}

	req := engine.ReflectorRequest{
		Goal:            "Audit " + absPath + " for security and correctness issues.",
		InputSummary:    inputSummary,
		Critics:         selected,
		Tools:           tools,
		ToolsOnly:       opts.ToolsOnly,
		Reviser:         reviser,
		MaxIterations:   maxIter,
		StopWhen:        stopWhen,
		DefaultWorker:   opts.DefaultWorker,
		CriticTimeout:   opts.CriticTimeout,
		ReviseTimeout:   opts.ReviseTimeout,
		RunTimeout:      opts.RunTimeout,
		PreApproveTools: append([]string(nil), opts.PreApproveTools...),
		Workdir:         workdir,
		Env:             env,
		WorkflowPath:    opts.WorkflowPath,
		ContextDir:      ctxDir,
		ModeName:        opts.ModeName,
		HITL:            opts.HITL,
	}
	engine.ApplyProfileToReflector(&req, opts.Profile)
	return req, nil
}

// Run builds a ReflectorRequest from opts, bridges any profile MCP servers for
// the duration of the run, and executes it against sup.
func Run(ctx context.Context, sup *engine.Supervisor, opts Options) (engine.ReflectorResult, error) {
	if sup == nil {
		return engine.ReflectorResult{}, errors.New("audit: supervisor is required")
	}
	req, err := BuildReflectorRequest(opts)
	if err != nil {
		return engine.ReflectorResult{}, err
	}
	if opts.Profile != nil && len(opts.Profile.MCPServers) > 0 {
		_ = engine.ApplyMCPBridgeToReflector(ctx, &req, opts.Profile)
		if req.MCPConfigPath != "" {
			defer os.Remove(req.MCPConfigPath)
		}
	}
	return sup.RunReflector(ctx, req)
}

// ApplyVibeToCritics reads <projectRoot>/.uta/profiles/<modeName>.vibe.md
// (defaulting modeName to profile.DefaultProfileName when empty) and appends
// a `## Current vibe` section to each critic's prompt. Missing or blank vibe
// files leave the slice unchanged.
func ApplyVibeToCritics(projectRoot, modeName string, in []engine.CriticSpec) ([]engine.CriticSpec, error) {
	if len(in) == 0 || strings.TrimSpace(projectRoot) == "" {
		return in, nil
	}
	modeName = strings.TrimSpace(modeName)
	if modeName == "" {
		modeName = profile.DefaultProfileName
	}
	body, err := profile.ReadVibe(projectRoot, modeName)
	if err != nil {
		return in, err
	}
	section := profile.VibePromptSection(body)
	if section == "" {
		return in, nil
	}
	return applyVibeSection(in, section), nil
}

func applyVibeSection(in []engine.CriticSpec, section string) []engine.CriticSpec {
	if section == "" || len(in) == 0 {
		return in
	}
	out := make([]engine.CriticSpec, len(in))
	for i, c := range in {
		prompt := strings.TrimRight(c.Prompt, "\n")
		if prompt == "" {
			c.Prompt = section
		} else {
			c.Prompt = prompt + "\n\n" + section
		}
		out[i] = c
	}
	return out
}

// ResolvePersonas merges engine.BuiltinPersonas with optional user-defined
// personas. A user persona with the same ID overrides a built-in only when
// Force is true.
func ResolvePersonas(userPersonas []*config.Persona) map[string]engine.CriticSpec {
	out := make(map[string]engine.CriticSpec, len(engine.BuiltinPersonas)+len(userPersonas))
	for _, p := range engine.BuiltinPersonas {
		out[p.ID] = p
	}
	for _, up := range userPersonas {
		if up == nil || strings.TrimSpace(up.ID) == "" {
			continue
		}
		if _, exists := out[up.ID]; exists && !up.Force {
			continue
		}
		out[up.ID] = engine.CriticSpec{
			ID:     up.ID,
			Title:  up.Title,
			Prompt: up.Prompt,
			Worker: up.Worker,
		}
	}
	return out
}

// ResolveCritics resolves persona IDs against built-in and user personas.
// Empty ids falls back to DefaultCritics.
func ResolveCritics(ids []string, userPersonas []*config.Persona) ([]engine.CriticSpec, error) {
	reg := ResolvePersonas(userPersonas)
	if len(ids) == 0 {
		ids = DefaultCritics
	}
	out := make([]engine.CriticSpec, 0, len(ids))
	var missing []string
	for _, id := range ids {
		if c, ok := reg[id]; ok {
			out = append(out, c)
			continue
		}
		missing = append(missing, id)
	}
	if len(missing) > 0 {
		known := make([]string, 0, len(reg))
		for id := range reg {
			known = append(known, id)
		}
		sort.Strings(known)
		return nil, fmt.Errorf("unknown critic(s): %s. Available: %s", strings.Join(missing, ","), strings.Join(known, ", "))
	}
	return out, nil
}

// BuildToolSpecs parses tool identifiers ("slither", "aderyn", "forge",
// "id=cmd ...") into resolved engine.ToolSpec values.
func BuildToolSpecs(values []string, timeout time.Duration) []engine.ToolSpec {
	out := make([]engine.ToolSpec, 0, len(values))
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		var id, cmd string
		if eq := strings.IndexByte(v, '='); eq > 0 {
			id = strings.TrimSpace(v[:eq])
			cmd = strings.TrimSpace(v[eq+1:])
		} else {
			cmd = v
		}
		spec := engine.ToolSpec{ID: id, Timeout: timeout}
		if id == "" && isBuiltinToolID(cmd) {
			spec.ID = strings.ToLower(cmd)
			spec = engine.ResolveToolSpec(spec)
		} else {
			spec.Cmd = cmd
			spec.ShellMode = true
			if spec.ID == "" {
				if fields := strings.Fields(cmd); len(fields) > 0 {
					spec.ID = fields[0]
				} else {
					spec.ID = "tool"
				}
			}
			spec.Adapter = "findings"
			if spec.Timeout == 0 {
				spec.Timeout = 10 * time.Minute
			}
		}
		out = append(out, spec)
	}
	return out
}

func isBuiltinToolID(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return false
	}
	if name == "forge" {
		return true
	}
	for _, known := range engine.KnownBuiltinTools() {
		if name == known {
			return true
		}
	}
	return false
}
