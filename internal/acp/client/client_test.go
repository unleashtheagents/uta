package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/unleashtheagents/uta/internal/acp/proto"
	"github.com/unleashtheagents/uta/internal/provider"
)

type mockToolGate struct {
	mu       sync.Mutex
	seen     []provider.ToolRequest
	decideFn func(req provider.ToolRequest) (provider.ToolDecision, error)
}

func (g *mockToolGate) Check(_ context.Context, req provider.ToolRequest) (provider.ToolDecision, error) {
	g.mu.Lock()
	g.seen = append(g.seen, req)
	g.mu.Unlock()
	if g.decideFn != nil {
		return g.decideFn(req)
	}
	return provider.ToolDecision{Allow: true, Source: "policy"}, nil
}

func (g *mockToolGate) After(context.Context, provider.ToolRequest, string, bool) string {
	return ""
}

func drainProviderEvents(ch chan provider.Event) []provider.Event {
	var out []provider.Event
	for ev := range ch {
		out = append(out, ev)
	}
	return out
}

func TestClient_InitializeNewPromptAndPermissionAllowAndDeny(t *testing.T) {
	// Agent reads from clientW -> agentR, writes to agentW -> clientR.
	agentR, clientW := io.Pipe()
	clientR, agentW := io.Pipe()

	var (
		initProtocolVersion int
		allowOutcome        string
		allowOptionID       string
		denyOutcome         string
	)

	agentDone := make(chan struct{})
	go func() {
		defer close(agentDone)
		defer agentW.Close()
		dec := json.NewDecoder(agentR)
		enc := json.NewEncoder(agentW)

		read := func() proto.Message {
			var m proto.Message
			if err := dec.Decode(&m); err != nil {
				t.Errorf("agent decode: %v", err)
			}
			return m
		}
		write := func(v any) {
			if err := enc.Encode(v); err != nil {
				t.Errorf("agent encode: %v", err)
			}
		}

		// 1. Expect initialize.
		initMsg := read()
		if initMsg.Method != "initialize" {
			t.Errorf("first method = %q, want initialize", initMsg.Method)
			return
		}
		var initParams struct {
			ProtocolVersion    int            `json:"protocolVersion"`
			ClientCapabilities map[string]any `json:"clientCapabilities"`
		}
		_ = json.Unmarshal(initMsg.Params, &initParams)
		initProtocolVersion = initParams.ProtocolVersion
		write(proto.OKResponse(initMsg.ID, map[string]any{
			"protocolVersion": 1,
			"agentCapabilities": map[string]any{
				"loadSession": true,
			},
		}))

		// 2. Expect session/new.
		newMsg := read()
		if newMsg.Method != "session/new" {
			t.Errorf("second method = %q, want session/new", newMsg.Method)
			return
		}
		write(proto.OKResponse(newMsg.ID, map[string]any{
			"sessionId": "acp-mock-42",
		}))

		// 3. Expect session/prompt.
		promptMsg := read()
		if promptMsg.Method != "session/prompt" {
			t.Errorf("third method = %q, want session/prompt", promptMsg.Method)
			return
		}

		// Stream a tool_call update.
		_ = enc.Encode(map[string]any{
			"jsonrpc": "2.0",
			"method":  "session/update",
			"params": map[string]any{
				"sessionId": "acp-mock-42",
				"update": map[string]any{
					"sessionUpdate": "tool_call",
					"toolCallId":    "tc-1",
					"title":         "Bash",
					"status":        "in_progress",
					"rawInput":      map[string]any{"command": "go test ./..."},
				},
			},
		})

		// 3a. Request permission for an ALLOWED command ("go test ./...").
		_ = enc.Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      "perm-allow-1",
			"method":  "session/request_permission",
			"params": map[string]any{
				"sessionId": "acp-mock-42",
				"toolCall": map[string]any{
					"toolCallId": "tc-1",
					"title":      "Bash",
					"kind":       "execute",
					"rawInput":   map[string]any{"command": "go test ./..."},
				},
				"options": []map[string]any{
					{"optionId": "reject-1", "name": "Reject", "kind": "reject_once"},
					{"optionId": "allow-once-id", "name": "Allow once", "kind": "allow_once"},
				},
			},
		})

		permResp1 := read()
		var pr1 struct {
			Outcome struct {
				Outcome  string `json:"outcome"`
				OptionID string `json:"optionId"`
			} `json:"outcome"`
		}
		_ = json.Unmarshal(permResp1.Result, &pr1)
		allowOutcome = pr1.Outcome.Outcome
		allowOptionID = pr1.Outcome.OptionID

		// 3b. Request permission for a DENIED command ("rm -rf /").
		_ = enc.Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      "perm-deny-2",
			"method":  "session/request_permission",
			"params": map[string]any{
				"sessionId": "acp-mock-42",
				"toolCall": map[string]any{
					"toolCallId": "tc-2",
					"title":      "Bash",
					"kind":       "execute",
					"rawInput":   map[string]any{"command": "rm -rf /"},
				},
				"options": []map[string]any{
					{"optionId": "allow-once-id", "name": "Allow once", "kind": "allow_once"},
					{"optionId": "reject-1", "name": "Reject", "kind": "reject_once"},
				},
			},
		})

		permResp2 := read()
		var pr2 struct {
			Outcome struct {
				Outcome string `json:"outcome"`
			} `json:"outcome"`
		}
		_ = json.Unmarshal(permResp2.Result, &pr2)
		denyOutcome = pr2.Outcome.Outcome

		// Stream assistant message chunks.
		for _, chunk := range []string{"Tests passed; ", "blocked destructive rm."} {
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": "acp-mock-42",
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content": map[string]any{
							"type": "text",
							"text": chunk,
						},
					},
				},
			})
		}

		// Complete session/prompt.
		write(proto.OKResponse(promptMsg.ID, map[string]any{
			"stopReason": "end_turn",
		}))
	}()

	gate := &mockToolGate{
		decideFn: func(req provider.ToolRequest) (provider.ToolDecision, error) {
			if strings.Contains(req.Summary, "rm -rf") {
				return provider.ToolDecision{Allow: false, Reason: "destructive command blocked", Source: "policy"}, nil
			}
			return provider.ToolDecision{Allow: true, Reason: "go test allowed", Source: "policy"}, nil
		},
	}

	events := make(chan provider.Event, 32)
	client := NewClient("uta", "0.15.0")
	res, err := client.RunTurn(context.Background(), clientR, clientW, TurnRequest{
		Prompt:   "run tests safely",
		Workdir:  "/tmp/work",
		ToolGate: gate,
	}, events)
	_ = clientW.Close()
	<-agentDone
	close(events)

	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if initProtocolVersion != 1 {
		t.Errorf("protocolVersion = %d, want 1", initProtocolVersion)
	}
	if res.SessionID != "acp-mock-42" {
		t.Errorf("SessionID = %q, want acp-mock-42", res.SessionID)
	}
	if res.FinalText != "Tests passed; blocked destructive rm." {
		t.Errorf("FinalText = %q", res.FinalText)
	}
	if allowOutcome != "selected" || allowOptionID != "allow-once-id" {
		t.Errorf("allow permission reply = (%q, %q), want (selected, allow-once-id)", allowOutcome, allowOptionID)
	}
	if denyOutcome != "cancelled" {
		t.Errorf("deny permission reply = %q, want cancelled", denyOutcome)
	}
	if len(gate.seen) != 2 {
		t.Fatalf("ToolGate saw %d calls, want 2", len(gate.seen))
	}

	evs := drainProviderEvents(events)
	var sawSession, sawToolCall, sawDenied bool
	var textChunks int
	for _, ev := range evs {
		switch ev.Kind {
		case provider.EventSessionID:
			sawSession = true
		case provider.EventToolCall:
			sawToolCall = true
		case provider.EventToolDenied:
			sawDenied = true
		case provider.EventAssistantText:
			textChunks++
		}
	}
	if !sawSession || !sawToolCall || !sawDenied || textChunks != 2 {
		t.Errorf("events summary: session=%v tool_call=%v denied=%v textChunks=%d (all=%+v)",
			sawSession, sawToolCall, sawDenied, textChunks, evs)
	}
}

