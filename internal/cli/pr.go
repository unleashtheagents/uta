package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/ghpr"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/sentinel"
	"github.com/unleashtheagents/uta/internal/state"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

type prRunSetup struct {
	cmd       *cobra.Command
	app       *App
	bus       *trajectory.Bus
	recorder  *trajectory.Recorder
	cancel    context.CancelFunc
	wallClock time.Duration
	stdin     io.Reader
	errw      io.Writer
}

// configurePRRunRequest wires MissionProfile, MCP bridge, ToolGate, HITL, and
// Sentinel onto req in strict security order:
//  1. resolveActiveMode + engine.ApplyProfile (strips disallowed/denied tools
//     from req.PreApproveTools and merges profile env/budgets/HITL triggers),
//  2. engine.ApplyMCPBridge (appends probed MCP tool patterns and writes any
//     temporary MCP config file),
//  3. newToolGate using the post-profile req.PreApproveTools (never raw CLI
//     preApprove, so mode-denied tools cannot remain pre-approved),
//  4. hitl.Gate and sentinel.NewSentinel.
//
// Callers must invoke the returned cleanup function after any follow-up local
// --verify repair loop finishes so temporary MCP config files are removed.
func configurePRRunRequest(
	ctx context.Context,
	setup prRunSetup,
	req *engine.RunRequest,
) (*profile.MissionProfile, func(), error) {
	errw := setup.errw
	stdin := setup.stdin
	if setup.cmd != nil {
		if errw == nil {
			errw = setup.cmd.ErrOrStderr()
		}
		if stdin == nil {
			stdin = setup.cmd.InOrStdin()
		}
	}
	if errw == nil {
		errw = io.Discard
	}
	if stdin == nil {
		stdin = strings.NewReader("")
	}

	var mode *profile.MissionProfile
	if setup.cmd != nil && setup.app != nil {
		var merr error
		mode, merr = resolveActiveMode(setup.cmd, setup.app)
		if merr != nil {
			return nil, nil, merr
		}
	}

	// Apply profile BEFORE building ToolGate so DeniedTools/AllowedTools strip
	// disallowed entries from req.PreApproveTools first.
	engine.ApplyProfile(req, mode)

	cleanup := func() {}
	if mode != nil && len(mode.MCPServers) > 0 {
		probes := engine.ApplyMCPBridge(ctx, req, mode)
		for _, p := range probes {
			if diag := engine.FormatMCPProbeError(p); diag != "" {
				fmt.Fprintln(errw, "warn:", diag)
			}
		}
		if req.MCPConfigPath != "" {
			mcpPath := req.MCPConfigPath
			cleanup = func() { _ = os.Remove(mcpPath) }
		}
	}

	if req.ToolGate == nil && setup.app != nil {
		tg, terr := newToolGate(setup.app, req.Workdir, req.PreApproveTools, stdin, errw)
		if terr != nil {
			cleanup()
			return nil, nil, fmt.Errorf("permissions: %w", terr)
		}
		req.ToolGate = tg
	}

	if req.HITL == nil && setup.app != nil {
		req.HITL = &hitl.Gate{
			StateDir: setup.app.StateDir,
			Stdin:    stdin,
			Stderr:   errw,
		}
	}

	if setup.bus != nil {
		sent := sentinel.NewSentinel(sentinel.Config{
			BudgetWallClock: setup.wallClock,
			PublishOnBus:    setup.bus,
			Recorder:        setup.recorder,
			Cancel:          setup.cancel,
		})
		go sent.Watch(ctx, setup.bus)
	}

	return mode, cleanup, nil
}

func newPRCmd() *cobra.Command {
	return newPRCmdWithRunner(nil)
}

