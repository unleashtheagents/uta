package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/unleashtheagents/uta/internal/daemon"
	"github.com/unleashtheagents/uta/internal/principal"
)

// attachDetachByte is Ctrl+] (ASCII GS, 0x1d), which detaches `uta attach`
// cleanly without terminating the remote session host.
const attachDetachByte byte = 0x1d

// newAttachCmd builds `uta attach <host-id>`, which prints scrollback, streams
// live output over SSE, forwards stdin keystrokes via audited SendInput, and
// detaches cleanly on Ctrl+] or EOF while restoring terminal mode.
//
// Accepts zero arguments (for root.go registration) or an injected *App (for
// callers and tests).
func newAttachCmd(apps ...*App) *cobra.Command {
	var injected *App
	if len(apps) > 0 {
		injected = apps[0]
	}

	var (
		noRaw       bool
		principalID string
	)

	cmd := &cobra.Command{
		Use:   "attach <host-id>",
		Short: "attach to a detached daemon session host (detach with Ctrl+])",
		Long: `Connect to a running or completed session host managed by the local uta
daemon. Immediately replays the bounded scrollback ring buffer, streams live
output without polling, forwards stdin keystrokes through the daemon's
secret-redacted audit hook, and detaches cleanly on Ctrl+] or EOF while
restoring terminal mode.`,
		Example: `  uta attach host-a1b2c3d4
  uta attach host-a1b2  # unique ID prefix supported`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			hostID := strings.TrimSpace(args[0])
			if hostID == "" {
				return errors.New("host id is required")
			}

			var app *App
			cleanup := func() {}
			if injected != nil {
				app = injected
			} else {
				var err error
				app, err = newApp(cmd.Context())
				if err != nil {
					return err
				}
				cleanup = app.Close
			}
			defer cleanup()

			client, err := dialRunningDaemon(app.StateDir)
			if err != nil {
				return err
			}
			defer client.Close()

			who := strings.TrimSpace(principalID)
			if who == "" {
				who = principal.Default(app.EffectiveWorkdir("")).ID
			}

			ctx, cancel := signalContext(cmd.Context())
			defer cancel()

			return runAttachSession(ctx, client, hostID, who, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr(), noRaw)
		},
	}

	cmd.Flags().BoolVar(&noRaw, "no-raw", false, "do not place stdin terminal into raw mode")
	cmd.Flags().StringVar(&principalID, "principal", "", "override audit principal attributed to forwarded keystrokes")
	return cmd
}

type stdinReadEvent struct {
	data []byte
	err  error
}

func runAttachSession(
	ctx context.Context,
	client *daemon.Client,
	hostID string,
	principalID string,
	in io.Reader,
	out io.Writer,
	errOut io.Writer,
	noRaw bool,
) error {
	if out == nil {
		out = io.Discard
	}
	if errOut == nil {
		errOut = io.Discard
	}

	client.SetPrincipal(principalID, principal.SurfaceCLI)

	chunks, cancelStream, err := client.Stream(ctx, hostID)
	if err != nil {
		return err
	}
	defer cancelStream()

	fmt.Fprintf(errOut, "[uta] attached to %s (press Ctrl+] to detach)\n", hostID)

	rawMode := false
	var restoreOnce sync.Once
	restoreTerm := func() {}
	if !noRaw {
		if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
			fd := int(f.Fd())
			if oldState, rerr := term.MakeRaw(fd); rerr == nil {
				rawMode = true
				restoreTerm = func() {
					restoreOnce.Do(func() {
						_ = term.Restore(fd, oldState)
					})
				}
				defer restoreTerm()
			}
		}
	}

	// Drain any initial scrollback chunk already delivered by Stream() before
	// checking for immediate stdin EOF (e.g. `uta attach <id> < /dev/null`).
	for {
		select {
		case chunk, ok := <-chunks:
			if !ok {
				restoreTerm()
				fmt.Fprintf(errOut, "\n[uta] host %s exited\n", hostID)
				return nil
			}
			if _, werr := writeAttachOutput(out, rawMode, chunk); werr != nil {
				return werr
			}
		default:
			goto startLoop
		}
	}

startLoop:
	doneCh := make(chan struct{})
	defer close(doneCh)

	var inCh chan stdinReadEvent
	if in != nil {
		inCh = make(chan stdinReadEvent, 8)
		go func() {
			buf := make([]byte, 256)
			for {
				n, rerr := in.Read(buf)
				var payload []byte
				if n > 0 {
					payload = make([]byte, n)
					copy(payload, buf[:n])
				}
				select {
				case inCh <- stdinReadEvent{data: payload, err: rerr}:
				case <-doneCh:
					return
				}
				if rerr != nil {
					return
				}
			}
		}()
	}

	drainAvailable := func() {
		for {
			select {
			case chunk, ok := <-chunks:
				if !ok {
					return
				}
				_, _ = writeAttachOutput(out, rawMode, chunk)
			default:
				return
			}
		}
	}

	for {
		select {
		case <-ctx.Done():
			cancelStream()
			restoreTerm()
			fmt.Fprintf(errOut, "\n[uta] detached from %s\n", hostID)
			return nil

		case chunk, ok := <-chunks:
			if !ok {
				restoreTerm()
				fmt.Fprintf(errOut, "\n[uta] host %s exited\n", hostID)
				return nil
			}
			if _, werr := writeAttachOutput(out, rawMode, chunk); werr != nil {
				return werr
			}

		case ev := <-inCh:
			if len(ev.data) > 0 {
				if idx := bytes.IndexByte(ev.data, attachDetachByte); idx >= 0 {
					if idx > 0 {
						_ = client.SendInput(ctx, hostID, ev.data[:idx], principalID)
					}
					cancelStream()
					drainAvailable()
					restoreTerm()
					fmt.Fprintf(errOut, "\n[uta] detached from %s\n", hostID)
					return nil
				}
				if serr := client.SendInput(ctx, hostID, ev.data, principalID); serr != nil {
					if !errors.Is(serr, daemon.ErrHostNotRunning) && !errors.Is(serr, context.Canceled) {
						restoreTerm()
						return serr
					}
				}
			}
			if ev.err != nil {
				if errors.Is(ev.err, io.EOF) {
					cancelStream()
					drainAvailable()
					restoreTerm()
					fmt.Fprintf(errOut, "\n[uta] detached from %s (EOF)\n", hostID)
					return nil
				}
				restoreTerm()
				return ev.err
			}
		}
	}
}

// writeAttachOutput emits chunk to out, converting standalone '\n' to "\r\n"
// only while raw terminal mode has disabled kernel OPOST/ONLCR translation.
func writeAttachOutput(out io.Writer, rawMode bool, chunk []byte) (int, error) {
	if !rawMode || len(chunk) == 0 {
		return out.Write(chunk)
	}
	var buf bytes.Buffer
	buf.Grow(len(chunk) + 16)
	for i, b := range chunk {
		if b == '\n' && (i == 0 || chunk[i-1] != '\r') {
			buf.WriteByte('\r')
		}
		buf.WriteByte(b)
	}
	return out.Write(buf.Bytes())
}
