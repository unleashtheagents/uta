package cli

import (
	"context"
	"errors"
	"fmt"
	"github.com/unleashtheagents/uta/internal/paths"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/provider/builtin"
	"github.com/unleashtheagents/uta/internal/skills"
	"github.com/unleashtheagents/uta/internal/state"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

// shellBackend is what the REPL loop needs from the world. The production
// implementation (utaShell) wires it to the engine, store, and registry;
// tests inject a fake to exercise parsing and dispatch without providers.
type shellBackend interface {
	// ExecTurn sends a goal to the active worker. The first turn starts a
	// fresh orchestration run; subsequent turns resume the attached session
	// so the conversation keeps its context.
	ExecTurn(ctx context.Context, goal string) error
	// ExecTurnAs routes one turn to a specific worker without changing the
	// shell's active worker ("@gemini cross-check this").
	ExecTurnAs(ctx context.Context, worker, goal string) error
	// SessionShort returns the short id of the attached session, or ""
	// when the next input will start a new run.
	SessionShort() string
	NewConversation()
	// Attach resolves a (possibly short) session id and makes it the
	// conversation the next turn resumes.
	Attach(id string) (string, error)
	Sessions(w io.Writer, limit int) error
	Agents(ctx context.Context, w io.Writer) error
	Worker() string
	SetWorker(ctx context.Context, name string) error
	ModeName() string
	SetMode(name string) error
	ClearMode()
	// Model reports the model pin for the active worker, "" when the
	// provider default applies. SetModel accepts a bare model name (mapped
	// to the provider's env var) or an explicit VAR=value spec.
	Model() string
	SetModel(spec string) error
	ClearModel()
	Tools() []string
	SetTools(tools []string)
	Workdir() string
	SetWorkdir(dir string) error
	LocalExec(ctx context.Context, cmdline string) error
	// RunMissionFile interprets a .steer program (see docs/steer.md) with
	// the shell's worker and workdir. checkOnly runs the static checks and
	// spends nothing. Missions are their own sessions — the shell's
	// attached conversation is left untouched.
	RunMissionFile(ctx context.Context, path string, checkOnly bool) error
	Status(w io.Writer)
	// HasAgent reports whether name is a registered provider, so "@x text"
	// can be told apart from an @file reference.
	HasAgent(name string) bool
	// Vision sends an image to the vision tier and keeps the answer as
	// context for the next turn.
	Vision(ctx context.Context, w io.Writer, imagePath, prompt string) error
	// Diff shows what the last run changed; Rewind restores it; Cost shows
	// what it cost.
	Diff(w io.Writer) error
	Rewind(w io.Writer) error
	Cost(w io.Writer) error
	Permissions(w io.Writer) error
	// Direct reports whether turns skip the planner and talk to one worker
	// with tools; SetDirect toggles it. ExecFanout runs one goal through the
	// full planner regardless of the setting.
	Direct() bool
	SetDirect(on bool)
	ExecFanout(ctx context.Context, goal string) error
	// Steer posts a live mid-flight steering note (or pause-after-wave signal)
	// to the active/most-recent session via the SQLite Whiteboard.
	Steer(w io.Writer, note string, pause bool) error
}

func newShellCmd() *cobra.Command {
	var (
		workerName     string
		workdir        string
		sessionID      string
		preApprove     []string
		maxParallel    int
		maxSubtasks    int
		subtaskTimeout time.Duration
		runTimeout     time.Duration
		direct         bool
	)
	cmd := &cobra.Command{
		Use:     "shell",
		Aliases: []string{"repl"},
		Short:   "interactive shell: converse with and control agents in one persistent session",
		Long: `An interactive prompt for driving agents, terminal-style. Type a goal and
it fans out to the active worker; type again and the same conversation
continues (each turn resumes the prior session). Slash commands control the
agent side: switch workers, switch mission profiles, attach to old sessions,
inspect providers. Lines starting with '!' run locally in the workdir.`,
		Example: `  # start the shell, picking the first detected provider
  uta shell

  # pin the worker and pre-approve tools for every turn
  uta shell --worker claude --pre-approve Read,Bash

  # re-enter an old conversation
  uta shell --session 1a2b3c4d`,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()
			app.Store.SetSurface(principal.SurfaceShell)

			detections := app.Registry.DetectAll(cmd.Context())
			available := availableProviders(app.Registry.Names(), detections)
			if len(available) == 0 {
				fmt.Fprintln(cmd.ErrOrStderr(), errNoProviders)
				return exitWith(3)
			}
			if workerName == "" {
				workerName = defaultWorker(available)
			} else if !containsString(available, workerName) {
				det := detections[workerName]
				return fmt.Errorf("provider %q is not available: %s", workerName, firstNonEmptyStr(det.Notes, "not detected"))
			}

			mode, err := resolveActiveMode(cmd, app)
			if err != nil {
				return err
			}

			if app.InProject() && workdir == "" {
				workdir = app.ProjectRoot
			}

			noColor, _ := cmd.Flags().GetBool("no-color")
			sh := &utaShell{
				app:            app,
				out:            cmd.OutOrStdout(),
				errw:           cmd.ErrOrStderr(),
				stdin:          cmd.InOrStdin(),
				noColor:        noColor,
				worker:         workerName,
				workdir:        workdir,
				mode:           mode,
				models:         map[string]string{},
				preApprove:     preApprove,
				direct:         direct,
				availableCount: len(available),
				maxParallel:    maxParallel,
				maxSubtasks:    maxSubtasks,
				subtaskTimeout: subtaskTimeout,
				runTimeout:     runTimeout,
			}
			if sessionID != "" {
				resolved, aerr := sh.Attach(sessionID)
				if aerr != nil {
					return aerr
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "[uta] attached to session %s\n", shortID(resolved))
			}

			modeName := "(none)"
			if mode != nil {
				modeName = mode.Name
			}
			fmt.Fprintln(cmd.ErrOrStderr(), "[uta] shell — text talks to agents, /commands control them, !commands run locally. /help for details, /exit to leave.")
			fmt.Fprintf(cmd.ErrOrStderr(), "[uta] worker: %s   mode: %s   agents detected: %s\n",
				workerName, modeName, strings.Join(available, ", "))
			rl := newLineReader(cmd.InOrStdin(), cmd.OutOrStdout(),
				filepath.Join(app.StateDir, "shell_history"))
			if tr, ok := rl.(*termLineReader); ok {
				tr.completer = buildShellCompleter(
					func() string { return sh.effectiveWorkdir() },
					func() []string { return available },
					func() []string {
						all, _ := profile.LoadAll(app.GlobalHome, sh.effectiveWorkdir())
						names := make([]string, 0, len(all))
						for _, p := range all {
							names = append(names, p.Name)
						}
						return names
					},
				)
			}
			setTerminalTitle(cmd.OutOrStdout(), "uta shell")
			emitWarpAgentEvent(cmd.OutOrStdout(), warpAgentEvent{
				Event:     "session_start",
				SessionID: sh.SessionShort(),
				Cwd:       sh.Workdir(),
			})
			return shellLoop(cmd.Context(), rl, cmd.OutOrStdout(), cmd.ErrOrStderr(), sh)
		},
	}
	cmd.Flags().BoolVar(&direct, "direct", false, "start in direct mode: one worker with tools, no planner (/direct toggles)")
	cmd.Flags().StringVar(&workerName, "worker", "", "worker provider (defaults to the first detected one)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "working directory exposed to the worker (defaults to CWD / project root)")
	cmd.Flags().StringVar(&sessionID, "session", "", "attach to an existing session at startup (short ids work)")
	cmd.Flags().StringSliceVar(&preApprove, "pre-approve", nil, "tools the worker may use without prompting, applied to every turn")
	cmd.Flags().IntVar(&maxParallel, "max-parallel", 4, "maximum concurrent subtasks per turn")
	cmd.Flags().IntVar(&maxSubtasks, "max-subtasks", 6, "hard cap on subtasks the planner may propose per turn")
	cmd.Flags().DurationVar(&subtaskTimeout, "subtask-timeout", 10*time.Minute, "per-subtask timeout")
	cmd.Flags().DurationVar(&runTimeout, "timeout", 30*time.Minute, "per-turn timeout")
	return cmd
}

// shellLoop is the read-dispatch cycle. It owns nothing but the line
// reader; every effect goes through the backend, so tests drive it with a
// scanner-backed reader and a fake. EOF (Ctrl-D) exits cleanly; Ctrl-C at
// the prompt (interactive readers only) clears the line and re-prompts.
func shellLoop(ctx context.Context, rl lineReader, out, errw io.Writer, b shellBackend) error {
	defer rl.Close()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line, err := rl.ReadLine(shellPrompt(b))
		if errors.Is(err, errInterrupted) {
			continue
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		rl.Remember(line)
		if dispatchShellLine(ctx, line, b, out, errw) {
			return nil
		}
	}
}

func shellPrompt(b shellBackend) string {
	name := "uta"
	if b.Direct() {
		name = "uta direct"
	}
	var parts []string
	mode := strings.TrimSpace(b.ModeName())
	if mode != "" && mode != profile.DefaultProfileName {
		if worker := strings.TrimSpace(b.Worker()); worker != "" {
			parts = append(parts, worker)
		}
		parts = append(parts, mode)
	}
	if s := strings.TrimSpace(b.SessionShort()); s != "" {
		parts = append(parts, s)
	}
	if len(parts) > 0 {
		return fmt.Sprintf("%s [%s]> ", name, strings.Join(parts, " · "))
	}
	return name + "> "
}

// dispatchShellLine routes one input line: bare exit words and slash
// commands are shell-side, '!' runs locally, anything else is a goal for
// the agents. Returns true when the shell should exit. Errors are printed,
// never fatal — a failed turn must not tear down the session.
func dispatchShellLine(ctx context.Context, line string, b shellBackend, out, errw io.Writer) bool {
	switch {
	case line == "exit" || line == "quit" || line == "/exit" || line == "/quit":
		return true
	case strings.HasPrefix(line, "!"):
		cmdline := strings.TrimSpace(line[1:])
		if cmdline == "" {
			fmt.Fprintln(errw, "usage: !<command>")
			return false
		}
		if err := b.LocalExec(ctx, cmdline); err != nil {
			fmt.Fprintln(errw, "!:", err)
		}
		return false
	case strings.HasPrefix(line, "@") && isAgentRoute(line, b):
		rest := strings.TrimSpace(line[1:])
		agent, goal, _ := strings.Cut(rest, " ")
		goal = strings.TrimSpace(goal)
		if agent == "" || goal == "" {
			fmt.Fprintln(errw, "usage: @<agent> <goal>   (e.g. @gemini cross-check the last answer)")
			return false
		}
		emitWarpAgentEvent(out, warpAgentEvent{Event: "prompt_submit", SessionID: b.SessionShort(), Cwd: b.Workdir(), Query: goal})
		if err := b.ExecTurnAs(ctx, agent, goal); err != nil {
			emitWarpAgentEvent(out, warpAgentEvent{Event: "stop_failure", SessionID: b.SessionShort(), Cwd: b.Workdir(), Query: goal})
			fmt.Fprintln(errw, "turn failed:", err)
		} else {
			emitWarpAgentEvent(out, warpAgentEvent{Event: "stop", SessionID: b.SessionShort(), Cwd: b.Workdir(), Query: goal})
		}
		return false
	case strings.HasPrefix(line, "/"):
		handleShellCommand(ctx, line, b, out, errw)
		return false
	default:
		emitWarpAgentEvent(out, warpAgentEvent{Event: "prompt_submit", SessionID: b.SessionShort(), Cwd: b.Workdir(), Query: line})
		if err := b.ExecTurn(ctx, line); err != nil {
			emitWarpAgentEvent(out, warpAgentEvent{Event: "stop_failure", SessionID: b.SessionShort(), Cwd: b.Workdir(), Query: line})
			fmt.Fprintln(errw, "turn failed:", err)
		} else {
			emitWarpAgentEvent(out, warpAgentEvent{Event: "stop", SessionID: b.SessionShort(), Cwd: b.Workdir(), Query: line})
		}
		return false
	}
}

// isAgentRoute decides whether a line starting with "@" addresses an agent
// ("@gemini check this") or references a file ("@main.go explain this").
// Known agent names win; anything else is a file reference and goes to the
// active worker with the file attached.
func isAgentRoute(line string, b shellBackend) bool {
	rest := strings.TrimSpace(line[1:])
	name, _, _ := strings.Cut(rest, " ")
	if name == "" {
		return true // let the usage message fire
	}
	return b.HasAgent(name)
}

func handleShellCommand(ctx context.Context, line string, b shellBackend, out, errw io.Writer) {
	fields := strings.Fields(line)
	name := strings.TrimPrefix(fields[0], "/")
	args := fields[1:]
	switch name {
	case "help":
		printShellHelp(out)
	case "new", "clear":
		b.NewConversation()
		fmt.Fprintln(out, "new conversation — next input starts a fresh run.")
	case "use", "resume":
		if len(args) != 1 {
			fmt.Fprintf(errw, "usage: %s <session-id>\n", fields[0])
			return
		}
		resolved, err := b.Attach(args[0])
		if err != nil {
			fmt.Fprintln(errw, "use:", err)
			return
		}
		fmt.Fprintf(out, "attached to session %s — next input resumes it.\n", shortID(resolved))
	case "sessions":
		limit := 10
		if len(args) > 0 {
			n, err := strconv.Atoi(args[0])
			if err != nil || n < 1 {
				fmt.Fprintln(errw, "usage: /sessions [n]")
				return
			}
			limit = n
		}
		if err := b.Sessions(out, limit); err != nil {
			fmt.Fprintln(errw, "sessions:", err)
		}
	case "agents", "providers":
		if err := b.Agents(ctx, out); err != nil {
			fmt.Fprintln(errw, "agents:", err)
		}
	case "worker":
		if len(args) == 0 {
			fmt.Fprintf(out, "worker: %s\n", b.Worker())
			return
		}
		if err := b.SetWorker(ctx, args[0]); err != nil {
			fmt.Fprintln(errw, "worker:", err)
			return
		}
		fmt.Fprintf(out, "worker: %s\n", b.Worker())
	case "mode":
		if len(args) == 0 {
			if m := b.ModeName(); m != "" {
				fmt.Fprintf(out, "mode: %s\n", m)
			} else {
				fmt.Fprintln(out, "mode: (none)")
			}
			return
		}
		if args[0] == "none" {
			b.ClearMode()
			fmt.Fprintln(out, "mode: (none)")
			return
		}
		if err := b.SetMode(args[0]); err != nil {
			fmt.Fprintln(errw, "mode:", err)
			return
		}
		fmt.Fprintf(out, "mode: %s\n", b.ModeName())
	case "model":
		if len(args) == 0 {
			if m := b.Model(); m != "" {
				fmt.Fprintf(out, "model: %s\n", m)
			} else {
				fmt.Fprintln(out, "model: (provider default)")
			}
			return
		}
		if args[0] == "default" {
			b.ClearModel()
			fmt.Fprintln(out, "model: (provider default)")
			return
		}
		if err := b.SetModel(args[0]); err != nil {
			fmt.Fprintln(errw, "model:", err)
			return
		}
		fmt.Fprintf(out, "model: %s\n", b.Model())
	case "tools":
		if len(args) == 0 {
			if tools := b.Tools(); len(tools) > 0 {
				fmt.Fprintf(out, "pre-approved tools: %s\n", strings.Join(tools, ", "))
			} else {
				fmt.Fprintln(out, "pre-approved tools: (none — the provider prompts per tool)")
			}
			return
		}
		if len(args) == 1 && args[0] == "none" {
			b.SetTools(nil)
			fmt.Fprintln(out, "pre-approved tools: (none)")
			return
		}
		var tools []string
		for _, a := range args {
			for _, t := range strings.Split(a, ",") {
				if t = strings.TrimSpace(t); t != "" {
					tools = append(tools, t)
				}
			}
		}
		b.SetTools(tools)
		fmt.Fprintf(out, "pre-approved tools: %s\n", strings.Join(tools, ", "))
	case "mission":
		checkOnly := false
		margs := args
		if len(margs) > 0 && (margs[0] == "check" || margs[0] == "run") {
			checkOnly = margs[0] == "check"
			margs = margs[1:]
		}
		if len(margs) != 1 {
			fmt.Fprintln(errw, "usage: /mission [check] <file.steer>")
			return
		}
		if err := b.RunMissionFile(ctx, margs[0], checkOnly); err != nil {
			fmt.Fprintln(errw, "mission:", err)
		}
	case "cd":
		if len(args) == 0 {
			fmt.Fprintf(out, "workdir: %s\n", firstNonEmptyStr(b.Workdir(), "(current directory)"))
			return
		}
		if len(args) != 1 {
			fmt.Fprintln(errw, "usage: /cd [dir]")
			return
		}
		if err := b.SetWorkdir(args[0]); err != nil {
			fmt.Fprintln(errw, "cd:", err)
			return
		}
		fmt.Fprintf(out, "workdir: %s\n", b.Workdir())
	case "status":
		b.Status(out)
	case "direct":
		switch {
		case len(args) == 0:
			b.SetDirect(!b.Direct())
		case args[0] == "on":
			b.SetDirect(true)
		case args[0] == "off":
			b.SetDirect(false)
		default:
			fmt.Fprintln(errw, "usage: /direct [on|off]")
			return
		}
		if b.Direct() {
			fmt.Fprintln(out, "direct mode on: each input goes straight to the worker with tools and the conversation continues; no planner, no fan-out. /fanout <goal> still orchestrates one goal. /direct off to return.")
		} else {
			fmt.Fprintln(out, "direct mode off: inputs are planned and fanned out again.")
		}
	case "fanout", "orchestrate":
		if len(args) == 0 {
			fmt.Fprintln(errw, "usage: /fanout <goal>   (plan + parallel workers + synthesis, even in direct mode)")
			return
		}
		if err := b.ExecFanout(ctx, strings.Join(args, " ")); err != nil {
			fmt.Fprintln(errw, "turn failed:", err)
		}
	case "grill":
		goal := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), fields[0]))
		if goal == "" {
			fmt.Fprintln(errw, "usage: /grill <goal>   (adversarial pre-flight interview -> .uta/plans/<slug>.md)")
			return
		}
		gb, ok := b.(grillBackend)
		if !ok {
			fmt.Fprintln(errw, "grill: not supported by this shell backend")
			return
		}
		if err := gb.Grill(ctx, out, goal); err != nil {
			fmt.Fprintln(errw, "grill:", err)
		}
	case "run":
		planArg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), fields[0]))
		planArg = strings.TrimSpace(strings.TrimPrefix(planArg, "--plan-file"))
		if planArg == "" {
			fmt.Fprintln(errw, "usage: /run <plan-file.md>   (execute a saved .uta/plans/<slug>.md artifact)")
			return
		}
		rb, ok := b.(planFileRunnerBackend)
		if !ok {
			fmt.Fprintln(errw, "run: not supported by this shell backend")
			return
		}
		if err := rb.RunPlanFile(ctx, planArg); err != nil {
			fmt.Fprintln(errw, "run:", err)
		}
	case "steer":
		rawArg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), fields[0]))
		if rawArg == "" {
			fmt.Fprintln(errw, "usage: /steer <note> | /steer pause")
			return
		}
		if strings.EqualFold(rawArg, "pause") {
			if err := b.Steer(out, "", true); err != nil {
				fmt.Fprintln(errw, "steer:", err)
			}
			return
		}
		if err := b.Steer(out, rawArg, false); err != nil {
			fmt.Fprintln(errw, "steer:", err)
		}
	case "diff":
		if err := b.Diff(out); err != nil {
			fmt.Fprintln(errw, "diff:", err)
		}
	case "rewind", "undo":
		if err := b.Rewind(out); err != nil {
			fmt.Fprintln(errw, "rewind:", err)
		}
	case "cost":
		if err := b.Cost(out); err != nil {
			fmt.Fprintln(errw, "cost:", err)
		}
	case "permissions", "perms":
		if err := b.Permissions(out); err != nil {
			fmt.Fprintln(errw, "permissions:", err)
		}
	case "image", "see":
		if len(args) == 0 {
			fmt.Fprintln(errw, "usage: /image <path.png|jpg> [question]   (Nemotron Super-VL reads it; the answer is attached to your next goal)")
			return
		}
		if err := b.Vision(ctx, out, args[0], strings.Join(args[1:], " ")); err != nil {
			fmt.Fprintln(errw, "image:", err)
		}
	case "compact":
		prev := b.SessionShort()
		b.NewConversation()
		if prev != "" {
			fmt.Fprintf(out, "compacted conversation %s — next input starts a fresh context window.\n", prev)
		} else {
			fmt.Fprintln(out, "compacted conversation — next input starts a fresh context window.")
		}
	case "plan", "studio":
		if name == "studio" || len(args) == 0 || (len(args) == 1 && (args[0] == "on" || args[0] == "off")) {
			ps, ok := b.(planStudioBackend)
			if !ok {
				if len(args) == 0 && name == "plan" {
					fmt.Fprintln(errw, "usage: /plan [on|off|<goal>]")
				}
				return
			}
			switch {
			case len(args) == 0:
				ps.SetPlanStudio(!ps.PlanStudio())
			case args[0] == "on":
				ps.SetPlanStudio(true)
			case args[0] == "off":
				ps.SetPlanStudio(false)
			default:
				fmt.Fprintf(errw, "usage: /%s [on|off]\n", name)
				return
			}
			if ps.PlanStudio() {
				fmt.Fprintln(out, "Director Plan Studio on: planned turns pause so you can inspect/edit workers, gates, or subtasks before execution.")
			} else {
				fmt.Fprintln(out, "Director Plan Studio off: planned turns execute immediately.")
			}
			return
		}
		goal := strings.Join(args, " ")
		renderShellPlanPreview(out, b, goal)
	case "nebius":
		if len(args) == 0 || args[0] == "status" || args[0] == "models" {
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "TIER\tMODEL\tPARAMS\tROLE")
			for _, m := range builtin.NebiusModelCatalog() {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", m.Alias, m.ID, m.Params, m.Role)
			}
			_ = tw.Flush()
			return
		}
		if args[0] == "route" && len(args) > 1 {
			dec := builtin.RouteNebiusGoal(strings.Join(args[1:], " "))
			fmt.Fprintf(out, "nebius route (%s): planner=%s worker=%s sentinel=%s\n",
				dec.Tier, dec.PlannerModel, dec.WorkerModel, dec.SentinelModel)
			return
		}
		resolved := builtin.ResolveNebiusModel(args[0])
		_ = b.SetWorker(ctx, "nebius")
		if err := b.SetModel("NEBIUS_MODEL=" + resolved); err != nil {
			fmt.Fprintln(errw, "nebius:", err)
			return
		}
		fmt.Fprintf(out, "nebius model: %s\n", resolved)
	case "skills", "rules":
		home, _ := paths.UserHome()
		cat := skills.Discover(b.Workdir(), home)
		if len(cat.Items) == 0 {
			fmt.Fprintln(out, "no workspace rules or skills discovered.")
			return
		}
		tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "KIND\tNAME\tECOSYSTEM\tTRIGGER\tDESCRIPTION")
		for _, it := range cat.Items {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
				it.Kind, it.Name, it.Ecosystem, it.Trigger, truncateLine(it.Description, 56))
		}
		_ = tw.Flush()
	default:
		fmt.Fprintf(errw, "unknown command /%s — try /help\n", name)
	}
}

