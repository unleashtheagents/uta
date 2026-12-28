// Package client implements a bidirectional Agent Client Protocol (ACP)
// JSON-RPC 2.0 stdio client that drives external ACP-compliant coding agents
// and bridges their session/request_permission callbacks through uta's
// capability gate and ToolGate.
package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/unleashtheagents/uta/internal/acp/proto"
	"github.com/unleashtheagents/uta/internal/engine/capability"
	"github.com/unleashtheagents/uta/internal/provider"
)

const (
	// maxRawOutputBytes bounds raw stdio capture per ACP turn so a verbose
	// external agent cannot cause unbounded memory growth.
	maxRawOutputBytes = 4 * 1024 * 1024

	// maxConcurrentPermRequests bounds concurrent session/request_permission
	// handler goroutines per turn; excess concurrent requests fail closed.
	maxConcurrentPermRequests = 16
)

// TurnRequest describes one prompt turn sent by Client to an external ACP agent.
type TurnRequest struct {
	Prompt          string
	PriorSessionID  string // non-empty triggers session/load instead of session/new
	Workdir         string
	Mode            string
	PreApproveTools []string
	AllowedTools    []string
	DeniedTools     []string
	ToolGate        provider.ToolGate
}

// TurnResult is the outcome of one ACP prompt turn.
type TurnResult struct {
	SessionID  string
	FinalText  string
	StopReason string
	RawOutput  []byte
}

// Client speaks bidirectional ACP JSON-RPC 2.0 over stdio to any ACP-compliant
// external coding agent (e.g. Zed ACP agents, Claude Code ACP, Gemini CLI
// --experimental-acp, Goose, OpenCode, or another uta instance).
type Client struct {
	name    string
	version string
}

// NewClient constructs an ACP client advertising name and version during initialize.
func NewClient(name, version string) *Client {
	if strings.TrimSpace(name) == "" {
		name = "uta"
	}
	if strings.TrimSpace(version) == "" {
		version = "1.0.0"
	}
	return &Client{name: name, version: version}
}

type turnEmitter struct {
	mu      sync.Mutex
	stopped bool
	ch      chan<- provider.Event
}

func (e *turnEmitter) emit(kind provider.EventKind, payload json.RawMessage) {
	if e == nil || e.ch == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped {
		return
	}
	select {
	case e.ch <- provider.Event{Kind: kind, Timestamp: time.Now(), Payload: payload}:
	default:
	}
}

func (e *turnEmitter) stop() {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.stopped = true
	e.mu.Unlock()
}

func appendBoundedRaw(buf *bytes.Buffer, line []byte, limit int) {
	if buf == nil || limit <= 0 || buf.Len() >= limit {
		return
	}
	rem := limit - buf.Len()
	if len(line)+1 <= rem {
		buf.Write(line)
		buf.WriteByte('\n')
		return
	}
	if len(line) >= rem {
		buf.Write(line[:rem])
		return
	}
	buf.Write(line)
	if buf.Len() < limit {
		buf.WriteByte('\n')
	}
}

