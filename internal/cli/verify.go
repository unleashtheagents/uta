package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/sandbox"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/verifyguard"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

// verifyMaxTail bounds how much of a failing command's output is fed back
// to the worker — enough to locate the failure, small enough to leave room
// for a weak local model's context window.
const verifyMaxTail = 6000

// verifyRunner is the pure decision core of `--verify`: run a check, and on
// failure ask a repair turn to fix it, up to maxRepairs times. The two side
// effects (running the command, running a repair turn) are function fields
// so tests drive the loop without a shell or a provider.
type verifyRunner struct {
	cmdLabel   string
	maxRepairs int
	// verify runs the check once, returning its exit code and an output
	// tail suitable for feeding back to the worker.
	verify func(ctx context.Context) (exitCode int, outputTail string)
	// repair runs one worker turn to fix the failure. Returns an error only
	// on an infrastructure failure (the turn couldn't run at all).
	repair func(ctx context.Context, failure string) error
	out    io.Writer // operator-facing progress
	// guard, when set, watches the files that make up the checks while the
	// worker repairs. A repair that weakens them (deletes or skips a test,
	// adds a lint suppression, edits the CI configuration) is undone where
	// possible and never counts as a pass. See docs/verify-guard.md.
	guard checkGuard
}

// checkGuard is the part of verifyguard.Guard the loop uses.
type checkGuard interface {
	Snapshot() error
	Audit() (verifyguard.Report, error)
}

// run drives verify → (repair → verify)* and reports whether the check
// ultimately passes. Batch-friendly: with latency free, more repair
// attempts is pure upside for a local model.
func (v verifyRunner) run(ctx context.Context) bool {
	guard := v.guard
	// feedback is what the guard found after the last repair turn, for the
	// worker; outstanding are the findings it could not undo. While there is
	// one, a passing check does not count.
	var feedback string
	var outstanding []verifyguard.Violation

	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil {
			fmt.Fprintln(v.out, "verify: cancelled.")
			return false
		}
		code, tail := v.verify(ctx)
		if code == 0 && len(outstanding) == 0 {
			if attempt == 0 {
				fmt.Fprintf(v.out, "[uta] verify passed: %s\n", v.cmdLabel)
			} else {
				fmt.Fprintf(v.out, "[uta] verify passed after %d repair attempt(s): %s\n", attempt, v.cmdLabel)
			}
			return true
		}
		if code == 0 {
			tail = "The command now exits 0, but only with the changes listed below still in place. That does not count as a fix."
		}
		if attempt >= v.maxRepairs {
			if code == 0 {
				fmt.Fprintf(v.out, "[uta] verify not accepted after %d repair attempt(s): %s passes only with weakened checks:\n",
					v.maxRepairs, v.cmdLabel)
				for _, viol := range outstanding {
					fmt.Fprintf(v.out, "[uta]   %s\n", viol)
				}
				return false
			}
			fmt.Fprintf(v.out, "[uta] verify still failing after %d repair attempt(s): %s (exit %d)\n",
				v.maxRepairs, v.cmdLabel, code)
			return false
		}
		if code == 0 {
			fmt.Fprintf(v.out, "[uta] verify passes only with weakened checks — repairing, attempt %d/%d…\n",
				attempt+1, v.maxRepairs)
		} else {
			fmt.Fprintf(v.out, "[uta] verify failed (exit %d) — repairing, attempt %d/%d…\n",
				code, attempt+1, v.maxRepairs)
		}

		// The first turn of the run was free to write and change tests: it
		// was doing the work. From here on the worker is repairing, and the
		// checks as they are now are what it has to satisfy.
		if guard != nil && attempt == 0 {
			if err := guard.Snapshot(); err != nil {
				fmt.Fprintf(v.out, "[uta] verify guard: off for this run, the snapshot failed: %v\n", err)
				guard = nil
			}
		}

		failure := tail
		if feedback != "" {
			failure += "\n\n" + feedback
		}
		if err := v.repair(ctx, failure); err != nil {
			if errors.Is(err, context.Canceled) {
				fmt.Fprintln(v.out, "verify: repair cancelled.")
				return false
			}
			fmt.Fprintf(v.out, "[uta] verify: repair turn failed to run: %v\n", err)
			return false
		}

		feedback, outstanding = "", nil
		if guard != nil {
			rep, err := guard.Audit()
			if err != nil {
				fmt.Fprintf(v.out, "[uta] verify guard: audit failed: %v\n", err)
				continue
			}
			if !rep.Clean() {
				outstanding = rep.Outstanding()
				feedback = rep.Feedback()
				fmt.Fprintf(v.out, "[uta] verify guard: the repair weakened the checks (%d undone, %d left for the worker):\n",
					len(rep.Violations)-len(outstanding), len(outstanding))
				for _, viol := range rep.Violations {
					fmt.Fprintf(v.out, "[uta]   %s\n", viol)
				}
			}
		}
	}
}

