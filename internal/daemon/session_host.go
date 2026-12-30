package daemon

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
	"time"

	"github.com/google/uuid"

	"github.com/unleashtheagents/uta/internal/redact"
)

var (
	// ErrHostNotFound indicates no host matched the requested ID or prefix.
	ErrHostNotFound = errors.New("session host not found")
	// ErrHostAmbiguous indicates a host ID prefix matched more than one host.
	ErrHostAmbiguous = errors.New("session host id prefix is ambiguous")
	// ErrHostNotRunning indicates an operation requires a running host.
	ErrHostNotRunning = errors.New("session host is not running")
)

// HostStatus represents the lifecycle state of a detached session host.
type HostStatus string

const (
	HostStatusRunning HostStatus = "running"
	HostStatusExited  HostStatus = "exited"
	HostStatusStopped HostStatus = "stopped"
	HostStatusFailed  HostStatus = "failed"
	HostStatusStale   HostStatus = "stale"
)

// AuditAction enumerates auditable session host lifecycle & I/O events.
type AuditAction string

const (
	AuditSpawn  AuditAction = "spawn"
	AuditAttach AuditAction = "attach"
	AuditDetach AuditAction = "detach"
	AuditInput  AuditAction = "input"
	AuditExit   AuditAction = "exit"
)

// HostAuditEvent is delivered to AuditHook for every lifecycle transition and
// keystroke/stdin write so terminal activity can be cryptographically sealed
// into uta's compliance ledger. Sensitive payloads are always scrubbed via
// internal/redact before leaving the host.
type HostAuditEvent struct {
	Timestamp       time.Time   `json:"timestamp"`
	Action          AuditAction `json:"action"`
	HostID          string      `json:"host_id"`
	HostName        string      `json:"host_name,omitempty"`
	SessionID       string      `json:"session_id,omitempty"`
	PID             int         `json:"pid,omitempty"`
	Principal       string      `json:"principal,omitempty"`
	Surface         string      `json:"surface,omitempty"`
	Command         []string    `json:"command,omitempty"`
	Workdir         string      `json:"workdir,omitempty"`
	Input           string      `json:"input,omitempty"`
	InputBytes      int         `json:"input_bytes,omitempty"`
	RedactedSecrets int         `json:"redacted_secrets,omitempty"`
	ExitCode        *int        `json:"exit_code,omitempty"`
	Error           string      `json:"error,omitempty"`
}

// AuditHook receives redacted audit events for every host lifecycle event and
// manual stdin input. Implementations must be concurrency-safe.
type AuditHook func(HostAuditEvent)

// HostInfo is the persisted and API-visible metadata for a session host.
type HostInfo struct {
	ID          string            `json:"id"`
	Name        string            `json:"name,omitempty"`
	SessionID   string            `json:"session_id,omitempty"`
	WorktreeID  string            `json:"worktree_id,omitempty"`
	Command     []string          `json:"command"`
	Workdir     string            `json:"workdir,omitempty"`
	PID         int               `json:"pid"`
	Status      HostStatus        `json:"status"`
	ExitCode    *int              `json:"exit_code,omitempty"`
	Error       string            `json:"error,omitempty"`
	StartedAt   time.Time         `json:"started_at"`
	ExitedAt    *time.Time        `json:"exited_at,omitempty"`
	BufferBytes int               `json:"buffer_bytes"`
	BufferCap   int               `json:"buffer_cap"`
	TotalBytes  uint64            `json:"total_bytes"`
	Subscribers int               `json:"subscribers"`
	Principal   string            `json:"principal,omitempty"`
	Orphaned    bool              `json:"orphaned,omitempty"`
	Meta        map[string]string `json:"meta,omitempty"`
}

// SpawnRequest describes a new detached session host to start.
type SpawnRequest struct {
	ID         string            `json:"id,omitempty"`
	Name       string            `json:"name,omitempty"`
	SessionID  string            `json:"session_id,omitempty"`
	WorktreeID string            `json:"worktree_id,omitempty"`
	Command    []string          `json:"command"`
	Workdir    string            `json:"workdir,omitempty"`
	Env        []string          `json:"env,omitempty"`
	BufferSize int               `json:"buffer_size,omitempty"`
	Principal  string            `json:"principal,omitempty"`
	Surface    string            `json:"surface,omitempty"`
	Meta       map[string]string `json:"meta,omitempty"`
}

