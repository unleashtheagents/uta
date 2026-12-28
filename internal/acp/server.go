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

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/redact"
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
	modeName          string
	mcpConfigPath     string
	priorRunSessionID string
	turns             []turnRecord
	toolGate          *ToolGate
	cancelPrompt      context.CancelFunc
}

// Server speaks the Agent Client Protocol over JSON-RPC 2.0 stdio.
// It supports two construction modes:
//   - NewServerWithDeps: full uta engine/store/ToolGate/HITL/diff/directive mode.
//   - NewServer: lightweight RunnerFunc callback mode (for embedded callers and tests).
type Server struct {
	name    string
	version string
	deps    Deps
	runner  RunnerFunc

	mu       sync.RWMutex
	sessions map[string]*acpSession
	tempMCP  []string

	writeMu sync.Mutex
	writeFn func(*Message) error

	clientReqMu     sync.Mutex
	nextClientReqID atomic.Int64
	pendingClient   map[string]chan *Message
}

// NewServer constructs an ACP stdio server backed by a RunnerFunc callback.
func NewServer(name, ver string, runner RunnerFunc) *Server {
	if strings.TrimSpace(name) == "" {
		name = "uta"
	}
	if strings.TrimSpace(ver) == "" {
		ver = version.Version
	}
	return &Server{
		name:          name,
		version:       ver,
		runner:        runner,
		sessions:      map[string]*acpSession{},
		pendingClient: map[string]chan *Message{},
	}
}

