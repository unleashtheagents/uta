package acp

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/trajectory"
)

func TestServer_NormalizesClaudeToolCallsResultsAndFailures(t *testing.T) {
	srv := NewServer("uta", "0.18.0", func(ctx context.Context, req PromptRunRequest, bus *trajectory.Bus) (PromptRunResult, error) {
		planBytes, _ := json.Marshal(map[string]any{
			"subtasks": []map[string]any{
				{"id": "s1", "title": "Claude task", "worker": "claude"},
			},
		})
		bus.Publish(trajectory.Event{Kind: trajectory.PlanProposed, Ts: time.Now(), Payload: planBytes})
		startBytes, _ := json.Marshal(map[string]any{"spec_id": "s1"})
		bus.Publish(trajectory.Event{Kind: trajectory.SubtaskStarted, SubtaskID: "sub-1", Ts: time.Now(), Payload: startBytes})
		// Claude CLI emits `name` + structured `input` rather than `tool_name` + string `arguments`.
		tcBytes, _ := json.Marshal(map[string]any{"id": "toolu_1", "name": "Bash", "input": map[string]any{"command": "go test ./..."}})
		bus.Publish(trajectory.Event{Kind: trajectory.SubtaskToolCall, SubtaskID: "sub-1", Seq: 1, Ts: time.Now(), Payload: tcBytes})
		trBytes, _ := json.Marshal(map[string]any{"tool_call_id": "toolu_1", "output": "PASS", "is_error": false})
		bus.Publish(trajectory.Event{Kind: trajectory.SubtaskToolResult, SubtaskID: "sub-1", Seq: 2, Ts: time.Now(), Payload: trBytes})
		bus.Publish(trajectory.Event{Kind: trajectory.SubtaskFailed, SubtaskID: "sub-1", Seq: 3, Ts: time.Now(), Payload: json.RawMessage(`{"error":"boom"}`)})
		return PromptRunResult{EngineSessionID: "eng-1", FinalAnswer: "done"}, nil
	})

	inReader, inWriter := io.Pipe()
	outReader, outWriter := io.Pipe()
	go func() {
		defer outWriter.Close()
		_ = srv.Serve(context.Background(), inReader, outWriter)
	}()

	dec := json.NewDecoder(outReader)
	send := func(line string) {
		if _, err := io.WriteString(inWriter, line+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	readMsg := func() Message {
		var m Message
		if err := dec.Decode(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}

	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	_ = readMsg()
	send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp"}}`)
	newResp := readMsg()
	var ns struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(newResp.Result, &ns)

	send(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"` + ns.SessionID + `","prompt":[{"type":"text","text":"run"}]}}`)

	sawToolCall := false
	sawToolResult := false
	sawFailedPlan := false
	for {
		msg := readMsg()
		if len(msg.ID) > 0 && string(msg.ID) == "3" {
			break
		}
		raw := string(msg.Params)
		if strings.Contains(raw, `"sessionUpdate":"tool_call"`) && strings.Contains(raw, `"title":"Bash"`) && strings.Contains(raw, `"toolCallId":"toolu_1"`) {
			sawToolCall = true
		}
		if strings.Contains(raw, `"sessionUpdate":"tool_call_update"`) && strings.Contains(raw, `"status":"completed"`) && strings.Contains(raw, `"toolCallId":"toolu_1"`) {
			sawToolResult = true
		}
		if strings.Contains(raw, `"sessionUpdate":"plan"`) && strings.Contains(raw, `"status":"failed"`) {
			sawFailedPlan = true
		}
	}
	_ = inWriter.Close()

	if !sawToolCall {
		t.Error("expected tool_call update normalized from Claude name/input fields")
	}
	if !sawToolResult {
		t.Error("expected tool_call_update emitted on SubtaskToolResult")
	}
	if !sawFailedPlan {
		t.Error("expected plan entry marked failed on SubtaskFailed")
	}
}
