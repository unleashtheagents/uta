// Package mcp implements a Model Context Protocol (MCP) server and client
// over stdio and Streamable HTTP. Spec: https://modelcontextprotocol.io.
//
// Supported methods:
//   - initialize / notifications/initialized
//   - ping / shutdown / notifications/cancelled
//   - tools/list, tools/call (sync and SEP-1686 task-augmented async)
//   - tasks/get, tasks/result, tasks/list, tasks/cancel (SEP-1686)
//   - resources/list, resources/templates/list, resources/read
//   - prompts/list, prompts/get
//   - elicitation/create (bidirectional server-to-client request)
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
)

// Protocol versions advertised and accepted during initialize negotiation.
const (
	ProtocolVersion       = "2025-11-25"
	ProtocolVersion202506 = "2025-06-18"
	ProtocolVersion202503 = "2025-03-26"
	ProtocolVersionLegacy = "2024-11-05"
)

// Message is the JSON-RPC 2.0 envelope. Either id or method (or both)
// determines shape: request has id+method, notification has only method,
// response has id + (result|error).
type Message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError mirrors the JSON-RPC 2.0 error object.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// Standard JSON-RPC 2.0 + MCP-specific codes.
const (
	CodeParseError       = -32700
	CodeInvalidRequest   = -32600
	CodeMethodNotFound   = -32601
	CodeInvalidParams    = -32602
	CodeInternalError    = -32603
	CodeToolError        = -32000
	CodeResourceNotFound = -32002
)

// ToolAnnotations describes behavioral hints for a tool per MCP 2025-11-25.
// Hint fields are pointers so omitted hints remain distinct from explicit false.
type ToolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    *bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool  `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool  `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool  `json:"openWorldHint,omitempty"`
}

// ToolIcon describes an icon associated with a tool per MCP 2025-11-25.
type ToolIcon struct {
	Src      string   `json:"src"`
	MimeType string   `json:"mimeType,omitempty"`
	Sizes    []string `json:"sizes,omitempty"`
}

// BoolPtr returns a pointer to v for constructing ToolAnnotations hints.
func BoolPtr(v bool) *bool { return &v }

func cloneToolAnnotations(in *ToolAnnotations) *ToolAnnotations {
	if in == nil {
		return nil
	}
	out := &ToolAnnotations{Title: in.Title}
	if in.ReadOnlyHint != nil {
		out.ReadOnlyHint = BoolPtr(*in.ReadOnlyHint)
	}
	if in.DestructiveHint != nil {
		out.DestructiveHint = BoolPtr(*in.DestructiveHint)
	}
	if in.IdempotentHint != nil {
		out.IdempotentHint = BoolPtr(*in.IdempotentHint)
	}
	if in.OpenWorldHint != nil {
		out.OpenWorldHint = BoolPtr(*in.OpenWorldHint)
	}
	return out
}

func cloneToolIcons(in []ToolIcon) []ToolIcon {
	if len(in) == 0 {
		return nil
	}
	out := make([]ToolIcon, len(in))
	for i, ic := range in {
		out[i] = ToolIcon{
			Src:      ic.Src,
			MimeType: ic.MimeType,
		}
		if len(ic.Sizes) > 0 {
			out[i].Sizes = append([]string(nil), ic.Sizes...)
		}
	}
	return out
}

func readOnlyToolAnnotations(title string) *ToolAnnotations {
	return &ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    BoolPtr(true),
		DestructiveHint: BoolPtr(false),
		IdempotentHint:  BoolPtr(true),
		OpenWorldHint:   BoolPtr(false),
	}
}

func mutatingToolAnnotations(title string, destructive, idempotent, openWorld bool) *ToolAnnotations {
	return &ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    BoolPtr(false),
		DestructiveHint: BoolPtr(destructive),
		IdempotentHint:  BoolPtr(idempotent),
		OpenWorldHint:   BoolPtr(openWorld),
	}
}

