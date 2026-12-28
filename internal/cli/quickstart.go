package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/engine"
)

type quickstartMission struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Tier        string `json:"tier"`
	Goal        string `json:"goal"`
	Command     string `json:"command"`
	Direct      bool   `json:"direct"`
	AutoIsolate bool   `json:"auto_isolate"`
}

type quickstartReport struct {
	Workdir            string              `json:"workdir"`
	ProjectName        string              `json:"project_name,omitempty"`
	InGitRepo          bool                `json:"in_git_repo"`
	Languages          []string            `json:"languages"`
	IndexedEntries     int                 `json:"indexed_entries"`
	SamplePaths        []string            `json:"sample_paths,omitempty"`
	VerifyCmd          string              `json:"verify_cmd,omitempty"`
	AvailableProviders []string            `json:"available_providers"`
	DefaultWorker      string              `json:"default_worker,omitempty"`
	HeterogeneousReady bool                `json:"heterogeneous_ready"`
	ZeroProviders      bool                `json:"zero_providers"`
	Missions           []quickstartMission `json:"missions"`
	RecommendedCommand string              `json:"recommended_command"`
}

func newQuickstartCmd() *cobra.Command {
	var (
		nonInteractive bool
		asJSON         bool
		runChoice      string
	)
	cmd := &cobra.Command{
		Use:     "quickstart",
		Aliases: []string{"qs", "start"},
		Short:   "10-second repo-aware onboarding: inspect stack, ready agents, and 3 tailored starter missions",
		Long: `Inspect the current repository with BuildRepoMap (detecting language stack,
source layout, and build/test verification gate) alongside installed agent
providers, then print a 1-screen coordinator summary with 3 starter missions
tailored to this exact directory.

In an interactive terminal, press 1, 2, 3, or d (zero-key demo) to launch
immediately — or pass --non-interactive for scripts, docs, and CI.`,
		Example: `  # inspect current repo and pick a tailored starter mission interactively
  uta quickstart

  # print the 1-screen tailored summary and exit 0 (for scripts, docs, and CI)
  uta quickstart --non-interactive

  # emit machine-readable onboarding report
  uta quickstart --json

  # launch starter mission 1 (or the zero-key demo) directly
  uta quickstart --run demo`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			rep := buildQuickstartReport(cmd.Context(), app)
			// Close app before any interactive / --run delegation so SQLite is
			// cleanly unlocked when the child run opens its own App.
			app.Close()

			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(rep)
			}

			noColor, _ := cmd.Flags().GetBool("no-color")
			renderQuickstartSummary(cmd.OutOrStdout(), rep, noColor)

			choice := strings.ToLower(strings.TrimSpace(runChoice))
			if choice == "" {
				if nonInteractive || !isInteractive(cmd.InOrStdin(), cmd.OutOrStdout()) {
					return nil
				}
				picked, perr := promptQuickstartChoice(cmd.InOrStdin(), cmd.OutOrStdout())
				if perr != nil || picked == "" {
					return perr
				}
				choice = picked
			}
			return executeQuickstartChoice(cmd, rep, choice)
		},
	}
	cmd.Flags().BoolVar(&nonInteractive, "non-interactive", false, "print the tailored quickstart summary and exit 0 without prompting")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit structured JSON summary of detected repo stack, providers, and starter missions")
	cmd.Flags().StringVar(&runChoice, "run", "", "immediately execute a starter option: 1, 2, 3, or demo")
	return cmd
}

func buildQuickstartReport(ctx context.Context, app *App) quickstartReport {
	workdir := ""
	if app != nil {
		workdir = app.EffectiveWorkdir("")
	}
	if workdir == "" {
		workdir, _ = os.Getwd()
	}
	rm := engine.BuildRepoMap(workdir, 80)

	var avail []string
	if app != nil && app.Registry != nil {
		dets := app.Registry.DetectAll(ctx)
		avail = availableProviders(app.Registry.Names(), dets)
	}
	worker := defaultWorker(avail)
	missions := buildTailoredMissions(rm, len(avail))

	rec := "uta demo"
	if len(avail) > 0 && len(missions) > 0 {
		rec = missions[0].Command
	}

	var samples []string
	for _, entry := range rm.Tree {
		if !strings.Contains(strings.TrimSuffix(entry, "/"), "/") {
			samples = append(samples, entry)
			if len(samples) >= 5 {
				break
			}
		}
	}

	var projName string
	var inGit bool
	if app != nil {
		projName = app.ProjectName
		inGit = app.InGitRepo() || app.InProject()
	}
	if !inGit {
		if _, ok := findGitRoot(workdir); ok {
			inGit = true
		}
	}

	return quickstartReport{
		Workdir:            workdir,
		ProjectName:        projName,
		InGitRepo:          inGit,
		Languages:          rm.Languages,
		IndexedEntries:     len(rm.Tree),
		SamplePaths:        samples,
		VerifyCmd:          rm.VerifyCmd,
		AvailableProviders: avail,
		DefaultWorker:      worker,
		HeterogeneousReady: len(avail) >= 2,
		ZeroProviders:      len(avail) == 0,
		Missions:           missions,
		RecommendedCommand: rec,
	}
}

