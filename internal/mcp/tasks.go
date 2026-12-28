package mcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// TaskStatus enumerates MCP SEP-1686 (io.modelcontextprotocol/tasks) lifecycle
// states for task-augmented requests.
type TaskStatus string

const (
	TaskStatusWorking       TaskStatus = "working"
	TaskStatusInputRequired TaskStatus = "input_required"
	TaskStatusCompleted     TaskStatus = "completed"
	TaskStatusFailed        TaskStatus = "failed"
	TaskStatusCancelled     TaskStatus = "cancelled"
)

// IsTerminal reports whether st is a terminal SEP-1686 task status.
func (st TaskStatus) IsTerminal() bool {
	return st == TaskStatusCompleted || st == TaskStatusFailed || st == TaskStatusCancelled
}

// Defaults governing the MCP async task manager.
const (
	DefaultTaskTTL            = 5 * time.Minute
	MaxTaskTTL                = time.Hour
	DefaultMaxTasks           = 256
	DefaultTaskPollIntervalMs = int64(500)
	DefaultTasksPageSize      = 50

	// RelatedTaskMetaKey is the SEP-1686 _meta key associating a task's result
	// payload with its originating taskId.
	RelatedTaskMetaKey = "io.modelcontextprotocol/related-task"
)

// TaskMetadata is the optional params.task object on tools/call requesting
// asynchronous task-augmented execution per MCP SEP-1686.
type TaskMetadata struct {
	TTL *int64 `json:"ttl,omitempty"`
}

// Task is the SEP-1686 task descriptor returned in CreateTaskResult,
// tasks/get, tasks/list, and tasks/cancel.
type Task struct {
	TaskID        string     `json:"taskId"`
	Status        TaskStatus `json:"status"`
	StatusMessage string     `json:"statusMessage,omitempty"`
	CreatedAt     string     `json:"createdAt"`
	LastUpdatedAt string     `json:"lastUpdatedAt"`
	TTL           *int64     `json:"ttl"`
	PollInterval  int64      `json:"pollInterval,omitempty"`
}

// CreateTaskResult is returned immediately from tools/call when params.task is
// supplied.
type CreateTaskResult struct {
	Task Task `json:"task"`
}

// TasksListResult is returned by tasks/list.
type TasksListResult struct {
	Tasks      []Task `json:"tasks"`
	NextCursor string `json:"nextCursor,omitempty"`
}

// TaskManagerOptions configures task TTL, bounded capacity, polling hint, and
// clock injection for deterministic testing.
type TaskManagerOptions struct {
	DefaultTTL     time.Duration
	MaxTTL         time.Duration
	MaxTasks       int
	PollIntervalMs int64
	PageSize       int
	Now            func() time.Time
}

type taskIDCtxKey struct{}

func withTaskID(ctx context.Context, taskID string) context.Context {
	return context.WithValue(ctx, taskIDCtxKey{}, taskID)
}

// TaskIDFromContext returns the active SEP-1686 taskId when executing inside an
// asynchronous task-augmented tool handler, or "" for synchronous calls.
func TaskIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(taskIDCtxKey{}).(string)
	return id
}

type managedTask struct {
	task      Task
	toolName  string
	createdAt time.Time
	expiresAt time.Time

	cancel   context.CancelFunc
	ttlTimer *time.Timer
	done     bool
	doneCh   chan struct{}

	result *ToolResult
	rpcErr *RPCError
}

type taskManager struct {
	mu             sync.Mutex
	defaultTTL     time.Duration
	maxTTL         time.Duration
	maxTasks       int
	pollIntervalMs int64
	pageSize       int
	now            func() time.Time
	customClock    bool

	order []string
	tasks map[string]*managedTask
}