// DefaultToolAnnotations returns the canonical MCP 2025-11-25 ToolAnnotations
// for a built-in uta_* tool, or nil if name is not a built-in uta tool.
// RegisterTool applies these defaults automatically when Tool.Annotations is nil.
func DefaultToolAnnotations(name string) *ToolAnnotations {
	switch strings.TrimSpace(name) {
	// Read-only built-in tools
	case "uta_providers_list":
		return readOnlyToolAnnotations("List Providers")
	case "uta_sessions_list":
		return readOnlyToolAnnotations("List Sessions")
	case "uta_trajectory_get":
		return readOnlyToolAnnotations("Get Session Trajectory")
	case "uta_ideas_list":
		return readOnlyToolAnnotations("List Backlog Ideas")
	case "uta_ideas_show":
		return readOnlyToolAnnotations("Show Backlog Idea")
	case "uta_mission_check":
		return readOnlyToolAnnotations("Check Steer Mission")
	case "uta_whiteboard_get":
		return readOnlyToolAnnotations("Get Whiteboard Entry")
	case "uta_whiteboard_list":
		return readOnlyToolAnnotations("List Whiteboard Entries")
	case "uta_whiteboard_read":
		return readOnlyToolAnnotations("Read Whiteboard")
	case "uta_improve_pick":
		return readOnlyToolAnnotations("Pick Next Improvement Idea")

	// Mutating built-in tools
	case "uta_run":
		return mutatingToolAnnotations("Run Supervisor Goal", true, false, true)
	case "uta_mission_run":
		return mutatingToolAnnotations("Run Steer Mission", true, false, true)
	case "uta_audit":
		return mutatingToolAnnotations("Run Reflector Audit", false, false, true)
	case "uta_ideas_add":
		return mutatingToolAnnotations("Add Backlog Idea", false, false, false)
	case "uta_whiteboard_set", "uta_whiteboard_write":
		return mutatingToolAnnotations("Write Whiteboard Entry", false, false, false)
	default:
		if strings.HasPrefix(strings.TrimSpace(name), "uta_improve_") {
			return mutatingToolAnnotations("Run Improvement Action", true, false, true)
		}
		return nil
	}
}

// Tool is one capability advertised to clients.
type Tool struct {
	Name        string           `json:"name"`
	Title       string           `json:"title,omitempty"`
	Description string           `json:"description"`
	InputSchema json.RawMessage  `json:"inputSchema"`
	Annotations *ToolAnnotations `json:"annotations,omitempty"`
	Icons       []ToolIcon       `json:"icons,omitempty"`
}

// ToolResult is what a Handler returns. Content is the structured payload
// MCP clients render to the user / model; IsError flags execution failures
// distinct from protocol-level errors.
type ToolResult struct {
	Content []Content      `json:"content"`
	IsError bool           `json:"isError,omitempty"`
	Meta    map[string]any `json:"_meta,omitempty"`
}

// Content is one chunk inside a ToolResult or PromptMessage.
type Content struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// TextResult is the common case: a single text block.
func TextResult(s string) ToolResult {
	return ToolResult{Content: []Content{{Type: "text", Text: s}}}
}

// ErrorResult marks the tool as failed in a way the model can see and react
// to (distinct from a transport error).
func ErrorResult(s string) ToolResult {
	return ToolResult{Content: []Content{{Type: "text", Text: s}}, IsError: true}
}

// Handler is the function a registered Tool runs.
type Handler func(ctx context.Context, args json.RawMessage) ToolResult

// Server is a registry of tools, resources, and prompts served over stdio
// or Streamable HTTP.
type Server struct {
	name    string
	version string

	mu                sync.RWMutex
	tools             []Tool
	handlers          map[string]Handler
	resources         []Resource
	resourceHandlers  map[string]ResourceHandler
	resourceLister    ResourceListFunc
	resourceTemplates []ResourceTemplate
	templateHandlers  map[string]ResourceTemplateHandler
	prompts           []Prompt
	promptHandlers    map[string]PromptHandler
	promptListFn      PromptListFunc
	promptGetFn       PromptGetFunc
	initialized       bool

	activeMu sync.Mutex
	active   map[string]context.CancelFunc

	writeMu sync.Mutex

	clientReqMu     sync.Mutex
	nextClientReqID atomic.Int64
	pendingClient   map[string]chan *Message
	defaultSession  *mcpSession

	httpMu       sync.Mutex
	httpSessions map[string]*httpSessionState

	tasksMu sync.Mutex
	tasks   *taskManager
}