func printShellHelp(w io.Writer) {
	fmt.Fprint(w, `Every line you type is one of four things:

  text    a goal for the agents           @name text    same, routed to one agent
  /cmd    control the shell and agents    !cmd          run locally, no agents

conversation
  <text>              send a goal to the active agent; the first input starts
                      a run, later inputs continue the same conversation
  @<agent> <text>     route one turn to a specific agent (e.g. @gemini ...)
  @<file> <text>      attach a file or directory to the goal (@main.go, @src/)
                      also works inline: "explain @pkg/a.go against @README.md"
  /image <png> [q]    Nemotron Super-VL reads a screenshot or diagram; the
                      answer rides along with your next goal
  /diff               what the last run changed, as a colored diff
  /rewind             put every file the last run touched back (uta undo)
  /cost               token & cost report for the last run across all providers
  /permissions        effective tool rules (uta permissions status; /perms)
  /direct [on|off]    direct mode: talk to one worker with tools, no planner;
                      the conversation continues across turns (single-worker chat)
  /fanout <goal>      plan + parallel workers + synthesis for one goal, even
                      in direct mode
  /new  /clear        start a fresh conversation
  /compact            compact and reset the active conversation context window
  /use <session-id>   attach to an existing session (/resume works too)
  /sessions [n]       list recent sessions (default 10)

agent control
  /agents             list agent providers and availability (* = active worker)
  /worker [name]      show or switch the active worker agent
  /model [m|default]  show or pin the model the active worker runs on
                      (bare name for claude/gemini/nebius/agy, VAR=value for others)
  /nebius [tier]      list or switch Nebius Token Factory NVIDIA Nemotron tiers
                      (ultra | super | lightning | vl | route <goal>)
  /plan [on|off|goal] toggle interactive Director Plan Studio (or preview routing for <goal>)
  /grill <goal>       run a read-only pre-flight requirements interview and save .uta/plans/<slug>.md
  /run <plan-file>    execute a saved .uta/plans/<slug>.md artifact immediately
  /studio [on|off]    toggle interactive Director Plan Studio before fan-out runs
  /steer <note|pause> send live mid-flight guidance (or pause after current wave) to active session
  /skills             list discovered workspace rules (AGENTS.md, CLAUDE.md) & skills
  /tools [t,...|none] show or set tools pre-approved for every turn
  /mode [name|none]   show, switch, or clear the active mission profile
  /mission [check] <file.steer>
                      run (or just static-check) a steer program with the
                      shell's worker and workdir — see docs/steer.md
  /status             show worker, session, model, mode, and workdir

terminal
  !<command>          run a local shell command in the workdir
  /cd [dir]           show or change the workdir agents operate in
  /help               this help
  /exit               leave the shell (Ctrl-D and 'exit' work too)
`)
}

