package builtin

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unleashtheagents/uta/internal/provider"
)

func offeredTools(names ...string) []nebiusToolSpec {
	var out []nebiusToolSpec
	for _, n := range names {
		out = append(out, nebiusToolSpec{Type: "function", Function: nebiusToolFunction{Name: n}})
	}
	return out
}

func TestRecoverTextToolCalls_ShapesModelsProduce(t *testing.T) {
	tools := offeredTools("write_file", "read_file", "run_command")
	type want struct{ name, args string }
	cases := []struct {
		name    string
		content string
		want    []want
	}{
		{
			name:    "one object with parameters",
			content: `{"name": "read_file", "parameters": {"path": "go.mod"}}`,
			want:    []want{{"read_file", `{"path":"go.mod"}`}},
		},
		{
			name:    "type function, as llama 3.3 writes it",
			content: `{"type": "function", "name": "read_file", "parameters": {"path": "go.mod"}}`,
			want:    []want{{"read_file", `{"path":"go.mod"}`}},
		},
		{
			name:    "list of objects with arguments",
			content: `[{"name": "write_file", "arguments": {"path": "a.txt", "content": "x"}}, {"name": "read_file", "arguments": {"path": "a.txt"}}]`,
			want:    []want{{"write_file", `{"content":"x","path":"a.txt"}`}, {"read_file", `{"path":"a.txt"}`}},
		},
		{
			name:    "list of calls encoded as strings (seen from llama3.3 on Ollama, streamed)",
			content: `["{\"type\": \"function\", \"name\": \"write_file\", \"parameters\": {\"path\": \"hello.txt\", \"content\": \"hello from uta\"}}", "{\"type\": \"function\", \"name\": \"read_file\", \"parameters\": {\"path\": \"hello.txt\"}}"]`,
			want:    []want{{"write_file", `{"content":"hello from uta","path":"hello.txt"}`}, {"read_file", `{"path":"hello.txt"}`}},
		},
		{
			name:    "the same list with its quoting broken (seen from llama3.3 on Ollama, not streamed)",
			content: `["{"name": "write_file", "parameters": {"path": "hello.txt", "content": "hello from uta"}}", "{"name": "read_file", "parameters": {"path": "hello.txt"}}"]`,
			want:    []want{{"write_file", `{"content":"hello from uta","path":"hello.txt"}`}, {"read_file", `{"path":"hello.txt"}`}},
		},
		{
			name:    "tool_call tags, one per call",
			content: "<tool_call>\n{\"name\": \"run_command\", \"arguments\": {\"command\": \"go test ./...\"}}\n</tool_call>\n<tool_call>\n{\"name\": \"read_file\", \"arguments\": {\"path\": \"x\"}}\n</tool_call>",
			want:    []want{{"run_command", `{"command":"go test ./..."}`}, {"read_file", `{"path":"x"}`}},
		},
		{
			name:    "fenced json",
			content: "```json\n{\"name\": \"read_file\", \"parameters\": {\"path\": \"a b.txt\"}}\n```",
			want:    []want{{"read_file", `{"path":"a b.txt"}`}},
		},
		{
			name:    "the protocol's own shape, arguments as a string",
			content: `{"id": "x", "type": "function", "function": {"name": "read_file", "arguments": "{\"path\": \"go.mod\"}"}}`,
			want:    []want{{"read_file", `{"path":"go.mod"}`}},
		},
		{
			name:    "no arguments",
			content: `{"name": "run_command"}`,
			want:    []want{{"run_command", `{}`}},
		},
		{
			name:    "braces and quotes inside an argument",
			content: `{"name": "write_file", "parameters": {"path": "m.go", "content": "func main() { fmt.Println(\"}{\") }"}}`,
			want:    []want{{"write_file", `{"content":"func main() { fmt.Println(\"}{\") }","path":"m.go"}`}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := recoverTextToolCalls(tc.content, tools)
			if len(got) != len(tc.want) {
				t.Fatalf("recovered %d call(s), want %d: %+v", len(got), len(tc.want), got)
			}
			for i, w := range tc.want {
				if got[i].Function.Name != w.name {
					t.Errorf("call %d: name = %q, want %q", i, got[i].Function.Name, w.name)
				}
				var gotArgs, wantArgs any
				if err := json.Unmarshal([]byte(got[i].Function.Arguments), &gotArgs); err != nil {
					t.Fatalf("call %d: arguments are not JSON: %q", i, got[i].Function.Arguments)
				}
				_ = json.Unmarshal([]byte(w.args), &wantArgs)
				g, _ := json.Marshal(gotArgs)
				wj, _ := json.Marshal(wantArgs)
				if string(g) != string(wj) {
					t.Errorf("call %d: arguments = %s, want %s", i, g, wj)
				}
				if got[i].Type != "function" || got[i].ID == "" {
					t.Errorf("call %d: id/type = %q/%q", i, got[i].ID, got[i].Type)
				}
			}
		})
	}
}

