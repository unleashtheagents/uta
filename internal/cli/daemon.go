package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/daemon"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/store"
)

// daemonSpawnBackgroundFn starts the background daemon process when
// `uta daemon start` is invoked without `--foreground`. Overridable in tests.
var daemonSpawnBackgroundFn = spawnDaemonBackground

// newDaemonCmd builds `uta daemon` and its start/status/ps/spawn/stop/shutdown
// subcommands. Accepts zero arguments (for root.go registration) or an
// injected *App (for callers and tests).
func newDaemonCmd(apps ...*App) *cobra.Command {
	var injected *App
	if len(apps) > 0 {
		injected = apps[0]
	}

	resolveApp := func(cmd *cobra.Command) (*App, func(), error) {
		if injected != nil {
			return injected, func() {}, nil
		}
		app, err := newApp(cmd.Context())
		if err != nil {
			return nil, nil, err
		}
		return app, app.Close, nil
	}

	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "manage the detached crash-proof uta background daemon and session hosts",
		Long: `Run and control the local uta background daemon that hosts detached,
ring-buffered process sessions. Child sessions survive CLI disconnects and can
be observed simultaneously from 'uta attach <host-id>' and the Web UI while
every spawn, attach, detach, secret-redacted keystroke, and exit is sealed into
uta's compliance ledger.`,
		Example: `  # start the local daemon in the background (or --foreground)
  uta daemon start
  uta daemon start --foreground

  # check daemon health and list hosted sessions
  uta daemon status --json
  uta daemon ps

  # launch a detached command and attach to its live stream
  uta daemon spawn --name build -- make test
  uta attach <host-id>

  # stop a single host, all hosts, or shut down the daemon cleanly
  uta daemon stop <host-id>
  uta daemon stop --all
  uta daemon shutdown`,
	}

	cmd.AddCommand(
		newDaemonStartCmd(resolveApp),
		newDaemonStatusCmd(resolveApp),
		newDaemonPSCmd(resolveApp),
		newDaemonSpawnCmd(resolveApp),
		newDaemonStopCmd(resolveApp),
		newDaemonShutdownCmd(resolveApp),
	)
	return cmd
}

type appResolver func(cmd *cobra.Command) (*App, func(), error)

func newDaemonStartCmd(resolveApp appResolver) *cobra.Command {
	var (
		foreground   bool
		noSleepGuard bool
		bufferSize   int
		asJSON       bool
	)
	cmd := &cobra.Command{
		Use:   "start",
		Short: "start the local uta control daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			app, cleanup, err := resolveApp(cmd)
			if err != nil {
				return err
			}
			defer cleanup()

			ctx, cancel := signalContext(cmd.Context())
			defer cancel()

			if foreground {
				return runDaemonForeground(ctx, cmd, app, daemonForegroundOpts{
					DisableSleepGuard: noSleepGuard,
					BufferSize:        bufferSize,
					AsJSON:            asJSON,
				})
			}

			// If a live daemon is already serving this stateDir, report it cleanly.
			if c, derr := daemon.Dial(app.StateDir); derr == nil {
				st, serr := c.Status(ctx)
				_ = c.Close()
				if serr == nil && st != nil && st.Running {
					return printDaemonStatus(cmd.OutOrStdout(), st, asJSON)
				}
			}

			if err := daemonSpawnBackgroundFn(app, noSleepGuard, bufferSize); err != nil {
				return fmt.Errorf("start background daemon: %w", err)
			}

			// Wait briefly for the detached daemon to bind and write its token.
			deadline := time.Now().Add(5 * time.Second)
			var lastErr error
			for time.Now().Before(deadline) {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if c, derr := daemon.Dial(app.StateDir); derr == nil {
					pingCtx, pingCancel := context.WithTimeout(ctx, 500*time.Millisecond)
					st, serr := c.Status(pingCtx)
					pingCancel()
					_ = c.Close()
					if serr == nil && st != nil && st.Running {
						return printDaemonStatus(cmd.OutOrStdout(), st, asJSON)
					}
					lastErr = serr
				} else {
					lastErr = derr
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(35 * time.Millisecond):
				}
			}
			return fmt.Errorf("daemon did not become ready within 5s: %w", lastErr)
		},
	}
	cmd.Flags().BoolVar(&foreground, "foreground", false, "run the daemon in the foreground instead of detaching")
	cmd.Flags().BoolVar(&noSleepGuard, "no-sleep-guard", false, "disable the macOS caffeinate idle-sleep guard")
	cmd.Flags().IntVar(&bufferSize, "buffer-size", 0, "default ring buffer size in bytes per host (default 262144)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit status as JSON")
	return cmd
}