func newTaskManager(opts TaskManagerOptions) *taskManager {
	defTTL := opts.DefaultTTL
	if defTTL <= 0 {
		defTTL = DefaultTaskTTL
	}
	maxTTL := opts.MaxTTL
	if maxTTL <= 0 {
		maxTTL = MaxTaskTTL
	}
	if defTTL > maxTTL {
		defTTL = maxTTL
	}
	maxTasks := opts.MaxTasks
	if maxTasks <= 0 {
		maxTasks = DefaultMaxTasks
	}
	pollMs := opts.PollIntervalMs
	if pollMs <= 0 {
		pollMs = DefaultTaskPollIntervalMs
	}
	pageSize := opts.PageSize
	if pageSize <= 0 {
		pageSize = DefaultTasksPageSize
	}
	nowFn := opts.Now
	customClock := nowFn != nil
	if nowFn == nil {
		nowFn = time.Now
	}
	return &taskManager{
		defaultTTL:     defTTL,
		maxTTL:         maxTTL,
		maxTasks:       maxTasks,
		pollIntervalMs: pollMs,
		pageSize:       pageSize,
		now:            nowFn,
		customClock:    customClock,
		tasks:          make(map[string]*managedTask),
	}
}

func randomTaskID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("task-%d", time.Now().UnixNano())
	}
	return "task-" + hex.EncodeToString(b[:])
}

func cloneTask(t Task) Task {
	out := t
	if t.TTL != nil {
		v := *t.TTL
		out.TTL = &v
	}
	return out
}

func cloneToolResult(r *ToolResult) ToolResult {
	if r == nil {
		return ToolResult{}
	}
	out := ToolResult{
		IsError: r.IsError,
	}
	if len(r.Content) > 0 {
		out.Content = append([]Content(nil), r.Content...)
	}
	if len(r.Meta) > 0 {
		out.Meta = make(map[string]any, len(r.Meta))
		for k, v := range r.Meta {
			out.Meta[k] = v
		}
	}
	return out
}

func (m *taskManager) resolveTTL(requestedMs *int64) (time.Duration, error) {
	if requestedMs == nil {
		return m.defaultTTL, nil
	}
	if *requestedMs < 0 {
		return 0, errors.New("task ttl must be non-negative")
	}
	if *requestedMs == 0 {
		return m.defaultTTL, nil
	}
	d := time.Duration(*requestedMs) * time.Millisecond
	if d > m.maxTTL {
		d = m.maxTTL
	}
	return d, nil
}

func (m *taskManager) evictExpiredLocked(now time.Time) []context.CancelFunc {
	var cancels []context.CancelFunc
	kept := m.order[:0]
	for _, id := range m.order {
		e, ok := m.tasks[id]
		if !ok || e == nil {
			continue
		}
		if !e.expiresAt.IsZero() && !now.Before(e.expiresAt) {
			delete(m.tasks, id)
			if e.ttlTimer != nil {
				e.ttlTimer.Stop()
				e.ttlTimer = nil
			}
			if !e.done {
				e.done = true
				e.task.Status = TaskStatusCancelled
				e.task.StatusMessage = "task expired"
				e.task.LastUpdatedAt = now.UTC().Format(time.RFC3339Nano)
				e.rpcErr = &RPCError{Code: CodeInvalidParams, Message: "task expired: " + id}
				if e.cancel != nil {
					cancels = append(cancels, e.cancel)
					e.cancel = nil
				}
				close(e.doneCh)
			}
			continue
		}
		kept = append(kept, id)
	}
	m.order = kept
	return cancels
}

func (m *taskManager) evictForCapacityLocked(now time.Time) []context.CancelFunc {
	var cancels []context.CancelFunc
	for len(m.tasks) >= m.maxTasks && len(m.order) > 0 {
		evictIdx := -1
		for i, candID := range m.order {
			if e, ok := m.tasks[candID]; ok && e != nil && e.done {
				evictIdx = i
				break
			}
		}
		if evictIdx < 0 {
			evictIdx = 0
		}
		evictID := m.order[evictIdx]
		m.order = append(m.order[:evictIdx], m.order[evictIdx+1:]...)
		if e, ok := m.tasks[evictID]; ok && e != nil {
			delete(m.tasks, evictID)
			if e.ttlTimer != nil {
				e.ttlTimer.Stop()
				e.ttlTimer = nil
			}
			if !e.done {
				e.done = true
				e.task.Status = TaskStatusCancelled
				e.task.StatusMessage = "evicted due to task capacity limit"
				e.task.LastUpdatedAt = now.UTC().Format(time.RFC3339Nano)
				e.rpcErr = &RPCError{Code: CodeToolError, Message: "task evicted: " + evictID}
				if e.cancel != nil {
					cancels = append(cancels, e.cancel)
					e.cancel = nil
				}
				close(e.doneCh)
			}
		}
	}
	return cancels
}

