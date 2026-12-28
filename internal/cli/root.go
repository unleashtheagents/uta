// Package cli wires cobra commands to the engine. Each command is a thin
// shell; all behavior lives in internal/{engine,provider,store,trajectory} so
// a future TUI or MCP-server mode can reuse it without going through cobra.
package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/orgstate"
	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/provider/builtin"
	"github.com/unleashtheagents/uta/internal/provider/declarative"
	"github.com/unleashtheagents/uta/internal/researchdb"
	"github.com/unleashtheagents/uta/internal/sandbox"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/version"
)

// exitError signals that the program should terminate with a specific exit
// code without further diagnostic output. Commands return this in place of
// calling os.Exit directly so that deferred cleanup (store close, bus
// shutdown, signal-context cancellation) runs before the process exits.
// Execute unwraps it via errors.As and calls os.Exit with the carried code.
type exitError struct{ code int }

func (e *exitError) Error() string { return fmt.Sprintf("exit %d", e.code) }

// exitWith returns a sentinel error that propagates a specific exit code up
// to Execute. The caller is responsible for printing any user-facing
// diagnostic before returning.
func exitWith(code int) error { return &exitError{code: code} }

// App is the per-invocation context: where uta is storing state, the open
// DB, the blob store, and the provider registry. Built once per command via
// newApp(). If the cwd is inside a project (a .uta/project.yaml exists
// somewhere up the tree), the App is project-scoped — DB and blobs come from
// the project state dir, not the global home. Providers always come from the
// global home (they're user-wide, not project-specific).
//
// User-defined personas (~/.uta/personas/*.yaml) are loaded at startup
// alongside provider descriptors.
type App struct {
	// GlobalHome is always $UTA_HOME or ~/.uta. Used for providers and as
	// the fallback when no project is active.
	GlobalHome string
	// StateDir is where DB and blobs actually live for this invocation.
	// Equals ProjectRoot/.uta when in a project, otherwise GlobalHome.
	StateDir string
	// ProjectRoot is the directory containing .uta/, or empty if not in a
	// project.
	ProjectRoot string
	// GitRoot is the nearest ancestor containing .git (directory or worktree
	// pointer file) when auto-detection is active, or empty outside a Git
	// repository (and when $UTA_HOME pins global mode).
	GitRoot string
	// ProjectName is the human-readable name from project.yaml, empty when
	// not in a project.
	ProjectName string
	// ContextDir is ProjectRoot/.uta/context when in a project, empty
	// otherwise. Subtasks see this as $UTA_CONTEXT_DIR.
	ContextDir string

	Store            *store.Store
	Blobs            *store.Blobs
	Registry         *provider.Registry
	AutoEnvProviders map[string]bool
	UserPersonas     []*config.Persona
	// Usage is the user-level spend guard (~/.uta/limits.yaml + usage
	// ledger), handed to every engine.Deps so caps hold across projects.
	Usage engine.UsageHook
	// Sandbox confines the commands and file tools uta runs for a model
	// (docs/sandbox.md). newApp also makes it the sandbox of the process,
	// so no command has to pass it on.
	Sandbox *sandbox.Sandbox
}

func (a *App) Close() {
	if a.Registry != nil {
		type mcpCloser interface{ CloseMCP() }
		for _, name := range a.Registry.Names() {
			if p, ok := a.Registry.Get(name); ok {
				if mc, ok := p.(mcpCloser); ok {
					mc.CloseMCP()
				}
			}
		}
	}
	if a.Sandbox != nil {
		a.Sandbox.Close()
		if sandbox.Current() == a.Sandbox {
			sandbox.SetCurrent(nil)
		}
	}
	if a.Store != nil {
		a.Store.Close()
	}
}

// sandboxFlag is the value of the root --sandbox flag.
var sandboxFlag string

