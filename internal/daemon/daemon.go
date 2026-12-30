package daemon

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// MaxControlBodyBytes caps JSON request bodies on the local control API (1 MiB).
	MaxControlBodyBytes = 1 << 20

	sseKeepaliveInterval = 15 * time.Second
)

var (
	// ErrDaemonNotRunning indicates no live local daemon was reachable.
	ErrDaemonNotRunning = errors.New("daemon is not running")
	// ErrAlreadyRunning indicates another live daemon already owns this stateDir.
	ErrAlreadyRunning = errors.New("daemon is already running")
	// ErrUnauthorized indicates a missing or invalid Bearer token.
	ErrUnauthorized = errors.New("unauthorized")
)

// SocketPath returns the Unix control socket path (<stateDir>/daemon.sock).
func SocketPath(stateDir string) string {
	return filepath.Join(stateDir, "daemon.sock")
}

// TokenPath returns the per-daemon Bearer token path (<stateDir>/daemon.token).
func TokenPath(stateDir string) string {
	return filepath.Join(stateDir, "daemon.token")
}

// PIDPath returns the daemon PID file path (<stateDir>/daemon.pid).
func PIDPath(stateDir string) string {
	return filepath.Join(stateDir, "daemon.pid")
}

// AddrPath returns the control address file path (<stateDir>/daemon.addr),
// used on Windows (loopback TCP) and Unix long-path fallback.
func AddrPath(stateDir string) string {
	return filepath.Join(stateDir, "daemon.addr")
}

// HostsDir returns the persisted host metadata directory (<stateDir>/daemon/hosts).
func HostsDir(stateDir string) string {
	return filepath.Join(stateDir, "daemon", "hosts")
}

// LogPath returns the default background daemon log file path.
func LogPath(stateDir string) string {
	return filepath.Join(stateDir, "daemon", "daemon.log")
}

// DaemonStatus is returned by GET /status.
type DaemonStatus struct {
	Running          bool      `json:"running"`
	PID              int       `json:"pid"`
	StartedAt        time.Time `json:"started_at"`
	UptimeSeconds    int64     `json:"uptime_seconds"`
	StateDir         string    `json:"state_dir"`
	SocketPath       string    `json:"socket_path,omitempty"`
	Address          string    `json:"address,omitempty"`
	ActiveHosts      int       `json:"active_hosts"`
	TotalHosts       int       `json:"total_hosts"`
	ReapedStaleHosts int       `json:"reaped_stale_hosts"`
	SleepGuardActive bool      `json:"sleep_guard_active"`
}

// InputRequest is the JSON payload for POST /hosts/{id}/input.
type InputRequest struct {
	DataB64   string `json:"data_b64,omitempty"`
	Input     string `json:"input,omitempty"`
	Principal string `json:"principal,omitempty"`
	Surface   string `json:"surface,omitempty"`
}

// ShutdownRequest is the optional JSON payload for POST /shutdown.
type ShutdownRequest struct {
	KeepHosts bool `json:"keep_hosts,omitempty"`
}

// sseChunkPayload is the JSON payload for SSE scrollback and chunk events.
type sseChunkPayload struct {
	HostID  string `json:"host_id"`
	DataB64 string `json:"data_b64"`
}

// Config configures a local control daemon Server.
type Config struct {
	StateDir          string
	DefaultBufferSize int
	DisableSleepGuard bool
	StopGrace         time.Duration
	AuditHook         AuditHook
}

// Server serves the authenticated local HTTP/JSON + SSE daemon control API.
type Server struct {
	cfg       Config
	manager   *HostManager
	transport *controlTransport
	httpSrv   *http.Server
	token     string
	startedAt time.Time

	mu           sync.Mutex
	started      bool
	shutdownOnce sync.Once
	shutdownCh   chan struct{}
	doneCh       chan struct{}
}

// NewServer constructs a daemon Server for cfg.StateDir. Call Start to bind
// the socket, write daemon.token and daemon.pid, and begin serving.
func NewServer(cfg Config) (*Server, error) {
	if strings.TrimSpace(cfg.StateDir) == "" {
		return nil, errors.New("stateDir is required")
	}
	return &Server{
		cfg:        cfg,
		shutdownCh: make(chan struct{}),
		doneCh:     make(chan struct{}),
	}, nil
}

