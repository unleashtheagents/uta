package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/sandbox"
)

func newSandboxCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "sandbox",
		Short: "what the commands agents run can touch (.uta/sandbox.yaml)",
		Long: `The sandbox confines what a model can do through the tools uta executes
itself.

  - A command (run_command, a verify command, a workflow gate) runs inside
    an OS sandbox: Seatbelt on macOS, bubblewrap on Linux. It can write only
    the working directory, $TMPDIR and uta's sandbox cache; files that hold
    credentials are hidden; the network reaches this machine only.
  - The file tools (read_file, write_file, ...) follow the same path rules.
  - Variables whose names look like secrets are not passed on.

Rules are layered: uta's built-in ones, then ~/.uta/sandbox.yaml, then
<workdir>/.uta/sandbox.yaml. The deeper path decides; on the same path the
file read later decides, and within one file a deny.

  uta sandbox show                 what applies here, and whether it holds
  uta sandbox why <path>...        which rule decides about a path
  uta sandbox exec -- go test ./...   run a command the way an agent's would run
  uta sandbox init                 write a commented .uta/sandbox.yaml

Turn it off for one invocation with --sandbox off (or UTA_SANDBOX=off);
--sandbox require refuses to run a command that cannot be confined.

A provider that is a CLI of its own runs its own tools, so the whole CLI is
run in the sandbox where the rules have a section for it (claude and agy on
macOS). --provider shows, explains and tries what applies to one.`,
	}
	cmd.AddCommand(newSandboxShowCmd(), newSandboxWhyCmd(), newSandboxExecCmd(), newSandboxInitCmd(), newSandboxBridgeCmd())
	return cmd
}

func newSandboxShowCmd() *cobra.Command {
	var workdir, providerName string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "show",
		Short: "show the effective rules for a directory and test that the sandbox holds",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()
			st, err := app.Sandbox.StatusFor(providerName, workdir, nil)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(st)
			}
			if providerName != "" {
				fmt.Fprintf(out, "provider:  %s (its CLI, and what the CLI starts)\n", providerName)
				if st.NoRules {
					if st.Mode == sandbox.ModeRequire {
						fmt.Fprintf(out, "sandbox:   REQUIRED BUT NOT AVAILABLE — the provider is refused: %s\n", st.Reason)
					} else {
						fmt.Fprintf(out, "sandbox:   NOT CONFINED — %s\n           (the CLI runs as it did before the sandbox existed)\n", st.Reason)
					}
					fmt.Fprintf(out, "mode:      %s\n", st.Mode)
					return nil
				}
			}
			switch {
			case st.Mode == sandbox.ModeOff:
				fmt.Fprintln(out, "sandbox:   off — commands run unconfined, with uta's own environment")
			case st.Confined:
				fmt.Fprintf(out, "sandbox:   on (%s) — a test command was confined\n", st.Backend)
			case st.Mode == sandbox.ModeRequire:
				fmt.Fprintf(out, "sandbox:   REQUIRED BUT NOT AVAILABLE — commands are refused: %s\n", st.Reason)
			default:
				fmt.Fprintf(out, "sandbox:   NOT CONFINED — %s\n           (file tools still follow the rules; the environment is still filtered)\n", st.Reason)
			}
			if st.Cause != "" {
				fmt.Fprintf(out, "why:       %s\n", st.Cause)
			}
			if st.Fix != "" {
				fmt.Fprintf(out, "to fix:    %s\n", strings.ReplaceAll(st.Fix, "\n", "\n           "))
			}
			fmt.Fprintf(out, "mode:      %s\n", st.Mode)
			fmt.Fprintf(out, "network:   %s\n", networkText(st.Network, st.Hosts))
			fmt.Fprintf(out, "checks:    %s\n", map[bool]string{true: "verify commands and workflow gates run in the sandbox", false: "verify commands and workflow gates run unconfined"}[st.Checks])
			fmt.Fprintf(out, "workdir:   %s\n", st.Workdir)
			fmt.Fprintf(out, "rules:     %s\n", strings.Join(st.Sources, ", "))
			list := func(title string, items []string) {
				fmt.Fprintf(out, "\n%s\n", title)
				if len(items) == 0 {
					fmt.Fprintln(out, "  (none)")
				}
				for _, item := range items {
					fmt.Fprintf(out, "  %s\n", item)
				}
			}
			list("a command may write:", st.Writable)
			list("read-only inside those:", st.ReadOnly)
			list("hidden (only what exists on this machine is listed):", st.Hidden)
			if len(st.Unprotected) > 0 {
				list("NOT protected here, because they do not exist yet and a command could create them:", st.Unprotected)
			}
			if len(st.Secrets.Files) > 0 {
				title := "files here that look like secrets, and that a model can read:"
				if st.Secrets.Partial {
					title = "files here that look like secrets, and that a model can read (the search stopped early; there may be more):"
				}
				list(title, st.Secrets.Files)
				fmt.Fprintf(out, "  what a model reads goes to its provider. Hide a file with deny_read, or accept it\n  with read, in %s\n", filepath.Join(".uta", sandbox.FileName))
			}
			list("variables of this shell a command does not get:", st.EnvDropped)
			var set []string
			for name, value := range st.EnvSet {
				set = append(set, name+"="+value)
			}
			sort.Strings(set)
			list("variables a command gets a value for:", set)
			return nil
		},
	}
	cmd.Flags().StringVar(&workdir, "workdir", "", "directory to show the rules for (default: the current directory)")
	cmd.Flags().StringVar(&providerName, "provider", "", "show what applies to this provider's CLI instead of to a command")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print as JSON")
	return cmd
}

