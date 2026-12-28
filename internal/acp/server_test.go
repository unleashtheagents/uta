package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

type stubACPProvider struct {
	name string
	run  func(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error)
}

func (p *stubACPProvider) Name() string { return p.name }

func (p *stubACPProvider) Detect(context.Context) provider.Detection {
	return provider.Detection{
		Available:    true,
		Version:      "1.0.0-stub",
		Capabilities: []provider.Capability{provider.CapStreamJSON},
	}
}

func (p *stubACPProvider) RunHeadless(ctx context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
	if p.run != nil {
		return p.run(ctx, prompt, opts, events)
	}
	return provider.RunResult{FinalText: "ok: " + prompt}, nil
}

type acpPipeHarness struct {
	t       *testing.T
	toSrv   io.WriteCloser
	fromSrv *bufio.Scanner
	enc     *json.Encoder

	mu          sync.Mutex
	updates     []SessionUpdateParams
	permissions []PermissionParams
	responses   map[string]Message
	permOption  string
	done        chan struct{}
	srvDone     chan error
	cancel      context.CancelFunc
}

func startACPPipeHarness(t *testing.T, srv *Server, permOption string) *acpPipeHarness {
	t.Helper()
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()

	ctx, cancel := context.WithCancel(context.Background())
	sc := bufio.NewScanner(s2cR)
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)

	h := &acpPipeHarness{
		t:          t,
		toSrv:      c2sW,
		fromSrv:    sc,
		enc:        json.NewEncoder(c2sW),
		responses:  map[string]Message{},
		permOption: permOption,
		done:       make(chan struct{}),
		srvDone:    make(chan error, 1),
		cancel:     cancel,
	}

	go func() {
		defer close(h.srvDone)
		h.srvDone <- srv.Serve(ctx, c2sR, s2cW)
		_ = s2cW.Close()
	}()

	go func() {
		defer close(h.done)
		for sc.Scan() {
			var m Message
			if json.Unmarshal(sc.Bytes(), &m) != nil {
				continue
			}
			if m.Method == "session/update" {
				var up SessionUpdateParams
				if json.Unmarshal(m.Params, &up) == nil {
					h.mu.Lock()
					h.updates = append(h.updates, up)
					h.mu.Unlock()
				}
				continue
			}
			if m.Method == "session/request_permission" {
				var pp PermissionParams
				_ = json.Unmarshal(m.Params, &pp)
				h.mu.Lock()
				h.permissions = append(h.permissions, pp)
				opt := h.permOption
				h.mu.Unlock()
				if opt != "" {
					resBytes, _ := json.Marshal(PermissionResult{
						Outcome: PermissionOutcome{
							Outcome:  "selected",
							OptionID: opt,
						},
					})
					_ = h.send(Message{
						JSONRPC: "2.0",
						ID:      m.ID,
						Result:  resBytes,
					})
				}
				continue
			}
			if len(m.ID) > 0 {
				h.mu.Lock()
				h.responses[acpIDKey(m.ID)] = m
				h.mu.Unlock()
			}
		}
	}()

	t.Cleanup(func() {
		_ = c2sW.Close()
		cancel()
		select {
		case <-h.srvDone:
		case <-time.After(2 * time.Second):
		}
	})
	return h
}

func (h *acpPipeHarness) send(m Message) error {
	h.mu.Lock()
	enc := h.enc
	h.mu.Unlock()
	return enc.Encode(m)
}