// Start verifies no live daemon owns StateDir, reaps stale host PIDs, creates
// a 0600 per-daemon Bearer token, binds the 0600 local control transport, and
// starts serving HTTP/SSE requests.
func (s *Server) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("daemon server already started")
	}
	s.mu.Unlock()

	if err := os.MkdirAll(s.cfg.StateDir, 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}

	if err := s.checkExistingDaemon(ctx); err != nil {
		return err
	}

	mgr, err := NewHostManager(HostManagerConfig{
		StateDir:          s.cfg.StateDir,
		DefaultBufferSize: s.cfg.DefaultBufferSize,
		DisableSleepGuard: s.cfg.DisableSleepGuard,
		StopGrace:         s.cfg.StopGrace,
		AuditHook:         s.cfg.AuditHook,
	})
	if err != nil {
		return err
	}

	token, err := generateBearerToken()
	if err != nil {
		mgr.Close(true)
		return fmt.Errorf("generate daemon token: %w", err)
	}
	if err := writeFileAtomic(TokenPath(s.cfg.StateDir), []byte(token+"\n"), 0o600); err != nil {
		mgr.Close(true)
		return fmt.Errorf("write daemon token: %w", err)
	}

	transport, err := listenControl(s.cfg.StateDir)
	if err != nil {
		_ = os.Remove(TokenPath(s.cfg.StateDir))
		mgr.Close(true)
		return err
	}

	pidBytes := []byte(strconv.Itoa(os.Getpid()) + "\n")
	if err := writeFileAtomic(PIDPath(s.cfg.StateDir), pidBytes, 0o600); err != nil {
		transport.cleanup()
		_ = os.Remove(TokenPath(s.cfg.StateDir))
		mgr.Close(true)
		return fmt.Errorf("write daemon pid: %w", err)
	}

	s.mu.Lock()
	s.manager = mgr
	s.transport = transport
	s.token = token
	s.startedAt = time.Now().UTC()
	s.httpSrv = &http.Server{
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	s.started = true
	s.mu.Unlock()

	go func() {
		err := s.httpSrv.Serve(transport.listener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			// Ensure shutdown cleanup runs if Serve exits unexpectedly.
			_ = s.shutdownInternal(context.Background(), false)
		}
	}()

	return nil
}

func (s *Server) checkExistingDaemon(ctx context.Context) error {
	pidRaw, err := os.ReadFile(PIDPath(s.cfg.StateDir))
	if err == nil {
		pid, perr := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
		if perr == nil && pid > 0 && pid != os.Getpid() && processAlive(pid) {
			// Confirm the existing daemon actually responds on its control endpoint.
			if c, cerr := Dial(s.cfg.StateDir); cerr == nil {
				pingCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
				_, serr := c.Status(pingCtx)
				cancel()
				_ = c.Close()
				if serr == nil {
					return fmt.Errorf("%w (pid %d)", ErrAlreadyRunning, pid)
				}
			}
		}
	}
	// Stale files from a dead daemon: clean them up before binding.
	_ = os.Remove(PIDPath(s.cfg.StateDir))
	_ = os.Remove(TokenPath(s.cfg.StateDir))
	_ = os.Remove(AddrPath(s.cfg.StateDir))
	_ = os.Remove(SocketPath(s.cfg.StateDir))
	return nil
}

// Wait returns a channel closed after the daemon has completely shut down and
// removed its control files.
func (s *Server) Wait() <-chan struct{} {
	return s.doneCh
}

// Shutdown gracefully stops the HTTP server, terminates active session hosts,
// releases the idle-sleep guard, and cleans up control files.
func (s *Server) Shutdown(ctx context.Context) error {
	return s.shutdownInternal(ctx, false)
}

// Close shuts down the daemon with a bounded 5-second timeout.
func (s *Server) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.Shutdown(ctx)
}