// NewServerWithDeps constructs a full engine-backed ACP server wired with
// checkpoint diffs, bidirectional session/request_permission, slash directives,
// SQLite session/load replay, and per-session SurfaceACP ledger sealing.
func NewServerWithDeps(ver string, deps Deps) *Server {
	if ver == "" {
		ver = version.Version
	}
	return &Server{
		name:          "uta",
		version:       ver,
		deps:          deps,
		sessions:      map[string]*acpSession{},
		pendingClient: map[string]chan *Message{},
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
	writeMsg := func(msg *Message) error {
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
		var msg Message
		if err := json.Unmarshal(raw, &msg); err != nil {
			_ = writeMsg(acpError(json.RawMessage("null"), CodeParseError, "parse error: "+err.Error()))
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
			go func(m Message) {
				defer wg.Done()
				if s.runner != nil {
					_ = writeMsg(s.handleRunnerPrompt(ctx, m.ID, m.Params))
					return
				}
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

func (s *Server) setWriter(fn func(*Message) error) {
	s.clientReqMu.Lock()
	defer s.clientReqMu.Unlock()
	s.writeFn = fn
}

func (s *Server) sendMessage(msg *Message) error {
	s.clientReqMu.Lock()
	fn := s.writeFn
	s.clientReqMu.Unlock()
	if fn == nil {
		return errors.New("acp server: no active writer")
	}
	return fn(msg)
}

func (s *Server) notifyUpdate(sessionID string, update SessionUpdate) {
	params, err := json.Marshal(SessionUpdateParams{
		SessionID: sessionID,
		Update:    update,
	})
	if err != nil {
		return
	}
	_ = s.sendMessage(&Message{
		JSONRPC: "2.0",
		Method:  "session/update",
		Params:  params,
	})
}

// RequestPermission sends a bidirectional session/request_permission call to
// the IDE client and blocks until the client replies or ctx is cancelled.
func (s *Server) RequestPermission(ctx context.Context, params PermissionParams) (PermissionResult, error) {
	idNum := s.nextClientReqID.Add(1)
	key := strconv.FormatInt(idNum, 10)
	idRaw := json.RawMessage(key)

	paramsRaw, err := json.Marshal(params)
	if err != nil {
		return PermissionResult{}, fmt.Errorf("marshal permission params: %w", err)
	}

	ch := make(chan *Message, 1)
	s.clientReqMu.Lock()
	s.pendingClient[key] = ch
	s.clientReqMu.Unlock()
	defer func() {
		s.clientReqMu.Lock()
		delete(s.pendingClient, key)
		s.clientReqMu.Unlock()
	}()

	if err := s.sendMessage(&Message{
		JSONRPC: "2.0",
		ID:      idRaw,
		Method:  "session/request_permission",
		Params:  paramsRaw,
	}); err != nil {
		return PermissionResult{}, err
	}

	select {
	case <-ctx.Done():
		return PermissionResult{Outcome: PermissionOutcome{Outcome: "cancelled"}}, ctx.Err()
	case resp, ok := <-ch:
		if !ok || resp == nil {
			return PermissionResult{}, errors.New("acp server: client closed before permission reply")
		}
		if resp.Error != nil {
			return PermissionResult{}, fmt.Errorf("acp permission error (%d): %s", resp.Error.Code, resp.Error.Message)
		}
		var out PermissionResult
		if err := json.Unmarshal(resp.Result, &out); err != nil {
			return PermissionResult{}, fmt.Errorf("decode permission result: %w", err)
		}
		return out, nil
	}
}

func (s *Server) deliverClientResponse(msg *Message) {
	key := acpIDKey(msg.ID)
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
	s.pendingClient = map[string]chan *Message{}
	s.clientReqMu.Unlock()
	for _, ch := range pending {
		select {
		case ch <- &Message{Error: &RPCError{Code: CodeInternalError, Message: err.Error()}}:
		default:
		}
		close(ch)
	}
}

func (s *Server) handle(ctx context.Context, msg Message) *Message {
	isNotification := len(msg.ID) == 0 || string(msg.ID) == "null"
	switch msg.Method {
	case "initialize":
		return s.handleInitialize(msg.ID, msg.Params)
	case "initialized", "notifications/initialized":
		return nil
	case "ping":
		return &Message{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage(`{}`)}
	case "shutdown":
		return &Message{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage(`{}`)}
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
		return &Message{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage(`{}`)}
	default:
		if isNotification {
			return nil
		}
		return acpError(msg.ID, CodeMethodNotFound, "method not found: "+msg.Method)
	}
}

func negotiateACPVersion(raw json.RawMessage) int {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return DefaultProtocolVersion
	}
	var n int
	if err := json.Unmarshal(raw, &n); err == nil && n > 0 {
		if n > DefaultProtocolVersion {
			return DefaultProtocolVersion
		}
		return n
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		if parsed, perr := strconv.Atoi(strings.TrimSpace(str)); perr == nil && parsed > 0 {
			if parsed > DefaultProtocolVersion {
				return DefaultProtocolVersion
			}
			return parsed
		}
	}
	return DefaultProtocolVersion
}

func (s *Server) handleInitialize(id, paramsRaw json.RawMessage) *Message {
	var p InitializeParams
	if len(paramsRaw) > 0 {
		_ = json.Unmarshal(paramsRaw, &p)
	}
	if s.runner != nil {
		return okResp(id, map[string]any{
			"protocolVersion": negotiateACPVersion(p.ProtocolVersion),
			"agentCapabilities": map[string]any{
				"loadSession": true,
				"promptCapabilities": map[string]any{
					"embeddedContext": true,
					"image":           false,
				},
			},
			"agentInfo": map[string]any{
				"name":    s.name,
				"title":   "uta — AI Director & Multi-Agent Coordinator",
				"version": s.version,
			},
		})
	}
	res := InitializeResult{
		ProtocolVersion: negotiateACPVersion(p.ProtocolVersion),
		AgentCapabilities: AgentCapabilities{
			LoadSession: true,
			PromptCapabilities: PromptCapabilities{
				Image:           true,
				EmbeddedContext: true,
				Audio:           false,
			},
			MCPCapabilities: MCPCapabilities{
				HTTP: true,
				SSE:  true,
			},
		},
		AgentInfo: ImplementationInfo{
			Name:    "uta",
			Title:   "Unleash The Agents (uta)",
			Version: s.version,
		},
	}
	b, err := json.Marshal(res)
	if err != nil {
		return acpError(id, CodeInternalError, err.Error())
	}
	return &Message{JSONRPC: "2.0", ID: id, Result: b}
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

func (s *Server) handleSessionNew(ctx context.Context, id, paramsRaw json.RawMessage) *Message {
	var p NewSessionParams
	if len(paramsRaw) > 0 {
		if err := json.Unmarshal(paramsRaw, &p); err != nil {
			return acpError(id, CodeInvalidParams, "session/new: "+err.Error())
		}
	}
	if s.runner != nil {
		sid := "acp-" + uuid.NewString()
		s.mu.Lock()
		s.sessions[sid] = &acpSession{id: sid, workdir: p.Cwd, modeName: p.Mode}
		s.mu.Unlock()
		return okResp(id, map[string]any{
			"sessionId": sid,
			"modes": map[string]any{
				"currentModeId": firstNonEmpty(p.Mode, "default"),
				"availableModes": []map[string]any{
					{"id": "default", "name": "Director (Default)", "description": "DAG decomposition across available agents"},
					{"id": "dev", "name": "Developer", "description": "Full edit/test/worktree engineering mode"},
					{"id": "audit", "name": "Security Audit", "description": "Read-only hash-chained audit mode"},
					{"id": "research", "name": "Deep Research", "description": "Parallel multi-agent synthesis"},
					{"id": "ops", "name": "Operations", "description": "Guarded operational diagnosis and remediation"},
				},
			},
		})
	}

	workdir := s.resolveWorkdir(p.Cwd)
	worker := s.resolveDefaultWorker(ctx)
	sessionID := uuid.NewString()

	tg, err := newSessionToolGate(s, sessionID, workdir, s.deps.PreApprove)
	if err != nil {
		return acpError(id, CodeInternalError, "permissions: "+err.Error())
	}

	modeName := ""
	if s.deps.Mode != nil {
		modeName = s.deps.Mode.Name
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
			return acpError(id, CodeInternalError, "create session: "+err.Error())
		}
	}

	sess := &acpSession{
		id:            sessionID,
		workdir:       workdir,
		worker:        worker,
		direct:        s.deps.Direct,
		mode:          s.deps.Mode,
		mcpConfigPath: s.materializeMCPConfig(p.MCPServers),
		toolGate:      tg,
	}
	s.mu.Lock()
	s.sessions[sessionID] = sess
	s.mu.Unlock()

	b, err := json.Marshal(NewSessionResult{SessionID: sessionID})
	if err != nil {
		return acpError(id, CodeInternalError, err.Error())
	}
	return &Message{JSONRPC: "2.0", ID: id, Result: b}
}

func (s *Server) handleSessionLoad(ctx context.Context, id, paramsRaw json.RawMessage) *Message {
	var p LoadSessionParams
	if err := json.Unmarshal(paramsRaw, &p); err != nil {
		return acpError(id, CodeInvalidParams, "session/load: "+err.Error())
	}
	if strings.TrimSpace(p.SessionID) == "" {
		return acpError(id, CodeInvalidParams, "session/load: sessionId is required")
	}
	if s.runner != nil {
		s.mu.Lock()
		if _, exists := s.sessions[p.SessionID]; !exists {
			s.sessions[p.SessionID] = &acpSession{
				id:                p.SessionID,
				workdir:           p.Cwd,
				priorRunSessionID: strings.TrimPrefix(p.SessionID, "acp-"),
			}
		}
		s.mu.Unlock()
		return okResp(id, map[string]any{"sessionId": p.SessionID})
	}
	if s.deps.Store == nil {
		return acpError(id, CodeInternalError, "session/load: store is not configured")
	}

	resolvedID, err := s.deps.Store.ResolveSessionID(p.SessionID)
	if err != nil {
		return acpError(id, CodeInvalidParams, "session/load: "+err.Error())
	}
	stored, err := s.deps.Store.GetSession(resolvedID)
	if err != nil {
		return acpError(id, CodeInvalidParams, "session/load: "+err.Error())
	}

	workdir := s.resolveWorkdir(p.Cwd)
	worker := stored.Worker
	if worker == "" || worker == "uta" {
		worker = s.resolveDefaultWorker(ctx)
	}

	var mode *profile.MissionProfile
	if stored.ModeName != "" {
		profiles, _ := profile.LoadAll(s.deps.GlobalHome, s.deps.ProjectRoot)
		if found, ferr := profile.Find(profiles, stored.ModeName); ferr == nil {
			mode = found
		}
	} else {
		mode = s.deps.Mode
	}

	tg, err := newSessionToolGate(s, resolvedID, workdir, s.deps.PreApprove)
	if err != nil {
		return acpError(id, CodeInternalError, "permissions: "+err.Error())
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
			toolGate:          tg,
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
					s.notifyUpdate(resolvedID, SessionUpdate{
						SessionUpdate: UpdateAgentMessageChunk,
						Content:       ContentBlock{Type: "text", Text: clean},
					})
				}
			}
		}
	}

	b, err := json.Marshal(LoadSessionResult{SessionID: resolvedID})
	if err != nil {
		return acpError(id, CodeInternalError, err.Error())
	}
	return &Message{JSONRPC: "2.0", ID: id, Result: b}
}

func (s *Server) handleSessionSetMode(id, paramsRaw json.RawMessage) *Message {
	var p struct {
		SessionID string `json:"sessionId"`
		ModeID    string `json:"modeId"`
	}
	if err := json.Unmarshal(paramsRaw, &p); err != nil || strings.TrimSpace(p.SessionID) == "" {
		return acpError(id, CodeInvalidParams, "sessionId and modeId are required")
	}
	sess := s.lookupSession(p.SessionID)
	if sess == nil {
		if s.runner != nil {
			return okResp(id, map[string]any{})
		}
		return acpError(id, CodeInvalidParams, "unknown session: "+p.SessionID)
	}
	if s.runner != nil {
		sess.mu.Lock()
		sess.modeName = p.ModeID
		sess.mu.Unlock()
		return okResp(id, map[string]any{})
	}
	modeID := strings.TrimSpace(p.ModeID)
	if modeID == "" || modeID == "none" {
		sess.mu.Lock()
		sess.mode = nil
		sess.mu.Unlock()
		return okResp(id, map[string]any{})
	}
	profiles, _ := profile.LoadAll(s.deps.GlobalHome, s.deps.ProjectRoot)
	found, err := profile.Find(profiles, modeID)
	if err != nil {
		return acpError(id, CodeInvalidParams, err.Error())
	}
	sess.mu.Lock()
	sess.mode = found
	sess.mu.Unlock()
	return okResp(id, map[string]any{})
}

func (s *Server) handleSessionCancel(paramsRaw json.RawMessage) {
	var p CancelParams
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

func extractPromptGoal(blocks []ContentBlock) string {
	var parts []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		case "resource":
			if b.Resource != nil && strings.TrimSpace(b.Resource.Text) != "" {
				header := b.Resource.URI
				if header == "" {
					header = "embedded-resource"
				}
				parts = append(parts, fmt.Sprintf("--- %s ---\n%s", header, b.Resource.Text))
			}
		}
	}
	return strings.Join(parts, "\n\n")
}

