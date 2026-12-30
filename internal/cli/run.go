package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/privacy"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/redact"
	"github.com/unleashtheagents/uta/internal/sandbox"
	"github.com/unleashtheagents/uta/internal/state"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

// handoffDepthLimit picks the effective depth cap for a handoff chain.
// A profile may override the default via MissionProfile.MaxHandoffDepth;
// zero (the field's zero value) means "use the orchestrator default"
// from profile.DefaultMaxHandoffDepth. The profile loader enforces the
// upper bound (profile.MaxHandoffDepthHardLimit) at validation time, so
// nothing here needs to clamp.
func handoffDepthLimit(req engine.RunRequest) int {
	if req.MaxHandoffDepth > 0 {
		return req.MaxHandoffDepth
	}
	return profile.DefaultMaxHandoffDepth
}

// runRunnerRegistry returns the sandbox runner registry consulted by
// `uta run --runner`. Overridable in tests for deterministic runner checks.
var runRunnerRegistry = sandbox.DefaultRunnerRegistry

func newRunCmd() *cobra.Command {
	var (
		goal                string
		workerName          string
		plannerName         string
		synthName           string
		runnerName          string
		compactOver         int
		maxParallel         int
		maxSubtasks         int
		subtaskTimeout      time.Duration
		runTimeout          time.Duration
		failFast            bool
		yes                 bool
		direct              bool
		printAnswer         bool
		printJSONL          bool
		preApprove          []string
		fallbackWorkers     []string
		workdir             string
		workflowFile        string
		planFile            string
		strategyFlag        string
		maxWallSeconds      int
		resumeSession       string
		verifyCmd           string
		verifyRetries       int
		goalLoop            bool
		goalMaxIter         int
		peerMailbox         bool
		budgetUSD           float64
		budgetTokens        int64
		plannerScout        bool
		heterogeneous       bool
		planStudio          bool
		privacyShield       string
		privacyAutoDownload bool
		guardFlags          verifyGuardFlags
		isoFlags            isolationFlags
	)

	cmd := &cobra.Command{
		Use:   "run",
		Short: "decompose a goal, fan it out to agent providers, and synthesize the result",
		Example: `  # orchestrate a goal with the first detected provider (interactive pick)
  uta run -g "summarize the architecture of this repo"

  # non-interactive: pin the worker, skip prompts
  uta run -g "add table tests for internal/paths" --worker claude -y

  # drive a workflow file, stream events as JSONL
  uta run -f uta.yaml --print-jsonl

  # parallel workers, each in its own git worktree; changes merge back on success
  uta run -g "add table tests for every package under internal/" --worker claude --isolate

  # re-enter a crashed/cancelled session (completed subtasks are not re-paid)
  uta run --resume-session 1a2b3c4d`,
		RunE: func(cmd *cobra.Command, args []string) error {
			var preSet []engine.SubtaskSpec
			var skipSynth bool
			var workflowGoal string
			var planGoal string
			var planVerifyCmds []string
			var workflowEnv []string
			var workflowIsolation *config.WorkflowIsolation
			var workflowFallback config.FallbackConfig
			var workflowRedactPII bool

			if workflowFile != "" && strings.TrimSpace(planFile) != "" {
				return errors.New("--plan-file cannot be combined with -f/--file")
			}

			if strings.TrimSpace(planFile) != "" {
				art, err := engine.LoadPlanArtifact(strings.TrimSpace(planFile))
				if err != nil {
					return fmt.Errorf("load plan file %q: %w", planFile, err)
				}
				planGoal = engine.PlanArtifactToRunGoal(art)
				preSet = engine.CloneSubtaskSpecs(art.Subtasks)
				planVerifyCmds = append([]string(nil), art.VerifyCommands...)
				if !cmd.Flags().Changed("verify") && strings.TrimSpace(verifyCmd) == "" && len(planVerifyCmds) > 0 {
					verifyCmd = joinVerifyCommands(planVerifyCmds)
				}
			}

			if workflowFile != "" {
				wf, err := config.LoadWorkflow(workflowFile)
				if err != nil {
					return err
				}
				workflowGoal = wf.Goal
				workflowIsolation = &wf.Defaults.Isolation
				workflowFallback = wf.Fallback
				workflowRedactPII = wf.RedactPII
				if workerName == "" {
					workerName = wf.Defaults.Worker
				}
				if plannerName == "" {
					plannerName = wf.Defaults.Planner
				}
				if synthName == "" {
					synthName = wf.Synthesis.Worker
				}
				if maxParallel == 0 || maxParallel == 4 { // 4 is the flag default; let YAML win if it sets something
					if wf.Defaults.MaxParallel > 0 {
						maxParallel = wf.Defaults.MaxParallel
					}
				}
				if maxSubtasks == 0 || maxSubtasks == 6 {
					if wf.Defaults.MaxSubtasks > 0 {
						maxSubtasks = wf.Defaults.MaxSubtasks
					}
				}
				if wf.Defaults.SubtaskTimeout > 0 {
					subtaskTimeout = wf.Defaults.SubtaskTimeout
				}
				if wf.Defaults.Timeout > 0 {
					runTimeout = wf.Defaults.Timeout
				}
				if workdir == "" {
					workdir = wf.Defaults.Workdir
				}
				if len(preApprove) == 0 {
					preApprove = wf.Defaults.PreApprove
				}
				if strings.EqualFold(wf.Synthesis.Mode, "skip") {
					skipSynth = true
				}
				if compactOver == 0 && wf.Synthesis.CompactOver > 0 {
					compactOver = wf.Synthesis.CompactOver
				}
				if strategyFlag == "" {
					strategyFlag = wf.InferStrategy()
				}
				if wf.Budget.MaxWallSeconds > 0 {
					maxWallSeconds = wf.Budget.MaxWallSeconds
				}
				if len(wf.Env) > 0 {
					keys := make([]string, 0, len(wf.Env))
					for k := range wf.Env {
						keys = append(keys, k)
					}
					sort.Strings(keys)
					for _, k := range keys {
						workflowEnv = append(workflowEnv, k+"="+wf.Env[k])
					}
				}
				for i, st := range wf.Subtasks {
					id := st.ID
					if id == "" {
						id = fmt.Sprintf("s%d", i+1)
					}
					title := st.Title
					if title == "" {
						title = id
					}
					spec := engine.SubtaskSpec{
						ID: id, Title: title, Prompt: st.Prompt, Worker: st.Worker, Needs: st.Needs,
						Timeout: st.Timeout, Isolation: st.Isolation,
					}
					if st.Gate != nil {
						spec.Gate = &engine.Gate{
							Cmd:           st.Gate.Cmd,
							Timeout:       st.Gate.Timeout,
							RetryProducer: st.Gate.RetryProducer,
							MaxRetries:    st.Gate.MaxRetries,
						}
					}
					preSet = append(preSet, spec)
				}
			}

			if strings.TrimSpace(goal) == "" && len(args) > 0 {
				goal = strings.Join(args, " ")
			}
			if strings.TrimSpace(goal) == "" {
				goal = workflowGoal
			}
			if strings.TrimSpace(goal) == "" {
				goal = planGoal
			}
			if strings.TrimSpace(goal) == "" && resumeSession == "" {
				return errors.New("--goal/-g is required (or pass via -f workflow.yaml, --plan-file, as positional args, or use --resume-session)")
			}
			if resumeSession != "" && (goal != "" || workflowFile != "" || strings.TrimSpace(planFile) != "") {
				return errors.New("--resume-session recovers the prior session's goal and plan; don't combine it with --goal, -f, or --plan-file")
			}
			if cmd.Flags().Changed("goal-max-iterations") && goalMaxIter <= 0 {
				return errors.New("--goal-max-iterations must be >= 1")
			}
			if strings.TrimSpace(privacyShield) != "" {
				if _, perr := privacy.ParseMode(privacyShield); perr != nil {
					return fmt.Errorf("invalid --privacy-shield %q: %w", privacyShield, perr)
				}
			}

			selectedRunnerKey := strings.ToLower(strings.TrimSpace(runnerName))
			if selectedRunnerKey == "" {
				selectedRunnerKey = "local"
			}
			runnerReg := runRunnerRegistry()
			selectedRunner, rerr := runnerReg.Get(selectedRunnerKey)
			if rerr != nil {
				return fmt.Errorf("invalid --runner %q: %w (run 'uta teleport runners' to list supported backends)", runnerName, rerr)
			}
			if selectedRunnerKey != "local" {
				avail, reason := selectedRunner.Available(cmd.Context())
				if !avail {
					detail := strings.TrimSpace(reason)
					if detail == "" {
						detail = "backend is not configured or unavailable"
					}
					return fmt.Errorf("runner %q is unavailable: %s (run 'uta teleport runners' to inspect runner setup)", selectedRunner.Name(), detail)
				}
				defer func() { _ = selectedRunner.Close() }()
			}

			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()

			// Crash recovery: rebuild the request from the unfinished
			// session — completed subtasks become prior outcomes (not
			// re-run), the remainder re-executes. The recovered goal /
			// worker / mode flow into the normal path below so profile
			// preamble, MCP bridge, and rendering behave identically to
			// a fresh run.
			var priorOutcomes []engine.SubtaskOutcome
			if resumeSession != "" {
				// Accept the short ids `uta sessions` prints.
				resolved, rerr := app.Store.ResolveSessionID(resumeSession)
				if rerr != nil {
					return rerr
				}
				resumeSession = resolved
				recovered, info, rerr := engine.BuildResumeRunRequest(app.Store, app.Blobs, resumeSession)
				if rerr != nil {
					return rerr
				}
				goal = recovered.Goal
				if workerName == "" {
					workerName = recovered.WorkerName
				}
				if plannerName == "" {
					plannerName = recovered.PlannerName
				}
				if strategyFlag == "" && recovered.Strategy != "" {
					strategyFlag = recovered.Strategy
				}
				if modeName := strings.TrimSpace(recovered.ModeName); modeName != "" && !cmd.Flags().Changed("mode") {
					if curMode, _ := cmd.Flags().GetString("mode"); strings.TrimSpace(curMode) == "" {
						if serr := cmd.Flags().Set("mode", modeName); serr != nil {
							return fmt.Errorf("restore session mode %q: %w", modeName, serr)
						}
					}
				}
				preSet = recovered.PreSetSubtasks
				priorOutcomes = recovered.PriorOutcomes
				fmt.Fprintf(cmd.ErrOrStderr(),
					"[uta] resuming run %s (%s): %d completed subtask(s) recovered, %d to re-run\n",
					shortID(info.PriorSessionID), info.PriorStatus, info.Completed, info.Rerun)
			}

			detections := app.Registry.DetectAll(cmd.Context())
			available := availableProviders(app.Registry.Names(), detections)
			if len(available) == 0 {
				fmt.Fprintln(cmd.ErrOrStderr(), errNoProviders)
				return exitWith(3)
			}

			if workerName == "" || strings.EqualFold(workerName, "auto") {
				workerName = defaultWorker(available)
				fmt.Fprintf(cmd.ErrOrStderr(), "[uta] worker=%s (auto-selected; --worker to override)\n", workerName)
			} else if workflowFile != "" && !cmd.Flags().Changed("worker") && !containsString(available, workerName) {
				if _, registered := app.Registry.Get(workerName); registered {
					fallback := defaultWorker(available)
					fmt.Fprintf(cmd.ErrOrStderr(), "[uta] workflow worker %q not detected; auto-selecting %q\n", workerName, fallback)
					if plannerName == workerName && !cmd.Flags().Changed("planner") {
						plannerName = fallback
					}
					if synthName == workerName && !cmd.Flags().Changed("synth") {
						synthName = fallback
					}
					workerName = fallback
				}
			}
			if !containsString(available, workerName) {
				det := detections[workerName]
				return fmt.Errorf("provider %q is not available: %s", workerName, firstNonEmptyStr(det.Notes, "not detected"))
			}

			ctx, cancel := signalContext(cmd.Context())
			defer cancel()

			bus := trajectory.NewBus()
			defer bus.Shutdown()

			// Project context: subtasks see the project's root + shared context
			// dir as env vars, and the project root becomes the default workdir.
			// Workflow-declared env comes first so the project-context vars,
			// appended last, win on duplicate keys (later entries override
			// earlier ones in os/exec's env handling).
			subtaskEnv := append(workflowEnv, app.ProjectSubtaskEnv()...)
			if selectedRunnerKey != "local" {
				subtaskEnv = append(subtaskEnv, "UTA_RUNNER="+selectedRunner.Name())
				if !printJSONL {
					fmt.Fprintf(cmd.ErrOrStderr(), "[uta] runner=%s (%s)\n", selectedRunner.Name(), formatRunnerCaps(selectedRunner.Capabilities()))
				}
			}
			rtCfg := loadResolvedRuntimeConfig(app, workflowFallback, workflowRedactPII, subtaskEnv, cmd.ErrOrStderr())
			subtaskEnv = applyRuntimeEnvFlags(subtaskEnv, rtCfg)
			fallbackRouter := engine.NewFallbackRouter(app.Registry, rtCfg.Fallback, subtaskEnv)

			noColor, _ := cmd.Flags().GetBool("no-color")

			// Optional live JSONL pipe.
			var liveDone chan struct{}
			if printJSONL {
				liveDone = make(chan struct{})
				ch := bus.Subscribe(256)
				go streamJSONLWithOptions(cmd.OutOrStdout(), ch, liveDone, rtCfg.RedactPII)
			}

			// Friendly progress to stderr unless we're streaming JSONL or -y CI mode chose silence.
			var renderDone <-chan struct{}
			if !printJSONL {
				rdr := NewRenderer(cmd.ErrOrStderr(), noColor)
				rdr.ShowGoal(goal, workerName)
				renderDone = rdr.Subscribe(bus)
			}

			if app.InProject() && workdir == "" {
				workdir = app.ProjectRoot
			}
			recorder := trajectory.NewRecorder(app.Store)
			deps := engine.Deps{
				Store:          app.Store,
				Blobs:          app.Blobs,
				Recorder:       recorder,
				Bus:            bus,
				Registry:       app.Registry,
				Usage:          app.Usage,
				FallbackRouter: fallbackRouter,
				Memory:         memory.NewFromEnv(app.Store.DB),
				Whiteboard:     whiteboard.New(app.Store.DB),
				Hooks:          newHooksManager(app, workdir, cmd.ErrOrStderr()),
			}
			sup := engine.New(deps)

			refDir := workdir
			if refDir == "" {
				refDir, _ = os.Getwd()
			}
			if expanded, attached := expandFileRefs(goal, refDir); len(attached) > 0 {
				goal = expanded
				fmt.Fprintf(cmd.ErrOrStderr(), "[uta] attached %s\n", strings.Join(attached, ", "))
			}
			if yes && len(preApprove) == 0 {
				preApprove = []string{"*"}
			}

			setTerminalTitle(cmd.OutOrStdout(), "uta — "+titleGoal(goal))
			emitWarpAgentEvent(cmd.OutOrStdout(), warpAgentEvent{
				Event: "session_start",
				Cwd:   workdir,
				Query: goal,
			})

			var specialists []engine.WorkerSpecialist
			if heterogeneous && len(available) >= 2 {
				specialists = buildSpecialistRoster(available, detections)
			}

			req := engine.RunRequest{
				Goal:                 goal,
				WorkerName:           workerName,
				PlannerName:          plannerName,
				SynthName:            synthName,
				MaxParallel:          maxParallel,
				MaxSubtasks:          maxSubtasks,
				SubtaskTimeout:       subtaskTimeout,
				RunTimeout:           runTimeout,
				FailFast:             failFast,
				PreApproveTools:      preApprove,
				Workdir:              workdir,
				WorkflowPath:         workflowFile,
				PreSetSubtasks:       preSet,
				PriorOutcomes:        priorOutcomes,
				ResumedFromSession:   resumeSession,
				SkipSynthesis:        skipSynth,
				CompactOutputsOver:   compactOver,
				Strategy:             strategyFlag,
				Env:                  subtaskEnv,
				MaxWallSeconds:       maxWallSeconds,
				FallbackWorkers:      config.ParseFallbackWorkers(strings.Join(fallbackWorkers, ",")),
				PlannerScout:         plannerScout,
				AvailableSpecialists: specialists,
				Isolation:            isoFlags.resolve(cmd, app, workflowIsolation),
				EnablePeerMailbox:    peerMailbox,
				PrivacyShield:        strings.TrimSpace(privacyShield),
				PrivacyAutoDownload:  privacyAutoDownload,
			}
			if goalLoop {
				var evidencePaths []string
				for _, sp := range preSet {
					for _, f := range sp.FilesTouched {
						if f = strings.TrimSpace(f); f != "" {
							evidencePaths = append(evidencePaths, f)
						}
					}
				}
				req.GoalLoop = &engine.GoalLoopPolicy{
					Enabled:              true,
					MaxIterations:        goalMaxIter,
					RequireVerifyCmd:     strings.TrimSpace(verifyCmd),
					RequireEvidencePaths: dedupeCLIPlanStrings(evidencePaths),
				}
			}
			if planStudio && !yes && !direct {
				req.ApprovePlan = func(ctx context.Context, p engine.Plan) (engine.Plan, error) {
					return runPlanStudio(ctx, cmd.InOrStdin(), cmd.ErrOrStderr(), workerName, available, p)
				}
			}
			if direct {
				if len(preSet) > 0 {
					return errors.New("--direct cannot be combined with a workflow file or --plan-file that defines subtasks")
				}
				applyDirectMode(&req)
				if req.Isolation.Enabled() {
					fmt.Fprintln(cmd.ErrOrStderr(), "[uta] note: --direct with isolation runs this turn in a workspace; follow-up turns (uta resume) run in the working directory, and CLI providers such as claude cannot continue a conversation that started elsewhere")
				}
			}

			preamble, err := applyOrchestrationPreamble(ctx, orchestrationPreambleConfig{
				Cmd:             cmd,
				App:             app,
				Bus:             bus,
				Recorder:        recorder,
				Cancel:          cancel,
				Workdir:         workdir,
				BudgetWallClock: time.Duration(maxWallSeconds) * time.Second,
				AutoApprove:     yes,
				Surface:         principal.SurfaceCLI,
			}, forRunRequest(&req))
			if err != nil {
				return err
			}
			defer preamble.Close()
			if preamble.Hooks != nil {
				sup.Hooks = preamble.Hooks
			}
			mode := preamble.Mode

			if budgetUSD > 0 {
				cents := int64(budgetUSD * 100)
				if float64(cents) < budgetUSD*100 {
					cents++
				}
				if cents < 1 {
					cents = 1
				}
				req.MaxUSDCents = cents
			}
			if budgetTokens > 0 {
				req.MaxTokens = budgetTokens
			}

			if f, ok := cmd.InOrStdin().(*os.File); ok {
				restore := suppressEcho(f)
				defer restore()
			}

			runStart := time.Now()
			// Workflow gates get the same protection as --verify: a retry
			// that weakens the checks is undone and does not pass the gate.
			gateRules, gerr := guardFlags.rules(app, workdir)
			if gerr != nil {
				return gerr
			}
			req.GateGuard = gateRules

			result, runErr := sup.Run(ctx, req)

			// Record this session against the active thread (if any) so
			// `uta resume` with no args can pick up where the user left
			// off. Best-effort — a state.json failure should not derail a
			// successful run.
			if result.SessionID != "" {
				if terr := state.TouchActiveSession(app.StateDir, result.SessionID); terr != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "warn: update active thread:", terr)
				}
			}

			// Handoff chain: when the active profile declares OnComplete
			// and the run finished cleanly, evaluate handoffs and chain a
			// follow-up Run for the first matching target. The chain
			// reuses the same bus + recorder so live subscribers see
			// every event from every link in chronological order.
			if runErr == nil && mode != nil && len(mode.OnComplete) > 0 {
				result = runHandoffChain(ctx, cmd, app, sup, mode, req, result)
			}

			// Per-mode retrospective: every Nth completed session in a
			// mode triggers a synthesis pass that writes a markdown under
			// <project>/.uta/context/retrospectives/. No-op when the
			// profile has retrospective_every: 0, or when not inside a
			// project.
			if result.SessionID != "" && mode != nil && mode.RetrospectiveEvery > 0 && app.InProject() {
				maybeWriteRetrospective(ctx, cmd, app, recorder, bus, mode, req, result)
			}

			preamble.Close()
			bus.Shutdown()
			if liveDone != nil {
				<-liveDone
			}
			if renderDone != nil {
				<-renderDone
			}

			if runErr != nil {
				emitWarpAgentEvent(cmd.OutOrStdout(), warpAgentEvent{
					Event:     "stop_failure",
					SessionID: result.SessionID,
					Cwd:       workdir,
					Query:     goal,
				})
				if errors.Is(runErr, context.Canceled) {
					fmt.Fprintln(cmd.ErrOrStderr(), "cancelled.")
					printRecoveryHint(cmd.ErrOrStderr(), result)
					return exitWith(130)
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "run failed: %v\n", runErr)
				printRecoveryHint(cmd.ErrOrStderr(), result)
				if result.Status == "failed" {
					return exitWith(4)
				}
				return runErr
			}

			finalAnswer := result.FinalAnswer
			if (rtCfg.RedactPII || preamble.RuntimeConfig.RedactPII) && finalAnswer != "" {
				finalAnswer, _ = redact.RedactAll(finalAnswer, true)
			}

			emitWarpAgentEvent(cmd.OutOrStdout(), warpAgentEvent{
				Event:     "stop",
				SessionID: result.SessionID,
				Cwd:       workdir,
				Query:     goal,
				Response:  finalAnswer,
			})

			if printAnswer || (!printJSONL) {
				if finalAnswer != "" {
					printWrapped(cmd.OutOrStdout(), finalAnswer)
				}
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "\n[uta] session %s status=%s subtasks=%d duration=%s%s\n",
				result.SessionID, result.Status, len(result.Subtasks),
				time.Since(runStart).Round(time.Second), sessionUsageSummary(app, result.SessionID, result.Subtasks))
			for _, line := range modelFooterLines(app, result.SessionID) {
				fmt.Fprintln(cmd.ErrOrStderr(), line)
			}

			if result.Status == "partial" {
				return exitWith(5)
			}

			// --verify: run a check (tests/build) in the workdir and, on
			// failure, feed the output back to the worker for a bounded
			// repair loop. Test-in-the-loop is the biggest quality
			// equalizer for weaker local models — ground truth compensates
			// for what the model guesses wrong.
			if strings.TrimSpace(verifyCmd) != "" && !goalLoop {
				guard, gerr := guardFlags.build(app, workdir)
				if gerr != nil {
					return gerr
				}
				ok := runVerifyRepair(ctx, verifyConfig{
					guard:         guard,
					cmd:           verifyCmd,
					maxRepairs:    verifyRetries,
					workdir:       workdir,
					worker:        workerName,
					env:           req.Env,
					timeout:       subtaskTimeout,
					noColor:       noColor,
					app:           app,
					stdin:         cmd.InOrStdin(),
					out:           cmd.OutOrStdout(),
					errw:          cmd.ErrOrStderr(),
					preApprove:    req.PreApproveTools,
					allowedTools:  req.AllowedTools,
					deniedTools:   req.DeniedTools,
					mcpConfigPath: req.MCPConfigPath,
					modeName:      req.ModeName,
					toolGate:      preamble.ToolGate,
				})
				if !ok {
					return exitWith(6)
				}
			}
			return nil
		},
	}

	cmd.Flags().StringVarP(&goal, "goal", "g", "", "the goal to orchestrate")
	cmd.Flags().StringVar(&workerName, "worker", "", "default worker provider (claude|gemini|...)")
	cmd.Flags().StringVar(&runnerName, "runner", "local", "execution sandbox runner backend (local|docker-sbx|sprites|e2b|ssh)")
	cmd.Flags().StringVar(&plannerName, "planner", "", "planner provider (defaults to worker)")
	cmd.Flags().StringVar(&synthName, "synth", "", "synthesizer provider (defaults to worker)")
	cmd.Flags().IntVar(&compactOver, "compact-over", 0, "compact subtask outputs longer than N chars with the synthesizer's compact tier (nebius: Nemotron 3 Nano) before synthesis; 0 = off")
	cmd.Flags().IntVar(&maxParallel, "max-parallel", 4, "maximum concurrent subtasks")
	cmd.Flags().IntVar(&maxSubtasks, "max-subtasks", 6, "hard cap on subtasks the planner may propose")
	cmd.Flags().DurationVar(&subtaskTimeout, "subtask-timeout", 10*time.Minute, "per-subtask timeout")
	cmd.Flags().DurationVar(&runTimeout, "timeout", 30*time.Minute, "overall run timeout")
	cmd.Flags().BoolVar(&failFast, "fail-fast", false, "abort the run on the first subtask failure")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "auto-approve interactive tool prompts (explicit deny rules, sentinel, and sandbox still enforce)")
	cmd.Flags().Float64Var(&budgetUSD, "budget-usd", 0, "hard dollar ceiling for this run in USD (e.g. 0.50); 0 = uncapped")
	cmd.Flags().Int64Var(&budgetTokens, "budget-tokens", 0, "hard cumulative input+output token ceiling for this run; 0 = uncapped")
	cmd.Flags().BoolVar(&plannerScout, "scout", false, "grant the planner read-only repository exploration tools before DAG decomposition")
	cmd.Flags().BoolVar(&heterogeneous, "heterogeneous", false, "let the AI Director route subtasks across all detected specialist providers")
	cmd.Flags().BoolVar(&planStudio, "plan", false, "open interactive Director Plan Studio to inspect/edit workers, verify gates, or drop subtasks before execution")
	cmd.Flags().BoolVar(&direct, "direct", false, "no planner, no synthesis: the goal goes to one worker with tools (resume the session to continue the conversation)")
	cmd.Flags().BoolVar(&printAnswer, "print", false, "print the final answer to stdout (default if no other --print* is set)")
	cmd.Flags().BoolVar(&printJSONL, "print-jsonl", false, "stream every trajectory event to stdout as JSONL")
	cmd.Flags().StringSliceVar(&preApprove, "pre-approve", nil, "comma-separated tools the worker may use without prompting (provider-specific)")
	cmd.Flags().StringSliceVar(&fallbackWorkers, "fallback", nil, "comma-separated fallback worker chain on auth/quota/transport/429/5xx errors (overrides UTA_FALLBACK_WORKERS)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "working directory exposed to the worker (defaults to CWD)")
	cmd.Flags().StringVarP(&workflowFile, "file", "f", "", "load a uta.yaml workflow file (flags can still override its fields)")
	cmd.Flags().StringVar(&planFile, "plan-file", "", "load a saved .uta/plans/<slug>.md plan artifact (goal, subtasks, and default --verify)")
	cmd.Flags().StringVar(&strategyFlag, "strategy", "", "orchestration strategy: fanout (parallel, default) or dag (with needs+gates). Auto-detected from workflow YAML if unset.")
	cmd.Flags().StringVar(&resumeSession, "resume-session", "", "re-enter a crashed/cancelled session: completed subtasks are recovered (not re-paid), the remainder re-runs, synthesis covers the whole plan")
	cmd.Flags().StringVar(&verifyCmd, "verify", "", "after the run, execute this shell command in the workdir; on non-zero exit, feed its output back to the worker and retry the fix. Put your tests/build here — the single biggest quality lever for local models.")
	cmd.Flags().IntVar(&verifyRetries, "verify-retries", 2, "max repair attempts when --verify keeps failing")
	cmd.Flags().BoolVar(&goalLoop, "goal-loop", false, "enforce completion evidence (--verify, deliverables, and summary) with bounded revision turns before stopping")
	cmd.Flags().IntVar(&goalMaxIter, "goal-max-iterations", engine.DefaultGoalLoopMaxIterations, "maximum stop/revision iterations for --goal-loop")
	cmd.Flags().BoolVar(&peerMailbox, "peer-mailbox", false, "enable ephemeral loopback MCP peer mailbox (uta_board) for mid-turn worker coordination")
	cmd.Flags().StringVar(&privacyShield, "privacy-shield", "", "local privacy shield mode: off|deterministic|hybrid (overrides .uta/privacy.yaml and UTA_PRIVACY_SHIELD)")
	cmd.Flags().BoolVar(&privacyAutoDownload, "privacy-auto-download", false, "allow hybrid privacy shield to download missing SHA-256-verified Hugging Face GGUF models automatically")
	guardFlags.register(cmd)
	isoFlags.register(cmd)

	return cmd
}

