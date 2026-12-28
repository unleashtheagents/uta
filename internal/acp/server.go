package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/unleashtheagents/uta/internal/acp/proto"
	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/redact"
	"github.com/unleashtheagents/uta/internal/sentinel"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/textdiff"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/version"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

// Deps bundles the orchestrator dependencies required by an engine-backed ACP Server.
type Deps struct {
	Store             *store.Store
	Blobs             *store.Blobs
	Registry          *provider.Registry
	Usage             engine.UsageHook
	GlobalHome        string
	StateDir          string
	ProjectRoot       string
	ProjectName       string
	ContextDir        string
	Workdir           string
	DefaultWorker     string
	PreApprove        []string
	Direct            bool
	Mode              *profile.MissionProfile
	SubtaskTimeout    time.Duration
	RunTimeout        time.Duration
	PermissionTimeout time.Duration
	SubtaskEnv        []string
}

type turnRecord struct {
	goal   string
	answer string
}

type acpSession struct {
	mu                sync.Mutex
	id                string
	workdir           string
	worker            string
	direct            bool
	mode              *profile.MissionProfile
	mcpConfigPath     string
	priorRunSessionID string
	turns             []turnRecord
	sessionAllow      map[string]bool
	cancelPrompt      context.CancelFunc
}

func (sess *acpSession) hasSessionAllow(tool, pattern string) bool {
	if sess == nil {
		return false
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return sess.sessionAllow[tool] || sess.sessionAllow[pattern]
}

func (sess *acpSession) recordSessionAllow(pattern string) {
	if sess == nil || pattern == "" {
		return
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.sessionAllow == nil {
		sess.sessionAllow = map[string]bool{}
	}
	sess.sessionAllow[pattern] = true
}

// Server speaks the Agent Client Protocol over JSON-RPC 2.0 stdio, backed by
// uta's engine, store, post-profile ToolGate, Sentinel, HITL, checkpoint diffs,
// and slash directives.
type Server struct {
	version string
	deps    Deps

	mu       sync.RWMutex
	sessions map[string]*acpSession
	tempMCP  []string

	writeMu sync.Mutex
	writeFn func(*proto.Message) error

	clientReqMu     sync.Mutex
	nextClientReqID atomic.Int64
	pendingClient   map[string]chan *proto.Message
}

// NewServerWithDeps constructs a full engine-backed ACP server wired with
// checkpoint diffs, bidirectional session/request_permission, slash directives,
// SQLite session/load replay, Sentinel monitoring, and per-session SurfaceACP
// ledger sealing.
func NewServerWithDeps(ver string, deps Deps) *Server {
	if ver == "" {
		ver = version.Version
	}
	return &Server{
		version:       ver,
		deps:          deps,
		sessions:      map[string]*acpSession{},
		pendingClient: map[string]chan *proto.Message{},
	}
}

// Serve runs the newline-delimited JSON-RPC 2.0 loop over r and w until EOF,
// ctx cancellation, or a fatal write error.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "")

	var writeErr error
	writeMsg := func(msg *proto.Message) error {
		if msg == nil {
			return nil
		}
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		if writeErr != nil {
			return writeErr
		}
		if err := enc.Encode(msg); err != nil {
			writeErr = err
			return err
		}
		return nil
	}
	s.setWriter(writeMsg)
	defer func() {
		s.setWriter(nil)
		s.cancelAllSessions()
		s.failPendingClient(errors.New("acp server: stdio closed"))
		s.cleanupTempFiles()
	}()

	peekWriteErr := func() error {
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		return writeErr
	}

	var wg sync.WaitGroup
	for sc.Scan() {
		select {
		case <-ctx.Done():
			s.cancelAllSessions()
			s.failPendingClient(ctx.Err())
			wg.Wait()
			return ctx.Err()
		default:
		}
		if err := peekWriteErr(); err != nil {
			s.cancelAllSessions()
			s.failPendingClient(err)
			wg.Wait()
			return err
		}
		raw := sc.Bytes()
		if len(strings.TrimSpace(string(raw))) == 0 {
			continue
		}
		var msg proto.Message
		if err := json.Unmarshal(raw, &msg); err != nil {
			_ = writeMsg(proto.ErrorResponse(json.RawMessage("null"), proto.CodeParseError, "parse error: "+err.Error()))
			continue
		}
		// Client response to server-initiated session/request_permission.
		if msg.Method == "" && len(msg.ID) > 0 && string(msg.ID) != "null" {
			s.deliverClientResponse(&msg)
			continue
		}
		// Run session/prompt asynchronously so session/cancel and permission
		// responses can be processed while the turn is in flight.
		if msg.Method == "session/prompt" && len(msg.ID) > 0 && string(msg.ID) != "null" {
			wg.Add(1)
			go func(m proto.Message) {
				defer wg.Done()
				_ = writeMsg(s.handlePrompt(ctx, m.ID, m.Params))
			}(msg)
			continue
		}
		_ = writeMsg(s.handle(ctx, msg))
	}
	s.cancelAllSessions()
	s.failPendingClient(errors.New("acp server: input closed"))
	wg.Wait()
	if err := sc.Err(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return peekWriteErr()
}

func (s *Server) setWriter(fn func(*proto.Message) error) {
	s.clientReqMu.Lock()
	defer s.clientReqMu.Unlock()
	s.writeFn = fn
}

func (s *Server) sendMessage(msg *proto.Message) error {
	s.clientReqMu.Lock()
	fn := s.writeFn
	s.clientReqMu.Unlock()
	if fn == nil {
		return errors.New("acp server: no active writer")
	}
	return fn(msg)
}

func (s *Server) notifyUpdate(sessionID string, update proto.SessionUpdate) {
	params, err := json.Marshal(proto.SessionUpdateParams{
		SessionID: sessionID,
		Update:    update,
	})
	if err != nil {
		return
	}
	_ = s.sendMessage(&proto.Message{
		JSONRPC: "2.0",
		Method:  "session/update",
		Params:  params,
	})
}

// RequestPermission sends a bidirectional session/request_permission call to
// the IDE client and blocks until the client replies or ctx is cancelled.
func (s *Server) RequestPermission(ctx context.Context, params proto.PermissionParams) (proto.PermissionResult, error) {
	idNum := s.nextClientReqID.Add(1)
	key := strconv.FormatInt(idNum, 10)
	idRaw := json.RawMessage(key)

	paramsRaw, err := json.Marshal(params)
	if err != nil {
		return proto.PermissionResult{}, fmt.Errorf("marshal permission params: %w", err)
	}

	ch := make(chan *proto.Message, 1)
	s.clientReqMu.Lock()
	s.pendingClient[key] = ch
	s.clientReqMu.Unlock()
	defer func() {
		s.clientReqMu.Lock()
		delete(s.pendingClient, key)
		s.clientReqMu.Unlock()
	}()

	if err := s.sendMessage(&proto.Message{
		JSONRPC: "2.0",
		ID:      idRaw,
		Method:  "session/request_permission",
		Params:  paramsRaw,
	}); err != nil {
		return proto.PermissionResult{}, err
	}

	select {
	case <-ctx.Done():
		return proto.PermissionResult{Outcome: proto.PermissionOutcome{Outcome: "cancelled"}}, ctx.Err()
	case resp, ok := <-ch:
		if !ok || resp == nil {
			return proto.PermissionResult{}, errors.New("acp server: client closed before permission reply")
		}
		if resp.Error != nil {
			return proto.PermissionResult{}, fmt.Errorf("acp permission error (%d): %s", resp.Error.Code, resp.Error.Message)
		}
		var out proto.PermissionResult
		if err := json.Unmarshal(resp.Result, &out); err != nil {
			return proto.PermissionResult{}, fmt.Errorf("decode permission result: %w", err)
		}
		return out, nil
	}
}

func (s *Server) deliverClientResponse(msg *proto.Message) {
	key := proto.IDKey(msg.ID)
	if key == "" {
		return
	}
	s.clientReqMu.Lock()
	ch, ok := s.pendingClient[key]
	if ok {
		delete(s.pendingClient, key)
	}
	s.clientReqMu.Unlock()
	if ok {
		select {
		case ch <- msg:
		default:
		}
	}
}

func (s *Server) failPendingClient(err error) {
	s.clientReqMu.Lock()
	pending := s.pendingClient
	s.pendingClient = map[string]chan *proto.Message{}
	s.clientReqMu.Unlock()
	for _, ch := range pending {
		select {
		case ch <- &proto.Message{Error: &proto.RPCError{Code: proto.CodeInternalError, Message: err.Error()}}:
		default:
		}
		close(ch)
	}
}

func (s *Server) handle(ctx context.Context, msg proto.Message) *proto.Message {
	isNotification := len(msg.ID) == 0 || string(msg.ID) == "null"
	switch msg.Method {
	case "initialize":
		return s.handleInitialize(msg.ID, msg.Params)
	case "initialized", "notifications/initialized":
		return nil
	case "ping":
		return &proto.Message{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage(`{}`)}
	case "shutdown":
		return &proto.Message{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage(`{}`)}
	case "session/new":
		return s.handleSessionNew(ctx, msg.ID, msg.Params)
	case "session/load":
		return s.handleSessionLoad(ctx, msg.ID, msg.Params)
	case "session/set_mode":
		return s.handleSessionSetMode(msg.ID, msg.Params)
	case "session/cancel":
		s.handleSessionCancel(msg.Params)
		if isNotification {
			return nil
		}
		return &proto.Message{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage(`{}`)}
	default:
		if isNotification {
			return nil
		}
		return proto.ErrorResponse(msg.ID, proto.CodeMethodNotFound, "method not found: "+msg.Method)
	}
}

func negotiateACPVersion(raw json.RawMessage) int {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return proto.DefaultProtocolVersion
	}
	var n int
	if err := json.Unmarshal(raw, &n); err == nil && n > 0 {
		if n > proto.DefaultProtocolVersion {
			return proto.DefaultProtocolVersion
		}
		return n
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		if parsed, perr := strconv.Atoi(strings.TrimSpace(str)); perr == nil && parsed > 0 {
			if parsed > proto.DefaultProtocolVersion {
				return proto.DefaultProtocolVersion
			}
			return parsed
		}
	}
	return proto.DefaultProtocolVersion
}

func (s *Server) handleInitialize(id, paramsRaw json.RawMessage) *proto.Message {
	var p proto.InitializeParams
	if len(paramsRaw) > 0 {
		_ = json.Unmarshal(paramsRaw, &p)
	}
	return proto.OKResponse(id, proto.InitializeResult{
		ProtocolVersion: negotiateACPVersion(p.ProtocolVersion),
		AgentCapabilities: proto.AgentCapabilities{
			LoadSession: true,
			PromptCapabilities: proto.PromptCapabilities{
				Image:           true,
				EmbeddedContext: true,
				Audio:           false,
			},
			MCPCapabilities: proto.MCPCapabilities{
				HTTP: true,
				SSE:  true,
			},
		},
		AgentInfo: proto.ImplementationInfo{
			Name:    "uta",
			Title:   "Unleash The Agents (uta)",
			Version: s.version,
		},
	})
}

func (s *Server) resolveDefaultWorker(ctx context.Context) string {
	if strings.TrimSpace(s.deps.DefaultWorker) != "" {
		return strings.TrimSpace(s.deps.DefaultWorker)
	}
	if s.deps.Registry == nil {
		return ""
	}
	avail := s.availableProviderNames(ctx)
	for _, n := range avail {
		if n == "nebius" {
			return n
		}
	}
	if len(avail) > 0 {
		return avail[0]
	}
	return ""
}

func (s *Server) availableProviderNames(ctx context.Context) []string {
	if s.deps.Registry == nil {
		return nil
	}
	dets := s.deps.Registry.DetectAll(ctx)
	var out []string
	for _, name := range s.deps.Registry.Names() {
		if dets[name].Available {
			out = append(out, name)
		}
	}
	return out
}

func (s *Server) resolveWorkdir(cwd string) string {
	if trimmed := strings.TrimSpace(cwd); trimmed != "" {
		if abs, err := filepath.Abs(trimmed); err == nil {
			return abs
		}
		return trimmed
	}
	if s.deps.Workdir != "" {
		return s.deps.Workdir
	}
	if s.deps.ProjectRoot != "" {
		return s.deps.ProjectRoot
	}
	if wd, err := os.Getwd(); err == nil {
		return wd
	}
	return ""
}

func (s *Server) resolveProfileMode(modeID string) (*profile.MissionProfile, error) {
	trimmed := strings.TrimSpace(modeID)
	if trimmed == "" || trimmed == "none" {
		return nil, nil
	}
	profiles, _ := profile.LoadAll(s.deps.GlobalHome, s.deps.ProjectRoot)
	return profile.Find(profiles, trimmed)
}

func (s *Server) materializeMCPConfig(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" || string(trimmed) == "[]" || string(trimmed) == "{}" {
		return ""
	}
	type envEntry struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	type acpServerItem struct {
		Name    string          `json:"name"`
		Command string          `json:"command"`
		Args    []string        `json:"args,omitempty"`
		Env     json.RawMessage `json:"env,omitempty"`
	}
	servers := map[string]map[string]any{}
	parseEnv := func(envRaw json.RawMessage) map[string]string {
		if len(envRaw) == 0 {
			return nil
		}
		var m map[string]string
		if json.Unmarshal(envRaw, &m) == nil && len(m) > 0 {
			return m
		}
		var list []envEntry
		if json.Unmarshal(envRaw, &list) == nil && len(list) > 0 {
			out := make(map[string]string, len(list))
			for _, e := range list {
				if e.Name != "" {
					out[e.Name] = e.Value
				}
			}
			return out
		}
		return nil
	}

	var arr []acpServerItem
	if json.Unmarshal(trimmed, &arr) == nil {
		for _, item := range arr {
			if strings.TrimSpace(item.Name) == "" || strings.TrimSpace(item.Command) == "" {
				continue
			}
			entry := map[string]any{"command": item.Command}
			if len(item.Args) > 0 {
				entry["args"] = item.Args
			}
			if envMap := parseEnv(item.Env); len(envMap) > 0 {
				entry["env"] = envMap
			}
			servers[item.Name] = entry
		}
	} else {
		var obj map[string]acpServerItem
		if json.Unmarshal(trimmed, &obj) == nil {
			for name, item := range obj {
				if strings.TrimSpace(name) == "" || strings.TrimSpace(item.Command) == "" {
					continue
				}
				entry := map[string]any{"command": item.Command}
				if len(item.Args) > 0 {
					entry["args"] = item.Args
				}
				if envMap := parseEnv(item.Env); len(envMap) > 0 {
					entry["env"] = envMap
				}
				servers[name] = entry
			}
		}
	}
	if len(servers) == 0 {
		return ""
	}
	payload, err := json.Marshal(map[string]any{"mcpServers": servers})
	if err != nil {
		return ""
	}
	tmp, err := os.CreateTemp("", "uta-acp-mcp-*.json")
	if err != nil {
		return ""
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return ""
	}
	_ = tmp.Close()
	s.mu.Lock()
	s.tempMCP = append(s.tempMCP, tmp.Name())
	s.mu.Unlock()
	return tmp.Name()
}

