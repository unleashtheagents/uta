package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/automations"
	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/trackers"
)

var (
	// automationsExecutorFactory is injectable for deterministic CLI tests.
	automationsExecutorFactory = defaultAutomationsExecutor

	// automationsTrackerFactory is injectable for deterministic CLI tests.
	automationsTrackerFactory automations.TrackerFactory = trackers.ResolveTracker

	// automationsNowFunc is injectable for deterministic next-fire/tick tests.
	automationsNowFunc = time.Now
)

type automationsContext struct {
	RepoDir  string
	UTAHome  string
	StateDir string
}

type automationsContextResolver func() (automationsContext, error)

// newAutomationsCmd builds the `uta automations` command tree:
//   - uta automations list [--json]
//   - uta automations validate [--file path] [--json]
//   - uta automations run <name> [--dry-run] [--json]
//   - uta automations queue [--status ...] [--json]
//   - uta automations watch [--once] [--interval 30s]
//
// Accepts zero arguments (for root.go registration) or an optional *App for
// tests and embedded callers.
func newAutomationsCmd(apps ...*App) *cobra.Command {
	var injected *App
	if len(apps) > 0 {
		injected = apps[0]
	}

	var workdirFlag string

	resolveContext := func() (automationsContext, error) {
		if injected != nil {
			utaHome := injected.GlobalHome
			if utaHome == "" {
				var err error
				utaHome, err = paths.Home()
				if err != nil {
					return automationsContext{}, err
				}
			}
			repoDir := injected.EffectiveWorkdir(workdirFlag)
			stateDir := injected.StateDir
			if stateDir == "" {
				stateDir = utaHome
			}
			return automationsContext{
				RepoDir:  repoDir,
				UTAHome:  utaHome,
				StateDir: stateDir,
			}, nil
		}

		utaHome, err := paths.Home()
		if err != nil {
			return automationsContext{}, err
		}

		repoDir := strings.TrimSpace(workdirFlag)
		if repoDir == "" {
			cwd, cwdErr := os.Getwd()
			if cwdErr != nil {
				return automationsContext{}, cwdErr
			}
			if root, ok := paths.FindProjectRoot(cwd); ok {
				repoDir = root
			} else if gitRoot, ok := findGitRoot(cwd); ok {
				repoDir = gitRoot
			} else {
				repoDir = cwd
			}
		}

		stateDir := utaHome
		if os.Getenv("UTA_HOME") == "" {
			if root, ok := paths.FindProjectRoot(repoDir); ok {
				stateDir = paths.ProjectStateDir(root)
			}
		}

		return automationsContext{
			RepoDir:  repoDir,
			UTAHome:  utaHome,
			StateDir: stateDir,
		}, nil
	}

	cmd := &cobra.Command{
		Use:          "automations",
		Short:        "schedule CRON_TZ jobs, poll external trackers, and manage the automation review queue",
		SilenceUsage: true,
		Long: `Manage declarative UTA automations across user and repository scopes:

  - User-level (always trusted):  ~/.uta/automations.yaml
  - Repo-local (trust-gated):     <repo>/.uta/automations.yaml

Repo-local automations NEVER execute unless the repository is explicitly
trusted via UTA_TRUST_REPO=1 or ~/.uta/trusted_repos.json. All external issue
tracker payloads (GitHub, GitLab, Linear, Jira, Slack) are secret-redacted and
fenced against OWASP ASI01 prompt injection before entering the review queue.`,
	}
	cmd.PersistentFlags().StringVar(&workdirFlag, "workdir", "", "repository directory to inspect (defaults to workspace root or cwd)")

	cmd.AddCommand(
		newAutomationsListCmd(resolveContext),
		newAutomationsValidateCmd(resolveContext),
		newAutomationsRunCmd(resolveContext),
		newAutomationsQueueCmd(resolveContext),
		newAutomationsWatchCmd(resolveContext),
	)
	return cmd
}

type automationListEntry struct {
	automations.AutomationSpec
	NextFire string `json:"next_fire,omitempty"`
}

type automationsListPayload struct {
	Workdir     string                   `json:"workdir"`
	UTAHome     string                   `json:"uta_home"`
	StateDir    string                   `json:"state_dir"`
	RepoTrusted bool                     `json:"repo_trusted"`
	Sources     []automations.SourceInfo `json:"sources"`
	Automations []automationListEntry    `json:"automations"`
}