func joinVerifyCommands(cmds []string) string {
	var parts []string
	for _, c := range cmds {
		if t := strings.TrimSpace(c); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, " && ")
}

func dedupeCLIPlanStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// printRecoveryHint tells the user how to pick a stopped run back up.
// Printed after a cancel (Ctrl-C) or failure so the session id and the
// exact recovery command are one copy-paste away.
func printRecoveryHint(w io.Writer, result engine.RunResult) {
	if result.SessionID == "" {
		return
	}
	completed := 0
	for _, st := range result.Subtasks {
		if st.Status == "completed" {
			completed++
		}
	}
	fmt.Fprintf(w, "session: %s (%d/%d subtasks completed)\n",
		shortID(result.SessionID), completed, len(result.Subtasks))
	fmt.Fprintf(w, "resume where it stopped (completed subtasks are not re-paid):\n  uta run --resume-session %s\n",
		shortID(result.SessionID))
}

// sessionUsageSummary folds exact model-endpoint usage events (including
// planner, worker, compact, and synthesis calls) when available, falling back
// to subtask-level integer cents for CLI-only providers.
func sessionUsageSummary(app *App, sessionID string, subs []store.Subtask) string {
	if app != nil && app.Store != nil && sessionID != "" {
		if events, err := app.Store.ListEvents(sessionID, 0, 0); err == nil {
			var evTokens int64
			var evUSD float64
			var sawUsage bool
			for _, ev := range events {
				if ev.Kind != "subtask_stdout" {
					continue
				}
				var u nebiusUsageEvent
				if err := json.Unmarshal(ev.Payload, &u); err != nil || u.Type != "usage" {
					continue
				}
				sawUsage = true
				evTokens += u.TokensIn + u.TokensOut
				evUSD += u.USD
			}
			if sawUsage && (evTokens > 0 || evUSD > 0) {
				s := fmt.Sprintf(" tokens=%d", evTokens)
				if evUSD > 0 {
					if evUSD < 0.10 {
						s += fmt.Sprintf(" cost=$%.4f", evUSD)
					} else {
						s += fmt.Sprintf(" cost=$%.2f", evUSD)
					}
				}
				return s
			}
		}
	}
	return usageSummary(subs)
}

