package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func startStdioClientServer(t *testing.T, s *Server) *Client {
	t.Helper()
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())

	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = s.Serve(ctx, c2sR, s2cW)
		_ = s2cW.Close()
	}()

	client := NewClient(s2cR, c2sW)
	t.Cleanup(func() {
		s.CancelAllTasks()
		cancel()
		_ = client.Close()
		_ = c2sR.Close()
		select {
		case <-serveDone:
		case <-time.After(2 * time.Second):
			t.Errorf("mcp server Serve did not exit cleanly")
		}
	})

	if err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("client.Initialize: %v", err)
	}
	return client
}

func postMCPJSON(t *testing.T, url, sid, body string) (*http.Response, Message) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if sid != "" {
		req.Header.Set(SessionHeader, sid)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	var msg Message
	if err := json.NewDecoder(resp.Body).Decode(&msg); err != nil {
		t.Fatalf("decode JSON-RPC response (status %d): %v", resp.StatusCode, err)
	}
	return resp, msg
}

func TestToolAnnotations_BuiltInUTATools(t *testing.T) {
	s := NewServer("uta", "1.0.0")
	noop := func(context.Context, json.RawMessage) ToolResult { return TextResult("ok") }

	cases := []struct {
		name        string
		readOnly    bool
		destructive bool
		idempotent  bool
		openWorld   bool
	}{
		{"uta_providers_list", true, false, true, false},
		{"uta_sessions_list", true, false, true, false},
		{"uta_trajectory_get", true, false, true, false},
		{"uta_ideas_list", true, false, true, false},
		{"uta_ideas_show", true, false, true, false},
		{"uta_mission_check", true, false, true, false},
		{"uta_whiteboard_get", true, false, true, false},
		{"uta_whiteboard_list", true, false, true, false},
		{"uta_whiteboard_read", true, false, true, false},
		{"uta_improve_pick", true, false, true, false},
		{"uta_run", false, true, false, true},
		{"uta_mission_run", false, true, false, true},
		{"uta_audit", false, false, false, true},
		{"uta_ideas_add", false, false, false, false},
		{"uta_whiteboard_set", false, false, false, false},
		{"uta_whiteboard_write", false, false, false, false},
		{"uta_improve_run", false, true, false, true},
	}

	for _, tc := range cases {
		if err := s.RegisterTool(Tool{Name: tc.name, Description: "test " + tc.name}, noop); err != nil {
			t.Fatalf("RegisterTool(%s): %v", tc.name, err)
		}
	}

	resp := runOne(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if resp.Error != nil {
		t.Fatalf("tools/list error: %+v", resp.Error)
	}
	var body struct {
		Tools []Tool `json:"tools"`
	}
	if err := json.Unmarshal(resp.Result, &body); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	byName := map[string]Tool{}
	for _, tl := range body.Tools {
		byName[tl.Name] = tl
	}

	for _, tc := range cases {
		tl, ok := byName[tc.name]
		if !ok {
			t.Fatalf("tool %q missing from tools/list", tc.name)
		}
		if tl.Annotations == nil {
			t.Fatalf("tool %q missing ToolAnnotations", tc.name)
		}
		if tl.Annotations.Title == "" {
			t.Errorf("tool %q has empty annotations.title", tc.name)
		}
		if tl.Annotations.ReadOnlyHint == nil || *tl.Annotations.ReadOnlyHint != tc.readOnly {
			t.Errorf("tool %q readOnlyHint = %v, want %v", tc.name, tl.Annotations.ReadOnlyHint, tc.readOnly)
		}
		if tl.Annotations.DestructiveHint == nil || *tl.Annotations.DestructiveHint != tc.destructive {
			t.Errorf("tool %q destructiveHint = %v, want %v", tc.name, tl.Annotations.DestructiveHint, tc.destructive)
		}
		if tl.Annotations.IdempotentHint == nil || *tl.Annotations.IdempotentHint != tc.idempotent {
			t.Errorf("tool %q idempotentHint = %v, want %v", tc.name, tl.Annotations.IdempotentHint, tc.idempotent)
		}
		if tl.Annotations.OpenWorldHint == nil || *tl.Annotations.OpenWorldHint != tc.openWorld {
			t.Errorf("tool %q openWorldHint = %v, want %v", tc.name, tl.Annotations.OpenWorldHint, tc.openWorld)
		}
	}
}

func TestToolAnnotations_ExplicitOverrideAndIcons(t *testing.T) {
	s := NewServer("uta", "1.0.0")
	noop := func(context.Context, json.RawMessage) ToolResult { return TextResult("ok") }

	customAnn := &ToolAnnotations{
		Title:           "Custom Tool",
		ReadOnlyHint:    BoolPtr(false),
		DestructiveHint: BoolPtr(true),
		IdempotentHint:  BoolPtr(false),
		OpenWorldHint:   BoolPtr(true),
	}
	icons := []ToolIcon{
		{Src: "https://example.local/icon.svg", MimeType: "image/svg+xml", Sizes: []string{"32x32", "64x64"}},
	}
	if err := s.RegisterTool(Tool{
		Name:        "custom_deploy",
		Title:       "Deploy Release",
		Description: "Deploy build artifact",
		Annotations: customAnn,
		Icons:       icons,
	}, noop); err != nil {
		t.Fatalf("RegisterTool custom_deploy: %v", err)
	}
	// Mutating caller copies after registration must not affect stored metadata.
	*customAnn.ReadOnlyHint = true
	icons[0].Sizes[0] = "mutated"

	if err := s.RegisterTool(Tool{Name: "plain_custom", Description: "No hints"}, noop); err != nil {
		t.Fatalf("RegisterTool plain_custom: %v", err)
	}

	resp := runOne(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if resp.Error != nil {
		t.Fatalf("tools/list error: %+v", resp.Error)
	}
	// Verify omitempty on plain_custom raw JSON.
	var rawBody struct {
		Tools []map[string]any `json:"tools"`
	}
	if err := json.Unmarshal(resp.Result, &rawBody); err != nil {
		t.Fatalf("decode raw tools/list: %v", err)
	}
	for _, raw := range rawBody.Tools {
		if raw["name"] == "plain_custom" {
			if _, hasAnn := raw["annotations"]; hasAnn {
				t.Errorf("plain_custom should omit annotations when nil: %+v", raw)
			}
			if _, hasIcons := raw["icons"]; hasIcons {
				t.Errorf("plain_custom should omit icons when empty: %+v", raw)
			}
		}
	}

	var body struct {
		Tools []Tool `json:"tools"`
	}
	if err := json.Unmarshal(resp.Result, &body); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	if body.Tools[0].Name != "custom_deploy" {
		t.Fatalf("expected custom_deploy first, got %q", body.Tools[0].Name)
	}
	got := body.Tools[0]
	if got.Annotations == nil || got.Annotations.ReadOnlyHint == nil || *got.Annotations.ReadOnlyHint != false {
		t.Fatalf("annotations mutation leaked or missing: %+v", got.Annotations)
	}
	if len(got.Icons) != 1 || got.Icons[0].Src != "https://example.local/icon.svg" || got.Icons[0].MimeType != "image/svg+xml" || len(got.Icons[0].Sizes) != 2 || got.Icons[0].Sizes[0] != "32x32" {
		t.Fatalf("unexpected icons roundtrip: %+v", got.Icons)
	}
}

func TestTasks_InitializeAdvertisesCapability(t *testing.T) {
	s := NewServer("uta", "1.0.0")
	resp := runOne(t, s, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"c","version":"1"}}}`)
	if resp.Error != nil {
		t.Fatalf("initialize error: %+v", resp.Error)
	}
	var res initializeResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatalf("decode initialize result: %v", err)
	}
	tasksCap, ok := res.Capabilities["tasks"].(map[string]any)
	if !ok {
		t.Fatalf("capabilities.tasks missing or wrong type: %#v", res.Capabilities["tasks"])
	}
	if _, ok := tasksCap["list"]; !ok {
		t.Errorf("capabilities.tasks.list missing: %#v", tasksCap)
	}
	if _, ok := tasksCap["cancel"]; !ok {
		t.Errorf("capabilities.tasks.cancel missing: %#v", tasksCap)
	}
	reqs, ok := tasksCap["requests"].(map[string]any)
	if !ok {
		t.Fatalf("capabilities.tasks.requests missing: %#v", tasksCap)
	}
	toolsReq, ok := reqs["tools"].(map[string]any)
	if !ok {
		t.Fatalf("capabilities.tasks.requests.tools missing: %#v", reqs)
	}
	if _, ok := toolsReq["call"]; !ok {
		t.Errorf("capabilities.tasks.requests.tools.call missing: %#v", toolsReq)
	}
}

func TestTasks_StdioLifecycleCompleted(t *testing.T) {
	s := NewServer("uta", "1.0.0")
	s.ConfigureTasks(TaskManagerOptions{
		DefaultTTL:     2 * time.Minute,
		PollIntervalMs: 250,
	})

	started := make(chan string, 1)
	release := make(chan struct{})
	_ = s.RegisterTool(Tool{Name: "slow_echo"}, func(ctx context.Context, args json.RawMessage) ToolResult {
		started <- TaskIDFromContext(ctx)
		<-release
		return TextResult("echo:" + string(args))
	})

	client := startStdioClientServer(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ttlMs := int64(60000)
	created, err := client.CallToolTask(ctx, "slow_echo", json.RawMessage(`{"k":"v"}`), &TaskMetadata{TTL: &ttlMs})
	if err != nil {
		t.Fatalf("CallToolTask: %v", err)
	}
	task := created.Task
	if task.TaskID == "" || task.Status != TaskStatusWorking {
		t.Fatalf("unexpected created task: %+v", task)
	}
	if task.TTL == nil || *task.TTL != 60000 {
		t.Fatalf("task TTL = %v, want 60000", task.TTL)
	}
	if task.PollInterval != 250 {
		t.Fatalf("task pollInterval = %d, want 250", task.PollInterval)
	}
	if task.CreatedAt == "" || task.LastUpdatedAt == "" {
		t.Fatalf("missing timestamps: %+v", task)
	}

	select {
	case gotID := <-started:
		if gotID != task.TaskID {
			t.Fatalf("TaskIDFromContext = %q, want %q", gotID, task.TaskID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("background task handler did not start")
	}

	// tasks/get while working
	workingSnap, err := client.GetTask(ctx, task.TaskID)
	if err != nil {
		t.Fatalf("GetTask while working: %v", err)
	}
	if workingSnap.Status != TaskStatusWorking {
		t.Fatalf("status while working = %q, want working", workingSnap.Status)
	}

	// Start blocking tasks/result in parallel, then release handler.
	resCh := make(chan ToolResult, 1)
	errCh := make(chan error, 1)
	go func() {
		tr, rerr := client.TaskResult(ctx, task.TaskID)
		if rerr != nil {
			errCh <- rerr
			return
		}
		resCh <- tr
	}()

	close(release)

	var tr ToolResult
	select {
	case tr = <-resCh:
	case rerr := <-errCh:
		t.Fatalf("TaskResult error: %v", rerr)
	case <-time.After(2 * time.Second):
		t.Fatal("TaskResult timed out")
	}

	if tr.IsError || len(tr.Content) != 1 || tr.Content[0].Text != `echo:{"k":"v"}` {
		t.Fatalf("unexpected ToolResult: %+v", tr)
	}
	rel, ok := tr.Meta[RelatedTaskMetaKey].(map[string]any)
	if !ok || rel["taskId"] != task.TaskID {
		t.Fatalf("missing related-task _meta: %#v", tr.Meta)
	}

	// tasks/get after completion
	doneSnap, err := client.GetTask(ctx, task.TaskID)
	if err != nil {
		t.Fatalf("GetTask after completion: %v", err)
	}
	if doneSnap.Status != TaskStatusCompleted {
		t.Fatalf("final status = %q, want completed", doneSnap.Status)
	}

	// Cancelling a completed task must fail per SEP-1686.
	if _, err := client.CancelTask(ctx, task.TaskID); err == nil {
		t.Fatal("expected error cancelling completed task")
	}
}

func TestTasks_StdioInputRequiredStatusTransition(t *testing.T) {
	s := NewServer("uta", "1.0.0")
	atInputReq := make(chan struct{})
	resume := make(chan struct{})
	_ = s.RegisterTool(Tool{Name: "needs_input"}, func(ctx context.Context, _ json.RawMessage) ToolResult {
		if !s.SetTaskStatus(ctx, TaskStatusInputRequired, "awaiting operator approval") {
			return ErrorResult("failed to set input_required")
		}
		close(atInputReq)
		<-resume
		s.SetTaskStatus(ctx, TaskStatusWorking, "resumed")
		return TextResult("completed after input")
	})

	client := startStdioClientServer(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	created, err := client.CallToolTask(ctx, "needs_input", nil, nil)
	if err != nil {
		t.Fatalf("CallToolTask: %v", err)
	}
	<-atInputReq

	snap, err := client.GetTask(ctx, created.Task.TaskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if snap.Status != TaskStatusInputRequired || snap.StatusMessage != "awaiting operator approval" {
		t.Fatalf("expected input_required snapshot, got %+v", snap)
	}

	close(resume)
	tr, err := client.TaskResult(ctx, created.Task.TaskID)
	if err != nil {
		t.Fatalf("TaskResult: %v", err)
	}
	if tr.IsError || len(tr.Content) == 0 || tr.Content[0].Text != "completed after input" {
		t.Fatalf("unexpected result: %+v", tr)
	}
}

func TestTasks_StdioCancelActiveTask(t *testing.T) {
	s := NewServer("uta", "1.0.0")
	started := make(chan struct{})
	ctxCanceled := make(chan struct{})
	_ = s.RegisterTool(Tool{Name: "hang_tool"}, func(ctx context.Context, _ json.RawMessage) ToolResult {
		close(started)
		<-ctx.Done()
		close(ctxCanceled)
		return ErrorResult("cancelled")
	})

	client := startStdioClientServer(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	created, err := client.CallToolTask(ctx, "hang_tool", nil, nil)
	if err != nil {
		t.Fatalf("CallToolTask: %v", err)
	}
	<-started

	// Block on tasks/result in another goroutine while we cancel the task.
	resultErrCh := make(chan error, 1)
	go func() {
		_, rerr := client.TaskResult(ctx, created.Task.TaskID)
		resultErrCh <- rerr
	}()

	cancelled, err := client.CancelTask(ctx, created.Task.TaskID)
	if err != nil {
		t.Fatalf("CancelTask: %v", err)
	}
	if cancelled.Status != TaskStatusCancelled {
		t.Fatalf("cancelled.Status = %q, want cancelled", cancelled.Status)
	}

	select {
	case <-ctxCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("background tool context was not cancelled")
	}

	select {
	case rerr := <-resultErrCh:
		if rerr == nil {
			t.Fatal("expected tasks/result to return an error for cancelled task")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked tasks/result did not unblock on cancel")
	}

	snap, err := client.GetTask(ctx, created.Task.TaskID)
	if err != nil {
		t.Fatalf("GetTask after cancel: %v", err)
	}
	if snap.Status != TaskStatusCancelled {
		t.Fatalf("status after cancel = %q, want cancelled", snap.Status)
	}
}

func TestTasks_StdioToolErrorAndPanic(t *testing.T) {
	s := NewServer("uta", "1.0.0")
	_ = s.RegisterTool(Tool{Name: "err_tool"}, func(context.Context, json.RawMessage) ToolResult {
		return ErrorResult("disk full")
	})
	_ = s.RegisterTool(Tool{Name: "panic_tool"}, func(context.Context, json.RawMessage) ToolResult {
		panic("unexpected crash")
	})

	client := startStdioClientServer(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. ToolResult{IsError: true} -> task status failed, tasks/result returns ToolResult with isError: true.
	cErr, err := client.CallToolTask(ctx, "err_tool", nil, nil)
	if err != nil {
		t.Fatalf("CallToolTask err_tool: %v", err)
	}
	tr, err := client.TaskResult(ctx, cErr.Task.TaskID)
	if err != nil {
		t.Fatalf("TaskResult err_tool: %v", err)
	}
	if !tr.IsError || len(tr.Content) == 0 || tr.Content[0].Text != "disk full" {
		t.Fatalf("expected IsError tool result, got %+v", tr)
	}
	snap, err := client.GetTask(ctx, cErr.Task.TaskID)
	if err != nil {
		t.Fatalf("GetTask err_tool: %v", err)
	}
	if snap.Status != TaskStatusFailed || snap.StatusMessage != "disk full" {
		t.Fatalf("expected failed task with statusMessage, got %+v", snap)
	}

	// 2. Panicking tool -> recovered, task status failed, tasks/result returns RPC error.
	cPanic, err := client.CallToolTask(ctx, "panic_tool", nil, nil)
	if err != nil {
		t.Fatalf("CallToolTask panic_tool: %v", err)
	}
	if _, err := client.TaskResult(ctx, cPanic.Task.TaskID); err == nil || !strings.Contains(err.Error(), "unexpected crash") {
		t.Fatalf("expected panic error from TaskResult, got %v", err)
	}
	pSnap, err := client.GetTask(ctx, cPanic.Task.TaskID)
	if err != nil {
		t.Fatalf("GetTask panic_tool: %v", err)
	}
	if pSnap.Status != TaskStatusFailed {
		t.Fatalf("panic task status = %q, want failed", pSnap.Status)
	}
}

func TestTasks_ListPaginationAndBoundedCap(t *testing.T) {
	s := NewServer("uta", "1.0.0")
	s.ConfigureTasks(TaskManagerOptions{
		MaxTasks:       3,
		PageSize:       2,
		DefaultTTL:     5 * time.Minute,
		PollIntervalMs: 100,
	})
	block := make(chan struct{})
	_ = s.RegisterTool(Tool{Name: "fast"}, func(context.Context, json.RawMessage) ToolResult {
		return TextResult("ok")
	})
	_ = s.RegisterTool(Tool{Name: "blocked"}, func(ctx context.Context, _ json.RawMessage) ToolResult {
		select {
		case <-block:
			return TextResult("unblocked")
		case <-ctx.Done():
			return ErrorResult("cancelled")
		}
	})

	client := startStdioClientServer(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Create 1 active task + 4 fast completed tasks with cap=3.
	// Eviction must preserve the active task and evict oldest completed tasks first.
	activeCreated, err := client.CallToolTask(ctx, "blocked", nil, nil)
	if err != nil {
		t.Fatalf("CallToolTask blocked: %v", err)
	}
	var fastIDs []string
	for i := 0; i < 4; i++ {
		c, cerr := client.CallToolTask(ctx, "fast", nil, nil)
		if cerr != nil {
			t.Fatalf("CallToolTask fast %d: %v", i, cerr)
		}
		if _, rerr := client.TaskResult(ctx, c.Task.TaskID); rerr != nil {
			t.Fatalf("TaskResult fast %d: %v", i, rerr)
		}
		fastIDs = append(fastIDs, c.Task.TaskID)
	}

	if got := s.TaskCount(); got != 3 {
		t.Fatalf("TaskCount = %d, want 3 (bounded cap)", got)
	}
	// Active task must still exist!
	if _, err := client.GetTask(ctx, activeCreated.Task.TaskID); err != nil {
		t.Fatalf("active task was prematurely evicted: %v", err)
	}
	// Oldest completed task must have been evicted.
	if _, err := client.GetTask(ctx, fastIDs[0]); err == nil {
		t.Fatalf("expected oldest completed task %s to be evicted", fastIDs[0])
	}

	// Paginate tasks/list (page size = 2 over 3 tasks -> page1=2 with nextCursor, page2=1 no cursor).
	page1, err := client.ListTasks(ctx, "")
	if err != nil {
		t.Fatalf("ListTasks page 1: %v", err)
	}
	if len(page1.Tasks) != 2 || page1.NextCursor == "" {
		t.Fatalf("unexpected page 1: len=%d nextCursor=%q", len(page1.Tasks), page1.NextCursor)
	}
	page2, err := client.ListTasks(ctx, page1.NextCursor)
	if err != nil {
		t.Fatalf("ListTasks page 2: %v", err)
	}
	if len(page2.Tasks) != 1 || page2.NextCursor != "" {
		t.Fatalf("unexpected page 2: len=%d nextCursor=%q", len(page2.Tasks), page2.NextCursor)
	}

	close(block)
	if _, err := client.TaskResult(ctx, activeCreated.Task.TaskID); err != nil {
		t.Fatalf("TaskResult active: %v", err)
	}
}

func TestTasks_TTLExpirationAndValidation(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	s := NewServer("uta", "1.0.0")
	s.ConfigureTasks(TaskManagerOptions{
		DefaultTTL:     30 * time.Second,
		MaxTTL:         2 * time.Minute,
		MaxTasks:       16,
		PollIntervalMs: 200,
		Now:            clock,
	})
	canceledCh := make(chan struct{})
	_ = s.RegisterTool(Tool{Name: "wait"}, func(ctx context.Context, _ json.RawMessage) ToolResult {
		<-ctx.Done()
		close(canceledCh)
		return ErrorResult("expired")
	})

	// 1. Validation errors via HandleMessage
	badTask := s.HandleMessage(context.Background(), Message{
		JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "tools/call",
		Params: json.RawMessage(`{"name":"wait","task":"not-an-object"}`),
	})
	if badTask.Error == nil || badTask.Error.Code != CodeInvalidParams {
		t.Fatalf("expected CodeInvalidParams for non-object task, got %+v", badTask)
	}
	negTTL := s.HandleMessage(context.Background(), Message{
		JSONRPC: "2.0", ID: json.RawMessage("2"), Method: "tools/call",
		Params: json.RawMessage(`{"name":"wait","task":{"ttl":-10}}`),
	})
	if negTTL.Error == nil || negTTL.Error.Code != CodeInvalidParams {
		t.Fatalf("expected CodeInvalidParams for negative ttl, got %+v", negTTL)
	}
	unknownTool := s.HandleMessage(context.Background(), Message{
		JSONRPC: "2.0", ID: json.RawMessage("3"), Method: "tools/call",
		Params: json.RawMessage(`{"name":"missing","task":{}}`),
	})
	if unknownTool.Error == nil || unknownTool.Error.Code != CodeMethodNotFound {
		t.Fatalf("expected CodeMethodNotFound for unknown tool, got %+v", unknownTool)
	}
	for _, m := range []string{"tasks/get", "tasks/result", "tasks/cancel"} {
		resp := s.HandleMessage(context.Background(), Message{
			JSONRPC: "2.0", ID: json.RawMessage("4"), Method: m,
			Params: json.RawMessage(`{}`),
		})
		if resp.Error == nil || resp.Error.Code != CodeInvalidParams {
			t.Fatalf("%s missing taskId -> got %+v, want -32602", m, resp)
		}
	}
	badCursor := s.HandleMessage(context.Background(), Message{
		JSONRPC: "2.0", ID: json.RawMessage("5"), Method: "tasks/list",
		Params: json.RawMessage(`{"cursor":"abc"}`),
	})
	if badCursor.Error == nil || badCursor.Error.Code != CodeInvalidParams {
		t.Fatalf("bad cursor -> got %+v, want -32602", badCursor)
	}

	// 2. TTL clamping to MaxTTL (requested 999999999ms -> clamped to 120000ms)
	clampedResp := s.HandleMessage(context.Background(), Message{
		JSONRPC: "2.0", ID: json.RawMessage("6"), Method: "tools/call",
		Params: json.RawMessage(`{"name":"wait","task":{"ttl":999999999}}`),
	})
	if clampedResp.Error != nil {
		t.Fatalf("clamped create error: %+v", clampedResp.Error)
	}
	var created CreateTaskResult
	if err := json.Unmarshal(clampedResp.Result, &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if created.Task.TTL == nil || *created.Task.TTL != 120000 {
		t.Fatalf("clamped TTL = %v, want 120000", created.Task.TTL)
	}

	// 3. Advance clock past TTL -> task evicted and its context cancelled.
	advance(3 * time.Minute)
	getExpired := s.HandleMessage(context.Background(), Message{
		JSONRPC: "2.0", ID: json.RawMessage("7"), Method: "tasks/get",
		Params: json.RawMessage(`{"taskId":"` + created.Task.TaskID + `"}`),
	})
	if getExpired.Error == nil || getExpired.Error.Code != CodeInvalidParams {
		t.Fatalf("expected expired task to return -32602, got %+v", getExpired)
	}
	select {
	case <-canceledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expired running task context was not cancelled")
	}
}

func TestTasks_StreamableHTTPLifecycle(t *testing.T) {
	s := NewServer("uta", "1.0.0")
	s.ConfigureTasks(TaskManagerOptions{
		DefaultTTL:     2 * time.Minute,
		PollIntervalMs: 300,
	})
	t.Cleanup(s.CancelAllTasks)

	release := make(chan struct{})
	_ = s.RegisterTool(Tool{Name: "http_job"}, func(ctx context.Context, args json.RawMessage) ToolResult {
		select {
		case <-release:
			return TextResult("http-done:" + string(args))
		case <-ctx.Done():
			return ErrorResult("unexpectedly cancelled: " + ctx.Err().Error())
		}
	})

	ts := httptest.NewServer(s.HTTPHandler(HTTPServerOptions{}))
	defer ts.Close()
	endpoint := ts.URL + "/mcp"

	// 1. Initialize and verify tasks capability over HTTP
	initResp, initMsg := postMCPJSON(t, endpoint, "",
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"http-c","version":"1"}}}`)
	if initMsg.Error != nil {
		t.Fatalf("HTTP initialize error: %+v", initMsg.Error)
	}
	sid := initResp.Header.Get(SessionHeader)
	if !bytes.Contains(initMsg.Result, []byte(`"tasks"`)) {
		t.Fatalf("HTTP initialize missing tasks capability: %s", initMsg.Result)
	}

	// 2. Launch async tool via POST /mcp with params.task.
	// The POST returns immediately; the background task MUST outlive the HTTP POST context.
	_, createMsg := postMCPJSON(t, endpoint, sid,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"http_job","arguments":{"n":42},"task":{"ttl":60000}}}`)
	if createMsg.Error != nil {
		t.Fatalf("HTTP tools/call task error: %+v", createMsg.Error)
	}
	var created CreateTaskResult
	if err := json.Unmarshal(createMsg.Result, &created); err != nil {
		t.Fatalf("decode HTTP CreateTaskResult: %v", err)
	}
	taskID := created.Task.TaskID
	if taskID == "" || created.Task.Status != TaskStatusWorking || created.Task.PollInterval != 300 {
		t.Fatalf("unexpected HTTP created task: %+v", created.Task)
	}

	// 3. Poll tasks/get and tasks/list over HTTP while task is still running.
	_, getMsg := postMCPJSON(t, endpoint, sid, `{"jsonrpc":"2.0","id":3,"method":"tasks/get","params":{"taskId":"`+taskID+`"}}`)
	if getMsg.Error != nil {
		t.Fatalf("HTTP tasks/get error: %+v", getMsg.Error)
	}
	var working Task
	_ = json.Unmarshal(getMsg.Result, &working)
	if working.Status != TaskStatusWorking {
		t.Fatalf("HTTP tasks/get status = %q, want working (must not cancel on POST return!)", working.Status)
	}

	_, listMsg := postMCPJSON(t, endpoint, sid, `{"jsonrpc":"2.0","id":4,"method":"tasks/list","params":{}}`)
	if listMsg.Error != nil {
		t.Fatalf("HTTP tasks/list error: %+v", listMsg.Error)
	}
	var listRes TasksListResult
	_ = json.Unmarshal(listMsg.Result, &listRes)
	if len(listRes.Tasks) != 1 || listRes.Tasks[0].TaskID != taskID {
		t.Fatalf("HTTP tasks/list = %+v", listRes)
	}

	// 4. Release background tool and retrieve result via tasks/result over HTTP.
	close(release)
	_, resultMsg := postMCPJSON(t, endpoint, sid, `{"jsonrpc":"2.0","id":5,"method":"tasks/result","params":{"taskId":"`+taskID+`"}}`)
	if resultMsg.Error != nil {
		t.Fatalf("HTTP tasks/result error: %+v", resultMsg.Error)
	}
	var tr ToolResult
	if err := json.Unmarshal(resultMsg.Result, &tr); err != nil {
		t.Fatalf("decode HTTP ToolResult: %v", err)
	}
	if tr.IsError || len(tr.Content) == 0 || tr.Content[0].Text != `http-done:{"n":42}` {
		t.Fatalf("unexpected HTTP ToolResult: %+v", tr)
	}
	rel, ok := tr.Meta[RelatedTaskMetaKey].(map[string]any)
	if !ok || rel["taskId"] != taskID {
		t.Fatalf("HTTP ToolResult missing related-task _meta: %#v", tr.Meta)
	}

	_, doneMsg := postMCPJSON(t, endpoint, sid, `{"jsonrpc":"2.0","id":6,"method":"tasks/get","params":{"taskId":"`+taskID+`"}}`)
	var doneTask Task
	_ = json.Unmarshal(doneMsg.Result, &doneTask)
	if doneTask.Status != TaskStatusCompleted {
		t.Fatalf("HTTP final task status = %q, want completed", doneTask.Status)
	}
}

func TestTasks_StreamableHTTPConcurrentResultAndCancel(t *testing.T) {
	s := NewServer("uta", "1.0.0")
	t.Cleanup(s.CancelAllTasks)

	started := make(chan struct{})
	canceled := make(chan struct{})
	_ = s.RegisterTool(Tool{Name: "long_http"}, func(ctx context.Context, _ json.RawMessage) ToolResult {
		close(started)
		<-ctx.Done()
		close(canceled)
		return ErrorResult("cancelled")
	})

	ts := httptest.NewServer(s.HTTPHandler(HTTPServerOptions{}))
	defer ts.Close()
	endpoint := ts.URL + "/mcp"

	initResp, _ := postMCPJSON(t, endpoint, "",
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"http-c","version":"1"}}}`)
	sid := initResp.Header.Get(SessionHeader)

	_, createMsg := postMCPJSON(t, endpoint, sid,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"long_http","task":{}}}`)
	var created CreateTaskResult
	_ = json.Unmarshal(createMsg.Result, &created)
	taskID := created.Task.TaskID
	<-started

	// Fire a blocking tasks/result HTTP POST in the background.
	resMsgCh := make(chan Message, 1)
	go func() {
		_, m := postMCPJSON(t, endpoint, sid, `{"jsonrpc":"2.0","id":3,"method":"tasks/result","params":{"taskId":"`+taskID+`"}}`)
		resMsgCh <- m
	}()

	// Cancel via a separate HTTP POST.
	_, cancelMsg := postMCPJSON(t, endpoint, sid, `{"jsonrpc":"2.0","id":4,"method":"tasks/cancel","params":{"taskId":"`+taskID+`"}}`)
	if cancelMsg.Error != nil {
		t.Fatalf("HTTP tasks/cancel error: %+v", cancelMsg.Error)
	}
	var cancelTask Task
	_ = json.Unmarshal(cancelMsg.Result, &cancelTask)
	if cancelTask.Status != TaskStatusCancelled {
		t.Fatalf("cancel status = %q, want cancelled", cancelTask.Status)
	}

	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP task handler was not cancelled")
	}

	select {
	case m := <-resMsgCh:
		if m.Error == nil {
			t.Fatalf("expected error from HTTP tasks/result after cancel, got %+v", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP tasks/result did not unblock after cancel")
	}
}