func (m *taskManager) create(toolName string, ttl time.Duration, cancel context.CancelFunc) (*managedTask, Task) {
	m.mu.Lock()
	now := m.now().UTC()
	cancels := m.evictExpiredLocked(now)
	cancels = append(cancels, m.evictForCapacityLocked(now)...)

	id := randomTaskID()
	for _, exists := m.tasks[id]; exists; _, exists = m.tasks[id] {
		id = randomTaskID()
	}

	ts := now.Format(time.RFC3339Nano)
	ttlMs := ttl.Milliseconds()
	task := Task{
		TaskID:        id,
		Status:        TaskStatusWorking,
		CreatedAt:     ts,
		LastUpdatedAt: ts,
		TTL:           &ttlMs,
		PollInterval:  m.pollIntervalMs,
	}
	entry := &managedTask{
		task:      task,
		toolName:  toolName,
		createdAt: now,
		expiresAt: now.Add(ttl),
		cancel:    cancel,
		doneCh:    make(chan struct{}),
	}
	if !m.customClock && ttl > 0 {
		entry.ttlTimer = time.AfterFunc(ttl, func() {
			m.expireTask(id)
		})
	}
	m.tasks[id] = entry
	m.order = append(m.order, id)
	snap := cloneTask(task)
	m.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
	return entry, snap
}

