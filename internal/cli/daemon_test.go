package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/daemon"
	"github.com/unleashtheagents/uta/internal/ledger"
	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/store"
)

// TestDaemonCLIHelperProcess provides a cross-OS interactive helper process for
// CLI daemon/attach tests without depending on POSIX shell utilities.
func TestDaemonCLIHelperProcess(t *testing.T) {
	if os.Getenv("UTA_CLI_DAEMON_TEST_HELPER") != "1" {
		return
	}
	mode := os.Getenv("UTA_CLI_DAEMON_HELPER_MODE")
	switch mode {
	case "repl":
		_, _ = fmt.Fprintln(os.Stdout, "BANNER-ONLINE")
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			line := sc.Text()
			_, _ = fmt.Fprintf(os.Stdout, "GOT:%s\n", line)
			if line == "EXIT" {
				break
			}
		}
		os.Exit(0)
	case "sleep":
		_, _ = fmt.Fprintln(os.Stdout, "SLEEP-START")
		time.Sleep(30 * time.Second)
		os.Exit(0)
	default:
		os.Exit(0)
	}
}

func newTestDaemonApp(t *testing.T) (*App, string) {
	t.Helper()
	base := "/tmp"
	if runtime.GOOS == "windows" {
		base = ""
	}
	stateDir, err := os.MkdirTemp(base, "utacli-d-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })

	st, err := store.Open(paths.DB(stateDir))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	st.SetPrincipal(func() store.Principal {
		return store.Principal{ID: "tester@uta.local", Source: "env", Surface: "cli"}
	})
	t.Cleanup(func() { _ = st.Close() })

	app := &App{
		GlobalHome: stateDir,
		StateDir:   stateDir,
		Store:      st,
	}
	return app, stateDir
}

func cliHelperCmd(t *testing.T, mode string) []string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	t.Setenv("UTA_CLI_DAEMON_TEST_HELPER", "1")
	t.Setenv("UTA_CLI_DAEMON_HELPER_MODE", mode)
	return []string{exe, "-test.run=^TestDaemonCLIHelperProcess$"}
}

func runDaemonCLI(t *testing.T, app *App, in io.Reader, args ...string) (string, string, error) {
	t.Helper()
	cmd := newDaemonCmd(app)
	var out, errOut bytes.Buffer
	if in != nil {
		cmd.SetIn(in)
	}
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), errOut.String(), err
}