func newAutomationsListCmd(resolve automationsContextResolver) *cobra.Command {
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "list",
		Short: "list user and repository automations with trust status, triggers, and next fire time",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ac, err := resolve()
			if err != nil {
				return err
			}
			cfg, err := automations.LoadConfig(ac.RepoDir, ac.UTAHome)
			if err != nil {
				return err
			}

			now := automationsNowFunc()
			entries := make([]automationListEntry, 0, len(cfg.Automations))
			for _, spec := range cfg.Automations {
				entry := automationListEntry{AutomationSpec: spec}
				if spec.Enabled && spec.Trigger.Type == automations.TriggerCron {
					if sched, pErr := automations.ParseCronWithTZ(spec.Trigger.Schedule, spec.Trigger.TZ); pErr == nil {
						if next := sched.Next(now); !next.IsZero() {
							entry.NextFire = next.Format(time.RFC3339)
						}
					}
				}
				entries = append(entries, entry)
			}

			out := cmd.OutOrStdout()
			if asJSON {
				return writeJSON(out, automationsListPayload{
					Workdir:     cfg.Workdir,
					UTAHome:     cfg.UTAHome,
					StateDir:    ac.StateDir,
					RepoTrusted: cfg.RepoTrusted,
					Sources:     cfg.Sources,
					Automations: entries,
				})
			}

			trustLabel := "untrusted (repo-local automations blocked)"
			if cfg.RepoTrusted {
				trustLabel = "trusted"
			}
			fmt.Fprintf(out, "workdir:     %s\n", cfg.Workdir)
			fmt.Fprintf(out, "repo trust:  %s\n", trustLabel)

			if len(cfg.Sources) > 0 {
				fmt.Fprintln(out, "sources:")
				for _, src := range cfg.Sources {
					status := "trusted"
					if !src.Trusted {
						status = "untrusted (blocked)"
					}
					if src.Error != "" {
						fmt.Fprintf(out, "  - %s [%s, %s] ERROR: %s\n", src.Path, src.Scope, status, src.Error)
					} else {
						fmt.Fprintf(out, "  - %s [%s, %s] (%d automation(s))\n", src.Path, src.Scope, status, src.Count)
					}
				}
			}

			if len(entries) == 0 {
				fmt.Fprintln(out, "\nNo automations configured.")
				fmt.Fprintf(out, "Tip: create %s or %s\n",
					automations.UserAutomationsFile(ac.UTAHome),
					automations.RepoAutomationsFile(ac.RepoDir))
				return nil
			}

			fmt.Fprintln(out)
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "NAME\tENABLED\tTRIGGER\tACTION\tSCOPE\tTRUST\tNEXT FIRE")
			for _, e := range entries {
				trust := "trusted"
				if !e.Trusted {
					trust = "blocked (untrusted)"
				}
				nextFire := e.NextFire
				if nextFire == "" {
					nextFire = "-"
				}
				fmt.Fprintf(tw, "%s\t%t\t%s\t%s\t%s\t%s\t%s\n",
					e.Name,
					e.Enabled,
					summarizeAutomationTrigger(e.Trigger),
					e.Action.Kind,
					e.Scope,
					trust,
					nextFire,
				)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit automations as JSON")
	return cmd
}

func summarizeAutomationTrigger(t automations.TriggerSpec) string {
	switch t.Type {
	case automations.TriggerCron:
		if t.TZ != "" && !strings.Contains(t.Schedule, "CRON_TZ=") && !strings.Contains(t.Schedule, "TZ=") {
			return fmt.Sprintf("cron (%s, %s)", t.Schedule, t.TZ)
		}
		return fmt.Sprintf("cron (%s)", t.Schedule)
	case automations.TriggerTracker:
		if t.Repo != "" {
			return fmt.Sprintf("tracker:%s (%s label=%s)", t.Tracker, t.Repo, t.Label)
		}
		return fmt.Sprintf("tracker:%s (label=%s)", t.Tracker, t.Label)
	case automations.TriggerWebhook:
		if t.Tracker != "" && t.Event != "" {
			return fmt.Sprintf("webhook:%s (%s)", t.Tracker, t.Event)
		}
		if t.Tracker != "" {
			return "webhook:" + t.Tracker
		}
		return "webhook:" + t.Event
	default:
		return string(t.Type)
	}
}

