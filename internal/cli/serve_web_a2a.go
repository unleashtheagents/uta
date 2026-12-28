package cli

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
	"github.com/unleashtheagents/uta/internal/mcp"
	"github.com/unleashtheagents/uta/internal/redact"
)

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

func handleWebA2ARPC(w http.ResponseWriter, r *http.Request, app *App, hub *webNotifyHub, tasks *a2aTaskRegistry) {
	var once sync.Once
	var srv *mcp.Server
	handleWebA2ARPCWithMCP(w, r, app, hub, tasks, func() *mcp.Server {
		once.Do(func() { srv = newConfiguredMCPServer(app) })
		return srv
	})
}

func handleWebA2ARPCWithMCP(w http.ResponseWriter, r *http.Request, app *App, hub *webNotifyHub, tasks *a2aTaskRegistry, getMCP func() *mcp.Server) {
	if !isSameOriginLocalRequest(r) {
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
		handleA2AMessageSend(w, r, getMCP, hub, tasks, req.ID, req.Params)
	case "tasks/get":
		handleA2ATasksGet(w, app, tasks, req.ID, req.Params)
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

func handleA2AMessageSend(w http.ResponseWriter, r *http.Request, getMCP func() *mcp.Server, hub *webNotifyHub, tasks *a2aTaskRegistry, rpcID json.RawMessage, rawParams json.RawMessage) {
	spec, err := parseA2AMessageSendParams(rawParams)
	if err != nil {
		writeA2ARPCError(w, rpcID, a2aCodeInvalidParams, err.Error())
		return
	}

	srv := getMCP()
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
	if isMutating && !res.IsError && hub != nil {
		hub.notify()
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

func handleA2ATasksGet(w http.ResponseWriter, app *App, tasks *a2aTaskRegistry, rpcID json.RawMessage, rawParams json.RawMessage) {
	id, err := parseA2ATaskIDParam(rawParams)
	if err != nil {
		writeA2ARPCError(w, rpcID, a2aCodeInvalidParams, err.Error())
		return
	}

	if task, ok := tasks.get(id); ok {
		writeA2ARPCResult(w, rpcID, task)
		return
	}

	if app == nil || app.Store == nil {
		writeA2ARPCError(w, rpcID, a2aCodeTaskNotFound, "task not found: "+id)
		return
	}

	sess, err := app.Store.GetSession(id)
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
	if rep, rerr := verifyStoredSession(app.Store, sess.ID, ""); rerr == nil {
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