// NewServer constructs an empty server. The advertised name and version
// appear in the initialize response.
func NewServer(name, version string) *Server {
	return &Server{
		name:             name,
		version:          version,
		handlers:         map[string]Handler{},
		resourceHandlers: map[string]ResourceHandler{},
		templateHandlers: map[string]ResourceTemplateHandler{},
		promptHandlers:   map[string]PromptHandler{},
		active:           map[string]context.CancelFunc{},
		pendingClient:    map[string]chan *Message{},
		httpSessions:     map[string]*httpSessionState{},
		tasks:            newTaskManager(TaskManagerOptions{}),
	}
}

// RegisterTool adds a tool to the registry. Re-registering the same name
// replaces the previous handler. Built-in uta_* tools automatically receive
// canonical MCP 2025-11-25 ToolAnnotations when t.Annotations is nil.
func (s *Server) RegisterTool(t Tool, h Handler) error {
	if strings.TrimSpace(t.Name) == "" {
		return errors.New("tool name is required")
	}
	if h == nil {
		return errors.New("tool handler is nil")
	}
	if len(t.InputSchema) == 0 {
		t.InputSchema = json.RawMessage(`{"type":"object","properties":{},"additionalProperties":true}`)
	}
	if t.Annotations == nil {
		t.Annotations = DefaultToolAnnotations(t.Name)
	} else {
		t.Annotations = cloneToolAnnotations(t.Annotations)
	}
	t.Icons = cloneToolIcons(t.Icons)
	s.mu.Lock()
	defer s.mu.Unlock()
	replaced := false
	for i := range s.tools {
		if s.tools[i].Name == t.Name {
			s.tools[i] = t
			replaced = true
			break
		}
	}
	if !replaced {
		s.tools = append(s.tools, t)
	}
	s.handlers[t.Name] = h
	return nil
}

// ToolCount returns the number of currently registered tools.
func (s *Server) ToolCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.tools)
}

// Serve reads JSON-RPC messages from r (one per line), dispatches them, and
// writes responses to w. Returns when r is closed, ctx is done, or an
// unrecoverable error occurs.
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
	write := func(msg *Message) {
		_ = writeMsg(msg)
	}
	peekWriteErr := func() error {
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		return writeErr
	}

	stdioSess := &mcpSession{
		id:      "stdio",
		proto:   ProtocolVersion,
		writeFn: writeMsg,
	}
	s.setDefaultSession(stdioSess)
	defer func() {
		s.clearDefaultSession(stdioSess)
		s.failPendingClient(errors.New("mcp server: stdio closed"))
	}()

	var wg sync.WaitGroup
	for sc.Scan() {
		select {
		case <-ctx.Done():
			s.cancelAllActive()
			s.failPendingClient(ctx.Err())
			wg.Wait()
			return ctx.Err()
		default:
		}
		if err := peekWriteErr(); err != nil {
			s.cancelAllActive()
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
			write(errorResponse(json.RawMessage("null"), CodeParseError, "parse error: "+err.Error()))
			continue
		}
		// Client response to a server-initiated request (e.g. elicitation/create).
		if msg.Method == "" && len(msg.ID) > 0 && string(msg.ID) != "null" {
			s.deliverClientResponse(&msg)
			continue
		}
		if (msg.Method == "tools/call" || msg.Method == "tasks/result") && len(msg.ID) > 0 && string(msg.ID) != "null" {
			callCtx, cancel := context.WithCancel(withSession(ctx, stdioSess))
			s.registerActive(msg.ID, cancel)
			wg.Add(1)
			go func(m Message) {
				defer wg.Done()
				defer s.removeActive(m.ID)
				write(s.handleWithSession(callCtx, stdioSess, m))
			}(msg)
			continue
		}
		write(s.handleWithSession(ctx, stdioSess, msg))
	}
	s.failPendingClient(errors.New("mcp server: input stream closed"))
	wg.Wait()
	if err := sc.Err(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return peekWriteErr()
}

// handle dispatches one incoming message using the server's default session.
func (s *Server) handle(ctx context.Context, msg Message) *Message {
	return s.handleWithSession(ctx, s.getDefaultSession(), msg)
}