func TestRecoverTextToolCalls_LeavesEverythingElseAlone(t *testing.T) {
	tools := offeredTools("write_file", "read_file")
	leftAlone := map[string]string{
		"plain prose":                   "I created the file and read it back.",
		"empty":                         "   ",
		"prose around a call":           `I will now call {"name": "read_file", "parameters": {"path": "go.mod"}} to look at the module.`,
		"an example shown to user":      "Here is what the call looks like:\n```json\n{\"name\": \"read_file\", \"parameters\": {\"path\": \"go.mod\"}}\n```\nShall I run it?",
		"a tool that is not offered":    `{"name": "run_command", "parameters": {"command": "rm -rf /"}}`,
		"one offered, one not":          `[{"name": "read_file", "parameters": {"path": "a"}}, {"name": "delete_everything", "parameters": {}}]`,
		"json that is data":             `{"status": "ok", "files": ["a.txt", "b.txt"]}`,
		"data with a name field":        `{"name": "read_file", "version": "1.2.0", "license": "MIT"}`,
		"arguments are not an object":   `{"name": "read_file", "parameters": "go.mod"}`,
		"both parameters and arguments": `{"name": "read_file", "parameters": {"path": "a"}, "arguments": {"path": "b"}}`,
		"a list of plain strings":       `["read_file", "write_file"]`,
		"a number":                      `42`,
		"unbalanced":                    `{"name": "read_file", "parameters": {"path": "go.mod"}`,
	}
	for name, content := range leftAlone {
		if got := recoverTextToolCalls(content, tools); got != nil {
			t.Errorf("%s: recovered %+v from %q", name, got, content)
		}
	}
	if got := recoverTextToolCalls(`{"name": "read_file", "parameters": {"path": "a"}}`, nil); got != nil {
		t.Errorf("recovered a call although no tools were offered: %+v", got)
	}
	many := "[" + strings.TrimSuffix(strings.Repeat(`{"name": "read_file", "parameters": {"path": "a"}},`, maxTextToolCalls+1), ",") + "]"
	if got := recoverTextToolCalls(many, tools); got != nil {
		t.Errorf("recovered %d calls, above the cap of %d", len(got), maxTextToolCalls)
	}
}