func buildTailoredMissions(rm engine.RepoMap, providerCount int) []quickstartMission {
	primaryDir, docFile := pickRepoFocalTargets(rm.Tree)

	// Mission 1: <2s Direct single-worker explanation tailored to actual files.
	var goal1 string
	switch {
	case docFile != "" && primaryDir != "this repo":
		goal1 = fmt.Sprintf("explain @%s and how %s is organized", docFile, primaryDir)
	case docFile != "":
		goal1 = fmt.Sprintf("explain @%s and summarize key entrypoints", docFile)
	case primaryDir != "this repo":
		goal1 = fmt.Sprintf("explain the architecture of %s", primaryDir)
	default:
		goal1 = "explain the architecture of this repo"
	}

	// Mission 2: Multi-agent read-only audit tailored to detected code tree.
	goal2 := fmt.Sprintf("audit %s for concurrency bugs, security risks, and unhandled edge cases", primaryDir)
	tier2 := "director dag · read-only audit"
	if providerCount >= 2 {
		tier2 = "director dag · heterogeneous specialists"
	}

	// Mission 3: Auto-isolated mutating test generation tailored to verify gate.
	goal3 := fmt.Sprintf("add unit tests for uncovered edge cases in %s", primaryDir)
	tier3 := "director dag · auto-isolated worktrees"
	if rm.VerifyCmd != "" {
		tier3 += " · gate: " + rm.VerifyCmd
	}

	return []quickstartMission{
		{
			ID:          "1",
			Title:       "Instant Architecture Brief",
			Tier:        "direct · <2s zero-overhead",
			Goal:        goal1,
			Command:     fmt.Sprintf("uta %q", goal1),
			Direct:      true,
			AutoIsolate: false,
		},
		{
			ID:          "2",
			Title:       "Parallel Bug & Security Audit",
			Tier:        tier2,
			Goal:        goal2,
			Command:     fmt.Sprintf("uta %q", goal2),
			Direct:      false,
			AutoIsolate: false,
		},
		{
			ID:          "3",
			Title:       "Isolated Worktree Test Expansion",
			Tier:        tier3,
			Goal:        goal3,
			Command:     fmt.Sprintf("uta %q", goal3),
			Direct:      false,
			AutoIsolate: true,
		},
	}
}

func pickRepoFocalTargets(tree []string) (primaryDir, docFile string) {
	preferredDirs := []string{"internal/", "src/", "pkg/", "app/", "lib/", "cmd/", "contracts/"}
	topDirs := []string{}
	for _, entry := range tree {
		if strings.HasSuffix(entry, "/") && !strings.Contains(strings.TrimSuffix(entry, "/"), "/") {
			if entry != ".github/" && entry != ".agents/" {
				topDirs = append(topDirs, entry)
			}
		}
		base := strings.ToLower(entry)
		if docFile == "" && (base == "readme.md" || base == "agents.md" || base == "go.mod" || base == "package.json" || base == "cargo.toml" || base == "pyproject.toml") {
			docFile = entry
		}
	}
	for _, pref := range preferredDirs {
		for _, d := range topDirs {
			if d == pref {
				return strings.TrimSuffix(d, "/"), docFile
			}
		}
	}
	if len(topDirs) > 0 {
		return strings.TrimSuffix(topDirs[0], "/"), docFile
	}
	return "this repo", docFile
}

// quickstartUseColor enables ANSI color escapes only when writing directly to
// a capable interactive terminal and neither --no-color nor NO_COLOR is set.
func quickstartUseColor(out io.Writer, noColor bool) bool {
	if noColor || os.Getenv("NO_COLOR") != "" || strings.EqualFold(strings.TrimSpace(os.Getenv("TERM")), "dumb") {
		return false
	}
	f, ok := out.(*os.File)
	return ok && isatty.IsTerminal(f.Fd())
}