func (m *taskManager) expireTask(id string) {
	m.mu.Lock()
	cancels := m.evictExpiredLocked(m.now().UTC())
	m.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

func (m *taskManager) setStatus(taskID string, status TaskStatus, message string) bool {
	if status.IsTerminal() {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.tasks[taskID]
	if !ok || e == nil || e.done {
		return false
	}
	e.task.Status = status
	e.task.StatusMessage = message
	e.task.LastUpdatedAt = m.now().UTC().Format(time.RFC3339Nano)
	return true
}

func (m *taskManager) complete(entry *managedTask, res ToolResult) {
	m.mu.Lock()
	if entry.done {
		m.mu.Unlock()
		return
	}
	now := m.now().UTC()
	entry.done = true
	entry.cancel = nil
	if entry.ttlTimer != nil {
		entry.ttlTimer.Stop()
		entry.ttlTimer = nil
	}
	if res.Meta == nil {
		res.Meta = map[string]any{}
	} else {
		metaCopy := make(map[string]any, len(res.Meta)+1)
		for k, v := range res.Meta {
			metaCopy[k] = v
		}
		res.Meta = metaCopy
	}
	res.Meta[RelatedTaskMetaKey] = map[string]string{"taskId": entry.task.TaskID}

	if res.IsError {
		entry.task.Status = TaskStatusFailed
		for _, c := range res.Content {
			if strings.TrimSpace(c.Text) != "" {
				entry.task.StatusMessage = c.Text
				break
			}
		}
	} else {
		entry.task.Status = TaskStatusCompleted
		entry.task.StatusMessage = ""
	}
	entry.task.LastUpdatedAt = now.Format(time.RFC3339Nano)
	resCopy := cloneToolResult(&res)
	entry.result = &resCopy
	close(entry.doneCh)
	m.mu.Unlock()
}

func (m *taskManager) failRPC(entry *managedTask, code int, message string) {
	m.mu.Lock()
	if entry.done {
		m.mu.Unlock()
		return
	}
	now := m.now().UTC()
	entry.done = true
	entry.cancel = nil
	if entry.ttlTimer != nil {
		entry.ttlTimer.Stop()
		entry.ttlTimer = nil
	}
	entry.task.Status = TaskStatusFailed
	entry.task.StatusMessage = message
	entry.task.LastUpdatedAt = now.Format(time.RFC3339Nano)
	entry.rpcErr = &RPCError{Code: code, Message: message}
	close(entry.doneCh)
	m.mu.Unlock()
}

func (m *taskManager) get(taskID string) (Task, bool) {
	m.mu.Lock()
	cancels := m.evictExpiredLocked(m.now().UTC())
	e, ok := m.tasks[taskID]
	var snap Task
	if ok && e != nil {
		snap = cloneTask(e.task)
	}
	m.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
	return snap, ok && e != nil
}

func (m *taskManager) lookupEntry(taskID string) (*managedTask, bool) {
	m.mu.Lock()
	cancels := m.evictExpiredLocked(m.now().UTC())
	e, ok := m.tasks[taskID]
	m.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
	return e, ok && e != nil
}

func (m *taskManager) list(cursor string) (TasksListResult, error) {
	offset := 0
	if trimmed := strings.TrimSpace(cursor); trimmed != "" {
		n, err := strconv.Atoi(trimmed)
		if err != nil || n < 0 {
			return TasksListResult{}, fmt.Errorf("invalid cursor %q", cursor)
		}
		offset = n
	}

	m.mu.Lock()
	cancels := m.evictExpiredLocked(m.now().UTC())
	all := make([]Task, 0, len(m.order))
	for _, id := range m.order {
		if e, ok := m.tasks[id]; ok && e != nil {
			all = append(all, cloneTask(e.task))
		}
	}
	pageSize := m.pageSize
	m.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}

	if offset >= len(all) {
		return TasksListResult{Tasks: []Task{}}, nil
	}
	end := offset + pageSize
	nextCursor := ""
	if end < len(all) {
		nextCursor = strconv.Itoa(end)
	} else {
		end = len(all)
	}
	page := make([]Task, end-offset)
	copy(page, all[offset:end])
	return TasksListResult{
		Tasks:      page,
		NextCursor: nextCursor,
	}, nil
}

func (m *taskManager) cancelTask(taskID string) (Task, *RPCError) {
	m.mu.Lock()
	now := m.now().UTC()
	cancels := m.evictExpiredLocked(now)
	e, ok := m.tasks[taskID]
	if !ok || e == nil {
		m.mu.Unlock()
		for _, fn := range cancels {
			fn()
		}
		return Task{}, &RPCError{Code: CodeInvalidParams, Message: "unknown or expired task: " + taskID}
	}
	if e.done || e.task.Status.IsTerminal() {
		status := e.task.Status
		m.mu.Unlock()
		for _, fn := range cancels {
			fn()
		}
		return Task{}, &RPCError{
			Code:    CodeInvalidParams,
			Message: fmt.Sprintf("cannot cancel task %s in terminal status %q", taskID, status),
		}
	}
	e.done = true
	if e.ttlTimer != nil {
		e.ttlTimer.Stop()
		e.ttlTimer = nil
	}
	if e.cancel != nil {
		cancels = append(cancels, e.cancel)
		e.cancel = nil
	}
	e.task.Status = TaskStatusCancelled
	e.task.StatusMessage = "Cancelled by client"
	e.task.LastUpdatedAt = now.Format(time.RFC3339Nano)
	snap := cloneTask(e.task)
	close(e.doneCh)
	m.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
	return snap, nil
}

func (m *taskManager) cancelAll() {
	m.mu.Lock()
	now := m.now().UTC()
	var cancels []context.CancelFunc
	for _, e := range m.tasks {
		if e == nil {
			continue
		}
		if e.ttlTimer != nil {
			e.ttlTimer.Stop()
			e.ttlTimer = nil
		}
		if !e.done {
			e.done = true
			e.task.Status = TaskStatusCancelled
			e.task.StatusMessage = "Server shutting down"
			e.task.LastUpdatedAt = now.Format(time.RFC3339Nano)
			if e.cancel != nil {
				cancels = append(cancels, e.cancel)
				e.cancel = nil
			}
			close(e.doneCh)
		}
	}
	m.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

func (m *taskManager) count() int {
	m.mu.Lock()
	cancels := m.evictExpiredLocked(m.now().UTC())
	n := len(m.tasks)
	m.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
	return n
}

func (s *Server) taskMgr() *taskManager {
	s.tasksMu.Lock()
	defer s.tasksMu.Unlock()
	if s.tasks == nil {
		s.tasks = newTaskManager(TaskManagerOptions{})
	}
	return s.tasks
}

// ConfigureTasks replaces the server's SEP-1686 task manager configuration.
// Call before serving requests (or in tests) to customize TTL, cap, poll
// interval, or clock.
func (s *Server) ConfigureTasks(opts TaskManagerOptions) {
	s.tasksMu.Lock()
	prev := s.tasks
	s.tasks = newTaskManager(opts)
	s.tasksMu.Unlock()
	if prev != nil {
		prev.cancelAll()
	}
}

// SetTaskStatus updates the non-terminal status (working or input_required)
// and optional statusMessage for the async MCP task associated with ctx.
func (s *Server) SetTaskStatus(ctx context.Context, status TaskStatus, message string) bool {
	taskID := TaskIDFromContext(ctx)
	if taskID == "" {
		return false
	}
	return s.taskMgr().setStatus(taskID, status, message)
}

// CancelAllTasks cancels all currently active SEP-1686 tasks on this server.
func (s *Server) CancelAllTasks() {
	s.taskMgr().cancelAll()
}

// TaskCount returns the number of non-expired tasks tracked by the server.
func (s *Server) TaskCount() int {
	return s.taskMgr().count()
}

func (s *Server) startToolTask(ctx context.Context, id json.RawMessage, toolName string, handler Handler, args, taskRaw json.RawMessage) *Message {
	if !bytes.HasPrefix(taskRaw, []byte("{")) {
		return errorResponse(id, CodeInvalidParams, "tools/call: params.task must be an object")
	}
	var meta TaskMetadata
	if err := json.Unmarshal(taskRaw, &meta); err != nil {
		return errorResponse(id, CodeInvalidParams, "tools/call: invalid params.task: "+err.Error())
	}

	mgr := s.taskMgr()
	ttl, err := mgr.resolveTTL(meta.TTL)
	if err != nil {
		return errorResponse(id, CodeInvalidParams, "tools/call: "+err.Error())
	}

	// Detach from the HTTP/request context so the task outlives the POST that
	// created it, while preserving the mcpSession for outbound notifications or
	// elicitation on persistent SSE/stdio streams.
	baseCtx := context.Background()
	if sess := s.sessionFromContext(ctx); sess != nil {
		baseCtx = withSession(baseCtx, sess)
	}
	taskCtx, cancel := context.WithCancel(baseCtx)
	entry, snap := mgr.create(toolName, ttl, cancel)
	taskCtx = withTaskID(taskCtx, snap.TaskID)

	argsCopy := append(json.RawMessage(nil), args...)
	go func() {
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				mgr.failRPC(entry, CodeInternalError, fmt.Sprintf("tool panicked: %v", r))
			}
		}()
		res := handler(taskCtx, argsCopy)
		mgr.complete(entry, res)
	}()

	b, err := json.Marshal(CreateTaskResult{Task: snap})
	if err != nil {
		return errorResponse(id, CodeInternalError, "marshal create task result: "+err.Error())
	}
	return &Message{JSONRPC: "2.0", ID: id, Result: b}
}

