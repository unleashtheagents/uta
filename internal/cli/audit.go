package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/audit"
	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/orgstate"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/researchdb"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

// resolvePersonas merges engine.BuiltinPersonas with any user-defined personas
// loaded from ~/.uta/personas/ at app startup.
func resolvePersonas(app *App) map[string]engine.CriticSpec {
	var userPersonas []*config.Persona
	if app != nil {
		userPersonas = app.UserPersonas
	}
	return audit.ResolvePersonas(userPersonas)
}

func newAuditCmd() *cobra.Command {
	var (
		critics       []string
		iter          int
		stopWhen      string
		fix           bool
		extraTools    []string
		postGate      string
		toolsOnly     bool
		worker        string
		fileFlag      string
		workdir       string
		criticTimeout time.Duration
		toolTimeout   time.Duration
		reviseTimeout time.Duration
		runTimeout    time.Duration
		budgetTime    time.Duration
		preApprove    []string
		yes           bool
		printJSONL    bool
		outputJSON    string
		outputSARIF   string
		listPersonas  bool
	)
	cmd := &cobra.Command{
		Use:   "audit [path]",
		Short: "audit a directory or codebase with multiple critic agents in a Reflector loop",
		Long: `Run an audit using the Reflector pattern: two (or more) auditor personas
review the material in parallel, findings are deduped and severity-sorted,
and (with --fix) a reviser agent applies fixes between iterations.

Default behavior (no flags): two critics — Trail-of-Bits style and
OpenZeppelin style — run once and write findings.json into the project
context directory. Pass --fix to enable the reviser loop; pass --iter N to
allow up to N revise-then-re-audit cycles.

When run inside a project (uta project init), per-iteration findings land
in <project>/.uta/context/findings.<N>.json with the latest mirrored to
findings.json. When run outside a project, findings are only available via
the recorded trajectory.

Critic identifiers can be passed via --critic <id> repeatedly; uta ships
'trail-of-bits' and 'openzeppelin-style'. Add custom personas by writing
your own workflow YAML and using 'uta run -f' instead.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if listPersonas {
				app, err := newApp(cmd.Context())
				if err != nil {
					return err
				}
				defer app.Close()
				printPersonaList(cmd.OutOrStdout(), app)
				return nil
			}

			path := "."
			if len(args) > 0 {
				path = args[0]
			}
			absPath, err := filepath.Abs(path)
			if err != nil {
				return err
			}

			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()

			mode, err := resolveActiveMode(cmd, app)
			if err != nil {
				return err
			}
			cond, err := parseStopCondition(stopWhen)
			if err != nil {
				return err
			}

			// Avoid double-merging mode.Env when applyOrchestrationPreamble
			// runs ApplyProfileToReflector immediately below; let
			// audit.BuildReflectorRequest handle persona/tool/vibe/policy
			// assembly from a shallow copy without Env.
			var buildProfile *profile.MissionProfile
			if mode != nil {
				cp := *mode
				cp.Env = nil
				buildProfile = &cp
			}

			var extraEnv []string
			if app.InProject() && app.ContextDir != "" {
				extraEnv = append(extraEnv,
					"UTA_ORG_STATE="+orgstate.Path(app.ContextDir),
					"UTA_RESEARCH_DB="+researchdb.Path(app.ContextDir),
				)
			}

			effectivePreApprove := append([]string(nil), preApprove...)
			if yes && len(effectivePreApprove) == 0 {
				effectivePreApprove = []string{"*"}
			}

			req, err := audit.BuildReflectorRequest(audit.Options{
				TargetPath:      absPath,
				ProjectRoot:     app.ProjectRoot,
				ProjectName:     app.ProjectName,
				ContextDir:      app.ContextDir,
				Workdir:         workdir,
				Profile:         buildProfile,
				ModeName:        effectiveModeName(mode),
				Critics:         critics,
				UserPersonas:    app.UserPersonas,
				ExtraTools:      extraTools,
				ToolsOnly:       toolsOnly,
				Fix:             fix,
				PostGate:        postGate,
				MaxIterations:   iter,
				StopWhen:        cond,
				DefaultWorker:   worker,
				CriticTimeout:   criticTimeout,
				ToolTimeout:     toolTimeout,
				ReviseTimeout:   reviseTimeout,
				RunTimeout:      runTimeout,
				PreApproveTools: effectivePreApprove,
				Env:             extraEnv,
				WorkflowPath:    fileFlag,
			})
			if err != nil {
				return err
			}

			if req.DefaultWorker == "" && !req.ToolsOnly {
				detections := app.Registry.DetectAll(cmd.Context())
				avail := availableProviders(app.Registry.Names(), detections)
				if len(avail) == 0 {
					return errNoProviders
				}
				worker = defaultWorker(avail)
				req.DefaultWorker = worker
			}

			ctx, cancel := signalContext(cmd.Context())
			defer cancel()

			bus := trajectory.NewBus()
			defer bus.Shutdown()

			noColor, _ := cmd.Flags().GetBool("no-color")
			var renderDone <-chan struct{}
			var jsonlDone chan struct{}
			if printJSONL {
				jsonlDone = make(chan struct{})
				ch := bus.Subscribe(256)
				go streamJSONL(cmd.OutOrStdout(), ch, jsonlDone)
			} else {
				rdr := NewRenderer(cmd.ErrOrStderr(), noColor)
				rdr.ShowGoal("audit "+absPath, req.DefaultWorker)
				renderDone = rdr.Subscribe(bus)
			}

			recorder := trajectory.NewRecorder(app.Store)
			sup := engine.New(engine.Deps{
				Store:    app.Store,
				Blobs:    app.Blobs,
				Recorder: recorder,
				Bus:      bus,
				Registry: app.Registry, Usage: app.Usage,
				Memory:     memory.NewFromEnv(app.Store.DB),
				Whiteboard: whiteboard.New(app.Store.DB),
			})

			preamble, err := applyOrchestrationPreamble(ctx, orchestrationPreambleConfig{
				Cmd:             cmd,
				App:             app,
				Bus:             bus,
				Recorder:        recorder,
				Cancel:          cancel,
				Workdir:         req.Workdir,
				BudgetWallClock: budgetTime,
				Mode:            mode,
				ModePreloaded:   true,
				AutoApprove:     yes,
				Surface:         principal.SurfaceCLI,
			}, forAuditRequest(&req))
			if err != nil {
				return err
			}
			defer preamble.Close()

			result, runErr := sup.RunReflector(ctx, req)

			runRetrospectiveCheck(ctx, retrospectiveConfig{
				App:            app,
				Recorder:       recorder,
				Bus:            bus,
				Mode:           preamble.Mode,
				WorkerName:     req.DefaultWorker,
				Workdir:        req.Workdir,
				Env:            req.Env,
				Timeout:        criticTimeout,
				PriorSessionID: result.SessionID,
				ErrOut:         cmd.ErrOrStderr(),
			})

			bus.Shutdown()
			if jsonlDone != nil {
				<-jsonlDone
			}
			if renderDone != nil {
				<-renderDone
			}

			if runErr != nil {
				if errors.Is(runErr, context.Canceled) {
					fmt.Fprintln(cmd.ErrOrStderr(), "cancelled.")
					return exitWith(130)
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "audit failed: %v\n", runErr)
				if result.SessionID != "" {
					fmt.Fprintf(cmd.ErrOrStderr(), "session: %s\n", result.SessionID)
				}
				return exitWith(4)
			}

			// Print summary to stdout. Either compact human form, or JSON when -o
			// looks like a path or --output-json is set.
			if result.FinalFindings != nil {
				if outputJSON != "" {
					data, _ := json.MarshalIndent(result.FinalFindings, "", "  ")
					if outputJSON == "-" {
						cmd.OutOrStdout().Write(data)
						cmd.OutOrStdout().Write([]byte("\n"))
					} else {
						if err := os.WriteFile(outputJSON, data, 0o644); err != nil {
							return err
						}
						fmt.Fprintf(cmd.ErrOrStderr(), "findings written to %s\n", outputJSON)
					}
				} else {
					printFindings(cmd.OutOrStdout(), result.FinalFindings)
				}
				if outputSARIF != "" {
					sarif := engine.ToSARIF(result.FinalFindings, absPath)
					data, _ := json.MarshalIndent(sarif, "", "  ")
					if outputSARIF == "-" {
						cmd.OutOrStdout().Write(data)
						cmd.OutOrStdout().Write([]byte("\n"))
					} else {
						if err := os.WriteFile(outputSARIF, data, 0o644); err != nil {
							return err
						}
						fmt.Fprintf(cmd.ErrOrStderr(), "SARIF written to %s\n", outputSARIF)
					}
				}
			}

			fmt.Fprintf(cmd.ErrOrStderr(),
				"\n[uta audit] session %s · iterations=%d · stopped=%s · highest=%s · counts=%v\n",
				result.SessionID, result.Iterations, result.StoppedBecause,
				findingsHighest(result.FinalFindings),
				findingsCounts(result.FinalFindings),
			)

			// Exit non-zero when HIGH findings remain after all iterations.
			if result.FinalFindings != nil && result.FinalFindings.HighestSeverity() == engine.SevHigh {
				return exitWith(5)
			}
			return nil
		},
	}

	cmd.Flags().StringSliceVar(&critics, "critic", nil, "critic personas to run (repeatable). Defaults to: trail-of-bits, openzeppelin-style")
	cmd.Flags().IntVar(&iter, "iter", 3, "max iterations of the audit loop")
	cmd.Flags().StringVar(&stopWhen, "stop-when", "no_high_findings", "stop condition: no_high_findings|no_med_or_above|no_findings|max_iterations")
	cmd.Flags().BoolVar(&fix, "fix", false, "enable the reviser step (otherwise audit-only, one pass)")
	cmd.Flags().StringArrayVar(&extraTools, "tool", nil,
		"external analysis tool to run each iteration; produces findings in the same report.\n"+
			"Built-in adapters when name matches: 'slither', 'mythril', 'forge-test', 'aderyn'.\n"+
			"Otherwise "+
			"the value is run as a raw shell command (use id=cmd to set an id, e.g. 'lint=npm run lint').\n"+
			"Each --tool is one verbatim string; safe for commas/quotes — repeat the flag for multiple tools.")
	cmd.Flags().StringVar(&postGate, "post-gate", "", "shell command run after each reviser revision; nonzero exit aborts the audit (replaces v0.4.0's tools-as-gates)")
	cmd.Flags().BoolVar(&toolsOnly, "tools-only", false, "skip LLM critics; run only --tool adapters")
	cmd.Flags().StringVar(&worker, "worker", "", "default worker provider for critics + reviser (auto-pick if unset)")
	cmd.Flags().StringVarP(&fileFlag, "file", "f", "", "workflow YAML override (reserved; uses defaults in v0.4.x)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "working directory exposed to critics + tools + reviser (defaults to project root, then audit target)")
	cmd.Flags().DurationVar(&criticTimeout, "critic-timeout", 10*time.Minute, "per-critic timeout")
	cmd.Flags().DurationVar(&toolTimeout, "tool-timeout", 10*time.Minute, "per-tool timeout (slither/mythril/forge can be slow on large repos)")
	cmd.Flags().DurationVar(&reviseTimeout, "revise-timeout", 15*time.Minute, "per-revise timeout")
	cmd.Flags().DurationVar(&runTimeout, "timeout", 2*time.Hour, "overall audit timeout")
	cmd.Flags().StringSliceVar(&preApprove, "pre-approve", nil, "comma-separated tools the worker may use without prompting (provider-specific; may also be repeated)")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "auto-approve interactive tool prompts (explicit deny rules, sentinel, and sandbox still enforce)")
	cmd.Flags().BoolVar(&printJSONL, "print-jsonl", false, "stream every trajectory event to stdout as JSONL")
	cmd.Flags().StringVar(&outputJSON, "output-json", "", "write the final FindingsReport JSON to this path ('-' for stdout)")
	cmd.Flags().StringVar(&outputSARIF, "output-sarif", "", "also write a SARIF 2.1.0 report to this path ('-' for stdout)")
	cmd.Flags().DurationVar(&budgetTime, "budget-time", 0, "wall-clock budget. The Sentinel emits a warning at 80% and cancels the run at 100%.")
	cmd.Flags().BoolVar(&listPersonas, "list-personas", false, "list known critic personas (built-ins + ~/.uta/personas/) and exit")
	return cmd
}

func printPersonaList(w io.Writer, app *App) {
	reg := resolvePersonas(app)
	ids := make([]string, 0, len(reg))
	for id := range reg {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	userIDs := map[string]bool{}
	for _, up := range app.UserPersonas {
		userIDs[up.ID] = true
	}
	fmt.Fprintln(w, "Available critic personas:")
	for _, id := range ids {
		p := reg[id]
		src := "built-in"
		if userIDs[id] {
			src = "user"
		}
		title := p.Title
		if title == "" {
			title = "(no title)"
		}
		fmt.Fprintf(w, "  %-22s %-8s %s\n", id, "["+src+"]", title)
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Add your own by dropping a YAML into ~/.uta/personas/ — see `uta persona example`.")
}

// buildToolSpecs delegates tool-flag parsing to internal/audit.BuildToolSpecs.
func buildToolSpecs(values []string, timeout time.Duration) []engine.ToolSpec {
	return audit.BuildToolSpecs(values, timeout)
}

// isBuiltinToolID delegates built-in tool adapter recognition to internal/audit.
func isBuiltinToolID(name string) bool {
	specs := audit.BuildToolSpecs([]string{name}, 0)
	return len(specs) == 1 && !specs[0].ShellMode
}

// applyVibeToCritics delegates per-mode vibe injection to
// internal/audit.ApplyVibeToCritics while preserving a no-op on empty modeName.
func applyVibeToCritics(projectRoot, modeName string, in []engine.CriticSpec) ([]engine.CriticSpec, error) {
	if len(in) == 0 || strings.TrimSpace(projectRoot) == "" || strings.TrimSpace(modeName) == "" {
		return in, nil
	}
	return audit.ApplyVibeToCritics(projectRoot, modeName, in)
}

// resolveCritics delegates persona selection to internal/audit.ResolveCritics.
func resolveCritics(app *App, ids []string) ([]engine.CriticSpec, error) {
	var userPersonas []*config.Persona
	if app != nil {
		userPersonas = app.UserPersonas
	}
	return audit.ResolveCritics(ids, userPersonas)
}

func parseStopCondition(s string) (engine.StopCondition, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "no_high_findings", "no-high":
		return engine.StopAtNoHigh, nil
	case "no_med_or_above", "no-med":
		return engine.StopAtNoMedOrAbove, nil
	case "no_findings", "none":
		return engine.StopAtNoFindings, nil
	case "max_iterations", "always":
		return engine.StopAtMaxIterations, nil
	}
	return "", fmt.Errorf("unknown stop-when: %q", s)
}

func findingsHighest(r *engine.FindingsReport) string {
	if r == nil {
		return "n/a"
	}
	return string(r.HighestSeverity())
}

func findingsCounts(r *engine.FindingsReport) map[string]int {
	if r == nil {
		return map[string]int{}
	}
	return r.Stats
}

func printFindings(w io.Writer, r *engine.FindingsReport) {
	fmt.Fprintf(w, "iteration %d · %d finding(s)\n\n", r.Iteration, len(r.Findings))
	for _, f := range r.Findings {
		fmt.Fprintf(w, "[%s] %s · %s\n", strings.ToUpper(string(f.Severity)), f.Critic, f.Title)
		if f.File != "" {
			loc := f.File
			if f.Line > 0 {
				loc = fmt.Sprintf("%s:%d", f.File, f.Line)
			}
			fmt.Fprintf(w, "  at %s\n", loc)
		}
		if f.Body != "" {
			body := strings.TrimSpace(f.Body)
			if len(body) > 400 {
				body = body[:400] + "…"
			}
			fmt.Fprintf(w, "  %s\n", strings.ReplaceAll(body, "\n", "\n  "))
		}
		fmt.Fprintln(w)
	}
}