type daemonForegroundOpts struct {
	DisableSleepGuard bool
	BufferSize        int
	AsJSON            bool
}

func runDaemonForeground(ctx context.Context, cmd *cobra.Command, app *App, opts daemonForegroundOpts) error {
	auditHook := buildDaemonLedgerAuditHook(app.Store, cmd.ErrOrStderr())
	srv, err := daemon.NewServer(daemon.Config{
		StateDir:          app.StateDir,
		DefaultBufferSize: opts.BufferSize,
		DisableSleepGuard: opts.DisableSleepGuard,
		AuditHook:         auditHook,
	})
	if err != nil {
		return err
	}
	if err := srv.Start(ctx); err != nil {
		return err
	}

	st := srv.Status()
	if err := printDaemonStatus(cmd.OutOrStdout(), &st, opts.AsJSON); err != nil {
		_ = srv.Close()
		return err
	}

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutCtx)
	case <-srv.Wait():
		return nil
	}
}

func spawnDaemonBackground(app *App, noSleepGuard bool, bufferSize int) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable path: %w", err)
	}

	args := []string{"daemon", "start", "--foreground"}
	if noSleepGuard {
		args = append(args, "--no-sleep-guard")
	}
	if bufferSize > 0 {
		args = append(args, "--buffer-size", strconv.Itoa(bufferSize))
	}

	logPath := daemon.LogPath(app.StateDir)
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return fmt.Errorf("create daemon log dir: %w", err)
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open daemon log %s: %w", logPath, err)
	}
	defer logFile.Close()

	proc := exec.Command(exe, args...)
	proc.Stdout = logFile
	proc.Stderr = logFile
	proc.Stdin = nil
	if app.ProjectRoot != "" {
		proc.Dir = app.ProjectRoot
	} else {
		proc.Env = append(os.Environ(), "UTA_HOME="+app.StateDir)
	}
	daemon.PrepareDetachedProcess(proc)

	if err := proc.Start(); err != nil {
		return err
	}
	// Release OS handle so child runs completely detached.
	_ = proc.Process.Release()
	return nil
}

func newDaemonStatusCmd(resolveApp appResolver) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "show local daemon status and active host counts",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			app, cleanup, err := resolveApp(cmd)
			if err != nil {
				return err
			}
			defer cleanup()

			client, err := daemon.Dial(app.StateDir)
			if err != nil {
				if errors.Is(err, daemon.ErrDaemonNotRunning) {
					return printDaemonStatus(cmd.OutOrStdout(), &daemon.DaemonStatus{
						Running:  false,
						StateDir: app.StateDir,
					}, asJSON)
				}
				return err
			}
			defer client.Close()

			st, err := client.Status(cmd.Context())
			if err != nil {
				if errors.Is(err, daemon.ErrDaemonNotRunning) {
					return printDaemonStatus(cmd.OutOrStdout(), &daemon.DaemonStatus{
						Running:  false,
						StateDir: app.StateDir,
					}, asJSON)
				}
				return err
			}
			return printDaemonStatus(cmd.OutOrStdout(), st, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit status as JSON")
	return cmd
}

func newDaemonPSCmd(resolveApp appResolver) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "ps",
		Short: "list detached session hosts managed by the daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			app, cleanup, err := resolveApp(cmd)
			if err != nil {
				return err
			}
			defer cleanup()

			client, err := dialRunningDaemon(app.StateDir)
			if err != nil {
				return err
			}
			defer client.Close()

			hosts, err := client.ListHosts(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				if hosts == nil {
					hosts = []daemon.HostInfo{}
				}
				return enc.Encode(hosts)
			}

			if len(hosts) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "no daemon session hosts")
				return nil
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tNAME\tSTATUS\tPID\tBUFFER\tSTARTED\tCOMMAND")
			for _, h := range hosts {
				started := "-"
				if !h.StartedAt.IsZero() {
					started = h.StartedAt.UTC().Format(time.RFC3339)
				}
				bufSummary := fmt.Sprintf("%d/%dB", h.BufferBytes, h.BufferCap)
				fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\t%s\n",
					h.ID,
					dashIfEmpty(h.Name),
					string(h.Status),
					h.PID,
					bufSummary,
					started,
					truncateLine(strings.Join(h.Command, " "), 56),
				)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit host list as JSON")
	return cmd
}

