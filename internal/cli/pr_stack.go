package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/ghpr"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/state"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

type prStackCreateOpts struct {
	goal           string
	workflowFile   string
	workerName     string
	branchName     string
	baseBranch     string
	prTitle        string
	verifyCmd      string
	verifyRetries  int
	draft          bool
	dryRun         bool
	preApprove     []string
	workdir        string
	subtaskTimeout time.Duration
	runTimeout     time.Duration
	guardFlags     verifyGuardFlags
	isoFlags       isolationFlags
	ghRun          ghpr.Runner
}

type completedWaveTask struct {
	ID     string
	Title  string
	Result string
}

type stackWaveStatus struct {
	Index      int      `json:"index"`
	Name       string   `json:"name"`
	Branch     string   `json:"branch"`
	BaseBranch string   `json:"base_branch"`
	HeadOID    string   `json:"head_oid,omitempty"`
	NeedsSync  bool     `json:"needs_sync"`
	TaskIDs    []string `json:"task_ids"`
	PRNumber   int      `json:"pr_number,omitempty"`
	PRURL      string   `json:"pr_url,omitempty"`
	PRState    string   `json:"pr_state,omitempty"`
}

type stackStatusReport struct {
	ID         string            `json:"id"`
	Goal       string            `json:"goal"`
	Workflow   string            `json:"workflow,omitempty"`
	BaseBranch string            `json:"base_branch"`
	UpdatedAt  time.Time         `json:"updated_at"`
	Waves      []stackWaveStatus `json:"waves"`
}

func runPRStack(cmd *cobra.Command, opts *prStackCreateOpts) error {
	wf, err := config.LoadWorkflow(opts.workflowFile)
	if err != nil {
		return err
	}
	if len(wf.Subtasks) == 0 {
		return fmt.Errorf("workflow %s defines no subtasks to stack", opts.workflowFile)
	}

	app, err := newApp(cmd.Context())
	if err != nil {
		return err
	}
	defer app.Close()

	workdir := opts.workdir
	if workdir == "" {
		workdir = wf.Defaults.Workdir
	}
	if workdir == "" {
		if app.InProject() {
			workdir = app.ProjectRoot
		} else {
			workdir, _ = os.Getwd()
		}
	}

	ctx, cancel := signalContext(cmd.Context())
	defer cancel()
	out := cmd.OutOrStdout()
	errw := cmd.ErrOrStderr()

	if _, err := execGit(ctx, workdir, "rev-parse", "--git-dir"); err != nil {
		return fmt.Errorf("workdir %q is not a git repository: %w", workdir, err)
	}
	dirty, err := execGit(ctx, workdir, "status", "--porcelain")
	if err != nil {
		return fmt.Errorf("git status: %s", dirty)
	}
	if ghpr.HasDirtyWorkingTree(dirty) {
		return errors.New("working tree has uncommitted changes; commit or stash them before creating a PR stack")
	}

	baseBranch := strings.TrimSpace(opts.baseBranch)
	if baseBranch == "" {
		cur, berr := execGit(ctx, workdir, "rev-parse", "--abbrev-ref", "HEAD")
		if berr != nil || cur == "" || cur == "HEAD" {
			return errors.New("cannot determine base branch from HEAD; pass --base <branch>")
		}
		baseBranch = cur
	}
	baseTip, err := execGit(ctx, workdir, "rev-parse", "--verify", baseBranch)
	if err != nil {
		return fmt.Errorf("resolve base branch %q: %w", baseBranch, err)
	}

	goal := strings.TrimSpace(opts.goal)
	if goal == "" {
		goal = strings.TrimSpace(wf.Goal)
	}

	stackSlug := strings.TrimSpace(opts.branchName)
	stackSlug = strings.TrimPrefix(stackSlug, "uta/")
	if stackSlug == "" {
		stackSlug = slugifyGoal(goal)
	}

	specsByID, needsByID, waveTasks := extractWorkflowWaveSpecs(wf)

	stack, err := ghpr.PlanWaves(stackSlug, baseBranch, waveTasks)
	if err != nil {
		return err
	}
	workflowStored := opts.workflowFile
	if abs, aerr := filepath.Abs(opts.workflowFile); aerr == nil {
		workflowStored = abs
	}
	stack.Goal = goal
	stack.Workflow = workflowStored
	stack.BaseTip = baseTip
	stack.Draft = opts.draft
	stack.VerifyCmd = strings.TrimSpace(opts.verifyCmd)
	if strings.TrimSpace(opts.prTitle) != "" {
		stack.PRTitle = strings.TrimSpace(opts.prTitle)
	}
	for i := range stack.Waves {
		stack.Waves[i].Status = "pending"
	}

	return executePRStack(ctx, cmd, app, workdir, wf, stack, specsByID, needsByID, opts, false, out, errw)
}