func (s *Server) cleanupTempFiles() {
	s.mu.Lock()
	files := s.tempMCP
	s.tempMCP = nil
	s.mu.Unlock()
	for _, f := range files {
		_ = os.Remove(f)
	}
}

func (s *Server) handleSessionNew(ctx context.Context, id, paramsRaw json.RawMessage) *proto.Message {
	var p proto.NewSessionParams
	if len(paramsRaw) > 0 {
		if err := json.Unmarshal(paramsRaw, &p); err != nil {
			return proto.ErrorResponse(id, proto.CodeInvalidParams, "session/new: "+err.Error())
		}
	}

	mode := s.deps.Mode
	if strings.TrimSpace(p.Mode) != "" {
		resolvedMode, err := s.resolveProfileMode(p.Mode)
		if err != nil {
			return proto.ErrorResponse(id, proto.CodeInvalidParams, "session/new: "+err.Error())
		}
		mode = resolvedMode
	}

	workdir := s.resolveWorkdir(p.Cwd)
	worker := s.resolveDefaultWorker(ctx)
	sessionID := uuid.NewString()

	modeName := ""
	if mode != nil {
		modeName = mode.Name
	}
	if s.deps.Store != nil {
		meta, _ := json.Marshal(map[string]string{"surface": principal.SurfaceACP, "workdir": workdir})
		if err := s.deps.Store.CreateSession(store.Session{
			ID:        sessionID,
			Goal:      "ACP editor session",
			Worker:    firstNonEmpty(worker, "uta"),
			Status:    "pending",
			CreatedAt: time.Now(),
			MetaJSON:  string(meta),
			ModeName:  modeName,
			Surface:   principal.SurfaceACP,
		}); err != nil {
			return proto.ErrorResponse(id, proto.CodeInternalError, "create session: "+err.Error())
		}
	}

	sess := &acpSession{
		id:            sessionID,
		workdir:       workdir,
		worker:        worker,
		direct:        s.deps.Direct,
		mode:          mode,
		mcpConfigPath: s.materializeMCPConfig(p.MCPServers),
		sessionAllow:  map[string]bool{},
	}
	s.mu.Lock()
	s.sessions[sessionID] = sess
	s.mu.Unlock()

	return proto.OKResponse(id, proto.NewSessionResult{SessionID: sessionID})
}