func newDaemonSpawnCmd(resolveApp appResolver) *cobra.Command {
	var (
		name       string
		workdir    string
		sessionID  string
		bufferSize int
		asJSON     bool
	)
	cmd := &cobra.Command{
		Use:   "spawn [--name <name>] [--workdir <dir>] -- <cmd...>",
		Short: "spawn a detached ring-buffered session host inside the daemon",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, cleanup, err := resolveApp(cmd)
			if err != nil {
				return err
			}
			defer cleanup()

			client, err := dialRunningDaemon(app.StateDir)
			if err != nil {
				return err
			}
			defer client.Close()

			effWorkdir := app.EffectiveWorkdir(workdir)
			who := principal.Default(effWorkdir)
			client.SetPrincipal(who.ID, principal.SurfaceCLI)

			info, err := client.Spawn(cmd.Context(), daemon.SpawnRequest{
				Name:       strings.TrimSpace(name),
				SessionID:  strings.TrimSpace(sessionID),
				Command:    args,
				Workdir:    effWorkdir,
				BufferSize: bufferSize,
				Principal:  who.ID,
				Surface:    principal.SurfaceCLI,
			})
			if err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(info)
			}
			label := info.ID
			if info.Name != "" {
				label = fmt.Sprintf("%s (%s)", info.ID, info.Name)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "spawned %s · pid=%d · attach: uta attach %s\n", label, info.PID, info.ID)
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "human-readable host name")
	cmd.Flags().StringVar(&workdir, "workdir", "", "working directory for the spawned process (defaults to workspace root / cwd)")
	cmd.Flags().StringVar(&sessionID, "session", "", "optional uta session id to attach ledger audit events to")
	cmd.Flags().IntVar(&bufferSize, "buffer-size", 0, "ring buffer scrollback size in bytes (default 262144)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit spawned host metadata as JSON")
	return cmd
}

func newDaemonStopCmd(resolveApp appResolver) *cobra.Command {
	var (
		all    bool
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "stop <host-id|--all>",
		Short: "stop one detached session host or all running hosts",
		Args: func(_ *cobra.Command, args []string) error {
			if all {
				if len(args) > 0 {
					return errors.New("cannot specify both <host-id> and --all")
				}
				return nil
			}
			if len(args) != 1 {
				return errors.New("specify a <host-id> or pass --all")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			app, cleanup, err := resolveApp(cmd)
			if err != nil {
				return err
			}
			defer cleanup()

			client, err := dialRunningDaemon(app.StateDir)
			if err != nil {
				return err
			}
			defer client.Close()

			if all {
				hosts, err := client.ListHosts(cmd.Context())
				if err != nil {
					return err
				}
				stopped := make([]string, 0)
				for _, h := range hosts {
					if h.Status != daemon.HostStatusRunning {
						continue
					}
					if err := client.StopHost(cmd.Context(), h.ID); err != nil {
						return fmt.Errorf("stop host %s: %w", h.ID, err)
					}
					stopped = append(stopped, h.ID)
				}
				if asJSON {
					enc := json.NewEncoder(cmd.OutOrStdout())
					enc.SetIndent("", "  ")
					return enc.Encode(map[string]any{"stopped": stopped})
				}
				if len(stopped) == 0 {
					fmt.Fprintln(cmd.OutOrStdout(), "no running daemon hosts to stop")
					return nil
				}
				fmt.Fprintf(cmd.OutOrStdout(), "stopped %d host(s): %s\n", len(stopped), strings.Join(stopped, ", "))
				return nil
			}

			hostID := strings.TrimSpace(args[0])
			if err := client.StopHost(cmd.Context(), hostID); err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(map[string]any{"stopped": hostID})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "stopped host %s\n", hostID)
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "stop all currently running daemon hosts")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit result as JSON")
	return cmd
}

func newDaemonShutdownCmd(resolveApp appResolver) *cobra.Command {
	var (
		keepHosts bool
		asJSON    bool
	)
	cmd := &cobra.Command{
		Use:   "shutdown",
		Short: "gracefully shut down the local uta daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			app, cleanup, err := resolveApp(cmd)
			if err != nil {
				return err
			}
			defer cleanup()

			client, err := dialRunningDaemon(app.StateDir)
			if err != nil {
				return err
			}
			defer client.Close()

			if err := client.ShutdownWithOptions(cmd.Context(), keepHosts); err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(map[string]any{"ok": true, "keep_hosts": keepHosts})
			}
			fmt.Fprintln(cmd.OutOrStdout(), "daemon shutdown initiated")
			return nil
		},
	}
	cmd.Flags().BoolVar(&keepHosts, "keep-hosts", false, "leave detached session hosts running while shutting down the control server")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit result as JSON")
	return cmd
}