type taskIDParams struct {
	TaskID string `json:"taskId"`
}

func parseTaskIDParams(method string, raw json.RawMessage) (string, *RPCError) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", &RPCError{Code: CodeInvalidParams, Message: method + ": params.taskId is required"}
	}
	var p taskIDParams
	if err := json.Unmarshal(trimmed, &p); err != nil {
		return "", &RPCError{Code: CodeInvalidParams, Message: method + ": " + err.Error()}
	}
	id := strings.TrimSpace(p.TaskID)
	if id == "" {
		return "", &RPCError{Code: CodeInvalidParams, Message: method + ": taskId is required"}
	}
	return id, nil
}

func (s *Server) tasksGetResponse(id, paramsRaw json.RawMessage) *Message {
	taskID, rpcErr := parseTaskIDParams("tasks/get", paramsRaw)
	if rpcErr != nil {
		return errorResponse(id, rpcErr.Code, rpcErr.Message)
	}
	task, ok := s.taskMgr().get(taskID)
	if !ok {
		return errorResponse(id, CodeInvalidParams, "unknown or expired task: "+taskID)
	}
	b, err := json.Marshal(task)
	if err != nil {
		return errorResponse(id, CodeInternalError, "marshal task: "+err.Error())
	}
	return &Message{JSONRPC: "2.0", ID: id, Result: b}
}