func newSandboxWhyCmd() *cobra.Command {
	var workdir, providerName string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "why <path>...",
		Short: "say whether a command may read and write a path, and which rule decides",
		Long: `Says for each path whether a command, and the file tools, may read it and
write it, and names the rule that decides and the file it is written in.

A path that is not absolute is taken from the working directory, as in a
rules file. Symbolic links are resolved first, because that is the path the
rules are applied to.

  uta sandbox why .git/hooks/pre-commit ~/.ssh/id_ed25519 /tmp/build.log

Use it when a command fails in the sandbox and the error names a file, or
before writing a rule, to see what already covers a path.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()
			list, err := app.Sandbox.ExplainFor(providerName, workdir, nil, args...)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(list)
			}
			if st, err := app.Sandbox.Status(workdir, nil); err == nil && st.Mode == sandbox.ModeOff {
				fmt.Fprintln(out, "The sandbox is off, so nothing below is enforced. This is what the rules say.")
				fmt.Fprintln(out)
			}
			for i, e := range list {
				if i > 0 {
					fmt.Fprintln(out)
				}
				fmt.Fprintln(out, e.Resolved)
				if e.Path != e.Resolved {
					fmt.Fprintf(out, "  asked as  %s\n", e.Path)
				}
				fmt.Fprintf(out, "  read      %s\n", verdictText(e.Read, false))
				fmt.Fprintf(out, "  write     %s\n", verdictText(e.Write, true))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&workdir, "workdir", "", "directory whose rules apply (default: the current directory)")
	cmd.Flags().StringVar(&providerName, "provider", "", "answer for this provider's CLI instead of for a command")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print as JSON")
	return cmd
}

// verdictText says in one line what the rules decide and why.
func verdictText(v sandbox.Verdict, write bool) string {
	switch {
	case v.Rule == nil && !write:
		return "yes  no rule hides it"
	case v.Rule == nil:
		return "no   no rule allows writing here"
	case v.Allowed:
		return "yes  " + v.Rule.String()
	case write && v.Rule.Kind == "deny_read":
		return "no   hidden by " + v.Rule.String()
	}
	return "no   " + v.Rule.String()
}

func networkText(n sandbox.Network, hosts []string) string {
	switch n {
	case sandbox.NetworkNone:
		return "none"
	case sandbox.NetworkFull:
		return "full"
	case sandbox.NetworkHosts:
		if len(hosts) == 0 {
			return "hosts (this machine only: no host is listed under hosts:)"
		}
		return "hosts (this machine, and through uta's proxy: " + strings.Join(hosts, ", ") + ")"
	}
	return "local (this machine only)"
}

// newSandboxBridgeCmd is what uta starts a command through, inside the
// sandbox, when the command has "network: hosts" and the sandbox a network
// of its own. It is not for people, and it must not open uta's database:
// inside the sandbox uta's home cannot be seen.
func newSandboxBridgeCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "bridge <port> <socket> -- <command> [args...]",
		Short:              "run a command behind a bridge to uta's proxy (started by uta, inside the sandbox)",
		Hidden:             true,
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if code := sandbox.Bridge(args, cmd.ErrOrStderr()); code != 0 {
				return &exitError{code: code}
			}
			return nil
		},
	}
}

func newSandboxExecCmd() *cobra.Command {
	var workdir, providerName string
	cmd := &cobra.Command{
		Use:   "exec [flags] -- <command> [args...]",
		Short: "run a command the way an agent's command would run",
		Long: `Runs a command inside the sandbox, with the rules of the working directory,
and exits with its exit code. Use it to see what a build or a test suite
does when an agent runs it: what it cannot write, which variable it misses.

One argument is run through the shell:  uta sandbox exec -- 'go test ./... | tail'

When the command fails and the sandbox may be why, a note after its output
says so, with the file and the rule where the output names one.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()
			var c *sandbox.Command
			switch {
			case providerName != "" && len(args) == 1:
				c, err = app.Sandbox.Provider(cmd.Context(), providerName, workdir, nil, "/bin/sh", "-c", args[0])
			case providerName != "":
				c, err = app.Sandbox.Provider(cmd.Context(), providerName, workdir, nil, args...)
			case len(args) == 1:
				c, err = app.Sandbox.Shell(cmd.Context(), workdir, nil, args[0])
			default:
				c, err = app.Sandbox.Command(cmd.Context(), workdir, nil, args...)
			}
			if err != nil {
				return err
			}
			defer c.Release()
			// The end of the output is kept, so that a command the sandbox
			// stopped gets the note an agent would get: which file, which rule.
			tail := &tailBuffer{max: 64 << 10}
			c.Stdin = cmd.InOrStdin()
			c.Stdout = io.MultiWriter(cmd.OutOrStdout(), tail)
			c.Stderr = io.MultiWriter(cmd.ErrOrStderr(), tail)
			runErr := c.Run()
			if runErr != nil {
				if hint := c.Hint(tail.String()); hint != "" {
					fmt.Fprintf(cmd.ErrOrStderr(), "\n%s\n", hint)
				}
			}
			var ee *exec.ExitError
			if errors.As(runErr, &ee) {
				return &exitError{code: ee.ExitCode()}
			}
			return runErr
		},
	}
	cmd.Flags().StringVar(&workdir, "workdir", "", "directory to run in (default: the current directory)")
	cmd.Flags().StringVar(&providerName, "provider", "", "run the command the way this provider's CLI is run")
	return cmd
}

// tailBuffer keeps the last max bytes written to it. The output and the
// error output of a command are copied to it from two goroutines.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

func newSandboxInitCmd() *cobra.Command {
	var global, force bool
	cmd := &cobra.Command{
		Use:   "init",
		Short: "write a commented rules file (.uta/sandbox.yaml, or ~/.uta/sandbox.yaml with --global)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			var target string
			if global {
				home, err := paths.Home()
				if err != nil {
					return err
				}
				target = sandbox.UserFile(home)
			} else {
				cwd, err := os.Getwd()
				if err != nil {
					return err
				}
				target = sandbox.ProjectFile(cwd)
			}
			if _, err := os.Stat(target); err == nil && !force {
				return fmt.Errorf("%s exists (pass --force to overwrite)", target)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(target, []byte(sandbox.Template), 0o644); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "wrote %s\n", target)
			return nil
		},
	}
	cmd.Flags().BoolVar(&global, "global", false, "write the user-wide file instead of the project's")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite an existing file")
	return cmd
}
