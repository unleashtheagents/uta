package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/redact"
)

const maxDaemonInputBytes = 64 * 1024 // 64 KiB cap per stdin injection

// DaemonHostView describes one detached daemon PTY/host process surfaced in the
// Web Cockpit terminal pane.
type DaemonHostView struct {
	ID         string    `json:"id"`
	Name       string    `json:"name,omitempty"`
	Command    string    `json:"command,omitempty"`
	Workdir    string    `json:"workdir,omitempty"`
	SessionID  string    `json:"session_id,omitempty"`
	WorktreeID string    `json:"worktree_id,omitempty"`
	PID        int       `json:"pid,omitempty"`
	Status     string    `json:"status"` // running | exited | stopped
	StartedAt  time.Time `json:"started_at,omitempty"`
	ExitCode   *int      `json:"exit_code,omitempty"`
}

// DaemonController is the optional host hook on web.Deps that Wave 2 wires to
// internal/daemon.Client for detached host inspection, SSE streaming, and
// principal-attributed stdin injection.
type DaemonController interface {
	ListHosts(ctx context.Context) ([]DaemonHostView, error)
	Scrollback(ctx context.Context, hostID string) ([]byte, error)
	Stream(ctx context.Context, hostID string) (<-chan []byte, func(), error)
	SendInput(ctx context.Context, hostID string, data []byte, principal string) error
	StopHost(ctx context.Context, hostID string) error
}

// daemonAuditEntry is appended to <stateDir>/daemon-audit.jsonl whenever a web
// operator sends stdin or stops a detached daemon host.
type daemonAuditEntry struct {
	Ts        time.Time `json:"ts"`
	Action    string    `json:"action"`
	HostID    string    `json:"host_id"`
	Principal string    `json:"principal"`
	Surface   string    `json:"surface"`
	Bytes     int       `json:"bytes,omitempty"`
	Preview   string    `json:"preview,omitempty"`
}

