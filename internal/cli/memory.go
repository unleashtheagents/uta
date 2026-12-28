package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/redact"
)

// newMemoryCmd exposes operator-facing commands over the bi-temporal
// institutional-memory store: stats, list, add, supersede, forget, and dream.
func newMemoryCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "memory",
		Short: "inspect and curate the cross-mode institutional-memory store",
		Long: `Inspect, curate, and consolidate uta's bi-temporal institutional memory.

Active facts (valid_until IS NULL) feed planner prompts, 'uta recall', and
steer 'recall' expressions. Superseding or forgetting a fact marks valid_until
without deleting its audit row; pass --all / --include-historical on 'list' or
'stats' to view full provenance.`,
	}
	cmd.AddCommand(
		newMemoryStatsCmd(),
		newMemoryListCmd(),
		newMemoryAddCmd(),
		newMemorySupersedeCmd(),
		newMemoryForgetCmd(),
		newMemoryDreamCmd(),
	)
	return cmd
}

func newMemoryStatsCmd() *cobra.Command {
	var (
		asJSON            bool
		includeHistorical bool
	)
	cmd := &cobra.Command{
		Use:   "stats",
		Short: "show fact counts by source mode",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()

			mem := memory.NewFromEnv(app.Store.DB)
			listOpts := memory.ListOptions{IncludeHistorical: includeHistorical}
			counts, err := mem.CountsByModeWithOptions(listOpts)
			if err != nil {
				return err
			}
			total, err := mem.TotalWithOptions(listOpts)
			if err != nil {
				return err
			}

			if asJSON {
				out := map[string]any{
					"total":          total,
					"by_source_mode": counts,
				}
				if includeHistorical {
					out["include_historical"] = true
				}
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(out)
			}

			modes := make([]string, 0, len(counts))
			for m := range counts {
				modes = append(modes, m)
			}
			sort.Strings(modes)

			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "SOURCE_MODE\tCOUNT")
			for _, m := range modes {
				label := m
				if label == "" {
					label = "(none)"
				}
				fmt.Fprintf(tw, "%s\t%d\n", label, counts[m])
			}
			fmt.Fprintf(tw, "TOTAL\t%d\n", total)
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit JSON")
	cmd.Flags().BoolVar(&includeHistorical, "all", false, "include superseded and forgotten facts")
	cmd.Flags().BoolVar(&includeHistorical, "include-historical", false, "include superseded and forgotten facts")
	return cmd
}