// usageSummary sums the per-subtask usage meta into a " tokens=… cost=…"
// suffix for the final session line. Empty when no usage was recorded.
func usageSummary(subs []store.Subtask) string {
	var tokens, cents int64
	for _, st := range subs {
		if st.MetaJSON == "" {
			continue
		}
		var m struct {
			TokensIn  int64 `json:"tokens_in"`
			TokensOut int64 `json:"tokens_out"`
			USDCents  int64 `json:"usd_cents"`
		}
		if err := json.Unmarshal([]byte(st.MetaJSON), &m); err != nil {
			continue
		}
		tokens += m.TokensIn + m.TokensOut
		cents += m.USDCents
	}
	if tokens == 0 && cents == 0 {
		return ""
	}
	s := fmt.Sprintf(" tokens=%d", tokens)
	if cents > 0 {
		s += fmt.Sprintf(" cost=$%.2f", float64(cents)/100)
	}
	return s
}

func buildSpecialistRoster(available []string, detections map[string]provider.Detection) []engine.WorkerSpecialist {
	strengths := map[string]string{
		"agy":       "Google Antigravity CLI — 1M-context repo-wide architectural analysis, deep code understanding, and cross-package design",
		"claude":    "Claude Code CLI — complex multi-file implementation, surgical refactoring, and subtle edge-case handling",
		"codex":     "OpenAI Codex CLI — fast terminal execution, build/test debugging, and iterative shell workflows",
		"nebius":    "Nebius Token Factory (NVIDIA Nemotron Super 120B) — high-throughput 148 tok/s parallel coding, unit tests, and boilerplate generation",
		"openai":    "OpenAI API — general-purpose coding and structured tool execution",
		"anthropic": "Anthropic API — deep reasoning and precise code editing",
		"gemini":    "Google Gemini CLI — broad context scanning and documentation synthesis",
	}
	out := make([]engine.WorkerSpecialist, 0, len(available))
	for _, name := range available {
		desc := strengths[name]
		if desc == "" {
			desc = firstNonEmptyStr(detections[name].Notes, "general-purpose coding agent")
		}
		out = append(out, engine.WorkerSpecialist{Name: name, Strengths: desc})
	}
	return out
}

