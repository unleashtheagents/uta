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

	acpclient "github.com/unleashtheagents/uta/internal/acp/client"
	"github.com/unleashtheagents/uta/internal/acp/proto"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/profile"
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

type resumableStubACPProvider struct {
	stubACPProvider
	resume func(ctx context.Context, sessionID, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error)
}

func (p *resumableStubACPProvider) Detect(context.Context) provider.Detection {
	return provider.Detection{
		Available:    true,
		Version:      "1.0.0-resumable",
		Capabilities: []provider.Capability{provider.CapStreamJSON, provider.CapResume},
	}
}

func (p *resumableStubACPProvider) ResumeHeadless(ctx context.Context, sessionID, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
	if p.resume != nil {
		return p.resume(ctx, sessionID, prompt, opts, events)
	}
	return provider.RunResult{SessionID: sessionID, FinalText: "resumed: " + prompt}, nil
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
				h.responses[proto.IDKey(m.ID)] = m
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

func TestSessionPrompt_ToolGateBuiltAfterApplyProfile(t *testing.T) {
	deps := newTestACPDeps(t)
	// Simulate `--pre-approve write_file,read_file` with a read-only audit profile.
	deps.PreApprove = []string{"write_file", "read_file"}
	deps.Mode = &profile.MissionProfile{
		Name:         "audit-ro",
		AllowedTools: []string{"read_file"},
		DeniedTools:  []string{"run_command"},
	}

	var mu sync.Mutex
	var decisions []provider.ToolDecision
	var seenPreApprove [][]string

	_ = deps.Registry.Register(&stubACPProvider{
		name: "worker",
		run: func(ctx context.Context, _ string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			mu.Lock()
			seenPreApprove = append(seenPreApprove, append([]string(nil), opts.PreApproveTools...))
			mu.Unlock()
			dec, err := opts.ToolGate.Check(ctx, provider.ToolRequest{
				Tool:      "write_file",
				Arguments: `{"path":"blocked.txt"}`,
				Summary:   "blocked.txt",
				Workdir:   opts.Workdir,
			})
			if err != nil {
				return provider.RunResult{}, err
			}
			mu.Lock()
			decisions = append(decisions, dec)
			mu.Unlock()
			return provider.RunResult{FinalText: "done"}, nil
		},
	}, true)

	srv := NewServerWithDeps("0.18.0", deps)
	h := startACPPipeHarness(t, srv, OptionAllowOnce)
	_ = h.call("1", "initialize", map[string]any{"protocolVersion": 1})

	var nr NewSessionResult
	_ = json.Unmarshal(h.call("2", "session/new", map[string]any{"cwd": deps.Workdir}).Result, &nr)

	// Turn 1: initial audit-ro mode must strip write_file from PreApproveTools
	// and deny write_file synchronously inside ToolGate without prompting IDE.
	resp1 := h.call("3", "session/prompt", map[string]any{
		"sessionId": nr.SessionID,
		"prompt":    []ContentBlock{{Type: "text", Text: "try write under audit-ro"}},
	})
	if resp1.Error != nil {
		t.Fatalf("turn 1 error: %+v", resp1.Error)
	}

	// Switch to /mode none so write_file is allowed via --pre-approve.
	_ = h.call("4", "session/prompt", map[string]any{
		"sessionId": nr.SessionID,
		"prompt":    []ContentBlock{{Type: "text", Text: "/mode none"}},
	})
	resp2 := h.call("5", "session/prompt", map[string]any{
		"sessionId": nr.SessionID,
		"prompt":    []ContentBlock{{Type: "text", Text: "try write under none"}},
	})
	if resp2.Error != nil {
		t.Fatalf("turn 2 error: %+v", resp2.Error)
	}

	// Switch mid-session to built-in read-only /mode audit and confirm ToolGate
	// is rebuilt AFTER ApplyProfile on the next turn.
	mResp := h.call("6", "session/prompt", map[string]any{
		"sessionId": nr.SessionID,
		"prompt":    []ContentBlock{{Type: "text", Text: "/mode audit"}},
	})
	if mResp.Error != nil {
		t.Fatalf("/mode audit error: %+v", mResp.Error)
	}
	resp3 := h.call("7", "session/prompt", map[string]any{
		"sessionId": nr.SessionID,
		"prompt":    []ContentBlock{{Type: "text", Text: "try write under audit"}},
	})
	if resp3.Error != nil {
		t.Fatalf("turn 3 error: %+v", resp3.Error)
	}

	mu.Lock()
	gotDecs := append([]provider.ToolDecision(nil), decisions...)
	gotPre := append([][]string(nil), seenPreApprove...)
	mu.Unlock()

	if len(gotDecs) != 3 {
		t.Fatalf("got %d decisions, want 3", len(gotDecs))
	}
	if gotDecs[0].Allow || gotDecs[0].Source != "profile" {
		t.Errorf("turn 1 decision = %+v, want denied by profile", gotDecs[0])
	}
	if sliceContains(gotPre[0], "write_file") {
		t.Errorf("turn 1 PreApproveTools = %v, should have filtered out write_file", gotPre[0])
	}
	if !gotDecs[1].Allow || gotDecs[1].Source != "pre-approve" {
		t.Errorf("turn 2 decision = %+v, want allowed via pre-approve", gotDecs[1])
	}
	if gotDecs[2].Allow || gotDecs[2].Source != "profile" {
		t.Errorf("turn 3 (/mode audit) decision = %+v, want denied by profile", gotDecs[2])
	}

	h.mu.Lock()
	permCount := len(h.permissions)
	h.mu.Unlock()
	if permCount != 0 {
		t.Errorf("expected 0 IDE permission prompts (profile denies before prompt), got %d", permCount)
	}
}

func TestSessionPrompt_StampsSurfaceACPAndWiresSentinel(t *testing.T) {
	deps := newTestACPDeps(t)
	// Force store default surface to "web" so we prove child RunRequest and
	// ResumeRequest explicitly stamp SurfaceACP rather than inheriting store default.
	deps.Store.SetSurface("web")

	var resumeCalled bool
	var mu sync.Mutex
	_ = deps.Registry.Register(&resumableStubACPProvider{
		stubACPProvider: stubACPProvider{
			name: "resumer",
			run: func(_ context.Context, _ string, _ provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
				if events != nil {
					// Emit a sensitive-path tool_call so Sentinel fires sentinel_alert.
					tc, _ := json.Marshal(map[string]any{
						"id":        "tc-sens",
						"tool_name": "read_file",
						"arguments": `{"path":"/home/user/.ssh/id_rsa"}`,
					})
					events <- provider.Event{Kind: provider.EventToolCall, Timestamp: time.Now(), Payload: tc}
				}
				return provider.RunResult{SessionID: "prov-sess-1", FinalText: "turn 1 done"}, nil
			},
		},
		resume: func(_ context.Context, sessionID, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			mu.Lock()
			resumeCalled = true
			mu.Unlock()
			return provider.RunResult{SessionID: sessionID, FinalText: "turn 2 resumed: " + prompt}, nil
		},
	}, true)

	srv := NewServerWithDeps("0.18.0", deps)
	h := startACPPipeHarness(t, srv, OptionAllowOnce)
	_ = h.call("1", "initialize", map[string]any{"protocolVersion": 1})

	var nr NewSessionResult
	_ = json.Unmarshal(h.call("2", "session/new", map[string]any{"cwd": deps.Workdir}).Result, &nr)

	resp1 := h.call("3", "session/prompt", map[string]any{
		"sessionId": nr.SessionID,
		"prompt":    []ContentBlock{{Type: "text", Text: "first turn"}},
	})
	if resp1.Error != nil {
		t.Fatalf("turn 1 error: %+v", resp1.Error)
	}

	resp2 := h.call("4", "session/prompt", map[string]any{
		"sessionId": nr.SessionID,
		"prompt":    []ContentBlock{{Type: "text", Text: "second turn"}},
	})
	if resp2.Error != nil {
		t.Fatalf("turn 2 error: %+v", resp2.Error)
	}

	mu.Lock()
	wasResumed := resumeCalled
	mu.Unlock()
	if !wasResumed {
		t.Fatal("expected turn 2 to execute sup.Resume via ResumeRequest")
	}

	// Verify EVERY session created by ACP (root + child Run + child Resume)
	// sealed SurfaceACP in the ledger despite Store.SetSurface("web").
	sessions, err := deps.Store.ListSessions(10, 0, "")
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(sessions) < 3 {
		t.Fatalf("expected >= 3 sessions (acp + run + resume), got %d", len(sessions))
	}
	sawSentinelAlert := false
	for _, srow := range sessions {
		led, lerr := deps.Store.LedgerSession(srow.ID)
		if lerr != nil {
			t.Fatalf("LedgerSession(%s): %v", srow.ID, lerr)
		}
		if led.Surface != principal.SurfaceACP {
			t.Errorf("session %s (goal=%q) surface = %q, want %q", srow.ID, srow.Goal, led.Surface, principal.SurfaceACP)
		}
		if evs, eerr := deps.Store.ListEvents(srow.ID, 0, 0); eerr == nil {
			for _, ev := range evs {
				if ev.Kind == string(trajectory.SentinelAlert) {
					sawSentinelAlert = true
				}
			}
		}
	}
	if !sawSentinelAlert {
		t.Error("expected Sentinel to persist a sentinel_alert event for /.ssh/id_rsa tool_call")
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
	deps := newTestACPDeps(t)
	deps.Direct = false

	var mu sync.Mutex
	var workerPrompts []string
	_ = deps.Registry.Register(&resumableStubACPProvider{
		stubACPProvider: stubACPProvider{
			name: "planner-worker",
			run: func(_ context.Context, prompt string, opts provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
				switch opts.Role {
				case provider.RolePlanner:
					planJSON := `{"subtasks":[{"id":"s1","title":"Inspect handlers","prompt":"inspect"},{"id":"s2","title":"Verify tests","prompt":"verify"}]}`
					return provider.RunResult{FinalText: planJSON}, nil
				case provider.RoleSynthesis:
					return provider.RunResult{FinalText: "Synthesized multi-agent answer."}, nil
				default:
					mu.Lock()
					workerPrompts = append(workerPrompts, prompt)
					mu.Unlock()
					if events != nil {
						tcBytes, _ := json.Marshal(map[string]any{"tool_name": "read_file", "arguments": `{"path":"main.go"}`})
						events <- provider.Event{Kind: provider.EventToolCall, Timestamp: time.Now(), Payload: tcBytes}
					}
					return provider.RunResult{SessionID: "eng-prov-123", FinalText: "worker ok"}, nil
				}
			},
		},
	}, true)

	srv := NewServerWithDeps("0.18.0", deps)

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

	// 2. session/new with explicit mode
	newReq, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "session/new",
		"params":  map[string]any{"cwd": deps.Workdir, "mode": "dev"},
	})
	send(string(newReq))
	newResp := readMsg()
	if newResp.Error != nil {
		t.Fatalf("session/new error = %+v", newResp.Error)
	}
	var newRes NewSessionResult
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

	// 4. session/prompt (turn 2 verifies continuity via sup.Resume portable handoff!)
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
			if m.Error != nil {
				t.Fatalf("turn 2 error: %+v", m.Error)
			}
			break
		}
	}
	_ = inWriter.Close()
	if err := <-errCh; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
	mu.Lock()
	promptsCopy := append([]string(nil), workerPrompts...)
	mu.Unlock()
	sawContinuity := false
	for _, p := range promptsCopy {
		if strings.Contains(p, "Synthesized multi-agent answer.") && strings.Contains(p, "Follow up") {
			sawContinuity = true
			break
		}
	}
	if !sawContinuity {
		t.Fatalf("expected turn 2 resume prompt to carry turn 1 synthesized answer + follow up, got %v", promptsCopy)
	}
	sessions, err := deps.Store.ListSessions(10, 0, "")
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	sawResumedFrom := false
	for _, srow := range sessions {
		if strings.Contains(srow.MetaJSON, `"resumed_from"`) {
			sawResumedFrom = true
			break
		}
	}
	if !sawResumedFrom {
		t.Fatalf("expected turn 2 session to record resumed_from provenance in meta_json")
	}
}

