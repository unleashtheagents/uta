package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/redact"
	"github.com/unleashtheagents/uta/internal/skills"
	"github.com/unleashtheagents/uta/internal/store"
)

func newSkillsCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "skills",
		Short: "discover and crystallize workspace rules, progressive skills, and subagents (agy, claude, uta)",
		Long: `Discover, inspect, and crystallize project customizations across Google
Antigravity (agy), Anthropic Claude Code (claude), OpenAI Codex, and uta:

  - Hierarchical Rules: AGENTS.md, CLAUDE.md, GEMINI.md, .uta/rules/*.md, .agents/rules/*.md
  - Progressive Skills: skills/<name>/SKILL.md under .uta/, .agents/, .claude/, and global homes
  - Subagents:          .claude/agents/*.md, .uta/agents/*.md, .agents/agents/*.md
  - Lifecycle Hooks:    .uta/hooks.json, .agents/hooks.json
  - Crystallization:    uta skills crystallize [session] distills a verified trajectory into SKILL.md

Discovered workspace rules and progressive skill summaries are automatically
injected into OpenAI-compatible & Nebius Token Factory agent sessions.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSkillsList(cmd, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit discovered customizations as JSON")

	var listJSON bool
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "list all discovered rules, skills, subagents, and hooks",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSkillsList(cmd, listJSON)
		},
	}
	listCmd.Flags().BoolVar(&listJSON, "json", false, "emit discovered customizations as JSON")

	showCmd := &cobra.Command{
		Use:   "show <name>",
		Short: "display the full instructions of a discovered skill, rule, or subagent",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cwd, _ := os.Getwd()
			home, _ := paths.UserHome()
			cat := skills.Discover(cwd, home)
			it, ok := cat.Find(args[0])
			if !ok {
				return fmt.Errorf("skill or rule %q not found in %s", args[0], cwd)
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "name:        %s\nkind:        %s\necosystem:   %s\nscope:       %s\ntrigger:     %s\npath:        %s\ndescription: %s\n\n%s\n",
				it.Name, it.Kind, it.Ecosystem, it.Scope, it.Trigger, it.Path, it.Description, it.Body)
			return nil
		},
	}

	cmd.AddCommand(listCmd, showCmd, newSkillsCrystallizeCmd())
	return cmd
}

func newSkillsCrystallizeCmd() *cobra.Command {
	var (
		skillName string
		outDir    string
		overwrite bool
	)
	cmd := &cobra.Command{
		Use:   "crystallize [session-id]",
		Short: "distill a verified passing session trajectory into a reusable .agents/skills/<name>/SKILL.md playbook",
		Long: `Extract the DAG plan, tool commands, verification gates, and outcome from a
completed session (defaults to the most recent completed session), scrub any
secret-shaped tokens, and write a portable SKILL.md playbook under .agents/skills/
so uta, Claude Code, Antigravity (agy), and Codex reuse the workflow automatically.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()

			target := ""
			if len(args) == 1 {
				target = strings.TrimSpace(args[0])
			}
			sessionID, err := resolveCrystallizeSession(app.Store, target)
			if err != nil {
				return err
			}
			sess, err := app.Store.GetSession(sessionID)
			if err != nil {
				return err
			}
			if sess.Status != "completed" {
				return fmt.Errorf("session %s has status %q; only completed sessions can be crystallized into reusable skills", shortID(sessionID), sess.Status)
			}
			subs, _ := app.Store.SubtaskListBySession(sessionID, 0, 0)
			events, _ := app.Store.ListEvents(sessionID, 500, 0)

			var finalAnswer string
			if sess.FinalAnswerRef != "" && app.Blobs != nil {
				var buf bytes.Buffer
				if app.Blobs.Get(sess.FinalAnswerRef, &buf) == nil {
					finalAnswer = buf.String()
				}
			}

			slug := sanitizeSkillSlug(skillName)
			if slug == "" {
				slug = sanitizeSkillSlug(sess.Goal)
			}
			if slug == "" {
				slug = "workflow-" + shortID(sessionID)
			}

			baseDir := outDir
			if strings.TrimSpace(baseDir) == "" {
				root := app.ProjectRoot
				if root == "" {
					root, _ = os.Getwd()
				}
				baseDir = filepath.Join(root, ".agents", "skills")
			}
			skillPath := filepath.Join(baseDir, slug, "SKILL.md")
			if !overwrite {
				if _, serr := os.Stat(skillPath); serr == nil {
					return fmt.Errorf("skill %s already exists (pass --overwrite or --name <slug>)", skillPath)
				}
			}
			if err := os.MkdirAll(filepath.Dir(skillPath), 0o755); err != nil {
				return err
			}

			md := renderCrystallizedSkillMarkdown(slug, sess, subs, events, finalAnswer)
			if err := os.WriteFile(skillPath, []byte(md), 0o644); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "crystallized session %s → %s\n", shortID(sessionID), skillPath)
			return nil
		},
	}
	cmd.Flags().StringVar(&skillName, "name", "", "skill slug name (defaults to kebab-case derived from session goal)")
	cmd.Flags().StringVar(&outDir, "dir", "", "parent skills directory (defaults to <project>/.agents/skills)")
	cmd.Flags().BoolVar(&overwrite, "overwrite", false, "overwrite an existing SKILL.md if present")
	return cmd
}

func resolveCrystallizeSession(st *store.Store, arg string) (string, error) {
	if arg == "" || arg == "latest" {
		rows, err := st.ListSessions(25, 0, "completed")
		if err != nil {
			return "", err
		}
		if len(rows) == 0 {
			return "", errors.New("no completed sessions found in SQLite store")
		}
		return rows[0].ID, nil
	}
	return st.ResolveSessionID(arg)
}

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

func runSkillsList(cmd *cobra.Command, asJSON bool) error {
	cwd, _ := os.Getwd()
	home, _ := paths.UserHome()
	cat := skills.Discover(cwd, home)
	if asJSON {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(cat)
	}
	out := cmd.OutOrStdout()
	if len(cat.Items) == 0 {
		fmt.Fprintf(out, "No rules or skills discovered in %s\n", cat.Workdir)
		fmt.Fprintln(out, "Tip: add AGENTS.md, CLAUDE.md, GEMINI.md, or run 'uta skills crystallize'")
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "KIND\tNAME\tECOSYSTEM\tSCOPE\tTRIGGER\tDESCRIPTION")
	for _, it := range cat.Items {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			it.Kind, it.Name, it.Ecosystem, it.Scope, it.Trigger, truncateLine(it.Description, 64))
	}
	return tw.Flush()
}
