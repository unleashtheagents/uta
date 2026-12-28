package cli

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/skills"
)

func newSkillsCrystallizeCmd() *cobra.Command {
	var (
		fromSession string
		sinceStr    string
		global      bool
		dryRun      bool
		workerName  string
		timeout     time.Duration
		asJSON      bool
		skillName   string
		outDir      string
		overwrite   bool
	)
	cmd := &cobra.Command{
		Use:   "crystallize [session-id]",
		Short: "synthesize verified passing trajectories into reusable SKILL.md playbooks",
		Long: `Turn verified passing uta sessions into portable progressive-disclosure skills:

  <workdir>/.uta/skills/<slug>/SKILL.md   (default workspace scope)
  <home>/skills/<slug>/SKILL.md           (with --global)
  <dir>/<slug>/SKILL.md                   (with --dir, e.g. .agents/skills)

Pass a session ID (or 'latest') positionally or via --from-session, or omit
both to scan recent verified passing sessions within --since (default 7d).

Generated skills include valid YAML frontmatter (name, description,
trigger: on_demand) immediately discoverable by 'uta skills list', Claude Code,
Codex, and Google Antigravity, with all text scrubbed via internal/redact before
disk writes. Repeated tool approvals across the trajectories are surfaced as
recommended .uta/permissions.yaml allow rules.`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeSessionIDs,
		RunE: func(cmd *cobra.Command, args []string) error {
			fromSession = strings.TrimSpace(fromSession)
			if len(args) == 1 {
				pos := strings.TrimSpace(args[0])
				if pos != "" {
					if fromSession != "" {
						return errors.New("positional session-id and --from-session are mutually exclusive")
					}
					fromSession = pos
				}
			}
			if fromSession != "" && cmd.Flags().Changed("since") {
				return errors.New("--from-session and --since are mutually exclusive")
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

			var traces []skills.SessionTrace
			requireGate := true
			if fromSession != "" {
				resolvedID, rerr := app.Store.ResolveSessionID(fromSession)
				if rerr != nil {
					return rerr
				}
				tr, lerr := skills.LoadSessionTrace(app.Store.DB, resolvedID)
				if lerr != nil {
					if errors.Is(lerr, sql.ErrNoRows) {
						return fmt.Errorf("session not found: %s", resolvedID)
					}
					return lerr
				}
				if !skills.IsVerifiedPassing(tr, false) {
					return fmt.Errorf("session %s is not a verified passing run (status=%s)", shortID(resolvedID), tr.Status)
				}
				traces = []skills.SessionTrace{tr}
				requireGate = false
			} else {
				since, perr := parseSinceDuration(sinceStr)
				if perr != nil {
					return perr
				}
				if since <= 0 {
					since = 7 * 24 * time.Hour
				}
				traces, err = skills.LoadRecentSessionTraces(app.Store.DB, time.Now().Add(-since), 100)
				if err != nil {
					return err
				}
			}

			completer, workerLabel, err := resolveCompactCompleter(ctx, app, workerName, workdir, timeout)
			if err != nil {
				return err
			}
			if !asJSON {
				fmt.Fprintf(cmd.ErrOrStderr(), "[uta] skills crystallize · sessions=%d · worker=%s · global=%t · dry-run=%t\n",
					len(traces), workerLabel, global, dryRun)
			}

			var completeFn skills.CompleteFunc
			if completer != nil {
				completeFn = skills.CompleteFunc(completer)
			}
			refuseOverwrite := cmd.Flags().Changed("overwrite") && !overwrite
			rep, err := skills.Crystallize(ctx, traces, skills.CrystallizeOptions{
				Workdir:         workdir,
				GlobalHome:      app.GlobalHome,
				Global:          global,
				DryRun:          dryRun,
				RequireGate:     requireGate,
				MinApprovals:    2,
				SkillName:       strings.TrimSpace(skillName),
				OutDir:          strings.TrimSpace(outDir),
				RefuseOverwrite: refuseOverwrite,
				Complete:        completeFn,
			})
			if err != nil {
				return err
			}

			if asJSON {
				return writeJSON(cmd.OutOrStdout(), rep)
			}
			renderCrystallizeReport(cmd.OutOrStdout(), rep)
			return nil
		},
	}
	cmd.Flags().StringVar(&fromSession, "from-session", "", "crystallize a specific session ID, short prefix, or 'latest'")
	cmd.Flags().StringVar(&sinceStr, "since", "7d", "window of recent sessions to inspect when --from-session is unset (e.g. 24h, 7d)")
	cmd.Flags().BoolVar(&global, "global", false, "write skills to <home>/skills/<slug>/SKILL.md instead of .uta/skills/")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "preview crystallized skills and permission suggestions without writing files")
	cmd.Flags().StringVar(&workerName, "worker", "", "provider for LLM skill refinement (e.g. nebius, claude, or 'off' for deterministic mode)")
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Minute, "timeout for the crystallization provider call")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit JSON")
	cmd.Flags().StringVar(&skillName, "name", "", "override generated skill slug name")
	cmd.Flags().StringVar(&outDir, "dir", "", "override parent skills directory (e.g. .agents/skills)")
	cmd.Flags().BoolVar(&overwrite, "overwrite", true, "overwrite an existing SKILL.md if present")
	return cmd
}

func renderCrystallizeReport(out io.Writer, rep *skills.CrystallizeReport) {
	prefix := "skills crystallize"
	if rep.DryRun {
		prefix = "skills crystallize (dry-run)"
	}
	fmt.Fprintf(out, "%s · scanned=%d · verified=%d · skills=%d\n",
		prefix, rep.ScannedSessions, rep.VerifiedSessions, len(rep.Skills))

	if len(rep.Skills) == 0 {
		fmt.Fprintln(out, "  (no verified passing sessions matched; run a session with --verify or gates first)")
	}
	for _, sk := range rep.Skills {
		action := "wrote"
		if rep.DryRun {
			action = "would write"
		}
		fmt.Fprintf(out, "  [%s] %s (%s) -> %s\n", action, sk.Name, sk.Scope, sk.Path)
		fmt.Fprintf(out, "    description: %s\n", sk.Description)
		if len(sk.Redactions) > 0 {
			fmt.Fprintf(out, "    redacted: %v\n", sk.Redactions)
		}
	}

	if len(rep.PermissionSuggestions) > 0 {
		fmt.Fprintln(out, "\n  suggested .uta/permissions.yaml rules from repeated approvals:")
		for _, p := range rep.PermissionSuggestions {
			fmt.Fprintf(out, "    uta permissions allow %q   # %s\n", p.Rule, p.Rationale)
		}
	}
}
