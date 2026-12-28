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
	"github.com/unleashtheagents/uta/internal/store"
)

// mcpToolMutating derives whether a registered MCP tool has side effects from
// its MCP 2025-11-25 ToolAnnotations, falling back gracefully to canonical
// defaults only when Annotations (or both readOnlyHint/destructiveHint) are nil.
func mcpToolMutating(tool mcp.Tool) (string, bool) {
	if ann := tool.Annotations; ann != nil {
		if ann.ReadOnlyHint != nil {
			if *ann.ReadOnlyHint {
				return "", false
			}
			return mutatingToolReason(tool, ann), true
		}
		if ann.DestructiveHint != nil {
			if *ann.DestructiveHint {
				return mutatingToolReason(tool, ann), true
			}
			return "", false
		}
	}
	if def := mcp.DefaultToolAnnotations(tool.Name); def != nil && def.ReadOnlyHint != nil {
		if !*def.ReadOnlyHint {
			return mutatingToolReason(tool, def), true
		}
		return "", false
	}
	return "", false
}

func mutatingToolReason(tool mcp.Tool, ann *mcp.ToolAnnotations) string {
	desc := strings.TrimSpace(tool.Description)
	if idx := strings.IndexAny(desc, ".\n"); idx > 0 {
		desc = strings.TrimSpace(desc[:idx])
	}
	isDestructive := ann != nil && ann.DestructiveHint != nil && *ann.DestructiveHint
	switch {
	case isDestructive && desc != "":
		return "destructive/mutating action: " + desc
	case isDestructive:
		return "may modify state, invoke providers, or spend tokens"
	case desc != "":
		return "mutating action: " + desc
	default:
		return "has side effects"
	}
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
	var matchedTool mcp.Tool
	exists := false
	for _, t := range tools {
		if t.Name == toolName {
			matchedTool = t
			exists = true
			break
		}
	}
	if !exists {
		writeJSONError(w, http.StatusNotFound, "unknown tool: "+toolName)
		return
	}

	reason, isMutating := mcpToolMutating(matchedTool)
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

type a2aSecurityScheme struct {
	Type         string `json:"type"`
	Scheme       string `json:"scheme,omitempty"`
	BearerFormat string `json:"bearerFormat,omitempty"`
	Description  string `json:"description,omitempty"`
}

type a2aAgentCard struct {
	Name               string                       `json:"name"`
	Description        string                       `json:"description"`
	Version            string                       `json:"version"`
	URL                string                       `json:"url"`
	RPCEndpoint        string                       `json:"rpc_endpoint,omitempty"`
	Capabilities       a2aCapabilities              `json:"capabilities"`
	SecuritySchemes    map[string]a2aSecurityScheme `json:"securitySchemes,omitempty"`
	Security           []map[string][]string        `json:"security,omitempty"`
	DefaultInputModes  []string                     `json:"defaultInputModes"`
	DefaultOutputModes []string                     `json:"defaultOutputModes"`
	Skills             []a2aSkill                   `json:"skills"`
	Extensions         []a2aExtension               `json:"extensions"`
	Provider           *a2aProviderInfo             `json:"provider,omitempty"`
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

func mcpToolTags(tool mcp.Tool) []string {
	tags := []string{"mcp"}
	if _, mut := mcpToolMutating(tool); mut {
		tags = append(tags, "mutating")
	} else {
		tags = append(tags, "read-only")
	}
	name := tool.Name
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
			Tags:        mcpToolTags(t),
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

	if strings.TrimSpace(s.deps.Token) != "" {
		card.SecuritySchemes = map[string]a2aSecurityScheme{
			"bearerAuth": {
				Type:   "http",
				Scheme: "bearer",
			},
		}
		card.Security = []map[string][]string{
			{"bearerAuth": []string{}},
		}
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
	Role      string    `json:"role"`
	Parts     []a2aPart `json:"parts"`
	MessageID string    `json:"messageId,omitempty"`
	TaskID    string    `json:"taskId,omitempty"`
	ContextID string    `json:"contextId,omitempty"`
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

type a2aTaskStatusUpdateEvent struct {
	Kind      string         `json:"kind"`
	TaskID    string         `json:"taskId"`
	ContextID string         `json:"contextId,omitempty"`
	Status    a2aTaskStatus  `json:"status"`
	Final     bool           `json:"final"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

type a2aTaskArtifactUpdateEvent struct {
	Kind      string         `json:"kind"`
	TaskID    string         `json:"taskId"`
	ContextID string         `json:"contextId,omitempty"`
	Artifact  a2aArtifact    `json:"artifact"`
	Append    bool           `json:"append,omitempty"`
	LastChunk bool           `json:"lastChunk,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

type a2aStreamEvent struct {
	payload any
	final   bool
}

// A2ATaskPersistence is an optional durable storage backend for A2A tasks.
// When unset (nil), a2aTaskRegistry keeps tasks in its bounded in-memory ring.
// NewServer automatically wires NewSQLiteA2ATaskStore(deps.Store) when
// deps.Store is non-nil; callers may override via (*Server).SetA2ATaskStore.
type A2ATaskPersistence interface {
	SaveA2ATask(ctx context.Context, taskID, contextID, state, payloadJSON string) error
	GetA2ATask(ctx context.Context, taskID string) (payloadJSON string, found bool, err error)
	ListA2ATasks(ctx context.Context, limit int) ([]string, error)
}

type sqliteA2ATaskStore struct {
	st *store.Store
}

// NewSQLiteA2ATaskStore adapts *store.Store's a2a_tasks DAO to
// A2ATaskPersistence. Returns nil when st is nil.
func NewSQLiteA2ATaskStore(st *store.Store) A2ATaskPersistence {
	if st == nil {
		return nil
	}
	return &sqliteA2ATaskStore{st: st}
}

func (a *sqliteA2ATaskStore) SaveA2ATask(_ context.Context, taskID, contextID, state, payloadJSON string) error {
	if a == nil || a.st == nil {
		return nil
	}
	return a.st.SaveA2ATask(store.A2ATaskRow{
		TaskID:      taskID,
		ContextID:   contextID,
		State:       state,
		PayloadJSON: payloadJSON,
		UpdatedAt:   time.Now().UTC(),
	})
}

func (a *sqliteA2ATaskStore) GetA2ATask(_ context.Context, taskID string) (string, bool, error) {
	if a == nil || a.st == nil {
		return "", false, nil
	}
	row, err := a.st.GetA2ATask(taskID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		return "", false, err
	}
	return row.PayloadJSON, true, nil
}

func (a *sqliteA2ATaskStore) ListA2ATasks(_ context.Context, limit int) ([]string, error) {
	if a == nil || a.st == nil {
		return nil, nil
	}
	rows, err := a.st.ListA2ATasks("", "", limit, 0)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.PayloadJSON)
	}
	return out, nil
}

// SetA2ATaskStore installs an optional durable A2ATaskPersistence backend on
// this server's A2A task registry. Passing nil reverts to in-memory-only mode.
func (s *Server) SetA2ATaskStore(store A2ATaskPersistence) {
	if s == nil || s.a2aTasks == nil {
		return
	}
	s.a2aTasks.SetStore(store)
}

func isA2ATerminalState(state string) bool {
	return state == a2aTaskStateCompleted || state == a2aTaskStateCanceled || state == a2aTaskStateFailed
}

type a2aTaskEntry struct {
	task             a2aTask
	cancel           context.CancelFunc
	done             bool
	pendingTool      string
	pendingArgs      json.RawMessage
	subs             map[chan a2aStreamEvent]struct{}
	emittedArtifacts int
}

type a2aTaskRegistry struct {
	mu       sync.Mutex
	maxTasks int
	order    []string
	tasks    map[string]*a2aTaskEntry
	store    A2ATaskPersistence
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

// SetStore configures an optional durable persistence backend for the registry.
func (r *a2aTaskRegistry) SetStore(store A2ATaskPersistence) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.store = store
	r.mu.Unlock()
}

func (r *a2aTaskRegistry) getStore() A2ATaskPersistence {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	st := r.store
	r.mu.Unlock()
	return st
}

func (r *a2aTaskRegistry) persistTask(ctx context.Context, task a2aTask) {
	st := r.getStore()
	if st == nil || task.ID == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	b, err := json.Marshal(task)
	if err != nil {
		return
	}
	clean, _ := redact.String(string(b))
	_ = st.SaveA2ATask(ctx, task.ID, task.ContextID, task.Status.State, clean)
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

func cloneA2AMessage(m a2aMessage) a2aMessage {
	out := m
	if len(m.Parts) > 0 {
		out.Parts = append([]a2aPart(nil), m.Parts...)
	}
	return out
}

func broadcastAndCloseSubsLocked(entry *a2aTaskEntry, events ...a2aStreamEvent) {
	if entry == nil || len(entry.subs) == 0 {
		return
	}
	for ch := range entry.subs {
		for _, ev := range events {
			select {
			case ch <- ev:
			default:
			}
		}
		close(ch)
	}
	entry.subs = nil
}

func (r *a2aTaskRegistry) putLocked(entry *a2aTaskEntry) {
	id := entry.task.ID
	if _, exists := r.tasks[id]; !exists {
		r.order = append(r.order, id)
	}
	r.tasks[id] = entry

	// Evict oldest terminal tasks first so active (running or input-required) tasks are preserved.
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
	r.putRunningCtx(context.Background(), task, cancel)
}

func (r *a2aTaskRegistry) putRunningCtx(ctx context.Context, task a2aTask, cancel context.CancelFunc) {
	if r == nil || task.ID == "" {
		return
	}
	snap := cloneA2ATask(task)
	r.mu.Lock()
	var prevSubs map[chan a2aStreamEvent]struct{}
	if prev, ok := r.tasks[task.ID]; ok && !prev.done {
		prevSubs = prev.subs
	}
	r.putLocked(&a2aTaskEntry{
		task:   snap,
		cancel: cancel,
		done:   false,
		subs:   prevSubs,
	})
	r.mu.Unlock()
	r.persistTask(ctx, snap)
}

// putInputRequired stores a resumable, non-terminal input-required task so a
// follow-up message/send or message/stream with the same taskId (or tasks/cancel)
// can cleanly continue or cancel it.
func (r *a2aTaskRegistry) putInputRequired(ctx context.Context, task a2aTask, pendingTool string, pendingArgs json.RawMessage) {
	if r == nil || task.ID == "" {
		return
	}
	snap := cloneA2ATask(task)
	argsCopy := append(json.RawMessage(nil), pendingArgs...)
	r.mu.Lock()
	if prev, ok := r.tasks[task.ID]; ok && len(prev.subs) > 0 {
		broadcastAndCloseSubsLocked(prev, a2aStreamEvent{
			payload: a2aTaskStatusUpdateEvent{
				Kind:      "status-update",
				TaskID:    snap.ID,
				ContextID: snap.ContextID,
				Status:    snap.Status,
				Final:     true,
				Metadata:  snap.Metadata,
			},
			final: true,
		})
	}
	r.putLocked(&a2aTaskEntry{
		task:        snap,
		done:        false,
		pendingTool: pendingTool,
		pendingArgs: argsCopy,
	})
	r.mu.Unlock()
	r.persistTask(ctx, snap)
}

func (r *a2aTaskRegistry) putTerminal(task a2aTask) {
	r.putTerminalCtx(context.Background(), task)
}

func (r *a2aTaskRegistry) putTerminalCtx(ctx context.Context, task a2aTask) {
	if r == nil || task.ID == "" {
		return
	}
	snap := cloneA2ATask(task)
	r.mu.Lock()
	if prev, ok := r.tasks[task.ID]; ok && len(prev.subs) > 0 {
		broadcastAndCloseSubsLocked(prev, a2aStreamEvent{
			payload: a2aTaskStatusUpdateEvent{
				Kind:      "status-update",
				TaskID:    snap.ID,
				ContextID: snap.ContextID,
				Status:    snap.Status,
				Final:     true,
				Metadata:  snap.Metadata,
			},
			final: true,
		})
	}
	r.putLocked(&a2aTaskEntry{
		task: snap,
		done: true,
	})
	r.mu.Unlock()
	r.persistTask(ctx, snap)
}

func (r *a2aTaskRegistry) publishArtifact(id string, art a2aArtifact) {
	if r == nil || id == "" {
		return
	}
	r.mu.Lock()
	entry, ok := r.tasks[id]
	if ok && !entry.done {
		entry.task.Artifacts = append(entry.task.Artifacts, art)
		entry.emittedArtifacts = len(entry.task.Artifacts)
		ev := a2aStreamEvent{
			payload: a2aTaskArtifactUpdateEvent{
				Kind:      "artifact-update",
				TaskID:    entry.task.ID,
				ContextID: entry.task.ContextID,
				Artifact:  art,
				LastChunk: true,
			},
			final: false,
		}
		for ch := range entry.subs {
			select {
			case ch <- ev:
			default:
			}
		}
	}
	r.mu.Unlock()
}

// finish transitions an active task to a terminal state unless it was already
// canceled or finalized concurrently, returning the authoritative snapshot.
func (r *a2aTaskRegistry) finish(id string, task a2aTask) a2aTask {
	return r.finishCtx(context.Background(), id, task)
}

func (r *a2aTaskRegistry) finishCtx(ctx context.Context, id string, task a2aTask) a2aTask {
	if r == nil || id == "" {
		return task
	}
	snap := cloneA2ATask(task)
	r.mu.Lock()
	existing, hasExisting := r.tasks[id]
	if hasExisting && existing.done {
		out := cloneA2ATask(existing.task)
		r.mu.Unlock()
		return out
	}

	if hasExisting && len(existing.subs) > 0 {
		var events []a2aStreamEvent
		for i := existing.emittedArtifacts; i < len(snap.Artifacts); i++ {
			events = append(events, a2aStreamEvent{
				payload: a2aTaskArtifactUpdateEvent{
					Kind:      "artifact-update",
					TaskID:    snap.ID,
					ContextID: snap.ContextID,
					Artifact:  snap.Artifacts[i],
					LastChunk: true,
				},
				final: false,
			})
		}
		events = append(events, a2aStreamEvent{
			payload: a2aTaskStatusUpdateEvent{
				Kind:      "status-update",
				TaskID:    snap.ID,
				ContextID: snap.ContextID,
				Status:    snap.Status,
				Final:     true,
				Metadata:  snap.Metadata,
			},
			final: true,
		})
		broadcastAndCloseSubsLocked(existing, events...)
	}

	r.putLocked(&a2aTaskEntry{
		task: snap,
		done: true,
	})
	r.mu.Unlock()
	r.persistTask(ctx, snap)
	return cloneA2ATask(snap)
}

func (r *a2aTaskRegistry) get(id string) (a2aTask, bool) {
	return r.getCtx(context.Background(), id)
}

func (r *a2aTaskRegistry) getCtx(ctx context.Context, id string) (a2aTask, bool) {
	task, _, _, _, ok := r.getEntryCtx(ctx, id)
	return task, ok
}

func (r *a2aTaskRegistry) getEntryCtx(ctx context.Context, id string) (a2aTask, string, json.RawMessage, bool, bool) {
	if r == nil || id == "" {
		return a2aTask{}, "", nil, false, false
	}
	r.mu.Lock()
	entry, ok := r.tasks[id]
	st := r.store
	if ok {
		snap := cloneA2ATask(entry.task)
		pTool := entry.pendingTool
		pArgs := append(json.RawMessage(nil), entry.pendingArgs...)
		done := entry.done
		r.mu.Unlock()
		return snap, pTool, pArgs, done, true
	}
	r.mu.Unlock()

	if st == nil {
		return a2aTask{}, "", nil, false, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	payload, found, err := st.GetA2ATask(ctx, id)
	if err != nil || !found || strings.TrimSpace(payload) == "" {
		return a2aTask{}, "", nil, false, false
	}
	var task a2aTask
	if err := json.Unmarshal([]byte(payload), &task); err != nil {
		return a2aTask{}, "", nil, false, false
	}
	if task.ID == "" {
		task.ID = id
	}
	pTool, pArgs := recoverPendingFromMetadata(task.Metadata)
	return task, pTool, pArgs, isA2ATerminalState(task.Status.State), true
}

func recoverPendingFromMetadata(meta map[string]any) (string, json.RawMessage) {
	if len(meta) == 0 {
		return "", nil
	}
	tool, _ := meta["tool"].(string)
	tool = strings.TrimSpace(tool)
	var args json.RawMessage
	if raw, ok := meta["pending_arguments"]; ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil && len(b) > 0 && b[0] == '{' {
			args = b
		}
	}
	return tool, args
}

func (r *a2aTaskRegistry) list(ctx context.Context, limit int) ([]a2aTask, error) {
	if r == nil {
		return []a2aTask{}, nil
	}
	if limit <= 0 {
		limit = defaultMaxA2ATasks
	}
	if st := r.getStore(); st != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		payloads, err := st.ListA2ATasks(ctx, limit)
		if err != nil {
			return nil, err
		}
		out := make([]a2aTask, 0, len(payloads))
		for _, p := range payloads {
			var t a2aTask
			if json.Unmarshal([]byte(p), &t) == nil && t.ID != "" {
				out = append(out, t)
			}
		}
		return out, nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]a2aTask, 0, len(r.order))
	for i := len(r.order) - 1; i >= 0 && len(out) < limit; i-- {
		if e, ok := r.tasks[r.order[i]]; ok {
			out = append(out, cloneA2ATask(e.task))
		}
	}
	return out, nil
}

// subscribe attaches a live SSE subscriber channel to a running task, or
// returns the current snapshot with ch==nil when the task is already terminal
// or paused in input-required.
func (r *a2aTaskRegistry) subscribe(ctx context.Context, id string) (snap a2aTask, ch <-chan a2aStreamEvent, unsub func(), ok bool) {
	if r == nil || id == "" {
		return a2aTask{}, nil, nil, false
	}
	r.mu.Lock()
	entry, exists := r.tasks[id]
	if exists {
		snap = cloneA2ATask(entry.task)
		if entry.done || entry.task.Status.State == a2aTaskStateInputRequired {
			r.mu.Unlock()
			return snap, nil, func() {}, true
		}
		subCh := make(chan a2aStreamEvent, 16)
		if entry.subs == nil {
			entry.subs = make(map[chan a2aStreamEvent]struct{})
		}
		entry.subs[subCh] = struct{}{}
		r.mu.Unlock()
		return snap, subCh, func() {
			r.mu.Lock()
			if e, still := r.tasks[id]; still && e.subs != nil {
				delete(e.subs, subCh)
			}
			r.mu.Unlock()
		}, true
	}
	r.mu.Unlock()

	if task, found := r.getCtx(ctx, id); found {
		return task, nil, func() {}, true
	}
	return a2aTask{}, nil, nil, false
}

func (r *a2aTaskRegistry) cancel(id string) (a2aTask, error) {
	return r.cancelCtx(context.Background(), id)
}

func (r *a2aTaskRegistry) cancelCtx(ctx context.Context, id string) (a2aTask, error) {
	if r == nil || id == "" {
		return a2aTask{}, errA2ATaskNotFound
	}
	r.mu.Lock()
	entry, ok := r.tasks[id]
	if !ok {
		r.mu.Unlock()
		// Check persistence store if configured (e.g. persisted input-required task).
		task, _, _, done, found := r.getEntryCtx(ctx, id)
		if !found {
			return a2aTask{}, errA2ATaskNotFound
		}
		if done || isA2ATerminalState(task.Status.State) {
			return a2aTask{}, errA2ATaskNotCancelable
		}
		task.Status = a2aTaskStatus{
			State:     a2aTaskStateCanceled,
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		}
		r.putTerminalCtx(ctx, task)
		return task, nil
	}
	if entry.done || isA2ATerminalState(entry.task.Status.State) {
		r.mu.Unlock()
		return a2aTask{}, errA2ATaskNotCancelable
	}
	fn := entry.cancel
	entry.cancel = nil
	entry.done = true
	entry.pendingTool = ""
	entry.pendingArgs = nil
	entry.task.Status = a2aTaskStatus{
		State:     a2aTaskStateCanceled,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
	}
	snap := cloneA2ATask(entry.task)
	broadcastAndCloseSubsLocked(entry, a2aStreamEvent{
		payload: a2aTaskStatusUpdateEvent{
			Kind:      "status-update",
			TaskID:    snap.ID,
			ContextID: snap.ContextID,
			Status:    snap.Status,
			Final:     true,
			Metadata:  snap.Metadata,
		},
		final: true,
	})
	r.mu.Unlock()
	if fn != nil {
		fn()
	}
	r.persistTask(ctx, snap)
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

func startA2ASSE(w http.ResponseWriter) http.Flusher {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	return flusher
}

func writeA2ASSEFrame(w http.ResponseWriter, flusher http.Flusher, id json.RawMessage, result any) error {
	b, err := json.Marshal(a2aJSONRPCResponse{
		JSONRPC: "2.0",
		ID:      normalizeRPCID(id),
		Result:  result,
	})
	if err != nil {
		return err
	}
	clean, _ := redact.String(string(b))
	if _, err := fmt.Fprintf(w, "data: %s\n\n", clean); err != nil {
		return err
	}
	if flusher != nil {
		flusher.Flush()
	}
	return nil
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
	case "message/stream":
		s.handleA2AMessageStream(w, r, tasks, req.ID, req.Params)
	case "tasks/get":
		s.handleA2ATasksGet(w, r, tasks, req.ID, req.Params)
	case "tasks/resubscribe":
		s.handleA2ATasksResubscribe(w, r, tasks, req.ID, req.Params)
	case "tasks/cancel":
		handleA2ATasksCancel(w, r, tasks, req.ID, req.Params)
	default:
		writeA2ARPCError(w, req.ID, a2aCodeMethodNotFound, "method not found: "+req.Method)
	}
}

type a2aSendSpec struct {
	taskID          string
	contextID       string
	toolName        string
	args            json.RawMessage
	hasExplicitArgs bool
	confirm         bool
	confirmExplicit bool
	declined        bool
	userMessage     *a2aMessage
}

type rawA2ASendParams struct {
	ID        string          `json:"id"`
	TaskID    string          `json:"taskId"`
	ContextID string          `json:"contextId"`
	Skill     string          `json:"skill"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Confirm   *bool           `json:"confirm"`
	Confirmed *bool           `json:"confirmed"`
	Message   *a2aMessage     `json:"message"`
}

func parseRawA2ASendParams(raw json.RawMessage) (rawA2ASendParams, a2aSendSpec, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return rawA2ASendParams{}, a2aSendSpec{}, errors.New("missing params for message/send")
	}

	var p rawA2ASendParams
	if err := json.Unmarshal(trimmed, &p); err != nil {
		return rawA2ASendParams{}, a2aSendSpec{}, fmt.Errorf("invalid params: %w", err)
	}

	taskID := strings.TrimSpace(p.TaskID)
	if taskID == "" {
		taskID = strings.TrimSpace(p.ID)
	}
	if taskID == "" && p.Message != nil {
		taskID = strings.TrimSpace(p.Message.TaskID)
	}
	contextID := strings.TrimSpace(p.ContextID)
	if contextID == "" && p.Message != nil {
		contextID = strings.TrimSpace(p.Message.ContextID)
	}

	spec := a2aSendSpec{
		taskID:    taskID,
		contextID: contextID,
	}
	if p.Message != nil {
		m := cloneA2AMessage(*p.Message)
		spec.userMessage = &m
	}
	if p.Confirm != nil {
		spec.confirm = *p.Confirm
		spec.confirmExplicit = true
		if !*p.Confirm {
			spec.declined = true
		}
	}
	if p.Confirmed != nil {
		spec.confirm = *p.Confirmed
		spec.confirmExplicit = true
		if !*p.Confirmed {
			spec.declined = true
		}
	}

	skill := strings.TrimSpace(p.Skill)
	tool := strings.TrimSpace(p.Tool)
	if skill != "" && tool != "" && skill != tool {
		return rawA2ASendParams{}, a2aSendSpec{}, fmt.Errorf("conflicting skill %q and tool %q", skill, tool)
	}
	if skill != "" {
		spec.toolName = skill
	} else {
		spec.toolName = tool
	}

	args := bytes.TrimSpace(p.Arguments)
	if len(args) > 0 && !bytes.Equal(args, []byte("null")) {
		if !json.Valid(args) || args[0] != '{' {
			return rawA2ASendParams{}, a2aSendSpec{}, errors.New("arguments must be a JSON object")
		}
		spec.args = args
		spec.hasExplicitArgs = true
	}

	return p, spec, nil
}

func extractResumeParts(parts []a2aPart, spec *a2aSendSpec) error {
	for _, part := range parts {
		if len(part.Data) > 0 {
			if err := applyDataPart(part.Data, spec); err != nil {
				return err
			}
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
			continue
		}
		if !spec.confirmExplicit {
			if approved, rejected := classifyApprovalText(text); approved {
				spec.confirm = true
				spec.confirmExplicit = true
			} else if rejected {
				spec.confirm = false
				spec.confirmExplicit = true
				spec.declined = true
			}
		}
	}
	return nil
}

func classifyApprovalText(text string) (approved bool, rejected bool) {
	norm := strings.ToLower(strings.TrimSpace(text))
	norm = strings.TrimRight(norm, ".!?,;:")
	switch norm {
	case "yes", "y", "ok", "okay", "approve", "approved", "confirm", "confirmed", "proceed", "continue", "allow", "go ahead", "confirm true", "confirmed true":
		return true, false
	case "no", "n", "deny", "denied", "reject", "rejected", "cancel", "canceled", "cancelled", "decline", "declined", "abort", "stop", "confirm false", "confirmed false":
		return false, true
	}
	for _, prefix := range []string{"yes ", "yes,", "approve ", "approved ", "confirm ", "confirmed ", "proceed ", "ok "} {
		if strings.HasPrefix(norm, prefix) {
			return true, false
		}
	}
	for _, prefix := range []string{"no ", "no,", "deny ", "reject ", "cancel ", "decline ", "abort "} {
		if strings.HasPrefix(norm, prefix) {
			return false, true
		}
	}
	return false, false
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
				spec.hasExplicitArgs = true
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
			spec.hasExplicitArgs = true
		}
	}
	for _, key := range []string{"confirm", "confirmed", "approved"} {
		if c, ok := data[key].(bool); ok {
			spec.confirm = c
			spec.confirmExplicit = true
			if !c {
				spec.declined = true
			} else {
				spec.declined = false
			}
		}
	}
	return nil
}

type preparedA2AExecution struct {
	spec       a2aSendSpec
	taskID     string
	tool       mcp.Tool
	isMutating bool
	reason     string
	resuming   bool
	history    []a2aMessage
}

func (s *Server) prepareA2AExecution(ctx context.Context, tasks *a2aTaskRegistry, rawParams json.RawMessage) (*preparedA2AExecution, int, string) {
	p, spec, err := parseRawA2ASendParams(rawParams)
	if err != nil {
		return nil, a2aCodeInvalidParams, err.Error()
	}

	var (
		resuming bool
		history  []a2aMessage
	)

	if spec.taskID != "" {
		existing, pTool, pArgs, done, found := tasks.getEntryCtx(ctx, spec.taskID)
		if found {
			if done || isA2ATerminalState(existing.Status.State) {
				return nil, a2aCodeInvalidParams, fmt.Sprintf("task %q is already in terminal state %q", spec.taskID, existing.Status.State)
			}
			if existing.Status.State != a2aTaskStateInputRequired {
				return nil, a2aCodeInvalidParams, fmt.Sprintf("task %q is currently %q and cannot accept a new turn", spec.taskID, existing.Status.State)
			}
			resuming = true
			history = append(history, existing.History...)
			if p.Message != nil {
				if err := extractResumeParts(p.Message.Parts, &spec); err != nil {
					return nil, a2aCodeInvalidParams, err.Error()
				}
			}
			if spec.toolName == "" {
				spec.toolName = pTool
			} else if pTool != "" && spec.toolName != pTool {
				return nil, a2aCodeInvalidParams, fmt.Sprintf("cannot change tool on resumed task %q (pending %q, got %q)", spec.taskID, pTool, spec.toolName)
			}
			if !spec.hasExplicitArgs && len(pArgs) > 0 {
				spec.args = pArgs
			}
			if spec.contextID == "" {
				spec.contextID = existing.ContextID
			}
		}
	}

	if !resuming {
		if spec.toolName == "" && p.Message != nil {
			if err := extractToolFromParts(p.Message.Parts, &spec); err != nil {
				return nil, a2aCodeInvalidParams, err.Error()
			}
		}
		if spec.toolName == "" {
			return nil, a2aCodeInvalidParams, "missing skill or tool name in message/send params"
		}
	}

	if len(spec.args) == 0 || bytes.Equal(spec.args, []byte("null")) {
		spec.args = json.RawMessage("{}")
	} else if !json.Valid(spec.args) || spec.args[0] != '{' {
		return nil, a2aCodeInvalidParams, "arguments must be a JSON object"
	}

	if spec.userMessage != nil {
		history = append(history, cloneA2AMessage(*spec.userMessage))
	}

	srv := s.MCPServer()
	tools, err := listLiveMCPTools(ctx, srv)
	if err != nil {
		return nil, a2aCodeInternalError, err.Error()
	}
	var matched mcp.Tool
	exists := false
	for _, t := range tools {
		if t.Name == spec.toolName {
			matched = t
			exists = true
			break
		}
	}
	if !exists {
		return nil, a2aCodeInvalidParams, "unknown tool: " + spec.toolName
	}

	taskID := spec.taskID
	if taskID == "" {
		taskID = "a2a-" + uuid.NewString()
	}
	reason, isMutating := mcpToolMutating(matched)

	return &preparedA2AExecution{
		spec:       spec,
		taskID:     taskID,
		tool:       matched,
		isMutating: isMutating,
		reason:     reason,
		resuming:   resuming,
		history:    history,
	}, 0, ""
}

func buildInputRequiredTask(prep *preparedA2AExecution) a2aTask {
	prompt := fmt.Sprintf("tool %q has side effects (%s); resend with \"confirm\": true (or reply \"approve\") with taskId %q to invoke",
		prep.spec.toolName, prep.reason, prep.taskID)
	cleanPrompt, _ := redact.String(prompt)
	agentMsg := a2aMessage{
		Role:  "agent",
		Parts: []a2aPart{{Kind: "text", Text: cleanPrompt}},
	}
	history := append([]a2aMessage(nil), prep.history...)
	history = append(history, agentMsg)

	meta := map[string]any{
		"tool":             prep.spec.toolName,
		"requires_confirm": true,
	}
	var argMap map[string]any
	if len(prep.spec.args) > 0 && json.Unmarshal(prep.spec.args, &argMap) == nil && len(argMap) > 0 {
		meta["pending_arguments"] = argMap
	}

	return a2aTask{
		ID:        prep.taskID,
		ContextID: prep.spec.contextID,
		Status: a2aTaskStatus{
			State:     a2aTaskStateInputRequired,
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
			Message:   &agentMsg,
		},
		History:  history,
		Metadata: meta,
	}
}

func buildDeclinedTask(prep *preparedA2AExecution) a2aTask {
	agentMsg := a2aMessage{
		Role:  "agent",
		Parts: []a2aPart{{Kind: "text", Text: fmt.Sprintf("Action %q declined by user; task canceled.", prep.spec.toolName)}},
	}
	history := append([]a2aMessage(nil), prep.history...)
	history = append(history, agentMsg)
	return a2aTask{
		ID:        prep.taskID,
		ContextID: prep.spec.contextID,
		Status: a2aTaskStatus{
			State:     a2aTaskStateCanceled,
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
			Message:   &agentMsg,
		},
		History: history,
		Metadata: map[string]any{
			"tool":     prep.spec.toolName,
			"declined": true,
		},
	}
}

func (s *Server) executePreparedA2ATask(
	ctx context.Context,
	tasks *a2aTaskRegistry,
	prep *preparedA2AExecution,
	onArtifact func(a2aArtifact),
) a2aTask {
	srv := s.MCPServer()
	taskID := prep.taskID
	taskCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	tasks.putRunningCtx(ctx, a2aTask{
		ID:        taskID,
		ContextID: prep.spec.contextID,
		Status: a2aTaskStatus{
			State:     a2aTaskStateWorking,
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		},
		History:  prep.history,
		Metadata: map[string]any{"tool": prep.spec.toolName},
	}, cancel)

	start := time.Now()
	msg, err := callMCPJSONRPC(taskCtx, srv, "tools/call", map[string]any{
		"name":      prep.spec.toolName,
		"arguments": json.RawMessage(prep.spec.args),
	})
	durMS := time.Since(start).Milliseconds()

	if errors.Is(err, context.Canceled) || taskCtx.Err() == context.Canceled {
		return tasks.finishCtx(ctx, taskID, a2aTask{
			ID:        taskID,
			ContextID: prep.spec.contextID,
			Status: a2aTaskStatus{
				State:     a2aTaskStateCanceled,
				Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
			},
			History: prep.history,
			Metadata: map[string]any{
				"tool":        prep.spec.toolName,
				"duration_ms": durMS,
			},
		})
	}
	if err != nil {
		return tasks.finishCtx(ctx, taskID, a2aTask{
			ID:        taskID,
			ContextID: prep.spec.contextID,
			Status: a2aTaskStatus{
				State:     a2aTaskStateFailed,
				Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
				Message: &a2aMessage{
					Role:  "agent",
					Parts: []a2aPart{{Kind: "text", Text: redactErrText(err.Error())}},
				},
			},
			History: prep.history,
			Metadata: map[string]any{
				"tool":        prep.spec.toolName,
				"duration_ms": durMS,
			},
		})
	}
	if msg.Error != nil {
		return tasks.finishCtx(ctx, taskID, a2aTask{
			ID:        taskID,
			ContextID: prep.spec.contextID,
			Status: a2aTaskStatus{
				State:     a2aTaskStateFailed,
				Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
				Message: &a2aMessage{
					Role:  "agent",
					Parts: []a2aPart{{Kind: "text", Text: redactErrText(msg.Error.Message)}},
				},
			},
			History: prep.history,
			Metadata: map[string]any{
				"tool":        prep.spec.toolName,
				"duration_ms": durMS,
			},
		})
	}

	var res mcp.ToolResult
	if err := json.Unmarshal(msg.Result, &res); err != nil {
		return tasks.finishCtx(ctx, taskID, a2aTask{
			ID:        taskID,
			ContextID: prep.spec.contextID,
			Status: a2aTaskStatus{
				State:     a2aTaskStateFailed,
				Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
				Message: &a2aMessage{
					Role:  "agent",
					Parts: []a2aPart{{Kind: "text", Text: redactErrText("decode tool result: " + err.Error())}},
				},
			},
			History: prep.history,
			Metadata: map[string]any{
				"tool":        prep.spec.toolName,
				"duration_ms": durMS,
			},
		})
	}

	parts := make([]a2aPart, 0, len(res.Content))
	for _, c := range res.Content {
		cleanText, _ := redact.String(c.Text)
		parts = append(parts, a2aPart{
			Kind: "text",
			Text: cleanText,
		})
	}

	artifact := a2aArtifact{
		ArtifactID: taskID + "-out",
		Name:       prep.spec.toolName,
		Parts:      parts,
	}
	tasks.publishArtifact(taskID, artifact)
	if onArtifact != nil {
		onArtifact(artifact)
	}

	state := a2aTaskStateCompleted
	if res.IsError {
		state = a2aTaskStateFailed
	}
	if prep.isMutating && !res.IsError {
		s.hub.Notify()
	}

	return tasks.finishCtx(ctx, taskID, a2aTask{
		ID:        taskID,
		ContextID: prep.spec.contextID,
		Status: a2aTaskStatus{
			State:     state,
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		},
		Artifacts: []a2aArtifact{artifact},
		History:   prep.history,
		Metadata: map[string]any{
			"tool":        prep.spec.toolName,
			"is_error":    res.IsError,
			"duration_ms": durMS,
		},
	})
}

func (s *Server) handleA2AMessageSend(w http.ResponseWriter, r *http.Request, tasks *a2aTaskRegistry, rpcID json.RawMessage, rawParams json.RawMessage) {
	prep, errCode, errMsg := s.prepareA2AExecution(r.Context(), tasks, rawParams)
	if errCode != 0 {
		writeA2ARPCError(w, rpcID, errCode, errMsg)
		return
	}

	if prep.resuming && prep.spec.declined {
		canceled := tasks.finishCtx(r.Context(), prep.taskID, buildDeclinedTask(prep))
		writeA2ARPCResult(w, rpcID, canceled)
		return
	}

	if prep.isMutating && !prep.spec.confirm {
		task := buildInputRequiredTask(prep)
		tasks.putInputRequired(r.Context(), task, prep.spec.toolName, prep.spec.args)
		writeA2ARPCResult(w, rpcID, task)
		return
	}

	task := s.executePreparedA2ATask(r.Context(), tasks, prep, nil)
	writeA2ARPCResult(w, rpcID, task)
}

func (s *Server) handleA2AMessageStream(w http.ResponseWriter, r *http.Request, tasks *a2aTaskRegistry, rpcID json.RawMessage, rawParams json.RawMessage) {
	prep, errCode, errMsg := s.prepareA2AExecution(r.Context(), tasks, rawParams)
	if errCode != 0 {
		writeA2ARPCError(w, rpcID, errCode, errMsg)
		return
	}

	flusher := startA2ASSE(w)

	if prep.resuming && prep.spec.declined {
		canceled := tasks.finishCtx(r.Context(), prep.taskID, buildDeclinedTask(prep))
		_ = writeA2ASSEFrame(w, flusher, rpcID, a2aTaskStatusUpdateEvent{
			Kind:      "status-update",
			TaskID:    canceled.ID,
			ContextID: canceled.ContextID,
			Status:    canceled.Status,
			Final:     true,
			Metadata:  canceled.Metadata,
		})
		return
	}

	_ = writeA2ASSEFrame(w, flusher, rpcID, a2aTaskStatusUpdateEvent{
		Kind:      "status-update",
		TaskID:    prep.taskID,
		ContextID: prep.spec.contextID,
		Status: a2aTaskStatus{
			State:     a2aTaskStateWorking,
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		},
		Final:    false,
		Metadata: map[string]any{"tool": prep.spec.toolName},
	})

	if prep.isMutating && !prep.spec.confirm {
		task := buildInputRequiredTask(prep)
		tasks.putInputRequired(r.Context(), task, prep.spec.toolName, prep.spec.args)
		_ = writeA2ASSEFrame(w, flusher, rpcID, a2aTaskStatusUpdateEvent{
			Kind:      "status-update",
			TaskID:    task.ID,
			ContextID: task.ContextID,
			Status:    task.Status,
			Final:     true,
			Metadata:  task.Metadata,
		})
		return
	}

	finalTask := s.executePreparedA2ATask(r.Context(), tasks, prep, func(art a2aArtifact) {
		_ = writeA2ASSEFrame(w, flusher, rpcID, a2aTaskArtifactUpdateEvent{
			Kind:      "artifact-update",
			TaskID:    prep.taskID,
			ContextID: prep.spec.contextID,
			Artifact:  art,
			LastChunk: true,
		})
	})

	_ = writeA2ASSEFrame(w, flusher, rpcID, a2aTaskStatusUpdateEvent{
		Kind:      "status-update",
		TaskID:    finalTask.ID,
		ContextID: finalTask.ContextID,
		Status:    finalTask.Status,
		Final:     true,
		Metadata:  finalTask.Metadata,
	})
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

func (s *Server) lookupStoredSessionTask(id string) (a2aTask, bool, error) {
	if s.deps.Store == nil {
		return a2aTask{}, false, nil
	}
	sess, err := s.deps.Store.GetSession(id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return a2aTask{}, false, nil
		}
		return a2aTask{}, false, err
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

	return a2aTask{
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
	}, true, nil
}

func (s *Server) handleA2ATasksGet(w http.ResponseWriter, r *http.Request, tasks *a2aTaskRegistry, rpcID json.RawMessage, rawParams json.RawMessage) {
	id, err := parseA2ATaskIDParam(rawParams)
	if err != nil {
		writeA2ARPCError(w, rpcID, a2aCodeInvalidParams, err.Error())
		return
	}

	if task, ok := tasks.getCtx(r.Context(), id); ok {
		writeA2ARPCResult(w, rpcID, task)
		return
	}

	task, found, err := s.lookupStoredSessionTask(id)
	if err != nil {
		writeA2ARPCError(w, rpcID, a2aCodeInternalError, err.Error())
		return
	}
	if !found {
		writeA2ARPCError(w, rpcID, a2aCodeTaskNotFound, "task not found: "+id)
		return
	}
	writeA2ARPCResult(w, rpcID, task)
}

func (s *Server) handleA2ATasksResubscribe(w http.ResponseWriter, r *http.Request, tasks *a2aTaskRegistry, rpcID json.RawMessage, rawParams json.RawMessage) {
	id, err := parseA2ATaskIDParam(rawParams)
	if err != nil {
		writeA2ARPCError(w, rpcID, a2aCodeInvalidParams, err.Error())
		return
	}

	snap, subCh, unsub, ok := tasks.subscribe(r.Context(), id)
	if !ok {
		stored, found, serr := s.lookupStoredSessionTask(id)
		if serr != nil {
			writeA2ARPCError(w, rpcID, a2aCodeInternalError, serr.Error())
			return
		}
		if !found {
			writeA2ARPCError(w, rpcID, a2aCodeTaskNotFound, "task not found: "+id)
			return
		}
		flusher := startA2ASSE(w)
		_ = writeA2ASSEFrame(w, flusher, rpcID, a2aTaskStatusUpdateEvent{
			Kind:      "status-update",
			TaskID:    stored.ID,
			ContextID: stored.ContextID,
			Status:    stored.Status,
			Final:     true,
			Metadata:  stored.Metadata,
		})
		return
	}
	defer unsub()

	flusher := startA2ASSE(w)

	if subCh == nil {
		// Task is already terminal or paused in input-required: replay artifacts + final status frame.
		for _, art := range snap.Artifacts {
			if err := writeA2ASSEFrame(w, flusher, rpcID, a2aTaskArtifactUpdateEvent{
				Kind:      "artifact-update",
				TaskID:    snap.ID,
				ContextID: snap.ContextID,
				Artifact:  art,
				LastChunk: true,
			}); err != nil {
				return
			}
		}
		_ = writeA2ASSEFrame(w, flusher, rpcID, a2aTaskStatusUpdateEvent{
			Kind:      "status-update",
			TaskID:    snap.ID,
			ContextID: snap.ContextID,
			Status:    snap.Status,
			Final:     true,
			Metadata:  snap.Metadata,
		})
		return
	}

	// Emit current working status snapshot, then forward live updates until final.
	if err := writeA2ASSEFrame(w, flusher, rpcID, a2aTaskStatusUpdateEvent{
		Kind:      "status-update",
		TaskID:    snap.ID,
		ContextID: snap.ContextID,
		Status:    snap.Status,
		Final:     false,
		Metadata:  snap.Metadata,
	}); err != nil {
		return
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case ev, open := <-subCh:
			if !open {
				return
			}
			if err := writeA2ASSEFrame(w, flusher, rpcID, ev.payload); err != nil {
				return
			}
			if ev.final {
				return
			}
		}
	}
}

func handleA2ATasksCancel(w http.ResponseWriter, r *http.Request, tasks *a2aTaskRegistry, rpcID json.RawMessage, rawParams json.RawMessage) {
	id, err := parseA2ATaskIDParam(rawParams)
	if err != nil {
		writeA2ARPCError(w, rpcID, a2aCodeInvalidParams, err.Error())
		return
	}

	task, err := tasks.cancelCtx(r.Context(), id)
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