func dialRunningDaemon(stateDir string) (*daemon.Client, error) {
	client, err := daemon.Dial(stateDir)
	if err != nil {
		if errors.Is(err, daemon.ErrDaemonNotRunning) {
			return nil, fmt.Errorf("daemon is not running for %s (start with 'uta daemon start')", stateDir)
		}
		return nil, err
	}
	return client, nil
}

func printDaemonStatus(w io.Writer, st *daemon.DaemonStatus, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(st)
	}
	if !st.Running {
		fmt.Fprintf(w, "daemon: not running (state_dir=%s)\n", st.StateDir)
		return nil
	}
	endpoint := st.SocketPath
	if endpoint == "" {
		endpoint = st.Address
	}
	fmt.Fprintf(w, "daemon: running · pid=%d · uptime=%ds · active_hosts=%d · total_hosts=%d · sleep_guard=%v · endpoint=%s\n",
		st.PID, st.UptimeSeconds, st.ActiveHosts, st.TotalHosts, st.SleepGuardActive, endpoint)
	return nil
}

// buildDaemonLedgerAuditHook returns a concurrency-safe daemon.AuditHook that
// cryptographically seals every daemon host lifecycle and redacted keystroke
// event into uta's hash-chained compliance ledger (`store.InsertEvent`).
func buildDaemonLedgerAuditHook(st *store.Store, errOut io.Writer) daemon.AuditHook {
	if st == nil {
		return nil
	}
	var (
		mu    sync.Mutex
		seqs  = make(map[string]int64)
		owned = make(map[string]bool)
	)
	return func(ev daemon.HostAuditEvent) {
		mu.Lock()
		defer mu.Unlock()

		sessionID := strings.TrimSpace(ev.SessionID)
		if sessionID == "" {
			sessionID = "daemon-" + ev.HostID
		}

		if _, known := seqs[sessionID]; !known {
			ls, err := st.LedgerSession(sessionID)
			if err != nil {
				goal := "daemon host " + ev.HostID
				if ev.HostName != "" {
					goal += " (" + ev.HostName + ")"
				}
				if len(ev.Command) > 0 {
					goal += ": " + strings.Join(ev.Command, " ")
				}
				surface := strings.TrimSpace(ev.Surface)
				if surface == "" {
					surface = principal.SurfaceCLI
				}
				createdAt := ev.Timestamp
				if createdAt.IsZero() {
					createdAt = time.Now().UTC()
				}
				if cerr := st.CreateSession(store.Session{
					ID:        sessionID,
					Goal:      goal,
					Worker:    "daemon",
					Status:    "running",
					CreatedAt: createdAt,
					Surface:   surface,
				}); cerr != nil {
					if errOut != nil {
						fmt.Fprintf(errOut, "warn: daemon ledger session %s: %v\n", sessionID, cerr)
					}
					return
				}
				seqs[sessionID] = 0
				owned[sessionID] = true
			} else {
				seqs[sessionID] = ls.Count
			}
		}

		seqs[sessionID]++
		seq := seqs[sessionID]
		payload, err := json.Marshal(ev)
		if err != nil {
			return
		}
		ts := ev.Timestamp
		if ts.IsZero() {
			ts = time.Now().UTC()
		}
		kind := "daemon_" + string(ev.Action)
		if err := st.InsertEvent(sessionID, ev.HostID, seq, ts, kind, payload); err != nil {
			if errOut != nil {
				fmt.Fprintf(errOut, "warn: daemon ledger event %s/%s: %v\n", sessionID, kind, err)
			}
			return
		}

		if ev.Action == daemon.AuditExit && owned[sessionID] {
			status := "failed"
			if ev.ExitCode != nil && *ev.ExitCode == 0 {
				status = "completed"
			}
			_ = st.MarkSession(sessionID, status, "")
		}
	}
}
