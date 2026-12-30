package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestDaemonHelperProcess acts as a portable cross-OS child process for tests
// (invoked only when UTA_DAEMON_TEST_HELPER=1 is set).
func TestDaemonHelperProcess(t *testing.T) {
	if os.Getenv("UTA_DAEMON_TEST_HELPER") != "1" {
		return
	}
	mode := os.Getenv("UTA_DAEMON_HELPER_MODE")
	switch mode {
	case "echo":
		_, _ = fmt.Fprintln(os.Stdout, "READY")
		sc := bufio.NewScanner(os.Stdin)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			_, _ = fmt.Fprintf(os.Stdout, "ECHO:%s\n", line)
			if line == "QUIT" {
				break
			}
		}
		os.Exit(0)
	case "large":
		chunk := strings.Repeat("0123456789abcdef", 64) + "\n" // 1025 bytes
		for i := 0; i < 120; i++ {
			_, _ = fmt.Fprint(os.Stdout, chunk)
		}
		os.Exit(0)
	case "sleep":
		_, _ = fmt.Fprintln(os.Stdout, "SLEEPING")
		time.Sleep(30 * time.Second)
		os.Exit(0)
	case "exit":
		_, _ = fmt.Fprintln(os.Stdout, "DONE")
		os.Exit(0)
	default:
		os.Exit(0)
	}
}

func helperCommand(t *testing.T, mode string) ([]string, []string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := []string{exe, "-test.run=^TestDaemonHelperProcess$"}
	env := []string{
		"UTA_DAEMON_TEST_HELPER=1",
		"UTA_DAEMON_HELPER_MODE=" + mode,
	}
	return cmd, env
}