func extractWorkflowWaveSpecs(wf *config.Workflow) (map[string]engine.SubtaskSpec, map[string][]string, []ghpr.WaveTask) {
	specsByID := make(map[string]engine.SubtaskSpec, len(wf.Subtasks))
	needsByID := make(map[string][]string, len(wf.Subtasks))
	waveTasks := make([]ghpr.WaveTask, 0, len(wf.Subtasks))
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
		specsByID[id] = spec
		needsByID[id] = append([]string(nil), st.Needs...)
		waveTasks = append(waveTasks, ghpr.WaveTask{
			ID:    id,
			Title: title,
			Needs: st.Needs,
		})
	}
	return specsByID, needsByID, waveTasks
}

func executePRStack(
	ctx context.Context,
	cmd *cobra.Command,
	app *App,
	workdir string,
	wf *config.Workflow,
	stack *ghpr.Stack,
	specsByID map[string]engine.SubtaskSpec,
	needsByID map[string][]string,
	opts *prStackCreateOpts,
	resuming bool,
	out, errw io.Writer,
) error {
	workerName := strings.TrimSpace(opts.workerName)
	if workerName == "" {
		workerName = strings.TrimSpace(stack.Worker)
	}
	if workerName == "" {
		workerName = wf.Defaults.Worker
	}
	if workerName == "" {
		avail := availableProviders(app.Registry.Names(), app.Registry.DetectAll(ctx))
		if len(avail) == 0 {
			return errNoProviders
		}
		workerName = defaultWorker(avail)
	}
	stack.Worker = workerName

	subtaskTimeout := opts.subtaskTimeout
	if !cmd.Flags().Changed("subtask-timeout") && wf.Defaults.SubtaskTimeout > 0 {
		subtaskTimeout = wf.Defaults.SubtaskTimeout
	}
	runTimeout := opts.runTimeout
	if !cmd.Flags().Changed("timeout") && wf.Defaults.Timeout > 0 {
		runTimeout = wf.Defaults.Timeout
	}
	preApprove := opts.preApprove
	if len(preApprove) == 0 {
		preApprove = wf.Defaults.PreApprove
	}
	maxParallel := wf.Defaults.MaxParallel
	if maxParallel <= 0 {
		maxParallel = 4
	}

	var workflowEnv []string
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
	subtaskEnv := append(workflowEnv, app.ProjectSubtaskEnv()...)

	gateRules, err := opts.guardFlags.rules(app, workdir)
	if err != nil {
		return err
	}
	noColor, _ := cmd.Flags().GetBool("no-color")
	client := &ghpr.Client{Dir: workdir, Run: opts.ghRun}
	baseTitle := strings.TrimSpace(opts.prTitle)
	if baseTitle == "" {
		baseTitle = strings.TrimSpace(stack.PRTitle)
	}
	if baseTitle == "" {
		baseTitle = "uta: " + firstLineGoal(stack.Goal)
	}
	stack.PRTitle = baseTitle

	// Persist initial/updated stack plan immediately so a crash mid-wave
	// leaves a valid `.uta/pr-stacks/<id>.json` ready for `uta pr stack resume`.
	if serr := ghpr.SaveStack(workdir, stack); serr != nil {
		return serr
	}

	// Seed upstream completed task summaries from already-persisted waves (or
	// fallback to SQLite session subtasks for legacy stack files).
	completed := map[string]completedWaveTask{}
	for _, w := range stack.Waves {
		for id, sum := range w.TaskSummaries {
			if id != "" {
				completed[id] = completedWaveTask{ID: sum.ID, Title: sum.Title, Result: sum.Result}
			}
		}
		if len(w.TaskSummaries) == 0 && w.SessionID != "" && app != nil && app.Store != nil {
			if subs, lerr := app.Store.SubtaskListBySession(w.SessionID, 0, 0); lerr == nil {
				for _, sub := range subs {
					if sub.SpecID != "" && sub.Status == "completed" {
						completed[sub.SpecID] = completedWaveTask{
							ID:     sub.SpecID,
							Title:  sub.Title,
							Result: sub.ResultText,
						}
					}
				}
			}
		}
	}

	for wi := range stack.Waves {
		w := &stack.Waves[wi]
		if resuming && w.IsCompleted() {
			label := w.PRURL
			if label == "" && w.PRNumber > 0 {
				label = fmt.Sprintf("PR #%d", w.PRNumber)
			}
			if label == "" {
				label = "completed"
			}
			fmt.Fprintf(errw, "[uta pr] wave %d/%d (%s): already completed (%s), skipping.\n",
				w.Index, len(stack.Waves), w.Branch, label)
			continue
		}

		parentOID, perr := execGit(ctx, workdir, "rev-parse", "--verify", w.BaseBranch)
		if perr != nil {
			return fmt.Errorf("resolve parent branch %q: %w", w.BaseBranch, perr)
		}

		// Check whether this wave was already committed or pushed in a prior run
		// so resume can skip re-running agents and never clobber existing commits.
		alreadyCommitted := false
		alreadyPushed := false
		if resuming && (w.IsPushed() || strings.EqualFold(w.Status, "committed")) && w.HeadOID != "" {
			curOID, berr := execGit(ctx, workdir, "rev-parse", "--verify", "refs/heads/"+w.Branch)
			if berr != nil {
				return fmt.Errorf("wave %d branch %q recorded as %s (%s) is missing locally: %w",
					w.Index, w.Branch, w.Status, shortSHA(w.HeadOID), berr)
			}
			if curOID != w.HeadOID {
				return fmt.Errorf("wave %d branch %q diverged from recorded head %s (now %s); refusing to clobber",
					w.Index, w.Branch, shortSHA(w.HeadOID), shortSHA(curOID))
			}
			alreadyCommitted = true
			alreadyPushed = w.IsPushed()
		}

		var result engine.RunResult
		if !alreadyCommitted {
			if resuming {
				// Guard against dirty branch clobbering: refuse to overwrite an
				// existing local branch that already has unrecorded commits ahead of base.
				if existingOID, eerr := execGit(ctx, workdir, "rev-parse", "--verify", "refs/heads/"+w.Branch); eerr == nil && existingOID != "" && existingOID != parentOID {
					return fmt.Errorf("wave %d branch %q already exists with unrecorded commits (%s ahead of %s); inspect or delete it before resuming",
						w.Index, w.Branch, shortSHA(existingOID), shortSHA(parentOID))
				}
			}

			fmt.Fprintf(errw, "[uta pr] wave %d/%d: switching to branch %q (base %s)...\n",
				w.Index, len(stack.Waves), w.Branch, w.BaseBranch)
			if _, cerr := execGit(ctx, workdir, "checkout", "-B", w.Branch, w.BaseBranch); cerr != nil {
				return fmt.Errorf("git checkout -B %s %s: %w", w.Branch, w.BaseBranch, cerr)
			}
			w.BaseOID = parentOID

			waveSpecs := make([]engine.SubtaskSpec, 0, len(w.TaskIDs))
			for _, id := range w.TaskIDs {
				spec, ok := specsByID[id]
				if !ok {
					return fmt.Errorf("wave %d references subtask %q which is missing from workflow %s", w.Index, id, opts.workflowFile)
				}
				if upstream := formatPriorWaveSummary(completed, needsByID[id]); upstream != "" {
					spec.Prompt = upstream + spec.Prompt
				}
				waveSpecs = append(waveSpecs, spec)
			}

			bus := trajectory.NewBus()
			rdr := NewRenderer(errw, noColor)
			waveGoal := fmt.Sprintf("PR stack %s wave %d/%d (%s)", stack.ID, w.Index, len(stack.Waves), w.Name)
			rdr.ShowGoal(waveGoal, workerName)
			renderDone := rdr.Subscribe(bus)

			recorder := trajectory.NewRecorder(app.Store)
			sup := engine.New(engine.Deps{
				Store:      app.Store,
				Blobs:      app.Blobs,
				Recorder:   recorder,
				Bus:        bus,
				Registry:   app.Registry,
				Usage:      app.Usage,
				Memory:     memory.NewFromEnv(app.Store.DB),
				Whiteboard: whiteboard.New(app.Store.DB),
			})

			req := engine.RunRequest{
				Goal:            waveGoal,
				WorkerName:      workerName,
				MaxParallel:     maxParallel,
				SubtaskTimeout:  subtaskTimeout,
				RunTimeout:      runTimeout,
				PreApproveTools: append([]string(nil), preApprove...),
				Workdir:         workdir,
				WorkflowPath:    opts.workflowFile,
				PreSetSubtasks:  waveSpecs,
				SkipSynthesis:   true,
				Strategy:        "dag",
				Env:             append([]string(nil), subtaskEnv...),
				MaxWallSeconds:  wf.Budget.MaxWallSeconds,
				Isolation:       opts.isoFlags.resolve(cmd, app, &wf.Defaults.Isolation),
				GateGuard:       gateRules,
			}

			wctx, wcancel := context.WithCancel(ctx)
			preamble, perr := applyOrchestrationPreamble(wctx, orchestrationPreambleConfig{
				Cmd:             cmd,
				App:             app,
				Bus:             bus,
				Recorder:        recorder,
				Cancel:          wcancel,
				Workdir:         workdir,
				BudgetWallClock: runTimeout,
				Surface:         principal.SurfaceCLI,
				Stdin:           cmd.InOrStdin(),
				ErrOut:          errw,
			}, forRunRequest(&req))
			if perr != nil {
				wcancel()
				bus.Shutdown()
				<-renderDone
				return perr
			}
			mode := preamble.Mode
			cleanup := preamble.Close

			var runErr error
			result, runErr = sup.Run(wctx, req)
			wcancel()
			if result.SessionID != "" {
				_ = state.TouchActiveSession(app.StateDir, result.SessionID)
			}
			if result.SessionID != "" && mode != nil && mode.RetrospectiveEvery > 0 && app.InProject() {
				maybeWriteRetrospective(ctx, cmd, app, recorder, bus, mode, req, result)
			}
			bus.Shutdown()
			<-renderDone

			if runErr != nil {
				cleanup()
				return fmt.Errorf("wave %d (%s) failed: %w", w.Index, w.Branch, runErr)
			}
			if result.Status != "" && result.Status != "completed" {
				cleanup()
				return fmt.Errorf("wave %d (%s) did not complete cleanly (status=%s)", w.Index, w.Branch, result.Status)
			}
			w.SessionID = result.SessionID
			if w.TaskSummaries == nil {
				w.TaskSummaries = make(map[string]ghpr.WaveTaskSummary, len(w.TaskIDs))
			}
			for _, sub := range result.Subtasks {
				if sub.SpecID != "" && sub.Status == "completed" {
					completed[sub.SpecID] = completedWaveTask{
						ID:     sub.SpecID,
						Title:  sub.Title,
						Result: sub.ResultText,
					}
					w.TaskSummaries[sub.SpecID] = ghpr.WaveTaskSummary{
						ID:     sub.SpecID,
						Title:  sub.Title,
						Result: sub.ResultText,
					}
				}
			}

			if strings.TrimSpace(opts.verifyCmd) != "" {
				guard, gerr := opts.guardFlags.build(app, workdir)
				if gerr != nil {
					cleanup()
					return gerr
				}
				ok := runVerifyRepair(ctx, verifyConfig{
					guard:         guard,
					cmd:           opts.verifyCmd,
					maxRepairs:    opts.verifyRetries,
					workdir:       workdir,
					worker:        workerName,
					env:           req.Env,
					timeout:       subtaskTimeout,
					noColor:       noColor,
					app:           app,
					stdin:         cmd.InOrStdin(),
					out:           out,
					errw:          errw,
					preApprove:    req.PreApproveTools,
					allowedTools:  req.AllowedTools,
					deniedTools:   req.DeniedTools,
					mcpConfigPath: req.MCPConfigPath,
					modeName:      req.ModeName,
					surface:       req.Surface,
					toolGate:      req.ToolGate,
				})
				if !ok {
					cleanup()
					return exitWith(6)
				}
			}
			cleanup()

			statusOut, _ := execGit(ctx, workdir, "status", "--porcelain")
			if ghpr.HasDirtyWorkingTree(statusOut) {
				fmt.Fprintf(errw, "[uta pr] committing wave %d changes on %s...\n", w.Index, w.Branch)
				if _, aerr := execGit(ctx, workdir, "add", "-A"); aerr != nil {
					return fmt.Errorf("git add: %w", aerr)
				}
				// Never commit `.uta/pr-stacks` metadata into wave branches so
				// resuming or rebasing never observes a dirty tracked stack file.
				_, _ = execGit(ctx, workdir, "reset", "-q", "--", ".uta/pr-stacks")
				staged, _ := execGit(ctx, workdir, "diff", "--cached", "--name-only")
				if strings.TrimSpace(staged) != "" {
					commitMsg := fmt.Sprintf("uta(%s): wave %d/%d (%s)\n\nOrchestrated session: %s",
						stack.ID, w.Index, len(stack.Waves), w.Name, result.SessionID)
					if _, cerr := execGit(ctx, workdir, "commit", "-m", commitMsg); cerr != nil {
						return fmt.Errorf("git commit: %w", cerr)
					}
				}
			}

			headOID, herr := execGit(ctx, workdir, "rev-parse", "HEAD")
			if herr != nil {
				return fmt.Errorf("git rev-parse HEAD: %w", herr)
			}
			w.HeadOID = headOID
			if headOID != parentOID {
				w.Status = "committed"
			}
			if serr := ghpr.SaveStack(workdir, stack); serr != nil {
				return serr
			}
		} else {
			result.SessionID = w.SessionID
			if w.SessionID != "" && app != nil && app.Store != nil {
				if subs, lerr := app.Store.SubtaskListBySession(w.SessionID, 0, 0); lerr == nil {
					result.Subtasks = subs
				}
			}
		}

		waveTitle := fmt.Sprintf("[stack %d/%d] %s (%s)", w.Index, len(stack.Waves), baseTitle, w.Name)
		waveBody := buildStackWavePRBody(stack, w, result, opts.verifyCmd)

		if opts.dryRun {
			fmt.Fprintf(out, "\n[uta pr] Dry-run wave %d/%d:\nBranch: %s\nBase:   %s\nTitle:  %s\nDraft:  %t\n\nBody:\n%s\n",
				w.Index, len(stack.Waves), w.Branch, w.BaseBranch, waveTitle, opts.draft, waveBody)
			continue
		}

		if w.HeadOID == parentOID {
			return fmt.Errorf("wave %d (%s) produced no commits ahead of %s; cannot open Pull Request", w.Index, w.Branch, w.BaseBranch)
		}

		if !alreadyPushed {
			fmt.Fprintf(errw, "[uta pr] pushing wave %d branch %s to origin...\n", w.Index, w.Branch)
			if pushOut, perr := execGit(ctx, workdir, "push", "-u", "origin", w.Branch); perr != nil {
				return fmt.Errorf("git push origin %s failed: %w (%s)", w.Branch, perr, pushOut)
			}
			w.Pushed = true
			w.Status = "pushed"
			if serr := ghpr.SaveStack(workdir, stack); serr != nil {
				return serr
			}
		}

		fmt.Fprintf(errw, "[uta pr] creating Pull Request for wave %d (%s -> %s)...\n", w.Index, w.Branch, w.BaseBranch)
		prURL, prNum, cerr := client.CreatePR(ctx, ghpr.CreatePROpts{
			Title: waveTitle,
			Body:  waveBody,
			Base:  w.BaseBranch,
			Head:  w.Branch,
			Draft: opts.draft,
		})
		if cerr != nil {
			return cerr
		}
		if prURL != "" {
			fmt.Fprintln(out, prURL)
		}
		w.PRURL = prURL
		w.PRNumber = prNum
		w.PRState = "OPEN"
		w.Status = "completed"
		if serr := ghpr.SaveStack(workdir, stack); serr != nil {
			return serr
		}
	}

	fmt.Fprintf(errw, "[uta pr] stack %q recorded at %s (%d wave(s)).\n",
		stack.ID, ghpr.StackPath(workdir, stack.ID), len(stack.Waves))
	return nil
}

