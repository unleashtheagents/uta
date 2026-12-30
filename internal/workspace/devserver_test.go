package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/sandbox"
)

// TestDevServer_HelperProcess acts as a portable, zero-dependency fake dev
// server binary invoked via `os.Args[0] -test.run=TestDevServer_HelperProcess`
// when UTA_TEST_DEVSERVER_HELPER=1 is set.
func TestDevServer_HelperProcess(t *testing.T) {
	if os.Getenv("UTA_TEST_DEVSERVER_HELPER") != "1" {
		return
	}

	port := os.Getenv("APP_PORT")
	if port == "" {
		port = os.Getenv("PORT")
	}
	if port == "" {
		fmt.Fprintln(os.Stderr, "missing PORT")
		os.Exit(2)
	}

	// Emit env diagnostics (including secret leak checks) and optionally flood
	// logs > 128 KiB to test the bounded ring buffer.
	fmt.Printf("ENV PORT=%s APP_PORT=%s BASE=%s API_PORT=%s DB_PORT=%s OAI=%s TOK=%s\n",
		os.Getenv("PORT"),
		os.Getenv("APP_PORT"),
		os.Getenv("UTA_WORKER_PORT_BASE"),
		os.Getenv("API_PORT"),
		os.Getenv("DB_PORT"),
		os.Getenv("OPENAI_API_KEY"),
		os.Getenv("UTA_WEB_TOKEN"),
	)
	if os.Getenv("UTA_TEST_FLOOD_LOGS") == "1" {
		line := strings.Repeat("x", 1000)
		for i := 0; i < 200; i++ {
			fmt.Printf("flood-line-%03d %s\n", i, line)
		}
		fmt.Println("FINAL_TAIL_MARKER")
	}

	var probes atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		n := probes.Add(1)
		if n < 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("warming up"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "hello-port-%s", port)
	})

	srv := &http.Server{
		Addr:    "127.0.0.1:" + port,
		Handler: mux,
	}
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, "server err:", err)
		os.Exit(1)
	}
	os.Exit(0)
}

func devServerHelperCommand() string {
	exe, err := os.Executable()
	if err != nil {
		exe = os.Args[0]
	}
	return fmt.Sprintf("%q -test.run=^TestDevServer_HelperProcess$", exe)
}

