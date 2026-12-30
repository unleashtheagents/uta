package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/unleashtheagents/uta/internal/sandbox"
)

const (
	// DevServerStatusStarting indicates the process has launched and readiness
	// health_path polling is in progress.
	DevServerStatusStarting = "starting"
	// DevServerStatusRunning indicates the dev server is live (and passed
	// health_path if configured).
	DevServerStatusRunning = "running"
	// DevServerStatusStopped indicates the dev server was stopped cleanly or
	// exited with status 0.
	DevServerStatusStopped = "stopped"
	// DevServerStatusFailed indicates startup or runtime failure.
	DevServerStatusFailed = "failed"

	// DevServerMaxLogBytes bounds the per-worktree stdout/stderr ring buffer
	// retained in memory (128 KiB).
	DevServerMaxLogBytes = 128 * 1024

	devServerStopGrace = 1500 * time.Millisecond
)

// DevServerStartRequest configures DevServerManager.Start.
type DevServerStartRequest struct {
	WorktreeID string
	Workdir    string
	RepoDir    string
	UTAHome    string
	Spec       *WorkspaceLifecycleSpec
	PortBase   int
	ExtraEnv   []string
}

// DevServerInfo describes a managed per-worktree dev server.
type DevServerInfo struct {
	WorktreeID string    `json:"worktree_id"`
	Workdir    string    `json:"workdir"`
	Command    string    `json:"command"`
	Port       int       `json:"port"`
	URL        string    `json:"url"`
	PID        int       `json:"pid"`
	Status     string    `json:"status"`
	StartedAt  time.Time `json:"started_at"`
	Error      string    `json:"error,omitempty"`
}

type managedDevServer struct {
	mu       sync.Mutex
	info     DevServerInfo
	cmd      *exec.Cmd
	confined *sandbox.Command
	cancel   context.CancelFunc
	logs     *tailLogBuffer
	done     chan struct{}
	stopping atomic.Bool
}

func (s *managedDevServer) snapshot() DevServerInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info
}

// DevServerManager supervises live per-worktree dev servers with content-hash
// trust enforcement, loopback port allocation, process-group isolation,
// bounded 128 KiB log tails, and optional loopback health_path polling.
type DevServerManager struct {
	mu        sync.Mutex
	servers   map[string]*managedDevServer
	usedPorts map[int]string
}

// NewDevServerManager returns a ready-to-use DevServerManager.
func NewDevServerManager() *DevServerManager {
	return &DevServerManager{
		servers:   make(map[string]*managedDevServer),
		usedPorts: make(map[int]string),
	}
}

func (m *DevServerManager) ensureInitLocked() {
	if m.servers == nil {
		m.servers = make(map[string]*managedDevServer)
	}
	if m.usedPorts == nil {
		m.usedPorts = make(map[int]string)
	}
}

