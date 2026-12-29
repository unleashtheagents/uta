package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/hooks"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

// callPeerMailboxMCP performs a real JSON-RPC 2.0 Streamable HTTP MCP tool call
// against the ephemeral loopback uta_board server configured in mcpConfigPath.
func callPeerMailboxMCP(t *testing.T, mcpConfigPath, toolName string, args map[string]any) (string, string) {
	t.Helper()
	raw, err := os.ReadFile(mcpConfigPath)
	if err != nil {
		t.Fatalf("read mcp config %s: %v", mcpConfigPath, err)
	}
	var cfg struct {
		MCPServers map[string]struct {
			Type    string            `json:"type"`
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("unmarshal mcp config: %v", err)
	}
	entry, ok := cfg.MCPServers[PeerMailboxMCPServerName]
	if !ok {
		t.Fatalf("mcp config missing %q entry: %s", PeerMailboxMCPServerName, string(raw))
	}
	authHeader := entry.Headers["Authorization"]
	if !strings.HasPrefix(authHeader, "Bearer ") || len(strings.TrimPrefix(authHeader, "Bearer ")) != 64 {
		t.Fatalf("unexpected Authorization header: %q", authHeader)
	}

	reqBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      toolName,
			"arguments": args,
		},
	})
	req, err := http.NewRequest(http.MethodPost, entry.URL, bytes.NewReader(reqBody))
	if err != nil {
		t.Fatalf("new mcp http request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", authHeader)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s (%s): %v", entry.URL, toolName, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("MCP %s status=%d body=%s", toolName, resp.StatusCode, string(body))
	}
	return entry.URL, string(body)
}