func (s *Server) handleSessionLoad(ctx context.Context, id, paramsRaw json.RawMessage) *proto.Message {
	var p proto.LoadSessionParams
	if err := json.Unmarshal(paramsRaw, &p); err != nil {
		return proto.ErrorResponse(id, proto.CodeInvalidParams, "session/load: "+err.Error())
	}
	if strings.TrimSpace(p.SessionID) == "" {
		return proto.ErrorResponse(id, proto.CodeInvalidParams, "session/load: sessionId is required")
	}
	if s.deps.Store == nil {
		return proto.ErrorResponse(id, proto.CodeInternalError, "session/load: store is not configured")
	}

	resolvedID, err := s.deps.Store.ResolveSessionID(p.SessionID)
	if err != nil {
		return proto.ErrorResponse(id, proto.CodeInvalidParams, "session/load: "+err.Error())
	}
	stored, err := s.deps.Store.GetSession(resolvedID)
	if err != nil {
		return proto.ErrorResponse(id, proto.CodeInvalidParams, "session/load: "+err.Error())
	}

	workdir := s.resolveWorkdir(p.Cwd)
	worker := stored.Worker
	if worker == "" || worker == "uta" {
		worker = s.resolveDefaultWorker(ctx)
	}

	var mode *profile.MissionProfile
	if stored.ModeName != "" {
		if found, ferr := s.resolveProfileMode(stored.ModeName); ferr == nil {
			mode = found
		}
	} else {
		mode = s.deps.Mode
	}

	priorRun := ""
	if subs, serr := s.deps.Store.SubtaskListBySession(resolvedID, 1, 0); serr == nil && len(subs) > 0 {
		priorRun = resolvedID
	}

	s.mu.Lock()
	existing, hadInMem := s.sessions[resolvedID]
	if !hadInMem {
		existing = &acpSession{
			id:                resolvedID,
			workdir:           workdir,
			worker:            worker,
			direct:            s.deps.Direct,
			mode:              mode,
			mcpConfigPath:     s.materializeMCPConfig(p.MCPServers),
			priorRunSessionID: priorRun,
			sessionAllow:      map[string]bool{},
		}
		s.sessions[resolvedID] = existing
	} else {
		existing.mu.Lock()
		if p.Cwd != "" {
			existing.workdir = workdir
		}
		if len(p.MCPServers) > 0 {
			if mcpPath := s.materializeMCPConfig(p.MCPServers); mcpPath != "" {
				existing.mcpConfigPath = mcpPath
			}
		}
		existing.mu.Unlock()
	}
	s.mu.Unlock()

	// Replay recorded assistant chunks from SQLite so the editor restores history.
	if events, eerr := s.deps.Store.ListEvents(resolvedID, 0, 0); eerr == nil {
		for _, ev := range events {
			if ev.Kind == string(trajectory.SubtaskAssistantText) {
				var pl struct {
					Text string `json:"text"`
				}
				if json.Unmarshal(ev.Payload, &pl) == nil && strings.TrimSpace(pl.Text) != "" {
					clean, _ := redact.String(pl.Text)
					s.notifyUpdate(resolvedID, proto.SessionUpdate{
						SessionUpdate: proto.UpdateAgentMessageChunk,
						Content:       proto.ContentBlock{Type: "text", Text: clean},
					})
				}
			}
		}
	}

	return proto.OKResponse(id, proto.LoadSessionResult{SessionID: resolvedID})
}