func TestClient_ResumeUsesSessionLoadAndDeniedToolsPreGate(t *testing.T) {
	agentR, clientW := io.Pipe()
	clientR, agentW := io.Pipe()

	var loadedSessionID string
	var permOutcome string

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer agentW.Close()
		dec := json.NewDecoder(agentR)
		enc := json.NewEncoder(agentW)

		var initMsg proto.Message
		_ = dec.Decode(&initMsg)
		_ = enc.Encode(proto.OKResponse(initMsg.ID, map[string]any{"protocolVersion": 1}))

		var loadMsg proto.Message
		_ = dec.Decode(&loadMsg)
		if loadMsg.Method != "session/load" {
			t.Errorf("method = %q, want session/load", loadMsg.Method)
			return
		}
		var lp struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(loadMsg.Params, &lp)
		loadedSessionID = lp.SessionID
		// ACP session/load may return {} without repeating sessionId.
		_ = enc.Encode(proto.OKResponse(loadMsg.ID, map[string]any{}))

		var promptMsg proto.Message
		_ = dec.Decode(&promptMsg)

		// Request permission for a tool matching DeniedTools.
		_ = enc.Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      99,
			"method":  "session/request_permission",
			"params": map[string]any{
				"sessionId": loadedSessionID,
				"toolCall": map[string]any{
					"toolCallId": "tc-env",
					"title":      "Write",
					"kind":       "write",
					"rawInput":   map[string]any{"path": ".env.production"},
				},
				"options": []map[string]any{
					{"optionId": "allow", "name": "Allow", "kind": "allow_once"},
				},
			},
		})
		var permResp proto.Message
		_ = dec.Decode(&permResp)
		var out struct {
			Outcome struct {
				Outcome string `json:"outcome"`
			} `json:"outcome"`
		}
		_ = json.Unmarshal(permResp.Result, &out)
		permOutcome = out.Outcome.Outcome

		_ = enc.Encode(map[string]any{
			"jsonrpc": "2.0",
			"method":  "session/update",
			"params": map[string]any{
				"sessionId": loadedSessionID,
				"update": map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content":       map[string]any{"type": "text", "text": "resumed turn complete"},
				},
			},
		})
		_ = enc.Encode(proto.OKResponse(promptMsg.ID, map[string]any{"stopReason": "end_turn"}))
	}()

	// ToolGate would allow everything, proving DeniedTools blocks pre-execution even before ToolGate.
	gate := &mockToolGate{}
	res, err := NewClient("uta", "0.15.0").RunTurn(context.Background(), clientR, clientW, TurnRequest{
		Prompt:          "continue",
		PriorSessionID:  "existing-acp-sess-7",
		Workdir:         "/tmp/repo",
		PreApproveTools: []string{"*"},
		DeniedTools:     []string{"write_file(.env*)"},
		ToolGate:        gate,
	}, nil)
	_ = clientW.Close()
	<-done

	if err != nil {
		t.Fatalf("RunTurn(resume): %v", err)
	}
	if loadedSessionID != "existing-acp-sess-7" || res.SessionID != "existing-acp-sess-7" {
		t.Errorf("loaded=%q res.SessionID=%q", loadedSessionID, res.SessionID)
	}
	if permOutcome != "cancelled" {
		t.Errorf("permOutcome = %q, want cancelled", permOutcome)
	}
	if len(gate.seen) != 0 {
		t.Errorf("DeniedTools should short-circuit before ToolGate, gate saw %d calls", len(gate.seen))
	}
	if res.FinalText != "resumed turn complete" {
		t.Errorf("FinalText = %q", res.FinalText)
	}
}