func availableProviders(names []string, detections map[string]provider.Detection) []string {
	out := []string{}
	for _, n := range names {
		if detections[n].Available {
			out = append(out, n)
		}
	}
	return out
}

func containsString(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func firstNonEmptyStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// signalContext returns a context that is cancelled on SIGINT/SIGTERM in
// addition to its parent.
func signalContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		select {
		case <-ctx.Done():
		case <-ch:
			cancel()
		}
		signal.Stop(ch)
	}()
	return ctx, cancel
}

func streamJSONL(w io.Writer, ch <-chan trajectory.Event, done chan struct{}) {
	streamJSONLWithOptions(w, ch, done, config.RedactPIIEnabled(false, nil))
}

func streamJSONLWithOptions(w io.Writer, ch <-chan trajectory.Event, done chan struct{}, redactPII bool) {
	defer close(done)
	enc := json.NewEncoder(w)
	for ev := range ch {
		if redactPII {
			b, err := json.Marshal(ev)
			if err == nil {
				clean, _ := redact.RedactAll(string(b), true)
				if _, werr := io.WriteString(w, clean+"\n"); werr != nil {
					for range ch {
					}
					return
				}
				continue
			}
		}
		if err := enc.Encode(ev); err != nil {
			// Sink closed (e.g. broken pipe). Stop encoding but keep
			// draining so the bus producer doesn't block.
			for range ch {
			}
			return
		}
	}
}