// SessionHost manages one detached child process, its bounded ring-buffered
// output fan-out, live stdin writes, persisted metadata, and audit hook.
type SessionHost struct {
	mu            sync.RWMutex
	info          HostInfo
	cmd           *exec.Cmd
	ring          *RingBuffer
	done          chan struct{}
	stopRequested bool
	orphan        bool

	stdinMu sync.Mutex
	stdin   io.WriteCloser

	metaPath  string
	auditHook AuditHook
}

// Info returns a snapshot copy of the host's current metadata and ring stats.
func (h *SessionHost) Info() HostInfo {
	h.mu.Lock()
	// Refresh orphan liveness on read if it was recovered alive from a prior daemon.
	if h.orphan && h.info.Status == HostStatusRunning && !processAlive(h.info.PID) {
		now := time.Now().UTC()
		h.info.Status = HostStatusExited
		h.info.ExitedAt = &now
		snapshot := cloneHostInfo(h.info, h.ring)
		h.mu.Unlock()
		_ = persistHostInfo(h.metaPath, snapshot)
		return snapshot
	}
	snapshot := cloneHostInfo(h.info, h.ring)
	h.mu.Unlock()
	return snapshot
}

func cloneHostInfo(info HostInfo, ring *RingBuffer) HostInfo {
	cp := info
	if len(info.Command) > 0 {
		cp.Command = append([]string(nil), info.Command...)
	}
	if info.ExitCode != nil {
		v := *info.ExitCode
		cp.ExitCode = &v
	}
	if info.ExitedAt != nil {
		t := *info.ExitedAt
		cp.ExitedAt = &t
	}
	if len(info.Meta) > 0 {
		cp.Meta = make(map[string]string, len(info.Meta))
		for k, v := range info.Meta {
			cp.Meta[k] = v
		}
	}
	if ring != nil {
		cp.BufferBytes = ring.Len()
		cp.BufferCap = ring.Cap()
		cp.TotalBytes = ring.TotalWritten()
		cp.Subscribers = ring.SubscriberCount()
	}
	return cp
}

// Scrollback returns the exact ordered scrollback bytes currently held in the
// host's ring buffer.
func (h *SessionHost) Scrollback() []byte {
	if h.ring == nil {
		return nil
	}
	return h.ring.Snapshot()
}

// Subscribe attaches a listener to this host's ring buffer, emitting attach
// and detach audit events automatically.
func (h *SessionHost) Subscribe(principal, surface string) (snapshot []byte, ch <-chan []byte, unsub func()) {
	info := h.Info()
	if h.ring == nil {
		closedCh := make(chan []byte)
		close(closedCh)
		return nil, closedCh, func() {}
	}

	snap, liveCh, rawUnsub := h.ring.Subscribe()
	h.emitAudit(HostAuditEvent{
		Timestamp: time.Now().UTC(),
		Action:    AuditAttach,
		HostID:    info.ID,
		HostName:  info.Name,
		SessionID: info.SessionID,
		PID:       info.PID,
		Principal: principal,
		Surface:   surface,
	})

	var once sync.Once
	wrappedUnsub := func() {
		once.Do(func() {
			rawUnsub()
			cur := h.Info()
			h.emitAudit(HostAuditEvent{
				Timestamp: time.Now().UTC(),
				Action:    AuditDetach,
				HostID:    cur.ID,
				HostName:  cur.Name,
				SessionID: cur.SessionID,
				PID:       cur.PID,
				Principal: principal,
				Surface:   surface,
			})
		})
	}
	return snap, liveCh, wrappedUnsub
}

// SendInput writes raw bytes to the host's live stdin pipe and emits a
// secret-redacted AuditInput event attributed to principal.
func (h *SessionHost) SendInput(data []byte, principal string) error {
	return h.SendInputWithSurface(data, principal, "")
}