func newMemoryListCmd() *cobra.Command {
	var (
		sourceMode        string
		kind              string
		sinceStr          string
		asOfStr           string
		limit             int
		includeHistorical bool
		asJSON            bool
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "list active institutional facts (or full history with --all)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()

			var sinceCutoff time.Time
			if strings.TrimSpace(sinceStr) != "" {
				dur, derr := parseSinceDuration(sinceStr)
				if derr != nil {
					return derr
				}
				if dur > 0 {
					sinceCutoff = time.Now().Add(-dur)
				}
			}

			var asOf time.Time
			if strings.TrimSpace(asOfStr) != "" {
				parsed, perr := parseMemoryAsOfTime(asOfStr)
				if perr != nil {
					return perr
				}
				asOf = parsed
			}

			mem := memory.NewFromEnv(app.Store.DB)
			facts, err := mem.List(memory.ListOptions{
				IncludeHistorical: includeHistorical,
				AsOf:              asOf,
				SourceMode:        strings.TrimSpace(sourceMode),
				Kind:              strings.TrimSpace(kind),
				Limit:             limit,
				Since:             sinceCutoff,
			})
			if err != nil {
				return err
			}
			if facts == nil {
				facts = []memory.Fact{}
			}

			if asJSON {
				return writeJSON(cmd.OutOrStdout(), facts)
			}

			out := cmd.OutOrStdout()
			if len(facts) == 0 {
				fmt.Fprintln(out, "no matching facts recorded.")
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tMODE\tKIND\tCONF\tSTATE\tCREATED\tTAGS\tBODY")
			for _, f := range facts {
				modeLabel := f.SourceMode
				if modeLabel == "" {
					modeLabel = "(none)"
				}
				state := "active"
				if f.SupersededBy != nil {
					state = fmt.Sprintf("superseded->#%d", *f.SupersededBy)
				} else if f.ValidUntil != nil {
					state = "forgotten"
				}
				tagsLabel := "-"
				if len(f.Tags) > 0 {
					tagsLabel = strings.Join(f.Tags, ",")
				}
				fmt.Fprintf(tw, "%d\t%s\t%s\t%.2f\t%s\t%s\t%s\t%s\n",
					f.ID,
					modeLabel,
					f.Kind,
					f.Confidence,
					state,
					f.CreatedAt.UTC().Format("2006-01-02"),
					truncateLine(tagsLabel, 28),
					truncateLine(f.Body, 64),
				)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&sourceMode, "mode", "", "filter by source_mode")
	cmd.Flags().StringVarP(&kind, "kind", "k", "", "filter by fact kind (e.g. note, lint_rule, session_outcome)")
	cmd.Flags().StringVar(&sinceStr, "since", "", "only facts created within this window (e.g. 24h, 7d)")
	cmd.Flags().StringVar(&asOfStr, "as-of", "", "show facts valid at timestamp (RFC3339 or YYYY-MM-DD)")
	cmd.Flags().IntVar(&limit, "limit", 50, "max facts to return (0 = all)")
	cmd.Flags().BoolVar(&includeHistorical, "all", false, "include superseded and forgotten facts")
	cmd.Flags().BoolVar(&includeHistorical, "include-historical", false, "include superseded and forgotten facts")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit JSON")
	return cmd
}

func newMemoryAddCmd() *cobra.Command {
	var (
		kind       string
		body       string
		sourceMode string
		sessionID  string
		gitCommit  string
		confidence float64
		tags       []string
		moreTags   []string
		asJSON     bool
	)
	cmd := &cobra.Command{
		Use:   "add [body]",
		Short: "record a new institutional fact",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(body) == "" && len(args) > 0 {
				body = args[0]
			}
			body = strings.TrimSpace(body)
			if body == "" {
				return errors.New("fact body is required (pass as argument or via --body)")
			}
			cleanBody, _ := redact.String(body)

			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()

			if strings.TrimSpace(gitCommit) == "" {
				workdir := app.ProjectRoot
				if workdir == "" {
					workdir, _ = os.Getwd()
				}
				gitCommit = resolveMemoryGitCommit(workdir)
			}

			allTags := append(append([]string(nil), tags...), moreTags...)
			mem := memory.NewFromEnv(app.Store.DB)
			id, err := mem.Write(memory.Fact{
				SourceMode:      strings.TrimSpace(sourceMode),
				SourceSessionID: strings.TrimSpace(sessionID),
				Kind:            strings.TrimSpace(kind),
				Body:            cleanBody,
				Tags:            allTags,
				Confidence:      confidence,
				GitCommit:       strings.TrimSpace(gitCommit),
			})
			if err != nil {
				return err
			}

			written, err := mem.Get(id)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), written)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "added fact #%d (%s, confidence=%.2f)\n", written.ID, written.Kind, written.Confidence)
			return nil
		},
	}
	cmd.Flags().StringVarP(&kind, "kind", "k", "note", "fact kind (note|lint_rule|architecture|...)")
	cmd.Flags().StringVarP(&body, "body", "b", "", "fact body text")
	cmd.Flags().StringVar(&sourceMode, "mode", "", "source MissionProfile mode")
	cmd.Flags().StringVar(&sessionID, "session", "", "optional source session ID")
	cmd.Flags().StringVar(&gitCommit, "git-commit", "", "git commit SHA (auto-detected from HEAD when unset)")
	cmd.Flags().Float64Var(&confidence, "confidence", 1.0, "confidence weight in (0, 1]")
	cmd.Flags().StringSliceVarP(&tags, "tag", "t", nil, "tag (repeatable or comma-separated)")
	cmd.Flags().StringSliceVar(&moreTags, "tags", nil, "comma-separated tags")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit JSON")
	return cmd
}