// RunTurn drives a complete ACP handshake and prompt turn over r (agent stdout)
// and w (agent stdin):
//  1. initialize (protocolVersion: 1, clientCapabilities)
//  2. session/new (or session/load when req.PriorSessionID != "")
//  3. session/prompt, concurrently streaming session/update notifications and
//     evaluating incoming session/request_permission requests through
//     DeniedTools / AllowedTools / PreApproveTools / ToolGate.
func (c *Client) RunTurn(ctx context.Context, r io.Reader, w io.Writer, req TurnRequest, events chan<- provider.Event) (TurnResult, error) {
	emitter := &turnEmitter{ch: events}
	defer emitter.stop()

	var (
		writeMu   sync.Mutex
		enc       = json.NewEncoder(w)
		rawMu     sync.Mutex
		rawBuf    bytes.Buffer
		textMu    sync.Mutex
		finalText strings.Builder
		nextID    atomic.Int64
		pendingMu sync.Mutex
		pending   = map[string]chan proto.Message{}
		permWG    sync.WaitGroup
		permSem   = make(chan struct{}, maxConcurrentPermRequests)
		gateErrMu sync.Mutex
		gateErr   error
	)
	enc.SetIndent("", "")

	writeMsg := func(msg *proto.Message) error {
		if msg == nil {
			return nil
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		return enc.Encode(msg)
	}

	snapshotRaw := func() []byte {
		rawMu.Lock()
		defer rawMu.Unlock()
		out := make([]byte, rawBuf.Len())
		copy(out, rawBuf.Bytes())
		return out
	}

	snapshotText := func() string {
		textMu.Lock()
		defer textMu.Unlock()
		return finalText.String()
	}

	readerDone := make(chan struct{})
	var readerErrMu sync.Mutex
	var readerErr error

	go func() {
		defer func() {
			permWG.Wait()
			close(readerDone)
		}()
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
		for sc.Scan() {
			line := sc.Bytes()
			rawMu.Lock()
			appendBoundedRaw(&rawBuf, line, maxRawOutputBytes)
			rawMu.Unlock()

			trimmed := strings.TrimSpace(string(line))
			if trimmed == "" {
				continue
			}
			var msg proto.Message
			if err := json.Unmarshal([]byte(trimmed), &msg); err != nil {
				chunkPayload, _ := json.Marshal(map[string]string{"line": trimmed})
				emitter.emit(provider.EventStdoutChunk, chunkPayload)
				continue
			}

			hasID := len(msg.ID) > 0 && strings.TrimSpace(string(msg.ID)) != "null"

			// 1. Agent-to-client JSON-RPC request.
			if msg.Method != "" && hasID {
				switch msg.Method {
				case "session/request_permission":
					select {
					case permSem <- struct{}{}:
						permWG.Add(1)
						go func(id, params json.RawMessage) {
							defer func() {
								<-permSem
								permWG.Done()
							}()
							resp, gerr := evaluatePermissionRequest(ctx, id, params, req, emitter)
							if gerr != nil {
								gateErrMu.Lock()
								if gateErr == nil {
									gateErr = gerr
								}
								gateErrMu.Unlock()
							}
							_ = writeMsg(resp)
						}(msg.ID, msg.Params)
					default:
						pl, _ := json.Marshal(map[string]any{
							"tool":   "unknown_tool",
							"reason": "too many concurrent permission requests",
							"source": "rate_limit",
						})
						emitter.emit(provider.EventToolDenied, pl)
						_ = writeMsg(proto.OKResponse(msg.ID, map[string]any{
							"outcome": map[string]any{
								"outcome": "cancelled",
							},
						}))
					}
				case "ping":
					_ = writeMsg(proto.OKResponse(msg.ID, map[string]any{}))
				default:
					_ = writeMsg(proto.ErrorResponse(msg.ID, proto.CodeMethodNotFound, "method not found: "+msg.Method))
				}
				continue
			}

			// 2. Agent-to-client JSON-RPC notification.
			if msg.Method != "" && !hasID {
				if msg.Method == "session/update" {
					chunk := handleSessionUpdate(msg.Params, emitter)
					if chunk != "" {
						textMu.Lock()
						finalText.WriteString(chunk)
						textMu.Unlock()
					}
				}
				continue
			}

			// 3. Response to an outbound client-to-agent request.
			if hasID {
				key := proto.IDKey(msg.ID)
				pendingMu.Lock()
				ch, ok := pending[key]
				if ok {
					delete(pending, key)
				}
				pendingMu.Unlock()
				if ok {
					ch <- msg
				}
			}
		}
		if err := sc.Err(); err != nil && !errors.Is(err, io.EOF) {
			readerErrMu.Lock()
			readerErr = err
			readerErrMu.Unlock()
		}
	}()

	call := func(callCtx context.Context, method string, params any, cancelSessionID string) (json.RawMessage, error) {
		idNum := nextID.Add(1)
		key := strconv.FormatInt(idNum, 10)
		pBytes, err := json.Marshal(params)
		if err != nil {
			return nil, fmt.Errorf("marshal %s params: %w", method, err)
		}
		ch := make(chan proto.Message, 1)
		pendingMu.Lock()
		pending[key] = ch
		pendingMu.Unlock()

		cleanupPending := func() {
			pendingMu.Lock()
			delete(pending, key)
			pendingMu.Unlock()
		}

		reqMsg := &proto.Message{
			JSONRPC: "2.0",
			ID:      json.RawMessage(key),
			Method:  method,
			Params:  pBytes,
		}
		if err := writeMsg(reqMsg); err != nil {
			cleanupPending()
			return nil, fmt.Errorf("acp write %s: %w: %v", method, provider.ErrTransport, err)
		}

		select {
		case resp := <-ch:
			if resp.Error != nil {
				return nil, fmt.Errorf("acp %s error (%d): %w: %s", method, resp.Error.Code, provider.ErrWorkerFailed, resp.Error.Message)
			}
			return resp.Result, nil
		case <-readerDone:
			cleanupPending()
			// Drain in case response arrived concurrently with EOF.
			select {
			case resp := <-ch:
				if resp.Error != nil {
					return nil, fmt.Errorf("acp %s error (%d): %w: %s", method, resp.Error.Code, provider.ErrWorkerFailed, resp.Error.Message)
				}
				return resp.Result, nil
			default:
			}
			readerErrMu.Lock()
			rerr := readerErr
			readerErrMu.Unlock()
			if rerr != nil {
				return nil, fmt.Errorf("acp read %s: %w: %v", method, provider.ErrTransport, rerr)
			}
			return nil, fmt.Errorf("acp %s: unexpected EOF before response: %w", method, provider.ErrTransport)
		case <-callCtx.Done():
			cleanupPending()
			if cancelSessionID != "" {
				cancelParams, _ := json.Marshal(map[string]string{"sessionId": cancelSessionID})
				_ = writeMsg(&proto.Message{
					JSONRPC: "2.0",
					Method:  "session/cancel",
					Params:  cancelParams,
				})
			}
			if errors.Is(callCtx.Err(), context.DeadlineExceeded) {
				return nil, fmt.Errorf("acp %s timed out: %w", method, provider.ErrTimeout)
			}
			return nil, callCtx.Err()
		}
	}

	// Step 1: initialize.
	if _, err := call(ctx, "initialize", map[string]any{
		"protocolVersion": proto.ProtocolVersion,
		"clientCapabilities": map[string]any{
			"fs": map[string]any{
				"readTextFile":  false,
				"writeTextFile": false,
			},
			"terminal": false,
		},
		"clientInfo": map[string]any{
			"name":    c.name,
			"title":   "uta — AI Director & Multi-Agent Coordinator",
			"version": c.version,
		},
	}, ""); err != nil {
		return TurnResult{RawOutput: snapshotRaw()}, err
	}

	// Step 2: session/load (resume) or session/new (fresh).
	cwd := strings.TrimSpace(req.Workdir)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	var sessionID string
	if strings.TrimSpace(req.PriorSessionID) != "" {
		loadParams := map[string]any{
			"sessionId":  req.PriorSessionID,
			"cwd":        cwd,
			"mcpServers": []any{},
		}
		loadResRaw, err := call(ctx, "session/load", loadParams, "")
		if err != nil {
			return TurnResult{RawOutput: snapshotRaw()}, err
		}
		var loadRes struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(loadResRaw, &loadRes)
		sessionID = firstNonEmpty(loadRes.SessionID, req.PriorSessionID)
		if strings.TrimSpace(req.Mode) != "" {
			_, _ = call(ctx, "session/set_mode", map[string]any{
				"sessionId": sessionID,
				"modeId":    req.Mode,
			}, "")
		}
	} else {
		newParams := map[string]any{
			"cwd":        cwd,
			"mcpServers": []any{},
		}
		if strings.TrimSpace(req.Mode) != "" {
			newParams["mode"] = req.Mode
		}
		newResRaw, err := call(ctx, "session/new", newParams, "")
		if err != nil {
			return TurnResult{RawOutput: snapshotRaw()}, err
		}
		var newRes struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(newResRaw, &newRes); err != nil || strings.TrimSpace(newRes.SessionID) == "" {
			return TurnResult{RawOutput: snapshotRaw()}, fmt.Errorf("acp session/new returned empty sessionId: %w", provider.ErrTransport)
		}
		sessionID = newRes.SessionID
	}

	sidPayload, _ := json.Marshal(map[string]string{"session_id": sessionID})
	emitter.emit(provider.EventSessionID, sidPayload)

	// Step 3: session/prompt.
	promptResRaw, err := call(ctx, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt": []map[string]any{
			{"type": "text", "text": req.Prompt},
		},
	}, sessionID)

	permWG.Wait()

	gateErrMu.Lock()
	gerr := gateErr
	gateErrMu.Unlock()

	var promptRes struct {
		StopReason string `json:"stopReason"`
		Text       string `json:"text,omitempty"`
	}
	if len(promptResRaw) > 0 {
		_ = json.Unmarshal(promptResRaw, &promptRes)
	}

	assembled := strings.TrimSpace(snapshotText())
	if assembled == "" && strings.TrimSpace(promptRes.Text) != "" {
		assembled = strings.TrimSpace(promptRes.Text)
	}

	res := TurnResult{
		SessionID:  sessionID,
		FinalText:  assembled,
		StopReason: promptRes.StopReason,
		RawOutput:  snapshotRaw(),
	}
	if err != nil {
		return res, err
	}
	if gerr != nil {
		return res, fmt.Errorf("acp tool gate: %w", gerr)
	}
	return res, nil
}