// sandboxModeOverride is what the user asked for on this invocation: the
// --sandbox flag, else UTA_SANDBOX, else nothing (the rules files decide).
func sandboxModeOverride() (sandbox.Mode, error) {
	if strings.TrimSpace(sandboxFlag) != "" {
		return sandbox.ParseMode(sandboxFlag)
	}
	mode, err := sandbox.ParseMode(os.Getenv("UTA_SANDBOX"))
	if err != nil {
		return "", fmt.Errorf("UTA_SANDBOX: %w", err)
	}
	return mode, nil
}

// InProject reports whether this invocation is scoped to a project.
func (a *App) InProject() bool { return a != nil && a.ProjectRoot != "" }

// InGitRepo reports whether this invocation detected an enclosing Git repository.
func (a *App) InGitRepo() bool { return a != nil && a.GitRoot != "" }

// WorkspaceRoot returns the effective workspace root directory for workdir and
// permissions discovery: ProjectRoot when inside an initialized .uta project,
// falling back to GitRoot when inside a Git repository without
// .uta/project.yaml, or empty otherwise.
func (a *App) WorkspaceRoot() string {
	if a == nil {
		return ""
	}
	if a.ProjectRoot != "" {
		return a.ProjectRoot
	}
	return a.GitRoot
}

// EffectiveWorkdir returns explicit when non-empty, otherwise WorkspaceRoot()
// (ProjectRoot, then GitRoot), falling back to cwd.
func (a *App) EffectiveWorkdir(explicit string) string {
	if strings.TrimSpace(explicit) != "" {
		return explicit
	}
	if root := a.WorkspaceRoot(); root != "" {
		return root
	}
	cwd, _ := os.Getwd()
	return cwd
}

// findGitRoot walks up from start looking for a directory containing a .git
// directory or git-worktree/submodule .git file. Stops at the user's home
// directory or filesystem root so $HOME/.git dotfiles never turn the entire
// home directory into one workspace.
func findGitRoot(start string) (string, bool) {
	if start == "" {
		var err error
		start, err = os.Getwd()
		if err != nil {
			return "", false
		}
	}
	abs, err := filepath.Abs(start)
	if err != nil {
		return "", false
	}
	homeDir, _ := paths.UserHome()
	var resolvedHome string
	if homeDir != "" {
		resolvedHome, _ = filepath.EvalSymlinks(homeDir)
	}
	for {
		if (homeDir != "" && abs == homeDir) || (resolvedHome != "" && abs == resolvedHome) {
			return "", false
		}
		candidate := filepath.Join(abs, ".git")
		if st, err := os.Stat(candidate); err == nil && (st.IsDir() || st.Mode().IsRegular()) {
			return abs, true
		}
		parent := filepath.Dir(abs)
		if parent == abs {
			return "", false
		}
		abs = parent
	}
}

// ProjectSubtaskEnv returns the project-scoped env vars every subtask
// should see when uta is running inside a project. Returns nil when not
// in a project so callers can append unconditionally. Keep this in sync
// with the orgstate / researchdb package docs, which advertise the
// $UTA_ORG_STATE and $UTA_RESEARCH_DB names to persona authors.
func (a *App) ProjectSubtaskEnv() []string {
	if !a.InProject() {
		return nil
	}
	return []string{
		"UTA_PROJECT_ROOT=" + a.ProjectRoot,
		"UTA_CONTEXT_DIR=" + a.ContextDir,
		"UTA_PROJECT_NAME=" + a.ProjectName,
		"UTA_ORG_STATE=" + orgstate.Path(a.ContextDir),
		"UTA_RESEARCH_DB=" + researchdb.Path(a.ContextDir),
	}
}