func (s *Server) tasksResultResponse(ctx context.Context, id, paramsRaw json.RawMessage) *Message {
	taskID, rpcErr := parseTaskIDParams("tasks/result", paramsRaw)
	if rpcErr != nil {
		return errorResponse(id, rpcErr.Code, rpcErr.Message)
	}
	mgr := s.taskMgr()
	entry, ok := mgr.lookupEntry(taskID)
	if !ok {
		return errorResponse(id, CodeInvalidParams, "unknown or expired task: "+taskID)
	}

	select {
	case <-entry.doneCh:
	case <-ctx.Done():
		return errorResponse(id, CodeInternalError, "request cancelled while waiting for task result: "+ctx.Err().Error())
	}

	mgr.mu.Lock()
	errObj := entry.rpcErr
	status := entry.task.Status
	var resCopy *ToolResult
	if entry.result != nil {
		c := cloneToolResult(entry.result)
		resCopy = &c
	}
	mgr.mu.Unlock()

	if errObj != nil {
		return errorResponse(id, errObj.Code, errObj.Message)
	}
	if status == TaskStatusCancelled {
		return errorResponse(id, CodeToolError, "task cancelled: "+taskID)
	}
	if resCopy == nil {
		return errorResponse(id, CodeInternalError, "task completed without result: "+taskID)
	}
	b, err := json.Marshal(resCopy)
	if err != nil {
		return errorResponse(id, CodeInternalError, "marshal task result: "+err.Error())
	}
	return &Message{JSONRPC: "2.0", ID: id, Result: b}
}

func (s *Server) tasksListResponse(id, paramsRaw json.RawMessage) *Message {
	var p struct {
		Cursor string `json:"cursor,omitempty"`
	}
	if trimmed := bytes.TrimSpace(paramsRaw); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if err := json.Unmarshal(trimmed, &p); err != nil {
			return errorResponse(id, CodeInvalidParams, "tasks/list: "+err.Error())
		}
	}
	res, err := s.taskMgr().list(p.Cursor)
	if err != nil {
		return errorResponse(id, CodeInvalidParams, "tasks/list: "+err.Error())
	}
	b, err := json.Marshal(res)
	if err != nil {
		return errorResponse(id, CodeInternalError, "marshal tasks list: "+err.Error())
	}
	return &Message{JSONRPC: "2.0", ID: id, Result: b}
}

func (s *Server) tasksCancelResponse(id, paramsRaw json.RawMessage) *Message {
	taskID, rpcErr := parseTaskIDParams("tasks/cancel", paramsRaw)
	if rpcErr != nil {
		return errorResponse(id, rpcErr.Code, rpcErr.Message)
	}
	task, cancelErr := s.taskMgr().cancelTask(taskID)
	if cancelErr != nil {
		return errorResponse(id, cancelErr.Code, cancelErr.Message)
	}
	b, err := json.Marshal(task)
	if err != nil {
		return errorResponse(id, CodeInternalError, "marshal cancelled task: "+err.Error())
	}
	return &Message{JSONRPC: "2.0", ID: id, Result: b}
}

