package web

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/unleashtheagents/uta/internal/acp"
	"github.com/unleashtheagents/uta/internal/mcp"
	"github.com/unleashtheagents/uta/internal/redact"
)

// mutatingMCPTools lists registered MCP tools that execute providers, spend
// tokens, or write to persistent SQLite state. POST /api/mcp/invoke and A2A
// message/send require {"confirm": true} before running any tool in this map.
var mutatingMCPTools = map[string]string{
	"uta_run":            "launches a supervisor run that can invoke providers, modify workspace files, and spend tokens",
	"uta_mission_run":    "executes a steer mission program that invokes providers and spends tokens",
	"uta_audit":          "runs a Reflector audit across the target directory using providers and spending tokens",
	"uta_ideas_add":      "writes a new entry to the project improvement backlog database",
	"uta_whiteboard_set": "writes a new key/value entry to the inter-agent whiteboard database",
}

func (s *Server) registerProtocolRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/mcp/schema", s.handleMCPSchema)
	mux.HandleFunc("POST /api/mcp/invoke", s.handleMCPInvoke)
	mux.HandleFunc("GET /api/mcp/resource", s.handleMCPResource)
	mux.HandleFunc("GET /api/acp/config", s.handleACPConfig)
	mux.HandleFunc("GET /api/a2a/card", s.handleA2ACard)
	mux.HandleFunc("POST /api/a2a/rpc", s.handleA2ARPC)
}

// ---------------------------------------------------------------------------
// MCP Schema, Invoke & Resource Endpoints

func callMCPJSONRPC(ctx context.Context, srv *mcp.Server, method string, params any) (*mcp.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var paramsRaw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		paramsRaw = b
	}
	resp := srv.HandleMessage(ctx, mcp.Message{
		JSONRPC: "2.0",
		ID:      json.RawMessage("1"),
		Method:  method,
		Params:  paramsRaw,
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, fmt.Errorf("mcp server returned no response for %s", method)
	}
	return resp, nil
}

func listLiveMCPTools(ctx context.Context, srv *mcp.Server) ([]mcp.Tool, error) {
	msg, err := callMCPJSONRPC(ctx, srv, "tools/list", nil)
	if err != nil {
		return nil, err
	}
	if msg.Error != nil {
		return nil, fmt.Errorf("tools/list: %s", msg.Error.Message)
	}
	var body struct {
		Tools []mcp.Tool `json:"tools"`
	}
	if err := json.Unmarshal(msg.Result, &body); err != nil {
		return nil, err
	}
	if body.Tools == nil {
		return []mcp.Tool{}, nil
	}
	return body.Tools, nil
}

func (s *Server) handleMCPSchema(w http.ResponseWriter, r *http.Request) {
	srv := s.MCPServer()
	tools := []any{}
	resources := []any{}
	templates := []any{}
	prompts := []any{}

	if msg, err := callMCPJSONRPC(r.Context(), srv, "tools/list", nil); err == nil && msg.Error == nil {
		var body struct {
			Tools []any `json:"tools"`
		}
		if json.Unmarshal(msg.Result, &body) == nil && body.Tools != nil {
			tools = body.Tools
		}
	}
	if msg, err := callMCPJSONRPC(r.Context(), srv, "resources/list", nil); err == nil && msg.Error == nil {
		var body struct {
			Resources []any `json:"resources"`
		}
		if json.Unmarshal(msg.Result, &body) == nil && body.Resources != nil {
			resources = body.Resources
		}
	}
	if msg, err := callMCPJSONRPC(r.Context(), srv, "resources/templates/list", nil); err == nil && msg.Error == nil {
		var body struct {
			ResourceTemplates []any `json:"resourceTemplates"`
		}
		if json.Unmarshal(msg.Result, &body) == nil && body.ResourceTemplates != nil {
			templates = body.ResourceTemplates
		}
	}
	if msg, err := callMCPJSONRPC(r.Context(), srv, "prompts/list", nil); err == nil && msg.Error == nil {
		var body struct {
			Prompts []any `json:"prompts"`
		}
		if json.Unmarshal(msg.Result, &body) == nil && body.Prompts != nil {
			prompts = body.Prompts
		}
	}

	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"protocol_version":   mcp.ProtocolVersion,
		"tools":              tools,
		"resources":          resources,
		"resource_templates": templates,
		"prompts":            prompts,
	})
}

