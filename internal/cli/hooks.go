package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/hooks"
	"github.com/unleashtheagents/uta/internal/paths"
)

// newHooksCmd builds the `uta hooks` command tree. It accepts an optional *App
// so both root.go (`newHooksCmd()`) and explicit App-injected callers
// (`newHooksCmd(app)`) work without friction.
func newHooksCmd(apps ...*App) *cobra.Command {
	var injected *App
	if len(apps) > 0 {
		injected = apps[0]
	}

	var workdirFlag string
	var listJSON bool
	var listEvent string

	resolveContext := func() (repoDir, utaHome string, err error) {
		if injected != nil {
			utaHome = injected.GlobalHome
			repoDir = injected.EffectiveWorkdir(workdirFlag)
			if utaHome == "" {
				utaHome, err = paths.Home()
			}
			return repoDir, utaHome, err
		}
		utaHome, err = paths.Home()
		if err != nil {
			return "", "", err
		}
		if strings.TrimSpace(workdirFlag) != "" {
			return workdirFlag, utaHome, nil
		}
		cwd, cwdErr := os.Getwd()
		if cwdErr != nil {
			return "", utaHome, cwdErr
		}
		if root, ok := paths.FindProjectRoot(cwd); ok {
			return root, utaHome, nil
		}
		if gitRoot, ok := findGitRoot(cwd); ok {
			return gitRoot, utaHome, nil
		}
		return cwd, utaHome, nil
	}

	cmd := &cobra.Command{
		Use:          "hooks",
		Short:        "inspect, test, and validate universal runtime lifecycle hooks",
		SilenceUsage: true,
		Long: `Inspect, test, and validate universal runtime lifecycle hooks across:

  - User-level (always trusted):  ~/.uta/hooks.json
  - Repo-local (trust-gated):     <repo>/.uta/hooks.json
                                  <repo>/.agents/hooks.json
                                  <repo>/.claude/settings.json ("hooks" section)

Repo-local shell and HTTP hooks NEVER execute unless the repository is explicitly
trusted via UTA_TRUST_REPO=1 or ~/.uta/trusted_repos.json.

Supported events: SessionStart, PreToolUse, PostToolUse, PostToolUseFailure,
WaveComplete, TaskCompleted, Stop.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			repoDir, utaHome, err := resolveContext()
			if err != nil {
				return err
			}
			return runHooksList(cmd, repoDir, utaHome, listEvent, listJSON)
		},
	}
	cmd.PersistentFlags().StringVar(&workdirFlag, "workdir", "", "repository directory to inspect (defaults to workspace root or cwd)")
	cmd.Flags().BoolVar(&listJSON, "json", false, "emit effective hooks as JSON")
	cmd.Flags().StringVar(&listEvent, "event", "", "filter hooks by lifecycle event")

	cmd.AddCommand(
		newHooksListCmd(resolveContext),
		newHooksTestCmd(resolveContext),
		newHooksValidateCmd(resolveContext),
	)
	return cmd
}

type hooksContextResolver func() (repoDir, utaHome string, err error)

func newHooksListCmd(resolve hooksContextResolver) *cobra.Command {
	var asJSON bool
	var eventFilter string

	cmd := &cobra.Command{
		Use:   "list",
		Short: "list effective user and repo hooks, source files, trust status, and events",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			repoDir, utaHome, err := resolve()
			if err != nil {
				return err
			}
			return runHooksList(cmd, repoDir, utaHome, eventFilter, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit effective hooks as JSON")
	cmd.Flags().StringVar(&eventFilter, "event", "", "filter hooks by lifecycle event")
	return cmd
}

type hooksListPayload struct {
	Workdir     string             `json:"workdir"`
	UTAHome     string             `json:"uta_home"`
	RepoTrusted bool               `json:"repo_trusted"`
	Sources     []hooks.SourceInfo `json:"sources"`
	Hooks       []hooks.HookSpec   `json:"hooks"`
}

func runHooksList(cmd *cobra.Command, repoDir, utaHome, eventFilter string, asJSON bool) error {
	mgr, err := hooks.Load(repoDir, utaHome)
	if err != nil {
		return err
	}

	var filterEv hooks.Event
	if strings.TrimSpace(eventFilter) != "" {
		ev, ok := hooks.ParseEvent(eventFilter)
		if !ok {
			return fmt.Errorf("unknown hook event %q (valid: %s)", eventFilter, joinHookEvents())
		}
		filterEv = ev
	}

	allHooks := mgr.Hooks()
	filtered := make([]hooks.HookSpec, 0, len(allHooks))
	for _, h := range allHooks {
		if filterEv != "" && h.Event != filterEv {
			continue
		}
		filtered = append(filtered, h)
	}

	out := cmd.OutOrStdout()
	if asJSON {
		payload := hooksListPayload{
			Workdir:     repoDir,
			UTAHome:     utaHome,
			RepoTrusted: mgr.RepoTrusted(),
			Sources:     mgr.Sources(),
			Hooks:       filtered,
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(payload)
	}

	trustLabel := "untrusted (repo-local hooks blocked)"
	if mgr.RepoTrusted() {
		trustLabel = "trusted"
	}
	fmt.Fprintf(out, "workdir:     %s\n", repoDir)
	fmt.Fprintf(out, "repo trust:  %s\n", trustLabel)

	sources := mgr.Sources()
	if len(sources) > 0 {
		fmt.Fprintln(out, "sources:")
		for _, src := range sources {
			status := "trusted"
			if !src.Trusted {
				status = "untrusted (blocked)"
			}
			if src.Error != "" {
				fmt.Fprintf(out, "  - %s [%s/%s, %s] ERROR: %s\n", src.Path, src.Scope, src.Ecosystem, status, src.Error)
			} else {
				fmt.Fprintf(out, "  - %s [%s/%s, %s] (%d hook(s))\n", src.Path, src.Scope, src.Ecosystem, status, src.HookCount)
			}
		}
	}

	if len(filtered) == 0 {
		fmt.Fprintln(out, "\nNo lifecycle hooks configured.")
		fmt.Fprintf(out, "Tip: create %s or %s\n", hooks.UserHooksFile(utaHome), filepath.Join(repoDir, ".uta", "hooks.json"))
		return nil
	}

	fmt.Fprintln(out)
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "EVENT\tMATCHER\tTYPE\tMODE\tTIMEOUT\tSCOPE\tTRUST\tSOURCE\tTARGET")
	for _, h := range filtered {
		matcher := h.Matcher
		if matcher == "" {
			matcher = "*"
		}
		trust := "trusted"
		if !h.Trusted {
			trust = "blocked (untrusted)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%dms\t%s\t%s\t%s\t%s\n",
			h.Event,
			matcher,
			h.Type,
			h.EffectiveMode(),
			h.TimeoutMS,
			h.Scope,
			trust,
			shortHookSource(h.Source, repoDir),
			truncateLine(h.TargetSummary(), 56),
		)
	}
	return tw.Flush()
}

func newHooksTestCmd(resolve hooksContextResolver) *cobra.Command {
	var (
		toolName  string
		inputJSON string
		dryRun    bool
		asJSON    bool
		sessionID string
		summary   string
	)

	cmd := &cobra.Command{
		Use:   "test <event>",
		Short: "test matching hooks for a lifecycle event (dry-run or live)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ev, ok := hooks.ParseEvent(args[0])
			if !ok {
				return fmt.Errorf("unknown hook event %q (valid: %s)", args[0], joinHookEvents())
			}

			rawInput := strings.TrimSpace(inputJSON)
			if rawInput == "" {
				rawInput = "{}"
			}
			if !json.Valid([]byte(rawInput)) {
				return fmt.Errorf("--input-json is not valid JSON")
			}

			repoDir, utaHome, err := resolve()
			if err != nil {
				return err
			}
			mgr, err := hooks.Load(repoDir, utaHome)
			if err != nil {
				return err
			}

			payload := hooks.HookPayload{
				Event:     ev,
				SessionID: sessionID,
				Workdir:   repoDir,
				Tool:      toolName,
				Input:     json.RawMessage(rawInput),
				Summary:   summary,
			}

			res := mgr.TestHook(cmd.Context(), ev, payload, hooks.TestOptions{DryRun: dryRun})
			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(res)
			}

			modeLabel := "live"
			if dryRun {
				modeLabel = "dry-run"
			}
			fmt.Fprintf(out, "event:       %s (%s)\n", res.Event, modeLabel)
			if toolName != "" {
				fmt.Fprintf(out, "tool:        %s\n", toolName)
			}
			fmt.Fprintf(out, "decision:    %s\n", res.Decision)
			if res.Reason != "" {
				fmt.Fprintf(out, "reason:      %s\n", res.Reason)
			}
			if len(res.Overwrite) > 0 {
				fmt.Fprintf(out, "overwrite:   %s\n", string(res.Overwrite))
			}
			if res.HasOverwriteResult {
				fmt.Fprintf(out, "overwriteResult: %s\n", res.OverwriteResult)
			}
			fmt.Fprintf(out, "latency:     %dms\n", res.DurationMS)

			if len(res.Outcomes) == 0 {
				fmt.Fprintln(out, "\nNo hooks matched this event/tool.")
				return nil
			}

			fmt.Fprintln(out)
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "HOOK\tTYPE\tSTATUS\tDECISION\tLATENCY\tDETAIL")
			for _, o := range res.Outcomes {
				name := o.Hook.Name
				if name == "" {
					name = o.EvaluatorName
				}
				detail := o.Reason
				if detail == "" {
					detail = o.Error
				}
				if detail == "" && len(o.Overwrite) > 0 {
					detail = "overwrite=" + string(o.Overwrite)
				}
				if detail == "" && o.HasOverwriteResult {
					detail = "overwriteResult=" + o.OverwriteResult
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%dms\t%s\n",
					name, o.Hook.Type, o.Status, o.Decision, o.DurationMS, truncateLine(detail, 72))
			}
			return tw.Flush()
		},
	}

	cmd.Flags().StringVar(&toolName, "tool", "", "tool name to match against hook matchers (e.g. bash, write_file)")
	cmd.Flags().StringVar(&inputJSON, "input-json", "{}", "JSON payload for tool input")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "show matched hooks and trust status without executing commands/HTTP")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit test result as JSON")
	cmd.Flags().StringVar(&sessionID, "session", "test-session", "session ID included in the test payload")
	cmd.Flags().StringVar(&summary, "summary", "", "summary/output text included in the test payload")
	return cmd
}

func newHooksValidateCmd(resolve hooksContextResolver) *cobra.Command {
	var (
		asJSON bool
		files  []string
	)

	cmd := &cobra.Command{
		Use:   "validate [file...]",
		Short: "validate .uta/hooks.json, .agents/hooks.json, ~/.uta/hooks.json, and .claude/settings.json syntax & schema",
		RunE: func(cmd *cobra.Command, args []string) error {
			repoDir, utaHome, err := resolve()
			if err != nil {
				return err
			}

			var targets []string
			explicit := append(append([]string(nil), files...), args...)
			if len(explicit) > 0 {
				targets = explicit
			} else {
				if userFile := hooks.UserHooksFile(utaHome); userFile != "" {
					if _, statErr := os.Stat(userFile); statErr == nil {
						targets = append(targets, userFile)
					}
				}
				for _, cand := range hooks.RepoHookCandidates(repoDir) {
					if _, statErr := os.Stat(cand.Path); statErr == nil {
						targets = append(targets, cand.Path)
					}
				}
			}

			results := make([]hooks.ValidationResult, 0, len(targets))
			anyInvalid := false
			for _, p := range targets {
				r := hooks.ValidateFile(p)
				if !r.Exists && len(explicit) > 0 {
					r.Valid = false
					r.Issues = append(r.Issues, hooks.ValidationIssue{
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
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				if encErr := enc.Encode(map[string]any{
					"valid":   !anyInvalid,
					"results": results,
				}); encErr != nil {
					return encErr
				}
				if anyInvalid {
					return fmt.Errorf("hook configuration validation failed")
				}
				return nil
			}

			if len(results) == 0 {
				fmt.Fprintf(out, "No hook configuration files found in %s or %s.\n", repoDir, utaHome)
				return nil
			}

			for _, r := range results {
				status := "OK"
				if !r.Valid {
					status = "INVALID"
				}
				fmt.Fprintf(out, "%s  %s (%d hook(s))\n", status, r.Path, r.HookCount)
				for _, iss := range r.Issues {
					if iss.Field != "" {
						fmt.Fprintf(out, "  [%s] %s: %s\n", iss.Severity, iss.Field, iss.Message)
					} else {
						fmt.Fprintf(out, "  [%s] %s\n", iss.Severity, iss.Message)
					}
				}
			}
			if anyInvalid {
				return fmt.Errorf("hook configuration validation failed")
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "emit validation results as JSON")
	cmd.Flags().StringSliceVarP(&files, "file", "f", nil, "explicit hook config file(s) to validate")
	return cmd
}

func shortHookSource(source, repoDir string) string {
	if repoDir != "" {
		if rel, err := filepath.Rel(repoDir, source); err == nil && !strings.HasPrefix(rel, "..") {
			return filepath.ToSlash(rel)
		}
	}
	return source
}

func joinHookEvents() string {
	evs := hooks.AllEvents()
	parts := make([]string, len(evs))
	for i, e := range evs {
		parts[i] = string(e)
	}
	return strings.Join(parts, ", ")
}