func (s *Server) handleSessionSetMode(id, paramsRaw json.RawMessage) *proto.Message {
	var p struct {
		SessionID string `json:"sessionId"`
		ModeID    string `json:"modeId"`
	}
	if err := json.Unmarshal(paramsRaw, &p); err != nil || strings.TrimSpace(p.SessionID) == "" {
		return proto.ErrorResponse(id, proto.CodeInvalidParams, "sessionId and modeId are required")
	}
	sess := s.lookupSession(p.SessionID)
	if sess == nil {
		return proto.ErrorResponse(id, proto.CodeInvalidParams, "unknown session: "+p.SessionID)
	}
	found, err := s.resolveProfileMode(p.ModeID)
	if err != nil {
		return proto.ErrorResponse(id, proto.CodeInvalidParams, err.Error())
	}
	sess.mu.Lock()
	sess.mode = found
	sess.mu.Unlock()
	return proto.OKResponse(id, map[string]any{})
}

func (s *Server) handleSessionCancel(paramsRaw json.RawMessage) {
	var p proto.CancelParams
	if err := json.Unmarshal(paramsRaw, &p); err != nil || strings.TrimSpace(p.SessionID) == "" {
		return
	}
	sess := s.lookupSession(p.SessionID)
	if sess == nil {
		return
	}
	sess.mu.Lock()
	cancel := sess.cancelPrompt
	sess.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *Server) cancelAllSessions() {
	s.mu.RLock()
	list := make([]*acpSession, 0, len(s.sessions))
	for _, sess := range s.sessions {
		list = append(list, sess)
	}
	s.mu.RUnlock()
	for _, sess := range list {
		sess.mu.Lock()
		cancel := sess.cancelPrompt
		sess.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}
}

func (s *Server) lookupSession(id string) *acpSession {
	s.mu.RLock()
	sess := s.sessions[id]
	s.mu.RUnlock()
	if sess != nil {
		return sess
	}
	if s.deps.Store != nil {
		if resolved, err := s.deps.Store.ResolveSessionID(id); err == nil {
			s.mu.RLock()
			sess = s.sessions[resolved]
			s.mu.RUnlock()
		}
	}
	return sess
}

func extractPromptText(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", errors.New("prompt is empty")
	}
	var plain string
	if json.Unmarshal(trimmed, &plain) == nil {
		return strings.TrimSpace(plain), nil
	}
	var blocks []proto.ContentBlock
	if err := json.Unmarshal(trimmed, &blocks); err != nil {
		return "", fmt.Errorf("invalid prompt blocks: %w", err)
	}
	var parts []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		case "resource":
			if b.Resource != nil && strings.TrimSpace(b.Resource.Text) != "" {
				label := b.Resource.URI
				if label == "" {
					label = "attached-resource"
				}
				parts = append(parts, fmt.Sprintf("[resource %s]\n%s", label, b.Resource.Text))
			}
		case "resource_link":
			if strings.TrimSpace(b.URI) != "" {
				parts = append(parts, fmt.Sprintf("[resource_link %s]", b.URI))
			}
		case "image":
			mime := firstNonEmpty(b.MIMEType, "image/png")
			parts = append(parts, fmt.Sprintf("[attached image (%s)]", mime))
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n\n")), nil
}