func (s *Server) handleMCPInvoke(w http.ResponseWriter, r *http.Request) {
	if !IsSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	var req struct {
		Tool      string          `json:"tool"`
		Arguments json.RawMessage `json:"arguments"`
		Confirm   bool            `json:"confirm"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	toolName := strings.TrimSpace(req.Tool)
	if toolName == "" {
		writeJSONError(w, http.StatusBadRequest, "tool is required")
		return
	}

	args := bytes.TrimSpace(req.Arguments)
	if len(args) == 0 || bytes.Equal(args, []byte("null")) {
		args = json.RawMessage("{}")
	} else if !json.Valid(args) || args[0] != '{' {
		writeJSONError(w, http.StatusBadRequest, "arguments must be a JSON object")
		return
	}

	srv := s.MCPServer()
	tools, err := listLiveMCPTools(r.Context(), srv)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	exists := false
	for _, t := range tools {
		if t.Name == toolName {
			exists = true
			break
		}
	}
	if !exists {
		writeJSONError(w, http.StatusNotFound, "unknown tool: "+toolName)
		return
	}

	reason, isMutating := mutatingMCPTools[toolName]
	if isMutating && !req.Confirm {
		writeJSONRedacted(w, http.StatusConflict, map[string]any{
			"error":            fmt.Sprintf("tool %q has side effects (%s); pass \"confirm\": true to invoke", toolName, reason),
			"tool":             toolName,
			"requires_confirm": true,
		})
		return
	}

	start := time.Now()
	msg, err := callMCPJSONRPC(r.Context(), srv, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": json.RawMessage(args),
	})
	durMS := time.Since(start).Milliseconds()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if msg.Error != nil {
		switch msg.Error.Code {
		case mcp.CodeMethodNotFound:
			writeJSONError(w, http.StatusNotFound, msg.Error.Message)
		case mcp.CodeInvalidParams:
			writeJSONError(w, http.StatusBadRequest, msg.Error.Message)
		default:
			writeJSONError(w, http.StatusInternalServerError, msg.Error.Message)
		}
		return
	}

	var res mcp.ToolResult
	if err := json.Unmarshal(msg.Result, &res); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "decode tool result: "+err.Error())
		return
	}

	textParts := make([]string, 0, len(res.Content))
	cleanBlocks := make([]mcp.Content, len(res.Content))
	for i, c := range res.Content {
		cleanText, _ := redact.String(c.Text)
		cleanBlocks[i] = mcp.Content{
			Type: c.Type,
			Text: cleanText,
		}
		if cleanText != "" {
			textParts = append(textParts, cleanText)
		}
	}
	cleanResult := mcp.ToolResult{
		Content: cleanBlocks,
		IsError: res.IsError,
	}

	if isMutating && !res.IsError {
		s.hub.Notify()
	}

	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ok":          !res.IsError,
		"tool":        toolName,
		"is_error":    res.IsError,
		"duration_ms": durMS,
		"content":     strings.Join(textParts, "\n"),
		"raw":         cleanResult,
	})
}

func (s *Server) handleMCPResource(w http.ResponseWriter, r *http.Request) {
	uri := strings.TrimSpace(r.URL.Query().Get("uri"))
	if uri == "" {
		writeJSONError(w, http.StatusBadRequest, "missing uri query parameter")
		return
	}

	srv := s.MCPServer()
	start := time.Now()
	msg, err := callMCPJSONRPC(r.Context(), srv, "resources/read", map[string]any{
		"uri": uri,
	})
	durMS := time.Since(start).Milliseconds()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if msg.Error != nil {
		switch msg.Error.Code {
		case mcp.CodeResourceNotFound:
			writeJSONError(w, http.StatusNotFound, msg.Error.Message)
		case mcp.CodeInvalidParams:
			writeJSONError(w, http.StatusBadRequest, msg.Error.Message)
		default:
			writeJSONError(w, http.StatusInternalServerError, msg.Error.Message)
		}
		return
	}

	var body struct {
		Contents []mcp.ResourceContents `json:"contents"`
	}
	if err := json.Unmarshal(msg.Result, &body); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "decode resource contents: "+err.Error())
		return
	}
	if body.Contents == nil {
		body.Contents = []mcp.ResourceContents{}
	}
	for i := range body.Contents {
		cleanText, _ := redact.String(body.Contents[i].Text)
		body.Contents[i].Text = cleanText
	}

	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ok":          true,
		"uri":         uri,
		"duration_ms": durMS,
		"contents":    body.Contents,
	})
}

// ---------------------------------------------------------------------------
// ACP Editor Config (GET /api/acp/config)

func (s *Server) handleACPConfig(w http.ResponseWriter, _ *http.Request) {
	clients := map[string]json.RawMessage{}
	if s.deps.ACPConfig != nil {
		for _, name := range []string{"zed", "jetbrains", "neovim"} {
			if snippet, ok := s.deps.ACPConfig(name); ok {
				clients[name] = json.RawMessage(snippet)
			}
		}
	}
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"command":          "uta",
		"args":             []string{"serve", "--acp"},
		"protocol_version": acp.DefaultProtocolVersion,
		"clients":          clients,
	})
}

// ---------------------------------------------------------------------------
// A2A Agent Card (GET /.well-known/agent-card.json & GET /api/a2a/card)

type a2aAgentCard struct {
	Name               string           `json:"name"`
	Description        string           `json:"description"`
	Version            string           `json:"version"`
	URL                string           `json:"url"`
	RPCEndpoint        string           `json:"rpc_endpoint,omitempty"`
	Capabilities       a2aCapabilities  `json:"capabilities"`
	DefaultInputModes  []string         `json:"defaultInputModes"`
	DefaultOutputModes []string         `json:"defaultOutputModes"`
	Skills             []a2aSkill       `json:"skills"`
	Extensions         []a2aExtension   `json:"extensions"`
	Provider           *a2aProviderInfo `json:"provider,omitempty"`
}

type a2aProviderInfo struct {
	Organization string `json:"organization"`
	URL          string `json:"url"`
}

type a2aCapabilities struct {
	Streaming              bool `json:"streaming"`
	PushNotifications      bool `json:"pushNotifications"`
	StateTransitionHistory bool `json:"stateTransitionHistory"`
}

type a2aSkill struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Tags        []string `json:"tags,omitempty"`
	InputModes  []string `json:"inputModes,omitempty"`
	OutputModes []string `json:"outputModes,omitempty"`
}

type a2aExtension struct {
	URI         string         `json:"uri"`
	Description string         `json:"description,omitempty"`
	Params      map[string]any `json:"params,omitempty"`
}

func safeLoopbackBaseURL(r *http.Request) string {
	scheme := "http"
	if r != nil && r.TLS != nil {
		scheme = "https"
	}
	if r != nil && IsLocalhostHost(r.Host) {
		return scheme + "://" + strings.TrimSpace(r.Host)
	}
	return "http://127.0.0.1:8080"
}

func mcpToolTags(name string) []string {
	tags := []string{"mcp"}
	if _, mut := mutatingMCPTools[name]; mut {
		tags = append(tags, "mutating")
	} else {
		tags = append(tags, "read-only")
	}
	switch {
	case strings.HasPrefix(name, "uta_whiteboard_"):
		tags = append(tags, "whiteboard")
	case strings.HasPrefix(name, "uta_ideas_") || strings.HasPrefix(name, "uta_improve_"):
		tags = append(tags, "ideas")
	case strings.HasPrefix(name, "uta_mission_"):
		tags = append(tags, "steer")
	case strings.HasPrefix(name, "uta_sessions_") || strings.HasPrefix(name, "uta_trajectory_"):
		tags = append(tags, "sessions")
	case strings.HasPrefix(name, "uta_providers_"):
		tags = append(tags, "providers")
	case name == "uta_audit":
		tags = append(tags, "audit")
	case name == "uta_run":
		tags = append(tags, "orchestration")
	}
	return tags
}

func (s *Server) handleA2ACard(w http.ResponseWriter, r *http.Request) {
	srv := s.MCPServer()
	tools, err := listLiveMCPTools(r.Context(), srv)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	skills := make([]a2aSkill, 0, len(tools))
	for _, t := range tools {
		skills = append(skills, a2aSkill{
			ID:          t.Name,
			Name:        t.Name,
			Description: t.Description,
			Tags:        mcpToolTags(t.Name),
			InputModes:  []string{"application/json"},
			OutputModes: []string{"text/plain", "application/json"},
		})
	}

	baseURL := safeLoopbackBaseURL(r)

	card := a2aAgentCard{
		Name:        "uta",
		Description: "Local-first multi-agent orchestration supervisor, steer mission runtime, and verifiable trajectory control plane.",
		Version:     s.version(),
		URL:         baseURL,
		RPCEndpoint: "/api/a2a/rpc",
		Capabilities: a2aCapabilities{
			Streaming:              true,
			PushNotifications:      false,
			StateTransitionHistory: true,
		},
		DefaultInputModes:  []string{"text/plain"},
		DefaultOutputModes: []string{"text/plain", "application/json"},
		Skills:             skills,
		Extensions: []a2aExtension{
			{
				URI:         "urn:uta:protocol:mcp",
				Description: "Model Context Protocol (JSON-RPC 2.0 over stdio or Streamable HTTP)",
				Params: map[string]any{
					"protocol_version":  mcp.ProtocolVersion,
					"stdio_command":     "uta serve --mcp",
					"http_command":      "uta serve --mcp-http",
					"http_endpoint":     baseURL + "/mcp",
					"schema_endpoint":   baseURL + "/api/mcp/schema",
					"invoke_endpoint":   baseURL + "/api/mcp/invoke",
					"resource_endpoint": baseURL + "/api/mcp/resource",
				},
			},
			{
				URI:         "urn:uta:protocol:acp",
				Description: "Agent Client Protocol (JSON-RPC 2.0 over stdio for Zed, JetBrains, Neovim)",
				Params: map[string]any{
					"protocol_version": acp.DefaultProtocolVersion,
					"command":          "uta serve --acp",
					"config_endpoint":  baseURL + "/api/acp/config",
				},
			},
			{
				URI:         "urn:uta:protocol:ag-ui",
				Description: "Server-Sent Events stream for live trajectory, session, and HITL updates",
				Params: map[string]any{
					"stream_endpoint": baseURL + "/api/ag-ui/stream",
					"transport":       "text/event-stream",
				},
			},
		},
		Provider: &a2aProviderInfo{
			Organization: "unleashtheagents",
			URL:          "https://github.com/unleashtheagents/uta",
		},
	}

	writeJSONRedacted(w, http.StatusOK, card)
}

// ---------------------------------------------------------------------------
// A2A JSON-RPC Endpoint (POST /api/a2a/rpc) & Bounded Task Registry

const (
	a2aCodeParseError         = -32700
	a2aCodeInvalidRequest     = -32600
	a2aCodeMethodNotFound     = -32601
	a2aCodeInvalidParams      = -32602
	a2aCodeInternalError      = -32603
	a2aCodeTaskNotFound       = -32001
	a2aCodeTaskNotCancelable  = -32002
	a2aTaskStateSubmitted     = "submitted"
	a2aTaskStateWorking       = "working"
	a2aTaskStateInputRequired = "input-required"
	a2aTaskStateCompleted     = "completed"
	a2aTaskStateCanceled      = "canceled"
	a2aTaskStateFailed        = "failed"

	defaultMaxA2ATasks = 256
)

var (
	errA2ATaskNotFound      = errors.New("task not found")
	errA2ATaskNotCancelable = errors.New("task is not cancelable")
)

type a2aJSONRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type a2aJSONRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type a2aJSONRPCResponse struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      json.RawMessage  `json:"id"`
	Result  any              `json:"result,omitempty"`
	Error   *a2aJSONRPCError `json:"error,omitempty"`
}

type a2aTaskStatus struct {
	State     string      `json:"state"`
	Message   *a2aMessage `json:"message,omitempty"`
	Timestamp string      `json:"timestamp"`
}

type a2aMessage struct {
	Role  string    `json:"role"`
	Parts []a2aPart `json:"parts"`
}

type a2aPart struct {
	Kind string         `json:"kind,omitempty"`
	Type string         `json:"type,omitempty"`
	Text string         `json:"text,omitempty"`
	Data map[string]any `json:"data,omitempty"`
}

type a2aArtifact struct {
	ArtifactID string    `json:"artifactId"`
	Name       string    `json:"name,omitempty"`
	Parts      []a2aPart `json:"parts"`
}

type a2aTask struct {
	ID        string         `json:"id"`
	ContextID string         `json:"contextId,omitempty"`
	Status    a2aTaskStatus  `json:"status"`
	Artifacts []a2aArtifact  `json:"artifacts,omitempty"`
	History   []a2aMessage   `json:"history,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

type a2aTaskEntry struct {
	task   a2aTask
	cancel context.CancelFunc
	done   bool
}

type a2aTaskRegistry struct {
	mu       sync.Mutex
	maxTasks int
	order    []string
	tasks    map[string]*a2aTaskEntry
}

func newA2ATaskRegistry(maxTasks int) *a2aTaskRegistry {
	if maxTasks <= 0 {
		maxTasks = defaultMaxA2ATasks
	}
	return &a2aTaskRegistry{
		maxTasks: maxTasks,
		tasks:    make(map[string]*a2aTaskEntry),
	}
}

func cloneA2ATask(t a2aTask) a2aTask {
	out := t
	if t.Status.Message != nil {
		msg := *t.Status.Message
		if len(msg.Parts) > 0 {
			msg.Parts = append([]a2aPart(nil), msg.Parts...)
		}
		out.Status.Message = &msg
	}
	if len(t.Artifacts) > 0 {
		out.Artifacts = make([]a2aArtifact, len(t.Artifacts))
		for i, a := range t.Artifacts {
			aCopy := a
			if len(a.Parts) > 0 {
				aCopy.Parts = append([]a2aPart(nil), a.Parts...)
			}
			out.Artifacts[i] = aCopy
		}
	}
	if len(t.History) > 0 {
		out.History = make([]a2aMessage, len(t.History))
		for i, m := range t.History {
			mCopy := m
			if len(m.Parts) > 0 {
				mCopy.Parts = append([]a2aPart(nil), m.Parts...)
			}
			out.History[i] = mCopy
		}
	}
	if len(t.Metadata) > 0 {
		out.Metadata = make(map[string]any, len(t.Metadata))
		for k, v := range t.Metadata {
			out.Metadata[k] = v
		}
	}
	return out
}

func (r *a2aTaskRegistry) putLocked(entry *a2aTaskEntry) {
	id := entry.task.ID
	if _, exists := r.tasks[id]; !exists {
		r.order = append(r.order, id)
	}
	r.tasks[id] = entry

	// Evict oldest terminal tasks first so running tasks are preserved.
	for len(r.tasks) > r.maxTasks && len(r.order) > 0 {
		evictIdx := -1
		for i, candID := range r.order {
			if e, ok := r.tasks[candID]; ok && e.done {
				evictIdx = i
				break
			}
		}
		if evictIdx < 0 {
			evictIdx = 0
		}
		evictID := r.order[evictIdx]
		r.order = append(r.order[:evictIdx], r.order[evictIdx+1:]...)
		delete(r.tasks, evictID)
	}
}

func (r *a2aTaskRegistry) putRunning(task a2aTask, cancel context.CancelFunc) {
	if r == nil || task.ID == "" {
		return
	}
	r.mu.Lock()
	r.putLocked(&a2aTaskEntry{
		task:   cloneA2ATask(task),
		cancel: cancel,
		done:   false,
	})
	r.mu.Unlock()
}

func (r *a2aTaskRegistry) putTerminal(task a2aTask) {
	if r == nil || task.ID == "" {
		return
	}
	r.mu.Lock()
	r.putLocked(&a2aTaskEntry{
		task: cloneA2ATask(task),
		done: true,
	})
	r.mu.Unlock()
}

// finish transitions a running task to a terminal state unless it was already
// canceled or finalized concurrently, returning the authoritative snapshot.
func (r *a2aTaskRegistry) finish(id string, task a2aTask) a2aTask {
	if r == nil || id == "" {
		return task
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.tasks[id]; ok && existing.done {
		return cloneA2ATask(existing.task)
	}
	r.putLocked(&a2aTaskEntry{
		task: cloneA2ATask(task),
		done: true,
	})
	return cloneA2ATask(task)
}

func (r *a2aTaskRegistry) get(id string) (a2aTask, bool) {
	if r == nil || id == "" {
		return a2aTask{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.tasks[id]
	if !ok {
		return a2aTask{}, false
	}
	return cloneA2ATask(entry.task), true
}

func (r *a2aTaskRegistry) cancel(id string) (a2aTask, error) {
	if r == nil || id == "" {
		return a2aTask{}, errA2ATaskNotFound
	}
	r.mu.Lock()
	entry, ok := r.tasks[id]
	if !ok {
		r.mu.Unlock()
		return a2aTask{}, errA2ATaskNotFound
	}
	if entry.done {
		r.mu.Unlock()
		return a2aTask{}, errA2ATaskNotCancelable
	}
	fn := entry.cancel
	entry.cancel = nil
	entry.done = true
	entry.task.Status = a2aTaskStatus{
		State:     a2aTaskStateCanceled,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
	}
	snap := cloneA2ATask(entry.task)
	r.mu.Unlock()
	if fn != nil {
		fn()
	}
	return snap, nil
}

func normalizeRPCID(id json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(id)
	if len(trimmed) == 0 {
		return json.RawMessage("null")
	}
	return trimmed
}

func writeA2ARPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	writeJSONRedacted(w, http.StatusOK, a2aJSONRPCResponse{
		JSONRPC: "2.0",
		ID:      normalizeRPCID(id),
		Result:  result,
	})
}

func writeA2ARPCError(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	cleanMsg, _ := redact.String(message)
	writeJSONRedacted(w, http.StatusOK, a2aJSONRPCResponse{
		JSONRPC: "2.0",
		ID:      normalizeRPCID(id),
		Error: &a2aJSONRPCError{
			Code:    code,
			Message: cleanMsg,
		},
	})
}

func (s *Server) handleA2ARPC(w http.ResponseWriter, r *http.Request) {
	s.handleA2ARPCWithTasks(w, r, s.a2aTasks)
}

func (s *Server) handleA2ARPCWithTasks(w http.ResponseWriter, r *http.Request, tasks *a2aTaskRegistry) {
	if !IsSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	var req a2aJSONRPCRequest
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeDecodeJSONError(w, err)
			return
		}
		writeA2ARPCError(w, nil, a2aCodeParseError, "parse error: "+err.Error())
		return
	}

	if req.JSONRPC != "2.0" {
		writeA2ARPCError(w, req.ID, a2aCodeInvalidRequest, `jsonrpc must be "2.0"`)
		return
	}

	switch req.Method {
	case "message/send":
		s.handleA2AMessageSend(w, r, tasks, req.ID, req.Params)
	case "tasks/get":
		s.handleA2ATasksGet(w, tasks, req.ID, req.Params)
	case "tasks/cancel":
		handleA2ATasksCancel(w, tasks, req.ID, req.Params)
	default:
		writeA2ARPCError(w, req.ID, a2aCodeMethodNotFound, "method not found: "+req.Method)
	}
}

type a2aSendSpec struct {
	taskID    string
	contextID string
	toolName  string
	args      json.RawMessage
	confirm   bool
}

func parseA2AMessageSendParams(raw json.RawMessage) (a2aSendSpec, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return a2aSendSpec{}, errors.New("missing params for message/send")
	}

	var p struct {
		ID        string          `json:"id"`
		ContextID string          `json:"contextId"`
		Skill     string          `json:"skill"`
		Tool      string          `json:"tool"`
		Arguments json.RawMessage `json:"arguments"`
		Confirm   *bool           `json:"confirm"`
		Message   *a2aMessage     `json:"message"`
	}
	if err := json.Unmarshal(trimmed, &p); err != nil {
		return a2aSendSpec{}, fmt.Errorf("invalid params: %w", err)
	}

	spec := a2aSendSpec{
		taskID:    strings.TrimSpace(p.ID),
		contextID: strings.TrimSpace(p.ContextID),
	}
	if p.Confirm != nil {
		spec.confirm = *p.Confirm
	}

	skill := strings.TrimSpace(p.Skill)
	tool := strings.TrimSpace(p.Tool)
	if skill != "" && tool != "" && skill != tool {
		return a2aSendSpec{}, fmt.Errorf("conflicting skill %q and tool %q", skill, tool)
	}
	if skill != "" {
		spec.toolName = skill
	} else {
		spec.toolName = tool
	}
	spec.args = bytes.TrimSpace(p.Arguments)

	// If no top-level skill/tool was provided, extract from message.parts.
	if spec.toolName == "" && p.Message != nil {
		if err := extractToolFromParts(p.Message.Parts, &spec); err != nil {
			return a2aSendSpec{}, err
		}
	}

	if spec.toolName == "" {
		return a2aSendSpec{}, errors.New("missing skill or tool name in message/send params")
	}

	if len(spec.args) == 0 || bytes.Equal(spec.args, []byte("null")) {
		spec.args = json.RawMessage("{}")
	} else if !json.Valid(spec.args) || spec.args[0] != '{' {
		return a2aSendSpec{}, errors.New("arguments must be a JSON object")
	}

	return spec, nil
}

func extractToolFromParts(parts []a2aPart, spec *a2aSendSpec) error {
	// Prefer structured data parts over text parts.
	for _, part := range parts {
		if len(part.Data) == 0 {
			continue
		}
		if err := applyDataPart(part.Data, spec); err != nil {
			return err
		}
		if spec.toolName != "" {
			return nil
		}
	}

	for _, part := range parts {
		text := strings.TrimSpace(part.Text)
		if text == "" {
			continue
		}
		if strings.HasPrefix(text, "{") {
			var obj map[string]any
			if err := json.Unmarshal([]byte(text), &obj); err != nil {
				return fmt.Errorf("invalid JSON in message text part: %w", err)
			}
			if err := applyDataPart(obj, spec); err != nil {
				return err
			}
			if spec.toolName != "" {
				return nil
			}
			continue
		}
		if idx := strings.IndexAny(text, " \t\r\n"); idx >= 0 {
			spec.toolName = strings.TrimSpace(text[:idx])
			rest := strings.TrimSpace(text[idx:])
			if rest != "" {
				if !json.Valid([]byte(rest)) || rest[0] != '{' {
					return errors.New("text part arguments must be a JSON object")
				}
				spec.args = json.RawMessage(rest)
			}
		} else {
			spec.toolName = text
		}
		return nil
	}
	return nil
}

func applyDataPart(data map[string]any, spec *a2aSendSpec) error {
	var skill, tool string
	if v, ok := data["skill"].(string); ok {
		skill = strings.TrimSpace(v)
	}
	if v, ok := data["tool"].(string); ok {
		tool = strings.TrimSpace(v)
	}
	if skill != "" && tool != "" && skill != tool {
		return fmt.Errorf("conflicting skill %q and tool %q in message part", skill, tool)
	}
	if skill != "" {
		spec.toolName = skill
	} else if tool != "" {
		spec.toolName = tool
	}
	if len(spec.args) == 0 {
		if rawArgs, ok := data["arguments"]; ok && rawArgs != nil {
			b, err := json.Marshal(rawArgs)
			if err != nil {
				return fmt.Errorf("marshal message part arguments: %w", err)
			}
			spec.args = b
		}
	}
	if !spec.confirm {
		if c, ok := data["confirm"].(bool); ok && c {
			spec.confirm = true
		}
	}
	return nil
}

func (s *Server) handleA2AMessageSend(w http.ResponseWriter, r *http.Request, tasks *a2aTaskRegistry, rpcID json.RawMessage, rawParams json.RawMessage) {
	spec, err := parseA2AMessageSendParams(rawParams)
	if err != nil {
		writeA2ARPCError(w, rpcID, a2aCodeInvalidParams, err.Error())
		return
	}

	srv := s.MCPServer()
	tools, err := listLiveMCPTools(r.Context(), srv)
	if err != nil {
		writeA2ARPCError(w, rpcID, a2aCodeInternalError, err.Error())
		return
	}
	exists := false
	for _, t := range tools {
		if t.Name == spec.toolName {
			exists = true
			break
		}
	}
	if !exists {
		writeA2ARPCError(w, rpcID, a2aCodeInvalidParams, "unknown tool: "+spec.toolName)
		return
	}

	taskID := spec.taskID
	if taskID == "" {
		taskID = "a2a-" + uuid.NewString()
	}

	reason, isMutating := mutatingMCPTools[spec.toolName]
	if isMutating && !spec.confirm {
		prompt := fmt.Sprintf("tool %q has side effects (%s); resend with \"confirm\": true to invoke", spec.toolName, reason)
		cleanPrompt, _ := redact.String(prompt)
		task := a2aTask{
			ID:        taskID,
			ContextID: spec.contextID,
			Status: a2aTaskStatus{
				State:     a2aTaskStateInputRequired,
				Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
				Message: &a2aMessage{
					Role:  "agent",
					Parts: []a2aPart{{Kind: "text", Text: cleanPrompt}},
				},
			},
			Metadata: map[string]any{
				"tool":             spec.toolName,
				"requires_confirm": true,
			},
		}
		tasks.putTerminal(task)
		writeA2ARPCResult(w, rpcID, task)
		return
	}

	taskCtx, cancel := context.WithCancel(r.Context())
	defer cancel()

	tasks.putRunning(a2aTask{
		ID:        taskID,
		ContextID: spec.contextID,
		Status: a2aTaskStatus{
			State:     a2aTaskStateWorking,
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		},
		Metadata: map[string]any{"tool": spec.toolName},
	}, cancel)

	start := time.Now()
	msg, err := callMCPJSONRPC(taskCtx, srv, "tools/call", map[string]any{
		"name":      spec.toolName,
		"arguments": json.RawMessage(spec.args),
	})
	durMS := time.Since(start).Milliseconds()

	if errors.Is(err, context.Canceled) || taskCtx.Err() == context.Canceled {
		canceled := tasks.finish(taskID, a2aTask{
			ID:        taskID,
			ContextID: spec.contextID,
			Status: a2aTaskStatus{
				State:     a2aTaskStateCanceled,
				Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
			},
			Metadata: map[string]any{
				"tool":        spec.toolName,
				"duration_ms": durMS,
			},
		})
		writeA2ARPCResult(w, rpcID, canceled)
		return
	}
	if err != nil {
		failed := tasks.finish(taskID, a2aTask{
			ID:        taskID,
			ContextID: spec.contextID,
			Status: a2aTaskStatus{
				State:     a2aTaskStateFailed,
				Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
				Message: &a2aMessage{
					Role:  "agent",
					Parts: []a2aPart{{Kind: "text", Text: redactErrText(err.Error())}},
				},
			},
			Metadata: map[string]any{
				"tool":        spec.toolName,
				"duration_ms": durMS,
			},
		})
		writeA2ARPCResult(w, rpcID, failed)
		return
	}
	if msg.Error != nil {
		failed := tasks.finish(taskID, a2aTask{
			ID:        taskID,
			ContextID: spec.contextID,
			Status: a2aTaskStatus{
				State:     a2aTaskStateFailed,
				Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
				Message: &a2aMessage{
					Role:  "agent",
					Parts: []a2aPart{{Kind: "text", Text: redactErrText(msg.Error.Message)}},
				},
			},
			Metadata: map[string]any{
				"tool":        spec.toolName,
				"duration_ms": durMS,
			},
		})
		writeA2ARPCResult(w, rpcID, failed)
		return
	}

	var res mcp.ToolResult
	if err := json.Unmarshal(msg.Result, &res); err != nil {
		failed := tasks.finish(taskID, a2aTask{
			ID:        taskID,
			ContextID: spec.contextID,
			Status: a2aTaskStatus{
				State:     a2aTaskStateFailed,
				Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
				Message: &a2aMessage{
					Role:  "agent",
					Parts: []a2aPart{{Kind: "text", Text: redactErrText("decode tool result: " + err.Error())}},
				},
			},
			Metadata: map[string]any{
				"tool":        spec.toolName,
				"duration_ms": durMS,
			},
		})
		writeA2ARPCResult(w, rpcID, failed)
		return
	}

	parts := make([]a2aPart, 0, len(res.Content))
	for _, c := range res.Content {
		cleanText, _ := redact.String(c.Text)
		parts = append(parts, a2aPart{
			Kind: "text",
			Text: cleanText,
		})
	}

	state := a2aTaskStateCompleted
	if res.IsError {
		state = a2aTaskStateFailed
	}
	if isMutating && !res.IsError {
		s.hub.Notify()
	}

	task := tasks.finish(taskID, a2aTask{
		ID:        taskID,
		ContextID: spec.contextID,
		Status: a2aTaskStatus{
			State:     state,
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		},
		Artifacts: []a2aArtifact{
			{
				ArtifactID: taskID + "-out",
				Name:       spec.toolName,
				Parts:      parts,
			},
		},
		Metadata: map[string]any{
			"tool":        spec.toolName,
			"is_error":    res.IsError,
			"duration_ms": durMS,
		},
	})
	writeA2ARPCResult(w, rpcID, task)
}

func redactErrText(s string) string {
	clean, _ := redact.String(s)
	return clean
}

func parseA2ATaskIDParam(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", errors.New("missing task id parameter")
	}
	var p struct {
		ID     string `json:"id"`
		TaskID string `json:"taskId"`
	}
	if err := json.Unmarshal(trimmed, &p); err != nil {
		return "", fmt.Errorf("invalid params: %w", err)
	}
	id := strings.TrimSpace(p.ID)
	if id == "" {
		id = strings.TrimSpace(p.TaskID)
	}
	if id == "" {
		return "", errors.New("task id is required")
	}
	return id, nil
}