// SendInputWithSurface writes raw bytes to stdin and emits a secret-redacted
// AuditInput event carrying both principal and surface attribution.
func (h *SessionHost) SendInputWithSurface(data []byte, principal, surface string) error {
	if len(data) == 0 {
		return nil
	}

	h.mu.RLock()
	running := h.info.Status == HostStatusRunning
	orphan := h.orphan
	hostID := h.info.ID
	hostName := h.info.Name
	sessionID := h.info.SessionID
	pid := h.info.PID
	h.mu.RUnlock()

	if !running {
		return fmt.Errorf("%w: host %s", ErrHostNotRunning, hostID)
	}
	if orphan {
		return fmt.Errorf("%w: host %s survived daemon restart and has no attached stdin pipe", ErrHostNotRunning, hostID)
	}

	h.stdinMu.Lock()
	pipe := h.stdin
	if pipe == nil {
		h.stdinMu.Unlock()
		return fmt.Errorf("%w: host %s stdin closed", ErrHostNotRunning, hostID)
	}
	_, err := pipe.Write(data)
	h.stdinMu.Unlock()
	if err != nil {
		return fmt.Errorf("write stdin to host %s: %w", hostID, err)
	}

	scrubbed, redRes := redact.String(string(data))
	h.emitAudit(HostAuditEvent{
		Timestamp:       time.Now().UTC(),
		Action:          AuditInput,
		HostID:          hostID,
		HostName:        hostName,
		SessionID:       sessionID,
		PID:             pid,
		Principal:       principal,
		Surface:         surface,
		Input:           scrubbed,
		InputBytes:      len(data),
		RedactedSecrets: redRes.Total(),
	})
	return nil
}

// Stop terminates the host's detached process group cleanly (with escalation
// after grace) and returns its final metadata.
func (h *SessionHost) Stop(grace time.Duration) (*HostInfo, error) {
	h.mu.Lock()
	if h.info.Status != HostStatusRunning {
		snap := cloneHostInfo(h.info, h.ring)
		h.mu.Unlock()
		return &snap, nil
	}
	h.stopRequested = true
	orphan := h.orphan
	pid := h.info.PID
	cmd := h.cmd
	done := h.done
	h.mu.Unlock()

	h.closeStdin()

	if orphan || cmd == nil || cmd.Process == nil {
		if err := stopOrphanPID(pid, grace); err != nil {
			return nil, err
		}
		now := time.Now().UTC()
		h.mu.Lock()
		h.info.Status = HostStatusStopped
		h.info.ExitedAt = &now
		snap := cloneHostInfo(h.info, h.ring)
		h.mu.Unlock()
		if h.ring != nil {
			h.ring.Close()
		}
		_ = persistHostInfo(h.metaPath, snap)
		h.emitAudit(HostAuditEvent{
			Timestamp: now,
			Action:    AuditExit,
			HostID:    snap.ID,
			HostName:  snap.Name,
			SessionID: snap.SessionID,
			PID:       snap.PID,
			Principal: snap.Principal,
		})
		return &snap, nil
	}

	if err := stopProcess(cmd.Process, done, grace); err != nil {
		return nil, err
	}
	if done != nil {
		<-done
	}
	info := h.Info()
	return &info, nil
}

// Done returns a channel closed once the host process has exited and cleanup
// has completed.
func (h *SessionHost) Done() <-chan struct{} {
	return h.done
}

func (h *SessionHost) closeStdin() {
	h.stdinMu.Lock()
	if h.stdin != nil {
		_ = h.stdin.Close()
		h.stdin = nil
	}
	h.stdinMu.Unlock()
}

func (h *SessionHost) emitAudit(ev HostAuditEvent) {
	if h.auditHook == nil {
		return
	}
	h.auditHook(ev)
}

// HostManagerConfig configures a HostManager.
type HostManagerConfig struct {
	StateDir          string
	DefaultBufferSize int
	DisableSleepGuard bool
	StopGrace         time.Duration
	AuditHook         AuditHook
}

// HostManager owns all session hosts for a daemon instance, persisting host
// metadata under <stateDir>/daemon/hosts/<id>.json, reaping stale PIDs on
// startup, and coordinating the optional macOS idle-sleep guard.
type HostManager struct {
	mu          sync.RWMutex
	stateDir    string
	hostsDir    string
	defaultCap  int
	stopGrace   time.Duration
	auditHook   AuditHook
	sleep       *sleepGuard
	hosts       map[string]*SessionHost
	reapedCount int
}