func (h *acpPipeHarness) call(id string, method string, params any) Message {
	h.t.Helper()
	var pRaw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			h.t.Fatalf("marshal params: %v", err)
		}
		pRaw = b
	}
	idRaw, _ := json.Marshal(id)
	if err := h.send(Message{JSONRPC: "2.0", ID: idRaw, Method: method, Params: pRaw}); err != nil {
		h.t.Fatalf("send %s: %v", method, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		resp, ok := h.responses[id]
		if ok {
			delete(h.responses, id)
		}
		h.mu.Unlock()
		if ok {
			return resp
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for response to %s (id=%s)", method, id)
	return Message{}
}

func newTestACPDeps(t *testing.T) Deps {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "acp.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	blobDir := filepath.Join(dir, "blobs")
	if err := os.MkdirAll(blobDir, 0o755); err != nil {
		t.Fatalf("mkdir blobs: %v", err)
	}
	return Deps{
		Store:             st,
		Blobs:             store.NewBlobs(blobDir),
		Registry:          provider.NewRegistry(),
		GlobalHome:        dir,
		StateDir:          dir,
		Workdir:           dir,
		Direct:            true,
		PermissionTimeout: 2 * time.Second,
	}
}

func TestInitializeNegotiatesVersionAndCapabilities(t *testing.T) {
	deps := newTestACPDeps(t)
	srv := NewServerWithDeps("1.2.3", deps)

	var out bytes.Buffer
	input := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientInfo":{"name":"zed","version":"0.180"}}}` + "\n"
	if err := srv.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	var resp Message
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	var initRes InitializeResult
	if err := json.Unmarshal(resp.Result, &initRes); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if initRes.ProtocolVersion != DefaultProtocolVersion {
		t.Errorf("ProtocolVersion = %d, want %d", initRes.ProtocolVersion, DefaultProtocolVersion)
	}
	if !initRes.AgentCapabilities.LoadSession {
		t.Error("expected loadSession=true")
	}
	if !initRes.AgentCapabilities.PromptCapabilities.Image || !initRes.AgentCapabilities.PromptCapabilities.EmbeddedContext {
		t.Errorf("unexpected promptCapabilities: %+v", initRes.AgentCapabilities.PromptCapabilities)
	}
	if initRes.AgentInfo.Name != "uta" || initRes.AgentInfo.Version != "1.2.3" {
		t.Errorf("unexpected agentInfo: %+v", initRes.AgentInfo)
	}
}

func TestSessionNewAndLoad_SealsSurfaceACP(t *testing.T) {
	deps := newTestACPDeps(t)
	deps.Store.SetSurface("web")
	_ = deps.Registry.Register(&stubACPProvider{name: "alpha"}, true)
	srv := NewServerWithDeps("0.14.0", deps)
	h := startACPPipeHarness(t, srv, OptionAllowOnce)

	_ = h.call("init", "initialize", map[string]any{"protocolVersion": 1})
	newResp := h.call("new1", "session/new", map[string]any{"cwd": deps.Workdir})
	if newResp.Error != nil {
		t.Fatalf("session/new error: %+v", newResp.Error)
	}
	var nr NewSessionResult
	if err := json.Unmarshal(newResp.Result, &nr); err != nil || nr.SessionID == "" {
		t.Fatalf("decode session/new: %v (%+v)", err, nr)
	}

	led, err := deps.Store.LedgerSession(nr.SessionID)
	if err != nil {
		t.Fatalf("LedgerSession: %v", err)
	}
	if led.Surface != principal.SurfaceACP {
		t.Errorf("session surface = %q, want %q", led.Surface, principal.SurfaceACP)
	}

	// Seed a historical session without Surface and verify ACP did not mutate
	// the store's default surface.
	priorID := "abcdef12-3456-7890-abcd-ef1234567890"
	if err := deps.Store.CreateSession(store.Session{
		ID:        priorID,
		Goal:      "prior goal",
		Worker:    "alpha",
		Status:    "completed",
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	priorLed, err := deps.Store.LedgerSession(priorID)
	if err != nil {
		t.Fatalf("LedgerSession(prior): %v", err)
	}
	if priorLed.Surface != "web" {
		t.Errorf("store default surface was mutated to %q, want %q", priorLed.Surface, "web")
	}
	if err := deps.Store.InsertEvent(priorID, "sub-1", 1, time.Now(), string(trajectory.SubtaskAssistantText), json.RawMessage(`{"text":"restored answer"}`)); err != nil {
		t.Fatalf("InsertEvent: %v", err)
	}

	loadResp := h.call("load1", "session/load", map[string]any{"sessionId": "abcdef12", "cwd": deps.Workdir})
	if loadResp.Error != nil {
		t.Fatalf("session/load error: %+v", loadResp.Error)
	}
	var lr LoadSessionResult
	if err := json.Unmarshal(loadResp.Result, &lr); err != nil || lr.SessionID != priorID {
		t.Fatalf("session/load result = %+v, err=%v", lr, err)
	}

	h.mu.Lock()
	updates := append([]SessionUpdateParams(nil), h.updates...)
	h.mu.Unlock()
	foundReplay := false
	for _, u := range updates {
		if u.SessionID == priorID && u.Update.SessionUpdate == UpdateAgentMessageChunk {
			b, _ := json.Marshal(u.Update.Content)
			if strings.Contains(string(b), "restored answer") {
				foundReplay = true
			}
		}
	}
	if !foundReplay {
		t.Errorf("expected replayed assistant chunk on session/load, got %+v", updates)
	}
}

func TestDirectivesAndAgentRouting(t *testing.T) {
	deps := newTestACPDeps(t)
	var calledBy []string
	var callMu sync.Mutex

	for _, name := range []string{"alpha", "beta"} {
		provName := name
		_ = deps.Registry.Register(&stubACPProvider{
			name: provName,
			run: func(_ context.Context, prompt string, _ provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
				callMu.Lock()
				calledBy = append(calledBy, provName)
				callMu.Unlock()
				if events != nil {
					pl, _ := json.Marshal(map[string]string{"text": "from-" + provName})
					events <- provider.Event{Kind: provider.EventAssistantText, Timestamp: time.Now(), Payload: pl}
				}
				return provider.RunResult{FinalText: "from-" + provName}, nil
			},
		}, true)
	}

	srv := NewServerWithDeps("0.14.0", deps)
	h := startACPPipeHarness(t, srv, OptionAllowOnce)
	_ = h.call("1", "initialize", map[string]any{"protocolVersion": 1})

	var nr NewSessionResult
	_ = json.Unmarshal(h.call("2", "session/new", map[string]any{"cwd": deps.Workdir}).Result, &nr)

	// Switch worker via /worker beta
	wResp := h.call("3", "session/prompt", map[string]any{
		"sessionId": nr.SessionID,
		"prompt":    []ContentBlock{{Type: "text", Text: "/worker beta"}},
	})
	if wResp.Error != nil {
		t.Fatalf("/worker error: %+v", wResp.Error)
	}

	// Switch mode via /mode default
	mResp := h.call("4", "session/prompt", map[string]any{
		"sessionId": nr.SessionID,
		"prompt":    []ContentBlock{{Type: "text", Text: "/mode default"}},
	})
	if mResp.Error != nil {
		t.Fatalf("/mode error: %+v", mResp.Error)
	}

	// Toggle /direct on
	dResp := h.call("5", "session/prompt", map[string]any{
		"sessionId": nr.SessionID,
		"prompt":    []ContentBlock{{Type: "text", Text: "/direct on"}},
	})
	if dResp.Error != nil {
		t.Fatalf("/direct error: %+v", dResp.Error)
	}

	// Route one turn via @alpha without changing sticky beta worker
	aResp := h.call("6", "session/prompt", map[string]any{
		"sessionId": nr.SessionID,
		"prompt":    []ContentBlock{{Type: "text", Text: "@alpha check types"}},
	})
	if aResp.Error != nil {
		t.Fatalf("@alpha prompt error: %+v", aResp.Error)
	}

	// Next regular turn should still use beta
	bResp := h.call("7", "session/prompt", map[string]any{
		"sessionId": nr.SessionID,
		"prompt":    []ContentBlock{{Type: "text", Text: "run normal turn"}},
	})
	if bResp.Error != nil {
		t.Fatalf("normal prompt error: %+v", bResp.Error)
	}

	callMu.Lock()
	gotCalls := append([]string(nil), calledBy...)
	callMu.Unlock()
	if len(gotCalls) != 2 || gotCalls[0] != "alpha" || gotCalls[1] != "beta" {
		t.Fatalf("calledBy = %v, want [alpha beta]", gotCalls)
	}
}

func TestSessionPrompt_StreamsUpdatesDiffAndPermissions(t *testing.T) {
	deps := newTestACPDeps(t)
	targetFile := filepath.Join(deps.Workdir, "hello.txt")
	if err := os.WriteFile(targetFile, []byte("old line\n"), 0o644); err != nil {
		t.Fatalf("seed file: %v", err)
	}

	_ = deps.Registry.Register(&stubACPProvider{
		name: "writer",
		run: func(ctx context.Context, _ string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
			argsJSON := `{"path":"hello.txt"}`
			if opts.ToolGate != nil {
				dec, err := opts.ToolGate.Check(ctx, provider.ToolRequest{
					Tool:      "write_file",
					Arguments: argsJSON,
					Summary:   "hello.txt",
					Workdir:   opts.Workdir,
				})
				if err != nil {
					return provider.RunResult{}, err
				}
				if !dec.Allow {
					return provider.RunResult{FinalText: "denied: " + dec.Reason}, nil
				}
			}
			_ = os.WriteFile(filepath.Join(opts.Workdir, "hello.txt"), []byte("new line\n"), 0o644)
			if events != nil {
				tc, _ := json.Marshal(map[string]any{
					"id":        "call-1",
					"tool_name": "write_file",
					"arguments": argsJSON,
				})
				events <- provider.Event{Kind: provider.EventToolCall, Timestamp: time.Now(), Payload: tc}

				tr, _ := json.Marshal(map[string]any{
					"tool_use_id": "call-1",
					"tool_name":   "write_file",
					"output":      "wrote hello.txt",
					"path":        "hello.txt",
				})
				events <- provider.Event{Kind: provider.EventToolResult, Timestamp: time.Now(), Payload: tr}

				msg, _ := json.Marshal(map[string]string{
					"thought": "verifying edit",
					"text":    "updated hello.txt cleanly",
				})
				events <- provider.Event{Kind: provider.EventAssistantText, Timestamp: time.Now(), Payload: msg}
			}
			return provider.RunResult{FinalText: "updated hello.txt cleanly"}, nil
		},
	}, true)

	srv := NewServerWithDeps("0.14.0", deps)
	h := startACPPipeHarness(t, srv, OptionAllowAlways)
	_ = h.call("1", "initialize", map[string]any{"protocolVersion": 1})

	var nr NewSessionResult
	_ = json.Unmarshal(h.call("2", "session/new", map[string]any{"cwd": deps.Workdir}).Result, &nr)

	resp := h.call("3", "session/prompt", map[string]any{
		"sessionId": nr.SessionID,
		"prompt":    []ContentBlock{{Type: "text", Text: "update hello.txt"}},
	})
	if resp.Error != nil {
		t.Fatalf("session/prompt error: %+v", resp.Error)
	}
	var pr PromptResult
	if err := json.Unmarshal(resp.Result, &pr); err != nil || pr.StopReason != StopReasonEndTurn {
		t.Fatalf("PromptResult = %+v, err=%v", pr, err)
	}

	h.mu.Lock()
	perms := append([]PermissionParams(nil), h.permissions...)
	updates := append([]SessionUpdateParams(nil), h.updates...)
	h.mu.Unlock()

	if len(perms) != 1 {
		t.Fatalf("expected 1 permission prompt, got %d", len(perms))
	}

	seenKinds := map[string]bool{}
	seenDiff := false
	for _, u := range updates {
		seenKinds[u.Update.SessionUpdate] = true
		if u.Update.SessionUpdate == UpdateToolCallUpdate {
			b, _ := json.Marshal(u.Update.Content)
			if strings.Contains(string(b), "+new line") {
				seenDiff = true
			}
		}
	}
	for _, want := range []string{UpdatePlan, UpdateAgentThoughtChunk, UpdateToolCall, UpdateToolCallUpdate, UpdateAgentMessageChunk} {
		if !seenKinds[want] {
			t.Errorf("missing session/update kind %q (seen: %v)", want, seenKinds)
		}
	}
	if !seenDiff {
		t.Error("expected unified diff from file checkpoint in tool_call_update")
	}

	// Second turn should NOT re-prompt because allow_always saved the rule.
	resp2 := h.call("4", "session/prompt", map[string]any{
		"sessionId": nr.SessionID,
		"prompt":    []ContentBlock{{Type: "text", Text: "update hello.txt again"}},
	})
	if resp2.Error != nil {
		t.Fatalf("second prompt error: %+v", resp2.Error)
	}
	h.mu.Lock()
	permCountAfter := len(h.permissions)
	h.mu.Unlock()
	if permCountAfter != 1 {
		t.Errorf("expected allow_always to suppress repeat permission prompt, got %d prompts", permCountAfter)
	}
}

func TestSessionCancel_ReturnsCancelledStopReason(t *testing.T) {
	deps := newTestACPDeps(t)
	started := make(chan struct{})
	_ = deps.Registry.Register(&stubACPProvider{
		name: "slow",
		run: func(ctx context.Context, _ string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			close(started)
			<-ctx.Done()
			return provider.RunResult{}, ctx.Err()
		},
	}, true)

	srv := NewServerWithDeps("0.14.0", deps)
	h := startACPPipeHarness(t, srv, "")
	_ = h.call("1", "initialize", map[string]any{"protocolVersion": 1})

	var nr NewSessionResult
	_ = json.Unmarshal(h.call("2", "session/new", map[string]any{"cwd": deps.Workdir}).Result, &nr)

	promptParams, _ := json.Marshal(map[string]any{
		"sessionId": nr.SessionID,
		"prompt":    []ContentBlock{{Type: "text", Text: "long task"}},
	})
	if err := h.send(Message{JSONRPC: "2.0", ID: json.RawMessage(`"p1"`), Method: "session/prompt", Params: promptParams}); err != nil {
		t.Fatalf("send prompt: %v", err)
	}

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("slow provider never started")
	}

	cancelParams, _ := json.Marshal(CancelParams{SessionID: nr.SessionID})
	if err := h.send(Message{JSONRPC: "2.0", Method: "session/cancel", Params: cancelParams}); err != nil {
		t.Fatalf("send cancel: %v", err)
	}

	var resp Message
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		r, ok := h.responses["p1"]
		h.mu.Unlock()
		if ok {
			resp = r
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(resp.Result) == 0 {
		t.Fatalf("did not receive prompt response after cancel: %+v", resp)
	}
	var pr PromptResult
	if err := json.Unmarshal(resp.Result, &pr); err != nil {
		t.Fatalf("decode PromptResult: %v", err)
	}
	if pr.StopReason != StopReasonCancelled {
		t.Errorf("StopReason = %q, want %q", pr.StopReason, StopReasonCancelled)
	}
}

func TestServer_InitializeSessionPromptAndStreamingPlan(t *testing.T) {
	var seenReqs []PromptRunRequest
	srv := NewServer("uta", "0.14.0", func(ctx context.Context, req PromptRunRequest, bus *trajectory.Bus) (PromptRunResult, error) {
		seenReqs = append(seenReqs, req)
		planBytes, _ := json.Marshal(map[string]any{
			"subtasks": []map[string]any{
				{"id": "s1", "title": "Inspect handlers", "worker": "claude"},
				{"id": "s2", "title": "Verify tests", "worker": "codex"},
			},
		})
		bus.Publish(trajectory.Event{Kind: trajectory.PlanProposed, Ts: time.Now(), Payload: planBytes})
		tcBytes, _ := json.Marshal(map[string]any{"tool_name": "read_file", "arguments": `{"path":"main.go"}`})
		bus.Publish(trajectory.Event{Kind: trajectory.SubtaskToolCall, SubtaskID: "sub-1", Seq: 1, Ts: time.Now(), Payload: tcBytes})
		return PromptRunResult{
			EngineSessionID: "eng-sess-123",
			FinalAnswer:     "Synthesized multi-agent answer.",
		}, nil
	})

	inReader, inWriter := io.Pipe()
	outReader, outWriter := io.Pipe()

	errCh := make(chan error, 1)
	go func() {
		defer outWriter.Close()
		errCh <- srv.Serve(context.Background(), inReader, outWriter)
	}()

	dec := json.NewDecoder(outReader)
	send := func(line string) {
		if _, err := io.WriteString(inWriter, line+"\n"); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	readMsg := func() Message {
		var m Message
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return m
	}

	// 1. initialize
	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	initResp := readMsg()
	if initResp.Error != nil || !strings.Contains(string(initResp.Result), `"protocolVersion":1`) {
		t.Fatalf("initialize response = %+v %s", initResp, string(initResp.Result))
	}

	// 2. session/new
	send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp/repo","mode":"dev"}}`)
	newResp := readMsg()
	var newRes struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(newResp.Result, &newRes); err != nil || newRes.SessionID == "" {
		t.Fatalf("session/new result = %s err=%v", string(newResp.Result), err)
	}

	// 3. session/prompt (turn 1)
	prompt1, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "session/prompt",
		"params": map[string]any{
			"sessionId": newRes.SessionID,
			"prompt": []map[string]any{
				{"type": "text", "text": "Audit this repository"},
			},
		},
	})
	send(string(prompt1))

	var sawPlan, sawTool, sawChunk, sawResult bool
	for !sawResult {
		m := readMsg()
		if m.Method == "session/update" {
			raw := string(m.Params)
			if strings.Contains(raw, `"sessionUpdate":"plan"`) {
				sawPlan = true
			}
			if strings.Contains(raw, `"sessionUpdate":"tool_call"`) {
				sawTool = true
			}
			if strings.Contains(raw, `"Synthesized multi-agent answer."`) {
				sawChunk = true
			}
			continue
		}
		if string(m.ID) == "3" {
			if !strings.Contains(string(m.Result), `"end_turn"`) {
				t.Fatalf("prompt result = %s", string(m.Result))
			}
			sawResult = true
		}
	}
	if !sawPlan || !sawTool || !sawChunk {
		t.Fatalf("missing streaming notifications: plan=%v tool=%v chunk=%v", sawPlan, sawTool, sawChunk)
	}

	// 4. session/prompt (turn 2 verifies PriorSessionID continuity!)
	prompt2, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "session/prompt",
		"params": map[string]any{
			"sessionId": newRes.SessionID,
			"prompt":    []map[string]any{{"type": "text", "text": "Follow up"}},
		},
	})
	send(string(prompt2))
	for {
		m := readMsg()
		if string(m.ID) == "4" {
			break
		}
	}
	_ = inWriter.Close()
	if err := <-errCh; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
	if len(seenReqs) != 2 || seenReqs[1].PriorSessionID != "eng-sess-123" {
		t.Fatalf("expected turn 2 to carry PriorSessionID=eng-sess-123, got %+v", seenReqs)
	}
}

func TestServer_CancelActivePrompt(t *testing.T) {
	started := make(chan struct{})
	srv := NewServer("uta", "0.14.0", func(ctx context.Context, req PromptRunRequest, bus *trajectory.Bus) (PromptRunResult, error) {
		close(started)
		<-ctx.Done()
		return PromptRunResult{}, ctx.Err()
	})

	inR, inW := io.Pipe()
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(context.Background(), inR, &out)
	}()

	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":{"sessionId":"acp-1","prompt":[{"type":"text","text":"long task"}]}}`+"\n")
	<-started
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"acp-1"}}`+"\n")
	_ = inW.Close()
	if err := <-done; err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if !strings.Contains(out.String(), `"stopReason":"cancelled"`) {
		t.Fatalf("expected cancelled stopReason, got:\n%s", out.String())
	}
}