func newAutomationsValidateCmd(resolve automationsContextResolver) *cobra.Command {
	var (
		files  []string
		asJSON bool
	)

	cmd := &cobra.Command{
		Use:   "validate",
		Short: "validate .uta/automations.yaml and ~/.uta/automations.yaml files",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ac, err := resolve()
			if err != nil {
				return err
			}

			var targets []string
			explicit := len(files) > 0
			if explicit {
				targets = files
			} else {
				if uf := automations.UserAutomationsFile(ac.UTAHome); uf != "" {
					if _, err := os.Stat(uf); err == nil {
						targets = append(targets, uf)
					}
				}
				if rf := automations.RepoAutomationsFile(ac.RepoDir); rf != "" {
					if _, err := os.Stat(rf); err == nil {
						targets = append(targets, rf)
					}
				}
			}

			results := make([]automations.ValidationResult, 0, len(targets))
			anyInvalid := false
			for _, p := range targets {
				r := automations.ValidateFile(p)
				if !r.Exists && explicit {
					r.Valid = false
					r.Issues = append(r.Issues, automations.ValidationIssue{
						Severity: "error",
						Message:  "file does not exist",
					})
				}
				if !r.Valid {
					anyInvalid = true
				}
				results = append(results, r)
			}

			out := cmd.OutOrStdout()
			if asJSON {
				if err := writeJSON(out, map[string]any{
					"valid":   !anyInvalid,
					"results": results,
				}); err != nil {
					return err
				}
				if anyInvalid {
					return fmt.Errorf("automations configuration validation failed")
				}
				return nil
			}

			if len(results) == 0 {
				fmt.Fprintf(out, "No automations configuration files found in %s or %s.\n", ac.RepoDir, ac.UTAHome)
				return nil
			}

			for _, r := range results {
				status := "OK"
				if !r.Valid {
					status = "INVALID"
				}
				fmt.Fprintf(out, "%s  %s (%d automation(s))\n", status, r.Path, r.AutomationCount)
				for _, iss := range r.Issues {
					if iss.Field != "" {
						fmt.Fprintf(out, "  [%s] %s: %s\n", iss.Severity, iss.Field, iss.Message)
					} else {
						fmt.Fprintf(out, "  [%s] %s\n", iss.Severity, iss.Message)
					}
				}
			}
			if anyInvalid {
				return fmt.Errorf("automations configuration validation failed")
			}
			return nil
		},
	}
	cmd.Flags().StringSliceVarP(&files, "file", "f", nil, "explicit automations.yaml file path(s) to validate")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit validation results as JSON")
	return cmd
}

type automationRunResult struct {
	Automation string                      `json:"automation"`
	DryRun     bool                        `json:"dry_run"`
	Trusted    bool                        `json:"trusted"`
	Scope      automations.Scope           `json:"scope"`
	Action     automations.ActionSpec      `json:"action"`
	Item       *automations.QueueItem      `json:"item,omitempty"`
}

func newAutomationsRunCmd(resolve automationsContextResolver) *cobra.Command {
	var (
		dryRun bool
		asJSON bool
	)

	cmd := &cobra.Command{
		Use:   "run <name>",
		Short: "run a named automation on demand (or preview with --dry-run)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ac, err := resolve()
			if err != nil {
				return err
			}
			cfg, err := automations.LoadConfig(ac.RepoDir, ac.UTAHome)
			if err != nil {
				return err
			}

			spec, ok := cfg.Find(args[0])
			if !ok {
				return fmt.Errorf("automation %q not found in user or repository config", args[0])
			}
			if !spec.Trusted {
				return fmt.Errorf("%w: %q from %s (trust repo via UTA_TRUST_REPO=1 or ~/.uta/trusted_repos.json)",
					automations.ErrUntrustedAutomation, spec.Name, spec.Source)
			}

			ctx, cancel := signalContext(cmd.Context())
			defer cancel()

			queue := automations.NewQueue(ac.StateDir)
			var execFn automations.Executor
			if !dryRun {
				execFn = automationsExecutorFactory(ac, cmd.ErrOrStderr())
			}

			sched := automations.NewScheduler(automations.SchedulerOptions{
				Specs:          []automations.AutomationSpec{spec},
				Queue:          queue,
				Executor:       execFn,
				TrackerFactory: automationsTrackerFactory,
				DryRun:         dryRun,
				Now:            automationsNowFunc,
				Logger:         cmd.ErrOrStderr(),
			})

			item, runErr := sched.TriggerManual(ctx, spec, automationsNowFunc())
			out := cmd.OutOrStdout()
			if asJSON {
				if encErr := writeJSON(out, automationRunResult{
					Automation: spec.Name,
					DryRun:     dryRun,
					Trusted:    spec.Trusted,
					Scope:      spec.Scope,
					Action:     spec.Action,
					Item:       item,
				}); encErr != nil {
					return encErr
				}
				return runErr
			}

			if dryRun {
				fmt.Fprintf(out, "[automations · dry-run] %s (%s, trusted)\n", spec.Name, spec.Scope)
				fmt.Fprintf(out, "action:  %s\n", spec.Action.Kind)
				if spec.Action.Worker != "" {
					fmt.Fprintf(out, "worker:  %s\n", spec.Action.Worker)
				}
				if len(spec.Action.Workers) > 0 {
					fmt.Fprintf(out, "workers: %s\n", strings.Join(spec.Action.Workers, ", "))
				}
				if spec.Action.VerifyCmd != "" {
					fmt.Fprintf(out, "verify:  %s\n", spec.Action.VerifyCmd)
				}
				if spec.Action.MaxUSD > 0 {
					fmt.Fprintf(out, "max_usd: $%.2f\n", spec.Action.MaxUSD)
				}
				if item != nil {
					fmt.Fprintf(out, "goal:\n%s\n", item.Goal)
				}
				return nil
			}

			if item != nil {
				fmt.Fprintf(out, "[automations] %s -> id=%s status=%s verify=%t cost=$%.4f\n",
					spec.Name, item.ID, item.Status, item.VerifyPassed, item.CostUSD)
				if item.Error != "" {
					fmt.Fprintf(out, "error: %s\n", item.Error)
				}
			}
			return runErr
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "preview rendered goal and action without mutating queue.json or running workers")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit run result as JSON")
	return cmd
}