func (s *Server) handleWithSession(ctx context.Context, sess *mcpSession, msg Message) *Message {
	if sess != nil {
		ctx = withSession(ctx, sess)
	}
	isNotification := len(msg.ID) == 0 || string(msg.ID) == "null"
	switch msg.Method {
	case "initialize":
		s.mu.Lock()
		s.initialized = true
		s.mu.Unlock()
		return s.initializeResponseForSession(sess, msg.ID, msg.Params)

	case "notifications/initialized", "initialized":
		return nil

	case "notifications/cancelled", "$/cancelRequest":
		s.cancelByParams(msg.Params)
		return nil

	case "ping":
		return &Message{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage(`{}`)}

	case "tools/list":
		return s.toolsListResponse(msg.ID)

	case "tools/call":
		return s.toolsCallResponse(ctx, msg.ID, msg.Params)

	case "tasks/get":
		return s.tasksGetResponse(msg.ID, msg.Params)

	case "tasks/result":
		return s.tasksResultResponse(ctx, msg.ID, msg.Params)

	case "tasks/list":
		return s.tasksListResponse(msg.ID, msg.Params)

	case "tasks/cancel":
		return s.tasksCancelResponse(msg.ID, msg.Params)

	case "resources/list":
		return s.resourcesListResponse(ctx, msg.ID)

	case "resources/templates/list":
		return s.resourceTemplatesListResponse(msg.ID)

	case "resources/read":
		return s.resourcesReadResponse(ctx, msg.ID, msg.Params)

	case "prompts/list":
		return s.promptsListResponse(ctx, msg.ID)

	case "prompts/get":
		return s.promptsGetResponse(ctx, msg.ID, msg.Params)

	case "shutdown":
		return &Message{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage(`{}`)}

	default:
		if isNotification {
			return nil
		}
		return errorResponse(msg.ID, CodeMethodNotFound, "method not found: "+msg.Method)
	}
}

type initializeParams struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    map[string]any `json:"capabilities"`
	ClientInfo      struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"clientInfo"`
}

type initializeResult struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    map[string]any `json:"capabilities"`
	ServerInfo      struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"serverInfo"`
}

func negotiateProtocolVersion(requested string) string {
	switch strings.TrimSpace(requested) {
	case ProtocolVersionLegacy:
		return ProtocolVersionLegacy
	case ProtocolVersion202503:
		return ProtocolVersion202503
	case ProtocolVersion202506:
		return ProtocolVersion202506
	case ProtocolVersion:
		return ProtocolVersion
	default:
		return ProtocolVersion
	}
}

func isSupportedProtocolVersion(v string) bool {
	switch strings.TrimSpace(v) {
	case ProtocolVersion, ProtocolVersion202506, ProtocolVersion202503, ProtocolVersionLegacy:
		return true
	default:
		return false
	}
}

func capEnabled(v any) bool {
	if v == nil {
		return false
	}
	if b, ok := v.(bool); ok {
		return b
	}
	return true
}

func parseElicitationCapabilities(caps map[string]any) (form, urlMode bool) {
	if caps == nil {
		return false, false
	}
	raw, ok := caps["elicitation"]
	if !ok || raw == nil {
		return false, false
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return false, false
	}
	if len(m) == 0 {
		// Per MCP spec, empty capabilities.elicitation ({}) implies form mode.
		return true, false
	}
	return capEnabled(m["form"]), capEnabled(m["url"])
}

func (s *Server) initializeResponse(id, paramsRaw json.RawMessage) *Message {
	return s.initializeResponseForSession(s.getDefaultSession(), id, paramsRaw)
}

func (s *Server) initializeResponseForSession(sess *mcpSession, id, paramsRaw json.RawMessage) *Message {
	var p initializeParams
	if len(paramsRaw) > 0 {
		_ = json.Unmarshal(paramsRaw, &p)
	}
	negotiated := negotiateProtocolVersion(p.ProtocolVersion)
	elicitForm, elicitURL := parseElicitationCapabilities(p.Capabilities)
	if sess != nil {
		sess.setNegotiated(negotiated, elicitForm, elicitURL)
	}
	result := initializeResult{
		ProtocolVersion: negotiated,
		Capabilities: map[string]any{
			"tools": map[string]any{
				"listChanged": false,
			},
			"resources": map[string]any{
				"subscribe":   false,
				"listChanged": false,
			},
			"prompts": map[string]any{
				"listChanged": false,
			},
			"tasks": map[string]any{
				"list":   map[string]any{},
				"cancel": map[string]any{},
				"requests": map[string]any{
					"tools": map[string]any{
						"call": map[string]any{},
					},
				},
			},
		},
	}
	result.ServerInfo.Name = s.name
	result.ServerInfo.Version = s.version
	b, err := json.Marshal(result)
	if err != nil {
		return errorResponse(id, CodeInternalError, "marshal initialize result: "+err.Error())
	}
	return &Message{JSONRPC: "2.0", ID: id, Result: b}
}