// utaShell is the production shellBackend: one App for the whole session,
// a fresh bus + renderer + supervisor per turn (mirroring what `uta run`
// and `uta resume` each do per invocation).
type utaShell struct {
	app     *App
	out     io.Writer
	errw    io.Writer
	stdin   io.Reader
	noColor bool

	worker    string
	sessionID string
	workdir   string
	mode      *profile.MissionProfile
	// models pins a model per worker name, stored as a ready-to-inject
	// "VAR=value" env entry (e.g. "ANTHROPIC_MODEL=claude-fable-5").
	models map[string]string

	preApprove     []string
	maxParallel    int
	maxSubtasks    int
	subtaskTimeout time.Duration
	runTimeout     time.Duration

	// direct skips planner and synthesis: one worker, tools, continuing
	// conversation.
	direct         bool
	planStudio     bool
	forceFanout    bool
	availableCount int
	// pendingContext is text (/image analyses) prepended to the next goal.
	pendingContext []string
	// lastSession is the most recent completed turn, for /diff /rewind /cost.
	lastSession string
}

func (s *utaShell) SessionShort() string {
	if s.sessionID == "" {
		return ""
	}
	return shortID(s.sessionID)
}

func (s *utaShell) NewConversation() { s.sessionID = "" }

func (s *utaShell) Attach(id string) (string, error) {
	resolved, err := s.app.Store.ResolveSessionID(strings.TrimSpace(id))
	if err != nil {
		return "", err
	}
	s.sessionID = resolved
	return resolved, nil
}