func newAutomationsQueueCmd(resolve automationsContextResolver) *cobra.Command {
	var (
		statusFilter string
		asJSON       bool
	)

	cmd := &cobra.Command{
		Use:   "queue",
		Short: "inspect the persistent automation review queue (<stateDir>/automations/queue.json)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ac, err := resolve()
			if err != nil {
				return err
			}
			q := automations.NewQueue(ac.StateDir)
			qf, err := q.Load()
			if err != nil {
				return err
			}
			items, err := q.List(statusFilter)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if asJSON {
				return writeJSON(out, automations.QueueFile{
					UpdatedAt: qf.UpdatedAt,
					Items:     items,
				})
			}

			if len(items) == 0 {
				if strings.TrimSpace(statusFilter) != "" {
					fmt.Fprintf(out, "No automation queue items with status %q (%s).\n", statusFilter, q.Path())
				} else {
					fmt.Fprintf(out, "Automation review queue is empty (%s).\n", q.Path())
				}
				return nil
			}

			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tAUTOMATION\tSTATUS\tSOURCE\tREF\tVERIFY\tCOST\tUPDATED\tTITLE")
			for _, it := range items {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%t\t$%.4f\t%s\t%s\n",
					it.ID,
					it.Automation,
					it.Status,
					it.Source,
					it.SourceRef,
					it.VerifyPassed,
					it.CostUSD,
					it.UpdatedAt,
					truncateRunes(strings.ReplaceAll(it.Title, "\n", " "), 48),
				)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&statusFilter, "status", "", "filter by queue status (queued|running|review|merged|dismissed|failed)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit queue items as JSON")
	return cmd
}

