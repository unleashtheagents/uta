package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/eval"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/optimize"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

func newOptimizeCmd() *cobra.Command {
	var (
		modeName   string
		suiteFile  string
		workerName string
		limit      int
		dryRun     bool
		apply      bool
		asJSON     bool
	)

	cmd := &cobra.Command{
		Use:   "optimize",
		Short: "analyze recorded trajectories and propose a Pareto-optimal MissionProfile patch (GEPA)",
		Long: `Inspect recent recorded trajectories (failed/partial subtasks, gate_failed
stderr tails, capability_gate_denied events, and sentinel_alert triggers),
synthesize reflective MissionProfile guardrails, score candidates on the
(PassRate, AvgUSD, AvgTokens) Pareto frontier, and preview or apply the
proposed .uta/profiles/<mode>.yaml diff.

When --dry-run is passed (or no --worker provider is specified), reflection
uses deterministic rule-based synthesis offline without spending LLM tokens.
Pass -f <evals.yaml> to measure candidate profiles live against an eval suite.
Files on disk are never modified unless --apply is passed (creating a .bak
backup if the target profile already exists).

Examples:
  # Preview trajectory failure signals, Pareto report, and YAML diff offline
  uta optimize --mode dev --dry-run

  # Live LLM reflection + eval-suite Pareto scoring, then apply profile patch
  uta optimize --mode dev -f evals.yaml --worker claude --apply

  # Emit structured JSON analysis for CI or dashboards
  uta optimize --mode dev --limit 20 --json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if dryRun && apply {
				return errors.New("--dry-run and --apply cannot be combined")
			}
			if limit <= 0 {
				limit = 20
			}

			resolvedMode := strings.TrimSpace(modeName)
			if resolvedMode == "" {
				if inherited, err := cmd.InheritedFlags().GetString("mode"); err == nil {
					resolvedMode = strings.TrimSpace(inherited)
				}
			}
			targetMode := resolvedMode
			if targetMode == "" {
				targetMode = profile.DefaultProfileName
			}
			if strings.ContainsAny(targetMode, "/\\") || targetMode == "." || targetMode == ".." {
				return fmt.Errorf("invalid mode name %q: must not contain path separators", targetMode)
			}

			var loadedSuite *eval.Suite
			if strings.TrimSpace(suiteFile) != "" {
				s, err := eval.LoadSuite(suiteFile)
				if err != nil {
					return err
				}
				loadedSuite = s
			}

			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()

			ctx, cancel := signalContext(cmd.Context())
			defer cancel()

			root := app.EffectiveWorkdir("")
			profiles, perrs := profile.LoadAll(app.GlobalHome, root)
			for _, perr := range perrs {
				fmt.Fprintln(cmd.ErrOrStderr(), "warn: profile:", perr)
			}
			base, ferr := profile.Find(profiles, targetMode)
			if ferr != nil {
				base = profile.EmbeddedDefault()
				base.Name = targetMode
				base.Description = fmt.Sprintf("MissionProfile for %q optimized from trajectory signals.", targetMode)
			}

			var reflectFn optimize.ReflectFunc
			if !dryRun && strings.TrimSpace(workerName) != "" {
				prov, ok := app.Registry.Get(workerName)
				if !ok {
					return fmt.Errorf("worker %q not registered; see 'uta providers'", workerName)
				}
				if det := prov.Detect(ctx); !det.Available {
					return fmt.Errorf("provider %q is not available: %s", workerName, firstNonEmptyStr(det.Notes, "not detected"))
				}
				reflectFn = makeProviderReflectFunc(prov, root)
			}

			var evalFn optimize.EvalFunc
			if !dryRun && loadedSuite != nil {
				fallback := strings.TrimSpace(workerName)
				if fallback == "" {
					dets := app.Registry.DetectAll(ctx)
					avail := availableProviders(app.Registry.Names(), dets)
					if len(avail) == 0 && len(loadedSuite.Workers) == 0 {
						return fmt.Errorf("no provider detected to run eval suite %q; pass --worker or use --dry-run", suiteFile)
					}
					fallback = defaultWorker(avail)
				}
				evalFn = optimize.NewSuiteEvalFunc(loadedSuite, fallback, makeOptimizeProfileEvalRunner(app, root))
			}

			res, err := optimize.Run(ctx, optimize.Request{
				Store:       app.Store,
				Blobs:       app.Blobs,
				BaseProfile: base,
				Mode:        resolvedMode,
				Limit:       limit,
				DryRun:      dryRun,
				Reflect:     reflectFn,
				Eval:        evalFn,
			})
			if err != nil {
				return err
			}

			targetPath := filepath.Join(root, ".uta", "profiles", res.ProposedProfile.Name+".yaml")
			res.TargetPath = targetPath

			if apply {
				if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
					return fmt.Errorf("create profiles dir: %w", err)
				}
				if prev, rerr := os.ReadFile(targetPath); rerr == nil {
					bakPath := targetPath + ".bak"
					if werr := os.WriteFile(bakPath, prev, 0o644); werr != nil {
						return fmt.Errorf("backup %s: %w", bakPath, werr)
					}
					res.BackupPath = bakPath
				}
				if err := os.WriteFile(targetPath, []byte(res.YAMLAfter), 0o644); err != nil {
					return fmt.Errorf("write %s: %w", targetPath, err)
				}
				if _, lerr := profile.Load(targetPath); lerr != nil {
					return fmt.Errorf("validate written profile %s: %w", targetPath, lerr)
				}
				res.Applied = true
			}

			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(res)
			}

			renderOptimizeReport(cmd, res)
			return nil
		},
	}

	cmd.Flags().StringVar(&modeName, "mode", "", "MissionProfile name to analyze and optimize (defaults to 'default')")
	cmd.Flags().StringVarP(&suiteFile, "file", "f", "", "optional eval suite YAML to score candidates on the Pareto frontier")
	cmd.Flags().StringVar(&workerName, "worker", "", "provider for live LLM reflection and optional eval suite scoring")
	cmd.Flags().IntVar(&limit, "limit", 20, "max recent sessions to scan")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "preview analysis and YAML diff offline without calling providers or writing files")
	cmd.Flags().BoolVar(&apply, "apply", false, "write proposed profile to .uta/profiles/<mode>.yaml (with .bak backup if existing)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit JSON report")

	return cmd
}

func makeProviderReflectFunc(prov provider.AgentProvider, workdir string) optimize.ReflectFunc {
	return func(ctx context.Context, prompt string) (string, error) {
		timeout := 3 * time.Minute
		rctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		events := make(chan provider.Event, 32)
		done := make(chan struct{})
		go func() {
			for range events {
			}
			close(done)
		}()

		res, err := prov.RunHeadless(rctx, prompt, provider.RunOptions{
			Workdir: workdir,
			Timeout: timeout,
			Role:    provider.RoleSynthesis,
		}, events)
		close(events)
		<-done
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(res.FinalText), nil
	}
}

func makeOptimizeProfileEvalRunner(app *App, defaultWorkdir string) func(ctx context.Context, candidate *profile.MissionProfile, c eval.Case, worker string) eval.RunOutcome {
	return func(ctx context.Context, candidate *profile.MissionProfile, c eval.Case, worker string) eval.RunOutcome {
		bus := trajectory.NewBus()
		defer bus.Shutdown()
		sup := engine.New(engine.Deps{
			Store:      app.Store,
			Blobs:      app.Blobs,
			Recorder:   trajectory.NewRecorder(app.Store),
			Bus:        bus,
			Registry:   app.Registry,
			Usage:      app.Usage,
			Memory:     memory.NewFromEnv(app.Store.DB),
			Whiteboard: whiteboard.New(app.Store.DB),
		})
		timeout := c.Timeout
		if timeout == 0 {
			timeout = 10 * time.Minute
		}
		workdir := c.Workdir
		if workdir == "" {
			workdir = defaultWorkdir
		}
		req := engine.RunRequest{
			Goal:           c.Goal,
			WorkerName:     worker,
			SubtaskTimeout: timeout,
			RunTimeout:     timeout + 5*time.Minute,
			Workdir:        workdir,
		}
		if candidate != nil {
			engine.ApplyProfile(&req, candidate)
		}
		res, err := sup.Run(ctx, req)
		out := eval.RunOutcome{
			SessionID:   res.SessionID,
			Status:      res.Status,
			FinalAnswer: res.FinalAnswer,
			Err:         err,
		}
		if res.SessionID != "" {
			if in, outTok, cents, qerr := sessionUsage(app, res.SessionID); qerr == nil {
				out.TokensIn, out.TokensOut, out.USDCents = in, outTok, cents
			}
		}
		return out
	}
}

func renderOptimizeReport(cmd *cobra.Command, res *optimize.Result) {
	out := cmd.OutOrStdout()
	tag := "[uta optimize]"
	if res.DryRun {
		tag = "[uta optimize · dry-run]"
	}
	fmt.Fprintf(out, "%s mode=%s · sessions=%d · pass_rate=%.1f%% · avg_tokens=%.0f · avg_usd=$%.4f · reflection=%s\n\n",
		tag,
		res.Mode,
		res.Baseline.SessionsScanned,
		res.Baseline.PassRate*100,
		res.Baseline.AvgTokens,
		res.Baseline.AvgUSD,
		res.ReflectionSource,
	)

	fmt.Fprintf(out, "Failure signals extracted: %d\n", len(res.Signals))
	maxPreview := len(res.Signals)
	if maxPreview > 8 {
		maxPreview = 8
	}
	for i := 0; i < maxPreview; i++ {
		sig := res.Signals[i]
		fmt.Fprintf(out, "  - [%s] %s\n", sig.Kind, truncateLine(sig.Summary, 100))
	}
	if len(res.Signals) > maxPreview {
		fmt.Fprintf(out, "  ... and %d more signal(s)\n", len(res.Signals)-maxPreview)
	}
	fmt.Fprintln(out)

	onFrontier := map[string]bool{}
	for _, f := range res.Frontier {
		onFrontier[f.ID] = true
	}

	fmt.Fprintln(out, "Pareto Frontier Evaluation (PassRate ↑, AvgUSD ↓, AvgTokens ↓):")
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "CANDIDATE\tPASS_RATE\tAVG_USD\tAVG_TOKENS\tFRONTIER\tNOTES")
	for _, c := range res.Candidates {
		mark := "-"
		if onFrontier[c.ID] {
			mark = "★ optimal"
		}
		if c.ID == res.SelectedID {
			mark += " (selected)"
		}
		fmt.Fprintf(tw, "%s\t%.1f%%\t$%.4f\t%.0f\t%s\t%s\n",
			c.ID, c.PassRate*100, c.AvgUSD, c.AvgTokens, mark, c.Notes)
	}
	_ = tw.Flush()
	fmt.Fprintln(out)

	if strings.TrimSpace(res.YAMLDiff) == "" {
		fmt.Fprintf(out, "Proposed profile (%s): no changes needed.\n", res.TargetPath)
	} else {
		fmt.Fprintf(out, "Proposed YAML diff (%s):\n%s\n", res.TargetPath, strings.TrimRight(res.YAMLDiff, "\n"))
	}

	if res.Applied {
		if res.BackupPath != "" {
			fmt.Fprintf(out, "\nApplied profile patch → %s (backup saved to %s)\n", res.TargetPath, res.BackupPath)
		} else {
			fmt.Fprintf(out, "\nApplied profile patch → %s\n", res.TargetPath)
		}
	} else {
		fmt.Fprintf(out, "\nPreview only — re-run with --apply to write %s\n", res.TargetPath)
	}
}