func (s *utaShell) Worker() string { return s.worker }

func (s *utaShell) SetWorker(ctx context.Context, name string) error {
	detections := s.app.Registry.DetectAll(ctx)
	available := availableProviders(s.app.Registry.Names(), detections)
	if !containsString(available, name) {
		det := detections[name]
		return fmt.Errorf("provider %q is not available: %s", name, firstNonEmptyStr(det.Notes, "not detected"))
	}
	s.worker = name
	return nil
}

func (s *utaShell) ModeName() string {
	if s.mode == nil {
		return ""
	}
	return s.mode.Name
}

func (s *utaShell) SetMode(name string) error {
	p, err := resolveModeByName(s.app, name)
	if err != nil {
		return err
	}
	s.mode = p
	return nil
}

func (s *utaShell) ClearMode() { s.mode = nil }

// modelEnvVarFor maps a worker to the env var its CLI honors for model
// selection (see docs/model-selection.md). Empty for providers whose env
// contract uta doesn't know — /model then needs the explicit VAR=value form.
func modelEnvVarFor(worker string) string {
	switch worker {
	case "claude":
		return "ANTHROPIC_MODEL"
	case "gemini":
		return "GEMINI_MODEL"
	case "agy":
		return "AGY_MODEL"
	case "nebius":
		return "NEBIUS_MODEL"
	}
	return ""
}