// Start verifies the .uta/workspace.yaml trust hash, allocates a free loopback
// port, injects PORT, UTA_WORKER_PORT_BASE, and declared ports env vars,
// launches the dev server via sandbox.Current() + scrubbed env in its own
// process group, captures a bounded 128 KiB log tail, and optionally polls
// loopback health_path until ready.
func (m *DevServerManager) Start(ctx context.Context, req DevServerStartRequest) (*DevServerInfo, error) {
	wtID := strings.TrimSpace(req.WorktreeID)
	if wtID == "" {
		return nil, errors.New("workspace: devserver WorktreeID is required")
	}
	if strings.TrimSpace(req.Workdir) == "" {
		return nil, errors.New("workspace: devserver Workdir is required")
	}
	dir, err := realPath(req.Workdir)
	if err != nil {
		return nil, fmt.Errorf("workspace: resolve devserver workdir %s: %w", req.Workdir, err)
	}
	if st, serr := os.Stat(dir); serr != nil || !st.IsDir() {
		return nil, fmt.Errorf("workspace: devserver workdir %s is not a directory", dir)
	}

	repoDir := strings.TrimSpace(req.RepoDir)
	if repoDir == "" {
		repoDir = dir
	}

	spec := req.Spec
	if spec == nil {
		loaded, found, lerr := LoadWorkspaceConfig(dir)
		if lerr != nil {
			return nil, lerr
		}
		if !found && repoDir != dir {
			loaded, found, lerr = LoadWorkspaceConfig(repoDir)
			if lerr != nil {
				return nil, lerr
			}
		}
		if !found {
			return nil, fmt.Errorf("workspace: no %s found for worktree %s", WorkspaceConfigRelPath, wtID)
		}
		spec = loaded
	} else {
		if err := spec.Validate(); err != nil {
			return nil, err
		}
	}
	if !spec.HasRun() {
		return nil, fmt.Errorf("workspace: %s has no run.command configured", WorkspaceConfigRelPath)
	}

	healthPath, err := normalizeHealthPath(spec.Run.HealthPath)
	if err != nil {
		return nil, err
	}

	// Verify content-hash trust BEFORE stopping anything or allocating ports.
	if _, err := verifyWorkspaceLifecycleTrust(dir, repoDir, req.UTAHome, spec); err != nil {
		return nil, err
	}

	// Stop any existing server for this worktree before starting a fresh one.
	_ = m.Stop(wtID)

	portEnvName := spec.Run.EffectivePortEnv()
	primaryPort, portBase, err := m.allocateServerPort(wtID, req.PortBase, spec.Run.DefaultPort, portEnvName, spec.Ports)
	if err != nil {
		return nil, err
	}

	// Build deterministic injected env vars.
	injectEnv := make([]string, 0, len(req.ExtraEnv)+len(spec.Ports)+8)
	injectEnv = append(injectEnv, ScrubLifecycleEnv(req.ExtraEnv)...)
	injectEnv = append(injectEnv,
		"GIT_TERMINAL_PROMPT=0",
		"UTA_WORKSPACE="+dir,
		sandbox.MainWorkdirEnv+"="+repoDir,
		"UTA_WORKTREE_ID="+wtID,
	)
	if len(spec.Ports) > 0 {
		portPairs, _ := AllocateWorkspacePorts(portBase, spec.Ports)
		injectEnv = append(injectEnv, portPairs...)
	}
	injectEnv = append(injectEnv,
		"UTA_WORKER_PORT_BASE="+strconv.Itoa(portBase),
		"PORT="+strconv.Itoa(primaryPort),
	)
	if portEnvName != "PORT" {
		injectEnv = append(injectEnv, portEnvName+"="+strconv.Itoa(primaryPort))
	}

	// Long-lived process context is owned by the manager so cancelling an HTTP
	// request context after Start returns does not kill the running dev server.
	procCtx, procCancel := context.WithCancel(context.Background())
	shell, flag := lifecycleShell()
	runCmd := strings.TrimSpace(spec.Run.Command)

	var (
		cmd      *exec.Cmd
		confined *sandbox.Command
	)
	if sb := sandbox.Current(); sb != nil {
		sc, serr := sb.Command(procCtx, dir, injectEnv, shell, flag, runCmd)
		if serr != nil {
			procCancel()
			m.releasePort(primaryPort, wtID)
			return nil, fmt.Errorf("workspace: sandbox prepare devserver: %w", serr)
		}
		confined = sc
		cmd = sc.Cmd
	} else {
		cmd = exec.CommandContext(procCtx, shell, flag, runCmd)
		cmd.Dir = dir
	}

	if cmd.Env == nil {
		cmd.Env = mergeLifecycleEnv(ScrubLifecycleEnv(os.Environ()), injectEnv)
	} else {
		cmd.Env = mergeLifecycleEnv(ScrubLifecycleEnv(cmd.Env), injectEnv)
	}
	prepareDevServerProcessGroup(cmd)
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = 2 * time.Second
	}

	logs := newTailLogBuffer(DevServerMaxLogBytes)
	cmd.Stdout = logs
	cmd.Stderr = logs

	now := time.Now().UTC()
	initialStatus := DevServerStatusRunning
	if healthPath != "" {
		initialStatus = DevServerStatusStarting
	}

	srv := &managedDevServer{
		info: DevServerInfo{
			WorktreeID: wtID,
			Workdir:    dir,
			Command:    runCmd,
			Port:       primaryPort,
			URL:        fmt.Sprintf("http://127.0.0.1:%d", primaryPort),
			Status:     initialStatus,
			StartedAt:  now,
		},
		cmd:      cmd,
		confined: confined,
		cancel:   procCancel,
		logs:     logs,
		done:     make(chan struct{}),
	}

	if err := cmd.Start(); err != nil {
		procCancel()
		if confined != nil {
			confined.Release()
		}
		m.releasePort(primaryPort, wtID)
		return nil, fmt.Errorf("workspace: start devserver %q: %w", runCmd, err)
	}
	srv.info.PID = cmd.Process.Pid

	m.mu.Lock()
	m.ensureInitLocked()
	m.servers[wtID] = srv
	m.mu.Unlock()

	go m.waitLoop(wtID, srv)

	if healthPath != "" {
		if ctx == nil {
			ctx = context.Background()
		}
		readyTimeout := spec.Run.ReadyTimeout()
		if herr := waitForDevServerHealth(ctx, srv, primaryPort, healthPath, readyTimeout); herr != nil {
			srv.mu.Lock()
			srv.info.Status = DevServerStatusFailed
			srv.info.Error = herr.Error()
			srv.mu.Unlock()
			m.stopServer(wtID, srv, false)
			infoCopy := srv.snapshot()
			return &infoCopy, herr
		}
		srv.mu.Lock()
		if srv.info.Status == DevServerStatusStarting {
			srv.info.Status = DevServerStatusRunning
		}
		srv.mu.Unlock()
	}

	infoCopy := srv.snapshot()
	return &infoCopy, nil
}