func renderQuickstartSummary(out io.Writer, rep quickstartReport, noColor bool) {
	bold, dim, green, cyan, yellow, reset := "\x1b[1m", "\x1b[2m", "\x1b[32m", "\x1b[36m", "\x1b[33m", "\x1b[0m"
	if !quickstartUseColor(out, noColor) {
		bold, dim, green, cyan, yellow, reset = "", "", "", "", "", ""
	}

	fmt.Fprintf(out, "%suta Quickstart — Your AI Coordinator is Ready%s\n\n", bold, reset)

	// (a) Detected Repo Stack & Test Gate
	stack := "general workspace"
	if len(rep.Languages) > 0 {
		stack = strings.Join(rep.Languages, ", ")
	}
	layoutSuffix := ""
	if len(rep.SamplePaths) > 0 {
		layoutSuffix = fmt.Sprintf(" (%s)", strings.Join(rep.SamplePaths, ", "))
	}
	gateText := "(none auto-detected — pass --verify \"<cmd>\" to gate edits)"
	if rep.VerifyCmd != "" {
		gateText = rep.VerifyCmd
	}
	fmt.Fprintf(out, "%s1. Repository Stack & Verification Gate%s\n", bold, reset)
	fmt.Fprintf(out, "   %sworkspace:%s   %s\n", dim, reset, filepath.Base(rep.Workdir))
	fmt.Fprintf(out, "   %sstack:%s       %s · %d paths indexed%s\n", dim, reset, stack, rep.IndexedEntries, layoutSuffix)
	fmt.Fprintf(out, "   %stest gate:%s   %s%s%s\n\n", dim, reset, cyan, gateText, reset)

	// (b) Ready Agent Roster
	fmt.Fprintf(out, "%s2. Agent Coordinator Roster%s\n", bold, reset)
	if rep.ZeroProviders {
		fmt.Fprintf(out, "   %s!%s 0 external providers detected — zero API keys needed to try uta right now:\n", yellow, reset)
		fmt.Fprintf(out, "     • Zero-key live tour:  %suta demo%s\n", cyan, reset)
		fmt.Fprintf(out, "     • Connect a provider:  %suta setup%s  (or install claude / agy / codex / gemini)\n\n", cyan, reset)
	} else {
		fmt.Fprintf(out, "   %s✓%s ready (%d): %s  %s(default worker: %s)%s\n",
			green, reset, len(rep.AvailableProviders), strings.Join(rep.AvailableProviders, ", "), dim, rep.DefaultWorker, reset)
		if rep.HeterogeneousReady {
			fmt.Fprintf(out, "   %s✓%s heterogeneous routing active: multi-step goals fan out across %d specialist agents\n\n",
				green, reset, len(rep.AvailableProviders))
		} else {
			fmt.Fprintf(out, "   %stip:%s add a 2nd provider (`uta setup` or `uta providers add`) to unlock heterogeneous routing\n\n",
				dim, reset)
		}
	}

	// (c) 3 Tailored Copy-Pasteable Starter Missions
	fmt.Fprintf(out, "%s3. Tailored Missions for This Repo%s\n", bold, reset)
	for _, m := range rep.Missions {
		fmt.Fprintf(out, "   %s[%s]%s %-34s %s(%s)%s\n", cyan, m.ID, reset, m.Title, dim, m.Tier, reset)
		fmt.Fprintf(out, "       %s\n", m.Command)
	}
	fmt.Fprintf(out, "   %s[d]%s Zero-Key 15s AI Director Tour      %s(offline DAG + worktrees + sentinel + ledger)%s\n", cyan, reset, dim, reset)
	fmt.Fprintf(out, "       uta demo\n\n")
	fmt.Fprintf(out, "%sMore recipes:%s  uta templates list   %s(pr-review, bug-hunt, test-gen, security-audit, refactor-safe, council-adr)%s\n",
		dim, reset, dim, reset)
}

func promptQuickstartChoice(in io.Reader, out io.Writer) (string, error) {
	fmt.Fprint(out, "\nLaunch now? [1/2/3/d=demo/Enter=exit]: ")
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && line == "" {
		fmt.Fprintln(out)
		return "", nil
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	switch ans {
	case "", "q", "quit", "exit":
		return "", nil
	case "d", "demo", "1", "2", "3":
		return ans, nil
	default:
		return "", fmt.Errorf("unknown selection %q (expected 1, 2, 3, d, or Enter)", ans)
	}
}

func executeQuickstartChoice(cmd *cobra.Command, rep quickstartReport, choice string) error {
	switch choice {
	case "d", "demo":
		subArgs := []string{"demo", "--instant"}
		if noColor, _ := cmd.Flags().GetBool("no-color"); noColor {
			subArgs = append([]string{"--no-color"}, subArgs...)
		}
		delegate := NewRootCmd()
		delegate.SetIn(cmd.InOrStdin())
		delegate.SetOut(cmd.OutOrStdout())
		delegate.SetErr(cmd.ErrOrStderr())
		delegate.SetArgs(subArgs)
		return delegate.ExecuteContext(cmd.Context())
	case "1", "2", "3":
		for _, m := range rep.Missions {
			if m.ID == choice {
				return runNaturalLanguageGoal(cmd, []string{m.Goal})
			}
		}
	}
	return fmt.Errorf("invalid --run choice %q (expected 1, 2, 3, or demo)", choice)
}