func newMemorySupersedeCmd() *cobra.Command {
	var (
		kind       string
		body       string
		sourceMode string
		gitCommit  string
		confidence float64
		tags       []string
		moreTags   []string
		asJSON     bool
	)
	cmd := &cobra.Command{
		Use:   "supersede <old-id> [new-body]",
		Short: "supersede an outdated fact while preserving bi-temporal history",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			oldID, err := strconv.ParseInt(strings.TrimSpace(args[0]), 10, 64)
			if err != nil || oldID <= 0 {
				return fmt.Errorf("invalid fact id %q", args[0])
			}
			if strings.TrimSpace(body) == "" && len(args) == 2 {
				body = args[1]
			}
			body = strings.TrimSpace(body)
			if body == "" {
				return errors.New("replacement body is required (pass as second argument or via --body)")
			}
			cleanBody, _ := redact.String(body)

			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()

			if strings.TrimSpace(gitCommit) == "" {
				workdir := app.ProjectRoot
				if workdir == "" {
					workdir, _ = os.Getwd()
				}
				gitCommit = resolveMemoryGitCommit(workdir)
			}

			var replacementTags []string
			if cmd.Flags().Changed("tag") || cmd.Flags().Changed("tags") {
				replacementTags = append(append([]string(nil), tags...), moreTags...)
			}

			mem := memory.NewFromEnv(app.Store.DB)
			newID, err := mem.Supersede(oldID, memory.Fact{
				SourceMode: strings.TrimSpace(sourceMode),
				Kind:       strings.TrimSpace(kind),
				Body:       cleanBody,
				Tags:       replacementTags,
				Confidence: confidence,
				GitCommit:  strings.TrimSpace(gitCommit),
			})
			if err != nil {
				return err
			}

			written, err := mem.Get(newID)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), map[string]any{
					"superseded_id": oldID,
					"new_fact":      written,
				})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "superseded fact #%d -> #%d (%s)\n", oldID, written.ID, written.Kind)
			return nil
		},
	}
	cmd.Flags().StringVarP(&kind, "kind", "k", "", "replacement kind (defaults to old fact's kind)")
	cmd.Flags().StringVarP(&body, "body", "b", "", "replacement fact body")
	cmd.Flags().StringVar(&sourceMode, "mode", "", "replacement source mode (defaults to old fact's mode)")
	cmd.Flags().StringVar(&gitCommit, "git-commit", "", "git commit SHA (auto-detected from HEAD when unset)")
	cmd.Flags().Float64Var(&confidence, "confidence", 1.0, "confidence weight in (0, 1]")
	cmd.Flags().StringSliceVarP(&tags, "tag", "t", nil, "replacement tag (inherits old tags when omitted)")
	cmd.Flags().StringSliceVar(&moreTags, "tags", nil, "comma-separated replacement tags")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit JSON")
	return cmd
}

func newMemoryForgetCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "forget <id>",
		Short: "retire an institutional fact (marks valid_until, keeps audit row)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := strconv.ParseInt(strings.TrimSpace(args[0]), 10, 64)
			if err != nil || id <= 0 {
				return fmt.Errorf("invalid fact id %q", args[0])
			}

			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()

			mem := memory.NewFromEnv(app.Store.DB)
			if err := mem.Forget(id); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), map[string]any{
					"forgotten_id": id,
					"status":       "inactive",
				})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "forgot fact #%d (audit history preserved)\n", id)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit JSON")
	return cmd
}

func parseMemoryAsOfTime(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, nil
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		return t.Add(24*time.Hour - time.Nanosecond), nil
	}
	return time.Time{}, fmt.Errorf("invalid --as-of timestamp %q (use RFC3339 or YYYY-MM-DD)", raw)
}

func resolveMemoryGitCommit(workdir string) string {
	if strings.TrimSpace(workdir) == "" {
		return ""
	}
	if _, err := exec.LookPath("git"); err != nil {
		return ""
	}
	out, err := exec.Command("git", "-C", workdir, "rev-parse", "--short=12", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