func (s *utaShell) Model() string { return s.models[s.worker] }

func (s *utaShell) SetModel(spec string) error {
	if strings.Contains(spec, "=") {
		s.models[s.worker] = spec
		return nil
	}
	envVar := modelEnvVarFor(s.worker)
	// A provider can say for itself which variable selects its model and
	// which aliases it understands (nebius, every `kind: openai` provider).
	var selector provider.ModelSelector
	if s.app != nil && s.app.Registry != nil {
		if p, ok := s.app.Registry.Get(s.worker); ok {
			selector, _ = p.(provider.ModelSelector)
		}
	}
	if envVar == "" && selector != nil {
		envVar = selector.ModelEnvVar()
	}
	if envVar == "" {
		return fmt.Errorf("no known model env var for provider %q — use /model VAR=value (see docs/model-selection.md)", s.worker)
	}
	switch {
	case selector != nil:
		spec = selector.ResolveModel(spec)
	case s.worker == "nebius":
		spec = builtin.ResolveNebiusModel(spec)
	}
	s.models[s.worker] = envVar + "=" + spec
	return nil
}

func (s *utaShell) ClearModel() { delete(s.models, s.worker) }

func (s *utaShell) Tools() []string { return s.preApprove }

func (s *utaShell) SetTools(tools []string) { s.preApprove = tools }

func (s *utaShell) Workdir() string { return s.workdir }

func (s *utaShell) SetWorkdir(dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("not a directory: %s", abs)
	}
	s.workdir = abs
	return nil
}

func (s *utaShell) Status(w io.Writer) {
	session := "(none — next input starts a new run)"
	if s.sessionID != "" {
		session = shortID(s.sessionID)
	}
	modeName := "(none)"
	if s.mode != nil {
		modeName = s.mode.Name
	}
	model := "(provider default)"
	if m := s.models[s.worker]; m != "" {
		model = m
	}
	tools := "(none — the provider prompts per tool)"
	if len(s.preApprove) > 0 {
		tools = strings.Join(s.preApprove, ", ")
	}
	workdir := s.workdir
	if workdir == "" {
		workdir, _ = os.Getwd()
	}
	turn := "plan + fan-out + synthesis"
	if s.direct {
		turn = "direct (one worker with tools, continuing conversation)"
	}
	fmt.Fprintf(w, "worker:  %s\nsession: %s\nturns:   %s\nmodel:   %s\ntools:   %s\nmode:    %s\nworkdir: %s\n",
		s.worker, session, turn, model, tools, modeName, workdir)
	if s.app.InProject() {
		fmt.Fprintf(w, "project: %s (%s)\n", s.app.ProjectName, s.app.ProjectRoot)
	}
}

func (s *utaShell) Sessions(w io.Writer, limit int) error {
	rows, err := s.app.Store.ListSessions(limit, 0, "")
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tCREATED\tWORKER\tSTATUS\tGOAL")
	for _, row := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
			shortID(row.ID), row.CreatedAt.Format(time.RFC3339),
			row.Worker, row.Status, truncateLine(row.Goal, 60))
	}
	return tw.Flush()
}

func (s *utaShell) Agents(ctx context.Context, w io.Writer) error {
	detections := s.app.Registry.DetectAll(ctx)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  NAME\tAVAILABLE\tMODEL\tNOTES")
	for _, n := range s.app.Registry.Names() {
		marker := " "
		if n == s.worker {
			marker = "*"
		}
		model := "-"
		if m := s.models[n]; m != "" {
			if _, v, ok := strings.Cut(m, "="); ok {
				model = v
			}
		}
		det := detections[n]
		fmt.Fprintf(tw, "%s %s\t%v\t%s\t%s\n", marker, n, det.Available, model, det.Notes)
	}
	return tw.Flush()
}

func (s *utaShell) LocalExec(ctx context.Context, cmdline string) error {
	sh, flag := systemShell()
	c := exec.CommandContext(ctx, sh, flag, cmdline)
	c.Dir = s.workdir
	c.Stdout = s.out
	c.Stderr = s.errw
	return c.Run()
}

type availableCountBackend interface {
	AvailableProviderCount() int
}

func (s *utaShell) AvailableProviderCount() int { return s.availableCount }

func renderShellPlanPreview(out io.Writer, b shellBackend, goal string) {
	rawWorker := strings.TrimSpace(b.Worker())
	worker := rawWorker
	if worker == "" {
		worker = "(auto)"
	}
	model := strings.TrimSpace(b.Model())
	if model == "" {
		model = "provider default"
	}
	modeName := strings.TrimSpace(b.ModeName())
	if modeName == "" {
		modeName = profile.DefaultProfileName
	}
	availCount := 1
	if ac, ok := b.(availableCountBackend); ok && ac.AvailableProviderCount() > 0 {
		availCount = ac.AvailableProviderCount()
	}

	intent := ClassifyGoalIntent(goal, availCount)
	route := "director dag"
	reason := intent.Reason
	switch {
	case b.Direct():
		route = "direct turn (/direct on)"
		reason = "direct mode is enabled — single worker turn with tools, no planner"
	case intent.Direct && shouldAutoDirect(goal):
		route = "direct turn (auto)"
	}
	isolation := "in-place"
	if !b.Direct() && intent.AutoIsolate {
		isolation = "auto-worktree"
	}

	if rawWorker == "nebius" || (rawWorker == "" && b.HasAgent("nebius")) {
		dec := builtin.RouteNebiusGoal(goal)
		fmt.Fprintf(out, "plan (%s · nebius %s):\n  planner:   %s\n  worker:    %s\n  sentinel:  %s\n  mode:      %s\n  isolation: %s\n  reason:    %s\n",
			route, dec.Tier, dec.PlannerModel, dec.WorkerModel, dec.SentinelModel, modeName, isolation, dec.Reason)
		return
	}

	fmt.Fprintf(out, "plan (%s):\n  worker:    %s (%s)\n  mode:      %s\n  isolation: %s\n",
		route, worker, model, modeName, isolation)
	if !b.Direct() && !intent.Direct && intent.Heterogeneous {
		fmt.Fprintf(out, "  routing:   heterogeneous (%d providers available)\n", availCount)
	}
	fmt.Fprintf(out, "  reason:    %s\n", reason)
}

