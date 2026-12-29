package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/profile"
)

// newRaceCmd builds `uta race` — the one-command cross-vendor best-of-N
// tournament command and its list/show/pick/clean subcommands.
//
// Accepts zero arguments (for root.go registration, creating an App on demand)
// or an injected *App (for callers and tests).
func newRaceCmd(apps ...*App) *cobra.Command {
	var injected *App
	if len(apps) > 0 {
		injected = apps[0]
	}

	var (
		goal          string
		workers       []string
		verifyCmd     string
		judgeWorker   string
		judgeRubric   string
		pickWinner    bool
		keepWorktrees bool
		asJSON        bool
		timeout       time.Duration
		workdir       string
		preApprove    []string
	)

	resolveApp := func(cmd *cobra.Command) (*App, func(), error) {
		if injected != nil {
			return injected, func() {}, nil
		}
		app, err := newApp(cmd.Context())
		if err != nil {
			return nil, nil, err
		}
		return app, app.Close, nil
	}

	cmd := &cobra.Command{
		Use:   "race",
		Short: "run a cross-vendor best-of-N tournament in isolated worktrees and pick the winner",
		Long: `Launch 2+ competing workers concurrently against the same goal, each in its
own isolated git worktree (with APFS/reflink dependency hydration and
.worktreeinclude bootstrap). Every candidate's diff is captured against base
HEAD, verified via --verify inside the sandbox with verifyguard anti-tamper
protection, optionally scored by a cross-vendor --judge, and persisted under
<stateDir>/races/<race-id>.json.

Review the side-by-side comparison table, inspect diffs with 'uta race show
<id> --diff', and atomically merge the winner with 'uta race pick <id> <cand>'
(or pass --pick to integrate the recommended winner immediately).`,
		Example: `  # race Claude, Codex, and Gemini with test verification and judge scoring
  uta race -g "Fix rate limiter race condition" --workers claude,codex,gemini --verify "go test ./..." --judge claude

  # run two Claude candidates and auto-integrate the recommended winner
  uta race -g "Optimize SQL query" --workers claude,claude --verify "go test ./..." --pick

  # inspect recorded races and integrate a chosen winner
  uta race list
  uta race show <race-id> --diff
  uta race pick <race-id> <candidate-id>
  uta race clean <race-id>`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(goal) == "" {
				return errors.New("--goal/-g is required")
			}

			app, cleanup, err := resolveApp(cmd)
			if err != nil {
				return err
			}
			defer cleanup()

			workerSpecs, err := resolveRaceCLIWorkers(cmd, app, workers)
			if err != nil {
				return err
			}

			ctx, cancel := signalContext(cmd.Context())
			defer cancel()

			baseDir := app.EffectiveWorkdir(workdir)
			env := append([]string(nil), app.ProjectSubtaskEnv()...)

			var modeName string
			var allowedTools, deniedTools []string
			if mf := cmd.Flags().Lookup("mode"); mf != nil {
				modeName = strings.TrimSpace(mf.Value.String())
			}
			if modeName == "" && cmd.Root() != nil {
				if mf := cmd.Root().PersistentFlags().Lookup("mode"); mf != nil {
					modeName = strings.TrimSpace(mf.Value.String())
				}
			}
			if modeName != "" {
				profiles, _ := profile.LoadAll(app.GlobalHome, app.ProjectRoot)
				if prof, perr := profile.Find(profiles, modeName); perr == nil && prof != nil {
					for k, v := range prof.Env {
						env = append(env, k+"="+v)
					}
					allowedTools = append(allowedTools, prof.AllowedTools...)
					deniedTools = append(deniedTools, prof.DeniedTools...)
				} else if perr != nil {
					return perr
				}
			}

			// Keep worktrees alive by default when not auto-picking (so the user
			// can immediately run `uta race pick <id> <cand>`), unless the user
			// explicitly passed `--keep-worktrees=false`. When --pick is set, we
			// keep worktrees during RunRace so IntegrateRaceWinner can merge the
			// winner, then clean up losers unless --keep-worktrees was set.
			keepFlagChanged := cmd.Flags().Changed("keep-worktrees")
			runKeepWorktrees := true
			if !pickWinner && keepFlagChanged {
				runKeepWorktrees = keepWorktrees
			}

			if !asJSON {
				fmt.Fprintf(cmd.ErrOrStderr(), "→ race: %s\n  workers: %s\n", goal, strings.Join(workerSpecs, ", "))
				if strings.TrimSpace(verifyCmd) != "" {
					fmt.Fprintf(cmd.ErrOrStderr(), "  verify:  %s (verifyguard enabled)\n", verifyCmd)
				}
				if strings.TrimSpace(judgeWorker) != "" {
					fmt.Fprintf(cmd.ErrOrStderr(), "  judge:   %s\n", judgeWorker)
				}
			}

			deps := engine.Deps{
				Store:    app.Store,
				Blobs:    app.Blobs,
				Registry: app.Registry,
				Usage:    app.Usage,
			}
			req := engine.RaceRequest{
				Goal:            goal,
				Workers:         workerSpecs,
				BaseDir:         baseDir,
				StateDir:        app.StateDir,
				WorkspacesDir:   filepath.Join(app.GlobalHome, "workspaces"),
				VerifyCmd:       verifyCmd,
				JudgeWorker:     judgeWorker,
				JudgeRubric:     judgeRubric,
				Timeout:         timeout,
				KeepWorktrees:   runKeepWorktrees,
				ModeName:        modeName,
				Env:             env,
				PreApproveTools: preApprove,
				AllowedTools:    allowedTools,
				DeniedTools:     deniedTools,
			}

			rec, err := engine.New(deps).RunRace(ctx, req)
			if err != nil {
				return err
			}

			if pickWinner {
				if rec.RecommendedID == "" {
					if asJSON {
						if jerr := encodeRaceJSON(cmd.OutOrStdout(), rec); jerr != nil {
							return jerr
						}
					} else {
						renderRaceComparison(cmd.OutOrStdout(), rec, false)
					}
					return fmt.Errorf("race %s: --pick requested, but no clean passing candidate was eligible", rec.ID)
				}
				cleanupLosers := !keepWorktrees
				picked, perr := engine.IntegrateRaceWinner(ctx, app.StateDir, rec.ID, rec.RecommendedID, cleanupLosers)
				if perr != nil {
					return perr
				}
				rec = picked
			}

			if asJSON {
				return encodeRaceJSON(cmd.OutOrStdout(), rec)
			}

			renderRaceComparison(cmd.OutOrStdout(), rec, false)
			if rec.PickedID != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "\nIntegrated winner %q into %s.\n", rec.PickedID, rec.BaseDir)
			} else if runKeepWorktrees {
				nextCand := rec.RecommendedID
				if nextCand == "" && len(rec.Candidates) > 0 {
					nextCand = rec.Candidates[0].ID
				}
				fmt.Fprintf(cmd.OutOrStdout(), "\nNext: uta race show %s --diff  |  uta race pick %s %s  |  uta race clean %s\n",
					rec.ID, rec.ID, nextCand, rec.ID)
			}
			return nil
		},
	}

	cmd.Flags().StringVarP(&goal, "goal", "g", "", "goal / task prompt for every competing worker (required)")
	cmd.Flags().StringSliceVar(&workers, "workers", nil, "comma-separated list of 2+ worker specs (e.g. claude,codex,gemini or claude,claude)")
	cmd.Flags().StringVar(&verifyCmd, "verify", "", "verification shell command run in each worktree inside sandbox + verifyguard")
	cmd.Flags().StringVar(&judgeWorker, "judge", "", "cross-vendor judge worker spec (provider[:model]) for 0.0-1.0 scoring")
	cmd.Flags().StringVar(&judgeRubric, "rubric", "", "optional evaluation rubric passed to --judge")
	cmd.Flags().BoolVar(&pickWinner, "pick", false, "automatically integrate the recommended winner into the repo")
	cmd.Flags().BoolVar(&keepWorktrees, "keep-worktrees", false, "keep candidate worktrees on disk even after --pick")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit the RaceRecord as JSON on stdout")
	cmd.Flags().DurationVar(&timeout, "timeout", 15*time.Minute, "per-candidate timeout")
	cmd.Flags().StringVar(&workdir, "workdir", "", "target repository / working directory (defaults to project/git root or CWD)")
	cmd.Flags().StringSliceVar(&preApprove, "pre-approve", nil, "tool patterns pre-approved for candidate workers")

	cmd.AddCommand(
		newRaceListCmd(resolveApp),
		newRaceShowCmd(resolveApp),
		newRacePickCmd(resolveApp),
		newRaceCleanCmd(resolveApp),
	)
	return cmd
}