func mapSessionStatusToA2A(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "done", "succeeded", "ok":
		return a2aTaskStateCompleted
	case "running", "pending", "active", "in_progress":
		return a2aTaskStateWorking
	case "canceled", "cancelled":
		return a2aTaskStateCanceled
	case "failed", "error":
		return a2aTaskStateFailed
	default:
		return a2aTaskStateSubmitted
	}
}

func (s *Server) handleA2ATasksGet(w http.ResponseWriter, tasks *a2aTaskRegistry, rpcID json.RawMessage, rawParams json.RawMessage) {
	id, err := parseA2ATaskIDParam(rawParams)
	if err != nil {
		writeA2ARPCError(w, rpcID, a2aCodeInvalidParams, err.Error())
		return
	}

	if task, ok := tasks.get(id); ok {
		writeA2ARPCResult(w, rpcID, task)
		return
	}

	if s.deps.Store == nil {
		writeA2ARPCError(w, rpcID, a2aCodeTaskNotFound, "task not found: "+id)
		return
	}

	sess, err := s.deps.Store.GetSession(id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeA2ARPCError(w, rpcID, a2aCodeTaskNotFound, "task not found: "+id)
			return
		}
		writeA2ARPCError(w, rpcID, a2aCodeInternalError, err.Error())
		return
	}

	ts := sess.CreatedAt
	if sess.CompletedAt != nil {
		ts = *sess.CompletedAt
	}
	cleanGoal, _ := redact.String(sess.Goal)

	meta := map[string]any{
		"source": "store.session",
		"worker": sess.Worker,
		"status": sess.Status,
	}
	if rep, rerr := verifyStoredSession(s.deps.Store, sess.ID, ""); rerr == nil {
		meta["ledger_status"] = string(rep.Status)
		meta["ledger_events"] = rep.Events
		if rep.Head != "" {
			meta["ledger_head"] = rep.Head
		}
		if len(rep.Problems) > 0 {
			meta["ledger_problems"] = len(rep.Problems)
		}
	}

	task := a2aTask{
		ID: sess.ID,
		Status: a2aTaskStatus{
			State:     mapSessionStatusToA2A(sess.Status),
			Timestamp: ts.UTC().Format(time.RFC3339Nano),
			Message: &a2aMessage{
				Role:  "agent",
				Parts: []a2aPart{{Kind: "text", Text: cleanGoal}},
			},
		},
		Metadata: meta,
	}
	writeA2ARPCResult(w, rpcID, task)
}

func handleA2ATasksCancel(w http.ResponseWriter, tasks *a2aTaskRegistry, rpcID json.RawMessage, rawParams json.RawMessage) {
	id, err := parseA2ATaskIDParam(rawParams)
	if err != nil {
		writeA2ARPCError(w, rpcID, a2aCodeInvalidParams, err.Error())
		return
	}

	task, err := tasks.cancel(id)
	if err != nil {
		if errors.Is(err, errA2ATaskNotFound) {
			writeA2ARPCError(w, rpcID, a2aCodeTaskNotFound, "task not found: "+id)
			return
		}
		if errors.Is(err, errA2ATaskNotCancelable) {
			writeA2ARPCError(w, rpcID, a2aCodeTaskNotCancelable, "task cannot be canceled in terminal state: "+id)
			return
		}
		writeA2ARPCError(w, rpcID, a2aCodeInternalError, err.Error())
		return
	}

	writeA2ARPCResult(w, rpcID, task)
}