func (s *Server) handleRunnerPrompt(parent context.Context, id, paramsRaw json.RawMessage) *Message {
	var p struct {
		SessionID string         `json:"sessionId"`
		Prompt    []ContentBlock `json:"prompt"`
	}
	if err := json.Unmarshal(paramsRaw, &p); err != nil {
		return errResp(id, CodeInvalidParams, "invalid session/prompt params: "+err.Error())
	}
	if strings.TrimSpace(p.SessionID) == "" {
		return errResp(id, CodeInvalidParams, "sessionId is required")
	}
	goal := extractPromptGoal(p.Prompt)
	if strings.TrimSpace(goal) == "" {
		return errResp(id, CodeInvalidParams, "prompt contains no text")
	}
	if s.runner == nil {
		return errResp(id, CodeInternalError, "ACP runner is not configured")
	}

	s.mu.Lock()
	sess, ok := s.sessions[p.SessionID]
	if !ok {
		sess = &acpSession{id: p.SessionID}
		s.sessions[p.SessionID] = sess
	}
	s.mu.Unlock()

	promptCtx, cancel := context.WithCancel(parent)
	sess.mu.Lock()
	priorEngineSession := sess.priorRunSessionID
	cwd := sess.workdir
	mode := sess.modeName
	if sess.cancelPrompt != nil {
		sess.cancelPrompt()
	}
	sess.cancelPrompt = cancel
	sess.mu.Unlock()

	defer func() {
		cancel()
		sess.mu.Lock()
		sess.cancelPrompt = nil
		sess.mu.Unlock()
	}()

	bus := trajectory.NewBus()
	streamedChunks := false
	bridgeDone := make(chan struct{})
	events := bus.Subscribe(256)
	go func() {
		defer close(bridgeDone)
		type planEntry struct {
			id      string
			content string
			status  string
		}
		var entries []planEntry
		subtaskToSpec := map[string]string{}

		emitUpdate := func(update map[string]any) {
			b, err := json.Marshal(map[string]any{
				"sessionId": p.SessionID,
				"update":    update,
			})
			if err != nil {
				return
			}
			_ = s.sendMessage(&Message{
				JSONRPC: "2.0",
				Method:  "session/update",
				Params:  b,
			})
		}
		emitPlan := func() {
			if len(entries) == 0 {
				return
			}
			wire := make([]map[string]any, 0, len(entries))
			for _, e := range entries {
				wire = append(wire, map[string]any{
					"content":  e.content,
					"status":   e.status,
					"priority": "medium",
				})
			}
			emitUpdate(map[string]any{
				"sessionUpdate": "plan",
				"entries":       wire,
			})
		}

		for ev := range events {
			switch ev.Kind {
			case trajectory.PlanProposed:
				var pl struct {
					Subtasks []struct {
						ID     string `json:"id"`
						Title  string `json:"title"`
						Worker string `json:"worker"`
					} `json:"subtasks"`
				}
				if json.Unmarshal(ev.Payload, &pl) == nil && len(pl.Subtasks) > 0 {
					entries = entries[:0]
					for i, st := range pl.Subtasks {
						sid := firstNonEmpty(st.ID, fmt.Sprintf("s%d", i+1))
						label := firstNonEmpty(st.Title, sid)
						if st.Worker != "" {
							label = fmt.Sprintf("[%s @%s] %s", sid, st.Worker, label)
						} else {
							label = fmt.Sprintf("[%s] %s", sid, label)
						}
						entries = append(entries, planEntry{id: sid, content: label, status: "pending"})
					}
					emitPlan()
				}
			case trajectory.SubtaskStarted:
				var st struct {
					SpecID string `json:"spec_id"`
				}
				if json.Unmarshal(ev.Payload, &st) == nil && st.SpecID != "" {
					subtaskToSpec[ev.SubtaskID] = st.SpecID
					for i := range entries {
						if entries[i].id == st.SpecID {
							entries[i].status = "in_progress"
						}
					}
					emitPlan()
				}
			case trajectory.SubtaskCompleted:
				specID := subtaskToSpec[ev.SubtaskID]
				for i := range entries {
					if entries[i].id == specID {
						entries[i].status = "completed"
					}
				}
				emitPlan()
			case trajectory.SubtaskToolCall:
				var tc struct {
					Tool      string `json:"tool_name"`
					Arguments string `json:"arguments"`
				}
				if json.Unmarshal(ev.Payload, &tc) == nil && tc.Tool != "" {
					callID := ev.SubtaskID + ":" + fmt.Sprint(ev.Seq)
					emitUpdate(map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    callID,
						"title":         tc.Tool,
						"status":        "in_progress",
						"rawInput":      tc.Arguments,
					})
				}
			case trajectory.SubtaskAssistantText:
				var txt struct {
					Text string `json:"text"`
				}
				if json.Unmarshal(ev.Payload, &txt) == nil && txt.Text != "" {
					if len(entries) <= 1 {
						streamedChunks = true
						emitUpdate(map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content": map[string]any{
								"type": "text",
								"text": txt.Text,
							},
						})
					}
				}
			}
		}
	}()

	res, runErr := s.runner(promptCtx, PromptRunRequest{
		ACPSessionID:   p.SessionID,
		PriorSessionID: priorEngineSession,
		Cwd:            cwd,
		Goal:           goal,
		Mode:           mode,
	}, bus)
	bus.Shutdown()
	<-bridgeDone

	if res.EngineSessionID != "" {
		sess.mu.Lock()
		sess.priorRunSessionID = res.EngineSessionID
		sess.mu.Unlock()
	}

	if runErr != nil {
		if errors.Is(runErr, context.Canceled) && parent.Err() == nil {
			return okResp(id, map[string]any{"stopReason": StopReasonCancelled})
		}
		return errResp(id, CodeInternalError, runErr.Error())
	}

	if !streamedChunks && !res.StreamedText && strings.TrimSpace(res.FinalAnswer) != "" {
		b, err := json.Marshal(map[string]any{
			"sessionId": p.SessionID,
			"update": map[string]any{
				"sessionUpdate": UpdateAgentMessageChunk,
				"content": map[string]any{
					"type": "text",
					"text": res.FinalAnswer,
				},
			},
		})
		if err == nil {
			_ = s.sendMessage(&Message{JSONRPC: "2.0", Method: "session/update", Params: b})
		}
	}

	return okResp(id, map[string]any{
		"stopReason": StopReasonEndTurn,
	})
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
	var blocks []ContentBlock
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