func (s *utaShell) Direct() bool      { return s.direct }
func (s *utaShell) SetDirect(on bool) { s.direct = on }

type planStudioBackend interface {
	PlanStudio() bool
	SetPlanStudio(on bool)
}

type grillBackend interface {
	Grill(ctx context.Context, out io.Writer, goal string) error
}

type planFileRunnerBackend interface {
	RunPlanFile(ctx context.Context, path string) error
}

func (s *utaShell) PlanStudio() bool      { return s.planStudio }
func (s *utaShell) SetPlanStudio(on bool) { s.planStudio = on }

func (s *utaShell) Grill(parent context.Context, out io.Writer, goal string) error {
	turnCtx, stop := turnSignalContext(parent)
	defer stop()
	if out == nil {
		out = s.out
	}
	env := append([]string(nil), s.app.ProjectSubtaskEnv()...)
	if s.mode != nil {
		env = engine.MergeProfileEnv(env, s.mode.Env)
	}
	if m := s.models[s.worker]; m != "" {
		env = append(env, m)
	}
	art, savedPath, err := RunShellGrillWithOptions(turnCtx, s.app, s.stdin, out, goal, GrillCLIOptions{
		Interview:    true,
		Worker:       s.worker,
		Workdir:      s.effectiveWorkdir(),
		MaxQuestions: engine.DefaultGrillQuestions,
		Timeout:      s.subtaskTimeout,
		Env:          env,
		ErrOut:       s.errw,
	})
	if err != nil {
		return err
	}
	if savedPath != "" {
		fmt.Fprintf(out, "  Saved plan artifact: %s (%d subtask(s))\n", savedPath, len(art.Subtasks))
		fmt.Fprintf(out, "  Immediate run:       /run %s  (or: uta run --plan-file %s)\n", savedPath, savedPath)
	}
	return nil
}

func (s *utaShell) RunPlanFile(parent context.Context, path string) error {
	art, err := engine.LoadPlanArtifact(strings.TrimSpace(path))
	if err != nil {
		return fmt.Errorf("load plan file %q: %w", path, err)
	}
	turnCtx, stop := turnSignalContext(parent)
	defer stop()
	ctx, cancel := context.WithCancel(turnCtx)
	defer cancel()

	bus := trajectory.NewBus()
	rdr := NewRenderer(s.errw, s.noColor)
	goal := engine.PlanArtifactToRunGoal(art)
	rdr.ShowGoal(goal, s.worker)
	renderDone := rdr.Subscribe(bus)

	recorder := trajectory.NewRecorder(s.app.Store)
	sup := engine.New(engine.Deps{
		Store:      s.app.Store,
		Blobs:      s.app.Blobs,
		Recorder:   recorder,
		Bus:        bus,
		Registry:   s.app.Registry,
		Usage:      s.app.Usage,
		Memory:     memory.NewFromEnv(s.app.Store.DB),
		Whiteboard: whiteboard.New(s.app.Store.DB),
		Hooks:      newHooksManager(s.app, s.effectiveWorkdir(), s.errw),
	})

	req := engine.RunRequest{
		Goal:            goal,
		WorkerName:      s.worker,
		MaxParallel:     s.maxParallel,
		MaxSubtasks:     s.maxSubtasks,
		SubtaskTimeout:  s.subtaskTimeout,
		RunTimeout:      s.runTimeout,
		PreApproveTools: append([]string(nil), s.preApprove...),
		Workdir:         s.workdir,
		PreSetSubtasks:  engine.CloneSubtaskSpecs(art.Subtasks),
		Env:             s.app.ProjectSubtaskEnv(),
		Isolation:       envIsolation(s.app),
	}
	preamble, perr := applyOrchestrationPreamble(ctx, orchestrationPreambleConfig{
		App:             s.app,
		Bus:             bus,
		Recorder:        recorder,
		Cancel:          cancel,
		Workdir:         s.effectiveWorkdir(),
		BudgetWallClock: s.runTimeout,
		Mode:            s.mode,
		ModePreloaded:   true,
		Surface:         principal.SurfaceShell,
		Stdin:           s.stdin,
		ErrOut:          s.errw,
	}, forRunRequest(&req))
	if perr != nil {
		bus.Shutdown()
		<-renderDone
		return perr
	}
	defer preamble.Close()
	if preamble.Hooks != nil {
		sup.Hooks = preamble.Hooks
	}
	if m := s.models[s.worker]; m != "" {
		req.Env = append(req.Env, m)
	}
	result, runErr := sup.Run(ctx, req)
	if result.SessionID != "" {
		s.sessionID = result.SessionID
		s.lastSession = result.SessionID
		if terr := state.TouchActiveSession(s.app.StateDir, result.SessionID); terr != nil {
			fmt.Fprintln(s.errw, "warn: update active thread:", terr)
		}
	}
	bus.Shutdown()
	<-renderDone
	if runErr != nil {
		return runErr
	}
	if result.FinalAnswer != "" {
		printWrapped(s.out, result.FinalAnswer)
	}
	fmt.Fprintf(s.errw, "\n[uta] session %s status=%s%s\n", shortID(result.SessionID), result.Status, sessionUsageSummary(s.app, result.SessionID, result.Subtasks))
	return nil
}

func (s *utaShell) resolveSteerSessionID() (string, error) {
	if s.app == nil || s.app.Store == nil {
		return "", errors.New("session store is not configured")
	}
	if strings.TrimSpace(s.sessionID) != "" {
		return s.app.Store.ResolveSessionID(strings.TrimSpace(s.sessionID))
	}
	if running, err := s.app.Store.ListSessions(1, 0, "running"); err == nil && len(running) > 0 {
		return running[0].ID, nil
	}
	if strings.TrimSpace(s.lastSession) != "" {
		return s.app.Store.ResolveSessionID(strings.TrimSpace(s.lastSession))
	}
	if idx, err := state.Load(s.app.StateDir); err == nil && idx != nil {
		if t := idx.Active(); t != nil && strings.TrimSpace(t.ActiveSessionID) != "" {
			if resolved, rerr := s.app.Store.ResolveSessionID(strings.TrimSpace(t.ActiveSessionID)); rerr == nil {
				return resolved, nil
			}
		}
	}
	if recent, err := s.app.Store.ListSessions(1, 0, ""); err == nil && len(recent) > 0 {
		return recent[0].ID, nil
	}
	return "", errors.New("no active or recent session found to steer")
}

func (s *utaShell) Steer(w io.Writer, note string, pause bool) error {
	targetID, err := s.resolveSteerSessionID()
	if err != nil {
		return err
	}
	wb := whiteboard.New(s.app.Store.DB)
	if pause {
		if err := engine.RequestPauseAfterWave(wb, targetID); err != nil {
			return err
		}
		fmt.Fprintf(w, "steer [%s]: pause requested after current wave (resume with: uta run --resume-session %s).\n",
			shortID(targetID), shortID(targetID))
		return nil
	}
	if err := engine.PostLiveSteerNote(wb, targetID, note); err != nil {
		return err
	}
	fmt.Fprintf(w, "steer [%s]: queued live guidance for upcoming waves & synthesis.\n", shortID(targetID))
	return nil
}