func newPRCmdWithRunner(ghRun ghpr.Runner) *cobra.Command {
	var (
		goal           string
		workflowFile   string
		stackMode      bool
		workerName     string
		branchName     string
		baseBranch     string
		prTitle        string
		verifyCmd      string
		verifyRetries  int
		guardFlags     verifyGuardFlags
		draft          bool
		dryRun         bool
		watchCI        bool
		watchReviews   bool
		replyReviews   bool
		preApprove     []string
		workdir        string
		subtaskTimeout time.Duration
		runTimeout     time.Duration
		isoFlags       isolationFlags
	)

	cmd := &cobra.Command{
		Use:   "pr",
		Short: "run an autonomous dev mission on a feature branch and create a Pull Request",
		Long: `Creates a git branch, orchestrates the goal with verification gates,
commits the changes, and submits a Pull Request via gh pr create with a
structured PR description generated from the trajectory.

Examples:
  # Autonomous feature branch + PR creation
  uta pr -g "add rate limiting middleware" --verify 'go test ./...'

  # Custom branch and draft PR
  uta pr -g "refactor error handling" --branch feat/errors --draft --verify 'go test ./...'

  # Stacked PRs from a DAG workflow (one chained branch + PR per wave)
  uta pr --stack -f dag.yaml --verify 'go test ./...'

  # Dry run: run the mission and branch, but print the proposed PR instead of calling gh
  uta pr -g "add unit tests for internal/paths" --dry-run

  # Afterwards: wait for CI or resolve review threads
  uta pr watch --verify 'go test ./...'
  uta pr sync --isolate --verify 'go test ./...' --reply`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if stackMode {
				if strings.TrimSpace(workflowFile) == "" {
					return errors.New("--stack requires a workflow file (-f <dag.yaml>)")
				}
				if strings.TrimSpace(goal) == "" && len(args) > 0 {
					goal = strings.Join(args, " ")
				}
				return runPRStack(cmd, &prStackCreateOpts{
					goal:           goal,
					workflowFile:   workflowFile,
					workerName:     workerName,
					branchName:     branchName,
					baseBranch:     baseBranch,
					prTitle:        prTitle,
					verifyCmd:      verifyCmd,
					verifyRetries:  verifyRetries,
					draft:          draft,
					dryRun:         dryRun,
					preApprove:     preApprove,
					workdir:        workdir,
					subtaskTimeout: subtaskTimeout,
					runTimeout:     runTimeout,
					guardFlags:     guardFlags,
					isoFlags:       isoFlags,
					ghRun:          ghRun,
				})
			}

			var preSet []engine.SubtaskSpec
			var wfIsolation *config.WorkflowIsolation
			if strings.TrimSpace(workflowFile) != "" {
				wf, err := config.LoadWorkflow(workflowFile)
				if err != nil {
					return err
				}
				wfIsolation = &wf.Defaults.Isolation
				if strings.TrimSpace(goal) == "" {
					goal = wf.Goal
				}
				if workerName == "" {
					workerName = wf.Defaults.Worker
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
						ID:        id,
						Title:     title,
						Prompt:    st.Prompt,
						Worker:    st.Worker,
						Needs:     st.Needs,
						Timeout:   st.Timeout,
						Isolation: st.Isolation,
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
				return errors.New("--goal/-g is required (or pass as positional arguments)")
			}

			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()

			if workdir == "" {
				if app.InProject() {
					workdir = app.ProjectRoot
				} else {
					workdir, _ = os.Getwd()
				}
			}

			ctx, cancel := signalContext(cmd.Context())
			defer cancel()

			// Verify git repository exists in workdir
			if _, err := execGit(ctx, workdir, "rev-parse", "--git-dir"); err != nil {
				return fmt.Errorf("workdir %q is not a git repository: %w", workdir, err)
			}

			// Auto-generate branch name if empty
			if branchName == "" {
				slug := slugifyGoal(goal)
				if slug == "" {
					slug = "feature"
				}
				branchName = "uta/" + slug
			}
			if strings.HasPrefix(branchName, "-") {
				return fmt.Errorf("invalid branch name %q: must not start with '-'", branchName)
			}

			// Auto-generate PR title if empty
			if prTitle == "" {
				prTitle = "uta: " + goal
			}

			// Resolve provider BEFORE mutating git branches so a missing-provider
			// error leaves the user's working tree untouched.
			if workerName == "" {
				detections := app.Registry.DetectAll(ctx)
				avail := availableProviders(app.Registry.Names(), detections)
				if len(avail) == 0 {
					return errNoProviders
				}
				workerName = defaultWorker(avail)
			}

			// Create and checkout branch
			fmt.Fprintf(cmd.ErrOrStderr(), "[uta pr] switching to branch %q...\n", branchName)
			if _, err := execGit(ctx, workdir, "checkout", "-B", branchName); err != nil {
				return fmt.Errorf("git checkout -B %s: %w", branchName, err)
			}

			bus := trajectory.NewBus()
			defer bus.Shutdown()

			noColor, _ := cmd.Flags().GetBool("no-color")
			rdr := NewRenderer(cmd.ErrOrStderr(), noColor)
			rdr.ShowGoal("PR mission: "+goal, workerName)
			renderDone := rdr.Subscribe(bus)

			recorder := trajectory.NewRecorder(app.Store)
			deps := engine.Deps{
				Store:      app.Store,
				Blobs:      app.Blobs,
				Recorder:   recorder,
				Bus:        bus,
				Registry:   app.Registry,
				Usage:      app.Usage,
				Memory:     memory.NewFromEnv(app.Store.DB),
				Whiteboard: whiteboard.New(app.Store.DB),
			}
			sup := engine.New(deps)

			subtaskEnv := app.ProjectSubtaskEnv()

			req := engine.RunRequest{
				Goal:            goal,
				WorkerName:      workerName,
				SubtaskTimeout:  subtaskTimeout,
				RunTimeout:      runTimeout,
				PreApproveTools: append([]string(nil), preApprove...),
				Workdir:         workdir,
				WorkflowPath:    workflowFile,
				PreSetSubtasks:  preSet,
				Env:             subtaskEnv,
				Isolation:       isoFlags.resolve(cmd, app, wfIsolation),
			}

			mode, cleanup, perr := configurePRRunRequest(ctx, prRunSetup{
				cmd:       cmd,
				app:       app,
				bus:       bus,
				recorder:  recorder,
				cancel:    cancel,
				wallClock: runTimeout,
				stdin:     cmd.InOrStdin(),
				errw:      cmd.ErrOrStderr(),
			}, &req)
			if perr != nil {
				bus.Shutdown()
				<-renderDone
				return perr
			}
			defer cleanup()

			// Workflow gates get the same protection as --verify: a retry
			// that weakens the checks is undone and does not pass the gate.
			gateRules, gerr := guardFlags.rules(app, workdir)
			if gerr != nil {
				bus.Shutdown()
				<-renderDone
				return gerr
			}
			req.GateGuard = gateRules

			result, runErr := sup.Run(ctx, req)
			if result.SessionID != "" {
				_ = state.TouchActiveSession(app.StateDir, result.SessionID)
			}
			if result.SessionID != "" && mode != nil && mode.RetrospectiveEvery > 0 && app.InProject() {
				maybeWriteRetrospective(ctx, cmd, app, recorder, bus, mode, req, result)
			}

			bus.Shutdown()
			<-renderDone

			if runErr != nil {
				return fmt.Errorf("PR mission failed: %w", runErr)
			}

			// Run verify repair loop if --verify is specified
			if strings.TrimSpace(verifyCmd) != "" {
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
					toolGate:      req.ToolGate,
				})
				if !ok {
					return exitWith(6)
				}
			}

			// Commit uncommitted changes
			statusOut, _ := execGit(ctx, workdir, "status", "--porcelain")
			if strings.TrimSpace(statusOut) != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), "[uta pr] committing workspace changes...")
				if _, err := execGit(ctx, workdir, "add", "-A"); err != nil {
					return fmt.Errorf("git add: %w", err)
				}
				commitMsg := fmt.Sprintf("uta: %s\n\nOrchestrated session: %s", goal, result.SessionID)
				if _, err := execGit(ctx, workdir, "commit", "-m", commitMsg); err != nil {
					return fmt.Errorf("git commit: %w", err)
				}
			}

			// Build PR Body
			prBody := buildPRBody(goal, result, verifyCmd)

			if dryRun {
				fmt.Fprintln(cmd.OutOrStdout(), "\n[uta pr] Dry-run completed. Proposed PR:")
				fmt.Fprintf(cmd.OutOrStdout(), "Branch: %s\nTitle:  %s\nDraft:  %t\n\nBody:\n%s\n", branchName, prTitle, draft, prBody)
				return nil
			}

			// Push branch & create PR via gh CLI
			fmt.Fprintf(cmd.ErrOrStderr(), "[uta pr] pushing branch %s to remote...\n", branchName)
			if out, err := execGit(ctx, workdir, "push", "-u", "origin", branchName); err != nil {
				return fmt.Errorf("git push origin %s failed: %w (%s)", branchName, err, out)
			}

			fmt.Fprintln(cmd.ErrOrStderr(), "[uta pr] creating Pull Request via gh...")
			ghArgs := []string{"pr", "create", "--title", prTitle, "--body", prBody, "--head", branchName}
			if strings.TrimSpace(baseBranch) != "" {
				ghArgs = append(ghArgs, "--base", strings.TrimSpace(baseBranch))
			}
			if draft {
				ghArgs = append(ghArgs, "--draft")
			}

			if ghRun != nil {
				ghOut, gerr := ghRun(ctx, workdir, ghArgs...)
				if gerr != nil {
					return fmt.Errorf("gh pr create failed: %w", gerr)
				}
				if len(ghOut) > 0 {
					_, _ = cmd.OutOrStdout().Write(ghOut)
				}
			} else {
				ghCmd := exec.CommandContext(ctx, "gh", ghArgs...)
				ghCmd.Dir = workdir
				ghCmd.Stdout = cmd.OutOrStdout()
				ghCmd.Stderr = cmd.ErrOrStderr()
				if err := ghCmd.Run(); err != nil {
					return fmt.Errorf("gh pr create failed: %w (is GitHub CLI installed and authenticated?)", err)
				}
			}

			if watchCI {
				watchCmd := newPRWatchCmdWithRunner(ghRun)
				watchCmd.SetOut(cmd.OutOrStdout())
				watchCmd.SetErr(cmd.ErrOrStderr())
				watchCmd.SetIn(cmd.InOrStdin())
				watchArgs := buildPRWatchArgs(cmd, workdir, workerName, verifyCmd, verifyRetries, guardFlags.off, req.PreApproveTools, runTimeout, subtaskTimeout)
				if mode != nil && strings.TrimSpace(mode.Name) != "" {
					watchArgs = append(watchArgs, "--mode", mode.Name)
				} else if m, _ := cmd.Flags().GetString("mode"); strings.TrimSpace(m) != "" {
					watchArgs = append(watchArgs, "--mode", strings.TrimSpace(m))
				}
				if watchReviews {
					watchArgs = append(watchArgs, "--reviews")
				}
				if replyReviews {
					watchArgs = append(watchArgs, "--reply-reviews")
				}
				watchCmd.SetArgs(watchArgs)
				return watchCmd.ExecuteContext(ctx)
			}

			return nil
		},
	}

	cmd.Flags().StringVarP(&goal, "goal", "g", "", "the goal for the PR mission")
	cmd.Flags().StringVarP(&workflowFile, "file", "f", "", "workflow YAML file (required with --stack, optional for single PR)")
	cmd.Flags().BoolVar(&stackMode, "stack", false, "materialize each topological wave of -f <dag.yaml> as a chained branch and stacked PR")
	cmd.Flags().StringVar(&workerName, "worker", "", "worker provider (claude|gemini|...)")
	cmd.Flags().StringVar(&branchName, "branch", "", "git feature branch name (defaults to uta/<slug>)")
	cmd.Flags().StringVar(&baseBranch, "base", "", "base branch for the Pull Request or first stack wave")
	cmd.Flags().StringVar(&prTitle, "title", "", "Pull Request title (defaults to 'uta: <goal>')")
	cmd.Flags().StringVar(&verifyCmd, "verify", "", "verification test/build command run before PR creation")
	cmd.Flags().IntVar(&verifyRetries, "verify-retries", 2, "max repair attempts when --verify keeps failing")
	guardFlags.register(cmd)
	cmd.Flags().BoolVar(&draft, "draft", false, "create Pull Request as draft")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "run mission and commit, but print proposed PR instead of calling gh")
	cmd.Flags().BoolVar(&watchCI, "watch-ci", false, "after creating the Pull Request, watch CI checks and repair failures")
	cmd.Flags().BoolVar(&watchReviews, "reviews", false, "with --watch-ci, also intake unresolved PR review threads into repair turns")
	cmd.Flags().BoolVar(&replyReviews, "reply-reviews", false, "with --watch-ci --reviews, post replies to addressed review threads")
	cmd.Flags().StringSliceVar(&preApprove, "pre-approve", nil, "tools allowed without prompting")
	cmd.Flags().StringVar(&workdir, "workdir", "", "working directory (defaults to project root)")
	cmd.Flags().DurationVar(&subtaskTimeout, "subtask-timeout", 10*time.Minute, "per-subtask timeout")
	cmd.Flags().DurationVar(&runTimeout, "timeout", 30*time.Minute, "overall run timeout")
	isoFlags.register(cmd)
	cmd.AddCommand(newPRWatchCmdWithRunner(ghRun), newPRSyncCmdWithRunner(ghRun), newPRStackCmdWithRunner(ghRun))

	return cmd
}