func (m *DevServerManager) waitLoop(wtID string, srv *managedDevServer) {
	waitErr := srv.cmd.Wait()
	srv.cancel()
	if srv.confined != nil {
		srv.confined.Release()
	}

	srv.mu.Lock()
	if srv.stopping.Load() {
		if srv.info.Status != DevServerStatusFailed {
			srv.info.Status = DevServerStatusStopped
		}
	} else if waitErr != nil {
		srv.info.Status = DevServerStatusFailed
		if srv.info.Error == "" {
			srv.info.Error = waitErr.Error()
		}
	} else {
		srv.info.Status = DevServerStatusStopped
	}
	port := srv.info.Port
	srv.mu.Unlock()

	m.releasePort(port, wtID)
	close(srv.done)
}

// Stop terminates the dev server for wtID and its entire process group cleanly.
// Calling Stop for a worktree with no running server is a safe no-op.
func (m *DevServerManager) Stop(wtID string) error {
	wtID = strings.TrimSpace(wtID)
	if wtID == "" {
		return nil
	}
	m.mu.Lock()
	srv := m.servers[wtID]
	m.mu.Unlock()
	if srv == nil {
		return nil
	}
	return m.stopServer(wtID, srv, true)
}

func (m *DevServerManager) stopServer(wtID string, srv *managedDevServer, markStopped bool) error {
	srv.stopping.Store(true)
	srv.mu.Lock()
	pid := srv.info.PID
	port := srv.info.Port
	srv.mu.Unlock()

	var killErr error
	select {
	case <-srv.done:
		// Process leader already exited; still ensure no stray grandchildren
		// survive in the process group.
		killErr = killDevServerProcessGroup(pid, 200*time.Millisecond, nil)
	default:
		killErr = killDevServerProcessGroup(pid, devServerStopGrace, srv.done)
	}
	srv.cancel()

	srv.mu.Lock()
	if markStopped && srv.info.Status != DevServerStatusFailed {
		srv.info.Status = DevServerStatusStopped
	}
	srv.mu.Unlock()

	m.releasePort(port, wtID)
	return killErr
}