func TestClient_AllowedToolsBlocksUnlistedToolBeforeGate(t *testing.T) {
	gate := &mockToolGate{}
	events := make(chan provider.Event, 8)
	emitter := &turnEmitter{ch: events}
	params, _ := json.Marshal(map[string]any{
		"sessionId": "s1",
		"toolCall": map[string]any{
			"toolCallId": "tc-1",
			"title":      "Bash",
			"kind":       "execute",
			"rawInput":   map[string]any{"command": "echo hi"},
		},
		"options": []map[string]any{
			{"optionId": "allow-once", "name": "Allow once", "kind": "allow_once"},
		},
	})
	resp, err := evaluatePermissionRequest(context.Background(), json.RawMessage(`"p1"`), params, TurnRequest{
		AllowedTools: []string{"read_file"},
		ToolGate:     gate,
	}, emitter)
	close(events)
	if err != nil {
		t.Fatalf("evaluatePermissionRequest: %v", err)
	}
	if !strings.Contains(string(resp.Result), `"cancelled"`) {
		t.Fatalf("expected cancelled outcome, got %s", string(resp.Result))
	}
	if len(gate.seen) != 0 {
		t.Fatalf("AllowedTools must block before ToolGate; gate saw %d calls", len(gate.seen))
	}
}

func TestAppendBoundedRaw_CapsAtLimit(t *testing.T) {
	var buf bytes.Buffer
	for i := 0; i < 20; i++ {
		appendBoundedRaw(&buf, []byte("1234567890"), 32)
	}
	if buf.Len() != 32 {
		t.Fatalf("buf.Len() = %d, want 32", buf.Len())
	}
}