func buildPRWatchArgs(
	cmd *cobra.Command,
	workdir, workerName, verifyCmd string,
	verifyRetries int,
	guardOff bool,
	preApprove []string,
	runTimeout, subtaskTimeout time.Duration,
) []string {
	watchArgs := []string{"--workdir", workdir, "--worker", workerName}
	if strings.TrimSpace(verifyCmd) != "" {
		watchArgs = append(watchArgs, "--verify", verifyCmd, "--verify-retries", fmt.Sprint(verifyRetries))
	}
	if guardOff {
		watchArgs = append(watchArgs, "--no-verify-guard")
	}
	for _, tool := range preApprove {
		if strings.TrimSpace(tool) != "" {
			watchArgs = append(watchArgs, "--pre-approve", tool)
		}
	}
	if cmd != nil && cmd.Flags().Changed("timeout") && runTimeout > 0 {
		watchArgs = append(watchArgs, "--timeout", runTimeout.String())
	}
	if cmd != nil && cmd.Flags().Changed("subtask-timeout") && subtaskTimeout > 0 {
		watchArgs = append(watchArgs, "--subtask-timeout", subtaskTimeout.String())
	}
	return watchArgs
}

func execGit(ctx context.Context, dir string, args ...string) (string, error) {
	c := exec.CommandContext(ctx, "git", args...)
	c.Dir = dir
	var out bytes.Buffer
	c.Stdout = &out
	c.Stderr = &out
	err := c.Run()
	return strings.TrimSpace(out.String()), err
}

