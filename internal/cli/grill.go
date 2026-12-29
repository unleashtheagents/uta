package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/engine"
)

// GrillCLIOptions configures RunShellGrillWithOptions and `uta plan`.
type GrillCLIOptions struct {
	Interview           bool
	Worker              string
	Workdir             string
	MaxQuestions        int
	AcceptDefaults      bool
	OutPath             string
	ContextBudgetTokens int
	Timeout             time.Duration
	Env                 []string
	// OpenStudio controls Plan Studio behavior after synthesis:
	//   nil  => interactive [y/N] prompt (skipped when AcceptDefaults or Silent)
	//   true => open Director Plan Studio directly
	//   false => skip Director Plan Studio
	OpenStudio *bool
	// Silent suppresses human-readable progress messages (used by --json).
	Silent bool
	// ErrOut receives progress/studio output; defaults to out when nil.
	ErrOut io.Writer
}

type grillPlanJSONResult struct {
	Path     string               `json:"path"`
	Artifact *engine.PlanArtifact `json:"artifact"`
}

// newPlanCmd builds the `uta plan` command tree (`uta plan -g ... --interview`,
// `uta plan list`, `uta plan show <slug>`). Call with zero arguments from
// NewRootCmd (`newPlanCmd()`) or pass an optional *App in tests/callers.
func newPlanCmd(appOverride ...*App) *cobra.Command {
	var injected *App
	if len(appOverride) > 0 {
		injected = appOverride[0]
	}

	var (
		goal           string
		interview      bool
		worker         string
		maxQuestions   int
		acceptDefaults bool
		outPath        string
		asJSON         bool
		workdir        string
		studio         bool
		contextBudget  int
		timeout        time.Duration
	)

	cmd := &cobra.Command{
		Use:   "plan [goal]",
		Short: "run a pre-flight requirements interview and save a versionable .uta/plans/<slug>.md plan",
		Long: `Interactively sharpen requirements before spending worker tokens or worktrees.

When --interview is enabled, uta inspects the repository strictly read-only,
asks 1-7 codebase-grounded clarifying questions (with recommended defaults),
synthesizes a structured Markdown specification and subtask DAG, optionally
opens Director Plan Studio for interactive edits, and writes the artifact to
.uta/plans/<slug>.md.

Execute any saved plan artifact with:
  uta run --plan-file .uta/plans/<slug>.md`,
		Example: `  # interactive pre-flight interview + Plan Studio + .uta/plans/<slug>.md
  uta plan -g "Add OAuth2 PKCE login" --interview

  # non-interactive CI/script mode accepting recommended defaults
  uta plan -g "Add Redis rate limiter" --interview --accept-defaults --json

  # list and inspect saved plan artifacts
  uta plan list
  uta plan show add-oauth2-pkce-login`,
		RunE: func(cmd *cobra.Command, args []string) error {
			effectiveGoal := strings.TrimSpace(goal)
			if effectiveGoal == "" && len(args) > 0 {
				effectiveGoal = strings.TrimSpace(strings.Join(args, " "))
			}
			if effectiveGoal == "" {
				return cmd.Help()
			}
			if maxQuestions < engine.MinGrillQuestions || maxQuestions > engine.MaxGrillQuestions {
				return fmt.Errorf("--max-questions must be between %d and %d (got %d)",
					engine.MinGrillQuestions, engine.MaxGrillQuestions, maxQuestions)
			}

			app := injected
			if app == nil {
				var err error
				app, err = newApp(cmd.Context())
				if err != nil {
					return err
				}
				defer app.Close()
			}

			ctx, cancel := signalContext(cmd.Context())
			defer cancel()

			var openStudio *bool
			if cmd.Flags().Changed("studio") {
				v := studio
				openStudio = &v
			} else if acceptDefaults || asJSON {
				v := false
				openStudio = &v
			}

			uiOut := cmd.OutOrStdout()
			errOut := cmd.ErrOrStderr()
			if asJSON {
				uiOut = errOut
			}

			opts := GrillCLIOptions{
				Interview:           interview,
				Worker:              strings.TrimSpace(worker),
				Workdir:             strings.TrimSpace(workdir),
				MaxQuestions:        maxQuestions,
				AcceptDefaults:      acceptDefaults,
				OutPath:             strings.TrimSpace(outPath),
				ContextBudgetTokens: contextBudget,
				Timeout:             timeout,
				Env:                 app.ProjectSubtaskEnv(),
				OpenStudio:          openStudio,
				Silent:              asJSON && acceptDefaults,
				ErrOut:              errOut,
			}

			art, savedPath, err := RunShellGrillWithOptions(ctx, app, cmd.InOrStdin(), uiOut, effectiveGoal, opts)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), grillPlanJSONResult{
					Path:     savedPath,
					Artifact: art,
				})
			}
			return nil
		},
	}

	cmd.Flags().StringVarP(&goal, "goal", "g", "", "goal to interview and plan")
	cmd.Flags().BoolVar(&interview, "interview", false, "run adversarial pre-flight clarifying interview before planning")
	cmd.Flags().StringVar(&worker, "worker", "", "planner provider (defaults to the first detected provider)")
	cmd.Flags().IntVar(&maxQuestions, "max-questions", engine.DefaultGrillQuestions, "number of clarifying questions (1..7)")
	cmd.Flags().BoolVar(&acceptDefaults, "accept-defaults", false, "non-interactive mode: accept recommended defaults and skip Plan Studio")
	cmd.Flags().StringVar(&outPath, "out", "", "custom output file path (default: .uta/plans/<slug>.md)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit saved path and plan artifact as JSON")
	cmd.Flags().StringVar(&workdir, "workdir", "", "repository directory to inspect read-only (defaults to workspace root / cwd)")
	cmd.Flags().BoolVar(&studio, "studio", false, "open interactive Director Plan Studio before saving (--studio=false skips the prompt)")
	cmd.Flags().IntVar(&contextBudget, "context-budget", 4000, "token budget for read-only repository map context")
	cmd.Flags().DurationVar(&timeout, "timeout", 3*time.Minute, "per-call planner timeout")

	cmd.AddCommand(newPlanListCmd(injected), newPlanShowCmd(injected))
	return cmd
}