// newApp resolves paths, opens the store (running migrations if needed), and
// builds a registry seeded with the built-in providers. Auto-detects a
// project by walking up from cwd; falls back to global home when no project
// is found.
func newApp(_ context.Context) (*App, error) {
	globalHome, err := paths.Home()
	if err != nil {
		return nil, fmt.Errorf("resolve global home: %w", err)
	}

	// Project detection: walk up from cwd. We honor $UTA_HOME by skipping
	// project detection entirely when the user has explicitly set it — that
	// preserves the v0.2 ergonomics for ad-hoc runs.
	app := &App{GlobalHome: globalHome, StateDir: globalHome}
	app.Usage = loadUsageGuard(globalHome, os.Stderr)
	if os.Getenv("UTA_HOME") == "" {
		cwd, _ := os.Getwd()
		if root, ok := paths.FindProjectRoot(cwd); ok {
			if proj, perr := config.LoadProject(root); perr == nil {
				app.ProjectRoot = root
				app.ProjectName = proj.Name
				app.StateDir = paths.ProjectStateDir(root)
				if cdir, cerr := paths.ProjectContextDir(root); cerr == nil {
					app.ContextDir = cdir
				}
			}
		}
		if gitRoot, ok := findGitRoot(cwd); ok {
			app.GitRoot = gitRoot
		}
	}

	sandboxMode, err := sandboxModeOverride()
	if err != nil {
		return nil, err
	}
	app.Sandbox = sandbox.New(sandbox.Options{
		Mode:     sandboxMode,
		UTAHome:  globalHome,
		StateDir: app.StateDir,
		Warn:     func(msg string) { fmt.Fprintln(os.Stderr, "[uta] "+msg) },
	})
	sandbox.SetCurrent(app.Sandbox)

	st, err := store.Open(paths.DB(app.StateDir))
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	// Every session this process creates is sealed with who started it and
	// how (docs/ledger.md). Resolved on first use, so commands that start no
	// session never ask git.
	st.SetPrincipal(func() store.Principal {
		dir := app.EffectiveWorkdir("")
		who := principal.Default(dir)
		return store.Principal{ID: who.ID, Source: who.Source, Surface: who.Surface}
	})
	blobsDir, err := paths.Blobs(app.StateDir)
	if err != nil {
		st.Close()
		return nil, err
	}
	if _, err := paths.ProvidersDir(globalHome); err != nil {
		st.Close()
		return nil, err
	}

	reg := provider.NewRegistry()
	disabled := disabledProviderSet()
	if !disabled["agy"] {
		if err := reg.Register(&builtin.Agy{}, false); err != nil {
			st.Close()
			return nil, err
		}
	}
	chatSessDir := filepath.Join(app.StateDir, "chat_sessions")
	if !disabled["claude"] {
		if err := reg.Register(&builtin.Claude{}, false); err != nil {
			st.Close()
			return nil, err
		}
	}
	if !disabled["codex"] {
		if err := reg.Register(&builtin.Codex{}, false); err != nil {
			st.Close()
			return nil, err
		}
	}
	if !disabled["gemini"] {
		if err := reg.Register(&builtin.Gemini{}, false); err != nil {
			st.Close()
			return nil, err
		}
	}
	if !disabled["nebius"] {
		if err := reg.Register(&builtin.Nebius{SessionDir: chatSessDir}, false); err != nil {
			st.Close()
			return nil, err
		}
	}

	autoEnv := map[string]bool{}
	for _, ep := range builtin.AutoEnvProviders() {
		if disabled[strings.ToLower(ep.Name())] {
			continue
		}
		ep.SessionDir = chatSessDir
		if err := reg.Register(ep, false); err == nil {
			autoEnv[strings.ToLower(ep.Name())] = true
		}
	}
	app.AutoEnvProviders = autoEnv

	// Declarative providers from <globalHome>/providers/*.yaml: agent CLIs
	// and OpenAI-compatible model endpoints. Errors are non-fatal — we warn
	// but don't abort startup over a malformed descriptor.
	provsDir, _ := paths.ProvidersDir(globalHome)
	descriptors, descErrs := config.LoadProvidersDir(provsDir)
	for _, e := range descErrs {
		fmt.Fprintln(os.Stderr, "warn: provider descriptor:", e)
	}
	for _, d := range descriptors {
		lowName := strings.ToLower(d.Name)
		if disabled[lowName] {
			continue
		}
		p, err := declarative.Build(d)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warn: provider %s: %v\n", d.Name, err)
			continue
		}
		if oai, ok := p.(*builtin.OpenAICompatible); ok && oai.SessionDir == "" {
			oai.SessionDir = chatSessDir
		}
		if err := reg.Register(p, d.Force || autoEnv[lowName]); err != nil {
			fmt.Fprintf(os.Stderr, "warn: register %s: %v\n", d.Name, err)
		} else {
			delete(autoEnv, lowName)
		}
	}

	// User-defined personas under <globalHome>/personas/.
	personasDir, _ := config.PersonasDir(globalHome)
	personas, personaErrs := config.LoadPersonasDir(personasDir)
	for _, e := range personaErrs {
		fmt.Fprintln(os.Stderr, "warn: persona:", e)
	}

	app.Store = st
	app.Blobs = store.NewBlobs(blobsDir)
	app.Registry = reg
	app.UserPersonas = personas
	return app, nil
}