func TestDevServer_UntrustedAndTamperedBlocked(t *testing.T) {
	t.Setenv(sandbox.TrustRepoEnv, "")
	utaHome := t.TempDir()
	repoDir := t.TempDir()
	workdir := t.TempDir()

	if err := os.MkdirAll(filepath.Join(repoDir, ".uta"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgYAML := []byte(fmt.Sprintf("run:\n  command: %q\n  health_path: /health\n", devServerHelperCommand()))
	if err := os.WriteFile(WorkspaceConfigPath(repoDir), cfgYAML, 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := NewDevServerManager()
	defer mgr.StopAll()

	// 1. Untrusted start must fail closed.
	_, err := mgr.Start(context.Background(), DevServerStartRequest{
		WorktreeID: "wt-untrusted",
		Workdir:    workdir,
		RepoDir:    repoDir,
		UTAHome:    utaHome,
	})
	if !errors.Is(err, ErrWorkspaceConfigUntrusted) {
		t.Fatalf("expected ErrWorkspaceConfigUntrusted, got %v", err)
	}

	// 2. Trust v1, then tamper file on disk -> start must still fail closed.
	h1 := WorkspaceScriptHash(cfgYAML)
	if err := TrustWorkspaceConfig(repoDir, utaHome, h1); err != nil {
		t.Fatalf("TrustWorkspaceConfig: %v", err)
	}
	tampered := []byte("run:\n  command: echo pwned\n")
	if err := os.WriteFile(WorkspaceConfigPath(repoDir), tampered, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = mgr.Start(context.Background(), DevServerStartRequest{
		WorktreeID: "wt-tampered",
		Workdir:    workdir,
		RepoDir:    repoDir,
		UTAHome:    utaHome,
	})
	if !errors.Is(err, ErrWorkspaceConfigUntrusted) {
		t.Fatalf("expected ErrWorkspaceConfigUntrusted after file tamper, got %v", err)
	}
}

func TestDevServer_StartHealthPollPortsScrubbedLogsAndStopAll(t *testing.T) {
	t.Setenv(sandbox.TrustRepoEnv, "")
	t.Setenv("OPENAI_API_KEY", "sk-devserver-secret-leak")
	t.Setenv("UTA_WEB_TOKEN", "tok-devserver-secret-leak")

	utaHome := t.TempDir()
	repoDir := t.TempDir()
	wt1Dir := t.TempDir()
	wt2Dir := t.TempDir()

	if err := os.MkdirAll(filepath.Join(repoDir, ".uta"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgYAML := []byte(fmt.Sprintf(`
ports:
  - API_PORT
  - DB_PORT
run:
  command: %q
  port_env: APP_PORT
  health_path: /health
  ready_timeout_seconds: 15
`, devServerHelperCommand()))
	if err := os.WriteFile(WorkspaceConfigPath(repoDir), cfgYAML, 0o644); err != nil {
		t.Fatal(err)
	}

	spec, found, err := LoadWorkspaceConfig(repoDir)
	if err != nil || !found {
		t.Fatalf("LoadWorkspaceConfig: found=%v err=%v", found, err)
	}
	if err := TrustWorkspaceConfig(repoDir, utaHome, spec.Hash); err != nil {
		t.Fatalf("TrustWorkspaceConfig: %v", err)
	}

	mgr := NewDevServerManager()
	defer mgr.StopAll()

	// Use a short-lived request context for Start and cancel it immediately after
	// Start succeeds to verify the managed server outlives the HTTP request ctx!
	reqCtx, reqCancel := context.WithTimeout(context.Background(), 15*time.Second)
	info1, err := mgr.Start(reqCtx, DevServerStartRequest{
		WorktreeID: "wt-alpha",
		Workdir:    wt1Dir,
		RepoDir:    repoDir,
		UTAHome:    utaHome,
		Spec:       spec,
		PortBase:   23400,
		ExtraEnv: []string{
			"UTA_TEST_DEVSERVER_HELPER=1",
			"UTA_TEST_FLOOD_LOGS=1",
		},
	})
	reqCancel() // simulate HTTP response finished
	if err != nil {
		t.Fatalf("Start wt-alpha: %v", err)
	}

	if info1.Status != DevServerStatusRunning {
		t.Fatalf("info1.Status = %q, want %q", info1.Status, DevServerStatusRunning)
	}
	if info1.Port <= 0 || info1.PID <= 0 {
		t.Fatalf("expected valid Port and PID, got %#v", info1)
	}
	if info1.URL != fmt.Sprintf("http://127.0.0.1:%d", info1.Port) {
		t.Fatalf("unexpected URL %q", info1.URL)
	}

	// Verify server stays alive after reqCtx cancel and serves HTTP on loopback.
	resp, err := http.Get(info1.URL + "/")
	if err != nil {
		t.Fatalf("GET %s: %v", info1.URL, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if want := fmt.Sprintf("hello-port-%d", info1.Port); string(body) != want {
		t.Fatalf("response body = %q, want %q", string(body), want)
	}

	// Verify bounded 128 KiB log tail retains recent marker and drops oldest flood lines.
	allLogs := mgr.Logs("wt-alpha", 0)
	joined := strings.Join(allLogs, "\n")
	if len(joined) > DevServerMaxLogBytes {
		t.Fatalf("log tail exceeded 128 KiB cap: got %d bytes", len(joined))
	}
	if !strings.Contains(joined, "FINAL_TAIL_MARKER") {
		t.Fatalf("expected FINAL_TAIL_MARKER in log tail, got %d lines", len(allLogs))
	}
	if strings.Contains(joined, "flood-line-000") {
		t.Fatal("expected oldest flood-line-000 to be evicted from 128 KiB ring buffer")
	}
	last2 := mgr.Logs("wt-alpha", 2)
	if len(last2) > 2 || len(last2) == 0 {
		t.Fatalf("Logs(maxLines=2) returned %d lines: %v", len(last2), last2)
	}

	// Start a second worktree (without flooding logs) to verify env injection,
	// secret scrubbing, distinct ports, Info(), and List().
	info2, err := mgr.Start(context.Background(), DevServerStartRequest{
		WorktreeID: "wt-beta",
		Workdir:    wt2Dir,
		RepoDir:    repoDir,
		UTAHome:    utaHome,
		Spec:       spec,
		PortBase:   23450,
		ExtraEnv:   []string{"UTA_TEST_DEVSERVER_HELPER=1"},
	})
	if err != nil {
		t.Fatalf("Start wt-beta: %v", err)
	}
	if info2.Port == info1.Port {
		t.Fatalf("expected distinct ports for wt-alpha and wt-beta, both got %d", info1.Port)
	}

	betaLogs := strings.Join(mgr.Logs("wt-beta", 20), "\n")
	wantEnvLine := fmt.Sprintf("ENV PORT=%d APP_PORT=%d BASE=23450 API_PORT=23450 DB_PORT=23451 OAI= TOK=", info2.Port, info2.Port)
	if !strings.Contains(betaLogs, wantEnvLine) {
		t.Fatalf("expected %q in wt-beta logs, got:\n%s", wantEnvLine, betaLogs)
	}

	gotInfo, ok := mgr.Info("wt-beta")
	if !ok || gotInfo.Port != info2.Port {
		t.Fatalf("Info(wt-beta) = (%#v, %v)", gotInfo, ok)
	}
	list := mgr.List()
	if len(list) != 2 || list[0].WorktreeID != "wt-alpha" || list[1].WorktreeID != "wt-beta" {
		t.Fatalf("unexpected List(): %#v", list)
	}

	// StopAll cleanly kills both servers.
	mgr.StopAll()
	for _, id := range []string{"wt-alpha", "wt-beta"} {
		inf, ok := mgr.Info(id)
		if !ok || inf.Status != DevServerStatusStopped {
			t.Fatalf("expected %s stopped after StopAll, got (%#v, %v)", id, inf, ok)
		}
	}
}

func TestDevServer_StopKillsEntireProcessGroupNoOrphans(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process-group orphan check runs on Unix")
	}
	t.Setenv(sandbox.TrustRepoEnv, "1")

	workdir := t.TempDir()
	childPIDFile := filepath.Join(workdir, "child.pid")
	spec := &WorkspaceLifecycleSpec{
		Run: &WorkspaceRunSpec{
			Command: fmt.Sprintf("sleep 60 & echo $! > %q; wait", childPIDFile),
		},
	}

	mgr := NewDevServerManager()
	defer mgr.StopAll()

	info, err := mgr.Start(context.Background(), DevServerStartRequest{
		WorktreeID: "wt-pgroup",
		Workdir:    workdir,
		RepoDir:    workdir,
		Spec:       spec,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Wait until the shell has written the grandchild's PID.
	var childPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		raw, rerr := os.ReadFile(childPIDFile)
		if rerr == nil {
			if n, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && n > 0 {
				childPID = n
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if childPID <= 0 {
		t.Fatal("grandchild process did not write its PID")
	}
	if !pidAlive(childPID) {
		t.Fatalf("expected grandchild PID %d to be alive before Stop", childPID)
	}

	if err := mgr.Stop("wt-pgroup"); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// Both the direct shell and its backgrounded grandchild must be terminated.
	checkDeadline := time.Now().Add(2 * time.Second)
	for (pidAlive(info.PID) || pidAlive(childPID)) && time.Now().Before(checkDeadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if pidAlive(info.PID) {
		t.Fatalf("devserver leader PID %d survived Stop", info.PID)
	}
	if pidAlive(childPID) {
		t.Fatalf("ORPHAN LEAK: background grandchild PID %d survived Stop", childPID)
	}
}