func (s *Server) handlePrompt(ctx context.Context, id, paramsRaw json.RawMessage) *proto.Message {
	var p proto.PromptParams
	if err := json.Unmarshal(paramsRaw, &p); err != nil {
		return proto.ErrorResponse(id, proto.CodeInvalidParams, "session/prompt: "+err.Error())
	}
	if strings.TrimSpace(p.SessionID) == "" {
		return proto.ErrorResponse(id, proto.CodeInvalidParams, "session/prompt: sessionId is required")
	}
	sess := s.lookupSession(p.SessionID)
	if sess == nil {
		return proto.ErrorResponse(id, proto.CodeInvalidParams, "unknown session: "+p.SessionID)
	}

	promptText, err := extractPromptText(p.Prompt)
	if err != nil {
		return proto.ErrorResponse(id, proto.CodeInvalidParams, "session/prompt: "+err.Error())
	}
	if promptText == "" {
		return proto.ErrorResponse(id, proto.CodeInvalidParams, "session/prompt: prompt text is empty")
	}

	// Handle slash directives (/worker, /mode, /direct).
	if strings.HasPrefix(promptText, "/") {
		if handled, reply, derr := s.handleDirective(ctx, sess, promptText); handled {
			if derr != nil {
				return proto.ErrorResponse(id, proto.CodeInvalidParams, derr.Error())
			}
			s.notifyUpdate(sess.id, proto.SessionUpdate{
				SessionUpdate: proto.UpdateAgentMessageChunk,
				Content:       proto.ContentBlock{Type: "text", Text: reply},
			})
			return marshalPromptResult(id, proto.StopReasonEndTurn)
		}
	}

	sess.mu.Lock()
	worker := sess.worker
	direct := sess.direct
	mode := sess.mode
	workdir := sess.workdir
	mcpConfigPath := sess.mcpConfigPath
	priorRunID := sess.priorRunSessionID
	priorTurns := append([]turnRecord(nil), sess.turns...)
	sess.mu.Unlock()

	goal := promptText
	// Handle @agent inline routing for a single turn.
	if strings.HasPrefix(goal, "@") {
		rest := strings.TrimSpace(goal[1:])
		candidate, remainder, hasSpace := strings.Cut(rest, " ")
		if hasSpace && candidate != "" && s.deps.Registry != nil {
			if _, exists := s.deps.Registry.Get(candidate); exists {
				avail := s.availableProviderNames(ctx)
				if !sliceContains(avail, candidate) {
					return proto.ErrorResponse(id, proto.CodeInvalidParams, fmt.Sprintf("provider %q is not available", candidate))
				}
				worker = candidate
				goal = strings.TrimSpace(remainder)
				if goal == "" {
					return proto.ErrorResponse(id, proto.CodeInvalidParams, "usage: @<agent> <goal>")
				}
			}
		}
	}

	if worker == "" {
		worker = s.resolveDefaultWorker(ctx)
	}
	if worker == "" {
		return proto.ErrorResponse(id, proto.CodeInternalError, "no agent provider available on PATH")
	}

	canResumeProvider := false
	if priorRunID != "" && s.deps.Store != nil && s.deps.Registry != nil {
		if prov, ok := s.deps.Registry.Get(worker); ok {
			if _, okRes := prov.(provider.Resumable); okRes {
				if lastSub, lerr := s.deps.Store.LastSubtask(priorRunID); lerr == nil && lastSub.ProviderSessionID != "" {
					canResumeProvider = true
				}
			}
		}
	}

	approver := newSessionHITLApprover(s, sess.id)
	subTimeout := s.deps.SubtaskTimeout
	if subTimeout <= 0 {
		subTimeout = 10 * time.Minute
	}
	runTimeout := s.deps.RunTimeout
	if runTimeout <= 0 {
		runTimeout = 30 * time.Minute
	}

	// Build request, apply MissionProfile FIRST, then build ToolGate AFTER
	// ApplyProfile so profile AllowedTools/DeniedTools and filtered
	// PreApproveTools are enforced synchronously before any tool executes.
	var (
		resumeReq engine.ResumeRequest
		runReq    engine.RunRequest
	)
	if canResumeProvider {
		resumeReq = engine.ResumeRequest{
			PriorSessionID:  priorRunID,
			Goal:            goal,
			WorkerName:      worker,
			SubtaskTimeout:  subTimeout,
			RunTimeout:      runTimeout,
			PreApproveTools: append([]string(nil), s.deps.PreApprove...),
			Workdir:         workdir,
			Env:             append([]string(nil), s.deps.SubtaskEnv...),
			HITL:            approver,
			MCPConfigPath:   mcpConfigPath,
			Surface:         principal.SurfaceACP,
		}
		engine.ApplyProfileToResume(&resumeReq, mode)
		tg, tgErr := newSessionToolGate(s, sess, sess.id, workdir, resumeReq.PreApproveTools, resumeReq.AllowedTools, resumeReq.DeniedTools)
		if tgErr != nil {
			return proto.ErrorResponse(id, proto.CodeInternalError, "permissions: "+tgErr.Error())
		}
		resumeReq.ToolGate = tg
	} else {
		effectiveGoal := goal
		if len(priorTurns) > 0 {
			var hist strings.Builder
			hist.WriteString("Prior conversation context:\n")
			start := 0
			if len(priorTurns) > 4 {
				start = len(priorTurns) - 4
			}
			for _, tr := range priorTurns[start:] {
				fmt.Fprintf(&hist, "User: %s\nAssistant: %s\n\n", tr.goal, truncateText(tr.answer, 1200))
			}
			hist.WriteString("Current request:\n")
			hist.WriteString(goal)
			effectiveGoal = hist.String()
		}
		runReq = engine.RunRequest{
			Goal:               effectiveGoal,
			WorkerName:         worker,
			MaxParallel:        4,
			MaxSubtasks:        6,
			SubtaskTimeout:     subTimeout,
			RunTimeout:         runTimeout,
			PreApproveTools:    append([]string(nil), s.deps.PreApprove...),
			Workdir:            workdir,
			Env:                append([]string(nil), s.deps.SubtaskEnv...),
			ResumedFromSession: firstNonEmpty(priorRunID, sess.id),
			HITL:               approver,
			MCPConfigPath:      mcpConfigPath,
			Surface:            principal.SurfaceACP,
		}
		if direct {
			runReq.PreSetSubtasks = []engine.SubtaskSpec{{
				ID:     "direct",
				Title:  "direct turn",
				Prompt: effectiveGoal,
			}}
			runReq.SkipSynthesis = true
		}
		engine.ApplyProfile(&runReq, mode)
		tg, tgErr := newSessionToolGate(s, sess, sess.id, workdir, runReq.PreApproveTools, runReq.AllowedTools, runReq.DeniedTools)
		if tgErr != nil {
			return proto.ErrorResponse(id, proto.CodeInternalError, "permissions: "+tgErr.Error())
		}
		runReq.ToolGate = tg
	}

	promptCtx, cancelPrompt := context.WithCancel(ctx)
	sess.mu.Lock()
	if sess.cancelPrompt != nil {
		sess.cancelPrompt()
	}
	sess.cancelPrompt = cancelPrompt
	sess.mu.Unlock()
	defer func() {
		cancelPrompt()
		sess.mu.Lock()
		sess.cancelPrompt = nil
		sess.mu.Unlock()
	}()

	bus := trajectory.NewBus()
	recorder := trajectory.NewRecorder(s.deps.Store)
	var memStore *memory.Store
	var wbStore *whiteboard.Store
	if s.deps.Store != nil && s.deps.Store.DB != nil {
		memStore = memory.NewFromEnv(s.deps.Store.DB)
		wbStore = whiteboard.New(s.deps.Store.DB)
	}
	sup := engine.New(engine.Deps{
		Store:      s.deps.Store,
		Blobs:      s.deps.Blobs,
		Recorder:   recorder,
		Bus:        bus,
		Registry:   s.deps.Registry,
		Memory:     memStore,
		Whiteboard: wbStore,
		Usage:      s.deps.Usage,
	})

	isSingleStream := direct || canResumeProvider
	var streamedMessage strings.Builder
	streamDone := s.subscribeTurnUpdates(sess.id, workdir, bus, isSingleStream, &streamedMessage)

	watchCtx, cancelWatch := context.WithCancel(promptCtx)
	defer cancelWatch()
	sent := sentinel.NewSentinel(sentinel.Config{
		BudgetWallClock: runTimeout,
		PublishOnBus:    bus,
		Recorder:        recorder,
		Cancel:          cancelPrompt,
	})
	sentDone := make(chan struct{})
	go func() {
		defer close(sentDone)
		sent.Watch(watchCtx, bus)
	}()

	var (
		runRes engine.RunResult
		runErr error
	)
	if canResumeProvider {
		runRes, runErr = sup.Resume(promptCtx, resumeReq)
	} else {
		runRes, runErr = sup.Run(promptCtx, runReq)
	}

	bus.Shutdown()
	cancelWatch()
	<-streamDone
	<-sentDone

	if runRes.SessionID != "" {
		sess.mu.Lock()
		sess.priorRunSessionID = runRes.SessionID
		if runErr == nil {
			sess.turns = append(sess.turns, turnRecord{goal: goal, answer: runRes.FinalAnswer})
		}
		sess.mu.Unlock()
	}

	if promptCtx.Err() != nil && ctx.Err() == nil {
		return marshalPromptResult(id, proto.StopReasonCancelled)
	}
	if runErr != nil {
		if errors.Is(runErr, context.Canceled) {
			return marshalPromptResult(id, proto.StopReasonCancelled)
		}
		cleanErr, _ := redact.String(runErr.Error())
		return proto.ErrorResponse(id, proto.CodeInternalError, "prompt turn failed: "+cleanErr)
	}

	if strings.TrimSpace(runRes.FinalAnswer) != "" {
		cleanAns, _ := redact.String(runRes.FinalAnswer)
		if strings.TrimSpace(streamedMessage.String()) != strings.TrimSpace(cleanAns) {
			s.notifyUpdate(sess.id, proto.SessionUpdate{
				SessionUpdate: proto.UpdateAgentMessageChunk,
				Content:       proto.ContentBlock{Type: "text", Text: cleanAns},
			})
		}
	}
	return marshalPromptResult(id, proto.StopReasonEndTurn)
}