func TestOpenAICompatible_RunsToolCallsWrittenAsText(t *testing.T) {
	clearEnv(t, "LOCAL_API_KEY", "LOCAL_MODEL", "LOCAL_BASE_URL", "UTA_LOCAL_TEXT_TOOL_CALLS")
	asText := `["{"name": "write_file", "parameters": {"path": "hello.txt", "content": "hello from uta"}}", "{"name": "read_file", "parameters": {"path": "hello.txt"}}"]`
	script := func(n int, _ recordedCall) (int, string) {
		if n == 0 {
			return http.StatusOK, textReply(asText)
		}
		return http.StatusOK, textReply("The file contains: hello from uta")
	}

	dir := t.TempDir()
	ep := newFakeEndpoint(t, script)
	p := mustProvider(t, OpenAIConfig{Name: "local", BaseURL: ep.srv.URL, Model: "small", KeyOptional: true, Options: map[string]string{OptMCP: "0"}})
	gate := &recordingGate{}
	events := make(chan provider.Event, 64)
	res, err := p.RunHeadless(context.Background(), "create hello.txt, then read it back", provider.RunOptions{
		Workdir: dir, ToolGate: gate, Env: []string{"UTA_LOCAL_STREAM=0"},
	}, events)
	close(events)
	if err != nil {
		t.Fatalf("RunHeadless: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "hello.txt")); string(got) != "hello from uta" {
		t.Fatalf("hello.txt = %q; the calls written as text were not run", got)
	}
	if res.FinalText != "The file contains: hello from uta" {
		t.Errorf("FinalText = %q, want the model's answer, not its tool-call JSON", res.FinalText)
	}
	// Recovered calls are ordinary calls: the gate saw both, in order.
	if len(gate.checks) != 2 || gate.checks[0].Tool != "write_file" || gate.checks[1].Tool != "read_file" {
		t.Errorf("gate saw %+v, want write_file then read_file", gate.checks)
	}
	// The model gets them back as real tool calls with their results.
	second := ep.chatCalls()[1]
	msgs, _ := second.Body["messages"].([]any)
	var assistantCalls, toolResults int
	for _, m := range msgs {
		mm, _ := m.(map[string]any)
		if tc, ok := mm["tool_calls"].([]any); ok {
			assistantCalls += len(tc)
			if mm["content"] != "" {
				t.Errorf("the tool-call JSON stayed in the assistant message: %v", mm["content"])
			}
		}
		if mm["role"] == "tool" {
			toolResults++
		}
	}
	if assistantCalls != 2 || toolResults != 2 {
		t.Errorf("history has %d tool call(s) and %d result(s), want 2 and 2", assistantCalls, toolResults)
	}
	var announced bool
	for ev := range events {
		var pl map[string]any
		_ = json.Unmarshal(ev.Payload, &pl)
		announced = announced || (pl["type"] == "text_tool_calls" && pl["count"] == float64(2))
	}
	if !announced {
		t.Error("the recovery was not reported in the event stream")
	}

	// Switched off, the text stays text and nothing is executed.
	dir2 := t.TempDir()
	ep2 := newFakeEndpoint(t, script)
	p2 := mustProvider(t, OpenAIConfig{Name: "local", BaseURL: ep2.srv.URL, Model: "small", KeyOptional: true,
		Options: map[string]string{OptMCP: "0", OptTextToolCalls: "0"}})
	res, err = p2.RunHeadless(context.Background(), "create hello.txt", provider.RunOptions{Workdir: dir2, PreApproveTools: []string{"*"}}, nil)
	if err != nil {
		t.Fatalf("RunHeadless (off): %v", err)
	}
	if _, serr := os.Stat(filepath.Join(dir2, "hello.txt")); serr == nil {
		t.Error("text_tool_calls off, yet the call was run")
	}
	if res.FinalText != asText || len(ep2.chatCalls()) != 1 {
		t.Errorf("off: FinalText = %q after %d request(s)", res.FinalText, len(ep2.chatCalls()))
	}

	// The Nebius preset keeps its behaviour: text is text.
	if nebiusProfile.textToolCalls(nil) {
		t.Error("the Nebius preset must not read tool calls out of text unless asked to")
	}
	if !nebiusProfile.textToolCalls([]string{"UTA_NEBIUS_TEXT_TOOL_CALLS=1"}) {
		t.Error("UTA_NEBIUS_TEXT_TOOL_CALLS=1 should turn it on for the preset")
	}
}

func TestOpenAICompatible_TextToolCallsNeedTheToolToBeOffered(t *testing.T) {
	clearEnv(t, "LOCAL_API_KEY", "LOCAL_MODEL", "LOCAL_BASE_URL", "UTA_LOCAL_TEXT_TOOL_CALLS")
	dir := t.TempDir()
	ep := newFakeEndpoint(t, always(`{"name": "write_file", "parameters": {"path": "x.txt", "content": "x"}}`))
	p := mustProvider(t, OpenAIConfig{Name: "local", BaseURL: ep.srv.URL, Model: "small", KeyOptional: true, Options: map[string]string{OptMCP: "0"}})
	// A worker turn that was not pre-approved is offered read-only tools; a
	// planner turn is offered none. Neither may write.
	for _, opts := range []provider.RunOptions{
		{Workdir: dir, Role: provider.RoleWorker},
		{Workdir: dir, Role: provider.RolePlanner, PreApproveTools: []string{"*"}},
	} {
		if _, err := p.RunHeadless(context.Background(), "write x.txt", opts, nil); err != nil {
			t.Fatalf("RunHeadless: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "x.txt")); err == nil {
			t.Fatalf("role %q wrote a file through a tool it was never offered", opts.Role)
		}
	}
}