// NewHostManager initializes a HostManager, ensures <stateDir>/daemon/hosts
// exists, and reaps any stale host metadata left behind by dead PIDs.
func NewHostManager(cfg HostManagerConfig) (*HostManager, error) {
	if strings.TrimSpace(cfg.StateDir) == "" {
		return nil, errors.New("stateDir is required")
	}
	hostsDir := HostsDir(cfg.StateDir)
	if err := os.MkdirAll(hostsDir, 0o700); err != nil {
		return nil, fmt.Errorf("create daemon hosts dir: %w", err)
	}

	bufSize := cfg.DefaultBufferSize
	if bufSize <= 0 {
		bufSize = DefaultRingBufferSize
	}
	grace := cfg.StopGrace
	if grace <= 0 {
		grace = 3 * time.Second
	}

	m := &HostManager{
		stateDir:   cfg.StateDir,
		hostsDir:   hostsDir,
		defaultCap: bufSize,
		stopGrace:  grace,
		auditHook:  cfg.AuditHook,
		sleep:      newSleepGuard(!cfg.DisableSleepGuard),
		hosts:      make(map[string]*SessionHost),
	}
	if err := m.reapStaleHosts(); err != nil {
		return nil, err
	}
	return m, nil
}

// reapStaleHosts inspects persisted <stateDir>/daemon/hosts/*.json records on
// startup. Any host recorded as running whose PID is no longer alive is marked
// stale and persisted back to disk immediately; still-alive detached survivors
// remain tracked so operators can inspect or stop them.
func (m *HostManager) reapStaleHosts() error {
	entries, err := os.ReadDir(m.hostsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("scan daemon hosts dir: %w", err)
	}

	now := time.Now().UTC()
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		fullPath := filepath.Join(m.hostsDir, entry.Name())
		raw, err := os.ReadFile(fullPath)
		if err != nil {
			continue
		}
		var info HostInfo
		if err := json.Unmarshal(raw, &info); err != nil || strings.TrimSpace(info.ID) == "" {
			continue
		}
		if err := validateHostID(info.ID); err != nil {
			continue
		}

		ring := NewRingBuffer(info.BufferCap)
		done := make(chan struct{})
		orphan := false

		if info.Status == HostStatusRunning {
			if !processAlive(info.PID) {
				info.Status = HostStatusStale
				info.Error = "reaped stale PID on daemon startup"
				ts := now
				info.ExitedAt = &ts
				m.reapedCount++
				ring.Close()
				close(done)
				_ = persistHostInfo(fullPath, info)
			} else {
				orphan = true
				info.Orphaned = true
				ring.Close()
				close(done)
			}
		} else {
			ring.Close()
			close(done)
		}

		m.hosts[info.ID] = &SessionHost{
			info:      info,
			ring:      ring,
			done:      done,
			orphan:    orphan,
			metaPath:  fullPath,
			auditHook: m.auditHook,
		}
	}
	return nil
}