func (s *Server) handleDirective(ctx context.Context, sess *acpSession, line string) (bool, string, error) {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return false, "", nil
	}
	cmd := strings.TrimPrefix(fields[0], "/")
	args := fields[1:]

	switch cmd {
	case "worker":
		if len(args) == 0 {
			sess.mu.Lock()
			w := sess.worker
			sess.mu.Unlock()
			return true, fmt.Sprintf("worker: %s", firstNonEmpty(w, "(none)")), nil
		}
		target := args[0]
		avail := s.availableProviderNames(ctx)
		if !sliceContains(avail, target) {
			return true, "", fmt.Errorf("provider %q is not available (detected: %s)", target, strings.Join(avail, ", "))
		}
		sess.mu.Lock()
		sess.worker = target
		sess.mu.Unlock()
		return true, "worker: " + target, nil

	case "mode":
		if len(args) == 0 {
			sess.mu.Lock()
			m := sess.mode
			sess.mu.Unlock()
			if m == nil {
				return true, "mode: (none)", nil
			}
			return true, "mode: " + m.Name, nil
		}
		found, err := s.resolveProfileMode(args[0])
		if err != nil {
			return true, "", err
		}
		sess.mu.Lock()
		sess.mode = found
		sess.mu.Unlock()
		if found == nil {
			return true, "mode: (none)", nil
		}
		return true, "mode: " + found.Name, nil

	case "direct":
		sess.mu.Lock()
		switch {
		case len(args) == 0:
			sess.direct = !sess.direct
		case args[0] == "on" || args[0] == "true":
			sess.direct = true
		case args[0] == "off" || args[0] == "false":
			sess.direct = false
		default:
			sess.mu.Unlock()
			return true, "", errors.New("usage: /direct [on|off]")
		}
		nowDirect := sess.direct
		sess.mu.Unlock()
		if nowDirect {
			return true, "direct mode: on", nil
		}
		return true, "direct mode: off", nil
	}
	return false, "", nil
}

