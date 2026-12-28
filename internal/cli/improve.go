package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/improve"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/state"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

func newImproveCmd() *cobra.Command {
	var (
		verifyCmd       string
		guardFlags      verifyGuardFlags
		worker          string
		gatherWorker    string
		budget          time.Duration
		perIdeaTimeout  time.Duration
		gatherTimeout   time.Duration
		gatherMaxIdeas  int
		gatherWhenEmpty bool
		gatherGoal      string
		maxIters        int
		maxRetries      int
		skipVerify      bool
		dryRun          bool
		yes             bool
		preApprove      []string
	)
	cmd := &cobra.Command{
		Use:   "improve",
		Short: "run the self-improvement loop until budget / no-ideas / cancel",
		Long: `Pulls the highest-priority idea from the board, executes it as a single
DAG subtask whose post-edit gate is the supplied --verify command, records
the outcome, and loops. With --gather-when-empty, calls a gatherer worker
(defaults to gemini) automatically when the backlog dries up.

The loop is language-agnostic. Supply --verify as the command that means
"this codebase is still healthy" in your stack. Examples:

  Go        --verify 'go test ./...'
  Node      --verify 'npm test'
  Python    --verify 'pytest -q'
  Rust      --verify 'cargo test'
  Solidity  --verify 'forge test'
  Generic   --verify 'make verify'

uta enforces budget + the Sentinel watcher at the top, so a multi-hour
autonomous run is safe to leave unattended. State is persisted in the
project DB so killing and resuming the loop is a no-op (--resume just
means running the command again).`,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()

			effectiveSkipVerify := skipVerify || dryRun
			if !effectiveSkipVerify && verifyCmd == "" {
				return errors.New("--verify is required (e.g. 'go test ./...', 'npm test', 'pytest -q', 'forge test'), or use --skip-verify (alias: --dry-run)")
			}
			if !cmd.Flags().Changed("worker") || (!cmd.Flags().Changed("gather-worker") && gatherWhenEmpty) {
				dets := app.Registry.DetectAll(cmd.Context())
				avail := availableProviders(app.Registry.Names(), dets)
				if len(avail) > 0 {
					if !cmd.Flags().Changed("worker") && !containsString(avail, worker) {
						worker = defaultWorker(avail)
					}
					if gatherWhenEmpty && !cmd.Flags().Changed("gather-worker") && !containsString(avail, gatherWorker) {
						gatherWorker = defaultWorker(avail)
					}
				}
			}
			if _, ok := app.Registry.Get(worker); !ok {
				return fmt.Errorf("worker %q not registered; see `uta providers`", worker)
			}
			if gatherWhenEmpty {
				if _, ok := app.Registry.Get(gatherWorker); !ok {
					return fmt.Errorf("gather-worker %q not registered; see `uta providers`", gatherWorker)
				}
			}

			ctx, cancel := signalContext(cmd.Context())
			defer cancel()

			bus := trajectory.NewBus()
			defer bus.Shutdown()

			noColor, _ := cmd.Flags().GetBool("no-color")

			var renderDone <-chan struct{}
			if isTTY(cmd.ErrOrStderr()) {
				rdr := NewRenderer(cmd.ErrOrStderr(), noColor)
				rdr.ShowGoal("self-improve loop", worker)
				renderDone = rdr.Subscribe(bus)
			}

			recorder := trajectory.NewRecorder(app.Store)
			sup := engine.New(engine.Deps{
				Store:    app.Store,
				Blobs:    app.Blobs,
				Recorder: recorder,
				Bus:      bus,
				Registry: app.Registry, Usage: app.Usage,
				Memory:     memory.NewFromEnv(app.Store.DB),
				Whiteboard: whiteboard.New(app.Store.DB),
			})

			workdir := app.ProjectRoot
			if workdir == "" {
				workdir, _ = os.Getwd()
			}
			env := app.ProjectSubtaskEnv()

			board := improve.NewBoard(app.Store)
			fmt.Fprintf(cmd.ErrOrStderr(),
				"improve loop · worker=%s · gather-worker=%s · verify=%q · budget=%s · gather-when-empty=%t\n",
				worker, gatherWorker, verifyCmd, budgetStr(budget), gatherWhenEmpty)

			gateRules, gerr := guardFlags.rules(app, workdir)
			if gerr != nil {
				return gerr
			}

			effectivePreApprove := append([]string(nil), preApprove...)
			if yes && len(effectivePreApprove) == 0 {
				effectivePreApprove = []string{"*"}
			}

			start := time.Now()
			loopReq := improve.LoopRequest{
				GateGuard:       gateRules,
				Worker:          worker,
				GatherWorker:    gatherWorker,
				Workdir:         workdir,
				Env:             env,
				VerifyCommand:   verifyCmd,
				PerIdeaTimeout:  perIdeaTimeout,
				GatherTimeout:   gatherTimeout,
				Budget:          budget,
				MaxIterations:   maxIters,
				GatherWhenEmpty: gatherWhenEmpty,
				GatherGoal:      gatherGoal,
				GatherMaxIdeas:  gatherMaxIdeas,
				DryRun:          effectiveSkipVerify,
				MaxRetries:      maxRetries,
				PreApproveTools: effectivePreApprove,
			}
			preamble, err := applyOrchestrationPreamble(ctx, orchestrationPreambleConfig{
				Cmd:             cmd,
				App:             app,
				Bus:             bus,
				Recorder:        recorder,
				Cancel:          cancel,
				Workdir:         workdir,
				BudgetWallClock: budget,
				AutoApprove:     yes,
				Surface:         principal.SurfaceCLI,
			}, forImproveRequest(&loopReq))
			if err != nil {
				return err
			}
			defer preamble.Close()

			loopReq.OnIterationSession = func(sessionID string) {
				if terr := state.TouchActiveSession(app.StateDir, sessionID); terr != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "warn: update active thread:", terr)
				}
				runRetrospectiveCheck(ctx, retrospectiveConfig{
					App:            app,
					Recorder:       recorder,
					Bus:            bus,
					Mode:           preamble.Mode,
					WorkerName:     worker,
					Workdir:        workdir,
					Env:            loopReq.Env,
					Timeout:        perIdeaTimeout,
					PriorSessionID: sessionID,
					ErrOut:         cmd.ErrOrStderr(),
				})
			}
			res, runErr := improve.Loop(ctx, sup, board, app.Registry, loopReq)
			elapsed := time.Since(start)
			bus.Shutdown()
			if renderDone != nil {
				<-renderDone
			}

			if runErr != nil {
				if errors.Is(runErr, context.Canceled) {
					fmt.Fprintln(cmd.ErrOrStderr(), "cancelled.")
					return exitWith(130)
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "improve failed: %v\n", runErr)
				return exitWith(4)
			}

			stats, _ := board.Stats()
			fmt.Fprintf(cmd.OutOrStdout(),
				"\n[uta improve] elapsed=%s iterations=%d done=%d failed=%d gathered=%d gather-calls=%d stopped=%s\n",
				elapsed.Round(time.Second), res.Iterations, res.IdeasCompleted, res.IdeasFailed,
				res.IdeasGathered, res.GatherCalls, res.StoppedBecause)
			fmt.Fprintf(cmd.OutOrStdout(), "board now: %v\n", stats)
			return nil
		},
	}
	guardFlags.register(cmd)
	cmd.Flags().StringVar(&verifyCmd, "verify", "",
		"verification command run after each iteration's edits. REQUIRED unless --skip-verify (or --dry-run).\n"+
			"Examples: 'go test ./...', 'npm test', 'pytest -q', 'cargo test', 'forge test', 'make verify'")
	cmd.Flags().StringVar(&worker, "worker", "claude", "provider that implements each idea")
	cmd.Flags().StringVar(&gatherWorker, "gather-worker", "gemini", "provider that gathers new ideas (used only with --gather-when-empty)")
	cmd.Flags().DurationVar(&budget, "budget", 0, "total wall-clock budget; 0 = no cap (use Ctrl-C to stop)")
	cmd.Flags().DurationVar(&perIdeaTimeout, "per-idea-timeout", 20*time.Minute, "per-iteration cap")
	cmd.Flags().DurationVar(&gatherTimeout, "gather-timeout", 10*time.Minute, "cap for one gather call")
	cmd.Flags().IntVar(&gatherMaxIdeas, "gather-max", 10, "max ideas per gather call")
	cmd.Flags().BoolVar(&gatherWhenEmpty, "gather-when-empty", false, "auto-call the gatherer when the backlog empties")
	cmd.Flags().StringVar(&gatherGoal, "gather-goal", "", "optional steering text appended to the gather prompt")
	cmd.Flags().IntVar(&maxIters, "max-iter", 0, "hard ceiling on iterations regardless of budget; 0 = no cap")
	cmd.Flags().IntVar(&maxRetries, "max-retries", 1, "verify-gate retries per iteration before marking failed")
	cmd.Flags().BoolVar(&skipVerify, "skip-verify", false, "pick ideas and execute them without running the --verify gate (smoke-test the loop)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "backward-compatible alias for --skip-verify (executes ideas, skips the --verify gate)")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "auto-approve interactive tool prompts (explicit deny rules, sentinel, and sandbox still enforce)")
	cmd.Flags().StringSliceVar(&preApprove, "pre-approve", nil, "comma-separated tools the worker may use without prompting (provider-specific; may also be repeated)")
	return cmd
}

func budgetStr(d time.Duration) string {
	if d == 0 {
		return "unlimited"
	}
	return d.String()
}

func isTTY(w interface{}) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return isatty.IsTerminal(f.Fd())
}