// StopAll terminates every managed dev server and its process group cleanly.
func (m *DevServerManager) StopAll() {
	m.mu.Lock()
	snapshot := make([]struct {
		id  string
		srv *managedDevServer
	}, 0, len(m.servers))
	for id, srv := range m.servers {
		snapshot = append(snapshot, struct {
			id  string
			srv *managedDevServer
		}{id: id, srv: srv})
	}
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, item := range snapshot {
		wg.Add(1)
		go func(id string, srv *managedDevServer) {
			defer wg.Done()
			_ = m.stopServer(id, srv, true)
		}(item.id, item.srv)
	}
	wg.Wait()
}

// Info returns a snapshot of the dev server state for wtID, if known.
func (m *DevServerManager) Info(wtID string) (*DevServerInfo, bool) {
	m.mu.Lock()
	srv := m.servers[strings.TrimSpace(wtID)]
	m.mu.Unlock()
	if srv == nil {
		return nil, false
	}
	cp := srv.snapshot()
	return &cp, true
}

// List returns snapshots of all tracked dev servers sorted by WorktreeID.
func (m *DevServerManager) List() []DevServerInfo {
	m.mu.Lock()
	srvs := make([]*managedDevServer, 0, len(m.servers))
	for _, srv := range m.servers {
		srvs = append(srvs, srv)
	}
	m.mu.Unlock()

	out := make([]DevServerInfo, 0, len(srvs))
	for _, srv := range srvs {
		out = append(out, srv.snapshot())
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].WorktreeID < out[j].WorktreeID
	})
	return out
}

// Logs returns up to maxLines trailing lines from the bounded 128 KiB
// stdout/stderr buffer for wtID. If maxLines <= 0, all buffered lines are
// returned. Returns nil if wtID is unknown.
func (m *DevServerManager) Logs(wtID string, maxLines int) []string {
	m.mu.Lock()
	srv := m.servers[strings.TrimSpace(wtID)]
	m.mu.Unlock()
	if srv == nil {
		return nil
	}
	return srv.logs.Lines(maxLines)
}

func (m *DevServerManager) allocateServerPort(wtID string, reqPortBase, defaultPort int, portEnvName string, declaredPorts []string) (primaryPort, portBase int, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureInitLocked()

	tryReserve := func(candidate int) bool {
		if candidate <= 0 || candidate > 65535 {
			return false
		}
		if owner, used := m.usedPorts[candidate]; used && owner != wtID {
			return false
		}
		if !isLoopbackPortFree(candidate) {
			return false
		}
		m.usedPorts[candidate] = wtID
		return true
	}

	portEnvIdx := -1
	for i, name := range declaredPorts {
		if strings.TrimSpace(name) == portEnvName {
			portEnvIdx = i
			break
		}
	}

	// Build candidate list in preference order.
	var candidates []int
	if reqPortBase > 0 {
		switch {
		case portEnvIdx >= 0:
			candidates = append(candidates, reqPortBase+portEnvIdx)
		case len(declaredPorts) == 0:
			candidates = append(candidates, reqPortBase)
		default:
			// Avoid colliding with declaredPorts[0..len-1] starting at reqPortBase.
			candidates = append(candidates, reqPortBase+len(declaredPorts))
		}
		for off := 1; off <= 16; off++ {
			candidates = append(candidates, reqPortBase+len(declaredPorts)+off)
		}
	} else if defaultPort > 0 {
		candidates = append(candidates, defaultPort)
	}

	for _, c := range candidates {
		if tryReserve(c) {
			primaryPort = c
			break
		}
	}

	if primaryPort == 0 {
		for range 16 {
			p, perr := allocateEphemeralLoopbackPort()
			if perr != nil {
				return 0, 0, fmt.Errorf("workspace: allocate loopback port: %w", perr)
			}
			if owner, used := m.usedPorts[p]; !used || owner == wtID {
				m.usedPorts[p] = wtID
				primaryPort = p
				break
			}
		}
	}
	if primaryPort == 0 {
		return 0, 0, errors.New("workspace: could not allocate a free loopback port")
	}

	if reqPortBase > 0 {
		portBase = reqPortBase
	} else if len(declaredPorts) > 0 && portEnvIdx < 0 && primaryPort+len(declaredPorts) < 65535 {
		// Keep declared ports distinct from PORT while staying deterministic
		// relative to UTA_WORKER_PORT_BASE.
		portBase = primaryPort + 1
	} else {
		portBase = primaryPort
	}
	return primaryPort, portBase, nil
}

