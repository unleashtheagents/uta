package declarative

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/provider"
)

// TestHelperMockACPAgent runs as a real subprocess when UTA_TEST_MOCK_ACP_AGENT=1,
// speaking ACP JSON-RPC 2.0 over os.Stdin / os.Stdout so ACPProvider's full
// subprocess Detect / RunHeadless / ResumeHeadless / ToolGate pipeline is tested
// end-to-end without requiring python or external binaries.
func TestHelperMockACPAgent(t *testing.T) {
	if os.Getenv("UTA_TEST_MOCK_ACP_AGENT") != "1" {
		return
	}
	for _, a := range os.Args {
		if a == "--version" {
			fmt.Println("mock-acp-agent 2.4.1")
			os.Exit(0)
		}
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1024*1024), 4*1024*1024)
	enc := json.NewEncoder(os.Stdout)

	type rpcMsg struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id,omitempty"`
		Method  string          `json:"method,omitempty"`
		Params  json.RawMessage `json:"params,omitempty"`
		Result  json.RawMessage `json:"result,omitempty"`
	}

	activeSession := "acp-subproc-1"
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var m rpcMsg
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			continue
		}
		switch m.Method {
		case "initialize":
			res, _ := json.Marshal(map[string]any{
				"protocolVersion":   1,
				"agentCapabilities": map[string]any{"loadSession": true},
				"agentInfo":         map[string]any{"name": "mock-acp", "version": "2.4.1"},
			})
			_ = enc.Encode(rpcMsg{JSONRPC: "2.0", ID: m.ID, Result: res})

		case "session/new":
			res, _ := json.Marshal(map[string]any{"sessionId": activeSession})
			_ = enc.Encode(rpcMsg{JSONRPC: "2.0", ID: m.ID, Result: res})

		case "session/load":
			var p struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(m.Params, &p)
			if p.SessionID != "" {
				activeSession = p.SessionID
			}
			res, _ := json.Marshal(map[string]any{"sessionId": activeSession})
			_ = enc.Encode(rpcMsg{JSONRPC: "2.0", ID: m.ID, Result: res})

		case "session/prompt":
			var p struct {
				SessionID string `json:"sessionId"`
				Prompt    []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"prompt"`
			}
			_ = json.Unmarshal(m.Params, &p)
			goal := ""
			if len(p.Prompt) > 0 {
				goal = p.Prompt[0].Text
			}

			// Ask client permission before running tool.
			cmdStr := "go test ./..."
			if strings.Contains(goal, "dangerous") {
				cmdStr = "rm -rf /important"
			}
			permParams, _ := json.Marshal(map[string]any{
				"sessionId": activeSession,
				"toolCall": map[string]any{
					"toolCallId": "call-1",
					"title":      "Bash",
					"kind":       "execute",
					"rawInput":   map[string]any{"command": cmdStr},
				},
				"options": []map[string]any{
					{"optionId": "allow-once", "name": "Allow once", "kind": "allow_once"},
					{"optionId": "reject-once", "name": "Reject", "kind": "reject_once"},
				},
			})
			_ = enc.Encode(rpcMsg{JSONRPC: "2.0", ID: json.RawMessage(`"perm-1"`), Method: "session/request_permission", Params: permParams})

			// Read client's permission decision before continuing.
			decisionOutcome := "unknown"
			if sc.Scan() {
				var permReply rpcMsg
				if json.Unmarshal(sc.Bytes(), &permReply) == nil {
					var pr struct {
						Outcome struct {
							Outcome  string `json:"outcome"`
							OptionID string `json:"optionId"`
						} `json:"outcome"`
					}
					_ = json.Unmarshal(permReply.Result, &pr)
					decisionOutcome = pr.Outcome.Outcome
				}
			}

			// Emit tool_call + agent_message_chunk updates.
			tcUpdate, _ := json.Marshal(map[string]any{
				"sessionId": activeSession,
				"update": map[string]any{
					"sessionUpdate": "tool_call",
					"toolCallId":    "call-1",
					"title":         "Bash",
					"status":        "completed",
					"rawInput":      map[string]any{"command": cmdStr},
				},
			})
			_ = enc.Encode(rpcMsg{JSONRPC: "2.0", Method: "session/update", Params: tcUpdate})

			replyText := fmt.Sprintf("session=%s goal=%s perm=%s env=%s", activeSession, goal, decisionOutcome, os.Getenv("MOCK_ACP_FLAG"))
			msgUpdate, _ := json.Marshal(map[string]any{
				"sessionId": activeSession,
				"update": map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content":       map[string]any{"type": "text", "text": replyText},
				},
			})
			_ = enc.Encode(rpcMsg{JSONRPC: "2.0", Method: "session/update", Params: msgUpdate})

			doneRes, _ := json.Marshal(map[string]any{"stopReason": "end_turn"})
			_ = enc.Encode(rpcMsg{JSONRPC: "2.0", ID: m.ID, Result: doneRes})
		}
	}
	os.Exit(0)
}

type acpTestGate struct {
	allow bool
}

func (g acpTestGate) Check(_ context.Context, req provider.ToolRequest) (provider.ToolDecision, error) {
	if !g.allow || strings.Contains(req.Summary, "rm -rf") {
		return provider.ToolDecision{Allow: false, Reason: "blocked by test gate", Source: "policy"}, nil
	}
	return provider.ToolDecision{Allow: true, Source: "policy"}, nil
}

func (g acpTestGate) After(context.Context, provider.ToolRequest, string, bool) string { return "" }

func writeMockACPYAML(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "mock-acp.yaml")
	content := fmt.Sprintf(`name: mock-acp
kind: acp
notes: Mock ACP external agent
binary: %q
args: ["-test.run=^TestHelperMockACPAgent$"]
env:
  UTA_TEST_MOCK_ACP_AGENT: "1"
  MOCK_ACP_FLAG: "from-yaml"
detect:
  args: ["-test.run=^TestHelperMockACPAgent$", "--", "--version"]
  version_regex: '(\d+\.\d+\.\d+)'
`, exe)
	if err := os.WriteFile(yamlPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write yaml: %v", err)
	}
	return yamlPath
}

func TestACPProvider_YAMLBuildDetectRunResumeAndPermissionBridge(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stdio pipe test helper runs on unix")
	}
	yamlPath := writeMockACPYAML(t)
	desc, err := LoadDescriptor(yamlPath)
	if err != nil {
		t.Fatalf("LoadDescriptor: %v", err)
	}
	if desc.Kind != config.ProviderKindACP {
		t.Fatalf("desc.Kind = %q, want %q", desc.Kind, config.ProviderKindACP)
	}
	prov, err := Build(desc)
	if err != nil {
		t.Fatalf("Build(acp): %v", err)
	}
	acpProv, ok := prov.(*ACPProvider)
	if !ok {
		t.Fatalf("Build(acp) returned %T, want *ACPProvider", prov)
	}
	if acpProv.Name() != "mock-acp" {
		t.Fatalf("Name() = %q, want mock-acp", acpProv.Name())
	}

	// 1. Detect advertises CapResume and CapStreamJSON.
	det := prov.Detect(context.Background())
	if !det.Available {
		t.Fatalf("Detect unavailable: notes=%q err=%v", det.Notes, det.Err)
	}
	if det.Version != "2.4.1" {
		t.Errorf("Detect.Version = %q, want 2.4.1", det.Version)
	}
	hasCap := func(want provider.Capability) bool {
		for _, c := range det.Capabilities {
			if c == want {
				return true
			}
		}
		return false
	}
	if !hasCap(provider.CapResume) || !hasCap(provider.CapStreamJSON) {
		t.Fatalf("Capabilities = %v, want CapResume and CapStreamJSON", det.Capabilities)
	}

	// 2. RunHeadless with allowed tool permission.
	events := make(chan provider.Event, 32)
	res, err := prov.RunHeadless(context.Background(), "run safe tests", provider.RunOptions{
		Workdir:  t.TempDir(),
		ToolGate: acpTestGate{allow: true},
	}, events)
	close(events)
	if err != nil {
		t.Fatalf("RunHeadless: %v", err)
	}
	if res.SessionID != "acp-subproc-1" {
		t.Errorf("SessionID = %q, want acp-subproc-1", res.SessionID)
	}
	if !strings.Contains(res.FinalText, "perm=selected") || !strings.Contains(res.FinalText, "env=from-yaml") {
		t.Errorf("FinalText = %q, expected perm=selected and env=from-yaml", res.FinalText)
	}

	// 3. ResumeHeadless with denied tool permission via ToolGate.
	resumable, ok := prov.(provider.Resumable)
	if !ok {
		t.Fatal("ACPProvider must implement provider.Resumable")
	}
	if _, err := resumable.ResumeHeadless(context.Background(), "", "x", provider.RunOptions{}, nil); err == nil {
		t.Fatal("expected error when resuming with empty sessionID")
	}

	revents := make(chan provider.Event, 32)
	res2, err := resumable.ResumeHeadless(context.Background(), "acp-resumed-88", "try dangerous rm", provider.RunOptions{
		Workdir:  t.TempDir(),
		ToolGate: acpTestGate{allow: true}, // rejects "rm -rf"
	}, revents)
	close(revents)
	if err != nil {
		t.Fatalf("ResumeHeadless: %v", err)
	}
	if res2.SessionID != "acp-resumed-88" {
		t.Errorf("resumed SessionID = %q, want acp-resumed-88", res2.SessionID)
	}
	if !strings.Contains(res2.FinalText, "session=acp-resumed-88") || !strings.Contains(res2.FinalText, "perm=cancelled") {
		t.Errorf("resumed FinalText = %q, expected session=acp-resumed-88 and perm=cancelled", res2.FinalText)
	}

	var sawDenied bool
	for ev := range revents {
		if ev.Kind == provider.EventToolDenied {
			sawDenied = true
		}
	}
	if !sawDenied {
		t.Error("expected EventToolDenied when ToolGate denied session/request_permission")
	}

	// 4. AllowedTools forwarded onto ACP client blocks unlisted tools before ToolGate.
	aevents := make(chan provider.Event, 32)
	res3, err := prov.RunHeadless(context.Background(), "run safe tests", provider.RunOptions{
		Workdir:      t.TempDir(),
		AllowedTools: []string{"read_file"},
		ToolGate:     acpTestGate{allow: true},
	}, aevents)
	close(aevents)
	if err != nil {
		t.Fatalf("RunHeadless(AllowedTools): %v", err)
	}
	if !strings.Contains(res3.FinalText, "perm=cancelled") {
		t.Errorf("AllowedTools FinalText = %q, expected perm=cancelled when Bash not in AllowedTools", res3.FinalText)
	}
}