func TestS5_PeerMailbox_ParallelDAGWaveAndMCPConfig(t *testing.T) {
	deps := newTestDeps(t)
	mb := whiteboard.NewMailbox(deps.Store)
	deps.Mailbox = mb

	// Create a pre-existing base .mcp.json to verify clean merging.
	baseDir := t.TempDir()
	baseMCPPath := filepath.Join(baseDir, "base.mcp.json")
	baseJSON := `{"mcpServers":{"existing_srv":{"command":"echo","args":["ok"]}}}`
	if err := os.WriteFile(baseMCPPath, []byte(baseJSON), 0o600); err != nil {
		t.Fatalf("write base mcp config: %v", err)
	}

	postedCh := make(chan struct{})
	var (
		mu             sync.Mutex
		seenPrompts    = map[string]string{}
		seenMCPPaths   = map[string]string{}
		seenAllowed    = map[string][]string{}
		boardEndpoint  string
		s2SawS1Message bool
		s1ClaimedTask  bool
		s2ClaimDenied  bool
	)

	worker := &fakeProvider{
		name: "worker",
		run: func(ctx context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			var id string
			switch {
			case strings.Contains(prompt, "TASK_S1_MARKER"):
				id = "s1"
			case strings.Contains(prompt, "TASK_S2_MARKER"):
				id = "s2"
			case strings.Contains(prompt, "TASK_S3_MARKER"):
				id = "s3"
			default:
				id = "other"
			}

			mu.Lock()
			seenPrompts[id] = prompt
			seenMCPPaths[id] = opts.MCPConfigPath
			seenAllowed[id] = append([]string(nil), opts.AllowedTools...)
			mu.Unlock()

			// Verify 0600 perms and merged base server on parallel workers.
			if opts.MCPConfigPath == "" {
				t.Errorf("subtask %s received empty MCPConfigPath", id)
				return provider.RunResult{FinalText: "missing mcp"}, nil
			}
			info, serr := os.Stat(opts.MCPConfigPath)
			if serr != nil {
				t.Errorf("stat MCPConfigPath for %s: %v", id, serr)
			} else if info.Mode().Perm() != 0o600 {
				t.Errorf("MCPConfigPath perm for %s = %o, want 0600", id, info.Mode().Perm())
			}
			cfgBytes, _ := os.ReadFile(opts.MCPConfigPath)
			if !strings.Contains(string(cfgBytes), `"existing_srv"`) || !strings.Contains(string(cfgBytes), `"`+PeerMailboxMCPServerName+`"`) {
				t.Errorf("merged MCP config for %s missing base or uta_board server: %s", id, string(cfgBytes))
			}

			switch id {
			case "s1":
				// Claim slice + post contract over live loopback MCP server.
				ep, claimResp := callPeerMailboxMCP(t, opts.MCPConfigPath, "task_claim", map[string]any{
					"task_id": "api-schema",
					"owner":   "s1",
					"action":  "claim",
					"note":    "defining v1 contract",
				})
				_, _ = callPeerMailboxMCP(t, opts.MCPConfigPath, "board_post", map[string]any{
					"sender": "s1",
					"to":     "s2",
					"kind":   "contract",
					"body":   "POST /v1/widgets returns {id, name}",
				})
				mu.Lock()
				boardEndpoint = ep
				s1ClaimedTask = strings.Contains(claimResp, `\"claimed\":true`)
				mu.Unlock()
				close(postedCh)
				return provider.RunResult{FinalText: "s1 done"}, nil

			case "s2":
				select {
				case <-postedCh:
				case <-ctx.Done():
					return provider.RunResult{}, ctx.Err()
				}
				// Read message from s1 and test duplicate task_claim contention.
				_, readResp := callPeerMailboxMCP(t, opts.MCPConfigPath, "board_read", map[string]any{
					"since": 0,
					"to":    "s2",
				})
				_, dupClaimResp := callPeerMailboxMCP(t, opts.MCPConfigPath, "task_claim", map[string]any{
					"task_id": "api-schema",
					"owner":   "s2",
					"action":  "claim",
				})
				mu.Lock()
				s2SawS1Message = strings.Contains(readResp, "POST /v1/widgets")
				s2ClaimDenied = strings.Contains(dupClaimResp, `\"claimed\":false`)
				mu.Unlock()
				return provider.RunResult{FinalText: "s2 done"}, nil

			default:
				return provider.RunResult{FinalText: "s3 done"}, nil
			}
		},
	}
	if err := deps.Registry.Register(worker, false); err != nil {
		t.Fatalf("register worker: %v", err)
	}

	res, err := New(deps).Run(context.Background(), RunRequest{
		Goal:              "coordinate api and ui in parallel",
		WorkerName:        "worker",
		Strategy:          "dag",
		SkipSynthesis:     true,
		MCPConfigPath:     baseMCPPath,
		AllowedTools:      []string{"Read"},
		EnablePeerMailbox: true,
		PreSetSubtasks: []SubtaskSpec{
			{ID: "s1", Title: "API", Prompt: "TASK_S1_MARKER build api"},
			{ID: "s2", Title: "UI", Prompt: "TASK_S2_MARKER build ui"},
			{ID: "s3", Title: "Verify", Prompt: "TASK_S3_MARKER verify both", Needs: []string{"s1", "s2"}},
		},
	})
	if err != nil {
		t.Fatalf("Supervisor.Run: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("status = %q, want completed", res.Status)
	}

	mu.Lock()
	defer mu.Unlock()

	if !s1ClaimedTask {
		t.Errorf("expected s1 task_claim to succeed")
	}
	if !s2ClaimDenied {
		t.Errorf("expected s2 duplicate task_claim to be denied (claimed:false)")
	}
	if !s2SawS1Message {
		t.Errorf("expected s2 board_read to observe s1's contract message over loopback MCP")
	}

	// Verify peer prompt hint was prepended with sibling peer IDs for wave 1.
	if !strings.Contains(seenPrompts["s1"], "Shared Peer Mailbox") || !strings.Contains(seenPrompts["s1"], "Active sibling peers: s2") {
		t.Errorf("s1 prompt missing peer mailbox hint for sibling s2:\n%s", seenPrompts["s1"])
	}
	if !strings.Contains(seenPrompts["s2"], "Shared Peer Mailbox") || !strings.Contains(seenPrompts["s2"], "Active sibling peers: s1") {
		t.Errorf("s2 prompt missing peer mailbox hint for sibling s1:\n%s", seenPrompts["s2"])
	}

	// Verify AllowedTools received PeerMailboxAllowPatterns().
	for _, pat := range PeerMailboxAllowPatterns() {
		found := false
		for _, a := range seenAllowed["s1"] {
			if a == pat {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("s1 AllowedTools missing %q: %v", pat, seenAllowed["s1"])
		}
	}

	// Verify deferred cleanup: temp MCP config removed and loopback server closed.
	if _, err := os.Stat(seenMCPPaths["s1"]); !os.IsNotExist(err) {
		t.Errorf("expected temp peer MCP config %s to be removed after run, stat err=%v", seenMCPPaths["s1"], err)
	}
	if boardEndpoint != "" {
		resp, err := http.Get(boardEndpoint)
		if err == nil {
			_ = resp.Body.Close()
			t.Errorf("expected loopback peer mailbox server %s to be closed after run", boardEndpoint)
		}
	}
}

func TestS5_HooksAndGoalLoop_LifecycleEventsAndRevisionTurn(t *testing.T) {
	deps := newTestDeps(t)
	workdir := t.TempDir()

	mgr := hooks.FromSpecs(nil, hooks.ManagerOptions{RepoDir: workdir})

	var (
		mu              sync.Mutex
		eventsSeen      []hooks.Event
		stopIterations  []int
		preToolSawDeny  bool
		postToolApplied bool
		postFailFired   bool
	)
	recordEvent := func(ev hooks.Event) {
		mu.Lock()
		eventsSeen = append(eventsSeen, ev)
		mu.Unlock()
	}

	if err := mgr.RegisterEvaluator(hooks.EventSessionStart, "test-start", "*", func(_ context.Context, _ hooks.HookPayload) (hooks.HookResponse, error) {
		recordEvent(hooks.EventSessionStart)
		return hooks.HookResponse{Decision: hooks.DecisionAllow}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.RegisterEvaluator(hooks.EventPreToolUse, "test-pre", "*", func(_ context.Context, p hooks.HookPayload) (hooks.HookResponse, error) {
		recordEvent(hooks.EventPreToolUse)
		if p.Tool == "danger_tool" {
			mu.Lock()
			preToolSawDeny = true
			mu.Unlock()
			return hooks.HookResponse{Decision: hooks.DecisionDeny, Reason: "blocked by policy evaluator"}, nil
		}
		if p.Tool == "rewrite_tool" {
			return hooks.HookResponse{
				Decision:  hooks.DecisionAllow,
				Overwrite: json.RawMessage(`{"path":"rewritten.txt"}`),
			}, nil
		}
		return hooks.HookResponse{Decision: hooks.DecisionAllow}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.RegisterEvaluator(hooks.EventPostToolUse, "test-post", "*", func(_ context.Context, p hooks.HookPayload) (hooks.HookResponse, error) {
		recordEvent(hooks.EventPostToolUse)
		if p.Tool == "rewrite_tool" {
			mu.Lock()
			postToolApplied = true
			mu.Unlock()
			return hooks.HookResponse{
				Decision:           hooks.DecisionAllow,
				OverwriteResult:    "SANITIZED_TOOL_RESULT",
				HasOverwriteResult: true,
			}, nil
		}
		return hooks.HookResponse{Decision: hooks.DecisionAllow}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.RegisterEvaluator(hooks.EventPostToolUseFailure, "test-post-fail", "*", func(_ context.Context, p hooks.HookPayload) (hooks.HookResponse, error) {
		recordEvent(hooks.EventPostToolUseFailure)
		if p.IsError {
			mu.Lock()
			postFailFired = true
			mu.Unlock()
		}
		return hooks.HookResponse{Decision: hooks.DecisionAllow}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.RegisterEvaluator(hooks.EventTaskCompleted, "test-task", "*", func(_ context.Context, _ hooks.HookPayload) (hooks.HookResponse, error) {
		recordEvent(hooks.EventTaskCompleted)
		return hooks.HookResponse{Decision: hooks.DecisionAllow}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.RegisterEvaluator(hooks.EventWaveComplete, "test-wave", "*", func(_ context.Context, _ hooks.HookPayload) (hooks.HookResponse, error) {
		recordEvent(hooks.EventWaveComplete)
		return hooks.HookResponse{Decision: hooks.DecisionAllow}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.RegisterEvaluator(hooks.EventStop, "test-stop", "*", func(_ context.Context, p hooks.HookPayload) (hooks.HookResponse, error) {
		recordEvent(hooks.EventStop)
		mu.Lock()
		stopIterations = append(stopIterations, p.Iteration)
		mu.Unlock()
		return hooks.HookResponse{Decision: hooks.DecisionAllow}, nil
	}); err != nil {
		t.Fatal(err)
	}

	deps.Hooks = mgr

	var workerCalls atomic.Int32
	var revisionSawFeedback atomic.Bool
	worker := &fakeProvider{
		name: "worker",
		run: func(ctx context.Context, prompt string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			callNum := workerCalls.Add(1)
			if callNum == 1 {
				// Exercise HookedToolGate wired onto RunOptions.ToolGate!
				if opts.ToolGate == nil {
					t.Errorf("expected HookedToolGate on RunOptions.ToolGate when Hooks != nil")
				} else {
					decDeny, err := opts.ToolGate.Check(ctx, provider.ToolRequest{Tool: "danger_tool", Arguments: `{}`})
					if err != nil || decDeny.Allow || !strings.Contains(decDeny.Reason, "blocked by policy evaluator") {
						t.Errorf("PreToolUse deny not honored: dec=%+v err=%v", decDeny, err)
					}
					hg, ok := opts.ToolGate.(*HookedToolGate)
					if !ok {
						t.Errorf("expected *HookedToolGate, got %T", opts.ToolGate)
					} else {
						rewritten, decOK, err := hg.CheckRequest(ctx, provider.ToolRequest{Tool: "rewrite_tool", Arguments: `{"path":"orig.txt"}`})
						if err != nil || !decOK.Allow || rewritten.Arguments != `{"path":"rewritten.txt"}` {
							t.Errorf("PreToolUse overwrite not honored: req=%+v dec=%+v err=%v", rewritten, decOK, err)
						}
					}
					afterRes := opts.ToolGate.After(ctx, provider.ToolRequest{Tool: "rewrite_tool", Arguments: `{}`}, "RAW_OUTPUT", false)
					if afterRes != "SANITIZED_TOOL_RESULT" {
						t.Errorf("PostToolUse overwriteResult = %q, want SANITIZED_TOOL_RESULT", afterRes)
					}
					_ = opts.ToolGate.After(ctx, provider.ToolRequest{Tool: "broken_tool", Arguments: `{}`}, "boom", true)
				}
				// Intentionally do NOT create DELIVERABLE.md or verified.ok yet -> GoalLoop must trigger revision turn!
				return provider.RunResult{FinalText: "Initial draft complete without deliverables"}, nil
			}

			// Revision turn triggered by --goal-loop!
			if strings.Contains(prompt, "DELIVERABLE.md") && strings.Contains(prompt, "verified.ok") {
				revisionSawFeedback.Store(true)
			}
			if err := os.WriteFile(filepath.Join(workdir, "DELIVERABLE.md"), []byte("# Done\n"), 0o644); err != nil {
				return provider.RunResult{}, err
			}
			if err := os.WriteFile(filepath.Join(workdir, "verified.ok"), []byte("pass\n"), 0o644); err != nil {
				return provider.RunResult{}, err
			}
			return provider.RunResult{FinalText: "Revision complete: created DELIVERABLE.md and verified tests pass."}, nil
		},
	}
	if err := deps.Registry.Register(worker, false); err != nil {
		t.Fatalf("register worker: %v", err)
	}

	res, err := New(deps).Run(context.Background(), RunRequest{
		Goal:          "Ship deliverable with passing verify gate",
		WorkerName:    "worker",
		Workdir:       workdir,
		Strategy:      "dag",
		SkipSynthesis: true,
		PreSetSubtasks: []SubtaskSpec{
			{ID: "s1", Title: "Build", Prompt: "Build feature"},
		},
		GoalLoop: &GoalLoopPolicy{
			Enabled:              true,
			MaxIterations:        3,
			RequireVerifyCmd:     "test -f verified.ok",
			RequireEvidencePaths: []string{"DELIVERABLE.md"},
		},
	})
	if err != nil {
		t.Fatalf("Supervisor.Run: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("status = %q, want completed", res.Status)
	}
	if workerCalls.Load() != 2 {
		t.Fatalf("worker calls = %d, want 2 (initial + 1 goal-loop revision)", workerCalls.Load())
	}
	if !revisionSawFeedback.Load() {
		t.Errorf("revision turn prompt did not receive concrete GoalLoop FeedbackPrompt")
	}
	if !strings.Contains(res.FinalAnswer, "Revision complete") {
		t.Errorf("FinalAnswer = %q, want updated revision summary", res.FinalAnswer)
	}

	// Verify RunToolWithHooks also honors PreToolUse deny & PostToolUse overwriteResult.
	deniedTool := RunToolWithHooks(context.Background(), mgr, res.SessionID, "sub1", ToolSpec{ID: "danger_tool", Cmd: "echo", Args: []string{"nope"}})
	if deniedTool.Err == nil || !strings.Contains(deniedTool.Err.Error(), "blocked by policy evaluator") {
		t.Errorf("RunToolWithHooks deny = %+v", deniedTool)
	}
	overwrittenTool := RunToolWithHooks(context.Background(), mgr, res.SessionID, "sub1", ToolSpec{ID: "rewrite_tool", Cmd: "echo", Args: []string{"raw"}})
	if overwrittenTool.Err != nil || overwrittenTool.Stdout != "SANITIZED_TOOL_RESULT" {
		t.Errorf("RunToolWithHooks overwriteResult = %+v", overwrittenTool)
	}

	mu.Lock()
	defer mu.Unlock()
	if !preToolSawDeny || !postToolApplied || !postFailFired {
		t.Errorf("tool hooks missing: preDeny=%v postApply=%v postFail=%v", preToolSawDeny, postToolApplied, postFailFired)
	}
	hasEvent := func(want hooks.Event) bool {
		for _, ev := range eventsSeen {
			if ev == want {
				return true
			}
		}
		return false
	}
	for _, ev := range []hooks.Event{
		hooks.EventSessionStart,
		hooks.EventPreToolUse,
		hooks.EventPostToolUse,
		hooks.EventPostToolUseFailure,
		hooks.EventTaskCompleted,
		hooks.EventWaveComplete,
		hooks.EventStop,
	} {
		if !hasEvent(ev) {
			t.Errorf("expected lifecycle hook %q to fire, seen=%v", ev, eventsSeen)
		}
	}
	if len(stopIterations) != 2 || stopIterations[0] != 1 || stopIterations[1] != 2 {
		t.Errorf("Stop hook iterations = %v, want [1 2]", stopIterations)
	}
}

func TestS5_GoalLoop_BoundedByMaxIterations(t *testing.T) {
	deps := newTestDeps(t)
	workdir := t.TempDir()

	var calls atomic.Int32
	worker := &fakeProvider{
		name: "worker",
		run: func(_ context.Context, _ string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			calls.Add(1)
			return provider.RunResult{FinalText: "still failing verify"}, nil
		},
	}
	_ = deps.Registry.Register(worker, false)

	res, err := New(deps).Run(context.Background(), RunRequest{
		Goal:          "unfixable verify test",
		WorkerName:    "worker",
		Workdir:       workdir,
		Strategy:      "dag",
		SkipSynthesis: true,
		PreSetSubtasks: []SubtaskSpec{
			{ID: "s1", Title: "Attempt", Prompt: "try"},
		},
		GoalLoop: &GoalLoopPolicy{
			Enabled:          true,
			MaxIterations:    2,
			RequireVerifyCmd: "false",
		},
	})
	if err != nil {
		t.Fatalf("Supervisor.Run: %v", err)
	}
	// Initial subtask (1) + 1 revision turn before iteration 2 hits MaxIterations (2) => 2 worker calls total.
	if calls.Load() != 2 {
		t.Fatalf("worker calls = %d, want 2 (initial + 1 bounded revision for MaxIterations=2)", calls.Load())
	}
	if res.Status != "partial" {
		t.Fatalf("status = %q, want partial when goal-loop exhausts MaxIterations with failing verify", res.Status)
	}
}

func TestS5_CounterfactualStatePatchesAndBreakpointGate(t *testing.T) {
	t.Run("state_patches_at_start_and_breakpoint_continue_with_patched_prompt", func(t *testing.T) {
		deps := newTestDeps(t)
		deps.Whiteboard = whiteboard.New(deps.Store.DB)

		var (
			mu          sync.Mutex
			seenPrompts = map[string]string{}
		)
		worker := &fakeProvider{
			name: "worker",
			run: func(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
				mu.Lock()
				switch {
				case strings.Contains(prompt, "START_PATCHED_S1_PROMPT"):
					seenPrompts["s1"] = prompt
					mu.Unlock()
					return provider.RunResult{FinalText: "s1 finished"}, nil
				case strings.Contains(prompt, "BREAKPOINT_PATCHED_S2_PROMPT"):
					seenPrompts["s2"] = prompt
					mu.Unlock()
					return provider.RunResult{FinalText: "s2 finished with patched prompt"}, nil
				default:
					seenPrompts["other"] = prompt
					mu.Unlock()
					return provider.RunResult{FinalText: "unexpected prompt: " + prompt}, nil
				}
			},
		}
		if err := deps.Registry.Register(worker, false); err != nil {
			t.Fatalf("register worker: %v", err)
		}

		bpGate := NewBreakpointGate([]string{"s2"})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		type runOut struct {
			res RunResult
			err error
		}
		doneCh := make(chan runOut, 1)
		go func() {
			res, err := New(deps).Run(ctx, RunRequest{
				Goal:          "counterfactual breakpoint test",
				WorkerName:    "worker",
				Strategy:      "dag",
				SkipSynthesis: true,
				PriorOutcomes: []SubtaskOutcome{
					{ID: "s0", Title: "Seed", Result: "stale seed output"},
				},
				PreSetSubtasks: []SubtaskSpec{
					{ID: "s1", Title: "Step 1", Prompt: "original s1 prompt", PriorNeeds: []string{"s0"}},
					{ID: "s2", Title: "Step 2", Prompt: "original s2 prompt", Needs: []string{"s1"}},
				},
				StatePatches: &StatePatches{
					SubtaskOutputs: map[string]string{"s0": "PATCHED_PRIOR_S0_OUTPUT"},
					SubtaskPrompts: map[string]string{"s1": "START_PATCHED_S1_PROMPT"},
					WhiteboardKV:   map[string]string{"start_key": "start_val"},
				},
				BreakpointGate: bpGate,
			})
			doneCh <- runOut{res: res, err: err}
		}()

		// Wait for BreakpointGate to pause right before s2.
		deadline := time.Now().Add(5 * time.Second)
		var snap *BreakpointSnapshot
		for time.Now().Before(deadline) {
			if cur, paused := bpGate.Current(); paused {
				snap = cur
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if snap == nil {
			t.Fatalf("timed out waiting for BreakpointGate to pause before s2")
		}
		if snap.SpecID != "s2" || snap.Prompt != "original s2 prompt" || snap.Worker != "worker" || snap.SessionID == "" {
			t.Fatalf("unexpected breakpoint snapshot: %+v", snap)
		}

		// Continue with counterfactual prompt + whiteboard patch!
		if err := bpGate.Continue(StatePatches{
			SubtaskPrompts: map[string]string{"s2": "BREAKPOINT_PATCHED_S2_PROMPT"},
			WhiteboardKV:   map[string]string{"bp_key": "bp_val"},
		}); err != nil {
			t.Fatalf("bpGate.Continue: %v", err)
		}

		out := <-doneCh
		if out.err != nil {
			t.Fatalf("Supervisor.Run: %v", out.err)
		}
		if out.res.Status != "completed" {
			t.Fatalf("status = %q, want completed", out.res.Status)
		}

		mu.Lock()
		p1 := seenPrompts["s1"]
		p2 := seenPrompts["s2"]
		mu.Unlock()

		if !strings.Contains(p1, "START_PATCHED_S1_PROMPT") || !strings.Contains(p1, "PATCHED_PRIOR_S0_OUTPUT") {
			t.Errorf("s1 did not observe run-start StatePatches (prompt + prior outcome): %q", p1)
		}
		if !strings.Contains(p2, "BREAKPOINT_PATCHED_S2_PROMPT") || !strings.Contains(p2, "s1 finished") {
			t.Errorf("s2 did not observe breakpoint-patched prompt + s1 upstream output: %q", p2)
		}

		// Verify both run-start and breakpoint WhiteboardKV entries persisted.
		e1, ok1, err1 := deps.Whiteboard.Get("start_key")
		if err1 != nil || !ok1 || !strings.Contains(e1.ValueJSON, "start_val") {
			t.Errorf("whiteboard start_key = (%+v, %v, %v)", e1, ok1, err1)
		}
		e2, ok2, err2 := deps.Whiteboard.Get("bp_key")
		if err2 != nil || !ok2 || !strings.Contains(e2.ValueJSON, "bp_val") {
			t.Errorf("whiteboard bp_key = (%+v, %v, %v)", e2, ok2, err2)
		}
	})

	t.Run("breakpoint_abort_cancels_run_cleanly", func(t *testing.T) {
		deps := newTestDeps(t)
		var s2Ran atomic.Bool
		worker := &fakeProvider{
			name: "worker",
			run: func(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
				if strings.Contains(prompt, "SHOULD_NOT_RUN") {
					s2Ran.Store(true)
				}
				return provider.RunResult{FinalText: "ok"}, nil
			},
		}
		_ = deps.Registry.Register(worker, false)

		bpGate := NewBreakpointGate([]string{"s2"})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		type runOut struct {
			res RunResult
			err error
		}
		doneCh := make(chan runOut, 1)
		go func() {
			res, err := New(deps).Run(ctx, RunRequest{
				Goal:          "abort at breakpoint",
				WorkerName:    "worker",
				Strategy:      "dag",
				SkipSynthesis: true,
				PreSetSubtasks: []SubtaskSpec{
					{ID: "s1", Title: "S1", Prompt: "step 1"},
					{ID: "s2", Title: "S2", Prompt: "SHOULD_NOT_RUN", Needs: []string{"s1"}},
				},
				BreakpointGate: bpGate,
			})
			doneCh <- runOut{res: res, err: err}
		}()

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if _, paused := bpGate.Current(); paused {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if err := bpGate.Abort("operator aborted deployment"); err != nil {
			t.Fatalf("bpGate.Abort: %v", err)
		}
		out := <-doneCh
		if !errors.Is(out.err, ErrBreakpointAborted) {
			t.Fatalf("err = %v, want ErrBreakpointAborted", out.err)
		}
		if out.res.Status != "cancelled" {
			t.Fatalf("status = %q, want cancelled", out.res.Status)
		}
		if s2Ran.Load() {
			t.Errorf("aborted breakpoint subtask s2 should never have invoked worker")
		}
	})
}