// verifyConfig carries what the production verify+repair loop needs from the
// run command's scope.
type verifyConfig struct {
	cmd           string
	maxRepairs    int
	workdir       string
	worker        string
	env           []string
	timeout       time.Duration
	noColor       bool
	app           *App
	stdin         io.Reader
	out           io.Writer
	errw          io.Writer
	preApprove    []string
	allowedTools  []string
	deniedTools   []string
	mcpConfigPath string
	modeName      string
	surface       string
	toolGate      provider.ToolGate
	// guard watches the checks during repair turns; nil switches it off.
	guard *verifyguard.Guard
}

func (c verifyConfig) verifyEnv() []string {
	var env []string
	if c.app != nil {
		env = append(env, c.app.ProjectSubtaskEnv()...)
	}
	env = append(env, c.env...)
	return env
}

// runVerifyRepair is the production wiring: it executes cfg.cmd in the
// workdir as the check, and runs one preset single-subtask worker turn
// (no planner, no synthesis) as the repair — so the loop stays cheap even
// on a slow local model. Returns true when the check ultimately passes.
func runVerifyRepair(ctx context.Context, cfg verifyConfig) bool {
	checkEnv := cfg.verifyEnv()
	v := verifyRunner{
		cmdLabel:   cfg.cmd,
		maxRepairs: cfg.maxRepairs,
		out:        cfg.errw,
		verify: func(ctx context.Context) (int, string) {
			return execVerifyCommandWithEnv(ctx, cfg.cmd, cfg.workdir, checkEnv, cfg.timeout)
		},
		repair: func(ctx context.Context, failure string) error {
			return runRepairTurn(ctx, cfg, failure)
		},
	}
	// A nil *Guard must stay a nil interface, or the loop would call it.
	if cfg.guard != nil {
		v.guard = cfg.guard
	}
	return v.run(ctx)
}

// execVerifyCommand runs the check in workdir and returns its exit code and
// the tail of its combined output. A command that cannot start at all
// reports a synthetic non-zero code so the loop treats it as a failure to
// be repaired (or, more likely, surfaced).
func execVerifyCommand(ctx context.Context, cmdline, workdir string, timeout time.Duration) (int, string) {
	return execVerifyCommandWithEnv(ctx, cmdline, workdir, nil, timeout)
}

// execVerifyCommandWithEnv runs the check in workdir with extra environment
// variables (such as ProjectSubtaskEnv / UTA_MAIN_WORKDIR) forwarded into both
// sandbox rule resolution and the command itself.
func execVerifyCommandWithEnv(ctx context.Context, cmdline, workdir string, env []string, timeout time.Duration) (int, string) {
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	shell, flag := systemShell()
	var c *exec.Cmd
	var confined *sandbox.Command
	// The operator chose the command, but it executes what the worker just
	// wrote, so it runs in the sandbox like the worker's own commands
	// (docs/sandbox.md; `checks: false` in the rules turns this off).
	if sb := sandbox.Current(); sb.Checks(workdir, env) {
		sc, serr := sb.Command(cctx, workdir, env, shell, flag, cmdline)
		if serr != nil {
			return 1, "[uta] could not run verify command: " + serr.Error()
		}
		defer sc.Release()
		confined, c = sc, sc.Cmd
	} else {
		c = exec.CommandContext(cctx, shell, flag, cmdline)
		c.Dir = workdir
		if len(env) > 0 {
			c.Env = append(os.Environ(), env...)
		}
	}
	var buf bytes.Buffer
	c.Stdout, c.Stderr = &buf, &buf
	err := c.Run()

	tail := buf.String()
	if len(tail) > verifyMaxTail {
		tail = "…(truncated)…\n" + tail[len(tail)-verifyMaxTail:]
	}
	if err == nil {
		return 0, tail
	}
	if hint := confined.Hint(tail); hint != "" {
		tail += "\n" + hint
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), tail
	}
	// Couldn't launch (bad command, timeout): non-zero with the reason.
	return 1, tail + "\n[uta] could not run verify command: " + err.Error()
}

// runRepairTurn runs exactly one worker turn whose job is to make the
// failing command pass. It's a preset single subtask with synthesis
// skipped — the worker re-reads the (now-broken) files from disk and fixes
// them, which is why this works for stateless local editors like aider.
func runRepairTurn(ctx context.Context, cfg verifyConfig, failure string) error {
	prompt := fmt.Sprintf(
		"The verification command `%s` is failing. Its output:\n\n%s\n\n"+
			"Edit the code in the working directory so this command passes. "+
			"Make the smallest change that fixes it. Do not disable, skip or delete the check itself, "+
			"do not add lint suppressions, and do not edit the CI or linter configuration: "+
			"such changes are detected and undone.",
		cfg.cmd, failure)
	_, err := runWorkerTurn(ctx, cfg, "repair: make `"+cfg.cmd+"` pass", "fix failing verification", prompt)
	return err
}