func TestServer_CancelActivePrompt(t *testing.T) {
	deps := newTestACPDeps(t)
	started := make(chan struct{})
	_ = deps.Registry.Register(&stubACPProvider{
		name: "blocker",
		run: func(ctx context.Context, _ string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			close(started)
			<-ctx.Done()
			return provider.RunResult{}, ctx.Err()
		},
	}, true)

	srv := NewServerWithDeps("0.18.0", deps)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		defer outW.Close()
		done <- srv.Serve(context.Background(), inR, outW)
	}()

	dec := json.NewDecoder(outR)
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"session/new","params":{}}`+"\n")
	var newMsg Message
	if err := dec.Decode(&newMsg); err != nil {
		t.Fatalf("decode session/new: %v", err)
	}
	var nr NewSessionResult
	if err := json.Unmarshal(newMsg.Result, &nr); err != nil || nr.SessionID == "" {
		t.Fatalf("session/new result = %s err=%v", string(newMsg.Result), err)
	}

	promptLine, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "session/prompt",
		"params": map[string]any{
			"sessionId": nr.SessionID,
			"prompt":    []map[string]any{{"type": "text", "text": "long task"}},
		},
	})
	_, _ = io.WriteString(inW, string(promptLine)+"\n")
	<-started

	cancelLine, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/cancel",
		"params":  map[string]any{"sessionId": nr.SessionID},
	})
	_, _ = io.WriteString(inW, string(cancelLine)+"\n")

	var gotCancelled bool
	for {
		var m Message
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("decode waiting for cancel response: %v", err)
		}
		if string(m.ID) == "2" {
			gotCancelled = strings.Contains(string(m.Result), `"stopReason":"cancelled"`)
			break
		}
	}
	_ = inW.Close()
	if err := <-done; err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if !gotCancelled {
		t.Fatalf("expected cancelled stopReason")
	}
}

func TestClient_RoundTripAgainstUTAServer(t *testing.T) {
	deps := newTestACPDeps(t)
	_ = deps.Registry.Register(&stubACPProvider{
		name: "echo",
		run: func(_ context.Context, prompt string, _ provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
			if events != nil {
				tcBytes, _ := json.Marshal(map[string]any{"tool_name": "read_file", "arguments": `{"path":"go.mod"}`})
				events <- provider.Event{Kind: provider.EventToolCall, Timestamp: time.Now(), Payload: tcBytes}
			}
			return provider.RunResult{FinalText: "echo: " + prompt}, nil
		},
	}, true)
	srv := NewServerWithDeps("0.18.0", deps)

	srvInR, clientOutW := io.Pipe()
	clientInR, srvOutW := io.Pipe()
	srvDone := make(chan error, 1)
	go func() {
		defer srvOutW.Close()
		srvDone <- srv.Serve(context.Background(), srvInR, srvOutW)
	}()

	events := make(chan provider.Event, 16)
	res, err := acpclient.NewClient("uta-outer", "0.18.0").RunTurn(context.Background(), clientInR, clientOutW, acpclient.TurnRequest{
		Prompt:  "hello nested director",
		Workdir: deps.Workdir,
	}, events)
	_ = clientOutW.Close()
	if serr := <-srvDone; serr != nil {
		t.Fatalf("Server.Serve: %v", serr)
	}
	close(events)

	if err != nil {
		t.Fatalf("Client.RunTurn: %v", err)
	}
	if res.SessionID == "" {
		t.Errorf("SessionID is empty")
	}
	if !strings.Contains(res.FinalText, "echo: ") || !strings.Contains(res.FinalText, "hello nested director") {
		t.Errorf("FinalText = %q, want echo of hello nested director", res.FinalText)
	}
}