// Spawn starts a detached child process in its own session/process group,
// captures combined stdout/stderr into a bounded RingBuffer, persists host
// metadata, acquires the idle-sleep guard, and invokes AuditHook.
func (m *HostManager) Spawn(req SpawnRequest) (*HostInfo, error) {
	if len(req.Command) == 0 || strings.TrimSpace(req.Command[0]) == "" {
		return nil, errors.New("command is required")
	}

	id := strings.TrimSpace(req.ID)
	if id != "" {
		if err := validateHostID(id); err != nil {
			return nil, err
		}
	}

	bufSize := req.BufferSize
	if bufSize <= 0 {
		bufSize = m.defaultCap
	}

	m.mu.Lock()
	if id == "" {
		for {
			candidate := "host-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
			if _, exists := m.hosts[candidate]; !exists {
				id = candidate
				break
			}
		}
	} else if _, exists := m.hosts[id]; exists {
		m.mu.Unlock()
		return nil, fmt.Errorf("session host %q already exists", id)
	}
	m.mu.Unlock()

	ring := NewRingBuffer(bufSize)
	cmd := exec.Command(req.Command[0], req.Command[1:]...)
	if strings.TrimSpace(req.Workdir) != "" {
		cmd.Dir = req.Workdir
	}
	if len(req.Env) > 0 {
		cmd.Env = append(os.Environ(), req.Env...)
	}
	// Assigning the same RingBuffer to both Stdout and Stderr makes os/exec
	// share one OS pipe for combined output, preserving ordering and ensuring
	// cmd.Wait drains all output before returning.
	cmd.Stdout = ring
	cmd.Stderr = ring
	cmd.WaitDelay = 2 * time.Second
	prepareDetachedCmd(cmd)

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		ring.Close()
		return nil, fmt.Errorf("create stdin pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		ring.Close()
		return nil, fmt.Errorf("start session host command %q: %w", req.Command[0], err)
	}

	now := time.Now().UTC()
	metaCopy := map[string]string(nil)
	if len(req.Meta) > 0 {
		metaCopy = make(map[string]string, len(req.Meta))
		for k, v := range req.Meta {
			metaCopy[k] = v
		}
	}

	host := &SessionHost{
		info: HostInfo{
			ID:         id,
			Name:       strings.TrimSpace(req.Name),
			SessionID:  strings.TrimSpace(req.SessionID),
			WorktreeID: strings.TrimSpace(req.WorktreeID),
			Command:    append([]string(nil), req.Command...),
			Workdir:   strings.TrimSpace(req.Workdir),
			PID:       cmd.Process.Pid,
			Status:    HostStatusRunning,
			StartedAt: now,
			BufferCap: ring.Cap(),
			Principal: strings.TrimSpace(req.Principal),
			Meta:      metaCopy,
		},
		cmd:       cmd,
		ring:      ring,
		done:      make(chan struct{}),
		stdin:     stdinPipe,
		metaPath:  filepath.Join(m.hostsDir, id+".json"),
		auditHook: m.auditHook,
	}

	m.mu.Lock()
	if _, exists := m.hosts[id]; exists {
		m.mu.Unlock()
		_ = stopProcess(cmd.Process, nil, time.Second)
		_ = stdinPipe.Close()
		_ = cmd.Wait()
		ring.Close()
		return nil, fmt.Errorf("session host %q already exists", id)
	}
	m.hosts[id] = host
	m.mu.Unlock()

	m.sleep.Acquire()

	snap := host.Info()
	_ = persistHostInfo(host.metaPath, snap)

	scrubbedCmd, redCount := redactSlice(snap.Command)
	host.emitAudit(HostAuditEvent{
		Timestamp:       now,
		Action:          AuditSpawn,
		HostID:          snap.ID,
		HostName:        snap.Name,
		SessionID:       snap.SessionID,
		PID:             snap.PID,
		Principal:       snap.Principal,
		Surface:         strings.TrimSpace(req.Surface),
		Command:         scrubbedCmd,
		Workdir:         snap.Workdir,
		RedactedSecrets: redCount,
	})

	go m.waitHost(host)

	return &snap, nil
}

func (m *HostManager) waitHost(h *SessionHost) {
	err := h.cmd.Wait()
	h.closeStdin()

	now := time.Now().UTC()
	var (
		exitCode *int
		errText  string
		status   HostStatus
	)

	h.mu.Lock()
	stopReq := h.stopRequested
	if err == nil {
		code := 0
		exitCode = &code
		if stopReq {
			status = HostStatusStopped
		} else {
			status = HostStatusExited
		}
	} else {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code := exitErr.ExitCode()
			exitCode = &code
			if stopReq {
				status = HostStatusStopped
			} else {
				status = HostStatusExited
				errText = err.Error()
			}
		} else {
			if stopReq {
				status = HostStatusStopped
			} else {
				status = HostStatusFailed
				errText = err.Error()
			}
		}
	}
	h.info.Status = status
	h.info.ExitCode = exitCode
	h.info.Error = errText
	h.info.ExitedAt = &now
	close(h.done)
	snap := cloneHostInfo(h.info, h.ring)
	h.mu.Unlock()

	// Close ring buffer so all attached CLI/Web streams receive clean EOF after
	// draining all buffered chunks.
	h.ring.Close()
	m.sleep.Release()

	_ = persistHostInfo(h.metaPath, snap)

	h.emitAudit(HostAuditEvent{
		Timestamp: now,
		Action:    AuditExit,
		HostID:    snap.ID,
		HostName:  snap.Name,
		SessionID: snap.SessionID,
		PID:       snap.PID,
		Principal: snap.Principal,
		ExitCode:  snap.ExitCode,
		Error:     snap.Error,
	})
}

