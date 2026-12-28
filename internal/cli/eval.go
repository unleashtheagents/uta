package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/eval"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

func newEvalCmd() *cobra.Command {
	var (
		suiteFile string
		worker    string
		format    string
	)
	cmd := &cobra.Command{
		Use:   "eval",
		Short: "run a golden-goal eval suite and grade the outcomes",
		Long: `Execute every case in an eval suite (YAML) through the real
orchestrator and grade each against its assertions: contains /
not_contains, min_chars, max_usd_cents, max_tokens, an expected
terminal status, and an arbitrary shell gate (final answer on stdin
and in $UTA_EVAL_ANSWER).

A suite can pin a worker matrix (workers: [claude, gemini]) — every
case runs once per worker so provider regressions show up side by
side. Sessions are recorded normally: every cell's session id appears
in the report and is replayable via uta trajectory.

Exit codes: 0 all cells passed · 5 at least one failed.

Example suite: examples/evals/smoke.yaml. Run it:

  uta eval -f examples/evals/smoke.yaml`,
		RunE: func(cmd *cobra.Command, args []string) error {
			suite, err := eval.LoadSuite(suiteFile)
			if err != nil {
				return err
			}
			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()

			fallback := worker
			if fallback == "" {
				dets := app.Registry.DetectAll(cmd.Context())
				avail := availableProviders(app.Registry.Names(), dets)
				if len(avail) == 0 {
					return fmt.Errorf("no provider detected; run `uta setup` or pass --worker")
				}
				fallback = defaultWorker(avail)
			}

			ctx, cancel := signalContext(cmd.Context())
			defer cancel()

			runner := makeEvalRunner(app)
			onProgress := func(cell eval.CellResult) {
				icon := "PASS"
				if !cell.Passed {
					icon = "FAIL"
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "[eval] %-4s %s · %s · %s\n",
					icon, cell.Case, cell.Worker, cell.Elapsed.Round(time.Millisecond))
				for _, ch := range cell.Checks {
					if !ch.Passed {
						fmt.Fprintf(cmd.ErrOrStderr(), "       ✗ %s — %s\n", ch.Name, ch.Detail)
					}
				}
			}

			report := eval.RunSuite(ctx, suite, fallback, runner, onProgress)

			switch format {
			case "json":
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				if err := enc.Encode(report); err != nil {
					return err
				}
			case "", "pretty":
				renderEvalReport(cmd, report)
			default:
				return fmt.Errorf("unknown format: %s", format)
			}
			if !report.AllPassed() {
				return exitWith(5)
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&suiteFile, "file", "f", "evals.yaml", "eval suite YAML")
	cmd.Flags().StringVar(&worker, "worker", "", "fallback worker when neither suite nor case pins one")
	cmd.Flags().StringVar(&format, "format", "pretty", "output format: pretty|json")
	cmd.AddCommand(newEvalExportCmd())
	return cmd
}

func newEvalExportCmd() *cobra.Command {
	var (
		outFile          string
		format           string
		suiteName        string
		budgetMultiplier float64
		noRedact         bool
	)
	cmd := &cobra.Command{
		Use:   "export [session-id...]",
		Short: "export one or more recorded session trajectories as a regression eval suite",
		Long: `Convert one or more recorded session trajectories (defaults to 'latest') into
a deterministic eval suite (YAML or JSON) suitable for CI regression checks.

Secret-shaped strings are scrubbed by default using internal/redact.
Pass --no-redact only for local fixtures you do not intend to commit or share.`,
		Args:              cobra.ArbitraryArgs,
		ValidArgsFunction: completeSessionIDs,
		RunE: func(cmd *cobra.Command, args []string) error {
			switch strings.ToLower(strings.TrimSpace(format)) {
			case "yaml", "yml", "json":
			default:
				return fmt.Errorf("unknown format: %s (want yaml or json)", format)
			}

			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()

			targets := args
			if len(targets) == 0 {
				targets = []string{"latest"}
			}

			inputs := make([]eval.SessionInput, 0, len(targets))
			for _, rawID := range targets {
				id, rerr := app.Store.ResolveSessionID(rawID)
				if rerr != nil {
					return rerr
				}
				sess, serr := app.Store.GetSession(id)
				if serr != nil {
					if errors.Is(serr, sql.ErrNoRows) {
						return fmt.Errorf("session not found: %s", id)
					}
					return serr
				}
				subtasks, terr := app.Store.SubtaskListBySession(id, 0, 0)
				if terr != nil {
					return terr
				}
				events, eerr := app.Store.ListEvents(id, 0, 0)
				if eerr != nil {
					return eerr
				}
				inputs = append(inputs, eval.SessionInput{
					Session:  sess,
					Subtasks: subtasks,
					Events:   events,
				})
			}

			art, err := eval.ExportSessionsArtifact(inputs, eval.ExportOptions{
				Name:             suiteName,
				BudgetMultiplier: budgetMultiplier,
				NoRedact:         noRedact,
			})
			if err != nil {
				return err
			}

			data, err := eval.MarshalArtifact(art, format)
			if err != nil {
				return err
			}

			if outFile != "" {
				if err := paths.WriteFileAtomic(outFile, data, 0o644); err != nil {
					return err
				}
				// Self-validate with LoadSuite so exported suites never contain unknown/invalid fields.
				if _, verr := eval.LoadSuite(outFile); verr != nil {
					return verr
				}
				if len(inputs) == 1 {
					fmt.Fprintf(cmd.ErrOrStderr(), "wrote %s (session=%s)\n", outFile, shortID(inputs[0].Session.ID))
				} else {
					fmt.Fprintf(cmd.ErrOrStderr(), "wrote %s (sessions=%d)\n", outFile, len(inputs))
				}
			} else {
				if _, err := cmd.OutOrStdout().Write(data); err != nil {
					return err
				}
			}
			reportRedactions(cmd.ErrOrStderr(), !noRedact, art.Redactions.Counts, noRedact)
			return nil
		},
	}
	cmd.Flags().StringVarP(&outFile, "out", "o", "", "write exported suite atomically to this file instead of stdout")
	cmd.Flags().StringVar(&format, "format", "yaml", "output format: yaml|json")
	cmd.Flags().StringVar(&suiteName, "name", "", "override exported suite name")
	cmd.Flags().Float64Var(&budgetMultiplier, "budget-multiplier", eval.DefaultBudgetMultiplier, "scale recorded token/USD usage for regression ceilings")
	cmd.Flags().BoolVar(&noRedact, "no-redact", false, "skip secret scrubbing (local fixtures only — do not commit or share)")
	return cmd
}

// runEvalCell executes a single eval case through the full orchestration
// preamble (profile capability rules, MCP bridge, ToolGate, HITL, Surface,
// Vibe, Sentinel with Cancel, and Usage spend tracking). Shared by `uta eval`
// and `uta optimize` so candidate scoring has full governance parity.
func runEvalCell(
	ctx context.Context,
	app *App,
	mode *profile.MissionProfile,
	c eval.Case,
	worker, defaultWorkdir string,
	errOut io.Writer,
) eval.RunOutcome {
	cellCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	bus := trajectory.NewBus()
	defer bus.Shutdown()

	recorder := trajectory.NewRecorder(app.Store)
	timeout := c.Timeout
	if timeout == 0 {
		timeout = 10 * time.Minute
	}
	runTimeout := timeout + 5*time.Minute
	workdir := c.Workdir
	if workdir == "" {
		workdir = defaultWorkdir
	}
	if workdir == "" && app != nil {
		workdir = app.EffectiveWorkdir("")
	}
	if errOut == nil {
		errOut = io.Discard
	}

	req := engine.RunRequest{
		Goal:           c.Goal,
		WorkerName:     worker,
		SubtaskTimeout: timeout,
		RunTimeout:     runTimeout,
		Workdir:        workdir,
		Env:            app.ProjectSubtaskEnv(),
		ModeName:       c.Mode,
	}

	preamble, perr := applyOrchestrationPreamble(cellCtx, orchestrationPreambleConfig{
		App:             app,
		Bus:             bus,
		Recorder:        recorder,
		Cancel:          cancel,
		Workdir:         workdir,
		BudgetWallClock: runTimeout,
		Mode:            mode,
		ModePreloaded:   true,
		Surface:         principal.SurfaceCLI,
		Stdin:           strings.NewReader(""),
		ErrOut:          errOut,
	}, forRunRequest(&req))
	if perr != nil {
		return eval.RunOutcome{Status: "failed", Err: perr}
	}
	defer preamble.Close()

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

	res, err := sup.Run(cellCtx, req)
	out := eval.RunOutcome{
		SessionID:   res.SessionID,
		Status:      res.Status,
		FinalAnswer: res.FinalAnswer,
		Err:         err,
	}
	// Usage comes from the cost rollup the supervisor persists on
	// subtask meta_json — one query covers every subtask of the
	// session.
	if res.SessionID != "" {
		if in, outTok, cents, qerr := sessionUsage(app, res.SessionID); qerr == nil {
			out.TokensIn, out.TokensOut, out.USDCents = in, outTok, cents
		}
	}
	return out
}

// makeEvalRunner adapts the supervisor to eval.RunFunc. Each cell is a
// real recorded session — same store, same trajectory, same budget and
// governance machinery as a hand-typed `uta run`.
func makeEvalRunner(app *App) eval.RunFunc {
	return func(ctx context.Context, c eval.Case, worker string) eval.RunOutcome {
		var mode *profile.MissionProfile
		if c.Mode != "" {
			if m, merr := resolveModeByName(app, c.Mode); merr == nil {
				mode = m
			}
		}
		return runEvalCell(ctx, app, mode, c, worker, "", io.Discard)
	}
}

// sessionUsage sums the usage triplet across a session's subtasks.
func sessionUsage(app *App, sessionID string) (in, out, cents int64, err error) {
	row := app.Store.DB.QueryRow(`
		SELECT
		  COALESCE(SUM(CAST(json_extract(meta_json, '$.tokens_in')  AS INTEGER)), 0),
		  COALESCE(SUM(CAST(json_extract(meta_json, '$.tokens_out') AS INTEGER)), 0),
		  COALESCE(SUM(CAST(json_extract(meta_json, '$.usd_cents')  AS INTEGER)), 0)
		FROM subtasks WHERE session_id = ?`, sessionID)
	err = row.Scan(&in, &out, &cents)
	return in, out, cents, err
}

func renderEvalReport(cmd *cobra.Command, rep *eval.Report) {
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "suite %q: %d passed, %d failed\n\n", rep.Suite, rep.Passed, rep.Failed)
	fmt.Fprintf(out, "%-6s  %-28s  %-12s  %-10s  %s\n", "RESULT", "CASE", "WORKER", "ELAPSED", "SESSION")
	for _, cell := range rep.Cells {
		result := "pass"
		if !cell.Passed {
			result = "FAIL"
		}
		fmt.Fprintf(out, "%-6s  %-28s  %-12s  %-10s  %s\n",
			result, truncateLine(cell.Case, 28), cell.Worker,
			cell.Elapsed.Round(time.Millisecond), shortID(cell.SessionID))
		for _, ch := range cell.Checks {
			if !ch.Passed {
				fmt.Fprintf(out, "        ✗ %s — %s\n", ch.Name, ch.Detail)
			}
		}
	}
}