func handleSessionUpdate(paramsRaw json.RawMessage, emitter *turnEmitter) string {
	if len(paramsRaw) == 0 {
		return ""
	}
	var wrapper struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	}
	updateRaw := paramsRaw
	if json.Unmarshal(paramsRaw, &wrapper) == nil && len(wrapper.Update) > 0 {
		updateRaw = wrapper.Update
	}

	var u struct {
		SessionUpdate string          `json:"sessionUpdate"`
		Content       json.RawMessage `json:"content,omitempty"`
		Text          string          `json:"text,omitempty"`
		ToolCallID    string          `json:"toolCallId,omitempty"`
		Title         string          `json:"title,omitempty"`
		Name          string          `json:"name,omitempty"`
		Tool          string          `json:"tool,omitempty"`
		Kind          string          `json:"kind,omitempty"`
		Status        string          `json:"status,omitempty"`
		RawInput      json.RawMessage `json:"rawInput,omitempty"`
		Input         json.RawMessage `json:"input,omitempty"`
		Arguments     json.RawMessage `json:"arguments,omitempty"`
		RawOutput     json.RawMessage `json:"rawOutput,omitempty"`
	}
	if err := json.Unmarshal(updateRaw, &u); err != nil {
		return ""
	}

	switch u.SessionUpdate {
	case "agent_message_chunk", "message_chunk":
		chunk := extractUpdateText(u.Content, u.Text)
		if chunk != "" {
			pl, _ := json.Marshal(map[string]string{"text": chunk})
			emitter.emit(provider.EventAssistantText, pl)
		}
		return chunk

	case "tool_call":
		toolName, inputJSON, _ := normalizeACPToolCall(u.Name, u.Tool, u.Title, u.Kind, firstRaw(u.RawInput, u.Input, u.Arguments))
		pl, _ := json.Marshal(map[string]any{
			"name":         toolName,
			"tool_call_id": u.ToolCallID,
			"status":       u.Status,
			"input":        inputJSON,
		})
		emitter.emit(provider.EventToolCall, pl)

	case "tool_call_update":
		if u.Status == "completed" || u.Status == "failed" || len(u.RawOutput) > 0 || len(u.Content) > 0 {
			out := firstRaw(u.RawOutput, u.Content)
			pl, _ := json.Marshal(map[string]any{
				"tool_call_id": u.ToolCallID,
				"status":       u.Status,
				"content":      out,
			})
			emitter.emit(provider.EventToolResult, pl)
		}
	}
	return ""
}