// ansiEscapeRe matches standard ANSI CSI, OSC, and 2-byte ESC terminal sequences.
var ansiEscapeRe = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[@-Z\\-_]`)

// StripANSI removes terminal escape sequences and normalizes CRLF while
// preserving readable UTF-8 text for the CSP-safe web terminal pane.
func StripANSI(raw string) string {
	clean := ansiEscapeRe.ReplaceAllString(raw, "")
	clean = strings.ReplaceAll(clean, "\r\n", "\n")
	clean = strings.ReplaceAll(clean, "\r", "\n")
	return clean
}

func (s *Server) registerTerminalRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/daemon/hosts", s.handleDaemonHostsList)
	mux.HandleFunc("GET /api/daemon/hosts/{id}/stream", s.handleDaemonHostStream)
	mux.HandleFunc("POST /api/daemon/hosts/{id}/input", s.handleDaemonHostInput)
	mux.HandleFunc("POST /api/daemon/hosts/{id}/stop", s.handleDaemonHostStop)
}

func isDaemonNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") || strings.Contains(msg, "unknown host")
}

func (s *Server) resolveWebPrincipal(r *http.Request) string {
	p := principal.Default(s.workdir())
	id := strings.TrimSpace(p.ID)
	if s.deps.PairManager != nil && s.deps.PairManager.ValidateToken(extractRequestToken(r)) {
		if id != "" {
			return "web-paired:" + id
		}
		return "web-paired:mobile"
	}
	if id != "" {
		return "web:" + id
	}
	return "web:local"
}

func (s *Server) recordDaemonAudit(entry daemonAuditEntry) {
	entry.Ts = time.Now().UTC()
	entry.Surface = principal.SurfaceWeb
	if entry.Preview != "" {
		clean, _ := redact.RedactAll(entry.Preview, config.RedactPIIEnabled(false, nil))
		if len(clean) > 200 {
			clean = clean[:200] + "…"
		}
		entry.Preview = clean
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return
	}
	if strings.TrimSpace(s.deps.StateDir) != "" {
		s.auditMu.Lock()
		defer s.auditMu.Unlock()
		if err := os.MkdirAll(s.deps.StateDir, 0o755); err == nil {
			auditPath := filepath.Join(s.deps.StateDir, "daemon-audit.jsonl")
			if f, ferr := os.OpenFile(auditPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); ferr == nil {
				_, _ = f.Write(append(line, '\n'))
				_ = f.Close()
			}
		}
	}
}

func (s *Server) handleDaemonHostsList(w http.ResponseWriter, r *http.Request) {
	if s.deps.Daemon == nil {
		writeJSONRedacted(w, http.StatusOK, map[string]any{
			"available": false,
			"hosts":     []DaemonHostView{},
			"count":     0,
		})
		return
	}
	hosts, err := s.deps.Daemon.ListHosts(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "daemon list hosts failed: "+err.Error())
		return
	}
	if hosts == nil {
		hosts = []DaemonHostView{}
	}
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"available": true,
		"hosts":     hosts,
		"count":     len(hosts),
	})
}

func (s *Server) handleDaemonHostStream(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if !isSafeID(id) {
		writeJSONError(w, http.StatusBadRequest, "invalid daemon host id")
		return
	}
	if s.deps.Daemon == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "daemon controller is not configured on this server")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	wakeCh, ok := s.hub.TrySubscribe()
	if !ok {
		writeJSONError(w, http.StatusTooManyRequests, "too many concurrent SSE clients")
		return
	}
	defer s.hub.Unsubscribe(wakeCh)

	scrollback, err := s.deps.Daemon.Scrollback(r.Context(), id)
	if err != nil {
		if isDaemonNotFoundErr(err) {
			writeJSONError(w, http.StatusNotFound, "daemon host not found")
			return
		}
		writeJSONError(w, http.StatusBadGateway, "daemon scrollback failed: "+err.Error())
		return
	}
	ch, cleanup, err := s.deps.Daemon.Stream(r.Context(), id)
	if err != nil {
		if isDaemonNotFoundErr(err) {
			writeJSONError(w, http.StatusNotFound, "daemon host not found")
			return
		}
		writeJSONError(w, http.StatusBadGateway, "daemon stream failed: "+err.Error())
		return
	}
	if cleanup != nil {
		defer cleanup()
	}

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	emit := func(eventName string, data []byte) bool {
		rawText := string(data)
		cleanText := StripANSI(rawText)
		payload := strings.ReplaceAll(redactedJSONDump(map[string]any{
			"host_id": id,
			"data":    cleanText,
			"ts":      time.Now().UTC(),
		}), "\n", "")
		if _, werr := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventName, payload); werr != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	if _, werr := io.WriteString(w, ": connected\n\n"); werr != nil {
		return
	}
	if !emit("scrollback", scrollback) {
		return
	}

	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.ctx.Done():
			return
		case chunk, open := <-ch:
			if !open {
				eofPayload := strings.ReplaceAll(redactedJSONDump(map[string]any{
					"host_id": id,
					"status":  "eof",
				}), "\n", "")
				_, _ = fmt.Fprintf(w, "event: eof\ndata: %s\n\n", eofPayload)
				flusher.Flush()
				return
			}
			if len(chunk) == 0 {
				continue
			}
			if !emit("chunk", chunk) {
				return
			}
		case <-keepalive.C:
			if _, werr := io.WriteString(w, ": keepalive\n\n"); werr != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) handleDaemonHostInput(w http.ResponseWriter, r *http.Request) {
	if !s.isSameOriginRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if !isSafeID(id) {
		writeJSONError(w, http.StatusBadRequest, "invalid daemon host id")
		return
	}
	if s.deps.Daemon == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "daemon controller is not configured on this server")
		return
	}

	var req struct {
		Input string `json:"input"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	if req.Input == "" {
		writeJSONError(w, http.StatusBadRequest, "input is required")
		return
	}
	if len(req.Input) > maxDaemonInputBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("input exceeds maximum length (%d bytes)", maxDaemonInputBytes))
		return
	}

	callerPrincipal := s.resolveWebPrincipal(r)
	s.recordDaemonAudit(daemonAuditEntry{
		Action:    "daemon_input",
		HostID:    id,
		Principal: callerPrincipal,
		Bytes:     len(req.Input),
		Preview:   StripANSI(req.Input),
	})

	if err := s.deps.Daemon.SendInput(r.Context(), id, []byte(req.Input), callerPrincipal); err != nil {
		if isDaemonNotFoundErr(err) {
			writeJSONError(w, http.StatusNotFound, "daemon host not found")
			return
		}
		writeJSONError(w, http.StatusBadGateway, "daemon send input failed: "+err.Error())
		return
	}

	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ok":        true,
		"host_id":   id,
		"principal": callerPrincipal,
		"bytes":     len(req.Input),
	})
}

func (s *Server) handleDaemonHostStop(w http.ResponseWriter, r *http.Request) {
	if !s.isSameOriginRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if !isSafeID(id) {
		writeJSONError(w, http.StatusBadRequest, "invalid daemon host id")
		return
	}
	if s.deps.Daemon == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "daemon controller is not configured on this server")
		return
	}

	callerPrincipal := s.resolveWebPrincipal(r)
	s.recordDaemonAudit(daemonAuditEntry{
		Action:    "daemon_stop",
		HostID:    id,
		Principal: callerPrincipal,
	})

	if err := s.deps.Daemon.StopHost(r.Context(), id); err != nil {
		if isDaemonNotFoundErr(err) {
			writeJSONError(w, http.StatusNotFound, "daemon host not found")
			return
		}
		writeJSONError(w, http.StatusBadGateway, "daemon stop host failed: "+err.Error())
		return
	}

	s.hub.Notify()
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ok":        true,
		"host_id":   id,
		"status":    "stopped",
		"principal": callerPrincipal,
	})
}