// ---------------------------------------------------------------------------
// Client SEP-1686 helpers

// CallToolTask invokes tools/call with params.task to start an asynchronous
// SEP-1686 task and returns the initial CreateTaskResult immediately.
func (c *Client) CallToolTask(ctx context.Context, name string, args json.RawMessage, meta *TaskMetadata) (CreateTaskResult, error) {
	if strings.TrimSpace(name) == "" {
		return CreateTaskResult{}, errors.New("mcp tools/call: name is empty")
	}
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	taskObj := TaskMetadata{}
	if meta != nil {
		taskObj = *meta
	}
	params := map[string]any{
		"name":      name,
		"arguments": args,
		"task":      taskObj,
	}
	resp, err := c.call(ctx, "tools/call", params)
	if err != nil {
		return CreateTaskResult{}, err
	}
	if resp.Error != nil {
		return CreateTaskResult{}, fmt.Errorf("mcp tools/call(task) %s: %s (code=%d)", name, resp.Error.Message, resp.Error.Code)
	}
	var out CreateTaskResult
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		return CreateTaskResult{}, fmt.Errorf("mcp create task result: %w", err)
	}
	return out, nil
}

// GetTask fetches the current state of an async task via tasks/get.
func (c *Client) GetTask(ctx context.Context, taskID string) (Task, error) {
	resp, err := c.call(ctx, "tasks/get", map[string]any{"taskId": taskID})
	if err != nil {
		return Task{}, err
	}
	if resp.Error != nil {
		return Task{}, fmt.Errorf("mcp tasks/get %s: %s (code=%d)", taskID, resp.Error.Message, resp.Error.Code)
	}
	var out Task
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		return Task{}, fmt.Errorf("mcp tasks/get result: %w", err)
	}
	return out, nil
}

// TaskResult blocks until the specified async task reaches a terminal state
// and returns its ToolResult via tasks/result.
func (c *Client) TaskResult(ctx context.Context, taskID string) (ToolResult, error) {
	resp, err := c.call(ctx, "tasks/result", map[string]any{"taskId": taskID})
	if err != nil {
		return ToolResult{}, err
	}
	if resp.Error != nil {
		return ToolResult{}, fmt.Errorf("mcp tasks/result %s: %s (code=%d)", taskID, resp.Error.Message, resp.Error.Code)
	}
	var out ToolResult
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		return ToolResult{}, fmt.Errorf("mcp tasks/result decode: %w", err)
	}
	return out, nil
}

// ListTasks queries active and recently completed tasks via tasks/list.
func (c *Client) ListTasks(ctx context.Context, cursor string) (TasksListResult, error) {
	params := map[string]any{}
	if cursor != "" {
		params["cursor"] = cursor
	}
	resp, err := c.call(ctx, "tasks/list", params)
	if err != nil {
		return TasksListResult{}, err
	}
	if resp.Error != nil {
		return TasksListResult{}, fmt.Errorf("mcp tasks/list: %s (code=%d)", resp.Error.Message, resp.Error.Code)
	}
	var out TasksListResult
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		return TasksListResult{}, fmt.Errorf("mcp tasks/list result: %w", err)
	}
	return out, nil
}

// CancelTask cancels an active async task via tasks/cancel.
func (c *Client) CancelTask(ctx context.Context, taskID string) (Task, error) {
	resp, err := c.call(ctx, "tasks/cancel", map[string]any{"taskId": taskID})
	if err != nil {
		return Task{}, err
	}
	if resp.Error != nil {
		return Task{}, fmt.Errorf("mcp tasks/cancel %s: %s (code=%d)", taskID, resp.Error.Message, resp.Error.Code)
	}
	var out Task
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		return Task{}, fmt.Errorf("mcp tasks/cancel result: %w", err)
	}
	return out, nil
}