const zeroProviderOnboardingText = `Welcome to uta — 0 providers detected, and zero API keys are needed to try it right now!
  1. Run right now (zero keys):  uta demo
  2. Connect an agent or key:    uta setup   (or install claude / agy / codex / gemini)`

// NewRootCmd builds and returns the root `uta` Cobra command tree.
func NewRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "uta",
		Short: "unleash the agents — AI Director & multi-agent CLI orchestrator",
		Long: `uta — unleash the agents (pure-Go AI Director & multi-agent orchestrator).

Core daily commands:
  uta demo                 Zero-key 15-second tour (DAG, worktrees, sentinel, ledger)
  uta setup                Configure Nebius/OpenAI/Anthropic keys & spend caps
  uta run -g "<goal>"      Decompose a goal into a DAG, fan out, verify, synthesize
  uta shell                Interactive AI Director REPL (default when run bare in a TTY)
  uta pr / uta issue       Autonomous branch-to-PR, GitHub Issue-to-PR, and CI watch
  uta undo [--diff]        Preview or roll back workspace changes from a run
  uta serve --web --open   Live SSE Web Mission Control (+ --acp / --mcp / --mcp-http)
  uta sessions / ledger    Inspect recorded runs, trajectories, and SHA-256 hash chains`,
		Version:       version.String(),
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().String("log-level", "info", "log level: debug|info|warn|error")
	root.PersistentFlags().Bool("no-color", false, "disable ANSI colors")
	// Note: no backticks in the usage string — cobra renders backticked text
	// as the flag's type placeholder ("--mode uta mode list").
	root.PersistentFlags().StringVar(&sandboxFlag, "sandbox", "", "confine the commands agents run: off, auto or require (default auto; also UTA_SANDBOX; see 'uta sandbox')")
	root.PersistentFlags().String("mode", "", "MissionProfile name (see 'uta mode list'). When set, the profile's env is merged in and its allowed_tools restricts --pre-approve.")

	// Group commands so `uta --help` reads as a guided menu instead of a
	// flat list of all subcommands. addTo assigns the group id and registers.
	addTo := func(groupID string, cmds ...*cobra.Command) {
		for _, c := range cmds {
			c.GroupID = groupID
			root.AddCommand(c)
		}
	}
	root.AddGroup(
		&cobra.Group{ID: "start", Title: "Getting Started:"},
		&cobra.Group{ID: "orchestrate", Title: "Run & Orchestrate:"},
		&cobra.Group{ID: "inspect", Title: "Inspect & Analyze:"},
		&cobra.Group{ID: "workspace", Title: "Workspace & Steering:"},
		&cobra.Group{ID: "data", Title: "Memory & Data:"},
		&cobra.Group{ID: "integrate", Title: "Integrations:"},
	)
	shellCmd := newShellCmd()
	addTo("start", newHelloCmd(), newDemoCmd(), newSetupCmd(), newDoctorCmd(), newInitCmd(), newAuthCmd(), newLimitsCmd(), newProvidersCmd(), newNebiusCmd())
	addTo("orchestrate", newRunCmd(), newPRCmd(), newIssueCmd(), shellCmd, newMissionCmd(), newResumeCmd(), newUndoCmd(), newWorkspacesCmd(), newDiscussCmd(), newImproveCmd(), newOptimizeCmd(), newAuditCmd(), newEvalCmd(), newShadowCmd(), newHITLCmd())
	addTo("inspect", newSessionsCmd(), newTrajectoryCmd(), newLedgerCmd(), newReplayCmd(), newBenchCmd(), newPerfCmd(), newDashCmd())
	addTo("workspace", newProjectCmd(), newCtxCmd(), newThreadCmd(), newModeCmd(), newVibeCmd(), newSkillsCmd(), newPermissionsCmd(), newSandboxCmd())
	addTo("data", newMemoryCmd(), newRecallCmd(), newIdeasCmd(), newExportDBCmd(), newImportCmd())
	addTo("integrate", newServeCmd())
	// A bare `uta` in a terminal is the product, not a help page: run the
	// first-run setup if nothing is configured, then open the shell. When 0
	// providers are detected, lead with a friendly 3-line zero-key onboarding
	// prompt pointing directly to `uta demo` and `uta setup`. Piped or
	// scripted invocations still get the help text and exit 0.
	root.RunE = func(cmd *cobra.Command, args []string) error {
		interactive := isInteractive(cmd.InOrStdin(), cmd.OutOrStdout())
		app, err := newApp(cmd.Context())
		if err != nil {
			if !shouldOpenShell(interactive, args) {
				return cmd.Help()
			}
			return err
		}
		available := availableProviders(app.Registry.Names(), app.Registry.DetectAll(cmd.Context()))
		if !shouldOpenShell(interactive, args) {
			app.Close()
			if len(args) == 0 && len(available) == 0 && strings.TrimSpace(os.Getenv("NEBIUS_API_KEY")) == "" {
				fmt.Fprintln(cmd.OutOrStdout(), zeroProviderOnboardingText)
				fmt.Fprintln(cmd.OutOrStdout())
			}
			return cmd.Help()
		}
		if len(available) == 0 && strings.TrimSpace(os.Getenv("NEBIUS_API_KEY")) == "" {
			fmt.Fprintln(cmd.OutOrStdout(), zeroProviderOnboardingText)
			fmt.Fprintln(cmd.OutOrStdout())
		}
		ran, err := maybeFirstRunSetup(cmd, app, available)
		app.Close()
		if err != nil {
			return err
		}
		if ran && strings.TrimSpace(os.Getenv("NEBIUS_API_KEY")) == "" && len(available) == 0 {
			fmt.Fprintln(cmd.ErrOrStderr(), zeroProviderOnboardingText)
			return nil
		}
		return shellCmd.RunE(cmd, nil)
	}
	root.SetHelpCommandGroupID("start")
	root.SetCompletionCommandGroupID("integrate")
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	return root
}

// Execute is the entrypoint called from cmd/uta/main.go.
func Execute() {
	root := NewRootCmd()
	if err := root.Execute(); err != nil {
		var ee *exitError
		if errors.As(err, &ee) {
			os.Exit(ee.code)
		}
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// disabledProviderSet parses UTA_DISABLED_PROVIDERS — a comma-separated,
// case-insensitive list of provider names the operator wants uta to ignore
// even though their binaries are installed (e.g. "gemini" when there are no
// Gemini credits to spend). A disabled provider is never registered: it does
// not appear in `uta providers`, is not offered as a worker, and is never
// auto-picked by defaults like `uta discuss`'s first-two-available rule.
func disabledProviderSet() map[string]bool {
	out := map[string]bool{}
	for _, n := range strings.Split(os.Getenv("UTA_DISABLED_PROVIDERS"), ",") {
		if n = strings.ToLower(strings.TrimSpace(n)); n != "" {
			out[n] = true
		}
	}
	return out
}