func (s *Server) subscribeTurnUpdates(acpSessionID, workdir string, bus *trajectory.Bus, singleStream bool, streamedMessage *strings.Builder) <-chan struct{} {
	done := make(chan struct{})
	ch := bus.Subscribe(256)
	go func() {
		defer close(done)
		var planEntries []proto.PlanEntry
		subtaskToSpec := map[string]string{}
		openCalls := map[string][]string{}
		callSeq := 0
		updatePlanStatus := func(specID, subtaskID, status string) {
			if specID == "" {
				specID = subtaskToSpec[subtaskID]
			}
			if specID == "" || len(planEntries) == 0 {
				return
			}
			changed := false
			for i := range planEntries {
				if planEntries[i].ID == specID {
					planEntries[i].Status = status
					changed = true
				}
			}
			if changed {
				copied := make([]proto.PlanEntry, len(planEntries))
				copy(copied, planEntries)
				s.notifyUpdate(acpSessionID, proto.SessionUpdate{
					SessionUpdate: proto.UpdatePlan,
					Entries:       copied,
				})
			}
		}

		for ev := range ch {
			switch ev.Kind {
			case trajectory.PlanRequested:
				var pl struct {
					Planner string `json:"planner"`
				}
				_ = json.Unmarshal(ev.Payload, &pl)
				msg := "Planning subtasks..."
				if pl.Planner != "" {
					msg = fmt.Sprintf("Planning subtasks with %s...", pl.Planner)
				}
				s.notifyUpdate(acpSessionID, proto.SessionUpdate{
					SessionUpdate: proto.UpdateAgentThoughtChunk,
					Content:       proto.ContentBlock{Type: "text", Text: msg},
				})

			case trajectory.PlanProposed:
				var pl struct {
					Subtasks []struct {
						ID    string `json:"id"`
						Title string `json:"title"`
					} `json:"subtasks"`
				}
				if json.Unmarshal(ev.Payload, &pl) == nil && len(pl.Subtasks) > 0 {
					planEntries = make([]proto.PlanEntry, 0, len(pl.Subtasks))
					for _, st := range pl.Subtasks {
						planEntries = append(planEntries, proto.PlanEntry{
							ID:       st.ID,
							Content:  firstNonEmpty(st.Title, st.ID),
							Priority: "medium",
							Status:   "pending",
						})
					}
					copied := make([]proto.PlanEntry, len(planEntries))
					copy(copied, planEntries)
					s.notifyUpdate(acpSessionID, proto.SessionUpdate{
						SessionUpdate: proto.UpdatePlan,
						Entries:       copied,
					})
				}

			case trajectory.SubtaskStarted:
				var pl struct {
					SpecID string `json:"spec_id"`
					Title  string `json:"title"`
					Worker string `json:"worker"`
				}
				_ = json.Unmarshal(ev.Payload, &pl)
				if pl.SpecID != "" && ev.SubtaskID != "" {
					subtaskToSpec[ev.SubtaskID] = pl.SpecID
				}
				updatePlanStatus(pl.SpecID, ev.SubtaskID, "in_progress")
				if !singleStream && pl.Title != "" {
					s.notifyUpdate(acpSessionID, proto.SessionUpdate{
						SessionUpdate: proto.UpdateAgentThoughtChunk,
						Content:       proto.ContentBlock{Type: "text", Text: fmt.Sprintf("Subtask %s (%s)", pl.Title, pl.Worker)},
					})
				}

			case trajectory.SubtaskAssistantText:
				var pl struct {
					Text    string `json:"text"`
					Thought string `json:"thought"`
				}
				if json.Unmarshal(ev.Payload, &pl) != nil {
					continue
				}
				if strings.TrimSpace(pl.Thought) != "" {
					cleanThought, _ := redact.String(pl.Thought)
					s.notifyUpdate(acpSessionID, proto.SessionUpdate{
						SessionUpdate: proto.UpdateAgentThoughtChunk,
						Content:       proto.ContentBlock{Type: "text", Text: cleanThought},
					})
				}
				if pl.Text != "" {
					cleanText, _ := redact.String(pl.Text)
					if singleStream {
						streamedMessage.WriteString(cleanText)
						s.notifyUpdate(acpSessionID, proto.SessionUpdate{
							SessionUpdate: proto.UpdateAgentMessageChunk,
							Content:       proto.ContentBlock{Type: "text", Text: cleanText},
						})
					} else {
						s.notifyUpdate(acpSessionID, proto.SessionUpdate{
							SessionUpdate: proto.UpdateAgentThoughtChunk,
							Content:       proto.ContentBlock{Type: "text", Text: cleanText},
						})
					}
				}

			case trajectory.SubtaskToolCall:
				toolName, callID, rawInput, summary := parseToolCallPayload(ev.Payload)
				if toolName == "" {
					continue
				}
				if callID == "" {
					callSeq++
					callID = fmt.Sprintf("tc-%d", callSeq)
				}
				openCalls[ev.SubtaskID] = append(openCalls[ev.SubtaskID], callID)
				title := toolName
				if summary != "" {
					title = toolName + ": " + summary
				}
				s.notifyUpdate(acpSessionID, proto.SessionUpdate{
					SessionUpdate: proto.UpdateToolCall,
					ToolCallID:    callID,
					Title:         title,
					Kind:          toolKindFor(toolName),
					Status:        "in_progress",
					RawInput:      rawInput,
				})

			case trajectory.SubtaskToolResult:
				callID, output, diffText, filePath, isErr := parseToolResultPayload(ev.Payload)
				if callID == "" {
					if q := openCalls[ev.SubtaskID]; len(q) > 0 {
						callID = q[0]
						openCalls[ev.SubtaskID] = q[1:]
					} else {
						callSeq++
						callID = fmt.Sprintf("tc-%d", callSeq)
					}
				}
				status := "completed"
				if isErr {
					status = "failed"
				}
				var items []proto.ToolCallContent
				if strings.TrimSpace(output) != "" {
					cleanOut, _ := redact.String(output)
					items = append(items, proto.ToolCallContent{
						Type:    "content",
						Content: &proto.ContentBlock{Type: "text", Text: cleanOut},
					})
				}
				if dc := s.buildDiffContent(ev.SessionID, workdir, filePath, diffText); dc != nil {
					items = append(items, *dc)
				}
				s.notifyUpdate(acpSessionID, proto.SessionUpdate{
					SessionUpdate: proto.UpdateToolCallUpdate,
					ToolCallID:    callID,
					Status:        status,
					Content:       items,
				})

			case trajectory.CapabilityGateDenied:
				var pl struct {
					Tool   string `json:"tool"`
					Reason string `json:"reason"`
				}
				_ = json.Unmarshal(ev.Payload, &pl)
				callSeq++
				callID := fmt.Sprintf("tc-denied-%d", callSeq)
				if q := openCalls[ev.SubtaskID]; len(q) > 0 {
					callID = q[len(q)-1]
					openCalls[ev.SubtaskID] = q[:len(q)-1]
				}
				cleanReason, _ := redact.String(firstNonEmpty(pl.Reason, "denied by capability gate"))
				s.notifyUpdate(acpSessionID, proto.SessionUpdate{
					SessionUpdate: proto.UpdateToolCallUpdate,
					ToolCallID:    callID,
					Status:        "failed",
					Content: []proto.ToolCallContent{{
						Type:    "content",
						Content: &proto.ContentBlock{Type: "text", Text: cleanReason},
					}},
				})

			case trajectory.SentinelAlert:
				var pl struct {
					Rule     string `json:"rule"`
					Severity string `json:"severity"`
					Message  string `json:"message"`
				}
				if json.Unmarshal(ev.Payload, &pl) == nil && strings.TrimSpace(pl.Message) != "" {
					cleanMsg, _ := redact.String(fmt.Sprintf("[sentinel/%s:%s] %s", firstNonEmpty(pl.Severity, "warn"), pl.Rule, pl.Message))
					s.notifyUpdate(acpSessionID, proto.SessionUpdate{
						SessionUpdate: proto.UpdateAgentThoughtChunk,
						Content:       proto.ContentBlock{Type: "text", Text: cleanMsg},
					})
				}

			case trajectory.SubtaskCompleted:
				var pl struct {
					SpecID string `json:"spec_id"`
				}
				_ = json.Unmarshal(ev.Payload, &pl)
				updatePlanStatus(pl.SpecID, ev.SubtaskID, "completed")

			case trajectory.SubtaskFailed:
				var pl struct {
					SpecID string `json:"spec_id"`
				}
				_ = json.Unmarshal(ev.Payload, &pl)
				updatePlanStatus(pl.SpecID, ev.SubtaskID, "failed")

			case trajectory.SynthesisStarted:
				s.notifyUpdate(acpSessionID, proto.SessionUpdate{
					SessionUpdate: proto.UpdateAgentThoughtChunk,
					Content:       proto.ContentBlock{Type: "text", Text: "Synthesizing results..."},
				})
			}
		}
	}()
	return done
}