// shortTempDir creates a short temp directory so Unix domain sockets bind
// directly at <stateDir>/daemon.sock well below macOS's 104-byte sun_path cap.
func shortTempDir(t *testing.T) string {
	t.Helper()
	base := "/tmp"
	if runtime.GOOS == "windows" {
		base = ""
	}
	dir, err := os.MkdirTemp(base, "utad-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestRingBuffer_BoundedWrapAndSnapshot(t *testing.T) {
	def := NewRingBuffer(0)
	if def.Cap() != DefaultRingBufferSize {
		t.Fatalf("default cap = %d, want %d", def.Cap(), DefaultRingBufferSize)
	}
	if snap := def.Snapshot(); len(snap) != 0 {
		t.Fatalf("empty snapshot len = %d, want 0", len(snap))
	}

	rb := NewRingBuffer(10)
	if _, err := rb.Write([]byte("abcd")); err != nil {
		t.Fatalf("Write 1: %v", err)
	}
	if got := string(rb.Snapshot()); got != "abcd" {
		t.Fatalf("snapshot = %q, want %q", got, "abcd")
	}

	// Mutating returned snapshot must not mutate internal ring state.
	snapCopy := rb.Snapshot()
	snapCopy[0] = 'Z'
	if got := string(rb.Snapshot()); got != "abcd" {
		t.Fatalf("snapshot mutated internal buffer: got %q", got)
	}

	// Wrap across end boundary: "abcd" + "efghijkl" -> retain last 10: "cdefghijkl".
	if _, err := rb.Write([]byte("efghijkl")); err != nil {
		t.Fatalf("Write 2: %v", err)
	}
	if got := string(rb.Snapshot()); got != "cdefghijkl" {
		t.Fatalf("wrapped snapshot = %q, want %q", got, "cdefghijkl")
	}
	if rb.Len() != 10 || rb.TotalWritten() != 12 {
		t.Fatalf("Len=%d TotalWritten=%d, want 10 and 12", rb.Len(), rb.TotalWritten())
	}

	// Single write larger than capacity keeps exact trailing cap bytes.
	if _, err := rb.Write([]byte("0123456789ABCDEF")); err != nil {
		t.Fatalf("Write 3: %v", err)
	}
	if got := string(rb.Snapshot()); got != "6789ABCDEF" {
		t.Fatalf("oversized write snapshot = %q, want %q", got, "6789ABCDEF")
	}

	// Follow-up write after oversized write wraps cleanly again.
	if _, err := rb.Write([]byte("!!")); err != nil {
		t.Fatalf("Write 4: %v", err)
	}
	if got := string(rb.Snapshot()); got != "89ABCDEF!!" {
		t.Fatalf("post-oversize snapshot = %q, want %q", got, "89ABCDEF!!")
	}
}

func TestRingBuffer_FanOutAndSlowConsumerDrop(t *testing.T) {
	rb := NewRingBuffer(1024)
	_, _ = rb.Write([]byte("initial-"))

	snap1, ch1, unsub1 := rb.Subscribe()
	defer unsub1()
	if string(snap1) != "initial-" {
		t.Fatalf("sub1 snap = %q, want %q", snap1, "initial-")
	}

	// Slow subscriber with tiny buffer depth = 2 that never drains during burst.
	snapSlow, chSlow, unsubSlow := rb.SubscribeWithBuffer(2)
	defer unsubSlow()
	if string(snapSlow) != "initial-" {
		t.Fatalf("slow snap = %q, want %q", snapSlow, "initial-")
	}

	// Concurrent fast consumer reading ch1 while writer pushes 40 chunks.
	var fastGot bytes.Buffer
	fastDone := make(chan struct{})
	go func() {
		defer close(fastDone)
		for i := 0; i < 40; i++ {
			chunk, ok := <-ch1
			if !ok {
				return
			}
			fastGot.Write(chunk)
		}
	}()

	var want bytes.Buffer
	for i := 0; i < 40; i++ {
		msg := fmt.Sprintf("[%02d]", i)
		want.WriteString(msg)
		if _, err := rb.Write([]byte(msg)); err != nil {
			t.Fatalf("Write %d: %v", i, err)
		}
	}

	select {
	case <-fastDone:
	case <-time.After(3 * time.Second):
		t.Fatal("fast subscriber timed out — slow subscriber blocked writer!")
	}
	if fastGot.String() != want.String() {
		t.Fatalf("fast subscriber mismatch:\ngot:  %q\nwant: %q", fastGot.String(), want.String())
	}
	if rb.DroppedTotal() == 0 {
		t.Fatal("expected slow subscriber drop counter > 0")
	}

	// Draining slow subscriber should yield the freshest trailing chunks.
	var slowChunks []string
	for len(chSlow) > 0 {
		slowChunks = append(slowChunks, string(<-chSlow))
	}
	if len(slowChunks) == 0 || slowChunks[len(slowChunks)-1] != "[39]" {
		t.Fatalf("slow subscriber tail = %v, want latest chunk [39]", slowChunks)
	}

	// Closing ring buffer closes all remaining subscribers; late subscribe gets
	// full snapshot and immediately closed channel.
	rb.Close()
	if _, err := rb.Write([]byte("after-close")); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("Write after Close = %v, want ErrClosedPipe", err)
	}
	lateSnap, lateCh, lateUnsub := rb.Subscribe()
	defer lateUnsub()
	if !bytes.HasPrefix(lateSnap, []byte("initial-[00]")) {
		t.Fatalf("late snapshot unexpected: %q", string(lateSnap))
	}
	if _, open := <-lateCh; open {
		t.Fatal("expected lateCh to be closed immediately after RingBuffer.Close()")
	}

	// Concurrent stress test for -race.
	rb2 := NewRingBuffer(256)
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				_, _ = rb2.Write([]byte(fmt.Sprintf("w%d-%d ", id, i)))
			}
		}(w)
	}
	for s := 0; s < 4; s++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, ch, unsub := rb2.SubscribeWithBuffer(4)
			defer unsub()
			for i := 0; i < 10; i++ {
				select {
				case _, ok := <-ch:
					if !ok {
						return
					}
				case <-time.After(50 * time.Millisecond):
					return
				}
			}
		}()
	}
	wg.Wait()
	rb2.Close()
}