func (s *Server) shutdownInternal(ctx context.Context, keepHosts bool) error {
	var retErr error
	s.shutdownOnce.Do(func() {
		close(s.shutdownCh)

		s.mu.Lock()
		httpSrv := s.httpSrv
		transport := s.transport
		mgr := s.manager
		started := s.started
		s.mu.Unlock()

		if started && httpSrv != nil {
			if err := httpSrv.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
				retErr = err
				_ = httpSrv.Close()
			}
		}
		if mgr != nil {
			mgr.Close(keepHosts)
		}
		if transport != nil {
			transport.cleanup()
		}
		if started {
			_ = os.Remove(PIDPath(s.cfg.StateDir))
			_ = os.Remove(TokenPath(s.cfg.StateDir))
		}
		close(s.doneCh)
	})
	<-s.doneCh
	return retErr
}

// Status returns a live snapshot of daemon health and active session hosts.
func (s *Server) Status() DaemonStatus {
	s.mu.Lock()
	started := s.started
	startedAt := s.startedAt
	mgr := s.manager
	transport := s.transport
	s.mu.Unlock()

	st := DaemonStatus{
		Running:   started,
		PID:       os.Getpid(),
		StartedAt: startedAt,
		StateDir:  s.cfg.StateDir,
	}
	if started {
		uptime := int64(time.Since(startedAt).Seconds())
		if uptime < 0 {
			uptime = 0
		}
		st.UptimeSeconds = uptime
	}
	if transport != nil {
		st.SocketPath = transport.socketPath
		if transport.listener != nil {
			st.Address = transport.listener.Addr().String()
		}
	}
	if mgr != nil {
		st.ActiveHosts = mgr.ActiveCount()
		st.TotalHosts = mgr.TotalCount()
		st.ReapedStaleHosts = mgr.ReapedCount()
		st.SleepGuardActive = mgr.SleepGuardActive()
	}
	return st
}

// Manager returns the underlying HostManager (available after Start).
func (s *Server) Manager() *HostManager {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.manager
}

// Token returns the generated Bearer token (available after Start).
func (s *Server) Token() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", s.handleStatus)
	mux.HandleFunc("GET /hosts", s.handleListHosts)
	mux.HandleFunc("POST /hosts", s.handleSpawnHost)
	mux.HandleFunc("GET /hosts/{id}", s.handleGetHost)
	mux.HandleFunc("GET /hosts/{id}/scrollback", s.handleScrollback)
	mux.HandleFunc("GET /hosts/{id}/stream", s.handleStream)
	mux.HandleFunc("POST /hosts/{id}/input", s.handleInput)
	mux.HandleFunc("POST /hosts/{id}/stop", s.handleStopHost)
	mux.HandleFunc("POST /shutdown", s.handleShutdown)

	return s.authMiddleware(mux)
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := strings.TrimSpace(r.Header.Get("Authorization"))
		const prefix = "Bearer "
		if !strings.HasPrefix(auth, prefix) {
			writeJSONError(w, http.StatusUnauthorized, ErrUnauthorized.Error())
			return
		}
		got := strings.TrimPrefix(auth, prefix)
		s.mu.Lock()
		want := s.token
		s.mu.Unlock()

		if want == "" || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			writeJSONError(w, http.StatusUnauthorized, ErrUnauthorized.Error())
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.Status())
}

func (s *Server) handleListHosts(w http.ResponseWriter, _ *http.Request) {
	hosts := s.manager.List()
	if hosts == nil {
		hosts = []HostInfo{}
	}
	writeJSON(w, http.StatusOK, hosts)
}

func (s *Server) handleGetHost(w http.ResponseWriter, r *http.Request) {
	h, err := s.manager.Resolve(r.PathValue("id"))
	if err != nil {
		writeHostLookupError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, h.Info())
}

func (s *Server) handleSpawnHost(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, MaxControlBodyBytes)
	var req SpawnRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid json: %v", err))
		return
	}
	if strings.TrimSpace(req.Principal) == "" {
		req.Principal = strings.TrimSpace(r.Header.Get("X-UTA-Principal"))
	}
	if strings.TrimSpace(req.Surface) == "" {
		req.Surface = strings.TrimSpace(r.Header.Get("X-UTA-Surface"))
	}

	info, err := s.manager.Spawn(req)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, info)
}