func (s *Server) toolsListResponse(id json.RawMessage) *Message {
	s.mu.RLock()
	tools := make([]Tool, len(s.tools))
	copy(tools, s.tools)
	s.mu.RUnlock()
	if tools == nil {
		tools = []Tool{}
	}
	type body struct {
		Tools []Tool `json:"tools"`
	}
	b, err := json.Marshal(body{Tools: tools})
	if err != nil {
		return errorResponse(id, CodeInternalError, "marshal tools list: "+err.Error())
	}
	return &Message{JSONRPC: "2.0", ID: id, Result: b}
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Task      json.RawMessage `json:"task,omitempty"`
}

func (s *Server) toolsCallResponse(ctx context.Context, id, paramsRaw json.RawMessage) (resp *Message) {
	var p toolCallParams
	if err := json.Unmarshal(paramsRaw, &p); err != nil {
		return errorResponse(id, CodeInvalidParams, "tools/call: "+err.Error())
	}
	s.mu.RLock()
	handler, ok := s.handlers[p.Name]
	s.mu.RUnlock()
	if !ok {
		return errorResponse(id, CodeMethodNotFound, "unknown tool: "+p.Name)
	}
	args := p.Arguments
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	if taskRaw := bytes.TrimSpace(p.Task); len(taskRaw) > 0 && !bytes.Equal(taskRaw, []byte("null")) {
		return s.startToolTask(ctx, id, p.Name, handler, args, taskRaw)
	}
	defer func() {
		if r := recover(); r != nil {
			resp = errorResponse(id, CodeInternalError, fmt.Sprintf("tool panicked: %v", r))
		}
	}()
	res := handler(ctx, args)
	b, err := json.Marshal(res)
	if err != nil {
		return errorResponse(id, CodeInternalError, "marshal tool result: "+err.Error())
	}
	return &Message{JSONRPC: "2.0", ID: id, Result: b}
}

func (s *Server) registerActive(id json.RawMessage, cancel context.CancelFunc) {
	key := idKey(id)
	if key == "" {
		cancel()
		return
	}
	s.activeMu.Lock()
	if prev, ok := s.active[key]; ok {
		prev()
	}
	s.active[key] = cancel
	s.activeMu.Unlock()
}

func (s *Server) removeActive(id json.RawMessage) {
	key := idKey(id)
	if key == "" {
		return
	}
	s.activeMu.Lock()
	delete(s.active, key)
	s.activeMu.Unlock()
}

func (s *Server) cancelAllActive() {
	s.activeMu.Lock()
	active := s.active
	s.active = map[string]context.CancelFunc{}
	s.activeMu.Unlock()
	for _, cancel := range active {
		cancel()
	}
}

type cancelParams struct {
	RequestID json.RawMessage `json:"requestId"`
	Reason    string          `json:"reason,omitempty"`
}

func (s *Server) cancelByParams(raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var p cancelParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return
	}
	key := idKey(p.RequestID)
	if key == "" {
		return
	}
	s.activeMu.Lock()
	cancel, ok := s.active[key]
	if ok {
		delete(s.active, key)
	}
	s.activeMu.Unlock()
	if ok {
		cancel()
	}
}

func idKey(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	return s
}

func errorResponse(id json.RawMessage, code int, message string) *Message {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return &Message{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &RPCError{Code: code, Message: message},
	}
}

// ArgError helps tool handlers report invalid arguments without losing the
// distinction from transport errors.
func ArgError(format string, a ...any) ToolResult {
	return ErrorResult(fmt.Sprintf("invalid arguments: "+format, a...))
}
