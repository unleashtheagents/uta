package mcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Streamable HTTP header names defined by the MCP specification.
const (
	SessionHeader         = "Mcp-Session-Id"
	ProtocolVersionHeader = "MCP-Protocol-Version"

	// DefaultMaxHTTPSessions bounds concurrent Streamable HTTP sessions to
	// prevent unbounded memory growth from arbitrary Mcp-Session-Id headers.
	DefaultMaxHTTPSessions = 1024
	// DefaultHTTPSessionTTL evicts idle Streamable HTTP sessions after 1 hour.
	DefaultHTTPSessionTTL = time.Hour
)

var (
	maxHTTPSessions = DefaultMaxHTTPSessions
	httpSessionTTL  = DefaultHTTPSessionTTL
	httpNowFunc     = time.Now
)

// ProtectedResourceMetadata is the RFC 9728 OAuth Protected Resource Metadata
// document exposed at /.well-known/oauth-protected-resource when Bearer auth
// is enabled.
type ProtectedResourceMetadata struct {
	Resource               string   `json:"resource"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
}

// HTTPServerOptions configures the Streamable HTTP transport (/mcp).
type HTTPServerOptions struct {
	// Token, when non-empty, requires "Authorization: Bearer <Token>" on
	// every request.
	Token string
	// Path overrides the endpoint path (defaults to "/mcp").
	Path string
}

type httpSessionState struct {
	sess     *mcpSession
	lastSeen atomic.Int64 // UnixNano

	mu      sync.Mutex
	sseSubs map[chan []byte]struct{}
}

func newHTTPSessionState(id string, now time.Time) *httpSessionState {
	st := &httpSessionState{
		sess: &mcpSession{
			id:    id,
			proto: ProtocolVersion,
		},
		sseSubs: map[chan []byte]struct{}{},
	}
	st.touch(now)
	return st
}

func (st *httpSessionState) touch(now time.Time) {
	st.lastSeen.Store(now.UnixNano())
}

func (st *httpSessionState) lastSeenTime() time.Time {
	return time.Unix(0, st.lastSeen.Load())
}

func (st *httpSessionState) hasActiveSSE() bool {
	st.mu.Lock()
	n := len(st.sseSubs)
	st.mu.Unlock()
	return n > 0
}

func (st *httpSessionState) attachSSE(ch chan []byte) {
	st.mu.Lock()
	st.sseSubs[ch] = struct{}{}
	st.sess.setWriter(st.broadcast)
	st.mu.Unlock()
}

func (st *httpSessionState) detachSSE(ch chan []byte) {
	st.mu.Lock()
	delete(st.sseSubs, ch)
	if len(st.sseSubs) == 0 {
		st.sess.setWriter(nil)
	}
	st.mu.Unlock()
}

func (st *httpSessionState) broadcast(msg *Message) error {
	if msg == nil {
		return nil
	}
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.sseSubs) == 0 {
		return fmt.Errorf("no active SSE stream for session %s", st.sess.id)
	}
	delivered := false
	for ch := range st.sseSubs {
		select {
		case ch <- b:
			delivered = true
		default:
		}
	}
	if !delivered {
		return fmt.Errorf("SSE buffer full for session %s", st.sess.id)
	}
	return nil
}

func randomSessionID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("mcp-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func (s *Server) evictIdleHTTPSessionsLocked(now time.Time) {
	if httpSessionTTL <= 0 {
		return
	}
	for id, st := range s.httpSessions {
		if st == nil || (!st.hasActiveSSE() && now.Sub(st.lastSeenTime()) >= httpSessionTTL) {
			delete(s.httpSessions, id)
		}
	}
}

func (s *Server) evictOldestHTTPSessionLocked() {
	var (
		victimID     string
		victimSeen   int64
		victimHasSSE bool
		found        bool
	)
	for id, st := range s.httpSessions {
		if st == nil {
			delete(s.httpSessions, id)
			return
		}
		hasSSE := st.hasActiveSSE()
		seen := st.lastSeen.Load()
		if !found ||
			(victimHasSSE && !hasSSE) ||
			(victimHasSSE == hasSSE && seen < victimSeen) {
			victimID = id
			victimSeen = seen
			victimHasSSE = hasSSE
			found = true
		}
	}
	if found {
		delete(s.httpSessions, victimID)
	}
}

func (s *Server) getOrCreateHTTPSession(id string, create bool) *httpSessionState {
	s.httpMu.Lock()
	defer s.httpMu.Unlock()
	if s.httpSessions == nil {
		s.httpSessions = map[string]*httpSessionState{}
	}
	now := httpNowFunc()
	s.evictIdleHTTPSessionsLocked(now)

	if id != "" {
		if st, ok := s.httpSessions[id]; ok {
			st.touch(now)
			return st
		}
	}
	if !create {
		if st, ok := s.httpSessions["default"]; ok {
			st.touch(now)
			return st
		}
		for maxHTTPSessions > 0 && len(s.httpSessions) >= maxHTTPSessions {
			s.evictOldestHTTPSessionLocked()
		}
		st := newHTTPSessionState("default", now)
		s.httpSessions["default"] = st
		return st
	}
	if id == "" {
		id = randomSessionID()
	}
	for maxHTTPSessions > 0 && len(s.httpSessions) >= maxHTTPSessions {
		s.evictOldestHTTPSessionLocked()
	}
	st := newHTTPSessionState(id, now)
	s.httpSessions[id] = st
	return st
}

// HandleMessage dispatches a single JSON-RPC 2.0 request in-process without
// mutating stdio default-session state or active-request tables, making it
// safe for concurrent callers sharing one *Server instance.
func (s *Server) HandleMessage(ctx context.Context, msg Message) *Message {
	sess := &mcpSession{
		id:    "inproc",
		proto: ProtocolVersion,
	}
	return s.handleWithSession(ctx, sess, msg)
}

func (s *Server) deleteHTTPSession(id string) bool {
	if id == "" {
		return false
	}
	s.httpMu.Lock()
	_, ok := s.httpSessions[id]
	delete(s.httpSessions, id)
	s.httpMu.Unlock()
	return ok
}

// isLocalhostHost validates the HTTP Host header against loopback addresses
// to block DNS rebinding attacks against standalone local MCP HTTP listeners.
func isLocalhostHost(hostHeader string) bool {
	raw := strings.TrimSpace(hostHeader)
	if raw == "" {
		return false
	}
	host := raw
	if h, _, err := net.SplitHostPort(raw); err == nil {
		host = h
	} else if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		host = raw[1 : len(raw)-1]
	}
	host = strings.ToLower(strings.TrimSpace(host))
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

// isLocalhostOrigin validates the Origin header per MCP Streamable HTTP DNS
// rebinding guidance: when Origin is present, its host must be localhost,
// 127.0.0.1, or ::1.
func isLocalhostOrigin(r *http.Request) bool {
	if sec := r.Header.Get("Sec-Fetch-Site"); sec != "" &&
		sec != "same-origin" && sec != "same-site" && sec != "none" {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme == "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func checkBearerToken(r *http.Request, expected string) bool {
	if expected == "" {
		return true
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) < 7 || !strings.EqualFold(auth[:7], "Bearer ") {
		return false
	}
	got := strings.TrimSpace(auth[7:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

func requestBaseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	host := r.Host
	if host == "" {
		host = "localhost"
	}
	return scheme + "://" + host
}

// ServeHTTP allows *Server to be mounted directly on an http.ServeMux (e.g.
// mux.Handle("/mcp", mcpSrv)) with loopback Host/Origin DNS-rebinding guards
// and MCP 2025-11-25 Streamable HTTP semantics.
//   - POST accepts a single JSON-RPC 2.0 message or a JSON array batch,
//     returning 202 Accepted for notifications or 200 OK JSON/SSE response(s).
//   - GET streams SSE when Accept requests text/event-stream, or returns server
//     metadata JSON otherwise.
//   - DELETE tears down the session (if Mcp-Session-Id is provided) and returns 204.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !isLocalhostHost(r.Host) {
		http.Error(w, "forbidden host", http.StatusForbidden)
		return
	}
	if !isLocalhostOrigin(r) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	if pv := strings.TrimSpace(r.Header.Get(ProtocolVersionHeader)); pv != "" && !isSupportedProtocolVersion(pv) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(errorResponse(json.RawMessage("null"), CodeInvalidRequest, "unsupported "+ProtocolVersionHeader+": "+pv))
		return
	}

	switch r.Method {
	case http.MethodGet:
		if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			s.handleHTTPGetSSE(w, r)
			return
		}
		sid := strings.TrimSpace(r.Header.Get(SessionHeader))
		w.Header().Set(ProtocolVersionHeader, s.sessionProtocolVersion(sid))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"name":            s.name,
			"version":         s.version,
			"protocolVersion": ProtocolVersion,
			"transport":       "streamable-http",
			"tools":           s.ToolCount(),
		})

	case http.MethodDelete:
		if sid := strings.TrimSpace(r.Header.Get(SessionHeader)); sid != "" {
			s.deleteHTTPSession(sid)
		}
		w.WriteHeader(http.StatusNoContent)

	case http.MethodPost:
		s.handleHTTPPost(w, r)

	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// HTTPHandler returns an http.Handler implementing MCP 2025-11-25 Streamable
// HTTP (POST /mcp, GET /mcp SSE, DELETE /mcp) and RFC 9728 protected-resource
// metadata when Token is configured.
func (s *Server) HTTPHandler(opts HTTPServerOptions) http.Handler {
	endpoint := strings.TrimSpace(opts.Path)
	if endpoint == "" {
		endpoint = "/mcp"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
		if !isLocalhostHost(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if !isLocalhostOrigin(r) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if opts.Token == "" {
			http.NotFound(w, r)
			return
		}
		meta := ProtectedResourceMetadata{
			Resource:               requestBaseURL(r) + endpoint,
			BearerMethodsSupported: []string{"header"},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(meta)
	})
	mux.HandleFunc(endpoint, func(w http.ResponseWriter, r *http.Request) {
		if !isLocalhostHost(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if !isLocalhostOrigin(r) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		if !checkBearerToken(r, opts.Token) {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource"`, requestBaseURL(r)))
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if pv := strings.TrimSpace(r.Header.Get(ProtocolVersionHeader)); pv != "" && !isSupportedProtocolVersion(pv) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(errorResponse(json.RawMessage("null"), CodeInvalidRequest, "unsupported "+ProtocolVersionHeader+": "+pv))
			return
		}
		switch r.Method {
		case http.MethodPost:
			s.handleHTTPPost(w, r)
		case http.MethodGet:
			s.handleHTTPGetSSE(w, r)
		case http.MethodDelete:
			sid := strings.TrimSpace(r.Header.Get(SessionHeader))
			if sid == "" || !s.deleteHTTPSession(sid) {
				http.Error(w, "session not found", http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.Header().Set("Allow", "GET, POST, DELETE")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
	return mux
}

func (s *Server) handleHTTPPost(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	raw, err := io.ReadAll(io.LimitReader(r.Body, 16*1024*1024))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(errorResponse(json.RawMessage("null"), CodeParseError, "empty request body"))
		return
	}

	sid := strings.TrimSpace(r.Header.Get(SessionHeader))
	if bytes.HasPrefix(raw, []byte("[")) {
		var batch []Message
		if err := json.Unmarshal(raw, &batch); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(errorResponse(json.RawMessage("null"), CodeParseError, "parse batch: "+err.Error()))
			return
		}
		hasInit := false
		for _, m := range batch {
			if m.Method == "initialize" {
				hasInit = true
				break
			}
		}
		st := s.getOrCreateHTTPSession(sid, hasInit || sid != "")
		if st.sess.id != "default" {
			w.Header().Set(SessionHeader, st.sess.id)
		}
		var responses []*Message
		for _, msg := range batch {
			if msg.Method == "" && len(msg.ID) > 0 && string(msg.ID) != "null" {
				s.deliverClientResponse(&msg)
				continue
			}
			callCtx := withSession(r.Context(), st.sess)
			if (msg.Method == "tools/call" || msg.Method == "tasks/result") && len(msg.ID) > 0 && string(msg.ID) != "null" {
				cctx, cancel := context.WithCancel(callCtx)
				s.registerActive(msg.ID, cancel)
				resp := s.handleWithSession(cctx, st.sess, msg)
				s.removeActive(msg.ID)
				cancel()
				if resp != nil {
					responses = append(responses, resp)
				}
				continue
			}
			if resp := s.handleWithSession(callCtx, st.sess, msg); resp != nil {
				responses = append(responses, resp)
			}
		}
		w.Header().Set(ProtocolVersionHeader, st.sess.protocolVersion())
		if len(responses) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(responses)
		return
	}

	var msg Message
	if err := json.Unmarshal(raw, &msg); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(errorResponse(json.RawMessage("null"), CodeParseError, "parse error: "+err.Error()))
		return
	}

	// Client response to a server-initiated request (e.g. elicitation/create).
	if msg.Method == "" && len(msg.ID) > 0 && string(msg.ID) != "null" {
		s.deliverClientResponse(&msg)
		w.Header().Set(ProtocolVersionHeader, s.sessionProtocolVersion(sid))
		w.WriteHeader(http.StatusAccepted)
		return
	}

	isInit := msg.Method == "initialize"
	st := s.getOrCreateHTTPSession(sid, isInit || sid != "")
	if st.sess.id != "default" {
		w.Header().Set(SessionHeader, st.sess.id)
	}

	isNotification := len(msg.ID) == 0 || string(msg.ID) == "null"
	if isNotification {
		_ = s.handleWithSession(r.Context(), st.sess, msg)
		w.Header().Set(ProtocolVersionHeader, st.sess.protocolVersion())
		w.WriteHeader(http.StatusAccepted)
		return
	}

	callCtx, cancel := context.WithCancel(withSession(r.Context(), st.sess))
	defer cancel()
	if msg.Method == "tools/call" || msg.Method == "tasks/result" {
		s.registerActive(msg.ID, cancel)
		defer s.removeActive(msg.ID)
	}

	acceptsSSE := strings.Contains(r.Header.Get("Accept"), "text/event-stream")
	var (
		sseMu      sync.Mutex
		sseStarted bool
	)
	flusher, canFlush := w.(http.Flusher)
	if acceptsSSE && canFlush {
		callCtx = withRequestWriter(callCtx, func(out *Message) error {
			if out == nil {
				return nil
			}
			b, merr := json.Marshal(out)
			if merr != nil {
				return merr
			}
			sseMu.Lock()
			defer sseMu.Unlock()
			if !sseStarted {
				w.Header().Set(ProtocolVersionHeader, st.sess.protocolVersion())
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Cache-Control", "no-cache")
				w.Header().Set("Connection", "keep-alive")
				w.WriteHeader(http.StatusOK)
				sseStarted = true
			}
			if _, werr := fmt.Fprintf(w, "event: message\ndata: %s\n\n", b); werr != nil {
				return werr
			}
			flusher.Flush()
			return nil
		})
	}

	resp := s.handleWithSession(callCtx, st.sess, msg)
	sseMu.Lock()
	defer sseMu.Unlock()
	if sseStarted {
		if resp != nil {
			if b, merr := json.Marshal(resp); merr == nil {
				_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", b)
				flusher.Flush()
			}
		}
		return
	}
	w.Header().Set(ProtocolVersionHeader, st.sess.protocolVersion())
	w.Header().Set("Content-Type", "application/json")
	if resp == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) sessionProtocolVersion(id string) string {
	s.httpMu.Lock()
	st := s.httpSessions[id]
	s.httpMu.Unlock()
	if st == nil {
		return ProtocolVersion
	}
	return st.sess.protocolVersion()
}

func (s *Server) handleHTTPGetSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	sid := strings.TrimSpace(r.Header.Get(SessionHeader))
	st := s.getOrCreateHTTPSession(sid, sid != "")
	if st.sess.id != "default" {
		w.Header().Set(SessionHeader, st.sess.id)
	}

	ch := make(chan []byte, 64)
	st.attachSSE(ch)
	defer st.detachSSE(ch)

	w.Header().Set(ProtocolVersionHeader, st.sess.protocolVersion())
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, ": connected\n\n")
	flusher.Flush()

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case payload := <-ch:
			st.touch(httpNowFunc())
			if _, err := fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload); err != nil {
				return
			}
			flusher.Flush()
		case <-ticker.C:
			st.touch(httpNowFunc())
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}