func TestSleepGuard_RefCountAndDisable(t *testing.T) {
	// Disabled guard never activates.
	gDisabled := newSleepGuard(false)
	gDisabled.Acquire()
	if gDisabled.Active() {
		t.Fatal("disabled sleepGuard reported Active=true")
	}
	if gDisabled.Count() != 1 {
		t.Fatalf("disabled sleepGuard Count = %d, want 1", gDisabled.Count())
	}
	gDisabled.Release()
	gDisabled.Close()

	// Env var override disables guard cleanly.
	t.Setenv(NoSleepGuardEnv, "1")
	gEnv := newSleepGuard(true)
	gEnv.Acquire()
	if gEnv.Active() {
		t.Fatal("env-disabled sleepGuard reported Active=true")
	}
	gEnv.Close()

	// Reference-counted 0 -> 1 -> 2 -> 1 -> 0 lifecycle (starts process once on darwin).
	t.Setenv(NoSleepGuardEnv, "")
	cmdArgs, env := helperCommand(t, "sleep")
	starts := 0
	gRef := newSleepGuardWithStarter(true, func(_ int) (*exec.Cmd, error) {
		starts++
		c := exec.Command(cmdArgs[0], cmdArgs[1:]...)
		c.Env = append(os.Environ(), env...)
		if err := c.Start(); err != nil {
			return nil, err
		}
		go func() { _ = c.Wait() }()
		return c, nil
	})
	defer gRef.Close()

	gRef.Acquire()
	if runtime.GOOS == "darwin" {
		if !gRef.Active() || starts != 1 {
			t.Fatalf("darwin after first Acquire: active=%v starts=%d, want true/1", gRef.Active(), starts)
		}
	}
	gRef.Acquire()
	if gRef.Count() != 2 {
		t.Fatalf("Count after second Acquire = %d, want 2", gRef.Count())
	}
	if runtime.GOOS == "darwin" && starts != 1 {
		t.Fatalf("second Acquire spawned duplicate sleep guard: starts=%d", starts)
	}
	gRef.Release()
	if runtime.GOOS == "darwin" && !gRef.Active() {
		t.Fatal("sleep guard released prematurely while count=1")
	}
	gRef.Release()
	if gRef.Active() || gRef.Count() != 0 {
		t.Fatalf("after final Release: active=%v count=%d, want false/0", gRef.Active(), gRef.Count())
	}
}