func newPlanListCmd(injected *App) *cobra.Command {
	var (
		workdir string
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "list saved .uta/plans/*.md plan artifacts",
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := resolvePlanWorkdir(workdir, injected)
			plans, err := engine.ListPlanArtifacts(dir)
			if err != nil {
				return err
			}
			if asJSON {
				if plans == nil {
					plans = []engine.PlanArtifactSummary{}
				}
				return writeJSON(cmd.OutOrStdout(), plans)
			}
			out := cmd.OutOrStdout()
			if len(plans) == 0 {
				fmt.Fprintf(out, "No saved plans in %s/.uta/plans.\n", dir)
				fmt.Fprintln(out, "Tip: run 'uta plan -g \"<goal>\" --interview' to create one.")
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "SLUG\tSUBTASKS\tCREATED\tGOAL")
			for _, p := range plans {
				ts := "-"
				if !p.CreatedAt.IsZero() {
					ts = p.CreatedAt.UTC().Format(time.RFC3339)
				}
				fmt.Fprintf(tw, "%s\t%d\t%s\t%s\n", p.Slug, p.SubtaskCount, ts, truncateRunes(strings.ReplaceAll(p.Goal, "\n", " "), 64))
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&workdir, "workdir", "", "repository directory containing .uta/plans")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit saved plan summaries as JSON")
	return cmd
}

func newPlanShowCmd(injected *App) *cobra.Command {
	var (
		workdir string
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "show <slug>",
		Short: "display a saved .uta/plans/<slug>.md plan artifact",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := resolvePlanWorkdir(workdir, injected)
			art, path, err := engine.LoadPlanArtifactBySlug(dir, args[0])
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), grillPlanJSONResult{
					Path:     path,
					Artifact: art,
				})
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				fmt.Fprint(cmd.OutOrStdout(), engine.RenderPlanArtifactMarkdown(art))
				return nil
			}
			_, err = cmd.OutOrStdout().Write(raw)
			return err
		},
	}
	cmd.Flags().StringVar(&workdir, "workdir", "", "repository directory containing .uta/plans")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit plan artifact as JSON")
	return cmd
}

func resolvePlanWorkdir(explicit string, app *App) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	if app != nil {
		return app.EffectiveWorkdir("")
	}
	cwd, _ := os.Getwd()
	if root, ok := findGitRoot(cwd); ok {
		return root
	}
	return cwd
}

