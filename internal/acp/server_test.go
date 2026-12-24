package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/trajectory"
)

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