// handoffChainDeps groups the side-effects the chain loop performs so
// callers (tests in particular) can swap them out. The cli wires these
// to the real supervisor + git + filesystem; unit tests inject fakes
// that drive the chain without spinning up real providers.
type handoffChainDeps struct {
	// run executes one chained Run. In production this is sup.Run; in
	// tests it returns canned RunResult/error pairs.
	run func(ctx context.Context, req engine.RunRequest) (engine.RunResult, error)
	// changedFiles reports the files modified by the prior run (for
	// Handoff condition evaluation). Production: engine.GitChangedFiles.
	changedFiles func(ctx context.Context, workdir string) ([]string, error)
	// resolve looks up a profile by name. Production: profile.Find over
	// the loaded set.
	resolve engine.ProfileResolver
	// onSession is called for every chained session id, so callers can
	// e.g. record it against the active thread. Optional.
	onSession func(sessionID string)
	// loadVibe returns the raw vibe text for a chained target mode when
	// running inside a project. Optional.
	loadVibe func(modeName string) string
	// emit groups the trajectory hooks. Production: *engine.Supervisor.
	emit handoffEmitter
	// out receives operator-visible chain messages ("handoff: dev ->
	// audit (depth 1, ...)"). Production: cmd.ErrOrStderr().
	out io.Writer
}

