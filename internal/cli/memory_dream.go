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
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/provider"
)

func newMemoryDreamCmd() *cobra.Command {
	var (
		sinceStr   string
		dryRun     bool
		workerName string
		sourceMode string
		timeout    time.Duration
		asJSON     bool
	)
	cmd := &cobra.Command{
		Use:   "dream",
		Short: "run sleep-time consolidation over recent sessions, gate recoveries, and facts",
		Long: `Consolidate uta's institutional memory ("dreaming"):

  1. Scans active facts, recent sessions, and gate_failed -> gate_passed
     trajectories within --since (default 7d).
  2. Merges exact and near-duplicate facts, supersedes stale facts, and
     surfaces candidate skills for 'uta skills crystallize'.
  3. Commits bi-temporal supersessions atomically and rebuilds the hybrid
     FTS5 + vector retrieval index (skipped when --dry-run is set).

When --worker is set (or an available provider such as Nebius Nemotron is
configured), consolidation runs in RoleCompact; with no provider configured
(or --worker off), deterministic offline consolidation runs instead.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			since, err := parseSinceDuration(sinceStr)
			if err != nil {
				return err
			}
			if since <= 0 {
				since = 7 * 24 * time.Hour
			}

			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()

			ctx, cancel := signalContext(cmd.Context())
			defer cancel()

			workdir := app.ProjectRoot
			if workdir == "" {
				workdir, _ = os.Getwd()
			}

			completer, workerLabel, err := resolveCompactCompleter(ctx, app, workerName, workdir, timeout)
			if err != nil {
				return err
			}
			if !asJSON {
				fmt.Fprintf(cmd.ErrOrStderr(), "[uta] memory dream · since=%s · worker=%s · dry-run=%t\n",
					sinceStr, workerLabel, dryRun)
			}

			mem := memory.NewFromEnv(app.Store.DB)
			rep, err := memory.Dream(ctx, memory.DreamDeps{
				Store:     mem,
				Complete:  completer,
				GitCommit: resolveMemoryGitCommit(workdir),
			}, memory.DreamOptions{
				Since:    since,
				ModeName: strings.TrimSpace(sourceMode),
				DryRun:   dryRun,
			})
			if err != nil {
				return err
			}

			if asJSON {
				return writeJSON(cmd.OutOrStdout(), rep)
			}
			renderDreamReport(cmd.OutOrStdout(), rep)
			return nil
		},
	}
	cmd.Flags().StringVar(&sinceStr, "since", "7d", "consolidation window; accepts Go durations (24h) or 'd' suffix (7d)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "preview merges, supersessions, and candidate skills without modifying SQLite")
	cmd.Flags().StringVar(&workerName, "worker", "", "provider for LLM consolidation (e.g. nebius, claude, or 'off' for deterministic offline mode)")
	cmd.Flags().StringVar(&sourceMode, "mode", "", "restrict consolidation to a single source_mode")
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Minute, "timeout for the consolidation provider call")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit JSON")
	return cmd
}

// resolveCompactCompleter builds a RoleCompact completion callback for
// memory dreaming and skill crystallization. Explicit --worker off/none forces
// offline deterministic mode; an unset --worker auto-picks defaultWorker when
// available and degrades cleanly to offline mode when no provider is configured.
func resolveCompactCompleter(
	ctx context.Context,
	app *App,
	workerFlag string,
	workdir string,
	timeout time.Duration,
) (func(context.Context, string) (string, error), string, error) {
	w := strings.TrimSpace(workerFlag)
	if strings.EqualFold(w, "off") || strings.EqualFold(w, "none") {
		return nil, "offline", nil
	}
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}

	detections := app.Registry.DetectAll(ctx)
	available := availableProviders(app.Registry.Names(), detections)

	if w != "" {
		prov, ok := app.Registry.Get(w)
		if !ok {
			return nil, "", fmt.Errorf("provider %q not registered; see 'uta providers'", w)
		}
		if !containsString(available, w) {
			det := detections[w]
			return nil, "", fmt.Errorf("provider %q is not available: %s", w, firstNonEmptyStr(det.Notes, "not detected"))
		}
		return func(callCtx context.Context, prompt string) (string, error) {
			return runCompactCompletion(callCtx, app, prov, workdir, timeout, prompt)
		}, w, nil
	}

	if len(available) == 0 {
		return nil, "offline", nil
	}
	chosen := defaultWorker(available)
	prov, ok := app.Registry.Get(chosen)
	if !ok {
		return nil, "offline", nil
	}
	return func(callCtx context.Context, prompt string) (string, error) {
		return runCompactCompletion(callCtx, app, prov, workdir, timeout, prompt)
	}, chosen, nil
}

func runCompactCompletion(
	ctx context.Context,
	app *App,
	prov provider.AgentProvider,
	workdir string,
	timeout time.Duration,
	prompt string,
) (string, error) {
	if app.Usage != nil {
		if err := app.Usage.BeforeCall(ctx, prov.Name()); err != nil {
			return "", err
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	events := make(chan provider.Event, 32)
	done := make(chan struct{})
	go func() {
		for range events {
		}
		close(done)
	}()

	res, err := prov.RunHeadless(callCtx, prompt, provider.RunOptions{
		Workdir: workdir,
		Env:     app.ProjectSubtaskEnv(),
		Timeout: timeout,
		Role:    provider.RoleCompact,
	}, events)
	close(events)
	<-done

	if app.Usage != nil && (res.TokensIn > 0 || res.TokensOut > 0 || res.ApproxUSDCents > 0) {
		app.Usage.AfterCall(ctx, engine.UsageRecord{
			Ts:        time.Now(),
			Provider:  prov.Name(),
			Role:      provider.RoleCompact,
			TokensIn:  res.TokensIn,
			TokensOut: res.TokensOut,
			USDCents:  res.ApproxUSDCents,
			Err:       err,
		})
	}
	if err != nil {
		return "", err
	}
	return res.FinalText, nil
}

func renderDreamReport(out io.Writer, rep *memory.DreamReport) {
	prefix := "memory dream"
	if rep.DryRun {
		prefix = "memory dream (dry-run)"
	}
	fmt.Fprintf(out, "%s · window=%s · sessions=%d · active_facts=%d · gate_recoveries=%d\n",
		prefix, rep.Since, rep.ScannedSessions, rep.ScannedFacts, rep.GateRecoveries)
	fmt.Fprintf(out, "  merged: %d  superseded: %d  new_facts: %d  candidate_skills: %d",
		len(rep.Merged), len(rep.Superseded), len(rep.NewFacts), len(rep.CandidateSkills))
	if !rep.DryRun && rep.ReindexedDocuments > 0 {
		fmt.Fprintf(out, "  reindexed: %d", rep.ReindexedDocuments)
	}
	fmt.Fprintln(out)

	for _, m := range rep.Merged {
		target := ""
		if m.NewFactID > 0 {
			target = fmt.Sprintf(" -> #%d", m.NewFactID)
		}
		fmt.Fprintf(out, "  [merge] %v%s (%s): %s\n", m.SourceIDs, target, m.Kind, truncateLine(m.Body, 80))
	}
	for _, s := range rep.Superseded {
		target := ""
		if s.NewFactID > 0 {
			target = fmt.Sprintf(" -> #%d", s.NewFactID)
		}
		fmt.Fprintf(out, "  [supersede] #%d%s (%s): %s\n", s.OldID, target, s.Kind, truncateLine(s.Body, 80))
	}
	for _, nf := range rep.NewFacts {
		idStr := ""
		if nf.FactID > 0 {
			idStr = fmt.Sprintf(" #%d", nf.FactID)
		}
		fmt.Fprintf(out, "  [new%s] (%s): %s\n", idStr, nf.Kind, truncateLine(nf.Body, 80))
	}
	if len(rep.CandidateSkills) > 0 {
		fmt.Fprintln(out, "\n  candidate skills (materialize with 'uta skills crystallize'):")
		for _, cs := range rep.CandidateSkills {
			fmt.Fprintf(out, "    - %s: %s\n", cs.Slug, truncateLine(cs.Description, 72))
		}
	}
}
