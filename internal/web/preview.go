package web

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/redact"
)

const (
	defaultDevServerLogLines = 100
	maxDevServerLogLines     = 500
	// PreviewCSPHeader protects proxied preview responses from cross-origin
	// framing while permitting the same-origin uta cockpit iframe to render them.
	PreviewCSPHeader = "frame-ancestors 'self'"
)

// DevServerView describes the status and loopback address of a per-worktree
// preview dev server managed by DevServerController.
type DevServerView struct {
	WorktreeID string    `json:"worktree_id"`
	Workdir    string    `json:"workdir,omitempty"`
	Command    string    `json:"command,omitempty"`
	Host       string    `json:"host,omitempty"`
	Port       int       `json:"port"`
	URL        string    `json:"url,omitempty"`
	Status     string    `json:"status"`
	PID        int       `json:"pid,omitempty"`
	StartedAt  time.Time `json:"started_at,omitempty"`
	Error      string    `json:"error,omitempty"`
}

// DevServerController is the optional host hook on web.Deps that Wave 2 wires
// to workspace.DevServerManager for starting/stopping per-worktree dev servers.
type DevServerController interface {
	Start(ctx context.Context, wtID, workdir string) (*DevServerView, error)
	Stop(wtID string) error
	Info(wtID string) (*DevServerView, bool)
	List() []DevServerView
	Logs(wtID string, maxLines int) []string
}

func (s *Server) registerPreviewRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/worktrees/{id}/devserver", s.handleWorktreeDevServerGet)
	mux.HandleFunc("POST /api/worktrees/{id}/devserver", s.handleWorktreeDevServerAction)
}

func parseDevServerLogLines(raw string) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultDevServerLogLines
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return defaultDevServerLogLines
	}
	if n > maxDevServerLogLines {
		return maxDevServerLogLines
	}
	return n
}

func isStrictLoopbackHost(host string) bool {
	h := strings.TrimSpace(host)
	if h == "" {
		return true
	}
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	lower := strings.ToLower(h)
	if lower == "127.0.0.1" || lower == "localhost" || lower == "::1" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func redactLogLines(lines []string) []string {
	if len(lines) == 0 {
		return []string{}
	}
	pii := config.RedactPIIEnabled(false, nil)
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		clean, _ := redact.RedactAll(l, pii)
		out = append(out, clean)
	}
	return out
}

func buildDevServerResponse(wtID string, info *DevServerView, logs []string) map[string]any {
	resp := map[string]any{
		"available":   true,
		"worktree_id": wtID,
		"running":     false,
		"status":      "stopped",
		"port":        0,
		"preview_url": "",
		"logs":        redactLogLines(logs),
	}
	if info == nil {
		return resp
	}
	status := strings.TrimSpace(info.Status)
	if status == "" {
		if info.Port > 0 {
			status = "running"
		} else {
			status = "stopped"
		}
	}
	running := strings.EqualFold(status, "running") && info.Port > 0 && info.Port <= 65535 && isStrictLoopbackHost(info.Host)
	resp["running"] = running
	resp["status"] = status
	resp["port"] = info.Port
	if info.Host != "" {
		resp["host"] = info.Host
	}
	if info.Command != "" {
		resp["command"] = info.Command
	}
	if info.PID > 0 {
		resp["pid"] = info.PID
	}
	if !info.StartedAt.IsZero() {
		resp["started_at"] = info.StartedAt
	}
	if info.Error != "" {
		resp["error"] = info.Error
	}
	if running {
		resp["preview_url"] = "/preview/" + wtID + "/"
	}
	return resp
}