func TestDaemonCLI_LifecycleSubcommands(t *testing.T) {
	app, stateDir := newTestDaemonApp(t)

	// 1. status before start reports running=false cleanly.
	out, _, err := runDaemonCLI(t, app, nil, "status", "--json")
	if err != nil {
		t.Fatalf("daemon status (stopped): %v", err)
	}
	var st daemon.DaemonStatus
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatalf("unmarshal stopped status: %v (%s)", err, out)
	}
	if st.Running {
		t.Fatalf("expected Running=false before start, got %+v", st)
	}

	// 2. Start daemon in foreground inside a goroutine.
	fgCtx, fgCancel := context.WithCancel(context.Background())
	defer fgCancel()
	fgDone := make(chan error, 1)
	go func() {
		cmd := newDaemonCmd(app)
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{"start", "--foreground", "--no-sleep-guard", "--json"})
		fgDone <- cmd.ExecuteContext(fgCtx)
	}()

	// Wait for daemon readiness.
	waitDaemonReady(t, stateDir)

	// 3. status --json reports running=true.
	out, _, err = runDaemonCLI(t, app, nil, "status", "--json")
	if err != nil {
		t.Fatalf("daemon status (running): %v", err)
	}
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatalf("unmarshal running status: %v", err)
	}
	if !st.Running || st.PID != os.Getpid() {
		t.Fatalf("unexpected running status: %+v", st)
	}

	// 4. spawn two detached hosts via `uta daemon spawn -- <cmd...>`.
	sleepArgs := cliHelperCmd(t, "sleep")
	spawnArgs1 := append([]string{"spawn", "--name", "worker-alpha", "--workdir", stateDir, "--json", "--"}, sleepArgs...)
	out, _, err = runDaemonCLI(t, app, nil, spawnArgs1...)
	if err != nil {
		t.Fatalf("daemon spawn 1: %v", err)
	}
	var h1 daemon.HostInfo
	if err := json.Unmarshal([]byte(out), &h1); err != nil {
		t.Fatalf("unmarshal spawn 1: %v (%s)", err, out)
	}
	if h1.Name != "worker-alpha" || h1.Status != daemon.HostStatusRunning {
		t.Fatalf("unexpected h1: %+v", h1)
	}

	spawnArgs2 := append([]string{"spawn", "--name", "worker-beta", "--json", "--"}, sleepArgs...)
	out, _, err = runDaemonCLI(t, app, nil, spawnArgs2...)
	if err != nil {
		t.Fatalf("daemon spawn 2: %v", err)
	}
	var h2 daemon.HostInfo
	if err := json.Unmarshal([]byte(out), &h2); err != nil {
		t.Fatalf("unmarshal spawn 2: %v", err)
	}

	// 5. ps (both table and --json) shows both hosts.
	out, _, err = runDaemonCLI(t, app, nil, "ps")
	if err != nil {
		t.Fatalf("daemon ps: %v", err)
	}
	if !strings.Contains(out, "worker-alpha") || !strings.Contains(out, "worker-beta") {
		t.Fatalf("daemon ps missing hosts:\n%s", out)
	}
	outJSON, _, err := runDaemonCLI(t, app, nil, "ps", "--json")
	if err != nil {
		t.Fatalf("daemon ps --json: %v", err)
	}
	var hosts []daemon.HostInfo
	if err := json.Unmarshal([]byte(outJSON), &hosts); err != nil {
		t.Fatalf("unmarshal ps json: %v", err)
	}
	if len(hosts) != 2 {
		t.Fatalf("ps json count = %d, want 2", len(hosts))
	}

	// 6. stop <id> stops worker-alpha, then stop --all stops worker-beta.
	if _, _, err := runDaemonCLI(t, app, nil, "stop", h1.ID); err != nil {
		t.Fatalf("daemon stop h1: %v", err)
	}
	stopAllOut, _, err := runDaemonCLI(t, app, nil, "stop", "--all", "--json")
	if err != nil {
		t.Fatalf("daemon stop --all: %v", err)
	}
	if !strings.Contains(stopAllOut, h2.ID) {
		t.Fatalf("stop --all output missing %s: %s", h2.ID, stopAllOut)
	}

	// Validation: stop with both <id> and --all fails cleanly.
	if _, _, err := runDaemonCLI(t, app, nil, "stop", h1.ID, "--all"); err == nil {
		t.Fatal("expected error when passing both <host-id> and --all")
	}

	// 7. shutdown cleanly stops the foreground daemon goroutine.
	if _, _, err := runDaemonCLI(t, app, nil, "shutdown"); err != nil {
		t.Fatalf("daemon shutdown: %v", err)
	}
	select {
	case err := <-fgDone:
		if err != nil {
			t.Fatalf("foreground daemon exited with error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("foreground daemon did not shut down after `daemon shutdown`")
	}
}

func TestDaemonCLI_BackgroundStartHook(t *testing.T) {
	app, stateDir := newTestDaemonApp(t)

	var (
		srvMu sync.Mutex
		srv   *daemon.Server
	)
	orig := daemonSpawnBackgroundFn
	t.Cleanup(func() {
		daemonSpawnBackgroundFn = orig
		srvMu.Lock()
		s := srv
		srvMu.Unlock()
		if s != nil {
			_ = s.Close()
		}
	})

	spawnCount := 0
	daemonSpawnBackgroundFn = func(a *App, noSleep bool, bufSize int) error {
		spawnCount++
		s, err := daemon.NewServer(daemon.Config{
			StateDir:          a.StateDir,
			DefaultBufferSize: bufSize,
			DisableSleepGuard: true,
		})
		if err != nil {
			return err
		}
		if err := s.Start(context.Background()); err != nil {
			return err
		}
		srvMu.Lock()
		srv = s
		srvMu.Unlock()
		return nil
	}

	out, _, err := runDaemonCLI(t, app, nil, "start", "--no-sleep-guard", "--json")
	if err != nil {
		t.Fatalf("daemon start (background): %v", err)
	}
	var st daemon.DaemonStatus
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatalf("unmarshal start json: %v (%s)", err, out)
	}
	if !st.Running || st.StateDir != stateDir {
		t.Fatalf("unexpected start status: %+v", st)
	}
	if spawnCount != 1 {
		t.Fatalf("spawnCount = %d, want 1", spawnCount)
	}

	// Second `uta daemon start` should detect running daemon and NOT respawn.
	if _, _, err := runDaemonCLI(t, app, nil, "start", "--json"); err != nil {
		t.Fatalf("second daemon start: %v", err)
	}
	if spawnCount != 1 {
		t.Fatalf("second start respawned daemon: spawnCount = %d, want 1", spawnCount)
	}
}