// handoffEmitter is the subset of *engine.Supervisor that the chain
// loop uses for trajectory events. Defined as an interface so tests
// can verify the exact emit sequence without poking at the bus.
type handoffEmitter interface {
	EvaluateHandoffs(priorSessionID string, handoffs []profile.Handoff, changedFiles []string, resolve engine.ProfileResolver) (*engine.HandoffMatch, error)
	EmitHandoffStarted(priorSessionID string, m *engine.HandoffMatch)
	EmitHandoffCompleted(priorSessionID, chainedSessionID, status string)
	EmitHandoffCancelled(priorSessionID, targetMode, reason string)
}

// runHandoffChain is the cli-facing wrapper that loads profiles, builds
// the production handoffChainDeps, and delegates to executeHandoffChain.
func runHandoffChain(
	ctx context.Context,
	cmd *cobra.Command,
	app *App,
	sup *engine.Supervisor,
	mode *profile.MissionProfile,
	baseReq engine.RunRequest,
	priorResult engine.RunResult,
) engine.RunResult {
	if priorResult.Status != "completed" {
		return priorResult
	}

	profiles, perrs := profile.LoadAll(app.GlobalHome, app.ProjectRoot)
	for _, e := range perrs {
		fmt.Fprintln(cmd.ErrOrStderr(), "warn: profile:", e)
	}
	deps := handoffChainDeps{
		run:          sup.Run,
		changedFiles: engine.GitChangedFiles,
		resolve: func(name string) (*profile.MissionProfile, error) {
			return profile.Find(profiles, name)
		},
		onSession: func(sessionID string) {
			if terr := state.TouchActiveSession(app.StateDir, sessionID); terr != nil {
				fmt.Fprintln(cmd.ErrOrStderr(), "warn: update active thread:", terr)
			}
		},
		loadVibe: func(modeName string) string {
			if !app.InProject() {
				return ""
			}
			v, _ := profile.ReadVibe(app.ProjectRoot, modeName)
			return v
		},
		emit: sup,
		out:  cmd.ErrOrStderr(),
	}
	return executeHandoffChain(ctx, deps, mode, baseReq, priorResult)
}