func extractUpdateText(contentRaw json.RawMessage, fallbackText string) string {
	if len(contentRaw) > 0 {
		var single proto.ContentBlock
		if json.Unmarshal(contentRaw, &single) == nil && (single.Type == "text" || single.Type == "") && single.Text != "" {
			return single.Text
		}
		var blocks []proto.ContentBlock
		if json.Unmarshal(contentRaw, &blocks) == nil && len(blocks) > 0 {
			var sb strings.Builder
			for _, b := range blocks {
				if b.Text != "" {
					sb.WriteString(b.Text)
				}
			}
			if sb.Len() > 0 {
				return sb.String()
			}
		}
		var plain string
		if json.Unmarshal(contentRaw, &plain) == nil && plain != "" {
			return plain
		}
	}
	return fallbackText
}

func evaluatePermissionRequest(
	ctx context.Context,
	id, paramsRaw json.RawMessage,
	req TurnRequest,
	emitter *turnEmitter,
) (*proto.Message, error) {
	var p struct {
		SessionID string `json:"sessionId"`
		ToolCall  struct {
			ToolCallID string          `json:"toolCallId"`
			Title      string          `json:"title"`
			Name       string          `json:"name"`
			Tool       string          `json:"tool"`
			Kind       string          `json:"kind"`
			RawInput   json.RawMessage `json:"rawInput"`
			Input      json.RawMessage `json:"input"`
			Arguments  json.RawMessage `json:"arguments"`
		} `json:"toolCall"`
		// Flat fallback fields for minimal agents/mocks.
		Tool      string                   `json:"tool"`
		Name      string                   `json:"name"`
		Title     string                   `json:"title"`
		Kind      string                   `json:"kind"`
		Input     json.RawMessage          `json:"input"`
		Arguments json.RawMessage          `json:"arguments"`
		Options   []proto.PermissionOption `json:"options"`
	}
	if len(paramsRaw) > 0 {
		_ = json.Unmarshal(paramsRaw, &p)
	}

	rawIn := firstRaw(p.ToolCall.RawInput, p.ToolCall.Input, p.ToolCall.Arguments, p.Input, p.Arguments)
	name := firstNonEmpty(p.ToolCall.Name, p.Name)
	tool := firstNonEmpty(p.ToolCall.Tool, p.Tool)
	title := firstNonEmpty(p.ToolCall.Title, p.Title)
	kind := firstNonEmpty(p.ToolCall.Kind, p.Kind)

	toolName, argsJSON, summary := normalizeACPToolCall(name, tool, title, kind, rawIn)
	allowOptionID := pickAllowOptionID(p.Options)

	denyReply := func(reason, source string) *proto.Message {
		pl, _ := json.Marshal(map[string]any{
			"tool":      toolName,
			"arguments": string(argsJSON),
			"summary":   summary,
			"reason":    reason,
			"source":    source,
		})
		emitter.emit(provider.EventToolDenied, pl)
		return proto.OKResponse(id, map[string]any{
			"outcome": map[string]any{
				"outcome": "cancelled",
			},
		})
	}
	allowReply := func() *proto.Message {
		return proto.OKResponse(id, map[string]any{
			"outcome": map[string]any{
				"outcome":  "selected",
				"optionId": allowOptionID,
			},
		})
	}

	// 1. Explicit DeniedTools always win pre-execution.
	if len(req.DeniedTools) > 0 {
		if dec, pat := capability.NewGate(nil, req.DeniedTools).Inspect(toolName, argsJSON); dec == capability.Deny {
			return denyReply("denied by policy pattern "+pat, "policy"), nil
		}
	}

	// 2. Explicit AllowedTools allow-list (when present without "*" wildcard).
	if len(req.AllowedTools) > 0 && !containsWildcard(req.AllowedTools) {
		if dec, _ := capability.NewGate(req.AllowedTools, nil).Inspect(toolName, argsJSON); dec == capability.Deny {
			return denyReply("tool not permitted by AllowedTools", "policy"), nil
		}
	}

	// 3. Delegate to RunOptions.ToolGate (.uta/permissions.yaml + hooks + prompts).
	if req.ToolGate != nil {
		decision, err := req.ToolGate.Check(ctx, provider.ToolRequest{
			Tool:      toolName,
			Arguments: string(argsJSON),
			Summary:   summary,
			Workdir:   req.Workdir,
		})
		if err != nil {
			return denyReply(err.Error(), "gate_error"), err
		}
		if !decision.Allow {
			src := firstNonEmpty(decision.Source, "policy")
			reason := firstNonEmpty(decision.Reason, "denied by ToolGate")
			return denyReply(reason, src), nil
		}
		return allowReply(), nil
	}

	// 4. Fallback when ToolGate is nil: honor PreApproveTools / AllowedTools, or
	// allow read-only tools by default.
	if containsWildcard(req.PreApproveTools) || containsWildcard(req.AllowedTools) {
		return allowReply(), nil
	}
	if len(req.PreApproveTools) > 0 {
		if dec, _ := capability.NewGate(req.PreApproveTools, nil).Inspect(toolName, argsJSON); dec == capability.Allow {
			return allowReply(), nil
		}
		return denyReply("tool not in PreApproveTools", "default"), nil
	}
	if len(req.AllowedTools) > 0 {
		// Matched step 2 above.
		return allowReply(), nil
	}
	if isReadOnlyACPTool(toolName, kind) {
		return allowReply(), nil
	}
	return denyReply("mutating tool requires ToolGate or PreApproveTools", "default"), nil
}