func slugifyGoal(g string) string {
	re := regexp.MustCompile(`[^a-zA-Z0-9]+`)
	slug := strings.ToLower(re.ReplaceAllString(g, "-"))
	slug = strings.Trim(slug, "-")
	if len(slug) > 40 {
		slug = slug[:40]
		slug = strings.TrimRight(slug, "-")
	}
	return slug
}

func buildPRBody(goal string, res engine.RunResult, verifyCmd string) string {
	var sb strings.Builder
	sb.WriteString("## Objective\n\n")
	sb.WriteString(strings.TrimSpace(goal))
	sb.WriteString("\n\n## Subtasks Executed\n\n")

	if len(res.Subtasks) == 0 {
		sb.WriteString("- Direct goal execution\n")
	} else {
		for _, st := range res.Subtasks {
			statusMark := "✓"
			if st.Status == "failed" {
				statusMark = "✗"
			} else if st.Status == "skipped" {
				statusMark = "-"
			}
			sb.WriteString(fmt.Sprintf("- [%s] **%s** (%s)\n", statusMark, st.Title, st.Worker))
		}
	}

	if verifyCmd != "" {
		sb.WriteString("\n## Verification\n\nPassed verification gate: `" + verifyCmd + "`\n")
	}

	sb.WriteString(fmt.Sprintf("\n---\n*Session ID: `%s` · Orchestrated autonomously by [uta](https://github.com/unleashtheagents/uta)*\n", res.SessionID))
	return sb.String()
}