func formatPriorWaveSummary(completed map[string]completedWaveTask, needs []string) string {
	if len(needs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Upstream Dependency Outcomes\n\n")
	written := 0
	for _, dep := range needs {
		item, ok := completed[dep]
		if !ok || strings.TrimSpace(item.Result) == "" {
			continue
		}
		fmt.Fprintf(&b, "### Output from subtask %s (%s):\n%s\n\n", item.ID, item.Title, strings.TrimSpace(item.Result))
		written++
	}
	if written == 0 {
		return ""
	}
	b.WriteString("---\n\n")
	return b.String()
}

func firstLineGoal(goal string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(goal), "\n")
	return strings.TrimSpace(line)
}

func buildStackWavePRBody(st *ghpr.Stack, w *ghpr.StackWave, res engine.RunResult, verifyCmd string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Stack `%s` - Wave %d of %d\n\n", st.ID, w.Index, len(st.Waves))
	fmt.Fprintf(&b, "- **Base**: `%s`\n- **Branch**: `%s`\n- **Tasks**: `%s`\n\n",
		w.BaseBranch, w.Branch, strings.Join(w.TaskIDs, "`, `"))
	b.WriteString(buildPRBody(st.Goal, res, verifyCmd))
	return b.String()
}

func newPRStackCmd() *cobra.Command {
	return newPRStackCmdWithRunner(nil)
}