// shouldAutoDirect routes short conversational queries directly to the active
// worker instead of paying a 3-call planner+worker+synthesizer round-trip,
// while leaving multi-step engineering goals on the full AI Director path.
func shouldAutoDirect(goal string) bool {
	g := strings.TrimSpace(goal)
	if g == "" || strings.Contains(g, "\n") {
		return false
	}
	words := strings.Fields(g)
	if len(words) > 12 {
		return false
	}
	low := strings.ToLower(g)
	for _, kw := range []string{
		"refactor", "implement", "migrate", "audit", "parallel", "fanout",
		"fan-out", "subtask", "across ", "all ", "every ", "and then",
		"tests for", "architecture", "workflow", "orchestrate",
	} {
		if strings.Contains(low, kw) {
			return false
		}
	}
	return true
}

// ExecFanout runs one goal through the full planner even in direct mode.
func (s *utaShell) ExecFanout(parent context.Context, goal string) error {
	was := s.direct
	wasForce := s.forceFanout
	s.direct = false
	s.forceFanout = true
	defer func() {
		s.direct = was
		s.forceFanout = wasForce
	}()
	return s.execTurn(parent, s.worker, goal)
}

func (s *utaShell) ExecTurn(parent context.Context, goal string) error {
	return s.execTurn(parent, s.worker, goal)
}

func (s *utaShell) ExecTurnAs(parent context.Context, worker, goal string) error {
	detections := s.app.Registry.DetectAll(parent)
	available := availableProviders(s.app.Registry.Names(), detections)
	if !containsString(available, worker) {
		det := detections[worker]
		return fmt.Errorf("provider %q is not available: %s", worker, firstNonEmptyStr(det.Notes, "not detected"))
	}
	return s.execTurn(parent, worker, goal)
}

// execTurn runs one conversational turn. No attached session → a fresh
// orchestration run (planner → fan-out → synthesis); attached → resume,
// which carries the prior context. Either way the resulting session becomes
// the one the next turn continues.
func (s *utaShell) execTurn(parent context.Context, worker, goal string) error {
	turnCtx, stop := turnSignalContext(parent)
	defer stop()
	ctx, cancel := context.WithCancel(turnCtx)
	defer cancel()
	if f, ok := s.stdin.(*os.File); ok {
		restore := suppressEcho(f)
		defer restore()
	}

	shown := goal
	expanded, attached := expandFileRefs(goal, s.effectiveWorkdir())
	if len(attached) > 0 {
		fmt.Fprintf(s.errw, "[uta] attached: %s\n", strings.Join(attached, ", "))
		goal = expanded
	}
	if len(s.pendingContext) > 0 {
		goal = strings.Join(s.pendingContext, "\n\n") + "\n\n" + goal
		fmt.Fprintf(s.errw, "[uta] with %d image analysis attached\n", len(s.pendingContext))
		s.pendingContext = nil
	}

	bus := trajectory.NewBus()
	rdr := NewRenderer(s.errw, s.noColor)
	rdr.ShowGoal(shown, worker)

	autoDirect := s.sessionID == "" && !s.direct && !s.forceFanout && !s.planStudio && len(attached) == 0 && shouldAutoDirect(shown)
	if s.sessionID == "" {
		switch {
		case s.direct:
			fmt.Fprintln(s.errw, rdr.dim("  [uta] route: direct turn (/direct on — use /fanout <goal> to orchestrate)"))
		case autoDirect:
			fmt.Fprintln(s.errw, rdr.dim("  [uta] route: direct turn (auto — use /fanout <goal> to orchestrate)"))
		case s.forceFanout:
			fmt.Fprintln(s.errw, rdr.dim("  [uta] route: director dag (/fanout override)"))
		default:
			fmt.Fprintln(s.errw, rdr.dim("  [uta] route: director dag (use /direct on for single-worker chat)"))
		}
	}

	renderDone := rdr.Subscribe(bus)

	recorder := trajectory.NewRecorder(s.app.Store)
	sup := engine.New(engine.Deps{
		Store:      s.app.Store,
		Blobs:      s.app.Blobs,
		Recorder:   recorder,
		Bus:        bus,
		Registry:   s.app.Registry,
		Usage:      s.app.Usage,
		Memory:     memory.NewFromEnv(s.app.Store.DB),
		Whiteboard: whiteboard.New(s.app.Store.DB),
		Hooks:      newHooksManager(s.app, s.effectiveWorkdir(), s.errw),
	})

	env := s.app.ProjectSubtaskEnv()
	// The /model pin is appended after profile env merging (below) so an
	// explicit shell-side pin wins over a mode's env on duplicate keys.
	var modelEnv []string
	if m := s.models[worker]; m != "" {
		modelEnv = []string{m}
	}

	preambleCfg := orchestrationPreambleConfig{
		App:             s.app,
		Bus:             bus,
		Recorder:        recorder,
		Cancel:          cancel,
		Workdir:         s.effectiveWorkdir(),
		BudgetWallClock: s.runTimeout,
		Mode:            s.mode,
		ModePreloaded:   true,
		Surface:         principal.SurfaceShell,
		Stdin:           s.stdin,
		ErrOut:          s.errw,
	}

	var result engine.RunResult
	var err error
	if s.sessionID == "" {
		req := engine.RunRequest{
			Goal:            goal,
			WorkerName:      worker,
			MaxParallel:     s.maxParallel,
			MaxSubtasks:     s.maxSubtasks,
			SubtaskTimeout:  s.subtaskTimeout,
			RunTimeout:      s.runTimeout,
			PreApproveTools: append([]string(nil), s.preApprove...),
			Workdir:         s.workdir,
			Env:             env,
		}
		if s.direct || autoDirect {
			applyDirectMode(&req)
		} else {
			// Orchestrated goals (/fanout) follow $UTA_ISOLATION. A direct
			// conversation stays in the working directory: its later turns
			// resume the worker's session there.
			req.Isolation = envIsolation(s.app)
			if s.planStudio {
				detections := s.app.Registry.DetectAll(ctx)
				avail := availableProviders(s.app.Registry.Names(), detections)
				req.ApprovePlan = func(ctx context.Context, p engine.Plan) (engine.Plan, error) {
					return runPlanStudio(ctx, s.stdin, s.errw, worker, avail, p)
				}
			}
		}
		preamble, perr := applyOrchestrationPreamble(ctx, preambleCfg, forRunRequest(&req))
		if perr != nil {
			bus.Shutdown()
			<-renderDone
			return perr
		}
		defer preamble.Close()
		if preamble.Hooks != nil {
			sup.Hooks = preamble.Hooks
		}
		req.Env = append(req.Env, modelEnv...)
		result, err = sup.Run(ctx, req)
	} else {
		req := engine.ResumeRequest{
			PriorSessionID:  s.sessionID,
			Goal:            goal,
			WorkerName:      worker,
			SubtaskTimeout:  s.subtaskTimeout,
			RunTimeout:      s.runTimeout,
			PreApproveTools: append([]string(nil), s.preApprove...),
			Workdir:         s.workdir,
			Env:             env,
		}
		preamble, perr := applyOrchestrationPreamble(ctx, preambleCfg, forResumeRequest(&req))
		if perr != nil {
			bus.Shutdown()
			<-renderDone
			return perr
		}
		defer preamble.Close()
		if preamble.Hooks != nil {
			sup.Hooks = preamble.Hooks
		}
		req.Env = append(req.Env, modelEnv...)
		result, err = sup.Resume(ctx, req)
	}

	if result.SessionID != "" {
		s.sessionID = result.SessionID
		s.lastSession = result.SessionID
		if terr := state.TouchActiveSession(s.app.StateDir, result.SessionID); terr != nil {
			fmt.Fprintln(s.errw, "warn: update active thread:", terr)
		}
	}

	bus.Shutdown()
	<-renderDone

	if err != nil {
		// Ctrl-C cancels the turn, not the shell: stay attached so the next
		// input resumes the partially-run session.
		if errors.Is(err, context.Canceled) && parent.Err() == nil {
			fmt.Fprintln(s.errw, "turn cancelled.")
			if result.SessionID != "" {
				fmt.Fprintf(s.errw, "still attached to %s — next input resumes it, /new starts fresh.\n", shortID(result.SessionID))
			}
			return nil
		}
		return err
	}
	if result.FinalAnswer != "" {
		printWrapped(s.out, result.FinalAnswer)
	}
	fmt.Fprintf(s.errw, "\n[uta] session %s status=%s%s\n", shortID(result.SessionID), result.Status, sessionUsageSummary(s.app, result.SessionID, result.Subtasks))
	for _, line := range modelFooterLines(s.app, result.SessionID) {
		fmt.Fprintln(s.errw, line)
	}
	return nil
}