func (s *Server) handleScrollback(w http.ResponseWriter, r *http.Request) {
	h, err := s.manager.Resolve(r.PathValue("id"))
	if err != nil {
		writeHostLookupError(w, err)
		return
	}
	data := h.Scrollback()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if len(data) > 0 {
		_, _ = w.Write(data)
	}
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	h, err := s.manager.Resolve(r.PathValue("id"))
	if err != nil {
		writeHostLookupError(w, err)
		return
	}

	principal := strings.TrimSpace(r.URL.Query().Get("principal"))
	if principal == "" {
		principal = strings.TrimSpace(r.Header.Get("X-UTA-Principal"))
	}
	surface := strings.TrimSpace(r.URL.Query().Get("surface"))
	if surface == "" {
		surface = strings.TrimSpace(r.Header.Get("X-UTA-Surface"))
	}
	skipScrollback := r.URL.Query().Get("skip_scrollback") == "1" ||
		strings.EqualFold(r.URL.Query().Get("skip_scrollback"), "true")

	snap, ch, unsub := h.Subscribe(principal, surface)
	defer unsub()

	info := h.Info()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	if !skipScrollback && len(snap) > 0 {
		if err := writeSSEJSON(w, "scrollback", sseChunkPayload{
			HostID:  info.ID,
			DataB64: base64.StdEncoding.EncodeToString(snap),
		}); err != nil {
			return
		}
	}
	if err := writeSSEJSON(w, "ready", map[string]string{"host_id": info.ID}); err != nil {
		return
	}
	flusher.Flush()

	ticker := time.NewTicker(sseKeepaliveInterval)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.shutdownCh:
			return
		case chunk, open := <-ch:
			if !open {
				finalInfo := h.Info()
				_ = writeSSEJSON(w, "exit", finalInfo)
				flusher.Flush()
				return
			}
			if len(chunk) == 0 {
				continue
			}
			if err := writeSSEJSON(w, "chunk", sseChunkPayload{
				HostID:  info.ID,
				DataB64: base64.StdEncoding.EncodeToString(chunk),
			}); err != nil {
				return
			}
			flusher.Flush()
		case <-ticker.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) handleInput(w http.ResponseWriter, r *http.Request) {
	h, err := s.manager.Resolve(r.PathValue("id"))
	if err != nil {
		writeHostLookupError(w, err)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, MaxControlBodyBytes)
	var req InputRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid json: %v", err))
		return
	}

	var data []byte
	if req.DataB64 != "" {
		decoded, decErr := base64.StdEncoding.DecodeString(req.DataB64)
		if decErr != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid data_b64: %v", decErr))
			return
		}
		data = decoded
	} else {
		data = []byte(req.Input)
	}

	principal := strings.TrimSpace(req.Principal)
	if principal == "" {
		principal = strings.TrimSpace(r.Header.Get("X-UTA-Principal"))
	}
	surface := strings.TrimSpace(req.Surface)
	if surface == "" {
		surface = strings.TrimSpace(r.Header.Get("X-UTA-Surface"))
	}

	if err := h.SendInputWithSurface(data, principal, surface); err != nil {
		if errors.Is(err, ErrHostNotRunning) {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"bytes": len(data),
	})
}

func (s *Server) handleStopHost(w http.ResponseWriter, r *http.Request) {
	info, err := s.manager.StopHost(r.PathValue("id"))
	if err != nil {
		writeHostLookupError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, MaxControlBodyBytes)
	var req ShutdownRequest
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"keep_hosts": req.KeepHosts,
	})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}

	go func(keep bool) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.shutdownInternal(ctx, keep)
	}(req.KeepHosts)
}

func writeHostLookupError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrHostNotFound):
		writeJSONError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, ErrHostAmbiguous):
		writeJSONError(w, http.StatusConflict, err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, err.Error())
	}
}

func writeSSEJSON(w io.Writer, event string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw)
	return err
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func generateBearerToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-daemon-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	success := false
	defer func() {
		if !success {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	success = true
	return nil
}