func newPRStackCmdWithRunner(ghRun ghpr.Runner) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "stack",
		Short: "inspect, resume, or rebase stacked pull request chains created with uta pr --stack",
		Args:  cobra.NoArgs,
	}
	cmd.AddCommand(newPRStackStatusCmd(ghRun), newPRStackSyncCmd(ghRun), newPRStackResumeCmd(ghRun))
	return cmd
}

func newPRStackResumeCmd(ghRun ghpr.Runner) *cobra.Command {
	var opts prStackCreateOpts
	opts.ghRun = ghRun
	cmd := &cobra.Command{
		Use:   "resume <stack-id>",
		Short: "resume an interrupted PR stack from .uta/pr-stacks/<stack-id>.json, skipping completed waves",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			stackID := strings.TrimSpace(args[0])
			resolvedDir, err := resolveStackWorkdir(cmd.Context(), opts.workdir)
			if err != nil {
				return err
			}
			ctx, cancel := signalContext(cmd.Context())
			defer cancel()

			if _, err := execGit(ctx, resolvedDir, "rev-parse", "--git-dir"); err != nil {
				return fmt.Errorf("workdir %q is not a git repository: %w", resolvedDir, err)
			}
			dirty, err := execGit(ctx, resolvedDir, "status", "--porcelain")
			if err != nil {
				return fmt.Errorf("git status: %s", dirty)
			}
			if ghpr.HasDirtyWorkingTree(dirty) {
				return errors.New("working tree has uncommitted changes; commit or stash them before resuming a PR stack")
			}

			stack, err := ghpr.LoadStack(resolvedDir, stackID)
			if err != nil {
				return err
			}

			workflowFile := strings.TrimSpace(opts.workflowFile)
			if workflowFile == "" {
				workflowFile = strings.TrimSpace(stack.Workflow)
			}
			if workflowFile == "" {
				return fmt.Errorf("stack %q has no recorded workflow file; pass -f <dag.yaml>", stack.ID)
			}
			wf, err := config.LoadWorkflow(workflowFile)
			if err != nil {
				return err
			}
			if len(wf.Subtasks) == 0 {
				return fmt.Errorf("workflow %s defines no subtasks", workflowFile)
			}
			opts.workflowFile = workflowFile

			if !cmd.Flags().Changed("draft") {
				opts.draft = stack.Draft
			}
			if !cmd.Flags().Changed("verify") && strings.TrimSpace(opts.verifyCmd) == "" {
				opts.verifyCmd = stack.VerifyCmd
			}
			if !cmd.Flags().Changed("title") && strings.TrimSpace(opts.prTitle) == "" {
				opts.prTitle = stack.PRTitle
			}

			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()

			specsByID, needsByID, _ := extractWorkflowWaveSpecs(wf)
			return executePRStack(ctx, cmd, app, resolvedDir, wf, stack, specsByID, needsByID, &opts, true, cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
	cmd.Flags().StringVar(&opts.workdir, "workdir", "", "working directory (defaults to project root)")
	cmd.Flags().StringVarP(&opts.workflowFile, "file", "f", "", "workflow YAML file (defaults to the workflow recorded in the stack)")
	cmd.Flags().StringVar(&opts.workerName, "worker", "", "worker provider override (defaults to the stack's recorded worker)")
	cmd.Flags().StringVar(&opts.prTitle, "title", "", "Pull Request title override")
	cmd.Flags().StringVar(&opts.verifyCmd, "verify", "", "verification command run before committing each resumed wave")
	cmd.Flags().IntVar(&opts.verifyRetries, "verify-retries", 2, "max repair attempts when --verify keeps failing")
	opts.guardFlags.register(cmd)
	cmd.Flags().BoolVar(&opts.draft, "draft", false, "create Pull Requests as draft")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "run remaining waves and commit locally without pushing or calling gh")
	cmd.Flags().StringSliceVar(&opts.preApprove, "pre-approve", nil, "tools allowed without prompting")
	cmd.Flags().DurationVar(&opts.subtaskTimeout, "subtask-timeout", 10*time.Minute, "per-subtask timeout")
	cmd.Flags().DurationVar(&opts.runTimeout, "timeout", 30*time.Minute, "overall run timeout")
	opts.isoFlags.register(cmd)
	return cmd
}

func newPRStackStatusCmd(ghRun ghpr.Runner) *cobra.Command {
	var (
		workdir string
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "status [<stack-id>]",
		Short: "show the waves, branches, sync state, and pull requests of a PR stack",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			resolvedDir, err := resolveStackWorkdir(cmd.Context(), workdir)
			if err != nil {
				return err
			}
			ctx, cancel := signalContext(cmd.Context())
			defer cancel()

			var stacks []*ghpr.Stack
			if len(args) == 1 {
				st, lerr := ghpr.LoadStack(resolvedDir, args[0])
				if lerr != nil {
					return lerr
				}
				stacks = []*ghpr.Stack{st}
			} else {
				list, lerr := ghpr.ListStacks(resolvedDir)
				if lerr != nil {
					return lerr
				}
				stacks = list
			}

			client := &ghpr.Client{Dir: resolvedDir, Run: ghRun}
			reports := make([]stackStatusReport, 0, len(stacks))
			for _, st := range stacks {
				refreshStackPRStates(ctx, client, st)
				reports = append(reports, inspectStackStatus(ctx, resolvedDir, st))
			}

			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				if len(args) == 1 && len(reports) == 1 {
					return enc.Encode(reports[0])
				}
				return enc.Encode(reports)
			}

			if len(reports) == 0 {
				fmt.Fprintln(out, "no PR stacks recorded in .uta/pr-stacks")
				return nil
			}
			for i, rep := range reports {
				if i > 0 {
					fmt.Fprintln(out)
				}
				renderStackStatusTable(out, rep)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&workdir, "workdir", "", "working directory (defaults to project root)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "output stack status as JSON")
	return cmd
}

func newPRStackSyncCmd(ghRun ghpr.Runner) *cobra.Command {
	var (
		workdir string
		dryRun  bool
		noPush  bool
	)
	cmd := &cobra.Command{
		Use:   "sync [<stack-id>]",
		Short: "cascade git rebase --onto across downstream stack waves after an upstream update",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			resolvedDir, err := resolveStackWorkdir(cmd.Context(), workdir)
			if err != nil {
				return err
			}
			ctx, cancel := signalContext(cmd.Context())
			defer cancel()

			if _, err := execGit(ctx, resolvedDir, "rev-parse", "--git-dir"); err != nil {
				return fmt.Errorf("workdir %q is not a git repository", resolvedDir)
			}
			curBranch, _ := execGit(ctx, resolvedDir, "rev-parse", "--abbrev-ref", "HEAD")

			stackID := ""
			if len(args) == 1 {
				stackID = args[0]
			}
			st, err := ghpr.ResolveStack(resolvedDir, stackID, curBranch)
			if err != nil {
				return err
			}

			client := &ghpr.Client{Dir: resolvedDir, Run: ghRun}
			refreshStackPRStates(ctx, client, st)

			steps, err := ghpr.CascadeRebase(ctx, resolvedDir, st, dryRun, nil)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			errw := cmd.ErrOrStderr()

			if dryRun {
				if len(steps) == 0 {
					fmt.Fprintf(out, "[uta pr] dry run: stack %q is already up to date.\n", st.ID)
					return nil
				}
				fmt.Fprintf(out, "[uta pr] dry run: %d wave(s) in stack %q would update:\n", len(steps), st.ID)
				for _, step := range steps {
					fmt.Fprintf(out, "  wave %d (%s): rebase --onto %s (%s) from %s\n",
						step.WaveIndex, step.Branch, step.NewBaseBranch, shortSHA(step.NewBaseOID), shortSHA(step.OldBaseOID))
				}
				return nil
			}

			if err := ghpr.SaveStack(resolvedDir, st); err != nil {
				return err
			}
			if len(steps) == 0 {
				fmt.Fprintf(errw, "[uta pr] stack %q is already up to date.\n", st.ID)
				return nil
			}

			_, originErr := execGit(ctx, resolvedDir, "remote", "get-url", "origin")
			hasOrigin := originErr == nil

			for _, step := range steps {
				fmt.Fprintf(errw, "[uta pr] wave %d (%s): %s -> %s (onto %s)\n",
					step.WaveIndex, step.Branch, shortSHA(step.OldHeadOID), shortSHA(step.NewHeadOID), step.NewBaseBranch)
				if noPush || !hasOrigin {
					continue
				}
				if step.Rebased {
					if pushOut, perr := execGit(ctx, resolvedDir, "push", "--force-with-lease", "origin", step.Branch); perr != nil {
						return fmt.Errorf("git push --force-with-lease origin %s: %w (%s)", step.Branch, perr, pushOut)
					}
				}
				if step.Retargeted {
					prNum := findWavePRNumber(st, step.WaveIndex)
					if prNum > 0 {
						if eerr := client.EditBase(ctx, prNum, step.NewBaseBranch); eerr != nil {
							return eerr
						}
					}
				}
			}

			fmt.Fprintf(errw, "[uta pr] synced %d wave(s) in stack %q.\n", len(steps), st.ID)
			return nil
		},
	}
	cmd.Flags().StringVar(&workdir, "workdir", "", "working directory (defaults to project root)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "report planned git rebase --onto operations without modifying branches")
	cmd.Flags().BoolVar(&noPush, "no-push", false, "rebase local branches without pushing to origin or editing PR bases")
	return cmd
}

func resolveStackWorkdir(ctx context.Context, flagDir string) (string, error) {
	if strings.TrimSpace(flagDir) != "" {
		return flagDir, nil
	}
	app, err := newApp(ctx)
	if err == nil {
		root := app.ProjectRoot
		app.Close()
		if root != "" {
			return root, nil
		}
	}
	cwd, cerr := os.Getwd()
	if cerr != nil {
		return "", cerr
	}
	return cwd, nil
}

func refreshStackPRStates(ctx context.Context, client *ghpr.Client, st *ghpr.Stack) {
	for i := range st.Waves {
		w := &st.Waves[i]
		if w.PRNumber <= 0 {
			continue
		}
		pr, err := client.View(ctx, fmt.Sprint(w.PRNumber))
		if err != nil {
			continue
		}
		w.PRState = pr.State
		if pr.URL != "" {
			w.PRURL = pr.URL
		}
	}
}

func inspectStackStatus(ctx context.Context, workdir string, st *ghpr.Stack) stackStatusReport {
	steps, _ := ghpr.CascadeRebase(ctx, workdir, st, true, nil)
	needsByWave := map[int]bool{}
	for _, s := range steps {
		needsByWave[s.WaveIndex] = true
	}

	waves := make([]stackWaveStatus, 0, len(st.Waves))
	for _, w := range st.Waves {
		head := w.HeadOID
		if cur, err := execGit(ctx, workdir, "rev-parse", "--verify", w.Branch); err == nil && cur != "" {
			head = cur
		}
		waves = append(waves, stackWaveStatus{
			Index:      w.Index,
			Name:       w.Name,
			Branch:     w.Branch,
			BaseBranch: w.BaseBranch,
			HeadOID:    head,
			NeedsSync:  needsByWave[w.Index],
			TaskIDs:    w.TaskIDs,
			PRNumber:   w.PRNumber,
			PRURL:      w.PRURL,
			PRState:    w.PRState,
		})
	}
	return stackStatusReport{
		ID:         st.ID,
		Goal:       st.Goal,
		Workflow:   st.Workflow,
		BaseBranch: st.BaseBranch,
		UpdatedAt:  st.UpdatedAt,
		Waves:      waves,
	}
}

func renderStackStatusTable(out io.Writer, rep stackStatusReport) {
	fmt.Fprintf(out, "Stack: %s (base: %s)\n", rep.ID, rep.BaseBranch)
	if rep.Goal != "" {
		fmt.Fprintf(out, "Goal:  %s\n", firstLineGoal(rep.Goal))
	}
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "WAVE\tBRANCH\tBASE\tHEAD\tSYNC\tPR")
	for _, w := range rep.Waves {
		syncLabel := "up-to-date"
		if strings.EqualFold(w.PRState, "MERGED") {
			syncLabel = "merged"
		} else if w.NeedsSync {
			syncLabel = "needs-rebase"
		}
		prLabel := "-"
		if w.PRNumber > 0 {
			state := w.PRState
			if state == "" {
				state = "OPEN"
			}
			prLabel = fmt.Sprintf("#%d (%s)", w.PRNumber, state)
		} else if w.PRURL != "" {
			prLabel = w.PRURL
		}
		fmt.Fprintf(tw, "%02d\t%s\t%s\t%s\t%s\t%s\n",
			w.Index, w.Branch, w.BaseBranch, shortSHA(w.HeadOID), syncLabel, prLabel)
	}
	_ = tw.Flush()
}

func findWavePRNumber(st *ghpr.Stack, waveIndex int) int {
	for _, w := range st.Waves {
		if w.Index == waveIndex {
			return w.PRNumber
		}
	}
	return 0
}