func (s *Server) handlePrompt(ctx context.Context, id, paramsRaw json.RawMessage) *Message {
	var p PromptParams
	if err := json.Unmarshal(paramsRaw, &p); err != nil {
		return acpError(id, CodeInvalidParams, "session/prompt: "+err.Error())
	}
	if strings.TrimSpace(p.SessionID) == "" {
		return acpError(id, CodeInvalidParams, "session/prompt: sessionId is required")
	}
	sess := s.lookupSession(p.SessionID)
	if sess == nil {
		return acpError(id, CodeInvalidParams, "unknown session: "+p.SessionID)
	}

	promptText, err := extractPromptText(p.Prompt)
	if err != nil {
		return acpError(id, CodeInvalidParams, "session/prompt: "+err.Error())
	}
	if promptText == "" {
		return acpError(id, CodeInvalidParams, "session/prompt: prompt text is empty")
	}

	// Handle slash directives (/worker, /mode, /direct).
	if strings.HasPrefix(promptText, "/") {
		if handled, reply, derr := s.handleDirective(ctx, sess, promptText); handled {
			if derr != nil {
				return acpError(id, CodeInvalidParams, derr.Error())
			}
			s.notifyUpdate(sess.id, SessionUpdate{
				SessionUpdate: UpdateAgentMessageChunk,
				Content:       ContentBlock{Type: "text", Text: reply},
			})
			return marshalPromptResult(id, StopReasonEndTurn)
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
	toolGate := sess.toolGate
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
					return acpError(id, CodeInvalidParams, fmt.Sprintf("provider %q is not available", candidate))
				}
				worker = candidate
				goal = strings.TrimSpace(remainder)
				if goal == "" {
					return acpError(id, CodeInvalidParams, "usage: @<agent> <goal>")
				}
			}
		}
	}

	if worker == "" {
		worker = s.resolveDefaultWorker(ctx)
	}
	if worker == "" {
		return acpError(id, CodeInternalError, "no agent provider available on PATH")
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

	isSingleStream := direct || canResumeProvider
	var streamedMessage strings.Builder
	streamDone := s.subscribeTurnUpdates(sess.id, workdir, bus, isSingleStream, &streamedMessage)

	approver := newSessionHITLApprover(s, sess.id)
	subTimeout := s.deps.SubtaskTimeout
	if subTimeout <= 0 {
		subTimeout = 10 * time.Minute
	}
	runTimeout := s.deps.RunTimeout
	if runTimeout <= 0 {
		runTimeout = 30 * time.Minute
	}

	var (
		runRes engine.RunResult
		runErr error
	)
	if canResumeProvider {
		rreq := engine.ResumeRequest{
			PriorSessionID:  priorRunID,
			Goal:            goal,
			WorkerName:      worker,
			SubtaskTimeout:  subTimeout,
			RunTimeout:      runTimeout,
			PreApproveTools: s.deps.PreApprove,
			Workdir:         workdir,
			Env:             append([]string(nil), s.deps.SubtaskEnv...),
			ToolGate:        toolGate,
			HITL:            approver,
			MCPConfigPath:   mcpConfigPath,
		}
		engine.ApplyProfileToResume(&rreq, mode)
		runRes, runErr = sup.Resume(promptCtx, rreq)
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
		rreq := engine.RunRequest{
			Goal:               effectiveGoal,
			WorkerName:         worker,
			MaxParallel:        4,
			MaxSubtasks:        6,
			SubtaskTimeout:     subTimeout,
			RunTimeout:         runTimeout,
			PreApproveTools:    s.deps.PreApprove,
			Workdir:            workdir,
			Env:                append([]string(nil), s.deps.SubtaskEnv...),
			ResumedFromSession: firstNonEmpty(priorRunID, sess.id),
			ToolGate:           toolGate,
			HITL:               approver,
			MCPConfigPath:      mcpConfigPath,
		}
		if direct {
			rreq.PreSetSubtasks = []engine.SubtaskSpec{{
				ID:     "direct",
				Title:  "direct turn",
				Prompt: effectiveGoal,
			}}
			rreq.SkipSynthesis = true
		}
		engine.ApplyProfile(&rreq, mode)
		runRes, runErr = sup.Run(promptCtx, rreq)
	}

	bus.Shutdown()
	<-streamDone

	if runRes.SessionID != "" {
		sess.mu.Lock()
		sess.priorRunSessionID = runRes.SessionID
		if runErr == nil {
			sess.turns = append(sess.turns, turnRecord{goal: goal, answer: runRes.FinalAnswer})
		}
		sess.mu.Unlock()
	}

	if promptCtx.Err() != nil && ctx.Err() == nil {
		return marshalPromptResult(id, StopReasonCancelled)
	}
	if runErr != nil {
		if errors.Is(runErr, context.Canceled) {
			return marshalPromptResult(id, StopReasonCancelled)
		}
		cleanErr, _ := redact.String(runErr.Error())
		return acpError(id, CodeInternalError, "prompt turn failed: "+cleanErr)
	}

	if strings.TrimSpace(runRes.FinalAnswer) != "" {
		cleanAns, _ := redact.String(runRes.FinalAnswer)
		if strings.TrimSpace(streamedMessage.String()) != strings.TrimSpace(cleanAns) {
			s.notifyUpdate(sess.id, SessionUpdate{
				SessionUpdate: UpdateAgentMessageChunk,
				Content:       ContentBlock{Type: "text", Text: cleanAns},
			})
		}
	}
	return marshalPromptResult(id, StopReasonEndTurn)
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
		if args[0] == "none" {
			sess.mu.Lock()
			sess.mode = nil
			sess.mu.Unlock()
			return true, "mode: (none)", nil
		}
		profiles, _ := profile.LoadAll(s.deps.GlobalHome, s.deps.ProjectRoot)
		found, err := profile.Find(profiles, args[0])
		if err != nil {
			return true, "", err
		}
		sess.mu.Lock()
		sess.mode = found
		sess.mu.Unlock()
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
		var planEntries []PlanEntry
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
				copied := make([]PlanEntry, len(planEntries))
				copy(copied, planEntries)
				s.notifyUpdate(acpSessionID, SessionUpdate{
					SessionUpdate: UpdatePlan,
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
				s.notifyUpdate(acpSessionID, SessionUpdate{
					SessionUpdate: UpdateAgentThoughtChunk,
					Content:       ContentBlock{Type: "text", Text: msg},
				})

			case trajectory.PlanProposed:
				var pl struct {
					Subtasks []struct {
						ID    string `json:"id"`
						Title string `json:"title"`
					} `json:"subtasks"`
				}
				if json.Unmarshal(ev.Payload, &pl) == nil && len(pl.Subtasks) > 0 {
					planEntries = make([]PlanEntry, 0, len(pl.Subtasks))
					for _, st := range pl.Subtasks {
						planEntries = append(planEntries, PlanEntry{
							ID:       st.ID,
							Content:  firstNonEmpty(st.Title, st.ID),
							Priority: "medium",
							Status:   "pending",
						})
					}
					copied := make([]PlanEntry, len(planEntries))
					copy(copied, planEntries)
					s.notifyUpdate(acpSessionID, SessionUpdate{
						SessionUpdate: UpdatePlan,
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
					s.notifyUpdate(acpSessionID, SessionUpdate{
						SessionUpdate: UpdateAgentThoughtChunk,
						Content:       ContentBlock{Type: "text", Text: fmt.Sprintf("Subtask %s (%s)", pl.Title, pl.Worker)},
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
					s.notifyUpdate(acpSessionID, SessionUpdate{
						SessionUpdate: UpdateAgentThoughtChunk,
						Content:       ContentBlock{Type: "text", Text: cleanThought},
					})
				}
				if pl.Text != "" {
					cleanText, _ := redact.String(pl.Text)
					if singleStream {
						streamedMessage.WriteString(cleanText)
						s.notifyUpdate(acpSessionID, SessionUpdate{
							SessionUpdate: UpdateAgentMessageChunk,
							Content:       ContentBlock{Type: "text", Text: cleanText},
						})
					} else {
						s.notifyUpdate(acpSessionID, SessionUpdate{
							SessionUpdate: UpdateAgentThoughtChunk,
							Content:       ContentBlock{Type: "text", Text: cleanText},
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
				s.notifyUpdate(acpSessionID, SessionUpdate{
					SessionUpdate: UpdateToolCall,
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
				var items []ToolCallContent
				if strings.TrimSpace(output) != "" {
					cleanOut, _ := redact.String(output)
					items = append(items, ToolCallContent{
						Type:    "content",
						Content: &ContentBlock{Type: "text", Text: cleanOut},
					})
				}
				if dc := s.buildDiffContent(ev.SessionID, workdir, filePath, diffText); dc != nil {
					items = append(items, *dc)
				}
				s.notifyUpdate(acpSessionID, SessionUpdate{
					SessionUpdate: UpdateToolCallUpdate,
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
				s.notifyUpdate(acpSessionID, SessionUpdate{
					SessionUpdate: UpdateToolCallUpdate,
					ToolCallID:    callID,
					Status:        "failed",
					Content: []ToolCallContent{{
						Type:    "content",
						Content: &ContentBlock{Type: "text", Text: cleanReason},
					}},
				})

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
				s.notifyUpdate(acpSessionID, SessionUpdate{
					SessionUpdate: UpdateAgentThoughtChunk,
					Content:       ContentBlock{Type: "text", Text: "Synthesizing results..."},
				})
			}
		}
	}()
	return done
}

func (s *Server) buildDiffContent(runSessionID, workdir, path, inlineDiff string) *ToolCallContent {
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
	return &ToolCallContent{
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

func marshalPromptResult(id json.RawMessage, stopReason string) *Message {
	b, _ := json.Marshal(PromptResult{StopReason: stopReason})
	return &Message{JSONRPC: "2.0", ID: id, Result: b}
}

func acpIDKey(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	return s
}

func okResp(id json.RawMessage, result any) *Message {
	b, err := json.Marshal(result)
	if err != nil {
		return errResp(id, CodeInternalError, err.Error())
	}
	return &Message{JSONRPC: "2.0", ID: id, Result: b}
}

func errResp(id json.RawMessage, code int, message string) *Message {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return &Message{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &RPCError{Code: code, Message: message},
	}
}

func acpError(id json.RawMessage, code int, message string) *Message {
	return errResp(id, code, message)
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