func (s *Server) buildDiffContent(runSessionID, workdir, path, inlineDiff string) *proto.ToolCallContent {
	if path == "" && inlineDiff == "" {
		return nil
	}
	var before, after string
	hasBeforeAfter := false
	if path != "" && s.deps.Store != nil && s.deps.Blobs != nil && runSessionID != "" {
		rel := filepath.ToSlash(filepath.Clean(path))
		if cps, err := s.deps.Store.ListFileCheckpoints(runSessionID); err == nil {
			for _, cp := range cps {
				if cp.Path == rel {
					if cp.Existed && cp.BeforeRef != "" {
						var buf bytes.Buffer
						if gerr := s.deps.Blobs.Get(cp.BeforeRef, &buf); gerr == nil {
							before = buf.String()
						}
					}
					baseDir := firstNonEmpty(cp.Workdir, workdir)
					if data, rerr := os.ReadFile(filepath.Join(baseDir, filepath.FromSlash(cp.Path))); rerr == nil {
						after = string(data)
					}
					hasBeforeAfter = true
					break
				}
			}
		}
	}
	unified := inlineDiff
	if unified == "" && hasBeforeAfter && before != after {
		unified = textdiff.Unified(filepath.ToSlash(path), before, after)
	}
	if unified == "" && !hasBeforeAfter {
		return nil
	}
	cleanOld, _ := redact.String(before)
	cleanNew, _ := redact.String(after)
	cleanDiff, _ := redact.String(unified)
	return &proto.ToolCallContent{
		Type:        "diff",
		Path:        filepath.ToSlash(path),
		OldText:     cleanOld,
		NewText:     cleanNew,
		UnifiedDiff: cleanDiff,
	}
}

func parseToolCallPayload(raw json.RawMessage) (tool, callID string, rawInput any, summary string) {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return "", "", nil, ""
	}
	if v, ok := m["tool_name"].(string); ok && v != "" {
		tool = v
	} else if v, ok := m["name"].(string); ok && v != "" {
		tool = v
	}
	for _, k := range []string{"id", "call_id", "tool_use_id"} {
		if v, ok := m[k].(string); ok && v != "" {
			callID = v
			break
		}
	}
	if argStr, ok := m["arguments"].(string); ok && argStr != "" {
		var parsed any
		if json.Unmarshal([]byte(argStr), &parsed) == nil {
			rawInput = parsed
			summary = summarizeArgsMap(parsed)
		} else {
			rawInput = argStr
		}
	} else if inObj, ok := m["input"]; ok && inObj != nil {
		rawInput = inObj
		summary = summarizeArgsMap(inObj)
	}
	return tool, callID, rawInput, summary
}

func summarizeArgsMap(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	for _, k := range []string{"command", "path", "query", "pattern"} {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return truncateText(strings.TrimSpace(s), 96)
		}
	}
	return ""
}

func parseToolResultPayload(raw json.RawMessage) (callID, output, diffText, path string, isErr bool) {
	var p struct {
		ToolUseID string          `json:"tool_use_id"`
		Output    string          `json:"output"`
		Content   json.RawMessage `json:"content"`
		Diff      string          `json:"diff"`
		Path      string          `json:"path"`
		IsError   bool            `json:"is_error"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return "", "", "", "", false
	}
	out := p.Output
	if out == "" && len(p.Content) > 0 {
		var s string
		if json.Unmarshal(p.Content, &s) == nil {
			out = s
		} else {
			out = string(p.Content)
		}
	}
	return p.ToolUseID, out, p.Diff, p.Path, p.IsError
}

func marshalPromptResult(id json.RawMessage, stopReason string) *proto.Message {
	return proto.OKResponse(id, proto.PromptResult{StopReason: stopReason})
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func sliceContains(list []string, target string) bool {
	for _, x := range list {
		if x == target {
			return true
		}
	}
	return false
}

func truncateText(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}