// RunShellGrill executes an end-to-end adversarial pre-flight interview for
// goal, synthesizes a PlanArtifact, optionally opens Director Plan Studio, and
// writes `.uta/plans/<slug>.md`. Exported so `uta shell` can plug `/grill <goal>`
// directly into the REPL in ~10 lines.
func RunShellGrill(ctx context.Context, app *App, in io.Reader, out io.Writer, goal string) (*engine.PlanArtifact, string, error) {
	return RunShellGrillWithOptions(ctx, app, in, out, goal, GrillCLIOptions{
		Interview:    true,
		MaxQuestions: engine.DefaultGrillQuestions,
	})
}

// RunShellGrillWithOptions runs the pre-flight interview, plan synthesis,
// optional Plan Studio editing, and `.uta/plans/<slug>.md` persistence with
// explicit options.
func RunShellGrillWithOptions(ctx context.Context, app *App, in io.Reader, out io.Writer, goal string, opts GrillCLIOptions) (*engine.PlanArtifact, string, error) {
	goal = strings.TrimSpace(goal)
	if goal == "" {
		return nil, "", errors.New("goal is required")
	}
	if app == nil || app.Registry == nil {
		return nil, "", errors.New("app registry is not configured")
	}
	if out == nil {
		out = io.Discard
	}
	errOut := opts.ErrOut
	if errOut == nil {
		errOut = out
	}

	detections := app.Registry.DetectAll(ctx)
	available := availableProviders(app.Registry.Names(), detections)
	if len(available) == 0 {
		fmt.Fprintln(errOut, errNoProviders)
		return nil, "", exitWith(3)
	}

	worker := strings.TrimSpace(opts.Worker)
	if worker == "" || strings.EqualFold(worker, "auto") {
		worker = defaultWorker(available)
	} else if !containsString(available, worker) {
		det := detections[worker]
		return nil, "", fmt.Errorf("provider %q is not available: %s", worker, firstNonEmptyStr(det.Notes, "not detected"))
	}

	workdir := app.EffectiveWorkdir(opts.Workdir)
	maxQ := opts.MaxQuestions
	if maxQ <= 0 {
		maxQ = engine.DefaultGrillQuestions
	}
	if maxQ < engine.MinGrillQuestions || maxQ > engine.MaxGrillQuestions {
		return nil, "", fmt.Errorf("max questions must be between %d and %d (got %d)",
			engine.MinGrillQuestions, engine.MaxGrillQuestions, maxQ)
	}

	sup := engine.New(engine.Deps{
		Store:    app.Store,
		Blobs:    app.Blobs,
		Registry: app.Registry,
		Usage:    app.Usage,
	})

	grillReq := engine.GrillRequest{
		Goal:                goal,
		RepoDir:             workdir,
		PlannerWorker:       worker,
		MaxQuestions:        maxQ,
		ContextBudgetTokens: opts.ContextBudgetTokens,
		Timeout:             opts.Timeout,
		Env:                 opts.Env,
	}

	// Share a single bufio.Reader across the interview Q&A, the optional
	// Plan Studio prompt, and RunPlanStudioWithOptions so piped stdin never
	// loses buffered lines between phases.
	var br *bufio.Reader
	if in != nil {
		if existing, ok := in.(*bufio.Reader); ok {
			br = existing
		} else {
			br = bufio.NewReader(in)
		}
	}
	if f, ok := in.(*os.File); ok && !opts.AcceptDefaults {
		resuppress := restoreEchoDuring(f)
		defer resuppress()
	}

	var answers []engine.GrillAnswer
	if opts.Interview {
		if !opts.Silent {
			fmt.Fprintf(errOut, "[uta] inspecting %s read-only with %s for pre-flight questions...\n", workdir, worker)
		}
		questions, err := sup.GenerateGrillQuestions(ctx, grillReq)
		if err != nil {
			return nil, "", err
		}
		if len(questions) > 0 {
			qOut := out
			if opts.Silent {
				qOut = io.Discard
			}
			answers, err = collectGrillAnswersFromReader(ctx, br, qOut, questions, opts.AcceptDefaults)
			if err != nil {
				return nil, "", err
			}
		}
	}

	if !opts.Silent {
		fmt.Fprintf(errOut, "[uta] synthesizing plan artifact with %s...\n", worker)
	}
	art, err := sup.SynthesizePlanArtifact(ctx, grillReq, answers)
	if err != nil {
		return nil, "", err
	}

	if !opts.Silent {
		renderPlanArtifactSummary(out, art)
	}

	// Determine whether to open Director Plan Studio before saving.
	enterStudio := false
	if opts.OpenStudio != nil {
		enterStudio = *opts.OpenStudio
	} else if !opts.AcceptDefaults && !opts.Silent && br != nil && len(art.Subtasks) > 0 {
		enterStudio, err = promptOpenPlanStudio(ctx, br, out)
		if err != nil {
			return nil, "", err
		}
	}

	studioSavedPath := ""
	if enterStudio && len(art.Subtasks) > 0 {
		if br == nil {
			br = bufio.NewReader(strings.NewReader(""))
		}
		edited, savedInStudio, serr := RunPlanStudioWithOptions(ctx, br, out, engine.PlanArtifactToPlan(art), PlanStudioOptions{
			DefaultWorker: worker,
			Available:     available,
			RepoDir:       workdir,
			Artifact:      art,
			Goal:          art.Goal,
			SavePath:      opts.OutPath,
			ApproveLabel:  "save plan",
			RawIn:         in,
		})
		if serr != nil {
			return nil, "", serr
		}
		art.Subtasks = engine.CloneSubtaskSpecs(edited.Subtasks)
		mergeSubtaskGatesIntoVerify(art)
		studioSavedPath = savedInStudio
	}

	var savedPath string
	switch {
	case strings.TrimSpace(opts.OutPath) != "":
		savedPath, err = engine.SavePlanArtifactToPath(opts.OutPath, art)
	case studioSavedPath != "":
		savedPath, err = engine.SavePlanArtifactToPath(studioSavedPath, art)
	default:
		savedPath, err = engine.SavePlanArtifact(workdir, art)
	}
	if err != nil {
		return nil, "", err
	}

	if !opts.Silent {
		fmt.Fprintf(out, "\n  Saved plan artifact: %s\n", savedPath)
		fmt.Fprintf(out, "  Run it with:         uta run --plan-file %s\n", savedPath)
	}
	return art, savedPath, nil
}