// RunMissionFile interprets a .steer program from inside the shell. The
// mission gets the shell's default worker, workdir, and mode env, but is
// its own session — the attached conversation is not consumed.
func (s *utaShell) RunMissionFile(parent context.Context, path string, checkOnly bool) error {
	prog, warnings, src, ok := loadSteerProgram(path, s.errw)
	if !ok {
		return errors.New("program did not compile (fix the diagnostics above)")
	}
	policy, pds := resolveMissionPolicy(s.app, prog, src, s.errw)
	if len(pds) > 0 {
		for _, d := range pds {
			fmt.Fprintln(s.errw, d.Render())
		}
		return errors.New("program did not compile (fix the diagnostics above)")
	}
	if checkOnly {
		suffix := ""
		if warnings > 0 {
			suffix = fmt.Sprintf(", %d warning(s)", warnings)
		}
		fmt.Fprintf(s.out, "ok: mission %q — %d agent fn(s), %d call(s), budget %s%s\n",
			prog.Mission.Name, len(prog.Agents), len(prog.Mission.Calls()), formatBudget(prog.Mission.Budget), suffix)
		return nil
	}

	turnCtx, stop := turnSignalContext(parent)
	defer stop()
	ctx, cancel := context.WithCancel(turnCtx)
	defer cancel()

	detections := s.app.Registry.DetectAll(ctx)
	available := availableProviders(s.app.Registry.Names(), detections)

	bus := trajectory.NewBus()
	rdr := NewRenderer(s.errw, s.noColor)
	rdr.ShowGoal("mission "+prog.Mission.Name, s.worker)
	renderDone := rdr.Subscribe(bus)

	recorder := trajectory.NewRecorder(s.app.Store)
	req := engine.MissionRequest{
		Program:       prog,
		SourceFile:    filepath.Base(path),
		DefaultWorker: s.worker,
		Available:     available,
		Workdir:       s.workdir,
		Env:           s.app.ProjectSubtaskEnv(),
		Policy:        policy,
		HITLStateDir:  s.app.StateDir,
	}

	var budgetWallClock time.Duration
	if prog.Mission.Budget != nil && prog.Mission.Budget.Deadline > 0 {
		budgetWallClock = prog.Mission.Budget.Deadline
	}
	preamble, perr := applyOrchestrationPreamble(ctx, orchestrationPreambleConfig{
		App:             s.app,
		Bus:             bus,
		Recorder:        recorder,
		Cancel:          cancel,
		Workdir:         s.effectiveWorkdir(),
		BudgetWallClock: budgetWallClock,
		Mode:            s.mode,
		ModePreloaded:   true,
		Surface:         principal.SurfaceShell,
		PreApprove:      s.preApprove,
		Stdin:           s.stdin,
		ErrOut:          s.errw,
	}, forMissionRequest(&req))
	if perr != nil {
		bus.Shutdown()
		<-renderDone
		return perr
	}
	defer preamble.Close()

	sup := engine.New(engine.Deps{
		Store:      s.app.Store,
		Blobs:      s.app.Blobs,
		Recorder:   recorder,
		Bus:        bus,
		Registry:   s.app.Registry,
		Usage:      s.app.Usage,
		Memory:     memory.NewFromEnv(s.app.Store.DB),
		Whiteboard: whiteboard.New(s.app.Store.DB),
	})

	res, err := sup.RunMission(ctx, req)

	bus.Shutdown()
	<-renderDone

	if err != nil {
		if errors.Is(err, engine.ErrMissionSuspended) {
			fmt.Fprintf(s.errw, "mission suspended awaiting a human signature (session %s)\n", shortID(res.SessionID))
			fmt.Fprintf(s.errw, "  approve: uta hitl approve %s\n", res.SessionID)
			fmt.Fprintf(s.errw, "  resume:  uta mission run %s --resume-session %s\n", path, res.SessionID)
			return nil
		}
		if errors.Is(err, context.Canceled) && parent.Err() == nil {
			fmt.Fprintln(s.errw, "mission cancelled.")
			if res.SessionID != "" {
				fmt.Fprintf(s.errw, "session: %s\n", shortID(res.SessionID))
			}
			return nil
		}
		return err
	}
	if res.FinalAnswer != "" {
		fmt.Fprintln(s.out, res.FinalAnswer)
	}
	fmt.Fprintf(s.errw, "\n[uta] mission %s session %s status=%s calls=%d%s\n",
		prog.Mission.Name, shortID(res.SessionID), res.Status, len(res.Subtasks), usageSummary(res.Subtasks))
	return nil
}

func warnMCPProbes(w io.Writer, probes []engine.MCPProbeResult) {
	for _, p := range probes {
		if diag := engine.FormatMCPProbeError(p); diag != "" {
			fmt.Fprintln(w, "warn:", diag)
		}
	}
}

// turnSignalContext catches SIGINT/SIGTERM for the duration of one turn so
// Ctrl-C cancels the in-flight run instead of killing the shell. The stop
// function uninstalls the handler, restoring default signal behavior at the
// prompt (where Ctrl-C exiting the process is the predictable outcome).
func turnSignalContext(parent context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-ctx.Done():
		case <-ch:
			cancel()
		}
	}()
	return ctx, func() {
		signal.Stop(ch)
		cancel()
		<-done
	}
}