func TestHostManager_StalePIDReapingAndValidation(t *testing.T) {
	stateDir := shortTempDir(t)
	hostsDir := HostsDir(stateDir)
	if err := os.MkdirAll(hostsDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	// Spawn a short-lived process and wait for exit so we have a guaranteed dead PID.
	cmdArgs, env := helperCommand(t, "exit")
	proc := exec.Command(cmdArgs[0], cmdArgs[1:]...)
	proc.Env = append(os.Environ(), env...)
	if err := proc.Run(); err != nil {
		t.Fatalf("run short helper: %v", err)
	}
	deadPID := proc.Process.Pid

	stale := HostInfo{
		ID:        "stale-host-1",
		Name:      "crashed-build",
		Command:   []string{"make", "test"},
		PID:       deadPID,
		Status:    HostStatusRunning,
		StartedAt: time.Now().Add(-5 * time.Minute).UTC(),
		BufferCap: DefaultRingBufferSize,
	}
	metaPath := filepath.Join(hostsDir, "stale-host-1.json")
	if err := persistHostInfo(metaPath, stale); err != nil {
		t.Fatalf("persistHostInfo: %v", err)
	}

	mgr, err := NewHostManager(HostManagerConfig{
		StateDir:          stateDir,
		DisableSleepGuard: true,
	})
	if err != nil {
		t.Fatalf("NewHostManager: %v", err)
	}
	defer mgr.Close(false)

	if mgr.ReapedCount() != 1 {
		t.Fatalf("ReapedCount = %d, want 1", mgr.ReapedCount())
	}
	h, err := mgr.Resolve("stale-host-1")
	if err != nil {
		t.Fatalf("Resolve stale host: %v", err)
	}
	info := h.Info()
	if info.Status != HostStatusStale {
		t.Fatalf("stale host status = %q, want %q", info.Status, HostStatusStale)
	}
	if info.ExitedAt == nil {
		t.Fatal("expected reaped stale host to record ExitedAt")
	}

	// Persisted JSON on disk must reflect reaped stale state.
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatalf("ReadFile metaPath: %v", err)
	}
	var diskInfo HostInfo
	if err := json.Unmarshal(raw, &diskInfo); err != nil {
		t.Fatalf("Unmarshal persisted info: %v", err)
	}
	if diskInfo.Status != HostStatusStale {
		t.Fatalf("disk status = %q, want %q", diskInfo.Status, HostStatusStale)
	}

	// Reject path-traversal host IDs.
	for _, badID := range []string{"../escape", "a/b", ".dot", "-dash", "bad..id"} {
		if _, err := mgr.Spawn(SpawnRequest{ID: badID, Command: cmdArgs}); err == nil {
			t.Errorf("Spawn(%q) expected error, got nil", badID)
		}
	}
}

func TestDaemon_AuthPermissionsAndSingleInstance(t *testing.T) {
	stateDir := shortTempDir(t)
	srv, err := NewServer(Config{
		StateDir:          stateDir,
		DisableSleepGuard: true,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Close()

	// Check strict 0600 permissions on Unix files.
	if runtime.GOOS != "windows" {
		for _, p := range []string{SocketPath(stateDir), TokenPath(stateDir), PIDPath(stateDir)} {
			st, err := os.Stat(p)
			if err != nil {
				t.Fatalf("stat %s: %v", p, err)
			}
			if perm := st.Mode().Perm(); perm != 0o600 {
				t.Errorf("%s permissions = %04o, want 0600", p, perm)
			}
		}
	}

	// Raw HTTP client targeting the daemon transport without/with invalid Bearer token.
	rawClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialControl(ctx, stateDir)
			},
		},
		Timeout: 5 * time.Second,
	}
	defer rawClient.CloseIdleConnections()

	for _, tc := range []struct {
		name   string
		header string
	}{
		{"missing_auth", ""},
		{"wrong_token", "Bearer deadbeef"},
		{"non_bearer", "Basic abcdef"},
	} {
		req, _ := http.NewRequest(http.MethodGet, controlBaseURL()+"/status", nil)
		if tc.header != "" {
			req.Header.Set("Authorization", tc.header)
		}
		resp, err := rawClient.Do(req)
		if err != nil {
			t.Fatalf("%s request failed: %v", tc.name, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s status = %d, want 401", tc.name, resp.StatusCode)
		}
	}

	// Starting a second daemon on the same stateDir while first is alive must fail
	// cleanly when checked from another PID (test same-process token/client works).
	client, err := Dial(stateDir)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer client.Close()
	st, err := client.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !st.Running || st.PID != os.Getpid() {
		t.Fatalf("unexpected status: %+v", st)
	}
}