func (s *Server) handleWorktreeDevServerGet(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if !safeWorktreeIDRe.MatchString(id) {
		writeJSONError(w, http.StatusNotFound, "worktree not found")
		return
	}
	target, _, avail := findWorktreeByID(r.Context(), s.workdir(), id)
	var info *DevServerView
	var hasInfo bool
	if s.deps.DevServer != nil {
		info, hasInfo = s.deps.DevServer.Info(id)
	}
	if (!avail || target == nil) && !hasInfo {
		writeJSONError(w, http.StatusNotFound, "worktree not found")
		return
	}
	if s.deps.DevServer == nil {
		writeJSONRedacted(w, http.StatusOK, map[string]any{
			"available":   false,
			"worktree_id": id,
			"running":     false,
			"status":      "unavailable",
			"port":        0,
			"preview_url": "",
			"logs":        []string{},
		})
		return
	}
	maxLines := parseDevServerLogLines(r.URL.Query().Get("lines"))
	logs := s.deps.DevServer.Logs(id, maxLines)
	writeJSONRedacted(w, http.StatusOK, buildDevServerResponse(id, info, logs))
}

func (s *Server) handleWorktreeDevServerAction(w http.ResponseWriter, r *http.Request) {
	if !s.isSameOriginRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if !safeWorktreeIDRe.MatchString(id) {
		writeJSONError(w, http.StatusNotFound, "worktree not found")
		return
	}
	if s.deps.DevServer == nil {
		writeJSONError(w, http.StatusNotImplemented, "dev server controller is not configured on this server")
		return
	}

	var req struct {
		Action string `json:"action"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	if action != "start" && action != "stop" {
		writeJSONError(w, http.StatusBadRequest, "action must be \"start\" or \"stop\"")
		return
	}

	target, _, avail := findWorktreeByID(r.Context(), s.workdir(), id)
	if action == "start" {
		if !avail || target == nil {
			writeJSONError(w, http.StatusNotFound, "worktree not found")
			return
		}
		info, err := s.deps.DevServer.Start(r.Context(), target.ID, target.Path)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "dev server start failed: "+err.Error())
			return
		}
		if info != nil && !isStrictLoopbackHost(info.Host) {
			_ = s.deps.DevServer.Stop(target.ID)
			writeJSONError(w, http.StatusForbidden, "dev server bound to non-loopback host")
			return
		}
		s.hub.Notify()
		logs := s.deps.DevServer.Logs(target.ID, defaultDevServerLogLines)
		resp := buildDevServerResponse(target.ID, info, logs)
		resp["ok"] = true
		writeJSONRedacted(w, http.StatusOK, resp)
		return
	}

	// action == "stop"
	_, hasInfo := s.deps.DevServer.Info(id)
	if (!avail || target == nil) && !hasInfo {
		writeJSONError(w, http.StatusNotFound, "worktree not found")
		return
	}
	if err := s.deps.DevServer.Stop(id); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "dev server stop failed: "+err.Error())
		return
	}
	s.hub.Notify()
	logs := s.deps.DevServer.Logs(id, defaultDevServerLogLines)
	resp := buildDevServerResponse(id, nil, logs)
	resp["ok"] = true
	writeJSONRedacted(w, http.StatusOK, resp)
}

// ---------------------------------------------------------------------------
// Strictly Loopback-Only Reverse Proxy: GET/POST /preview/{id}/...

func parsePreviewPath(rawPath string) (wtID, suffix string, hasTrailingSlash bool, ok bool) {
	if !strings.HasPrefix(rawPath, "/preview/") {
		return "", "", false, false
	}
	rest := strings.TrimPrefix(rawPath, "/preview/")
	if rest == "" {
		return "", "", false, false
	}
	idx := strings.IndexByte(rest, '/')
	if idx < 0 {
		return rest, "/", false, true
	}
	return rest[:idx], rest[idx:], true, true
}

func newLoopbackOnlyTransport(expectedPort int) *http.Transport {
	expectedAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(expectedPort))
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	return &http.Transport{
		Proxy: nil, // Never consult HTTP_PROXY/HTTPS_PROXY for loopback preview targets.
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != expectedAddr {
				return nil, fmt.Errorf("preview proxy refused non-loopback target %q", addr)
			}
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ip := net.ParseIP(host)
			if ip == nil || !ip.IsLoopback() {
				return nil, fmt.Errorf("preview proxy refused non-loopback IP %q", host)
			}
			return dialer.DialContext(ctx, "tcp4", expectedAddr)
		},
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       30 * time.Second,
	}
}

func (s *Server) handlePreviewProxy(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		if !s.isSameOriginRequest(r) {
			writeJSONError(w, http.StatusForbidden, "cross-origin preview request denied")
			return
		}
	default:
		w.Header().Set("Allow", "GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS")
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	wtID, suffix, hasSlash, ok := parsePreviewPath(r.URL.Path)
	if !ok || !safeWorktreeIDRe.MatchString(wtID) {
		writeJSONError(w, http.StatusNotFound, "unknown preview worktree")
		return
	}

	if s.deps.DevServer == nil {
		writeJSONError(w, http.StatusNotFound, "preview server not running")
		return
	}
	info, exists := s.deps.DevServer.Info(wtID)
	if !exists || info == nil {
		writeJSONError(w, http.StatusNotFound, "unknown preview worktree")
		return
	}

	// SSRF defense: strictly reject any non-loopback target host or invalid port.
	if !isStrictLoopbackHost(info.Host) {
		writeJSONError(w, http.StatusForbidden, "preview target must be loopback (127.0.0.1)")
		return
	}
	if info.Port <= 0 || info.Port > 65535 {
		writeJSONError(w, http.StatusForbidden, "invalid preview target port")
		return
	}
	if strings.EqualFold(info.Status, "stopped") || strings.EqualFold(info.Status, "error") || strings.EqualFold(info.Status, "failed") {
		writeJSONError(w, http.StatusNotFound, "preview server is not running")
		return
	}

	if !hasSlash && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		target := "/preview/" + wtID + "/"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
		return
	}

	targetURL := &url.URL{
		Scheme: "http",
		Host:   net.JoinHostPort("127.0.0.1", strconv.Itoa(info.Port)),
	}
	previewPrefix := "/preview/" + wtID

	proxy := &httputil.ReverseProxy{
		Transport: newLoopbackOnlyTransport(info.Port),
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(targetURL)
			pr.Out.Host = targetURL.Host
			pr.Out.URL.Path = suffix
			pr.Out.URL.RawPath = ""

			// Strip sensitive control-plane credentials and forwarding headers.
			for _, hdr := range []string{
				"Authorization",
				"Proxy-Authorization",
				"Cookie",
				"X-Forwarded-For",
				"X-Forwarded-Host",
				"X-Forwarded-Proto",
				"Forwarded",
			} {
				pr.Out.Header.Del(hdr)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			// Prevent untrusted previewed apps from overwriting control-plane cookies
			// or blocking same-origin iframe rendering inside the cockpit.
			resp.Header.Del("Set-Cookie")
			resp.Header.Del("X-Frame-Options")
			resp.Header.Set("Content-Security-Policy", PreviewCSPHeader)
			resp.Header.Set("X-Content-Type-Options", "nosniff")
			resp.Header.Set("Referrer-Policy", "no-referrer")

			// Rewrite root-relative or loopback Location redirects under /preview/{id}.
			if loc := strings.TrimSpace(resp.Header.Get("Location")); loc != "" {
				if u, err := url.Parse(loc); err == nil {
					if u.Scheme == "" && u.Host == "" && strings.HasPrefix(u.Path, "/") && !strings.HasPrefix(u.Path, previewPrefix+"/") {
						u.Path = previewPrefix + u.Path
						resp.Header.Set("Location", u.String())
					} else if (u.Scheme == "http" || u.Scheme == "https") && u.Host == targetURL.Host {
						u.Scheme = ""
						u.Host = ""
						if !strings.HasPrefix(u.Path, "/") {
							u.Path = "/" + u.Path
						}
						u.Path = previewPrefix + u.Path
						resp.Header.Set("Location", u.String())
					}
				}
			}
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			writeJSONError(rw, http.StatusBadGateway, "preview upstream unreachable: "+err.Error())
		},
	}

	proxy.ServeHTTP(w, r)
}