// CollectGrillAnswers drives the interactive 1-question-at-a-time terminal Q&A.
// Option [1] is always marked "(Recommended)" and pressing Enter accepts it.
// Operators can also type a numbered choice or free-form custom text. When
// acceptDefaults is true, all recommended defaults are chosen non-interactively
// without reading from in.
func CollectGrillAnswers(ctx context.Context, in io.Reader, out io.Writer, questions []engine.GrillQuestion, acceptDefaults bool) ([]engine.GrillAnswer, error) {
	if f, ok := in.(*os.File); ok && !acceptDefaults {
		resuppress := restoreEchoDuring(f)
		defer resuppress()
	}
	var br *bufio.Reader
	if in != nil {
		if existing, ok := in.(*bufio.Reader); ok {
			br = existing
		} else {
			br = bufio.NewReader(in)
		}
	}
	return collectGrillAnswersFromReader(ctx, br, out, questions, acceptDefaults)
}

func collectGrillAnswersFromReader(ctx context.Context, br *bufio.Reader, out io.Writer, questions []engine.GrillQuestion, acceptDefaults bool) ([]engine.GrillAnswer, error) {
	if out == nil {
		out = io.Discard
	}
	if len(questions) == 0 {
		return nil, nil
	}

	answers := make([]engine.GrillAnswer, 0, len(questions))
	total := len(questions)

	for i, q := range questions {
		options := normalizedQuestionOptions(q)
		recommended := options[0]

		if acceptDefaults {
			answers = append(answers, engine.GrillAnswer{
				QuestionID:  questionDisplayID(q, i),
				Question:    strings.TrimSpace(q.Question),
				Answer:      recommended,
				UsedDefault: true,
			})
			fmt.Fprintf(out, "  [%d/%d] %s -> %s (default)\n", i+1, total, strings.TrimSpace(q.Question), recommended)
			continue
		}

		fmt.Fprintf(out, "\n  [%d/%d] %s\n", i+1, total, strings.TrimSpace(q.Question))
		if r := strings.TrimSpace(q.Rationale); r != "" {
			fmt.Fprintf(out, "        why: %s\n", r)
		}
		for idx, opt := range options {
			if idx == 0 {
				fmt.Fprintf(out, "        [%d] %s (Recommended)\n", idx+1, opt)
			} else {
				fmt.Fprintf(out, "        [%d] %s\n", idx+1, opt)
			}
		}
		fmt.Fprint(out, "        Answer [1] (Enter=recommended, number, or custom text) > ")

		if br == nil {
			return nil, context.Canceled
		}
		raw, err := readLineContext(ctx, br)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, context.Canceled
			}
			return nil, err
		}

		answerText, usedDefault := interpretGrillInput(raw, options)
		answers = append(answers, engine.GrillAnswer{
			QuestionID:  questionDisplayID(q, i),
			Question:    strings.TrimSpace(q.Question),
			Answer:      answerText,
			UsedDefault: usedDefault,
		})
	}
	return answers, nil
}