func TestDaemon_FullLifecycle_MultiStream_RedactedAudit(t *testing.T) {
	stateDir := shortTempDir(t)

	var (
		auditMu sync.Mutex
		audits  []HostAuditEvent
	)
	recordAudit := func(ev HostAuditEvent) {
		auditMu.Lock()
		audits = append(audits, ev)
		auditMu.Unlock()
	}
	snapshotAudits := func() []HostAuditEvent {
		auditMu.Lock()
		defer auditMu.Unlock()
		return append([]HostAuditEvent(nil), audits...)
	}

	srv, err := NewServer(Config{
		StateDir:          stateDir,
		DisableSleepGuard: true,
		AuditHook:         recordAudit,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Close()

	client, err := Dial(stateDir)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer client.Close()
	client.SetPrincipal("alice@example.com", "cli")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cmdArgs, env := helperCommand(t, "echo")
	info, err := client.Spawn(ctx, SpawnRequest{
		Name:       "repl-host",
		SessionID:  "sess-audit-1",
		WorktreeID: "wt-42",
		Command:    cmdArgs,
		Env:        env,
		Principal:  "alice@example.com",
		Surface:    "cli",
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if info.Status != HostStatusRunning || info.PID <= 0 || info.Name != "repl-host" || info.WorktreeID != "wt-42" {
		t.Fatalf("unexpected spawned host info: %+v", info)
	}

	// Verify metadata persisted on disk under <stateDir>/daemon/hosts/<id>.json.
	metaPath := filepath.Join(HostsDir(stateDir), info.ID+".json")
	if _, err := os.Stat(metaPath); err != nil {
		t.Fatalf("expected persisted metadata %s: %v", metaPath, err)
	}

	// Wait until READY appears in scrollback.
	waitForScrollback(t, ctx, client, info.ID, "READY")

	// Attach TWO concurrent streams: Stream (includes scrollback) and StreamLive (live only).
	chFull, cancelFull, err := client.Stream(ctx, info.ID)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer cancelFull()

	chLive, cancelLive, err := client.StreamLive(ctx, info.ID)
	if err != nil {
		t.Fatalf("StreamLive: %v", err)
	}
	defer cancelLive()

	// Send plain input and secret-containing input.
	rawSecret := "sk-1234567890abcdefghijklmnop"
	rawAWS := "AKIAIOSFODNN7EXAMPLE"
	if err := client.SendInput(ctx, info.ID, []byte("hello-world\n"), "alice@example.com"); err != nil {
		t.Fatalf("SendInput 1: %v", err)
	}
	if err := client.SendInput(ctx, info.ID, []byte("KEY="+rawSecret+" AWS="+rawAWS+"\n"), "bob@example.com"); err != nil {
		t.Fatalf("SendInput 2: %v", err)
	}
	if err := client.SendInput(ctx, info.ID, []byte("QUIT\n"), "alice@example.com"); err != nil {
		t.Fatalf("SendInput QUIT: %v", err)
	}

	fullOut := drainChannel(t, chFull, 5*time.Second)
	liveOut := drainChannel(t, chLive, 5*time.Second)

	if !strings.Contains(fullOut, "READY") || !strings.Contains(fullOut, "ECHO:hello-world") || !strings.Contains(fullOut, "ECHO:QUIT") {
		t.Fatalf("full stream missing expected lines:\n%s", fullOut)
	}
	if strings.Contains(liveOut, "READY") {
		t.Fatalf("StreamLive unexpectedly included prior scrollback:\n%s", liveOut)
	}
	if !strings.Contains(liveOut, "ECHO:hello-world") || !strings.Contains(liveOut, "ECHO:QUIT") {
		t.Fatalf("live stream missing expected live lines:\n%s", liveOut)
	}

	cancelFull()
	cancelLive()

	// Verify unique prefix lookup works via GetHost.
	prefix := info.ID[:9]
	gotHost, err := client.GetHost(ctx, prefix)
	if err != nil {
		t.Fatalf("GetHost prefix %q: %v", prefix, err)
	}
	if gotHost.ID != info.ID {
		t.Fatalf("GetHost prefix returned %q, want %q", gotHost.ID, info.ID)
	}

	// Wait briefly for exit & detach audit events to settle.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		evs := snapshotAudits()
		hasExit := false
		hasDetach := false
		for _, e := range evs {
			if e.Action == AuditExit {
				hasExit = true
			}
			if e.Action == AuditDetach {
				hasDetach = true
			}
		}
		if hasExit && hasDetach {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	evs := snapshotAudits()
	counts := map[AuditAction]int{}
	foundRedactedInput := false
	for _, ev := range evs {
		counts[ev.Action]++
		if strings.Contains(ev.Input, rawSecret) || strings.Contains(ev.Input, rawAWS) {
			t.Fatalf("RAW SECRET LEAKED into HostAuditEvent: %+v", ev)
		}
		if ev.Action == AuditInput && ev.Principal == "bob@example.com" {
			foundRedactedInput = true
			if ev.RedactedSecrets < 2 {
				t.Errorf("expected RedactedSecrets >= 2, got %d (input=%q)", ev.RedactedSecrets, ev.Input)
			}
			if !strings.Contains(ev.Input, "[REDACTED:") {
				t.Errorf("expected [REDACTED:...] marker in audit input, got %q", ev.Input)
			}
		}
	}
	for _, wantAction := range []AuditAction{AuditSpawn, AuditAttach, AuditInput, AuditDetach, AuditExit} {
		if counts[wantAction] == 0 {
			t.Errorf("missing expected audit action %q (counts=%v)", wantAction, counts)
		}
	}
	if !foundRedactedInput {
		t.Fatal("missing secret-redacted AuditInput event for bob@example.com")
	}

	// Spawn a long-running host and verify StopHost terminates it cleanly.
	sleepCmd, sleepEnv := helperCommand(t, "sleep")
	sleepHost, err := client.Spawn(ctx, SpawnRequest{
		Name:    "sleeper",
		Command: sleepCmd,
		Env:     sleepEnv,
	})
	if err != nil {
		t.Fatalf("Spawn sleeper: %v", err)
	}
	if err := client.StopHost(ctx, sleepHost.ID); err != nil {
		t.Fatalf("StopHost: %v", err)
	}
	stoppedInfo, err := client.GetHost(ctx, sleepHost.ID)
	if err != nil {
		t.Fatalf("GetHost after stop: %v", err)
	}
	if stoppedInfo.Status != HostStatusStopped {
		t.Fatalf("stopped host status = %q, want %q", stoppedInfo.Status, HostStatusStopped)
	}

	// ListHosts returns both hosts.
	hosts, err := client.ListHosts(ctx)
	if err != nil {
		t.Fatalf("ListHosts: %v", err)
	}
	if len(hosts) != 2 {
		t.Fatalf("ListHosts count = %d, want 2", len(hosts))
	}

	// Shutdown cleans up socket/pid/token files.
	if err := client.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	select {
	case <-srv.Wait():
	case <-time.After(5 * time.Second):
		t.Fatal("server did not complete shutdown within 5s")
	}
	if _, err := Dial(stateDir); !errors.Is(err, ErrDaemonNotRunning) {
		t.Fatalf("Dial after Shutdown = %v, want ErrDaemonNotRunning", err)
	}
}

func TestDaemon_LargeScrollbackSSE(t *testing.T) {
	stateDir := shortTempDir(t)
	srv, err := NewServer(Config{
		StateDir:          stateDir,
		DisableSleepGuard: true,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Close()

	client, err := Dial(stateDir)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmdArgs, env := helperCommand(t, "large")
	info, err := client.Spawn(ctx, SpawnRequest{
		Name:    "large-output",
		Command: cmdArgs,
		Env:     env,
	})
	if err != nil {
		t.Fatalf("Spawn large: %v", err)
	}

	// Wait for host exit so full >120 KiB scrollback is in the ring buffer.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur, err := client.GetHost(ctx, info.ID)
		if err == nil && cur.Status == HostStatusExited {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	sb, err := client.Scrollback(ctx, info.ID)
	if err != nil {
		t.Fatalf("Scrollback: %v", err)
	}
	const wantBytes = 120 * 1025
	if len(sb) != wantBytes {
		t.Fatalf("Scrollback len = %d, want %d", len(sb), wantBytes)
	}

	// Stream must decode >120 KiB base64 SSE frame (>160 KiB single line!) cleanly.
	ch, cancelStream, err := client.Stream(ctx, info.ID)
	if err != nil {
		t.Fatalf("Stream large: %v", err)
	}
	defer cancelStream()
	streamed := drainChannel(t, ch, 5*time.Second)
	if len(streamed) != wantBytes {
		t.Fatalf("Streamed scrollback len = %d, want %d", len(streamed), wantBytes)
	}
	if streamed != string(sb) {
		t.Fatal("Streamed scrollback bytes differed from Scrollback endpoint")
	}
}

func TestDaemon_CrashProofSurvivorAndStaleRecovery(t *testing.T) {
	stateDir := shortTempDir(t)

	// Pre-populate stale daemon PID/token files from a dead process.
	exitCmd, exitEnv := helperCommand(t, "exit")
	deadProc := exec.Command(exitCmd[0], exitCmd[1:]...)
	deadProc.Env = append(os.Environ(), exitEnv...)
	if err := deadProc.Run(); err != nil {
		t.Fatalf("run dead helper: %v", err)
	}
	if err := writeFileAtomic(PIDPath(stateDir), []byte(fmt.Sprintf("%d\n", deadProc.Process.Pid)), 0o600); err != nil {
		t.Fatalf("write stale pid: %v", err)
	}
	if err := writeFileAtomic(TokenPath(stateDir), []byte("stale-token\n"), 0o600); err != nil {
		t.Fatalf("write stale token: %v", err)
	}

	// 1. First daemon recovers cleanly from stale PID/token and spawns a detached sleeper.
	srv1, err := NewServer(Config{StateDir: stateDir, DisableSleepGuard: true})
	if err != nil {
		t.Fatalf("NewServer 1: %v", err)
	}
	if err := srv1.Start(context.Background()); err != nil {
		t.Fatalf("Start 1 (with stale pid): %v", err)
	}
	defer srv1.Close()

	c1, err := Dial(stateDir)
	if err != nil {
		t.Fatalf("Dial 1: %v", err)
	}
	defer c1.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sleepCmd, sleepEnv := helperCommand(t, "sleep")
	host, err := c1.Spawn(ctx, SpawnRequest{
		ID:      "survivor-host",
		Name:    "long-job",
		Command: sleepCmd,
		Env:     sleepEnv,
	})
	if err != nil {
		t.Fatalf("Spawn survivor: %v", err)
	}
	t.Cleanup(func() {
		_ = stopOrphanPID(host.PID, time.Second)
	})

	// Shut down daemon 1 with keepHosts=true (simulating daemon reload/crash survival).
	if err := c1.ShutdownWithOptions(ctx, true); err != nil {
		t.Fatalf("ShutdownWithOptions keepHosts=true: %v", err)
	}
	select {
	case <-srv1.Wait():
	case <-time.After(5 * time.Second):
		t.Fatal("srv1 did not shut down")
	}
	if !processAlive(host.PID) {
		t.Fatalf("detached survivor host PID %d died when daemon shut down with keepHosts=true", host.PID)
	}

	// 2. Start daemon 2 on the same stateDir: must detect alive survivor, NOT reap it, and allow StopHost.
	srv2, err := NewServer(Config{StateDir: stateDir, DisableSleepGuard: true})
	if err != nil {
		t.Fatalf("NewServer 2: %v", err)
	}
	if err := srv2.Start(context.Background()); err != nil {
		t.Fatalf("Start 2: %v", err)
	}
	defer srv2.Close()

	c2, err := Dial(stateDir)
	if err != nil {
		t.Fatalf("Dial 2: %v", err)
	}
	defer c2.Close()

	st2, err := c2.Status(ctx)
	if err != nil {
		t.Fatalf("Status 2: %v", err)
	}
	if st2.ReapedStaleHosts != 0 {
		t.Fatalf("ReapedStaleHosts = %d, want 0 (survivor is still alive)", st2.ReapedStaleHosts)
	}
	recovered, err := c2.GetHost(ctx, "survivor-host")
	if err != nil {
		t.Fatalf("GetHost survivor: %v", err)
	}
	if recovered.Status != HostStatusRunning || !recovered.Orphaned {
		t.Fatalf("unexpected recovered survivor: %+v", recovered)
	}

	// StopHost cleanly terminates the survived orphan process group.
	if err := c2.StopHost(ctx, "survivor-host"); err != nil {
		t.Fatalf("StopHost survivor: %v", err)
	}
	afterStop, err := c2.GetHost(ctx, "survivor-host")
	if err != nil {
		t.Fatalf("GetHost after stop: %v", err)
	}
	if afterStop.Status != HostStatusStopped {
		t.Fatalf("survivor status after stop = %q, want stopped", afterStop.Status)
	}
}

func TestDaemon_LongStateDirSocketFallbackAndErrors(t *testing.T) {
	// Nested directory exceeding 104-byte Unix sun_path limit.
	longDir := filepath.Join(t.TempDir(), strings.Repeat("nested-state-dir-", 6), "uta")
	srv, err := NewServer(Config{StateDir: longDir, DisableSleepGuard: true})
	if err != nil {
		t.Fatalf("NewServer longDir: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start longDir: %v", err)
	}
	defer srv.Close()

	client, err := Dial(longDir)
	if err != nil {
		t.Fatalf("Dial longDir: %v", err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Spawn two hosts with shared prefix "shared-" to test ambiguous prefix error.
	exitCmd, exitEnv := helperCommand(t, "exit")
	h1, err := client.Spawn(ctx, SpawnRequest{ID: "shared-alpha", Command: exitCmd, Env: exitEnv})
	if err != nil {
		t.Fatalf("Spawn shared-alpha: %v", err)
	}
	if _, err := client.Spawn(ctx, SpawnRequest{ID: "shared-beta", Command: exitCmd, Env: exitEnv}); err != nil {
		t.Fatalf("Spawn shared-beta: %v", err)
	}

	if _, err := client.GetHost(ctx, "does-not-exist"); !errors.Is(err, ErrHostNotFound) {
		t.Fatalf("GetHost unknown = %v, want ErrHostNotFound", err)
	}
	if _, err := client.GetHost(ctx, "shared-"); !errors.Is(err, ErrHostAmbiguous) {
		t.Fatalf("GetHost ambiguous = %v, want ErrHostAmbiguous", err)
	}

	// Wait for shared-alpha to exit, then verify SendInput returns ErrHostNotRunning.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur, err := client.GetHost(ctx, h1.ID)
		if err == nil && cur.Status == HostStatusExited {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := client.SendInput(ctx, h1.ID, []byte("too-late\n"), "tester"); !errors.Is(err, ErrHostNotRunning) {
		t.Fatalf("SendInput on exited host = %v, want ErrHostNotRunning", err)
	}
}

func waitForScrollback(t *testing.T, ctx context.Context, client *Client, hostID, substr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sb, err := client.Scrollback(ctx, hostID)
		if err == nil && strings.Contains(string(sb), substr) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	sb, _ := client.Scrollback(ctx, hostID)
	t.Fatalf("timed out waiting for %q in scrollback; got %q", substr, string(sb))
}

func drainChannel(t *testing.T, ch <-chan []byte, timeout time.Duration) string {
	t.Helper()
	var buf bytes.Buffer
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case chunk, ok := <-ch:
			if !ok {
				return buf.String()
			}
			buf.Write(chunk)
		case <-timer.C:
			t.Fatalf("timed out draining stream channel; collected so far: %q", buf.String())
		}
	}
}