func newRaceListCmd(resolveApp func(*cobra.Command) (*App, func(), error)) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "list recorded race tournaments",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			app, cleanup, err := resolveApp(cmd)
			if err != nil {
				return err
			}
			defer cleanup()

			races, err := engine.ListRaces(app.StateDir)
			if err != nil {
				return err
			}
			if asJSON {
				return encodeRaceJSON(cmd.OutOrStdout(), races)
			}
			if len(races) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No races recorded yet. Run: uta race -g \"<goal>\" --workers claude,codex")
				return nil
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "RACE ID\tSTATUS\tCANDIDATES\tRECOMMENDED\tPICKED\tCREATED\tGOAL")
			for _, r := range races {
				recID := r.RecommendedID
				if recID == "" {
					recID = "-"
				}
				pickedID := r.PickedID
				if pickedID == "" {
					pickedID = "-"
				}
				fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\t%s\t%s\n",
					r.ID,
					r.Status,
					len(r.Candidates),
					recID,
					pickedID,
					r.CreatedAt.Format("2006-01-02 15:04"),
					truncateRaceLabel(r.Goal, 48),
				)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit the race list as JSON on stdout")
	return cmd
}

func newRaceShowCmd(resolveApp func(*cobra.Command) (*App, func(), error)) *cobra.Command {
	var (
		showDiff bool
		asJSON   bool
	)
	cmd := &cobra.Command{
		Use:   "show <race-id>",
		Short: "show a recorded race comparison table and optional candidate diffs",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, cleanup, err := resolveApp(cmd)
			if err != nil {
				return err
			}
			defer cleanup()

			rec, err := engine.LoadRace(app.StateDir, args[0])
			if err != nil {
				return err
			}
			if asJSON {
				return encodeRaceJSON(cmd.OutOrStdout(), rec)
			}
			renderRaceComparison(cmd.OutOrStdout(), rec, showDiff)
			return nil
		},
	}
	cmd.Flags().BoolVar(&showDiff, "diff", false, "include unified diffs for every candidate")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit the RaceRecord as JSON on stdout")
	return cmd
}

