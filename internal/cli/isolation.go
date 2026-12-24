package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/workspace"
)

// isolationFlags are the workspace-isolation flags shared by the commands
// that fan work out to several workers.
type isolationFlags struct {
	isolate     bool
	autoIsolate bool
	onConflict  string
	setup       []string
	keep        string
}

func (f *isolationFlags) register(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&f.isolate, "isolate", false, "give every subtask its own git worktree of the working directory and merge its changes back when it succeeds (also: defaults.isolation in uta.yaml, UTA_ISOLATION=worktree|auto)")
	cmd.Flags().BoolVar(&f.autoIsolate, "auto-isolate", false, "automatically isolate parallel multi-subtask waves in git worktrees while running 1-subtask goals in-place")
	cmd.Flags().StringVar(&f.onConflict, "on-conflict", "", "how to reconcile overlapping parallel edits: retry (default), referee (AI Merge Referee + gate), or fail")
	cmd.Flags().StringArrayVar(&f.setup, "isolate-setup", nil, "shell command run in each fresh workspace before its worker starts, e.g. to install dependencies (repeatable; sees $UTA_MAIN_WORKDIR)")
	cmd.Flags().StringVar(&f.keep, "keep-workspaces", "", "which workspaces stay on disk after their subtask: on_failure (default), never, always")
}

// resolve builds the engine's isolation settings. Priority, lowest first:
// the workflow file, $UTA_ISOLATION (mode only, when the file sets none),
// the flags.
func (f *isolationFlags) resolve(cmd *cobra.Command, app *App, wf *config.WorkflowIsolation) engine.Isolation {
	iso := engine.Isolation{BaseDir: workspacesDir(app)}
	if wf != nil {
		iso.Mode = wf.Mode
		iso.Setup = wf.Setup
		iso.Include = wf.Include
		iso.Exclude = wf.Exclude
		iso.OnConflict = wf.OnConflict
		iso.ConflictRetries = wf.ConflictRetries
		iso.Keep = wf.Keep
	}
	if iso.Mode == "" {
		iso.Mode = isolationModeFromEnv(os.Getenv("UTA_ISOLATION"))
	}
	if cmd.Flags().Changed("auto-isolate") && f.autoIsolate {
		iso.Mode = engine.IsolationAuto
	}
	if cmd.Flags().Changed("isolate") {
		iso.Mode = engine.IsolationNone
		if f.isolate {
			iso.Mode = engine.IsolationWorktree
		}
	}
	if f.onConflict != "" {
		iso.OnConflict = f.onConflict
	}
	if len(f.setup) > 0 {
		iso.Setup = f.setup
	}
	if f.keep != "" {
		iso.Keep = f.keep
	}
	return iso
}

// envIsolation is the isolation setting for entry points without flags of
// their own (the shell, the MCP server): $UTA_ISOLATION decides.
func envIsolation(app *App) engine.Isolation {
	return engine.Isolation{BaseDir: workspacesDir(app), Mode: isolationModeFromEnv(os.Getenv("UTA_ISOLATION"))}
}

// isolationModeFromEnv reads $UTA_ISOLATION: a mode name, or an on/off word.
func isolationModeFromEnv(v string) string {
	switch v = strings.ToLower(strings.TrimSpace(v)); v {
	case "1", "true", "on", "yes":
		return engine.IsolationWorktree
	case "0", "false", "off", "no":
		return engine.IsolationNone
	default:
		return v
	}
}

// workspacesDir is where isolated workspaces live: in the global home, so
// they are never inside the project they copy.
func workspacesDir(app *App) string {
	return filepath.Join(app.GlobalHome, "workspaces")
}

func newWorkspacesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "workspaces",
		Aliases: []string{"workspace", "ws"},
		Short:   "list or remove the isolated workspaces that runs left on disk",
		Long: `With --isolate (or defaults.isolation: worktree in uta.yaml) every subtask
works in its own git worktree, and only a subtask that succeeds has its
changes merged into your working directory. The workspace of a subtask that
failed is kept so its work is not lost; this command lists those and removes
them.

Workspaces live under ~/.uta/workspaces/<session>/<subtask>.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return listWorkspaces(cmd)
		},
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "list the workspaces on disk",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return listWorkspaces(cmd)
		},
	})

	var force, caches bool
	clean := &cobra.Command{
		Use:   "clean [session]",
		Short: "remove workspaces (all of them, or one session's)",
		Long: `Removes kept workspaces and unregisters their git worktrees. Workspaces of a
uta run that is still going are skipped unless --force is given. With
--caches the snapshot caches uta keeps for directories that are not git
repositories are removed too; the next isolated run rebuilds them.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()
			base := workspacesDir(app)
			infos, err := workspace.List(base)
			if err != nil {
				return err
			}
			session := ""
			if len(args) == 1 {
				session = strings.TrimSpace(args[0])
			}
			out := cmd.OutOrStdout()
			removed, skipped := 0, 0
			var failures []string
			for _, info := range infos {
				if session != "" && !strings.HasPrefix(session, info.RunID) && !strings.HasPrefix(info.RunID, session) {
					continue
				}
				if info.InUse() && !force {
					fmt.Fprintf(out, "skipped %s/%s: its run is still going (pid %d); --force removes it anyway\n", info.RunID, info.Name, info.PID)
					skipped++
					continue
				}
				if rerr := workspace.Remove(cmd.Context(), base, info); rerr != nil {
					failures = append(failures, fmt.Sprintf("%s/%s: %v", info.RunID, info.Name, rerr))
					continue
				}
				fmt.Fprintf(out, "removed %s/%s\n", info.RunID, info.Name)
				removed++
			}
			if caches {
				if cerr := workspace.RemoveShadows(base); cerr != nil {
					failures = append(failures, "snapshot caches: "+cerr.Error())
				} else {
					fmt.Fprintln(out, "removed snapshot caches")
				}
			}
			fmt.Fprintf(out, "%d workspace(s) removed", removed)
			if skipped > 0 {
				fmt.Fprintf(out, ", %d skipped", skipped)
			}
			fmt.Fprintln(out)
			if len(failures) > 0 {
				return errors.New("could not remove: " + strings.Join(failures, "; "))
			}
			return nil
		},
	}
	clean.Flags().BoolVar(&force, "force", false, "also remove workspaces of runs that are still going")
	clean.Flags().BoolVar(&caches, "caches", false, "also remove the snapshot caches of non-git directories")
	cmd.AddCommand(clean)
	return cmd
}

func listWorkspaces(cmd *cobra.Command) error {
	app, err := newApp(cmd.Context())
	if err != nil {
		return err
	}
	defer app.Close()
	infos, err := workspace.List(workspacesDir(app))
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if len(infos) == 0 {
		fmt.Fprintln(out, "no workspaces on disk")
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "SESSION\tSUBTASK\tAGE\tSTATE\tPROJECT\tDIRECTORY")
	for _, info := range infos {
		state := "kept"
		if info.InUse() {
			state = "in use"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			info.RunID, info.Name, shortAge(time.Since(info.Created)), state, info.Root, info.Dir)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintln(out, "\nremove them with: uta workspaces clean [session]")
	return nil
}

// shortAge renders a duration as one coarse unit.
func shortAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}