func TestClient_PermissionConcurrencySemaphoreFailsClosed(t *testing.T) {
	agentR, clientW := io.Pipe()
	clientR, agentW := io.Pipe()

	release := make(chan struct{})
	inFlight := make(chan struct{}, maxConcurrentPermRequests+4)
	gate := &mockToolGate{
		decideFn: func(req provider.ToolRequest) (provider.ToolDecision, error) {
			inFlight <- struct{}{}
			<-release
			return provider.ToolDecision{Allow: true, Source: "policy"}, nil
		},
	}

	totalPerms := maxConcurrentPermRequests + 4
	var cancelledCount int
	var selectedCount int

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer agentW.Close()
		dec := json.NewDecoder(agentR)
		enc := json.NewEncoder(agentW)

		var initMsg proto.Message
		_ = dec.Decode(&initMsg)
		_ = enc.Encode(proto.OKResponse(initMsg.ID, map[string]any{"protocolVersion": 1}))

		var newMsg proto.Message
		_ = dec.Decode(&newMsg)
		_ = enc.Encode(proto.OKResponse(newMsg.ID, map[string]any{"sessionId": "s-burst"}))

		var promptMsg proto.Message
		_ = dec.Decode(&promptMsg)

		// Fill all semaphore slots first, then wait until they are all blocked in ToolGate.
		for i := 0; i < maxConcurrentPermRequests; i++ {
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      fmt.Sprintf("perm-%d", i),
				"method":  "session/request_permission",
				"params": map[string]any{
					"sessionId": "s-burst",
					"toolCall": map[string]any{
						"toolCallId": fmt.Sprintf("tc-%d", i),
						"title":      "Bash",
						"kind":       "execute",
						"rawInput":   map[string]any{"command": "echo ok"},
					},
					"options": []map[string]any{{"optionId": "allow-once", "name": "Allow", "kind": "allow_once"}},
				},
			})
		}
		for i := 0; i < maxConcurrentPermRequests; i++ {
			<-inFlight
		}

		// Send each overflow request while semaphore is saturated and read its
		// immediate fail-closed reply BEFORE releasing the blocked ToolGate
		// goroutines (io.Pipe is unbuffered so write/read must interleave).
		for i := maxConcurrentPermRequests; i < totalPerms; i++ {
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      fmt.Sprintf("perm-%d", i),
				"method":  "session/request_permission",
				"params": map[string]any{
					"sessionId": "s-burst",
					"toolCall": map[string]any{
						"toolCallId": fmt.Sprintf("tc-%d", i),
						"title":      "Bash",
						"kind":       "execute",
						"rawInput":   map[string]any{"command": "echo overflow"},
					},
					"options": []map[string]any{{"optionId": "allow-once", "name": "Allow", "kind": "allow_once"}},
				},
			})
			var resp proto.Message
			if err := dec.Decode(&resp); err != nil {
				t.Errorf("decode overflow resp: %v", err)
				return
			}
			if strings.Contains(string(resp.Result), `"cancelled"`) {
				cancelledCount++
			}
		}

		close(release)

		// Read remaining allowed replies.
		for i := 0; i < maxConcurrentPermRequests; i++ {
			var resp proto.Message
			if err := dec.Decode(&resp); err != nil {
				t.Errorf("decode allowed resp: %v", err)
				return
			}
			if strings.Contains(string(resp.Result), `"selected"`) {
				selectedCount++
			}
		}

		_ = enc.Encode(proto.OKResponse(promptMsg.ID, map[string]any{"stopReason": "end_turn"}))
	}()

	events := make(chan provider.Event, 64)
	_, err := NewClient("uta", "0.15.0").RunTurn(context.Background(), clientR, clientW, TurnRequest{
		Prompt:   "burst",
		Workdir:  "/tmp",
		ToolGate: gate,
	}, events)
	_ = clientW.Close()
	<-done
	close(events)

	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if cancelledCount != totalPerms-maxConcurrentPermRequests {
		t.Errorf("cancelledCount = %d, want %d", cancelledCount, totalPerms-maxConcurrentPermRequests)
	}
	if selectedCount != maxConcurrentPermRequests {
		t.Errorf("selectedCount = %d, want %d", selectedCount, maxConcurrentPermRequests)
	}
}