func (m *DevServerManager) releasePort(port int, wtID string) {
	if port <= 0 {
		return
	}
	m.mu.Lock()
	if m.usedPorts != nil && m.usedPorts[port] == wtID {
		delete(m.usedPorts, port)
	}
	m.mu.Unlock()
}

func isLoopbackPortFree(port int) bool {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

func allocateEphemeralLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	addr := ln.Addr().(*net.TCPAddr)
	port := addr.Port
	_ = ln.Close()
	return port, nil
}

func waitForDevServerHealth(ctx context.Context, srv *managedDevServer, port int, healthPath string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = DefaultDevServerReadyTimeout
	}
	pollCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	targetAddr := fmt.Sprintf("127.0.0.1:%d", port)
	dialer := &net.Dialer{Timeout: 1 * time.Second}
	client := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			// Pin connections strictly to the allocated loopback port.
			DialContext: func(dctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(dctx, "tcp", targetAddr)
			},
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	healthURL := fmt.Sprintf("http://127.0.0.1:%d%s", port, healthPath)
	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()

	probe := func() bool {
		req, err := http.NewRequestWithContext(pollCtx, http.MethodGet, healthURL, nil)
		if err != nil {
			return false
		}
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return resp.StatusCode >= 200 && resp.StatusCode < 400
	}

	if probe() {
		return nil
	}

	for {
		select {
		case <-srv.done:
			tail := strings.Join(srv.logs.Lines(15), "\n")
			if tail != "" {
				return fmt.Errorf("workspace: devserver exited before %s became ready\n%s", healthPath, tail)
			}
			return fmt.Errorf("workspace: devserver exited before %s became ready", healthPath)
		case <-pollCtx.Done():
			tail := strings.Join(srv.logs.Lines(15), "\n")
			if errors.Is(ctx.Err(), context.Canceled) {
				return fmt.Errorf("workspace: devserver readiness wait canceled: %w", ctx.Err())
			}
			if tail != "" {
				return fmt.Errorf("workspace: devserver failed health check %s within %s\n%s", healthURL, timeout, tail)
			}
			return fmt.Errorf("workspace: devserver failed health check %s within %s", healthURL, timeout)
		case <-ticker.C:
			if probe() {
				return nil
			}
		}
	}
}

// tailLogBuffer is a thread-safe sliding byte buffer capped at maxBytes.
type tailLogBuffer struct {
	mu       sync.Mutex
	maxBytes int
	buf      []byte
}

func newTailLogBuffer(maxBytes int) *tailLogBuffer {
	if maxBytes <= 0 {
		maxBytes = DevServerMaxLogBytes
	}
	return &tailLogBuffer{maxBytes: maxBytes}
}

func (b *tailLogBuffer) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(p) >= b.maxBytes {
		b.buf = append(b.buf[:0], p[len(p)-b.maxBytes:]...)
		return len(p), nil
	}
	overflow := len(b.buf) + len(p) - b.maxBytes
	if overflow > 0 {
		copy(b.buf, b.buf[overflow:])
		b.buf = b.buf[:len(b.buf)-overflow]
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *tailLogBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.buf)
}

func (b *tailLogBuffer) Lines(maxLines int) []string {
	b.mu.Lock()
	raw := string(b.buf)
	b.mu.Unlock()

	if raw == "" {
		return nil
	}
	raw = strings.TrimSuffix(raw, "\n")
	parts := strings.Split(raw, "\n")
	for i := range parts {
		parts[i] = strings.TrimSuffix(parts[i], "\r")
	}
	if maxLines > 0 && len(parts) > maxLines {
		parts = parts[len(parts)-maxLines:]
	}
	out := make([]string, len(parts))
	copy(out, parts)
	return out
}