func pickAllowOptionID(options []proto.PermissionOption) string {
	for _, opt := range options {
		k := strings.ToLower(strings.TrimSpace(opt.Kind))
		if k == "allow_once" && opt.OptionID != "" {
			return opt.OptionID
		}
	}
	for _, opt := range options {
		k := strings.ToLower(strings.TrimSpace(opt.Kind))
		if strings.HasPrefix(k, "allow") && opt.OptionID != "" {
			return opt.OptionID
		}
	}
	for _, opt := range options {
		lowID := strings.ToLower(opt.OptionID)
		lowName := strings.ToLower(opt.Name)
		if opt.OptionID != "" && (strings.Contains(lowID, "allow") || strings.Contains(lowID, "approve") ||
			strings.Contains(lowID, "proceed") || strings.Contains(lowID, "accept") ||
			strings.Contains(lowName, "allow") || strings.Contains(lowName, "approve")) {
			return opt.OptionID
		}
	}
	for _, opt := range options {
		k := strings.ToLower(strings.TrimSpace(opt.Kind))
		if opt.OptionID != "" && !strings.HasPrefix(k, "reject") && !strings.HasPrefix(k, "deny") {
			return opt.OptionID
		}
	}
	return "allow-once"
}

func normalizeACPToolCall(name, tool, title, kind string, rawIn json.RawMessage) (toolName string, argsJSON json.RawMessage, summary string) {
	toolName = strings.TrimSpace(firstNonEmpty(name, tool))
	if toolName == "" {
		trimmedTitle := strings.TrimSpace(title)
		if trimmedTitle != "" && !strings.ContainsAny(trimmedTitle, " \t\n") {
			toolName = trimmedTitle
		} else if mapped := toolNameFromACPKind(kind); mapped != "" {
			toolName = mapped
		} else if trimmedTitle != "" {
			toolName = trimmedTitle
		} else {
			toolName = "unknown_tool"
		}
	}

	argsJSON = normalizeRawInputJSON(rawIn, title)
	summary = extractToolSummary(argsJSON, title)
	return toolName, argsJSON, summary
}