func newRacePickCmd(resolveApp func(*cobra.Command) (*App, func(), error)) *cobra.Command {
	var (
		keepWorktrees bool
		asJSON        bool
	)
	cmd := &cobra.Command{
		Use:   "pick <race-id> <candidate-id>",
		Short: "integrate a winning candidate into the repository and clean up losing worktrees",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, cleanup, err := resolveApp(cmd)
			if err != nil {
				return err
			}
			defer cleanup()

			raceID := args[0]
			candidateID := ""
			if len(args) == 2 {
				candidateID = args[1]
			} else {
				existing, lerr := engine.LoadRace(app.StateDir, raceID)
				if lerr != nil {
					return lerr
				}
				if existing.RecommendedID == "" {
					return fmt.Errorf("race %s has no recommended winner; specify <candidate-id> explicitly", raceID)
				}
				candidateID = existing.RecommendedID
			}

			ctx, cancel := signalContext(cmd.Context())
			defer cancel()

			rec, err := engine.IntegrateRaceWinner(ctx, app.StateDir, raceID, candidateID, !keepWorktrees)
			if err != nil {
				return err
			}
			if asJSON {
				return encodeRaceJSON(cmd.OutOrStdout(), rec)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Integrated candidate %q from race %s into %s.\n", rec.PickedID, rec.ID, rec.BaseDir)
			if !keepWorktrees {
				fmt.Fprintln(cmd.OutOrStdout(), "Cleaned up race worktrees.")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&keepWorktrees, "keep-worktrees", false, "keep worktrees on disk after integrating the winner")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit the updated RaceRecord as JSON on stdout")
	return cmd
}

func newRaceCleanCmd(resolveApp func(*cobra.Command) (*App, func(), error)) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "clean <race-id>",
		Short: "remove all remaining candidate worktrees for a race",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, cleanup, err := resolveApp(cmd)
			if err != nil {
				return err
			}
			defer cleanup()

			ctx, cancel := signalContext(cmd.Context())
			defer cancel()

			rec, err := engine.CleanRace(ctx, app.StateDir, args[0])
			if err != nil {
				return err
			}
			if asJSON {
				return encodeRaceJSON(cmd.OutOrStdout(), rec)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Cleaned worktrees for race %s (status=%s).\n", rec.ID, rec.Status)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit the updated RaceRecord as JSON on stdout")
	return cmd
}

func resolveRaceCLIWorkers(cmd *cobra.Command, app *App, flagWorkers []string) ([]string, error) {
	var out []string
	for _, entry := range flagWorkers {
		for _, part := range strings.Split(entry, ",") {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
	}
	if len(out) > 0 {
		if len(out) < 2 {
			return nil, fmt.Errorf("--workers requires at least 2 workers, got %d", len(out))
		}
		return out, nil
	}

	dets := app.Registry.DetectAll(cmd.Context())
	avail := availableProviders(app.Registry.Names(), dets)
	if len(avail) < 2 {
		return nil, fmt.Errorf("race requires at least 2 available providers (found %d); pass --workers explicitly (e.g. --workers claude,claude)", len(avail))
	}
	if len(avail) > 3 {
		return avail[:3], nil
	}
	return avail, nil
}

func renderRaceComparison(w io.Writer, rec *engine.RaceRecord, showDiff bool) {
	fmt.Fprintf(w, "Race:   %s (%s)\n", rec.ID, rec.Status)
	fmt.Fprintf(w, "Goal:   %s\n", rec.Goal)
	fmt.Fprintf(w, "Repo:   %s\n", rec.BaseDir)
	if rec.VerifyCmd != "" {
		fmt.Fprintf(w, "Verify: %s\n", rec.VerifyCmd)
	}
	if rec.JudgeWorker != "" {
		fmt.Fprintf(w, "Judge:  %s\n", rec.JudgeWorker)
	}
	fmt.Fprintln(w)

	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "CANDIDATE\tWORKER\tVERIFY\tJUDGE\tCHANGED FILES\tCOST USD\tLATENCY\tRESULT")
	for _, c := range rec.Candidates {
		candLabel := c.ID
		if c.ID == rec.RecommendedID {
			candLabel = "★ " + candLabel
		}
		workerLabel := c.Worker
		if c.Model != "" {
			workerLabel += ":" + c.Model
		}
		verifyLabel := formatRaceVerifyStatus(rec.VerifyCmd, c)
		judgeLabel := "-"
		if c.JudgeScore > 0 || c.JudgeRationale != "" {
			judgeLabel = fmt.Sprintf("%.2f", c.JudgeScore)
		}
		filesLabel := formatRaceChangedFiles(c.ChangedFiles)
		costLabel := fmt.Sprintf("$%.4f", c.CostUSD)
		latLabel := formatRaceLatency(c.LatencyMs)

		var badges []string
		if c.ID == rec.RecommendedID {
			badges = append(badges, "recommended")
		}
		if c.ID == rec.PickedID {
			badges = append(badges, "picked")
		}
		if len(badges) == 0 {
			badges = append(badges, c.Status)
		}
		if c.Error != "" {
			badges = append(badges, truncateRaceLabel(c.Error, 32))
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			candLabel,
			workerLabel,
			verifyLabel,
			judgeLabel,
			filesLabel,
			costLabel,
			latLabel,
			strings.Join(badges, " · "),
		)
	}
	_ = tw.Flush()

	if rec.RecommendedID != "" {
		fmt.Fprintf(w, "\nRecommended winner: %s\n", rec.RecommendedID)
		for _, c := range rec.Candidates {
			if c.ID == rec.RecommendedID && c.JudgeRationale != "" {
				fmt.Fprintf(w, "Judge rationale:    %s\n", c.JudgeRationale)
				break
			}
		}
	} else {
		fmt.Fprintln(w, "\nRecommended winner: none (no candidate passed cleanly)")
	}

	// Surface rationales and anti-tamper alerts concisely.
	for _, c := range rec.Candidates {
		if c.VerifyTampered {
			detail := strings.Join(c.TamperDetails, "; ")
			if detail == "" {
				detail = "check weakening detected by verifyguard"
			}
			fmt.Fprintf(w, "  ! %s TAMPERED: %s\n", c.ID, detail)
		}
		if c.JudgeRationale != "" && c.ID != rec.RecommendedID {
			fmt.Fprintf(w, "  · %s (%.2f): %s\n", c.ID, c.JudgeScore, c.JudgeRationale)
		}
	}

	if showDiff {
		for _, c := range rec.Candidates {
			fmt.Fprintf(w, "\n=== Candidate %s (%s · %s) ===\n", c.ID, c.Worker, formatRaceVerifyStatus(rec.VerifyCmd, c))
			if c.DiffStat != "" {
				fmt.Fprintln(w, c.DiffStat)
				fmt.Fprintln(w)
			}
			if c.DiffUnified != "" {
				fmt.Fprintln(w, strings.TrimRight(c.DiffUnified, "\n"))
			} else {
				fmt.Fprintln(w, "(no file changes)")
			}
			if c.VerifyOutput != "" && (!c.VerifyPassed || c.VerifyTampered) {
				fmt.Fprintf(w, "\n--- verify output (%s) ---\n%s\n", c.ID, strings.TrimRight(c.VerifyOutput, "\n"))
			}
		}
	}
}

func formatRaceVerifyStatus(verifyCmd string, c engine.RaceCandidate) string {
	switch {
	case c.VerifyTampered:
		return "TAMPERED"
	case strings.TrimSpace(verifyCmd) == "":
		return "-"
	case c.VerifyPassed:
		return "PASS"
	default:
		return "FAIL"
	}
}

func formatRaceChangedFiles(files []string) string {
	switch len(files) {
	case 0:
		return "0"
	case 1:
		return fmt.Sprintf("1 (%s)", truncateRaceLabel(files[0], 24))
	default:
		return fmt.Sprintf("%d files", len(files))
	}
}

func formatRaceLatency(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	return fmt.Sprintf("%.1fs", float64(ms)/1000.0)
}

func truncateRaceLabel(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if max <= 3 || len(s) <= max {
		return s
	}
	return s[:max-3] + "..."
}

func encodeRaceJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