// executeHandoffChain is the testable core of the handoff walk. It
// dispatches chained mode invocations for each matching Handoff,
// reusing the same trajectory bus from the initial invocation — the
// only thing that changes between hops is the active MissionProfile
// (and therefore the env, allow-list, MCP servers, and the goal text
// the chained worker receives).
//
// Returns the result of the last chained run. On cancellation (Ctrl-C)
// emits HandoffCancelled on the prior session and returns the
// most-recent result. On a failed chained run emits HandoffCompleted
// with status "failed" and stops.
func executeHandoffChain(
	ctx context.Context,
	deps handoffChainDeps,
	mode *profile.MissionProfile,
	baseReq engine.RunRequest,
	priorResult engine.RunResult,
) engine.RunResult {
	depthLimit := handoffDepthLimit(baseReq)
	current := mode
	currentResult := priorResult
	for depth := 0; depth < depthLimit; depth++ {
		if current == nil || len(current.OnComplete) == 0 {
			return currentResult
		}
		if ctx.Err() != nil {
			return currentResult
		}

		changed, _ := deps.changedFiles(ctx, baseReq.Workdir)
		match, _ := deps.emit.EvaluateHandoffs(currentResult.SessionID, current.OnComplete, changed, deps.resolve)
		if match == nil {
			return currentResult
		}

		deps.emit.EmitHandoffStarted(currentResult.SessionID, match)
		fmt.Fprintf(deps.out,
			"\n[uta] handoff: %s -> %s (depth %d, %d files changed)\n",
			current.Name, match.Handoff.TargetMode, depth+1, len(match.ChangedFiles))

		chainedReq := engine.RunRequest{
			Goal:                match.Prompt,
			WorkerName:          baseReq.WorkerName,
			PlannerName:         baseReq.PlannerName,
			SynthName:           baseReq.SynthName,
			MaxParallel:         baseReq.MaxParallel,
			MaxSubtasks:         baseReq.MaxSubtasks,
			SubtaskTimeout:      baseReq.SubtaskTimeout,
			RunTimeout:          baseReq.RunTimeout,
			FailFast:            baseReq.FailFast,
			PreApproveTools:     baseReq.PreApproveTools,
			Workdir:             baseReq.Workdir,
			Env:                 baseReq.Env,
			MaxWallSeconds:      baseReq.MaxWallSeconds,
			TransportMaxRetries: baseReq.TransportMaxRetries,
			FallbackWorkers:     append([]string(nil), baseReq.FallbackWorkers...),
			HandoffFrom:         currentResult.SessionID,
			HandoffTargetMode:   match.Handoff.TargetMode,
			Surface:             baseReq.Surface,
			HITL:                baseReq.HITL,
			ToolGate:            baseReq.ToolGate,
			GateGuard:           baseReq.GateGuard,
			Isolation:           baseReq.Isolation,
		}
		// ApplyProfile, called below, replaces the budget fields with the
		// chained mode's own policies — so we do not copy baseReq's caps
		// here. A profile without an explicit budget resets to "uncapped",
		// which matches what the chained mode's author asked for.
		engine.ApplyProfile(&chainedReq, match.TargetMode)
		if deps.loadVibe != nil && match.TargetMode != nil {
			chainedReq.Vibe = deps.loadVibe(match.TargetMode.Name)
		}
		if len(match.TargetMode.MCPServers) > 0 {
			probes := engine.ApplyMCPBridge(ctx, &chainedReq, match.TargetMode)
			warnMCPProbes(deps.out, probes)
		}

		chainedResult, chainedErr := deps.run(ctx, chainedReq)
		if chainedReq.MCPConfigPath != "" {
			_ = os.Remove(chainedReq.MCPConfigPath)
		}
		if chainedResult.SessionID != "" && deps.onSession != nil {
			deps.onSession(chainedResult.SessionID)
		}

		if chainedErr != nil {
			if errors.Is(chainedErr, context.Canceled) {
				deps.emit.EmitHandoffCancelled(currentResult.SessionID, match.Handoff.TargetMode, "user cancelled")
				return currentResult
			}
			deps.emit.EmitHandoffCompleted(currentResult.SessionID, chainedResult.SessionID, "failed")
			return chainedResult
		}

		deps.emit.EmitHandoffCompleted(currentResult.SessionID, chainedResult.SessionID, chainedResult.Status)
		current = match.TargetMode
		currentResult = chainedResult
		if currentResult.Status != "completed" {
			return currentResult
		}
	}
	fmt.Fprintf(deps.out, "[uta] handoff chain reached max depth %d; stopping.\n", depthLimit)
	return currentResult
}
