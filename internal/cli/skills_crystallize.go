package cli

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/redact"
	"github.com/unleashtheagents/uta/internal/skills"
	"github.com/unleashtheagents/uta/internal/store"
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

// sanitizeSkillSlug derives a concise kebab-case skill slug after redacting
// secrets (retained for helper callers and backward-compatible unit tests).
func sanitizeSkillSlug(s string) string {
	s, _ = redact.String(s)
	s = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "[demo]")
	var parts []string
	var cur strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			cur.WriteRune(r)
		} else if unicode.IsSpace(r) || r == '-' || r == '_' || r == '/' {
			if cur.Len() > 0 {
				parts = append(parts, cur.String())
				cur.Reset()
			}
		}
	}
	if cur.Len() > 0 {
		parts = append(parts, cur.String())
	}
	stop := map[string]bool{"the": true, "and": true, "for": true, "with": true, "into": true, "from": true, "this": true, "that": true}
	var filtered []string
	for _, p := range parts {
		if stop[p] && len(parts) > 3 {
			continue
		}
		filtered = append(filtered, p)
		if len(filtered) >= 5 {
			break
		}
	}
	return strings.Join(filtered, "-")
}

// renderCrystallizedSkillMarkdown renders a secret-redacted SKILL.md playbook
// from raw store rows (retained for helper callers and backward-compatible tests).
func renderCrystallizedSkillMarkdown(slug string, sess store.Session, subs []store.Subtask, events []store.EventRow, finalAnswer string) string {
	cleanGoal, _ := redact.String(strings.TrimSpace(sess.Goal))
	cleanAnswer, _ := redact.String(strings.TrimSpace(finalAnswer))
	desc := truncateRunes(strings.ReplaceAll(cleanGoal, "\n", " "), 140)
	if desc == "" {
		desc = "Reusable workflow playbook crystallized from verified uta trajectory " + shortID(sess.ID)
	}

	var gates []string
	var toolsUsed []string
	seenGate := map[string]bool{}
	seenTool := map[string]bool{}
	for _, ev := range events {
		switch ev.Kind {
		case "gate_passed":
			var p struct {
				Cmd string `json:"cmd"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil && strings.TrimSpace(p.Cmd) != "" {
				c, _ := redact.String(strings.TrimSpace(p.Cmd))
				if !seenGate[c] {
					seenGate[c] = true
					gates = append(gates, c)
				}
			}
		case "subtask_tool_call":
			var p struct {
				Tool string `json:"tool_name"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil && p.Tool != "" && !seenTool[p.Tool] {
				seenTool[p.Tool] = true
				toolsUsed = append(toolsUsed, p.Tool)
			}
		}
	}

	var b strings.Builder
	b.WriteString("---\n")
	fmt.Fprintf(&b, "name: %s\n", slug)
	fmt.Fprintf(&b, "description: %q\n", "Reusable playbook for: "+desc)
	b.WriteString("trigger: on_demand\n")
	b.WriteString("---\n\n")
	fmt.Fprintf(&b, "# %s\n\n", slug)
	fmt.Fprintf(&b, "Crystallized from verified `uta` trajectory `%s` (mode: `%s`).\n\n",
		shortID(sess.ID), firstNonEmptyStr(sess.ModeName, "default"))
	fmt.Fprintf(&b, "## Reference Goal\n\n%s\n\n", cleanGoal)

	if len(subs) > 0 {
		b.WriteString("## Verified Execution Decomposition\n\n")
		for i, st := range subs {
			title, _ := redact.String(firstNonEmptyStr(st.Title, st.SpecID))
			specID := firstNonEmptyStr(st.SpecID, fmt.Sprintf("s%d", i+1))
			fmt.Fprintf(&b, "%d. **[%s]** %s", i+1, specID, title)
			if st.Worker != "" {
				fmt.Fprintf(&b, " _(worker: `%s`)_", st.Worker)
			}
			b.WriteString("\n")
			if res := strings.TrimSpace(st.ResultText); res != "" {
				cleanRes, _ := redact.String(res)
				fmt.Fprintf(&b, "   - Outcome: %s\n", truncateRunes(strings.ReplaceAll(cleanRes, "\n", " "), 200))
			}
		}
		b.WriteString("\n")
	}

	if len(toolsUsed) > 0 {
		fmt.Fprintf(&b, "## Tool Capabilities Exercised\n\n- `%s`\n\n", strings.Join(toolsUsed, "`, `"))
	}

	if len(gates) > 0 {
		b.WriteString("## Verification Gates\n\nRun these checks before considering the workflow complete:\n\n```bash\n")
		for _, g := range gates {
			b.WriteString(g + "\n")
		}
		b.WriteString("```\n\n")
	}

	if cleanAnswer != "" {
		b.WriteString("## Reference Outcome Summary\n\n")
		b.WriteString(truncateRunes(cleanAnswer, 1200))
		b.WriteString("\n")
	}
	return b.String()
}