func normalizedQuestionOptions(q engine.GrillQuestion) []string {
	rec := strings.TrimSpace(q.Recommended)
	var opts []string
	if rec != "" {
		opts = append(opts, rec)
	}
	for _, o := range q.Options {
		t := strings.TrimSpace(o)
		if t == "" {
			continue
		}
		if rec != "" && strings.EqualFold(t, rec) {
			continue
		}
		opts = append(opts, t)
	}
	if len(opts) == 0 {
		opts = []string{"Follow existing repository conventions"}
	}
	return opts
}

func questionDisplayID(q engine.GrillQuestion, idx int) string {
	if id := strings.TrimSpace(q.ID); id != "" {
		return id
	}
	return fmt.Sprintf("q%d", idx+1)
}

func interpretGrillInput(raw string, options []string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	recommended := options[0]
	if trimmed == "" {
		return recommended, true
	}
	if n, err := strconv.Atoi(trimmed); err == nil && n >= 1 && n <= len(options) {
		return options[n-1], n == 1
	}
	return trimmed, strings.EqualFold(trimmed, recommended)
}

func promptOpenPlanStudio(ctx context.Context, br *bufio.Reader, out io.Writer) (bool, error) {
	fmt.Fprint(out, "\n  Open Director Plan Studio to edit DAG before saving? [y/N] > ")
	line, err := readLineContext(ctx, br)
	if err != nil {
		if errors.Is(err, io.EOF) {
			fmt.Fprintln(out)
			return false, nil
		}
		return false, err
	}
	low := strings.ToLower(strings.TrimSpace(line))
	return low == "y" || low == "yes", nil
}

func readLineContext(ctx context.Context, br *bufio.Reader) (string, error) {
	type readRes struct {
		line string
		err  error
	}
	ch := make(chan readRes, 1)
	go func() {
		line, err := br.ReadString('\n')
		ch <- readRes{line: line, err: err}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case r := <-ch:
		if r.err != nil && r.line == "" {
			return "", r.err
		}
		return strings.TrimRight(r.line, "\r\n"), nil
	}
}

func renderPlanArtifactSummary(out io.Writer, art *engine.PlanArtifact) {
	if art == nil {
		return
	}
	fmt.Fprintf(out, "\n  ┌─ Plan Artifact: %s (%d subtask(s)) ──────────────────────────\n", art.Slug, len(art.Subtasks))
	if s := strings.TrimSpace(art.Summary); s != "" {
		fmt.Fprintf(out, "  │ Summary: %s\n", truncateRunes(strings.ReplaceAll(s, "\n", " "), 96))
	}
	if len(art.Constraints) > 0 {
		fmt.Fprintf(out, "  │ Constraints: %d   Acceptance criteria: %d\n", len(art.Constraints), len(art.AcceptanceCriteria))
	}
	if len(art.VerifyCommands) > 0 {
		fmt.Fprintf(out, "  │ Verify: %s\n", strings.Join(art.VerifyCommands, "; "))
	}
	fmt.Fprintln(out, "  └─────────────────────────────────────────────────────────────────────")
}

func mergeSubtaskGatesIntoVerify(art *engine.PlanArtifact) {
	if art == nil {
		return
	}
	seen := make(map[string]bool, len(art.VerifyCommands))
	for _, vc := range art.VerifyCommands {
		seen[strings.TrimSpace(vc)] = true
	}
	for _, st := range art.Subtasks {
		if st.Gate == nil {
			continue
		}
		cmd := strings.TrimSpace(st.Gate.Cmd)
		if cmd != "" && !seen[cmd] {
			art.VerifyCommands = append(art.VerifyCommands, cmd)
			seen[cmd] = true
		}
	}
}