func toolNameFromACPKind(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "execute":
		return "run_command"
	case "edit":
		return "edit_file"
	case "write", "delete", "move":
		return "write_file"
	case "read":
		return "read_file"
	case "search":
		return "search_files"
	case "fetch":
		return "tavily_extract"
	default:
		return ""
	}
}

func normalizeRawInputJSON(rawIn json.RawMessage, fallbackTitle string) json.RawMessage {
	trimmed := bytes.TrimSpace(rawIn)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		if strings.TrimSpace(fallbackTitle) != "" && strings.ContainsAny(fallbackTitle, " \t") {
			b, _ := json.Marshal(map[string]string{"title": fallbackTitle})
			return b
		}
		return json.RawMessage("{}")
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			inner := strings.TrimSpace(s)
			if json.Valid([]byte(inner)) && len(inner) > 0 && (inner[0] == '{' || inner[0] == '[') {
				return json.RawMessage(inner)
			}
			b, _ := json.Marshal(map[string]string{"input": s})
			return b
		}
	}
	if json.Valid(trimmed) {
		return trimmed
	}
	b, _ := json.Marshal(map[string]string{"input": string(trimmed)})
	return b
}

func extractToolSummary(argsJSON json.RawMessage, fallbackTitle string) string {
	var m map[string]any
	if json.Unmarshal(argsJSON, &m) == nil {
		for _, k := range []string{"command", "cmd", "path", "file_path", "filePath", "query", "pattern", "url", "input"} {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
	}
	return strings.TrimSpace(fallbackTitle)
}

func containsWildcard(list []string) bool {
	for _, s := range list {
		if strings.TrimSpace(s) == "*" {
			return true
		}
	}
	return false
}

func isReadOnlyACPTool(toolName, kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "read", "search", "think":
		return true
	}
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "read", "read_file", "list_dir", "ls", "search_files", "grep", "glob", "webfetch", "websearch", "tavily_search", "tavily_extract":
		return true
	}
	return false
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func firstRaw(candidates ...json.RawMessage) json.RawMessage {
	for _, c := range candidates {
		t := bytes.TrimSpace(c)
		if len(t) > 0 && !bytes.Equal(t, []byte("null")) {
			return t
		}
	}
	return nil
}