func TestAttachCLI_ScrollbackLiveInputDetachAndLedgerSeal(t *testing.T) {
	app, stateDir := newTestDaemonApp(t)

	// Start daemon with ledger-sealing audit hook enabled!
	fgCtx, fgCancel := context.WithCancel(context.Background())
	defer fgCancel()
	fgDone := make(chan error, 1)
	go func() {
		cmd := newDaemonCmd(app)
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{"start", "--foreground", "--no-sleep-guard"})
		fgDone <- cmd.ExecuteContext(fgCtx)
	}()
	waitDaemonReady(t, stateDir)

	replArgs := cliHelperCmd(t, "repl")
	spawnArgs := append([]string{"spawn", "--name", "interactive-repl", "--json", "--"}, replArgs...)
	out, _, err := runDaemonCLI(t, app, nil, spawnArgs...)
	if err != nil {
		t.Fatalf("daemon spawn repl: %v", err)
	}
	var host daemon.HostInfo
	if err := json.Unmarshal([]byte(out), &host); err != nil {
		t.Fatalf("unmarshal host: %v", err)
	}

	// Wait until BANNER-ONLINE is in scrollback.
	client, err := daemon.Dial(stateDir)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer client.Close()
	waitCLIScrollback(t, client, host.ID, "BANNER-ONLINE")

	// 1. Attach with live pipe, send plain + secret input, then detach with Ctrl+] (0x1d).
	inR, inW := io.Pipe()
	t.Cleanup(func() {
		_ = inW.Close()
		_ = inR.Close()
	})

	attachOutR, attachOutW := io.Pipe()
	var (
		outMu  sync.Mutex
		outBuf bytes.Buffer
	)
	outCopyDone := make(chan struct{})
	go func() {
		defer close(outCopyDone)
		tmp := make([]byte, 512)
		for {
			n, rerr := attachOutR.Read(tmp)
			if n > 0 {
				outMu.Lock()
				outBuf.Write(tmp[:n])
				outMu.Unlock()
			}
			if rerr != nil {
				return
			}
		}
	}()
	readCapturedOut := func() string {
		outMu.Lock()
		defer outMu.Unlock()
		return outBuf.String()
	}

	var attachErrBuf bytes.Buffer
	attachDone := make(chan error, 1)
	go func() {
		cmd := newAttachCmd(app)
		cmd.SetIn(inR)
		cmd.SetOut(attachOutW)
		cmd.SetErr(&attachErrBuf)
		cmd.SetArgs([]string{host.ID, "--no-raw", "--principal", "operator@uta.local"})
		err := cmd.Execute()
		_ = attachOutW.Close()
		attachDone <- err
	}()

	// Wait for banner replay on attach output.
	waitForOutput(t, readCapturedOut, "BANNER-ONLINE")

	// Forward live stdin keystrokes (including a GitHub token secret that MUST be redacted in ledger).
	rawGHSecret := "ghp_0123456789abcdef0123456789abcdef0123"
	if _, err := io.WriteString(inW, "hello-live\n"); err != nil {
		t.Fatalf("write live input 1: %v", err)
	}
	waitForOutput(t, readCapturedOut, "GOT:hello-live")

	if _, err := io.WriteString(inW, "export GH_TOKEN="+rawGHSecret+"\n"); err != nil {
		t.Fatalf("write live input 2: %v", err)
	}
	waitForOutput(t, readCapturedOut, "GOT:export GH_TOKEN=")

	// Send Ctrl+] (0x1d) to detach cleanly without stopping the host.
	if _, err := inW.Write([]byte{attachDetachByte}); err != nil {
		t.Fatalf("write Ctrl+]: %v", err)
	}
	select {
	case err := <-attachDone:
		if err != nil {
			t.Fatalf("attach returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("attach did not exit after Ctrl+]")
	}
	<-outCopyDone
	if !strings.Contains(attachErrBuf.String(), "detached from "+host.ID) {
		t.Fatalf("attach stderr missing detach notice: %q", attachErrBuf.String())
	}

	// Host must STILL be running after Ctrl+] detach!
	stillRunning, err := client.GetHost(context.Background(), host.ID)
	if err != nil {
		t.Fatalf("GetHost after detach: %v", err)
	}
	if stillRunning.Status != daemon.HostStatusRunning {
		t.Fatalf("host status after Ctrl+] detach = %q, want running", stillRunning.Status)
	}

	// 2. Re-attach with empty stdin (immediate EOF): must replay full scrollback then detach cleanly.
	eofCmd := newAttachCmd(app)
	var eofOut, eofErr bytes.Buffer
	eofCmd.SetIn(strings.NewReader(""))
	eofCmd.SetOut(&eofOut)
	eofCmd.SetErr(&eofErr)
	eofCmd.SetArgs([]string{host.ID, "--no-raw"})
	if err := eofCmd.Execute(); err != nil {
		t.Fatalf("attach EOF failed: %v", err)
	}
	if !strings.Contains(eofOut.String(), "BANNER-ONLINE") || !strings.Contains(eofOut.String(), "GOT:hello-live") {
		t.Fatalf("attach EOF missed scrollback:\n%s", eofOut.String())
	}
	if !strings.Contains(eofErr.String(), "EOF") {
		t.Fatalf("attach EOF stderr missing EOF notice: %q", eofErr.String())
	}

	// 3. Stop host and shut down daemon cleanly.
	if _, _, err := runDaemonCLI(t, app, nil, "stop", host.ID); err != nil {
		t.Fatalf("daemon stop host: %v", err)
	}
	if _, _, err := runDaemonCLI(t, app, nil, "shutdown"); err != nil {
		t.Fatalf("daemon shutdown: %v", err)
	}
	select {
	case err := <-fgDone:
		if err != nil {
			t.Fatalf("foreground daemon exit err: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("foreground daemon did not exit")
	}

	// 4. Verify every lifecycle + keystroke event was cryptographically sealed
	// into uta's compliance ledger with secrets redacted!
	sessionID := "daemon-" + host.ID
	ls, err := app.Store.LedgerSession(sessionID)
	if err != nil {
		t.Fatalf("LedgerSession(%s): %v", sessionID, err)
	}
	rows, err := app.Store.LedgerEvents(sessionID)
	if err != nil {
		t.Fatalf("LedgerEvents(%s): %v", sessionID, err)
	}
	if len(rows) < 5 {
		t.Fatalf("expected >=5 sealed daemon ledger events (spawn/attach/input/detach/exit), got %d", len(rows))
	}

	ledgerEvents := make([]ledger.Event, 0, len(rows))
	kinds := map[string]int{}
	foundRedactedKeystroke := false
	for _, r := range rows {
		kinds[r.Kind]++
		rawPayload := string(r.Payload)
		if strings.Contains(rawPayload, rawGHSecret) {
			t.Fatalf("RAW SECRET LEAKED INTO LEDGER EVENT %s: %s", r.Kind, rawPayload)
		}
		if r.Kind == "daemon_input" && strings.Contains(rawPayload, "[REDACTED:github-token]") {
			foundRedactedKeystroke = true
		}
		ledgerEvents = append(ledgerEvents, ledger.Event{
			EventData: ledger.EventData{
				SessionID: r.SessionID,
				SubtaskID: r.SubtaskID,
				Pos:       r.Pos,
				Seq:       r.Seq,
				TsNano:    r.Ts.UnixNano(),
				Kind:      r.Kind,
				Payload:   r.Payload,
			},
			PrevHash: r.PrevHash,
			Hash:     r.Hash,
		})
	}

	rep := ledger.Verify(ledger.Session{
		Seal:  ls.Seal(),
		Head:  ls.Head,
		Count: ls.Count,
	}, ledgerEvents, ledger.Options{})
	if rep.Status != ledger.StatusVerified || len(rep.Problems) > 0 {
		t.Fatalf("ledger.Verify failed: status=%s problems=%+v", rep.Status, rep.Problems)
	}
	for _, wantKind := range []string{"daemon_spawn", "daemon_attach", "daemon_input", "daemon_detach", "daemon_exit"} {
		if kinds[wantKind] == 0 {
			t.Errorf("missing sealed ledger event kind %q (got %v)", wantKind, kinds)
		}
	}
	if !foundRedactedKeystroke {
		t.Fatalf("expected redacted github-token keystroke in sealed ledger events")
	}

	// Verify writeAttachOutput CRLF translation in raw mode vs non-raw mode.
	var rawBuf bytes.Buffer
	if _, err := writeAttachOutput(&rawBuf, true, []byte("a\nb\r\nc\n")); err != nil {
		t.Fatalf("writeAttachOutput raw: %v", err)
	}
	if rawBuf.String() != "a\r\nb\r\nc\r\n" {
		t.Fatalf("writeAttachOutput raw = %q, want %q", rawBuf.String(), "a\r\nb\r\nc\r\n")
	}
	// Ensure persisted host metadata exists under <stateDir>/daemon/hosts.
	if _, err := os.Stat(filepath.Join(daemon.HostsDir(stateDir), host.ID+".json")); err != nil {
		t.Fatalf("expected host metadata file: %v", err)
	}
}

func waitDaemonReady(t *testing.T, stateDir string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := daemon.Dial(stateDir); err == nil {
			st, serr := c.Status(context.Background())
			_ = c.Close()
			if serr == nil && st.Running {
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("daemon did not become ready in %s", stateDir)
}

func waitCLIScrollback(t *testing.T, client *daemon.Client, hostID, substr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sb, err := client.Scrollback(context.Background(), hostID)
		if err == nil && strings.Contains(string(sb), substr) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	sb, _ := client.Scrollback(context.Background(), hostID)
	t.Fatalf("timed out waiting for %q in scrollback; got %q", substr, string(sb))
}

func waitForOutput(t *testing.T, readFn func() string, substr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(readFn(), substr) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %q in output; got %q", substr, readFn())
}