// Resolve looks up a session host by exact ID or unique prefix.
func (m *HostManager) Resolve(idOrPrefix string) (*SessionHost, error) {
	key := strings.TrimSpace(idOrPrefix)
	if key == "" {
		return nil, ErrHostNotFound
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	if h, ok := m.hosts[key]; ok {
		return h, nil
	}

	var matched *SessionHost
	for id, h := range m.hosts {
		if strings.HasPrefix(id, key) {
			if matched != nil {
				return nil, fmt.Errorf("%w: %q", ErrHostAmbiguous, key)
			}
			matched = h
		}
	}
	if matched == nil {
		return nil, fmt.Errorf("%w: %q", ErrHostNotFound, key)
	}
	return matched, nil
}

// List returns metadata snapshots for all known session hosts, newest first.
func (m *HostManager) List() []HostInfo {
	m.mu.RLock()
	hosts := make([]*SessionHost, 0, len(m.hosts))
	for _, h := range m.hosts {
		hosts = append(hosts, h)
	}
	m.mu.RUnlock()

	out := make([]HostInfo, 0, len(hosts))
	for _, h := range hosts {
		out = append(out, h.Info())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].StartedAt.After(out[j].StartedAt)
	})
	return out
}

// StopHost terminates a single host by ID or unique prefix.
func (m *HostManager) StopHost(idOrPrefix string) (*HostInfo, error) {
	h, err := m.Resolve(idOrPrefix)
	if err != nil {
		return nil, err
	}
	return h.Stop(m.stopGrace)
}

// StopAll gracefully stops all currently running hosts in parallel.
func (m *HostManager) StopAll() {
	m.mu.RLock()
	hosts := make([]*SessionHost, 0, len(m.hosts))
	for _, h := range m.hosts {
		hosts = append(hosts, h)
	}
	m.mu.RUnlock()

	var wg sync.WaitGroup
	for _, h := range hosts {
		if h.Info().Status != HostStatusRunning {
			continue
		}
		wg.Add(1)
		go func(host *SessionHost) {
			defer wg.Done()
			_, _ = host.Stop(m.stopGrace)
		}(h)
	}
	wg.Wait()
	m.sleep.Close()
}

// Close shuts down the host manager, optionally stopping active hosts and
// always releasing the idle-sleep guard.
func (m *HostManager) Close(keepHosts bool) {
	if !keepHosts {
		m.StopAll()
	}
	m.sleep.Close()
}

// ActiveCount returns the number of currently running session hosts.
func (m *HostManager) ActiveCount() int {
	n := 0
	for _, info := range m.List() {
		if info.Status == HostStatusRunning {
			n++
		}
	}
	return n
}

// TotalCount returns the total number of tracked session hosts.
func (m *HostManager) TotalCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.hosts)
}

// ReapedCount returns how many stale host records were reaped on startup.
func (m *HostManager) ReapedCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.reapedCount
}

// SleepGuardActive reports whether the OS idle-sleep guard is currently active.
func (m *HostManager) SleepGuardActive() bool {
	return m.sleep.Active()
}

func validateHostID(id string) error {
	if id == "" || len(id) > 128 {
		return fmt.Errorf("invalid host id %q: must be 1..128 characters", id)
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.'
		if !ok || (i == 0 && (c == '.' || c == '-')) {
			return fmt.Errorf("invalid host id %q: only [A-Za-z0-9._-] allowed", id)
		}
	}
	if strings.Contains(id, "..") {
		return fmt.Errorf("invalid host id %q: path traversal not allowed", id)
	}
	return nil
}

func redactSlice(items []string) ([]string, int) {
	if len(items) == 0 {
		return nil, 0
	}
	out := make([]string, len(items))
	total := 0
	for i, s := range items {
		scrubbed, res := redact.String(s)
		out[i] = scrubbed
		total += res.Total()
	}
	return out, total
}

func persistHostInfo(path string, info HostInfo) error {
	if path == "" {
		return nil
	}
	raw, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return writeFileAtomic(path, raw, 0o600)
}