func newAutomationsWatchCmd(resolve automationsContextResolver) *cobra.Command {
	var (
		once     bool
		interval time.Duration
		dryRun   bool
		asJSON   bool
	)

	cmd := &cobra.Command{
		Use:   "watch",
		Short: "run the CRON_TZ scheduler and tracker poller (--once for a single tick)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if interval <= 0 {
				return fmt.Errorf("--interval must be > 0 (got %s)", interval)
			}
			ac, err := resolve()
			if err != nil {
				return err
			}
			cfg, err := automations.LoadConfig(ac.RepoDir, ac.UTAHome)
			if err != nil {
				return err
			}

			ctx, cancel := signalContext(cmd.Context())
			defer cancel()

			queue := automations.NewQueue(ac.StateDir)
			var execFn automations.Executor
			if !dryRun {
				execFn = automationsExecutorFactory(ac, cmd.ErrOrStderr())
			}

			sched := automations.NewScheduler(automations.SchedulerOptions{
				Specs:          cfg.Automations,
				Queue:          queue,
				Executor:       execFn,
				TrackerFactory: automationsTrackerFactory,
				Interval:       interval,
				DryRun:         dryRun,
				Now:            automationsNowFunc,
				Logger:         cmd.ErrOrStderr(),
			})

			out := cmd.OutOrStdout()
			if once {
				rep, tickErr := sched.Tick(ctx, automationsNowFunc())
				if asJSON {
					if err := writeJSON(out, rep); err != nil {
						return err
					}
					return tickErr
				}
				fmt.Fprintf(out, "[automations · tick %s] evaluated=%d enqueued=%d executed=%d skipped=%d errors=%d\n",
					rep.TickAt.UTC().Format(time.RFC3339),
					rep.Evaluated,
					len(rep.Enqueued),
					len(rep.Executed),
					len(rep.Skipped),
					len(rep.Errors),
				)
				for _, sk := range rep.Skipped {
					fmt.Fprintf(out, "  skipped  %s: %s\n", sk.Automation, sk.Reason)
				}
				for _, eq := range rep.Enqueued {
					fmt.Fprintf(out, "  enqueued %s (%s -> %s)\n", eq.Automation, eq.Source, eq.SourceRef)
				}
				for _, ex := range rep.Executed {
					fmt.Fprintf(out, "  executed %s id=%s status=%s\n", ex.Automation, ex.ID, ex.Status)
				}
				for _, e := range rep.Errors {
					fmt.Fprintf(out, "  error    %s\n", e)
				}
				return tickErr
			}

			fmt.Fprintf(cmd.ErrOrStderr(), "[automations] watching %d rule(s) every %s (queue: %s)\n",
				len(cfg.Automations), interval, queue.Path())
			err = sched.Run(ctx)
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&once, "once", false, "evaluate one scheduler tick and exit")
	cmd.Flags().DurationVar(&interval, "interval", 30*time.Second, "poll interval for continuous watch mode")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "evaluate triggers without mutating queue.json or running workers")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit single-tick report as JSON (with --once)")
	return cmd
}

func defaultAutomationsExecutor(ac automationsContext, errOut io.Writer) automations.Executor {
	return func(ctx context.Context, spec automations.AutomationSpec, item automations.QueueItem) (*automations.ExecutionResult, error) {
		var subArgs []string
		switch spec.Action.Kind {
		case automations.ActionRun:
			subArgs = append(subArgs, "run", "--goal", item.Goal)
			if spec.Action.Worker != "" {
				subArgs = append(subArgs, "--worker", spec.Action.Worker)
			}
			if spec.Action.VerifyCmd != "" {
				subArgs = append(subArgs, "--verify", spec.Action.VerifyCmd)
			}
			if spec.Action.Isolate {
				subArgs = append(subArgs, "--isolate")
			}
			if spec.Action.MaxUSD > 0 {
				subArgs = append(subArgs, "--budget-usd", strconv.FormatFloat(spec.Action.MaxUSD, 'f', -1, 64))
			}
			if ac.RepoDir != "" {
				subArgs = append(subArgs, "--workdir", ac.RepoDir)
			}
		case automations.ActionRace:
			subArgs = append(subArgs, "race", "--goal", item.Goal)
			if len(spec.Action.Workers) > 0 {
				subArgs = append(subArgs, "--workers", strings.Join(spec.Action.Workers, ","))
			}
			if spec.Action.VerifyCmd != "" {
				subArgs = append(subArgs, "--verify", spec.Action.VerifyCmd)
			}
			if ac.RepoDir != "" {
				subArgs = append(subArgs, "--workdir", ac.RepoDir)
			}
		case automations.ActionMemoryDream:
			subArgs = append(subArgs, "memory", "dream")
			if spec.Action.Worker != "" {
				subArgs = append(subArgs, "--worker", spec.Action.Worker)
			}
		case automations.ActionAudit:
			subArgs = append(subArgs, "audit")
			if spec.Action.Worker != "" {
				subArgs = append(subArgs, "--worker", spec.Action.Worker)
			}
			if ac.RepoDir != "" {
				subArgs = append(subArgs, "--workdir", ac.RepoDir)
				subArgs = append(subArgs, filepath.Clean(ac.RepoDir))
			}
		default:
			return nil, fmt.Errorf("unsupported action kind %q", spec.Action.Kind)
		}

		var outBuf bytes.Buffer
		delegate := NewRootCmd()
		delegate.SetOut(&outBuf)
		if errOut != nil {
			delegate.SetErr(errOut)
		} else {
			delegate.SetErr(&outBuf)
		}
		delegate.SetArgs(subArgs)
		if err := delegate.ExecuteContext(ctx); err != nil {
			return &automations.ExecutionResult{
				Status:       automations.StatusFailed,
				VerifyPassed: false,
			}, err
		}
		return &automations.ExecutionResult{
			Status:       automations.StatusReview,
			VerifyPassed: true,
			Summary:      strings.TrimSpace(outBuf.String()),
		}, nil
	}
}