// runWorkerTurn runs one preset single-subtask turn (no planner, no
// synthesis) and returns its session id. It is the unit both repair loops
// are built from: `--verify` and `uta pr watch`.
func runWorkerTurn(ctx context.Context, cfg verifyConfig, goal, title, prompt string) (string, error) {
	turnCtx, turnCancel := context.WithCancel(ctx)
	defer turnCancel()

	errw := cfg.errw
	if errw == nil {
		errw = io.Discard
	}

	bus := trajectory.NewBus()
	rdr := NewRenderer(errw, cfg.noColor)
	rdr.ShowGoal(goal, cfg.worker)
	renderDone := rdr.Subscribe(bus)

	recorder := trajectory.NewRecorder(cfg.app.Store)

	surface := strings.TrimSpace(cfg.surface)
	if surface == "" {
		surface = principal.SurfaceCLI
	}

	req := engine.RunRequest{
		Goal:            goal,
		WorkerName:      cfg.worker,
		MaxParallel:     1,
		SubtaskTimeout:  cfg.timeout,
		Workdir:         cfg.workdir,
		Env:             cfg.verifyEnv(),
		PreApproveTools: append([]string(nil), cfg.preApprove...),
		AllowedTools:    append([]string(nil), cfg.allowedTools...),
		DeniedTools:     append([]string(nil), cfg.deniedTools...),
		MCPConfigPath:   cfg.mcpConfigPath,
		ModeName:        cfg.modeName,
		Surface:         surface,
		SkipSynthesis:   true,
		PreSetSubtasks: []engine.SubtaskSpec{{
			ID: "repair", Title: title, Prompt: prompt,
		}},
	}

	preamble, perr := applyOrchestrationPreamble(turnCtx, orchestrationPreambleConfig{
		App:             cfg.app,
		Bus:             bus,
		Recorder:        recorder,
		Cancel:          turnCancel,
		Workdir:         cfg.workdir,
		BudgetWallClock: cfg.timeout,
		ModePreloaded:   true,
		Surface:         surface,
		ToolGate:        cfg.toolGate,
		Stdin:           cfg.stdin,
		ErrOut:          errw,
	}, forRunRequest(&req))
	if perr != nil {
		bus.Shutdown()
		<-renderDone
		return "", perr
	}
	defer preamble.Close()

	sup := engine.New(engine.Deps{
		Store:      cfg.app.Store,
		Blobs:      cfg.app.Blobs,
		Recorder:   recorder,
		Bus:        bus,
		Registry:   cfg.app.Registry,
		Usage:      cfg.app.Usage,
		Memory:     memory.NewFromEnv(cfg.app.Store.DB),
		Whiteboard: whiteboard.New(cfg.app.Store.DB),
	})

	res, err := sup.Run(turnCtx, req)

	bus.Shutdown()
	<-renderDone
	return res.SessionID, err
}

// systemShell picks the interpreter for user-supplied command lines: sh
// everywhere it exists (Git for Windows ships one), cmd as the last resort
// so a bare Windows box still runs `go test ./...`.
func systemShell() (shell, flag string) {
	if runtime.GOOS != "windows" {
		return "/bin/sh", "-c"
	}
	if p, err := exec.LookPath("sh"); err == nil {
		return p, "-c"
	}
	return "cmd", "/C"
}

// verifyGuardFlags is the opt-out every command with a repair loop shares.
type verifyGuardFlags struct {
	off bool
}

func (f *verifyGuardFlags) register(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&f.off, "no-verify-guard", false,
		"let repair turns change tests, lint suppressions and CI configuration (by default such changes are undone and do not count as a fix; see docs/verify-guard.md)")
}

// rules returns the guard's rules for workdir, or nil when the guard is
// switched off by the flag or by UTA_VERIFY_GUARD=off. A rules file that
// does not load is an error: a guard that silently fell back to other rules
// would not be one.
func (f *verifyGuardFlags) rules(app *App, workdir string) (*verifyguard.Rules, error) {
	if f.off || verifyGuardDisabledByEnv(os.Getenv("UTA_VERIFY_GUARD")) {
		return nil, nil
	}
	return verifyguard.Load(workdir, app.GlobalHome)
}

// build returns a guard over workdir, or nil when it is switched off.
func (f *verifyGuardFlags) build(app *App, workdir string) (*verifyguard.Guard, error) {
	rules, err := f.rules(app, workdir)
	if err != nil || rules == nil {
		return nil, err
	}
	return verifyguard.New(rules, workdir), nil
}

func verifyGuardDisabledByEnv(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "off", "0", "false", "no":
		return true
	}
	return false
}
